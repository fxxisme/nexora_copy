package app

import (
	"context"
	"crypto/sha256"
	"errors"
	stdhttp "net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	http "github.com/bogdanfinn/fhttp"
)

const imageBootstrapTTL = 10 * time.Minute

type forbiddenKind uint8

const (
	forbiddenOther forbiddenKind = iota
	forbiddenHTML
	forbiddenBlock
)

// HTTP 403 alone says nothing about the intermediary or the account.
// In particular, an HTML fragment inside a JSON error is not a block page.
func classifyForbidden(body string) forbiddenKind {
	text := strings.ToLower(strings.TrimSpace(body))
	if strings.HasPrefix(text, "{") || strings.HasPrefix(text, "[") {
		return forbiddenOther
	}
	if strings.Contains(text, "err_access_denied") || strings.Contains(text, "zscaler") {
		return forbiddenBlock
	}
	if strings.HasPrefix(text, "<") && (strings.Contains(text, "<html") ||
		strings.Contains(text, "<!doctype html") || strings.Contains(text, "<body") || strings.Contains(text, "meta http-equiv")) {
		if strings.Contains(text, "cloudflare") || strings.Contains(text, "cf-chl-") {
			return forbiddenBlock
		}
		return forbiddenHTML
	}
	return forbiddenOther
}

const (
	imageAccessBlocked  = "image_access_blocked"
	imageAccessDenied   = "image_access_denied"
	imageAccessCooldown = "image_access_cooldown"
	imageAccessPause    = time.Minute
)

var errImageAccessCooldown = errors.New("该代理出口因收到访问拒绝正在冷却，本次未提交生图请求")

// Only classify actual refusals from the upstream API. Signed storage and
// downloads have their own 403 handling, as do account and upload limits.
func classifyImageSetupAccess(step string, err error) (forbiddenKind, string) {
	var kind forbiddenKind
	switch step {
	case "bootstrap":
		var home *bootstrapResponseError
		if !errors.As(err, &home) || home.status != http.StatusForbidden {
			return forbiddenOther, ""
		}
		kind = classifyForbidden(home.body)
		if kind == forbiddenOther {
			return kind, home.reason()
		}
	case "preflight_me", "preflight_quota", "preflight_plan", "requirements", "upload_allocate", "upload_confirm", "prepare", "submit":
		var response *upstreamStatusError
		if !errors.As(err, &response) || response.StatusCode != http.StatusForbidden {
			return forbiddenOther, ""
		}
		kind = classifyForbidden(response.Body)
		if kind == forbiddenOther {
			code, message := accountResponseFields(response.Body)
			switch strings.ToLower(strings.TrimSpace(firstNonEmpty(code, message))) {
			case "access_denied", "access denied", "forbidden", "permission_denied", "permission denied":
				return kind, kind.label()
			default:
				return kind, ""
			}
		}
	default:
		return forbiddenOther, ""
	}
	return kind, kind.label()
}

func (kind forbiddenKind) label() string {
	switch kind {
	case forbiddenBlock:
		return "上游明确拦截访问"
	case forbiddenHTML:
		return "上游拒绝访问（HTML 页面，原因未明）"
	default:
		return "上游拒绝访问"
	}
}

func (e *bootstrapResponseError) reason() string {
	switch e.status {
	case http.StatusForbidden:
		code, _ := accountResponseFields(e.body)
		if httpAccountReason(e.status, code, "") == reasonAuth {
			return "公开首页认证被拒绝"
		}
		return classifyForbidden(e.body).label()
	case http.StatusUnauthorized:
		return "公开首页认证被拒绝"
	case http.StatusTooManyRequests:
		return "公开首页请求限流"
	default:
		return "公开首页请求失败"
	}
}

// One public homepage per server. Never retain a client, HTTP response, cookie
// jar or session. Each caller still runs its own authenticated checks.
type imageBootstrapCache struct {
	mu           sync.Mutex
	expires      time.Time
	scripts      []string
	build        string
	pending      *bootstrapFlight
	blockedUntil map[[32]byte]time.Time
	nextSweep    time.Time
}

