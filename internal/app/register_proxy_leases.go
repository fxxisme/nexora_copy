package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const registerProxyAllocationAttempts = 3
const registerProxyLeaseMargin = 30 * time.Second

type registerProxyCandidate struct {
	url       string
	expiresAt time.Time
}

// Shared by registration and repair, including replacement allocations. Pending
// entries are unverified; only an exit checked on two fresh connections is leased.
type registerProxyLeasePool struct {
	mu      sync.Mutex
	key     string
	pending []registerProxyCandidate
	filling chan struct{}
	urls    map[string]*registerProxyLease
	exits   map[string]*registerProxyLease
	probing map[string]bool
}

// One handle follows a task across its login/password/MFA sessions. Mutable
// allocation fields are protected by pool.mu. Session.close does not release
// task-owned handles; the task coordinator releases after all steps finish.
type registerProxyLease struct {
	pool      *registerProxyLeasePool
	service   *registerService
	config    RegisterProxyAPIConfig
	rotation  sync.Mutex
	candidate registerProxyCandidate
	exit      string
	seen      map[string]bool
	released  bool
}

func (s *registerService) registerProxyPool() *registerProxyLeasePool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.proxyLeases == nil {
		s.proxyLeases = &registerProxyLeasePool{
			urls:    make(map[string]*registerProxyLease),
			exits:   make(map[string]*registerProxyLease),
			probing: make(map[string]bool),
		}
	}
	return s.proxyLeases
}

func stickyRegisterProxyAPI(cfg RegisterProxyAPIConfig) (RegisterProxyAPIConfig, time.Duration, error) {
	cfg = normalizeRegisterProxyAPI(cfg)
	if !cfg.Enabled || cfg.Mode != "api" {
		return cfg, 0, errors.New("Sticky IP 批量分配需要启用住宅代理提取 API")
	}
	if err := validateRegisterProxyAPI(cfg); err != nil {
		return cfg, 0, err
	}
	if _, err := registerProxyAPIBatchCount(cfg.URL); err != nil {
		return cfg, 0, err
	}
	u, _ := url.Parse(cfg.URL)
	q := u.Query()
	// 1024proxy's time is minutes; absence selects Rotating IP. Keep an
	// explicitly selected duration, otherwise use the longest supported lease.
	minutes := 120
	if value := q.Get("time"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 120 {
			return cfg, 0, errors.New("Sticky IP 的 time 必须是 1–120 分钟")
		}
		minutes = n
	}
	// Do not silently rewrite another supplier's protocol as 1024proxy's.
	if !strings.EqualFold(u.Hostname(), "white.1024proxy.com") {
		return cfg, 0, errors.New("独占批量 Sticky IP 当前支持 white.1024proxy.com 提取接口")
	}
	q.Set("time", strconv.Itoa(minutes))
	u.RawQuery = q.Encode()
	cfg.URL = u.String()
	return cfg, time.Duration(minutes) * time.Minute, nil
}

// Quantity belongs to the supplier URL. Zero means it was omitted, in which
// case leave the supplier's default untouched rather than adding a quantity.
func registerProxyAPIBatchCount(rawURL string) (int, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0, errors.New("住宅代理提取 API 地址无效")
	}
	values, present := u.Query()["num"]
	if !present {
		return 0, nil
	}
	if len(values) != 1 {
		return 0, errors.New("住宅代理提取 API 的 num 必须是单个正整数")
	}
	count, err := strconv.Atoi(values[0])
	if err != nil || count <= 0 {
		return 0, errors.New("住宅代理提取 API 的 num 必须是正整数")
	}
	return count, nil
}

func (l *registerProxyLease) route() proxyRoute {
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	return proxyRoute{URL: l.candidate.url, lease: l}
}

func (r proxyRoute) current() proxyRoute {
	if r.lease != nil {
		return r.lease.route()
	}
	return r
}

func (r proxyRoute) release() {
	if r.lease != nil {
		r.lease.release()
	}
}

func (l *registerProxyLease) release() {
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	l.releaseLocked()
}

func (l *registerProxyLease) releaseLocked() {
	if l.released {
		return
	}
	delete(l.pool.urls, l.candidate.url)
	delete(l.pool.exits, l.exit)
	l.released = true
	// A consumed or failed allocation never goes back into pending.
}

// Recovery helpers sometimes run without the batch coordinator. Such helpers
// own their fallback allocation, but must not release a coordinator's handle.
func (r proxyRoute) releaseUnlessShared(ctx context.Context) {
	if selected, ok := ctx.Value(accountRepairProxyKey{}).(accountRepairProxy); ok && selected.route.lease == r.lease {
		return
	}
	r.release()
}

func (s *registerService) acquireRegisterProxyLease(ctx context.Context, cfg RegisterConfig, previous *registerProxyLease) (*registerProxyLease, error) {
	api, lifetime, err := stickyRegisterProxyAPI(cfg.ProxyAPI)
	if err != nil {
		return nil, err
	}
	count, err := registerProxyAPIBatchCount(api.URL)
	if err != nil {
		return nil, err
	}
	pool := s.registerProxyPool()
	key := api.URL + "\x00" + api.Protocol
	// A new system route must not consume a batch extracted under an old
	// whitelist source. The key is memory-only and is never logged.
	if s.server != nil {
		egress, err := s.server.selectedProxy()
		if err != nil || egress == "" {
			return nil, errors.New("住宅代理分配需要可用的系统代理")
		}
		key += "\x00" + egress
	}
	batches := 0
	rejected := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pool.mu.Lock()
		if pool.key != key {
			pool.key, pool.pending = key, nil
		}
		var candidate registerProxyCandidate
		for len(pool.pending) > 0 {
			candidate, pool.pending = pool.pending[0], pool.pending[1:]
			if time.Until(candidate.expiresAt) <= registerProxyLeaseMargin || pool.urls[candidate.url] != nil || pool.probing[candidate.url] {
				candidate = registerProxyCandidate{}
				continue
			}
			pool.probing[candidate.url] = true
			break
		}
		if candidate.url != "" {
			pool.mu.Unlock()
			exit, probeErr := s.probeRegisterProxyExit(ctx, candidate.url)
			pool.mu.Lock()
			delete(pool.probing, candidate.url)
			// Checking and claiming the exit is atomic across all configurations.
			distinct := exit != "" && pool.exits[exit] == nil
			if previous != nil && previous.seen[exit] {
				distinct = false
			}
			if probeErr == nil && distinct && ctx.Err() == nil && time.Until(candidate.expiresAt) > registerProxyLeaseMargin {
				lease := &registerProxyLease{pool: pool, service: s, config: cfg.ProxyAPI, candidate: candidate, exit: exit, seen: map[string]bool{exit: true}}
				pool.urls[candidate.url], pool.exits[exit] = lease, lease
				pool.mu.Unlock()
				reportAccountRepairProgress(ctx, "已分配独占 Sticky 住宅出口 IP："+exit)
				return lease, nil
			}
			pool.mu.Unlock()
			rejected++
			// Bound probes too: an unhealthy large batch must not lead to
			// thousands of network calls for one task.
			if rejected >= 12 {
				return nil, errors.New("无法分配独立 Sticky 出口（已检查 12 个候选），保留当前进度")
			}
			reportAccountRepairProgress(ctx, "住宅出口重复、不稳定或检测失败，换取下一个缓存候选")
			continue
		}
		if waiting := pool.filling; waiting != nil {
			pool.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-waiting:
				continue
			}
		}
		if batches >= registerProxyAllocationAttempts {
			pool.mu.Unlock()
			return nil, errors.New("批量提取未提供可用的独占 Sticky 出口，保留当前进度")
		}
		done := make(chan struct{})
		pool.filling = done
		pool.mu.Unlock()
		batches++
		message := "住宅代理缓存耗尽或过期，按 API 配置提取 Sticky IP"
		if count > 0 {
			message = fmt.Sprintf("住宅代理缓存耗尽或过期，按 API num=%d 提取 Sticky IP", count)
		}
		reportAccountRepairProgress(ctx, message)
		started := time.Now()
		routes, fetchErr := s.fetchRegisterProxyAPIBatch(ctx, api)
		pool.mu.Lock()
		if fetchErr == nil && pool.key == key {
			for _, route := range routes {
				pool.pending = append(pool.pending, registerProxyCandidate{url: route.URL, expiresAt: started.Add(lifetime)})
			}
		}
		pool.filling = nil
		close(done)
		pool.mu.Unlock()
		if fetchErr != nil {
			return nil, fetchErr
		}
		reportAccountRepairProgress(ctx, fmt.Sprintf("Sticky 代理批量提取完成，供应商返回 %d 条", len(routes)))
	}
}