// Check only the already selected route. A local refusal is terminal: the
// scheduler must not redirect it or charge another failure to an account.
func (cache *imageBootstrapCache) cooling(route proxyRoute) bool {
	if cache == nil || route.URL == "" {
		return false
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return cache.coolingLocked(route)
}

func (cache *imageBootstrapCache) coolingLocked(route proxyRoute) bool {
	if route.URL == "" || len(cache.blockedUntil) == 0 {
		return false
	}
	key := sha256.Sum256([]byte(route.URL))
	until, ok := cache.blockedUntil[key]
	if ok && !time.Now().Before(until) {
		delete(cache.blockedUntil, key)
		return false
	}
	return ok
}

func (cache *imageBootstrapCache) pause(route proxyRoute) {
	if cache == nil || route.URL == "" {
		return
	}
	key := sha256.Sum256([]byte(route.URL))
	cache.mu.Lock()
	defer cache.mu.Unlock()
	now := time.Now()
	if cache.blockedUntil == nil {
		cache.blockedUntil = make(map[[32]byte]time.Time)
	}
	if !now.Before(cache.nextSweep) {
		for k, until := range cache.blockedUntil {
			if !now.Before(until) {
				delete(cache.blockedUntil, k)
			}
		}
		cache.nextSweep = now.Add(imageAccessPause)
	}
	cache.blockedUntil[key] = now.Add(imageAccessPause)
}

type bootstrapFlight struct {
	done chan struct{}
	solo bool // The response was not reusable; do not serialize private requests.
}

// Both the owner and a waiter fetching its own private response can encounter
// a refusal page. Publish the cooldown before waking waiters on this route.
func (cache *imageBootstrapCache) fetch(ctx context.Context, client *UpstreamClient) (time.Duration, error) {
	ttl, err := client.fetchBootstrap(ctx, true)
	var home *bootstrapResponseError
	if errors.As(err, &home) && (home.status == http.StatusForbidden || home.status == http.StatusUnauthorized) {
		err = imageFailureAt(imageBeforeSubmit, "bootstrap", err)
		stopImageOnDenial(ctx, err)
		if denial := imageSetupDenial(err); denial != nil && denial.accessKind == forbiddenBlock {
			cache.pause(client.proxyRoute)
		}
	}
	return ttl, err
}

func (cache *imageBootstrapCache) load(ctx context.Context, client *UpstreamClient) error {
	if cache == nil {
		return client.bootstrapWithRetry(ctx, true)
	}
	metrics := imageTimingFrom(ctx)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		cache.mu.Lock()
		if cache.coolingLocked(client.proxyRoute) {
			cache.mu.Unlock()
			return errImageAccessCooldown
		}
		if time.Now().Before(cache.expires) {
			client.scriptSources, client.dataBuild = slices.Clone(cache.scripts), cache.build
			cache.mu.Unlock()
			metrics.add("bootstrap_cache_hits", 1)
			return nil
		}
		if flight := cache.pending; flight != nil {
			cache.mu.Unlock()
			metrics.add("bootstrap_shared_waits", 1)
			end := imageBreakdown(ctx, "bootstrap_shared_wait_ms")
			select {
			case <-ctx.Done():
				end()
				return ctx.Err()
			case <-flight.done:
				end()
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if flight.solo {
				if cache.cooling(client.proxyRoute) {
					return errImageAccessCooldown
				}
				_, err := cache.fetch(ctx, client)
				return err
			}
			// If the owner was canceled, elect a new owner among live callers.
			continue
		}
		flight := &bootstrapFlight{done: make(chan struct{})}
		cache.pending = flight
		cache.mu.Unlock()

		ttl, err := cache.fetch(ctx, client)
		var scripts []string
		if ttl > 0 && ctx.Err() == nil {
			scripts = publicBootstrapScripts(client.scriptSources, client.dataBuild)
		}
		cache.mu.Lock()
		if len(scripts) > 0 {
			cache.scripts, cache.build = scripts, strings.Clone(client.dataBuild)
			cache.expires = time.Now().Add(ttl)
		} else {
			flight.solo = ctx.Err() == nil
		}
		cache.pending = nil
		close(flight.done)
		cache.mu.Unlock()
		if ctx.Err() != nil && !imageAccessStopped(err) {
			return ctx.Err()
		}
		return err
	}
}

// Only public resource metadata is shared. An upstream freshness limit can
// shorten the local lifetime, and a cache hit never restarts that lifetime.
func publicBootstrapTTL(headers http.Header, now time.Time) time.Duration {
	for _, value := range headers.Values("Vary") {
		for field := range strings.SplitSeq(value, ",") {
			switch strings.ToLower(strings.TrimSpace(field)) {
			case "*", "cookie", "authorization":
				return 0
			}
		}
	}
	var age time.Duration
	if raw := headers.Get("Age"); raw != "" {
		seconds, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 31)
		if err != nil {
			return 0
		}
		age = time.Duration(seconds) * time.Second
	}
	if date, err := stdhttp.ParseTime(headers.Get("Date")); err == nil {
		age = max(age, now.Sub(date))
	}
	ttl := imageBootstrapTTL
	hasMaxAge := false
	for _, value := range headers.Values("Cache-Control") {
		for part := range strings.SplitSeq(value, ",") {
			key, raw, _ := strings.Cut(part, "=")
			switch strings.ToLower(strings.TrimSpace(key)) {
			case "no-store", "private", "no-cache":
				return 0
			case "max-age", "s-maxage":
				seconds, err := strconv.ParseUint(strings.Trim(strings.TrimSpace(raw), `"`), 10, 31)
				if err != nil {
					return 0
				}
				hasMaxAge = true
				ttl = min(ttl, time.Duration(seconds)*time.Second-age)
			}
		}
	}
	if raw := headers.Get("Expires"); !hasMaxAge && raw != "" {
		expires, err := stdhttp.ParseTime(raw)
		if err != nil {
			return 0
		}
		ttl = min(ttl, expires.Sub(now))
	}
	return max(0, ttl)
}

var publicBuildMarker = regexp.MustCompile(`^[a-zA-Z0-9_./-]{0,256}$`)

// A signed URL or an unknown origin must stay on the originating client.
// Clone strings as well as the slice: regexp submatches retain the full HTML.
func publicBootstrapScripts(sources []string, build string) []string {
	if len(sources) > 256 || !publicBuildMarker.MatchString(build) {
		return nil
	}
	scripts := make([]string, len(sources))
	for i, src := range sources {
		if len(src) > 2048 || strings.ContainsAny(src, "?#\\") {
			return nil
		}
		u, err := url.Parse(src)
		if err != nil || u.User != nil || !strings.HasSuffix(u.Path, ".js") {
			return nil
		}
		if u.Host != "" || u.Scheme != "" {
			if u.Scheme != "https" || (u.Host != "chatgpt.com" && u.Host != "cdn.oaistatic.com") {
				return nil
			}
		}
		scripts[i] = strings.Clone(src)
	}
	return scripts
}