func (s *registerService) probeRegisterProxyExit(ctx context.Context, proxyURL string) (string, error) {
	if s.proxyExitProbe != nil {
		return s.proxyExitProbe(ctx, proxyURL)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var binGetter func() (string, error)
	if s.server != nil {
		binGetter = s.server.ensureCurlImpersonateBinary
	}
	session, err := s.newRegisterTaskSession(proxyURL, 20, binGetter)
	if err != nil {
		return "", err
	}
	defer session.close()
	return probeRegisterProxyExitWithSession(ctx, session)
}

func probeRegisterProxyExitWithSession(ctx context.Context, session *registerSession) (string, error) {
	var exit string
	for range 2 {
		session.client.CloseIdleConnections()
		session.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		resp, err := session.doBytesOnce(ctx, http.MethodGet, "https://ipinfo.io/ip?check="+randID(8), nil, nil, nil)
		if err != nil {
			return "", errors.New("检测住宅出口 IP 连接失败")
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 128))
		resp.Body.Close()
		ip := net.ParseIP(strings.TrimSpace(string(body)))
		if readErr != nil || resp.StatusCode != http.StatusOK || ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() {
			return "", errors.New("检测住宅出口未返回有效公网 IP")
		}
		if exit != "" && exit != ip.String() {
			return "", errors.New("代理出口仍在轮换，未获得 Sticky IP")
		}
		exit = ip.String()
	}
	return exit, nil
}

func (s *registerService) rotateRegisterProxyLease(ctx context.Context, session *registerSession, cfg RegisterConfig) error {
	old := session.proxyRoute.lease
	if old != nil {
		old.rotation.Lock()
		defer old.rotation.Unlock()
		cfg.ProxyAPI = old.config
	}
	next, err := s.acquireRegisterProxyLease(ctx, cfg, old)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		next.release()
		return err
	}
	if err := session.switchRegisterProxy(next.candidate.url); err != nil {
		next.release()
		return err
	}
	if old == nil {
		session.proxyRoute = next.route()
		session.ownsProxyLease = true
		return nil
	}
	pool := old.pool
	pool.mu.Lock()
	// Retain the old reservation until the new transport is installed. All
	// subsequent sessions in this task observe the same updated lease handle.
	old.releaseLocked()
	old.candidate, old.exit, old.released = next.candidate, next.exit, false
	old.seen[next.exit] = true
	pool.urls[old.candidate.url], pool.exits[old.exit] = old, old
	next.released = true
	pool.mu.Unlock()
	session.proxyRoute = old.route()
	return nil
}

func (s *registerSession) ensureRegisterProxyLease(ctx context.Context) error {
	lease := s.proxyRoute.lease
	if lease == nil {
		return nil
	}
	lease.pool.mu.Lock()
	released, expiresAt := lease.released, lease.candidate.expiresAt
	currentURL := lease.candidate.url
	lease.pool.mu.Unlock()
	if released {
		return errors.New("Sticky IP 独占租约已结束，请修复接续；未发送本次请求")
	}
	if time.Until(expiresAt) <= registerProxyLeaseMargin {
		reportAccountRepairProgress(ctx, "Sticky IP 即将过期，分配新的独占住宅出口")
		return lease.service.rotateRegisterProxyLease(ctx, s, RegisterConfig{ProxyAPI: lease.config})
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.proxyURL != currentURL {
		if err := s.switchRegisterProxy(currentURL); err != nil {
			return err
		}
		s.proxyRoute = lease.route()
	}
	return nil
}
