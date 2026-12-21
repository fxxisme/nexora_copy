package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"iter"
	"math/rand"
	stdhttp "net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	http "github.com/bogdanfinn/fhttp"
)

const chatGPTBaseURL = "https://chatgpt.com"
const defaultClientVersion = "prod-be885abbfcfe7b1f511e88b3003d9ee44757fbad"
const defaultClientBuild = "5955942"
const defaultPowScript = "https://chatgpt.com/backend-api/sentinel/sdk.js"
const bootstrapMaxAttempts = 3
const clientCreatedRoot = "client-created-root"

type UpstreamClient struct {
	token                    string
	accountID                string // Upstream workspace ID from the selected account, not the local row ID.
	proxyRoute               proxyRoute
	imageConversationStarted bool
	textConversationStarted  bool
	defaultModelSlug         string
	client                   upstreamHTTPDoer
	userAgent                string
	deviceID                 string
	sessionID                string
	secCHUA                  string
	secCHUAMobile            string
	secCHUAPlatform          string
	scriptSources            []string
	dataBuild                string
	solverURL                string
	solverKey                string
	localSolver              sentinelLocalSolver
	sentinelIdentity         sentinelIdentity
	timezone                 string
	browserDate              string
	imageTurnTrace           string
}

type chatRequirements struct{ Token, ProofToken, TurnstileToken, SOToken string }

type upstreamImageResult struct {
	Bytes         []byte
	RevisedPrompt string
	Usage         map[string]any
	preparedPNG   *imagePNGPreparation
	outputNumber  int // One-based original batch slot, including gaps after partial failures.
	// Multiple pointers can refer to one asset. Only upstream can confirm the cost.
	candidateCount int
}

type upstreamStatusError struct {
	Method     string
	Path       string
	StatusCode int
	Body       string
	RetryAfter time.Duration
}

func (e *upstreamStatusError) Error() string {
	return fmt.Sprintf("%s %s failed: status=%d body=%s", e.Method, e.Path, e.StatusCode, e.Body)
}

func retryAfterDuration(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		return time.Duration(min(max(0, seconds), 86400)) * time.Second
	}
	if date, err := stdhttp.ParseTime(value); err == nil {
		return max(0, date.Sub(now))
	}
	return 0
}

type imageGenerationOptions struct {
	Timeout                     time.Duration
	PollInterval                time.Duration
	PollInitialWait             time.Duration
	UploadTimeout               time.Duration
	DisableReferenceCompression bool
	CompressRemotePNG           bool
	bootstrapCache              *imageBootstrapCache
	requestMessageID            string
	allowConfirmedTechRetry     bool // Complete SSE, no conflicting turn or published asset.
	CheckAccount                bool // Pool requests include the account checks in the preparation pipeline.
}

func normalizeImageGenerationOptions(opts imageGenerationOptions) imageGenerationOptions {
	if opts.Timeout <= 0 {
		opts.Timeout = defaultImagePollSeconds * time.Second
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 4 * time.Second
	}
	if opts.PollInitialWait < 0 {
		opts.PollInitialWait = 0
	}
	if opts.UploadTimeout <= 0 {
		opts.UploadTimeout = defaultImageUploadSeconds * time.Second
	}
	return opts
}

type UpstreamTextEvent struct {
	Delta          string
	ConversationID string
	MessageID      string
	CurrentNode    string
	FileIDs        []string
	SedimentIDs    []string
	Blocked        bool
	ToolInvoked    any
	TurnUseCase    string
	PoolAccountID  int64 `json:"-"`
}

func NewUpstreamClient(token, proxyURL string, binGetter func() (string, error)) (*UpstreamClient, error) {
	return NewUpstreamClientForAccount(Account{AccessToken: token}, proxyURL, binGetter)
}

func NewUpstreamClientForAccount(account Account, proxyURL string, binGetter func() (string, error), configs ...Config) (*UpstreamClient, error) {
	token := account.AccessToken
	fp := accountFingerprint(account)
	client, err := newUpstreamHTTPClient(proxyURL, binGetter)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if len(configs) > 0 {
		cfg = configs[0]
	}
	solverURL := firstNonEmpty(os.Getenv("CHATGPT2API_SENTINEL_SOLVER_URL"), cfg.SentinelSolverURL)
	solverKey := firstNonEmpty(os.Getenv("CHATGPT2API_SENTINEL_SOLVER_KEY"), cfg.SentinelSolverKey)
	upstream := &UpstreamClient{
		token: token, accountID: ptrString(account.AccountID), defaultModelSlug: ptrString(account.DefaultModelSlug),
		client: client, userAgent: fp["user-agent"], deviceID: fp["oai-device-id"], sessionID: fp["oai-session-id"],
		secCHUA: fp["sec-ch-ua"], secCHUAMobile: fp["sec-ch-ua-mobile"], secCHUAPlatform: fp["sec-ch-ua-platform"],
		scriptSources: []string{defaultPowScript}, solverURL: strings.TrimRight(strings.TrimSpace(solverURL), "/"), solverKey: strings.TrimSpace(solverKey),
	}
	if upstream.solverURL == "" {
		switch strings.ToLower(strings.TrimSpace(os.Getenv("CHATGPT2API_SENTINEL_MODE"))) {
		case "browser":
			upstream.localSolver = sharedSentinelSolver(proxyURL, upstream.userAgent)
		case "node":
			upstream.localSolver = &nodeSentinelSolver{client: upstream}
		default:
			upstream.localSolver = &gojaSentinelSolver{client: upstream}
		}
	}
	return upstream, nil
}

func accountFingerprint(account Account) map[string]string {
	fp := map[string]string{}
	for k, v := range account.FP {
		if strings.TrimSpace(v) != "" {
			fp[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	defaults := map[string]string{
		"user-agent":         upstreamUserAgent(),
		"impersonate":        "edge_101",
		"oai-device-id":      uuid4(),
		"oai-session-id":     uuid4(),
		"sec-ch-ua":          upstreamSecCHUA(),
		"sec-ch-ua-mobile":   "?0",
		"sec-ch-ua-platform": `"Windows"`,
	}
	for k, v := range defaults {
		if strings.TrimSpace(fp[k]) == "" {
			fp[k] = v
		}
	}
	return fp
}

// Only for requests built against chatGPTBaseURL. Signed uploads and external
// asset requests must never inherit the account's session.
func (c *UpstreamClient) applyWebSessionHeaders(h http.Header) {
	if c.deviceID != "" {
		h.Set("OAI-Did", c.deviceID)
		h.Set("OAI-Device-Id", c.deviceID)
	}
	if c.sessionID != "" {
		h.Set("OAI-Session-Id", c.sessionID)
	}
	if c.token == "" {
		return
	}
	h.Set("Authorization", "Bearer "+c.token)
	if c.accountID != "" {
		h.Set("ChatGPT-Account-Id", c.accountID)
	}
}

func (c *UpstreamClient) headers(path string, extra map[string]string) http.Header {
	h := http.Header{}
	h.Set("User-Agent", c.userAgent)
	h.Set("Origin", chatGPTBaseURL)
	h.Set("Referer", chatGPTBaseURL+"/")
	h.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8,en-US;q=0.7")
	h.Set("Cache-Control", "no-cache")
	h.Set("Pragma", "no-cache")
	h.Set("Priority", "u=1, i")
	h.Set("Sec-Ch-Ua", c.secCHUA)
	h.Set("Sec-Ch-Ua-Arch", `"x86"`)
	h.Set("Sec-Ch-Ua-Bitness", `"64"`)
	h.Set("Sec-Ch-Ua-Full-Version", `"146.0.0.0"`)
	h.Set("Sec-Ch-Ua-Full-Version-List", `"Chromium";v="146.0.0.0", "Google Chrome";v="146.0.0.0", "Not A(Brand";v="99.0.0.0"`)
	h.Set("Sec-Ch-Ua-Mobile", c.secCHUAMobile)
	h.Set("Sec-Ch-Ua-Model", `""`)
	h.Set("Sec-Ch-Ua-Platform", c.secCHUAPlatform)
	h.Set("Sec-Ch-Ua-Platform-Version", `"19.0.0"`)
	h.Set("Sec-Fetch-Dest", "empty")
	h.Set("Sec-Fetch-Mode", "cors")
	h.Set("Sec-Fetch-Site", "same-origin")
	h.Set("OAI-Language", "zh-CN")
	h.Set("OAI-Client-Version", defaultClientVersion)
	h.Set("OAI-Client-Build-Number", defaultClientBuild)
	h.Set("X-OpenAI-Target-Route", path)
	c.applyWebSessionHeaders(h)
	for k, v := range extra {
		h.Set(k, v)
	}
	h[http.HeaderOrderKey] = []string{
		"user-agent", "accept", "content-type", "authorization", "chatgpt-account-id", "origin", "referer", "accept-language",
		"cache-control", "pragma", "priority", "sec-ch-ua", "sec-ch-ua-arch", "sec-ch-ua-bitness",
		"sec-ch-ua-full-version", "sec-ch-ua-full-version-list", "sec-ch-ua-mobile", "sec-ch-ua-model",
		"sec-ch-ua-platform", "sec-ch-ua-platform-version", "sec-fetch-dest", "sec-fetch-mode", "sec-fetch-site",
		"oai-did", "oai-device-id", "oai-session-id",
		"oai-language", "oai-client-version", "oai-client-build-number",
		"x-openai-target-route", "openai-sentinel-chat-requirements-token", "openai-sentinel-proof-token",
		"openai-sentinel-turnstile-token", "openai-sentinel-so-token", "x-conduit-token", "x-oai-turn-trace-id",
	}
	return h
}
func (c *UpstreamClient) do(ctx context.Context, method, path string, headers map[string]string, body any, stream bool) (*http.Response, error) {
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	if traceEnabled() {
		traceLogf(ctx, "│  ├─ upstream request %s %s stream=%v", method, path, stream)
		traceLogf(ctx, "│  │  headers: %s", traceHeaderPreview(headers))
		traceLogf(ctx, "│  │  body: %s", traceBodyPreview(body))
	}
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, method, chatGPTBaseURL+path, rdr)
	if err != nil {
		traceLogf(ctx, "│  └─ upstream request build failed duration=%s error=%v", traceHTTPDuration(start), err)
		return nil, err
	}
	req.Header = c.headers(strings.Split(path, "?")[0], headers)
	if body != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		traceLogf(ctx, "│  └─ upstream network failed duration=%s error=%v", traceHTTPDuration(start), err)
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		body := string(b)
		preview := truncateText(body, 800)
		if resp.StatusCode == http.StatusForbidden {
			if kind := classifyForbidden(body); kind != forbiddenOther {
				preview = kind.label()
			}
		}
		traceLogf(ctx, "│  └─ upstream response status=%d duration=%s error_body=%s", resp.StatusCode, traceHTTPDuration(start), preview)
		return nil, &upstreamStatusError{Method: method, Path: path, StatusCode: resp.StatusCode, Body: body, RetryAfter: retryAfterDuration(resp.Header.Get("Retry-After"), time.Now())}
	}
	traceLogf(ctx, "│  └─ upstream response status=%d duration=%s", resp.StatusCode, traceHTTPDuration(start))
	if !stream {
		return resp, nil
	}
	return resp, nil
}
func (c *UpstreamClient) bootstrapHeaders(image bool) http.Header {
	h := http.Header{}
	h.Set("User-Agent", c.userAgent)
	h.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8")
	h.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	h.Set("Sec-Ch-Ua", c.secCHUA)
	h.Set("Sec-Ch-Ua-Mobile", c.secCHUAMobile)
	h.Set("Sec-Ch-Ua-Platform", c.secCHUAPlatform)
	h.Set("Sec-Fetch-Dest", "document")
	h.Set("Sec-Fetch-Mode", "navigate")
	h.Set("Sec-Fetch-Site", "none")
	h.Set("Sec-Fetch-User", "?1")
	h.Set("Upgrade-Insecure-Requests", "1")
	h[http.HeaderOrderKey] = []string{
		"user-agent", "accept", "accept-language", "sec-ch-ua", "sec-ch-ua-mobile",
		"sec-ch-ua-platform", "sec-fetch-dest", "sec-fetch-mode", "sec-fetch-site",
		"sec-fetch-user", "upgrade-insecure-requests",
	}
	if image && c.token != "" {
		c.applyWebSessionHeaders(h)
		h[http.HeaderOrderKey] = append(h[http.HeaderOrderKey], "authorization", "chatgpt-account-id", "oai-did", "oai-device-id", "oai-session-id")
	}
	return h
}

type bootstrapResponseError struct {
	status int
	body   string
}

func (e *bootstrapResponseError) Error() string {
	return fmt.Sprintf("bootstrap failed: status=%d", e.status)
}

func (c *UpstreamClient) bootstrap(ctx context.Context) error {
	return c.bootstrapWithRetry(ctx, false)
}

func (c *UpstreamClient) bootstrapWithRetry(ctx context.Context, image bool) error {
	_, err := c.fetchBootstrap(ctx, image)
	return err
}

// A zero lifetime keeps the parsed resources on the originating client.
func (c *UpstreamClient) fetchBootstrap(ctx context.Context, image bool) (time.Duration, error) {
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if image {
			imageTimingFrom(ctx).add("bootstrap_requests", 1)
		}
		ttl, err := c.bootstrapOnce(ctx, image)
		if err == nil {
			return ttl, nil
		}
		if (image && !imageRetriesEnabled(ctx)) || attempt >= bootstrapMaxAttempts || isProxyConnectionFailure(err) || !isRetryableBootstrapError(err) {
			return 0, err
		}
		delay := time.Duration(attempt) * 300 * time.Millisecond
		traceLogf(ctx, "│  ├─ bootstrap retry attempt=%d delay=%s", attempt+1, delay)
		start := time.Now()
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(delay):
		}
		if image {
			recordImageAttemptFailure(ctx, imageFailureAt(imageBeforeSubmit, "bootstrap", err), "step")
			imageTimingFrom(ctx).add("bootstrap_retries", 1)
			imageTimingFrom(ctx).add("bootstrap_backoff_ms", time.Since(start).Milliseconds())
		}
	}
}

func (c *UpstreamClient) bootstrapOnce(ctx context.Context, image bool) (time.Duration, error) {
	traceLogf(ctx, "│  ├─ step bootstrap ChatGPT home page")
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, chatGPTBaseURL+"/", nil)
	if err != nil {
		return 0, err
	}
	req.Header = c.bootstrapHeaders(image)
	traceLogf(ctx, "│  │  request GET / authenticated=%t", req.Header.Get("Authorization") != "")
	resp, err := c.client.Do(req)
	if err != nil {
		traceLogf(ctx, "│  └─ bootstrap failed duration=%s error=%v", traceHTTPDuration(start), err)
		return 0, fmt.Errorf("bootstrap failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusProxyAuthRequired {
			traceLogf(ctx, "│  └─ bootstrap proxy authentication failed status=407 duration=%s", traceHTTPDuration(start))
			return 0, &proxyConnectionError{cause: errors.New("bootstrap proxy authentication failed: HTTP 407")}
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		traceLogf(ctx, "│  └─ bootstrap response status=%d duration=%s", resp.StatusCode, traceHTTPDuration(start))
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			if image {
				return 0, fmt.Errorf("bootstrap redirect: status=%d", resp.StatusCode)
			}
			return 0, fmt.Errorf("bootstrap redirect: status=%d location=%s", resp.StatusCode, strings.TrimSpace(resp.Header.Get("Location")))
		}
		return 0, &bootstrapResponseError{status: resp.StatusCode, body: string(b)}
	}
	const maxPage = 2 << 20
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxPage+1))
	if err != nil {
		return 0, fmt.Errorf("bootstrap read failed: %w", err)
	}
	var ttl time.Duration
	page := string(b[:min(len(b), maxPage)])
	c.scriptSources, c.dataBuild = parsePowResources(page)
	var skip string
	if len(c.scriptSources) == 0 {
		c.scriptSources = []string{defaultPowScript}
		skip = "bootstrap_skip_no_scripts"
	} else if resp.StatusCode != http.StatusOK || len(b) > maxPage {
		skip = "bootstrap_skip_incomplete"
	} else {
		ttl, skip = publicBootstrapTTL(resp.Header, time.Now())
	}
	if image {
		metrics := imageTimingFrom(ctx)
		observeHomepageVersion(metrics, page)
		if skip != "" {
			metrics.add(skip, 1)
		}
	}
	traceLogf(ctx, "│  └─ bootstrap ok status=%d duration=%s scripts=%d", resp.StatusCode, traceHTTPDuration(start), len(c.scriptSources))
	return ttl, nil
}

func isRetryableBootstrapError(err error) bool {
	if err == nil {
		return false
	}
	var homepage *bootstrapResponseError
	if errors.As(err, &homepage) {
		switch homepage.status {
		case 429, 500, 502, 503, 504:
			return true
		default:
			return false
		}
	}
	text := strings.ToLower(err.Error())
	if !strings.Contains(text, "bootstrap") {
		return false
	}
	if strings.Contains(text, "status=401") || strings.Contains(text, "status=403") {
		return false
	}
	if strings.Contains(text, "redirect") || strings.Contains(text, "status=3") || strings.Contains(text, "status=429") {
		return true
	}
	for _, code := range []string{"status=500", "status=502", "status=503", "status=504"} {
		if strings.Contains(text, code) {
			return true
		}
	}
	return !strings.Contains(text, "status=")
}
func (c *UpstreamClient) chatRequirements(ctx context.Context) (chatRequirements, error) {
	traceLogf(ctx, "│  ├─ step build sentinel chat requirements")
	base := "/backend-api/sentinel/chat-requirements"
	if c.token == "" {
		base = "/backend-anon/sentinel/chat-requirements"
	}
	ua, err := c.sentinelUserAgent(ctx)
	if err != nil {
		return chatRequirements{}, err
	}
	p := buildLegacyRequirementsToken(ua, c.scriptSources, c.dataBuild, c.powDate(), c.sentinelIdentity)
	resp, err := c.do(ctx, http.MethodPost, base+"/prepare", map[string]string{"Content-Type": "application/json"}, map[string]any{"p": p}, false)
	if err != nil {
		return chatRequirements{}, err
	}
	var prepared map[string]any
	err = json.NewDecoder(resp.Body).Decode(&prepared)
	resp.Body.Close()
	if err != nil {
		return chatRequirements{}, err
	}
	if ark, ok := prepared["arkose"].(map[string]any); ok && boolAny(ark["required"], false) {
		return chatRequirements{}, errors.New("upstream requires arkose token; not implemented")
	}
	prepareToken := strAny(prepared["prepare_token"], "")
	if prepareToken == "" {
		return chatRequirements{}, errors.New("missing sentinel prepare token")
	}
	cr := chatRequirements{}
	if pow, ok := prepared["proofofwork"].(map[string]any); ok && boolAny(pow["required"], false) {
		proof, err := buildProofToken(strAny(pow["seed"], ""), strAny(pow["difficulty"], ""), ua, c.scriptSources, c.dataBuild, c.powDate(), c.sentinelIdentity)
		if err != nil {
			return cr, err
		}
		cr.ProofToken = proof
	}
	if turnstile, ok := prepared["turnstile"].(map[string]any); ok && boolAny(turnstile["required"], false) {
		cr.TurnstileToken, err = c.solveSentinelTurnstile(ctx, strAny(turnstile["dx"], ""), p, prepared)
		if err != nil {
			return cr, err
		}
	}
	resp, err = c.do(ctx, http.MethodPost, base+"/finalize", map[string]string{"Content-Type": "application/json"}, map[string]any{"prepare_token": prepareToken, "proofofwork": cr.ProofToken, "turnstile": cr.TurnstileToken}, false)
	if err != nil {
		return cr, err
	}
	defer resp.Body.Close()
	var finalized map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&finalized); err != nil {
		return cr, err
	}
	cr.Token = strAny(finalized["token"], "")
	if cr.Token == "" {
		traceLogf(ctx, "│  └─ sentinel failed missing requirements token")
		return cr, errors.New("missing chat requirements token")
	}
	traceLogf(ctx, "│  └─ sentinel ok token=%v proof=%v turnstile=%v so=%v", cr.Token != "", cr.ProofToken != "", cr.TurnstileToken != "", cr.SOToken != "")
	return cr, nil
}
func (c *UpstreamClient) conversationHeaders(path string, cr chatRequirements) map[string]string {
	h := map[string]string{"Accept": "text/event-stream", "Content-Type": "application/json", "OpenAI-Sentinel-Chat-Requirements-Token": cr.Token}
	if cr.ProofToken != "" {
		h["OpenAI-Sentinel-Proof-Token"] = cr.ProofToken
	}
	if cr.TurnstileToken != "" {
		h["OpenAI-Sentinel-Turnstile-Token"] = cr.TurnstileToken
	}
	if cr.SOToken != "" {
		h["OpenAI-Sentinel-SO-Token"] = cr.SOToken
	}
	return h
}
func (c *UpstreamClient) imageHeaders(path string, cr chatRequirements, conduit, accept string) map[string]string {
	h := map[string]string{"Content-Type": "application/json", "Accept": accept, "OpenAI-Sentinel-Chat-Requirements-Token": cr.Token}
	if cr.ProofToken != "" {
		h["OpenAI-Sentinel-Proof-Token"] = cr.ProofToken
	}
	if cr.TurnstileToken != "" {
		h["OpenAI-Sentinel-Turnstile-Token"] = cr.TurnstileToken
	}
	if cr.SOToken != "" {
		h["OpenAI-Sentinel-SO-Token"] = cr.SOToken
	}
	if conduit != "" {
		h["X-Conduit-Token"] = conduit
	}
	if c.imageTurnTrace != "" {
		h["X-Oai-Turn-Trace-Id"] = c.imageTurnTrace
	} else if accept == "text/event-stream" {
		h["X-Oai-Turn-Trace-Id"] = uuid4()
	}
	return h
}

func (c *UpstreamClient) StreamText(ctx context.Context, messages []map[string]any, model string) (<-chan string, <-chan error) {
	return c.StreamTextConversation(ctx, messages, model, "")
}

func (c *UpstreamClient) StreamTextConversation(ctx context.Context, messages []map[string]any, model, conversationID string) (<-chan string, <-chan error) {
	events, errs := c.StreamTextConversationEvents(ctx, messages, model, conversationID)
	out := make(chan string)
	go func() {
		defer close(out)
		for ev := range events {
			if ev.Delta != "" {
				select {
				case out <- ev.Delta:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out, errs
}

func (c *UpstreamClient) StreamTextConversationEvents(ctx context.Context, messages []map[string]any, model, conversationID string) (<-chan UpstreamTextEvent, <-chan error) {
	return c.streamTextConversationEvents(ctx, messages, model, conversationID, true)
}

func (c *UpstreamClient) StreamChatConversationEvents(ctx context.Context, messages []map[string]any, model, conversationID string) (<-chan UpstreamTextEvent, <-chan error) {
	return c.streamTextConversationEvents(ctx, messages, model, conversationID, false)
}

func (c *UpstreamClient) streamTextConversationEvents(ctx context.Context, messages []map[string]any, model, conversationID string, historyDisabled bool) (<-chan UpstreamTextEvent, <-chan error) {
	c.textConversationStarted = false
	out := make(chan UpstreamTextEvent)
	errs := make(chan error, 1)
	go func() {
		defer close(out)
		defer close(errs)
		traceLogf(ctx, "├─ text stream start model=%s history_disabled=%v conversation_id=%s messages=%d", model, historyDisabled, maskedValue(conversationID), len(messages))
		if err := c.bootstrap(ctx); err != nil {
			errs <- err
			return
		}
		cr, err := c.chatRequirements(ctx)
		if err != nil {
			errs <- err
			return
		}
		if model == "" {
			model = "auto"
		}
		modelOpts := normalizeTextModelOptions(model)
		timezone, timezoneOffset, _ := c.timezoneInfo()
		parentID := uuid4()
		conversationID = strings.TrimSpace(conversationID)
		if conversationID != "" {
			if conv, err := c.getConversation(ctx, conversationID); err == nil {
				if cur := strings.TrimSpace(strAny(conv["current_node"], "")); cur != "" {
					parentID = cur
				}
			}
		}
		traceLogf(ctx, "│  ├─ step convert messages to ChatGPT conversation format")
		conversationMessages, err := c.toConversationMessages(ctx, messages)
		if err != nil {
			errs <- err
			return
		}
		payload := map[string]any{"action": "next", "messages": conversationMessages, "model": modelOpts.Model, "parent_message_id": parentID, "conversation_mode": map[string]any{"kind": "primary_assistant"}, "conversation_origin": nil, "force_paragen": false, "force_paragen_model_slug": "", "force_rate_limit": false, "force_use_sse": true, "history_and_training_disabled": historyDisabled, "reset_rate_limits": false, "suggestions": []any{}, "supported_encodings": []string{}, "system_hints": []string{}, "timezone": timezone, "timezone_offset_min": timezoneOffset, "variant_purpose": "comparison_implicit", "websocket_request_id": uuid4(), "client_contextual_info": clientContext()}
		if modelOpts.ReasoningLevel != "" {
			payload["thinking_effort"] = modelOpts.ReasoningLevel
		}
		if conversationID != "" {
			payload["conversation_id"] = conversationID
			payload["history_and_training_disabled"] = false
		}
		path := "/backend-api/conversation"
		if c.token == "" {
			path = "/backend-anon/conversation"
		}
		traceLogf(ctx, "│  ├─ step open upstream SSE conversation")
		c.textConversationStarted = true
		resp, err := c.do(ctx, http.MethodPost, path, c.conversationHeaders(path, cr), payload, true)
		if err != nil {
			errs <- err
			return
		}
		defer resp.Body.Close()
		historyMessages := assistantHistoryMessages(messages)
		historyText := strings.Join(historyMessages, "")
		state := newUpstreamConversationState(historyText, historyMessages)
		eventCount := 0
		for ev := range parseSSE(resp.Body) {
			if ev == "[DONE]" {
				traceLogf(ctx, "└─ text stream done events=%d", eventCount)
				return
			}
			eventCount++
			if meta, ok := state.Apply(ev); ok {
				select {
				case out <- meta:
				case <-ctx.Done():
					errs <- ctx.Err()
					return
				}
			}
		}
	}()
	return out, errs
}

// Run the Web image homepage and local conversions alongside all three checks.
// Identity, quota and the homepage unlock session setup and file allocation.
// Only a successful full preflight unlocks PUT and conversation preparation.
func (c *UpstreamClient) prepareWebImage(ctx context.Context, refs [][]byte, opts imageGenerationOptions) (chatRequirements, []map[string]any, error) {
	workCtx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	// errgroup returns the first goroutine to finish. Keep a concurrent
	// refusal authoritative even if another operation reports cancellation.
	setupResult := func(err error) error {
		if imageAccessStopped(err) {
			stopImageOnDenial(ctx, err)
			stop(err)
		}
		return err
	}
	requiredReady := make(chan struct{})
	var gate *imageUploadGate
	var preflight sync.WaitGroup
	var preflightErr error
	if opts.CheckAccount {
		gate = &imageUploadGate{approved: make(chan struct{})}
		preflight.Go(func() {
			preflightErr = c.checkImageAccountReady(workCtx, requiredReady)
			if preflightErr != nil {
				stop(preflightErr)
				return
			}
			gate.approvedAt = time.Now()
			close(gate.approved)
		})
	} else {
		close(requiredReady)
	}
	ready := make(chan struct{})
	var cr chatRequirements
	uploads := make([]map[string]any, len(refs))
	// Keep at most one local conversion ahead. Only a successful confirmation
	// unlocks the next allocation; a failure cancels the waiting worker.
	uploadReady := make([]chan struct{}, max(1, len(refs)))
	uploadReady[0] = ready
	for i := 1; i < len(refs); i++ {
		uploadReady[i] = make(chan struct{})
	}
	upload := func(ctx context.Context, i int) error {
		data := refs[i]
		if !opts.DisableReferenceCompression {
			data = prepareWebImageReference(ctx, data)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-uploadReady[i]:
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		traceLogf(ctx, "│  ├─ step upload reference image %d/%d bytes=%d", i+1, len(refs), len(data))
		defer imageStage(ctx, "upload_ms")()
		up, err := c.uploadImageWithGate(ctx, data, fmt.Sprintf("image_%d", i+1), opts.UploadTimeout, gate)
		if err != nil {
			return setupResult(imageFailureAt(imageBeforeSubmit, "upload", err))
		}
		uploads[i] = up
		if i+1 < len(refs) {
			close(uploadReady[i+1])
		}
		return nil
	}
	// The conversation requires both the session check and all upload confirmations.
	err := parallelImageWork(workCtx, 1+min(1, len(refs)), 2, func(ctx context.Context, job int) error {
		if job == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			end := imageStage(ctx, "bootstrap_ms")
			err := opts.bootstrapCache.load(ctx, c)
			end()
			if err != nil {
				return setupResult(imageFailureAt(imageBeforeSubmit, "bootstrap", imageDeadline(err, "image_init_timeout", "初始化生图会话")))
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-requiredReady:
			}
			close(ready)
			defer imageStage(ctx, "requirements_ms")()
			cr, err = c.chatRequirements(ctx)
			return setupResult(imageFailureAt(imageBeforeSubmit, "requirements", imageDeadline(err, "image_init_timeout", "校验生图会话")))
		}
		err := parallelImageWork(ctx, len(refs), 2, upload)
		return imageDeadline(err, "image_upload_timeout", "上传参考图")
	})
	preflight.Wait()
	if cause := context.Cause(workCtx); imageAccessStopped(cause) {
		err = cause
	}
	// A late preflight error must not turn a setup denial into a retry.
	if preflightErr != nil && !imageAccessStopped(err) {
		return chatRequirements{}, nil, preflightErr
	}
	imageTimingFrom(ctx).add("attempts", 1)
	return cr, uploads, err
}

func (c *UpstreamClient) GenerateImage(ctx context.Context, prompt, model, size, resolution string, refs [][]byte, opts imageGenerationOptions) ([]upstreamImageResult, error) {
	opts = normalizeImageGenerationOptions(opts)
	c.imageConversationStarted = false
	traceLogf(ctx, "├─ image generation start model=%s size=%s resolution=%s refs=%d poll_timeout=%s poll_interval=%s initial_wait=%s", model, size, resolution, len(refs), opts.Timeout, opts.PollInterval, opts.PollInitialWait)
	if c.token == "" {
		return nil, errors.New("access token is required for image generation")
	}
	if isCodexImageRequest(model, resolution) {
		if opts.CheckAccount {
			if err := c.checkImageAccount(ctx); err != nil {
				return nil, err
			}
		}
		imageTimingFrom(ctx).add("attempts", 1)
		traceLogf(ctx, "│  ├─ route to Codex image path")
		defer imageStage(ctx, "codex_ms")()
		return c.GenerateCodexImage(ctx, buildImagePrompt(prompt, size), model, codexImageSize(size, resolution), refs)
	}
	brief := buildWebImagePrompt(prompt, resolution)
	endSetup := imageBreakdown(ctx, "web_setup_ms")
	cr, uploads, err := c.prepareWebImage(ctx, refs, opts)
	endSetup()
	if err != nil {
		return nil, imagePhaseFailure(imageBeforeSubmit, err)
	}
	var inputIDs []string
	for _, up := range uploads {
		inputIDs = append(inputIDs, strAny(up["file_id"], ""))
		if libraryID := strAny(up["library_file_id"], ""); libraryID != "" {
			inputIDs = append(inputIDs, libraryID)
		}
	}
	// A new attempt must prepare its own uploads. Only the pool authorizes retries.
	finalPrompt := webImageInstruction + "\n\n" + brief
	traceLogf(ctx, "│  ├─ step prepare image conversation")
	end := imageStage(ctx, "prepare_ms")
	conduit, err := c.prepareImage(ctx, model, cr, uploads...)
	end()
	if err != nil {
		return nil, imageFailureAt(imageBeforeSubmit, "prepare", imageDeadline(err, "image_prepare_timeout", "准备生图会话"))
	}
	if err := beginImageSubmission(ctx); err != nil {
		return nil, err
	}
	traceLogf(ctx, "│  ├─ step start image SSE conversation uploads=%d", len(uploads))
	c.imageConversationStarted = true
	end = imageStage(ctx, "submit_ms")
	streamCtx, finishSubmit := traceImageSubmit(ctx)
	opts.requestMessageID = uuid4()
	imageTimingFrom(ctx).add("submission_attempts", 1)
	resp, err := c.startImageMessage(streamCtx, opts.requestMessageID, finalPrompt, model, cr, conduit, uploads, size)
	finishSubmit()
	end()
	if err != nil {
		return nil, imageSubmitFailure(imageDeadline(err, "image_submit_timeout", "提交生图请求"))
	}
	return c.readImageTurn(ctx, resp.Body, prompt, inputIDs, opts)
}

// A pointer in the stream can start a download, but only the completed turn
// can select the result. Never query the conversation while reading SSE.
func (c *UpstreamClient) readImageTurn(ctx context.Context, body io.ReadCloser, prompt string, inputIDs []string, opts imageGenerationOptions) (results []upstreamImageResult, resultErr error) {
	defer func() { resultErr = imagePhaseFailure(imageSubmitted, resultErr) }()
	var cid, message string
	state := newUpstreamConversationState("", nil)
	var evidence webImageEvidence
	var early *sseImageDownload
	var pending imagePointer
	defer func() { early.stop() }()
	var streamDone, hadOutputPointer bool
	var upstreamUsage map[string]any
	eventCount := 0
	usageFields := map[string]bool{}
	traceUsage := traceEnabled()
	metrics := imageTimingFrom(ctx)
	endSSE := imageStage(ctx, "sse_ms")
	start := time.Now()
	streamClock := imageSSEClock{start: start, last: start, metrics: metrics}
	var final imageFinalSignal
	timedBody := &imageSSEBody{ReadCloser: body}
	var ready <-chan struct{}
	streamErr := scanImageSSE(ctx, timedBody, func(ev string) bool {
		if ev == "[DONE]" {
			streamDone = true
			return false
		}
		eventCount++
		if ev == `"v1"` {
			return true // SSE encoding marker, not a malformed event.
		}
		raw := updateImageState(ev, &cid, &message)
		if len(state.FileIDs)+len(state.SedimentIDs) > 0 && replacesStreamImage(raw, cid, state.MessageID) {
			state.FileIDs, state.SedimentIDs = nil, nil
			pending = imagePointer{}
		}
		if traceUsage && (strings.Contains(ev, "usage") || strings.Contains(ev, "token")) {
			collectImageUsageFields(raw, usageFields)
		}
		if current := findImageTokenUsage(raw, 0); current != nil {
			upstreamUsage = current
		}
		if meta, ok := state.applyDecoded(ev, raw); ok {
			if meta.ConversationID != "" {
				cid = meta.ConversationID
			}
			if meta.Delta != "" || state.Text != "" {
				message = state.Text
			}
		}
		evidence.observe(raw, state)
		state.FileIDs, state.SedimentIDs = excludeImageReferences(state.FileIDs, state.SedimentIDs, inputIDs)
		hadOutputPointer = hadOutputPointer || len(state.FileIDs)+len(state.SedimentIDs) != 0
		streamClock.observe(evidence.toolSeen, state.FileIDs, state.SedimentIDs)
		if early != nil {
			if state.Blocked || evidence.uncertain || !early.matches(cid, state.FileIDs, state.SedimentIDs) {
				early.discard(metrics)
			}
		} else if !state.Blocked && !evidence.uncertain && ctx.Err() == nil {
			if p, ok := firstStreamImage(state.FileIDs, state.SedimentIDs); ok {
				// A tool snapshot may precede the conversation ID.
				if streamImagePointer(raw, p) {
					pending = p
				}
				if cid != "" && pending == p {
					early = c.startSSEImageDownload(ctx, cid, p, opts.CompressRemotePNG)
				}
			}
		}
		ready = nil
		if final.observe(raw, state, early, opts.requestMessageID) && !evidence.uncertain && len(sandboxGIFPaths(message)) == 0 {
			if !final.reported {
				final.reported = true
				metrics.add("sse_final_signals", 1)
			}
			ready = early.done
		}
		return ctx.Err() == nil
	}, func() <-chan struct{} { return ready }, func() bool {
		ready = nil
		if early.err != nil || ctx.Err() != nil {
			return false
		}
		streamDone = true
		final.returned = true
		metrics.add("sse_early_returns", 1)
		return true
	})
	streamClock.finish(timedBody.longest)
	endSSE()
	streamEnd := time.Now()
	hasGIF := len(sandboxGIFPaths(message)) > 0
	if early != nil {
		final.record(metrics, streamEnd, streamDone, evidence.uncertain, hasGIF)
	}
	fileIDs, sedimentIDs := state.FileIDs, state.SedimentIDs
	if ctx.Err() != nil {
		return nil, imageDeadline(ctx.Err(), "image_generation_timeout", "等待上游生图结果")
	}
	if streamErr != nil && cid == "" && imageGenerationErrorDetails(streamErr).Timeout {
		return nil, &imageTimeoutError{code: "image_generation_timeout", message: "等待上游生图结果超时，请稍后重试", cause: streamErr}
	}
	if streamErr != nil && cid == "" && len(fileIDs)+len(sedimentIDs) == 0 {
		return nil, streamErr
	}
	fields := make([]string, 0, len(usageFields))
	for field := range usageFields {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	traceLogf(ctx, "│  ├─ image SSE usage diagnostic events=%d token_fields=%v usage_found=%t", eventCount, fields, upstreamUsage != nil)
	if state.Blocked {
		return nil, imageBlockedReply(message)
	}
	// GIFs created by the interpreter are separate sandbox attachments. Resolve
	// them before falling back to the static image previews in the same turn.
	if hasGIF && cid != "" {
		early.discard(metrics)
		early.stop()
		early = nil
		items, err := c.downloadConversationGIFs(ctx, cid, prompt, upstreamUsage)
		return items, imagePhaseFailure(imageDownloading, err)
	}
	conflictingTurn := final.rejected == "user_mismatch" || final.rejected == "conversation_changed" || final.rejected == "target_mismatch"
	cleanEnd := streamDone && streamErr == nil && !evidence.uncertain && !hadOutputPointer && !conflictingTurn
	opts.allowConfirmedTechRetry = cleanEnd && opts.requestMessageID != "" && cid != ""
	if cleanEnd && state.ToolInvoked == false && !evidence.toolSeen {
		if cid == "" || !imageProgressText.MatchString(normalizedImageReply(message)) {
			return nil, noImageToolResult(ctx, message)
		}
		// A progress reply can arrive before the tool metadata or attachment.
		metrics.add("sse_pending_reply", 1)
	}
	if cid != "" && (!streamDone || streamErr != nil) {
		// The last event may be a preview. Only the original conversation
		// can confirm completion after the transport was interrupted.
		fileIDs, sedimentIDs = nil, nil
		metrics.add("sse_recoveries", 1)
	}
	if early != nil {
		// An incomplete stream cannot confirm speculative bytes. Recover the
		// result from this conversation, never by submitting a new turn.
		if !streamDone || streamErr != nil || evidence.uncertain || state.ToolInvoked == false || state.TurnUseCase == "text" {
			fileIDs, sedimentIDs = nil, nil
		}
		if !early.matches(cid, fileIDs, sedimentIDs) {
			early.discard(metrics)
			early.stop()
			early = nil
		} else {
			early.streamEnd = streamEnd
		}
	}
	state.FileIDs, state.SedimentIDs = fileIDs, sedimentIDs
	data, count, err := c.downloadTurnImage(ctx, cid, message, state, opts, inputIDs, early, streamEnd)
	metrics.add("candidates", int64(count))
	if err != nil {
		if count > 0 {
			return nil, imagePhaseFailure(imageDownloading, err)
		}
		return nil, err
	}
	if len(data) == 0 {
		if message != "" {
			return nil, imageTextReplyFailure(message)
		}
		return nil, errNoImageGenerated
	}
	traceLogf(ctx, "└─ image generation done images=1")
	result := upstreamImageResult{Bytes: data, RevisedPrompt: prompt, Usage: upstreamUsage, candidateCount: count}
	if early != nil && early.used {
		result.preparedPNG, early.preparedPNG = early.preparedPNG, nil
		if result.preparedPNG != nil {
			result.preparedPNG.streamEnd = streamEnd
		}
	}
	return []upstreamImageResult{result}, nil
}

// Role-less patches and tool metadata can echo uploads under either scheme.
// Remove them before deciding that a result is ready, including on each poll.
func excludeImageReferences(files, sediments, inputs []string) ([]string, []string) {
	isInput := func(id string) bool { return id == "file_upload" || slices.Contains(inputs, id) }
	return slices.DeleteFunc(files, isInput), slices.DeleteFunc(sediments, isInput)
}

func (c *UpstreamClient) imageIDsAfterSSE(ctx context.Context, cid, message string, state *upstreamConversationState, fileIDs, sedimentIDs []string, opts imageGenerationOptions, inputIDs ...string) ([]string, []string, error) {
	fileIDs, sedimentIDs = excludeImageReferences(fileIDs, sedimentIDs, inputIDs)
	traceLogf(ctx, "│  ├─ image SSE result blocked=%t tool_invoked=%v turn_use_case=%q file_ids=%d sediment_ids=%d text_len=%d", state.Blocked, state.ToolInvoked, state.TurnUseCase, len(fileIDs), len(sedimentIDs), len(message))
	if state.Blocked {
		return nil, nil, imageBlockedReply(message)
	}
	if len(fileIDs) == 0 && len(sedimentIDs) == 0 && message != "" {
		if kind := classifyImageReply(message); kind.limit() || kind == replyPolicy {
			return nil, nil, imageTextReplyFailure(message)
		}
	}
	if cid != "" && len(fileIDs) == 0 && len(sedimentIDs) == 0 {
		f, a, err := c.pollTurnImageIDs(ctx, cid, opts, inputIDs, nil, nil)
		return f, a, imageDeadline(err, "image_poll_timeout", "查询生图结果")
	}
	if message != "" && len(fileIDs) == 0 && len(sedimentIDs) == 0 && (state.ToolInvoked == false || state.TurnUseCase == "text") {
		return nil, nil, imageTextReplyFailure(message)
	}
	return fileIDs, sedimentIDs, nil
}

func (c *UpstreamClient) prepareImage(ctx context.Context, model string, cr chatRequirements, uploads ...map[string]any) (string, error) {
	path := "/backend-api/f/conversation/prepare"
	c.imageTurnTrace = uuid4()
	timezone, timezoneOffset, _ := c.timezoneInfo()
	// Only the final conversation request carries the prompt.
	payload := map[string]any{
		"action": "next", "fork_from_shared_post": false, "parent_message_id": clientCreatedRoot,
		"model": c.imageModelSlug(model), "client_prepare_state": "success",
		"timezone_offset_min": timezoneOffset, "timezone": timezone,
		"conversation_mode": map[string]any{"kind": "primary_assistant"}, "system_hints": []string{"picture_v2"},
		"supports_buffering": true, "supported_encodings": []string{"v1"},
		"client_contextual_info": map[string]any{"app_name": "chatgpt.com"},
	}
	if len(uploads) != 0 {
		var types, ids []string
		for _, up := range uploads {
			types = append(types, strAny(up["mime_type"], ""))
			ids = append(ids, strAny(up["file_id"], ""))
		}
		types, ids = unique(types), unique(ids)
		if len(types) > 0 {
			sort.Strings(types)
			payload["attachment_mime_types"] = types
		}
		// Prepare accepts at most two IDs. The conversation still sends all files.
		if len(ids) > 0 && len(ids) <= 2 {
			payload["prepare_image_upload_ids"] = ids
		}
	}
	resp, err := c.postImageSetup(ctx, path, c.imageHeaders(path, cr, "", "*/*"), payload)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var data map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return "", fmt.Errorf("decode image prepare response: %w", err)
	}
	if value := data["error"]; value != nil {
		return "", fmt.Errorf("image prepare failed: %v", value)
	}
	if status := strAny(data["status"], ""); status != "" && status != "ok" && status != "success" {
		return "", fmt.Errorf("image prepare failed: status=%s", status)
	}
	// The upstream may acknowledge prepare without issuing a conduit token.
	// In that case the conversation request omits X-Conduit-Token.
	if _, exists := data["conduit_token"]; !exists && data["status"] == nil {
		return "", errors.New("invalid image prepare response")
	}
	return strAny(data["conduit_token"], ""), nil
}
func (c *UpstreamClient) startImage(ctx context.Context, prompt, model string, cr chatRequirements, conduit string, refs []map[string]any, sizes ...string) (*http.Response, error) {
	return c.startImageMessage(ctx, uuid4(), prompt, model, cr, conduit, refs, sizes...)
}

func (c *UpstreamClient) startImageMessage(ctx context.Context, messageID, prompt, model string, cr chatRequirements, conduit string, refs []map[string]any, sizes ...string) (*http.Response, error) {
	path := "/backend-api/f/conversation"
	timezone, timezoneOffset, _ := c.timezoneInfo()
	parts := []any{}
	attachments := []map[string]any{}
	for _, r := range refs {
		parts = append(parts, map[string]any{"content_type": "image_asset_pointer", "asset_pointer": "file-service://" + strAny(r["file_id"], ""), "width": r["width"], "height": r["height"], "size_bytes": r["file_size"]})
		attachment := map[string]any{"id": r["file_id"], "mime_type": r["mime_type"], "source": "local", "name": r["file_name"], "size": r["file_size"], "width": r["width"], "height": r["height"]}
		if libraryID := strAny(r["library_file_id"], ""); libraryID != "" {
			attachment["library_file_id"] = libraryID
		}
		attachments = append(attachments, attachment)
	}
	parts = append(parts, prompt)
	content := map[string]any{"content_type": "text", "parts": []string{prompt}}
	if len(refs) > 0 {
		content = map[string]any{"content_type": "multimodal_text", "parts": parts}
	}
	metadata := map[string]any{"developer_mode_connector_ids": []any{}, "selected_github_repos": []any{}, "selected_all_github_repos": false, "system_hints": []string{"picture_v2"}, "serialization_metadata": map[string]any{"render_format": "markdown", "custom_symbol_offsets": []any{}}}
	if len(sizes) > 0 {
		if settings := imageGenerationSettings(sizes[0]); settings != nil {
			metadata["image_generation_settings"] = settings
		}
	}
	if len(attachments) > 0 {
		metadata["attachments"] = attachments
	}
	payload := map[string]any{"action": "next", "messages": []any{map[string]any{"id": messageID, "author": map[string]any{"role": "user"}, "create_time": float64(time.Now().UnixNano()) / 1e9, "content": content, "metadata": metadata}}, "parent_message_id": clientCreatedRoot, "model": c.imageModelSlug(model), "client_prepare_state": "success", "timezone_offset_min": timezoneOffset, "timezone": timezone, "conversation_mode": map[string]any{"kind": "primary_assistant"}, "enable_message_followups": true, "system_hints": []string{"picture_v2"}, "supports_buffering": true, "supported_encodings": []string{"v1"}, "client_contextual_info": clientContext(), "paragen_cot_summary_display_override": "allow", "force_parallel_switch": "auto"}
	return c.do(ctx, http.MethodPost, path, c.imageHeaders(path, cr, conduit, "text/event-stream"), payload, true)
}

func (c *UpstreamClient) pollImageIDs(ctx context.Context, cid string, timeout, interval, initialWait time.Duration) ([]string, []string) {
	files, sediments, _ := c.pollImageIDsWithError(ctx, cid, timeout, interval, initialWait)
	return files, sediments
}

func (c *UpstreamClient) pollImageIDsWithError(ctx context.Context, cid string, timeout, interval, initialWait time.Duration, inputIDs ...string) ([]string, []string, error) {
	return c.pollTurnImageIDs(ctx, cid, imageGenerationOptions{Timeout: timeout, PollInterval: interval, PollInitialWait: initialWait}, inputIDs, nil, nil)
}

func waitImagePoll(ctx context.Context, delay time.Duration) error {
	defer imageBreakdown(ctx, "poll_wait_ms")()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
		return nil
	}
}

func (c *UpstreamClient) pollTurnImageIDs(ctx context.Context, cid string, opts imageGenerationOptions, inputs, pendingFiles, pendingAttachments []string) ([]string, []string, error) {
	opts = normalizeImageGenerationOptions(opts)
	traceLogf(ctx, "│  ├─ step poll final image tool records conversation=%s timeout=%s interval=%s", maskedValue(cid), opts.Timeout, opts.PollInterval)
	defer imageStage(ctx, "poll_ms")()
	timeout, interval, initialWait := opts.Timeout, opts.PollInterval, opts.PollInitialWait
	deadline := time.Now().Add(timeout)
	pollCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	metrics := imageTimingFrom(ctx)
	if initialWait > 0 {
		initialWait = min(initialWait, time.Until(deadline))
		traceLogf(ctx, "│  │  image poll initial wait %s", initialWait)
		if err := waitImagePoll(pollCtx, initialWait); err != nil {
			return nil, nil, err
		}
	}
	consecutiveErrors := 0
	var terminal imagePollTerminal
	for time.Now().Before(deadline) {
		if err := pollCtx.Err(); err != nil {
			return nil, nil, err
		}
		metrics.add("poll_requests", 1)
		endQuery := imageBreakdown(ctx, "poll_conversation_ms")
		conv, err := c.getConversation(pollCtx, cid)
		endQuery()
		wait := interval
		if err == nil {
			consecutiveErrors = 0
			if id := strAny(conv["conversation_id"], ""); id != "" && id != cid {
				metrics.pollState("poll_invalid_response")
				return nil, nil, errors.New("image poll returned a different conversation")
			}
			var shape string
			conv, shape = imagePollView(conv)
			metrics.add(shape, 1)
		}
		if err == nil && imagePollWrongTurn(conv, opts.requestMessageID) {
			terminal = imagePollTerminal{}
			metrics.pollState("poll_wrong_turn")
		} else if err == nil {
			messages := imageTurnMessages(conv)
			var evidence webImageEvidence
			evidence.observeTurn(conv, messages)
			if evidence.blocked {
				metrics.pollState("poll_blocked")
				return nil, nil, imageBlockedReply(imagePollAssistantText(conv))
			}
			f, s := turnImageIDs(messages)
			f, s = excludeImageReferences(f, s, inputs)
			traceLogf(ctx, "│  │  image poll extracted file_ids=%d sediment_ids=%d", len(f), len(s))
			if len(f) > 0 || len(s) > 0 {
				metrics.pollState("poll_found")
				return f, s, nil
			}
			if text := imagePollAssistantText(conv); text != "" {
				kind := classifyImageReply(text)
				if kind == replyPolicy {
					metrics.pollState("poll_blocked")
					return nil, nil, imageBlockedReply(text)
				}
				if kind.limit() && strAny(conv["async_status"], "") == "" && !evidence.toolSeen {
					metrics.pollState("poll_" + string(kind))
					return nil, nil, &imageTextReplyError{message: text, kind: kind}
				}
			}
			// A conversation snapshot can lag behind the SSE. Retry its original
			// IDs only if this turn has not published replacements or a rejection.
			if len(pendingFiles)+len(pendingAttachments) > 0 {
				metrics.pollState("poll_pending_download")
				return pendingFiles, pendingAttachments, nil
			}
			if err := terminal.check(pollCtx, c, cid, opts.requestMessageID, conv); err != nil {
				if opts.allowConfirmedTechRetry && imageReplyOf(err) == replyTechnical {
					return nil, nil, imagePhaseFailure(imageFailedTurn, err)
				}
				return nil, nil, err
			}
		} else {
			terminal = imagePollTerminal{}
			metrics.pollState("poll_errors")
			traceLogf(ctx, "│  │  image poll conversation failed: %v", err)
			var statusErr *upstreamStatusError
			if errors.As(err, &statusErr) && statusErr.StatusCode != 404 && statusErr.StatusCode != 429 && (statusErr.StatusCode < 500 || statusErr.StatusCode > 599) {
				return nil, nil, err
			}
			consecutiveErrors++
			wait = imagePollRetryDelay(interval, consecutiveErrors, err)
			jitterMax := min(wait/10, 500*time.Millisecond)
			if jitterMax > 0 {
				wait += time.Duration(rand.Int63n(int64(jitterMax)))
			}
			traceLogf(ctx, "│  │  image poll retry after %s", wait)
			if pollCtx.Err() != nil {
				return nil, nil, pollCtx.Err()
			}
		}
		remaining := time.Until(deadline)
		if remaining < wait {
			wait = remaining
		}
		if wait <= 0 {
			break
		}
		if err := waitImagePoll(pollCtx, wait); err != nil {
			return nil, nil, err
		}
	}
	traceLogf(ctx, "│  └─ image poll timed out conversation=%s timeout=%s", maskedValue(cid), timeout)
	return nil, nil, context.DeadlineExceeded
}

func imagePollRetryDelay(interval time.Duration, failures int, err error) time.Duration {
	if interval <= 0 {
		interval = 4 * time.Second
	}
	delay := interval
	for i := 1; i < failures && delay < 16*time.Second; i++ {
		delay = min(delay*2, 16*time.Second)
	}
	var statusErr *upstreamStatusError
	if errors.As(err, &statusErr) {
		delay = max(delay, statusErr.RetryAfter)
	}
	return delay
}

func (c *UpstreamClient) getConversation(ctx context.Context, cid string) (map[string]any, error) {
	path := "/backend-api/conversation/" + cid
	resp, err := c.do(ctx, http.MethodGet, path, map[string]string{"Accept": "application/json"}, nil, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var data map[string]any
	err = json.NewDecoder(resp.Body).Decode(&data)
	return data, err
}
func (c *UpstreamClient) resolveImageURLs(ctx context.Context, cid string, fileIDs, sedimentIDs []string) ([]string, error) {
	urls := []string{}
	seen := map[string]bool{}
	resolved := map[string]bool{}
	var firstErr error
	// Some streams include a file ID under sediment:// but omit the conversation.
	if cid == "" {
		for _, id := range sedimentIDs {
			if strings.HasPrefix(id, "file_") || strings.HasPrefix(id, "file-") {
				fileIDs = append(fileIDs, id)
			}
		}
	}
	for _, id := range unique(fileIDs) {
		if id == "" || id == "file_upload" {
			continue
		}
		path := "/backend-api/files/" + id + "/download"
		u, err := c.imageDownloadURL(ctx, path)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		resolved[id] = true
		if u != "" && !seen[u] {
			seen[u] = true
			urls = append(urls, u)
		}
	}
	if cid != "" {
		for _, id := range unique(sedimentIDs) {
			if resolved[id] || id == "file_upload" {
				continue
			}
			path := "/backend-api/conversation/" + cid + "/attachment/" + id + "/download"
			u, err := c.imageDownloadURL(ctx, path)
			var status *upstreamStatusError
			if errors.As(err, &status) && status.StatusCode == 404 && strings.HasPrefix(id, "file_") && !slices.Contains(fileIDs, id) {
				u, err = c.imageDownloadURL(ctx, "/backend-api/files/"+id+"/download")
			}
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if u != "" && !seen[u] {
				seen[u] = true
				urls = append(urls, u)
			}
		}
	}
	if len(urls) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return urls, nil
}

func (c *UpstreamClient) imageDownloadURL(ctx context.Context, path string) (string, error) {
	for attempt := 0; attempt < 2; attempt++ {
		resp, err := c.do(ctx, http.MethodGet, path, map[string]string{"Accept": "application/json"}, nil, false)
		if err == nil {
			var data map[string]any
			err = json.NewDecoder(resp.Body).Decode(&data)
			resp.Body.Close()
			if errors.Is(err, io.EOF) && (resp.StatusCode == 202 || resp.StatusCode == 204) {
				err = errImageURLNotReady
			}
			if err == nil {
				if u := strings.TrimSpace(strAny(data["download_url"], strAny(data["url"], ""))); u != "" {
					return u, nil
				}
				err = fmt.Errorf("%s: %w", path, errImageURLNotReady)
			}
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		var statusErr *upstreamStatusError
		if attempt == 1 || (errors.As(err, &statusErr) && statusErr.StatusCode != 404 && statusErr.StatusCode != 429 && (statusErr.StatusCode < 500 || statusErr.StatusCode > 599)) {
			return "", err
		}
		traceLogf(ctx, "│  │  image download URL retry path=%s error=%v", path, err)
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return "", errors.New("image download URL unavailable")
}

type imageDownloadStatusError struct {
	StatusCode int
	Body       string
	RetryAfter time.Duration
}

func (e *imageDownloadStatusError) Error() string {
	return fmt.Sprintf("download failed: status=%d body=%.100s", e.StatusCode, e.Body)
}

func (c *UpstreamClient) download(ctx context.Context, u string) ([]byte, error) {
	return c.downloadLimited(ctx, u, 0)
}

func (c *UpstreamClient) downloadLimited(ctx context.Context, u string, limit int64) ([]byte, error) {
	for attempt := 0; attempt < 3; attempt++ {
		data, err := c.downloadOnceLimited(ctx, u, limit)
		if err == nil || errors.Is(err, errSSEImageTooLarge) {
			return data, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var statusErr *imageDownloadStatusError
		if errors.As(err, &statusErr) && statusErr.StatusCode != 429 && (statusErr.StatusCode < 500 || statusErr.StatusCode > 599) {
			return nil, err
		}
		if attempt == 2 {
			return nil, err
		}
		wait := time.Duration(1<<attempt) * time.Second
		if statusErr != nil {
			if statusErr.RetryAfter > 30*time.Second {
				return nil, err
			}
			wait = max(wait, statusErr.RetryAfter)
		}
		traceLogf(ctx, "│  │  image download retry attempt=%d wait=%s", attempt+2, wait)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
	return nil, errors.New("image download failed")
}

func (c *UpstreamClient) downloadOnce(ctx context.Context, u string) ([]byte, error) {
	return c.downloadOnceLimited(ctx, u, 0)
}

func (c *UpstreamClient) downloadOnceLimited(ctx context.Context, u string, limit int64) ([]byte, error) {
	traceLogf(ctx, "│  ├─ download request %s", safeURLForLog(u))
	start := time.Now()
	parsedURL, err := url.Parse(u)
	if err != nil {
		return nil, err
	}
	if !parsedURL.IsAbs() {
		base, _ := url.Parse(chatGPTBaseURL)
		parsedURL = base.ResolveReference(parsedURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedURL.String(), nil)
	if err != nil {
		return nil, err
	}
	if parsedURL.Scheme == "https" && strings.EqualFold(parsedURL.Host, "chatgpt.com") {
		req.Header.Set("User-Agent", c.userAgent)
		req.Header.Set("Accept", "image/avif,image/webp,image/apng,image/*,*/*;q=0.8")
		req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
		req.Header.Set("Referer", chatGPTBaseURL+"/")
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		req.Header[http.HeaderOrderKey] = []string{"user-agent", "accept", "accept-language", "referer", "authorization"}
	}
	endHeaders := imageBreakdown(ctx, "download_headers_ms")
	resp, err := c.client.Do(req)
	endHeaders()
	if err != nil {
		traceLogf(ctx, "│  └─ download failed duration=%s url=%s", traceHTTPDuration(start), safeURLForLog(u))
		return nil, &imageDownloadTransportError{cause: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		traceLogf(ctx, "│  └─ download response status=%d duration=%s body=%s", resp.StatusCode, traceHTTPDuration(start), truncateText(string(b), 200))
		return nil, &imageDownloadStatusError{StatusCode: resp.StatusCode, Body: string(b), RetryAfter: retryAfterDuration(resp.Header.Get("Retry-After"), time.Now())}
	}
	defer imageBreakdown(ctx, "download_body_ms")()
	var body io.Reader = resp.Body
	if limit > 0 {
		if resp.ContentLength > limit {
			return nil, errSSEImageTooLarge
		}
		body = io.LimitReader(body, limit+1)
	}
	// Most full-size images have a known length. Avoid successive buffer
	// copies, but never preallocate an arbitrary server-provided size.
	var data []byte
	if size := resp.ContentLength; size > 0 && size <= 8<<20 {
		buf := bytes.NewBuffer(make([]byte, 0, int(size)+bytes.MinRead))
		_, err = buf.ReadFrom(body)
		data = buf.Bytes()
	} else {
		data, err = io.ReadAll(body)
	}
	if limit > 0 && int64(len(data)) > limit {
		return nil, errSSEImageTooLarge
	}
	traceLogf(ctx, "│  └─ download ok status=%d bytes=%d duration=%s", resp.StatusCode, len(data), traceHTTPDuration(start))
	if err == nil && len(data) == 0 {
		return nil, errors.New("download failed: empty response")
	}
	return data, err
}
func (c *UpstreamClient) DeleteConversation(ctx context.Context, cid string) {
	cid = strings.TrimSpace(cid)
	if cid == "" || c.token == "" {
		return
	}
	path := "/backend-api/conversation/" + cid
	resp, err := c.do(ctx, http.MethodPatch, path, map[string]string{"Content-Type": "application/json", "Accept": "application/json"}, map[string]any{"is_visible": false}, false)
	if err == nil && resp != nil {
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
}

func (c *UpstreamClient) ListModels(ctx context.Context) (map[string]any, error) {
	if err := c.bootstrap(ctx); err != nil {
		return nil, err
	}
	path := "/backend-api/models?history_and_training_disabled=false"
	route := "/backend-api/models"
	if c.token == "" {
		path = "/backend-anon/models?iim=false&is_gizmo=false"
		route = "/backend-anon/models"
	}
	resp, err := c.do(ctx, http.MethodGet, path, map[string]string{"Accept": "application/json", "X-OpenAI-Target-Path": route, "X-OpenAI-Target-Route": route}, nil, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	data := []map[string]any{}
	if models, ok := payload["models"].([]any); ok {
		for _, raw := range models {
			if m, ok := raw.(map[string]any); ok {
				slug := strings.TrimSpace(strAny(m["slug"], ""))
				if slug != "" && !seen[slug] {
					seen[slug] = true
					data = append(data, map[string]any{"id": slug, "object": "model", "created": intAny(m["created"], 0), "owned_by": strAny(m["owned_by"], "chatgpt"), "permission": []any{}, "root": slug, "parent": nil})
				}
			}
		}
	}
	for _, slug := range append(append([]string{}, webImageModels...), "codex-gpt-image-2") {
		if !seen[slug] {
			data = append(data, map[string]any{"id": slug, "object": "model", "created": time.Now().Unix(), "owned_by": "chatgpt2api-go", "permission": []any{}, "root": slug, "parent": nil})
		}
	}
	sort.Slice(data, func(i, j int) bool { return strAny(data[i]["id"], "") < strAny(data[j]["id"], "") })
	return map[string]any{"object": "list", "data": data}, nil
}

const (
	accountMePath    = "/backend-api/me"
	accountCheckPath = "/backend-api/accounts/check/v4-2023-04-27"
)

func accountCheckHeaders() map[string]string {
	return map[string]string{"Accept": "application/json", "X-OpenAI-Target-Path": accountCheckPath, "X-OpenAI-Target-Route": accountCheckPath}
}

func (c *UpstreamClient) accountCheckURL() string {
	_, offset, _ := c.timezoneInfo()
	return fmt.Sprintf("%s?timezone_offset_min=%d", accountCheckPath, offset)
}

func (c *UpstreamClient) GetUserInfo(ctx context.Context) (Account, error) {
	return c.getAccountSnapshot(ctx, nil)
}

// Imports run after the initial commit in the bounded refresh worker pool.
// Known emails need no profile request. The optional plan shares the same
// optimistic write as quota, so a late reply cannot undo a newer edit.
func (c *UpstreamClient) getImportSnapshot(ctx context.Context, a Account) (Account, error) {
	return c.getAccountSnapshot(ctx, &a)
}

func (c *UpstreamClient) getAccountSnapshot(ctx context.Context, imported *Account) (Account, error) {
	if c.token == "" {
		return Account{}, errors.New("access_token is required")
	}
	var me, accountPayload map[string]any
	var meErr, accountErr error
	if imported == nil || imported.Email == nil {
		me, meErr = c.getAccountJSON(ctx, accountMePath, map[string]string{"Accept": "application/json"})
	}
	acc, initErr := c.getImageQuota(ctx)
	workspace := c.accountID
	if imported == nil {
		accountPayload, accountErr = c.getAccountJSON(ctx, c.accountCheckURL(), accountCheckHeaders())
	} else {
		acc.DefaultModelSlug = nil
		workspace = firstNonEmpty(ptrString(imported.AccountID), workspace)
		if meErr == nil && initErr == nil && !imported.Status.protected() {
			// Reserve time for the required quota write even if the plan endpoint stalls.
			deadline := time.Now().Add(3 * time.Second)
			if end, ok := ctx.Deadline(); ok && end.Add(-time.Second).Before(deadline) {
				deadline = end.Add(-time.Second)
			}
			if time.Until(deadline) > 0 {
				planCtx, cancel := context.WithDeadline(ctx, deadline)
				payload, err := c.getJSON(planCtx, http.MethodGet, c.accountCheckURL(), accountCheckHeaders(), nil)
				if err == nil && planCtx.Err() == nil {
					accountPayload = payload
				}
				cancel()
			}
		}
	}
	checks := []struct {
		path string
		err  error
	}{
		{"GET " + accountMePath, meErr},
		{"POST /backend-api/conversation/init", initErr},
		{"GET " + accountCheckPath, accountErr},
	}
	// An explicit account decision on any endpoint outweighs a generic
	// authentication error or an unavailable optional plan endpoint.
	var identityErr, authErr error
	for _, check := range checks {
		switch accountErrorReason(check.err) {
		case reasonDeactivated:
			return Account{}, fmt.Errorf("%s: %w", check.path, check.err)
		case reasonIdentity:
			identityErr = fmt.Errorf("%s: %w", check.path, check.err)
		case reasonAuth:
			authErr = fmt.Errorf("%s: %w", check.path, check.err)
		}
	}
	if identityErr != nil {
		return Account{}, identityErr
	}
	if authErr != nil {
		return Account{}, withAccountCheckDetails(authErr, meErr, initErr, accountErr)
	}
	for _, check := range checks {
		if check.err != nil && check.path != "GET "+accountCheckPath {
			return Account{}, fmt.Errorf("%s: %w", check.path, check.err)
		}
	}
	entry := accountPlanEntry(accountPayload, workspace)
	acct, _ := entry["account"].(map[string]any)
	if id := strings.TrimSpace(strAny(acct["account_id"], "")); workspace == "" && id != "" {
		acc.AccountID = &id
	}
	if plan, ok := acct["plan_type"].(string); ok && strings.TrimSpace(plan) != "" {
		acc.Type = normalizeAccountType(plan)
	}
	acc.AccessToken, acc.SourceType = c.token, "web"
	if imported == nil || imported.Email == nil && entry != nil {
		acc.TrialState, acc.TrialPromoID, acc.TrialPromoLabel = parseAccountTrial(entry)
		acc.TrialCheckedAt = nowISO()
	}
	if e := strAny(me["email"], ""); e != "" {
		acc.Email = &e
	}
	if uid := strAny(me["id"], ""); uid != "" {
		acc.UserID = &uid
	}
	return acc, nil
}

func accountPlanEntry(payload map[string]any, workspace string) map[string]any {
	accounts, _ := payload["accounts"].(map[string]any)
	// Some replies key entries by workspace, others expose only account_id.
	// Never borrow another workspace's plan for an explicit selection.
	var fallback, subscribed map[string]any
	var fallbackKey, subscribedKey string
	for key, raw := range accounts {
		entry, _ := raw.(map[string]any)
		account, _ := entry["account"].(map[string]any)
		id, _ := account["account_id"].(string)
		id = strings.TrimSpace(id)
		if workspace != "" {
			if key == workspace && (id == "" || id == workspace) {
				return entry
			}
			if id == workspace && (fallback == nil || key < fallbackKey) {
				fallback, fallbackKey = entry, key
			}
			continue
		}
		plan, _ := account["plan_type"].(string)
		plan = strings.TrimSpace(plan)
		if plan == "" {
			continue
		}
		if key == "default" {
			return entry
		}
		if fallback == nil || key < fallbackKey {
			fallback, fallbackKey = entry, key
		}
		entitlement, _ := entry["entitlement"].(map[string]any)
		if !strings.EqualFold(plan, "free") && entitlement["has_active_subscription"] == true && (subscribed == nil || key < subscribedKey) {
			subscribed, subscribedKey = entry, key
		}
	}
	if subscribed != nil {
		return subscribed
	}
	if fallback == nil && workspace == "" {
		fallback, _ = accounts["default"].(map[string]any)
	}
	return fallback
}

func (c *UpstreamClient) getImageQuota(ctx context.Context) (Account, error) {
	_, offset, _ := c.timezoneInfo()
	initPayload, err := c.getJSON(ctx, http.MethodPost, "/backend-api/conversation/init", map[string]string{"Content-Type": "application/json", "Accept": "application/json"}, map[string]any{"gizmo_id": nil, "requested_default_model": nil, "conversation_id": nil, "timezone_offset_min": offset})
	if err != nil {
		return Account{}, err
	}
	quota, restoreAt, quotaUnknown, limits := 0, "", true, []map[string]any{}
	if arr, ok := initPayload["limits_progress"].([]any); ok {
		for _, item := range arr {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			limits = append(limits, m)
			if strAny(m["feature_name"], "") == "image_gen" {
				remaining, valid := m["remaining"].(float64)
				if !valid || remaining < 0 || float64(int(remaining)) != remaining {
					continue
				}
				quota = int(remaining)
				restoreAt = strAny(m["reset_after"], strAny(m["resets_at"], ""))
				quotaUnknown = false
			}
		}
	}
	// A balance of zero makes this identity ineligible for image dispatch.
	// It is not a rejection of an actual request.
	acc := Account{Status: AccountActive, Quota: quota, InitialQuota: quota, ImageQuotaUnknown: quotaUnknown, LimitsProgress: limits, QuotaCheckedAt: nowISO()}
	if defaultModel := strAny(initPayload["default_model_slug"], ""); defaultModel != "" {
		acc.DefaultModelSlug = &defaultModel
	}
	if restoreAt != "" {
		acc.RestoreAt = &restoreAt
		acc.RateLimitResetAt = &restoreAt
	}
	return acc, nil
}

func parseAccountTrial(entry map[string]any) (state, promoID, label string) {
	account, ok := entry["account"].(map[string]any)
	if !ok {
		return "unknown", "", ""
	}
	plan := strings.ToLower(strings.TrimSpace(strAny(account["plan_type"], "")))
	entitlement, _ := entry["entitlement"].(map[string]any)
	subscription := strings.ToLower(strings.TrimSpace(strAny(entitlement["subscription_plan"], "")))
	if (plan != "" && plan != "free") || (subscription != "" && subscription != "chatgptfreeplan") {
		return "subscribed", "", "已订阅"
	}
	campaigns, _ := entry["eligible_promo_campaigns"].(map[string]any)
	var labels []string
	state, label = "not-eligible", "无优惠"
	for _, product := range []string{"plus", "team", "business"} {
		campaign, ok := campaigns[product].(map[string]any)
		if !ok {
			continue
		}
		id := strings.TrimSpace(strAny(campaign["id"], ""))
		if id == "" {
			if promoID == "" {
				state, label = "unknown", ""
			}
			continue
		}
		kind, description := trialCampaignLabel(id, campaign)
		if product != "plus" {
			description = "Team " + description
		}
		if len(labels) == 1 && product != "plus" && !strings.HasPrefix(labels[0], "Team ") {
			labels[0] = "Plus " + labels[0]
		}
		labels = append(labels, description)
		if promoID == "" || (kind == "eligible" && state != "eligible") {
			state, promoID = kind, id
		}
		if product != "plus" {
			break // team and business represent the same product.
		}
	}
	if len(labels) > 0 {
		label = strings.Join(labels, " · ")
	}
	return state, promoID, label
}

func trialCampaignLabel(id string, campaign map[string]any) (string, string) {
	switch id {
	case "plus-1-month-free", "team-1-month-free", "business-1-month-free":
		return "eligible", "一个月免费"
	}
	metadata, _ := campaign["metadata"].(map[string]any)
	discount, _ := metadata["discount"].(map[string]any)
	duration, _ := metadata["duration"].(map[string]any)
	percentage := intAny(discount["percentage"], -1)
	periods := intAny(duration["num_periods"], 0)
	if percentage > 0 && percentage <= 100 && periods > 0 {
		if percentage == 100 && periods == 1 {
			return "eligible", "一个月免费"
		}
		return "discount", fmt.Sprintf("%d个月%g折", periods, 10-float64(percentage)/10)
	}
	return "discount", "优惠券"
}

func (c *UpstreamClient) getAccountJSON(ctx context.Context, path string, headers map[string]string) (map[string]any, error) {
	var data map[string]any
	err := runAccountNetworkRetry(ctx, "GET "+strings.Split(path, "?")[0], func() error {
		var err error
		data, err = c.getJSON(ctx, http.MethodGet, path, headers, nil)
		return err
	}, nil, func(context.Context) error {
		if closer, ok := c.client.(interface{ CloseIdleConnections() }); ok {
			closer.CloseIdleConnections()
		}
		return nil
	})
	return data, err
}

func (c *UpstreamClient) getJSON(ctx context.Context, method, path string, headers map[string]string, body any) (map[string]any, error) {
	resp, err := c.do(ctx, method, path, headers, body, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var data map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, err
	}
	return data, nil
}

// Parse on the consumer's goroutine. A return on an error event or [DONE]
// stops reading immediately, even if the response has more buffered events.
func parseSSE(r io.Reader) iter.Seq[string] {
	return func(yield func(string) bool) { _ = scanSSE(r, yield) }
}

func scanSSE(r io.Reader, yield func(string) bool) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var parts []string
	for scanner.Scan() {
		line := scanner.Text()
		if data, ok := strings.CutPrefix(line, "data:"); ok {
			parts = append(parts, strings.TrimSpace(data))
		} else if strings.TrimSpace(line) == "" && len(parts) > 0 {
			if !yield(strings.Join(parts, "\n")) {
				return nil
			}
			parts = nil
		}
	}
	if len(parts) > 0 {
		yield(strings.Join(parts, "\n"))
	}
	return scanner.Err()
}

func normalizeChatGPTInternalMarkup(text string) string {
	if !strings.ContainsRune(text, '') {
		return text
	}
	var b strings.Builder
	for i := 0; i < len(text); {
		start := strings.IndexRune(text[i:], '')
		if start < 0 {
			b.WriteString(text[i:])
			break
		}
		start += i
		b.WriteString(text[i:start])
		end := strings.IndexRune(text[start:], '')
		if end < 0 {
			break
		}
		end += start
		b.WriteString(readableChatGPTInternalMark(text[start+len("") : end]))
		i = end + len("")
	}
	return b.String()
}

func readableChatGPTInternalMark(inner string) string {
	kind, payload, ok := strings.Cut(inner, "")
	if !ok {
		return ""
	}
	switch strings.TrimSpace(kind) {
	case "entity":
		return readableChatGPTEntity(payload)
	case "cite":
		return ""
	default:
		return ""
	}
}

func readableChatGPTEntity(payload string) string {
	payload = strings.TrimSpace(payload)
	payload = leadingJSONArray(payload)
	var parts []string
	if payload == "" || json.Unmarshal([]byte(payload), &parts) != nil || len(parts) == 0 {
		return ""
	}
	if len(parts) > 1 && isChatGPTEntityType(parts[0]) {
		parts = parts[1:]
	}
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, " - ")
}

func leadingJSONArray(text string) string {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "[") {
		return ""
	}
	inString := false
	escaped := false
	depth := 0
	for i, r := range text {
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if r == '\\' {
				escaped = true
				continue
			}
			if r == '"' {
				inString = false
			}
			continue
		}
		switch r {
		case '"':
			inString = true
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return text[:i+1]
			}
		}
	}
	return ""
}

func isChatGPTEntityType(value string) bool {
	value = strings.TrimSpace(strings.ToLower(value))
	if value == "" || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if (r < 'a' || r > 'z') && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

func assistantDelta(payload string, current *string) string {
	state := newUpstreamConversationState("", nil)
	state.Text = *current
	state.CleanText = *current
	meta, ok := state.Apply(payload)
	*current = state.Text
	if !ok {
		return ""
	}
	return meta.Delta
}

type upstreamConversationState struct {
	Text            string
	CleanText       string
	HistoryText     string
	HistoryMessages []string
	HistoryIndex    int
	ConversationID  string
	MessageID       string
	CurrentNode     string
	Blocked         bool
	ToolInvoked     any
	TurnUseCase     string
	FileIDs         []string
	SedimentIDs     []string
}

func newUpstreamConversationState(historyText string, historyMessages []string) *upstreamConversationState {
	return &upstreamConversationState{HistoryText: historyText, HistoryMessages: historyMessages}
}

func (s *upstreamConversationState) Apply(payload string) (UpstreamTextEvent, bool) {
	return s.applyDecoded(payload, decodeConversationEvent(payload))
}

func decodeConversationEvent(payload string) map[string]any {
	var ev map[string]any
	if json.Unmarshal([]byte(payload), &ev) != nil {
		return nil
	}
	return ev
}

func (s *upstreamConversationState) applyDecoded(payload string, ev map[string]any) (UpstreamTextEvent, bool) {
	if ev == nil {
		s.mergeMeta(recoverConversationMeta(payload))
		meta := s.snapshotMeta()
		return meta, meta.ConversationID != "" || meta.MessageID != "" || meta.CurrentNode != ""
	}
	s.updateState(ev)
	if s.HistoryIndex < len(s.HistoryMessages) && eventAssistantText(ev, s.HistoryText) == s.HistoryMessages[s.HistoryIndex] {
		s.HistoryIndex++
		s.Text = ""
		s.CleanText = ""
		return s.snapshotMeta(), false
	}
	next := assistantTextWithHistory(ev, s.Text, s.HistoryText)
	if next == s.Text {
		meta := s.snapshotMeta()
		return meta, meta.ConversationID != "" || meta.MessageID != "" || meta.CurrentNode != "" || len(meta.FileIDs) > 0 || len(meta.SedimentIDs) > 0 || meta.Blocked || meta.ToolInvoked != nil || meta.TurnUseCase != ""
	}
	s.Text = next
	clean := normalizeChatGPTInternalMarkup(next)
	delta := ""
	if strings.HasPrefix(clean, s.CleanText) {
		delta = clean[len(s.CleanText):]
	} else {
		delta = clean
	}
	s.CleanText = clean
	meta := s.snapshotMeta()
	meta.Delta = delta
	return meta, delta != "" || meta.ConversationID != "" || meta.MessageID != "" || meta.CurrentNode != ""
}

func (s *upstreamConversationState) mergeMeta(meta UpstreamTextEvent) {
	if meta.ConversationID != "" {
		s.ConversationID = meta.ConversationID
	}
	if meta.MessageID != "" {
		s.MessageID = meta.MessageID
	}
	if meta.CurrentNode != "" {
		s.CurrentNode = meta.CurrentNode
	}
}

func (s *upstreamConversationState) snapshotMeta() UpstreamTextEvent {
	return UpstreamTextEvent{ConversationID: s.ConversationID, MessageID: s.MessageID, CurrentNode: s.CurrentNode, FileIDs: append([]string{}, s.FileIDs...), SedimentIDs: append([]string{}, s.SedimentIDs...), Blocked: s.Blocked, ToolInvoked: s.ToolInvoked, TurnUseCase: s.TurnUseCase}
}

func (s *upstreamConversationState) updateState(ev map[string]any) {
	meta := upstreamTextMetaFromMap(ev)
	s.mergeMeta(meta)
	f, sed := imageEventIDs(ev, s.ToolInvoked == true)
	if len(f) > 0 {
		s.FileIDs = unique(append(s.FileIDs, f...))
	}
	if len(sed) > 0 {
		s.SedimentIDs = unique(append(s.SedimentIDs, sed...))
	}
	if strAny(ev["type"], "") == "moderation" {
		if moderation, ok := ev["moderation_response"].(map[string]any); ok && boolAny(moderation["blocked"], false) {
			s.Blocked = true
		}
	}
	if strAny(ev["type"], "") == "server_ste_metadata" {
		if metadata, ok := ev["metadata"].(map[string]any); ok {
			if v, exists := metadata["tool_invoked"]; exists {
				if _, ok := v.(bool); ok {
					s.ToolInvoked = v
				}
			}
			if value := strings.TrimSpace(strAny(metadata["turn_use_case"], "")); value != "" {
				s.TurnUseCase = value
			}
		}
	}
}

var (
	conversationIDPattern = regexp.MustCompile(`"conversation_id"\s*:\s*"([^"]+)"`)
	messageIDPattern      = regexp.MustCompile(`"message_id"\s*:\s*"([^"]+)"`)
	currentNodePattern    = regexp.MustCompile(`"current_node"\s*:\s*"([^"]+)"`)
)

func recoverConversationMeta(payload string) UpstreamTextEvent {
	meta := UpstreamTextEvent{}
	if m := conversationIDPattern.FindStringSubmatch(payload); len(m) > 1 {
		meta.ConversationID = m[1]
	}
	if m := messageIDPattern.FindStringSubmatch(payload); len(m) > 1 {
		meta.MessageID = m[1]
	}
	if m := currentNodePattern.FindStringSubmatch(payload); len(m) > 1 {
		meta.CurrentNode = m[1]
	}
	return meta
}

func upstreamTextMetaFromMap(ev map[string]any) UpstreamTextEvent {
	meta := UpstreamTextEvent{}
	for _, cand := range []any{ev, ev["v"]} {
		m, ok := cand.(map[string]any)
		if !ok {
			continue
		}
		if v := strings.TrimSpace(strAny(m["conversation_id"], "")); v != "" {
			meta.ConversationID = v
		}
		if v := strings.TrimSpace(strAny(m["current_node"], "")); v != "" {
			meta.CurrentNode = v
		}
		if msg, ok := m["message"].(map[string]any); ok {
			if v := strings.TrimSpace(strAny(msg["id"], "")); v != "" {
				meta.MessageID = v
			}
		}
	}
	return meta
}

func assistantTextFrom(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	return assistantTextFromMap(m)
}

func assistantTextFromMap(m map[string]any) string {
	for _, cand := range []any{m, m["v"]} {
		cm, ok := cand.(map[string]any)
		if !ok {
			continue
		}
		msg, ok := cm["message"].(map[string]any)
		if !ok {
			continue
		}
		author, _ := msg["author"].(map[string]any)
		if strAny(author["role"], "") != "assistant" {
			continue
		}
		content, _ := msg["content"].(map[string]any)
		parts, ok := content["parts"].([]any)
		if !ok {
			continue
		}
		b := strings.Builder{}
		for _, p := range parts {
			if s, ok := p.(string); ok {
				b.WriteString(s)
			}
		}
		if b.Len() > 0 {
			return b.String()
		}
	}
	return ""
}

func assistantTextWithHistory(event map[string]any, currentText, historyText string) string {
	if text := assistantTextFromMap(event); text != "" {
		return stripHistoryText(text, historyText)
	}
	if next, ok := applyTextPatchWithHistory(event, currentText, historyText); ok {
		return next
	}
	return currentText
}

func eventAssistantText(event map[string]any, historyText string) string {
	return stripHistoryText(normalizeChatGPTInternalMarkup(assistantTextFromMap(event)), historyText)
}

func stripHistoryText(text, historyText string) string {
	text = normalizeChatGPTInternalMarkup(text)
	historyText = normalizeChatGPTInternalMarkup(historyText)
	for historyText != "" && strings.HasPrefix(text, historyText) {
		text = text[len(historyText):]
	}
	return text
}

func applyTextPatchWithHistory(event map[string]any, current, historyText string) (string, bool) {
	if strAny(event["p"], "") == "/message/content/parts/0" {
		op := strAny(event["o"], "")
		value, ok := event["v"].(string)
		if !ok {
			return current, false
		}
		switch op {
		case "append":
			return current + value, true
		case "replace":
			return stripHistoryText(value, historyText), true
		}
	}
	if strAny(event["o"], "") == "patch" {
		ops, ok := event["v"].([]any)
		if !ok {
			return current, false
		}
		changed := false
		text := current
		for _, item := range ops {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if next, ok := applyTextPatchWithHistory(m, text, historyText); ok {
				text = next
				changed = true
			}
		}
		return text, changed
	}
	if ops, ok := event["v"].([]any); ok {
		changed := false
		text := current
		for _, item := range ops {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if next, ok := applyTextPatchWithHistory(m, text, historyText); ok {
				text = next
				changed = true
			}
		}
		return text, changed
	}
	if value, ok := event["v"].(string); ok && value != "" && current != "" && event["p"] == nil && event["o"] == nil {
		return current + value, true
	}
	return current, false
}

func assistantHistoryMessages(messages []map[string]any) []string {
	out := []string{}
	for _, message := range messages {
		if strings.TrimSpace(strAny(message["role"], "")) == "assistant" {
			if text := strings.TrimSpace(normalizeChatGPTInternalMarkup(messageTextAny(message["content"]))); text != "" {
				out = append(out, text)
			}
		}
	}
	return out
}

// Complete tool messages can arrive before tool_invoked. In particular, an
// unmarked multimodal result identifies its images through the parts alone.
func imageEventIDs(ev map[string]any, toolInvoked bool) ([]string, []string) {
	patch := ev["o"] == "patch"
	var payload any = ev
	for _, cand := range []any{ev, ev["v"]} {
		m, _ := cand.(map[string]any)
		msg, ok := m["message"].(map[string]any)
		if !ok {
			continue
		}
		if isUserMessage(msg) || otherImageTask(msg) || excludedImageAsset(msg) {
			return nil, nil
		}
		if imageGenerationOutput(msg) {
			content, _ := msg["content"].(map[string]any)
			if excludedImageAsset(content) {
				return nil, nil
			}
			if hasImageAssetPointer(content["parts"]) {
				// Ignore echoed upload metadata and IDs mentioned in captions.
				var pointers []string
				parts, _ := content["parts"].([]any)
				for _, part := range parts {
					asset, _ := part.(map[string]any)
					if !excludedImageAsset(asset) {
						pointers = append(pointers, strAny(asset["asset_pointer"], ""))
					}
				}
				return imageIDsFromText(strings.Join(pointers, " "))
			}
			toolInvoked = true
			payload = msg
		}
	}
	if !toolInvoked && !patch {
		return nil, nil
	}
	data, _ := json.Marshal(payload)
	text := string(data)
	if !toolInvoked && !strings.Contains(text, "asset_pointer") && !strings.Contains(text, "file-service://") && !strings.Contains(text, "sediment://") {
		return nil, nil
	}
	if strings.Contains(text, `"is_preview":true`) || strings.Contains(text, `"generation":false`) {
		filtered, _ := json.Marshal(generatedImagePayload(payload))
		text = string(filtered)
	}
	return imageIDsFromText(text)
}

func imageIDsFromPayload(v any) ([]string, []string) {
	b, _ := json.Marshal(v)
	fileIDs, sedimentIDs := imageIDsFromText(string(b))
	fileIDs = append(fileIDs, bareFileAssetPointerIDs(v)...)
	return unique(fileIDs), unique(sedimentIDs)
}

func bareFileAssetPointerIDs(v any) []string {
	out := []string{}
	var walk func(any)
	walk = func(value any) {
		switch item := value.(type) {
		case map[string]any:
			asset := strings.TrimSpace(strAny(item["asset_pointer"], ""))
			if strings.HasPrefix(asset, "file_") && asset != "file_upload" {
				out = append(out, asset)
			}
			for _, child := range item {
				walk(child)
			}
		case []any:
			for _, child := range item {
				walk(child)
			}
		}
	}
	walk(v)
	return unique(out)
}

var imageResourcePattern = regexp.MustCompile(`(file-service://|sediment://)([A-Za-z0-9_-]+)|\bfile_00000000[a-f0-9]{24}\b`)

func imageIDsFromText(text string) ([]string, []string) {
	fileIDs := []string{}
	sedimentIDs := []string{}
	for _, m := range imageResourcePattern.FindAllStringSubmatch(text, -1) {
		switch m[1] {
		case "sediment://":
			sedimentIDs = append(sedimentIDs, m[2])
		case "file-service://":
			fileIDs = append(fileIDs, m[2])
		default:
			fileIDs = append(fileIDs, m[0])
		}
	}
	return unique(fileIDs), unique(sedimentIDs)
}

func updateImageState(payload string, cid *string, message *string) map[string]any {
	if *cid == "" {
		if m := conversationIDPattern.FindStringSubmatch(payload); len(m) > 1 {
			*cid = m[1]
		}
	}
	ev := decodeConversationEvent(payload)
	if ev == nil {
		return nil
	}
	if t := assistantTextFrom(ev); t != "" {
		*message = t
	}
	if t, ok := applyTextPatch(ev, *message); ok {
		*message = t
	}
	return ev
}

func applyTextPatch(event map[string]any, current string) (string, bool) {
	if strAny(event["p"], "") == "/message/content/parts/0" {
		op := strAny(event["o"], "")
		value, ok := event["v"].(string)
		if !ok {
			return current, false
		}
		switch op {
		case "append":
			return current + value, true
		case "replace":
			return value, true
		}
	}
	if strAny(event["o"], "") == "patch" {
		ops, ok := event["v"].([]any)
		if !ok {
			return current, false
		}
		changed := false
		text := current
		for _, item := range ops {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if next, ok := applyTextPatch(m, text); ok {
				text = next
				changed = true
			}
		}
		return text, changed
	}
	if value, ok := event["v"].(string); ok && value != "" && current != "" && event["p"] == nil && event["o"] == nil {
		return current + value, true
	}
	return current, false
}

func hasImageContext(text string) bool {
	return strings.Contains(text, "image") || strings.Contains(text, "图像") || strings.Contains(text, "图片") ||
		strings.Contains(text, "圖像") || strings.Contains(text, "圖片") || strings.Contains(text, "生图")
}

func isImageQuotaMessage(s string) bool {
	text := strings.ToLower(s)
	if strings.Contains(text, "free plan limit") ||
		strings.Contains(text, "limit for image generation") ||
		strings.Contains(text, "image generations requests") ||
		strings.Contains(text, "when the limit resets") ||
		strings.Contains(text, "usage limit") ||
		strings.Contains(text, "图像生成请求上限") ||
		strings.Contains(text, "图片生成请求上限") ||
		strings.Contains(text, "图像生成次数上限") ||
		strings.Contains(text, "图片生成次数上限") ||
		strings.Contains(text, "圖像生成請求上限") ||
		strings.Contains(text, "圖片生成請求上限") ||
		strings.Contains(text, "圖像生成次數上限") ||
		strings.Contains(text, "圖片生成次數上限") {
		return true
	}
	if hasImageContext(text) {
		for _, marker := range []string{
			"额度不足", "額度不足",
			"额度已用完", "額度已用完",
			"额度已耗尽", "額度已耗盡",
			"没有剩余额度", "沒有剩餘額度",
			"没有可用额度", "沒有可用額度",
			"更多额度可用", "更多額度可用",
		} {
			if strings.Contains(text, marker) {
				return true
			}
		}
	}
	return false
}

func imagePollAssistantText(conv map[string]any) string {
	mapping, _ := conv["mapping"].(map[string]any)
	nodeID := strAny(conv["current_node"], "")
	visited := map[string]bool{}
	for nodeID != "" && !visited[nodeID] {
		visited[nodeID] = true
		node, _ := mapping[nodeID].(map[string]any)
		message, _ := node["message"].(map[string]any)
		author, _ := message["author"].(map[string]any)
		role := strAny(author["role"], "")
		if role == "user" {
			break
		}
		if role == "assistant" {
			content, _ := message["content"].(map[string]any)
			parts, _ := content["parts"].([]any)
			var text strings.Builder
			for _, part := range parts {
				text.WriteString(strAny(part, ""))
			}
			if reply := strings.TrimSpace(text.String()); reply != "" {
				return reply
			}
		}
		nodeID = strAny(node["parent"], "")
	}
	return ""
}

func cleanImageMessage(s string) string {
	s = strings.TrimSpace(s)
	lower := strings.ToLower(s)
	for _, needle := range []string{"you've hit", "you have hit", "free plan limit", "usage limit"} {
		if i := strings.Index(lower, needle); i >= 0 {
			return strings.TrimSpace(s[i:])
		}
	}
	return s
}
func isUserMessage(msg map[string]any) bool {
	author, _ := msg["author"].(map[string]any)
	return strAny(author["role"], "") == "user"
}

func looksLikeImageResultMessage(msg map[string]any) bool {
	author, _ := msg["author"].(map[string]any)
	metadata, _ := msg["metadata"].(map[string]any)
	content, _ := msg["content"].(map[string]any)
	role := strings.TrimSpace(strings.ToLower(strAny(author["role"], "")))
	if role != "tool" && role != "assistant" {
		return false
	}
	isImageGen := strAny(metadata["async_task_type"], "") == "image_gen"
	hasAsset := hasImageAssetPointer(content) || hasImageAssetPointer(metadata)
	if role == "assistant" && !isImageGen && !hasAsset {
		return false
	}
	if isImageGen || hasAsset {
		return true
	}
	f, s := imageIDsFromPayload(map[string]any{"content": content, "metadata": metadata})
	return len(f) > 0 || len(s) > 0
}

func hasImageAssetPointer(value any) bool {
	switch v := value.(type) {
	case map[string]any:
		if strAny(v["content_type"], "") == "image_asset_pointer" {
			return true
		}
		asset := strAny(v["asset_pointer"], "")
		if strings.HasPrefix(asset, "file-service://") || strings.HasPrefix(asset, "sediment://") || bareStreamFileID(asset) {
			return true
		}
		for _, item := range v {
			if hasImageAssetPointer(item) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if hasImageAssetPointer(item) {
				return true
			}
		}
	}
	return false
}

func isPythonImageToolMessage(msg map[string]any) bool {
	author, _ := msg["author"].(map[string]any)
	metadata, _ := msg["metadata"].(map[string]any)
	content, _ := msg["content"].(map[string]any)
	return strAny(author["role"], "") == "tool" &&
		strAny(metadata["async_task_type"], "") == "image_gen" &&
		strAny(content["content_type"], "") == "multimodal_text"
}

func isFallbackImageResultMessage(msg map[string]any) bool {
	author, _ := msg["author"].(map[string]any)
	metadata, _ := msg["metadata"].(map[string]any)
	content, _ := msg["content"].(map[string]any)
	role := strAny(author["role"], "")
	asyncTaskType := strAny(metadata["async_task_type"], "")
	contentType := strAny(content["content_type"], "")
	if role == "user" {
		return false
	}
	if role == "tool" && asyncTaskType == "image_gen" {
		return true
	}
	if role == "assistant" && (asyncTaskType == "image_gen" || contentType == "multimodal_text") {
		f, s := imageIDsFromPayload(msg)
		return len(f) > 0 || len(s) > 0
	}
	return false
}
func unique(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, v := range in {
		v = strings.TrimPrefix(v, "sediment://")
		v = strings.TrimPrefix(v, "file-service://")
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}
func buildImagePrompt(prompt, size string) string {
	p := strings.TrimSpace(prompt)
	if strings.TrimSpace(size) == "" {
		return p
	}
	switch strings.TrimSpace(size) {
	case "1:1":
		return p + "\n\n输出为 1:1 正方形构图，主体居中，适合正方形画幅。"
	case "16:9":
		return p + "\n\n输出为 16:9 横屏构图，适合宽画幅展示。"
	case "9:16":
		return p + "\n\n输出为 9:16 竖屏构图，适合竖版画幅展示。"
	case "4:3":
		return p + "\n\n输出为 4:3 比例，兼顾宽度与高度，适合展示画面细节。"
	case "3:4":
		return p + "\n\n输出为 3:4 比例，纵向构图，适合人物肖像或竖向场景。"
	default:
		return p + "\n\n输出图片，宽高比为 " + strings.TrimSpace(size) + "。"
	}
}

func normalizeImageResolution(value string) string {
	n := strings.ToLower(strings.NewReplacer(" ", "", "-", "").Replace(strings.TrimSpace(value)))
	switch n {
	case "auto", "default", "":
		return ""
	case "1", "1024", "1024px", "1024x1024", "1k":
		return "1k"
	case "2", "2048", "2048px", "2048x2048", "2k":
		return "2k"
	case "4", "3840", "3840px", "3840x2160", "2160x3840", "4096", "4096px", "4096x4096", "4k":
		return "4k"
	default:
		return ""
	}
}

func buildImagePromptWithOptions(prompt, size, resolution string) string {
	final := strings.TrimSpace(buildImagePrompt(prompt, size))
	switch normalizeImageResolution(resolution) {
	case "1k":
		return final + "\n\n目标输出分辨率为 1K 级别，优先保证构图稳定和主体清晰。"
	case "2k":
		return final + "\n\n目标输出分辨率为 2K 级别，尽可能输出长边约 2048px 的高清图片，保留细节纹理。"
	case "4k":
		return final + "\n\n目标输出分辨率为 4K 级别，尽可能输出接近 3840px 长边的超清图片，保留丰富细节和干净边缘。"
	default:
		return final
	}
}

func appendImageQualityPrompt(prompt, quality string) string {
	quality = strings.ToLower(strings.TrimSpace(quality))
	switch quality {
	case "low":
		return strings.TrimSpace(prompt) + "\n\n采用较快的低质量输出，优先保证生成速度。"
	case "medium":
		return strings.TrimSpace(prompt) + "\n\n采用平衡质量输出，在生成速度和细节之间保持平衡。"
	case "high":
		return strings.TrimSpace(prompt) + "\n\n采用高质量输出，优先保留丰富细节、纹理和干净边缘。"
	default:
		return prompt
	}
}

func normalizeAccountType(value string) string {
	raw := strings.TrimSpace(value)
	if raw == "" {
		return "free"
	}
	key := strings.ToLower(strings.NewReplacer("-", "", "_", "", " ", "").Replace(raw))
	switch key {
	case "free":
		return "free"
	case "plus":
		return "Plus"
	case "pro":
		return "Pro"
	case "prolite":
		return "ProLite"
	case "team", "business":
		return "Team"
	case "enterprise":
		return "Enterprise"
	default:
		return raw
	}
}

type textModelOptions struct {
	Model          string
	ReasoningLevel string
}

func normalizeTextModelOptions(model string) textModelOptions {
	slug := strings.TrimSpace(strings.ToLower(model))
	switch slug {
	case "", "auto":
		return textModelOptions{Model: "auto"}
	case "gpt-5-1", "gpt-5-mini":
		return textModelOptions{Model: "gpt-5", ReasoningLevel: "low"}
	case "gpt-5-2":
		return textModelOptions{Model: "gpt-5", ReasoningLevel: "medium"}
	case "gpt-5-3", "gpt-5-3-mini":
		return textModelOptions{Model: "gpt-5", ReasoningLevel: "high"}
	default:
		return textModelOptions{Model: model}
	}
}

func imageModelSlug(model string) string {
	if isWebImageModel(model) {
		return normalizeImageModel(model)
	}
	if isCodexImageModel(model) {
		return "codex-gpt-image-2"
	}
	return "auto"
}

func (c *UpstreamClient) imageModelSlug(model string) string {
	return imageModelSlug(model)
}
func clientContext() map[string]any {
	return map[string]any{"is_dark_mode": false, "time_since_loaded": 120, "page_height": 900, "page_width": 1400, "pixel_ratio": 2, "screen_height": 1440, "screen_width": 2560, "app_name": "chatgpt.com"}
}
func (c *UpstreamClient) toConversationMessages(ctx context.Context, messages []map[string]any) ([]map[string]any, error) {
	if len(messages) == 0 {
		messages = []map[string]any{{"role": "user", "content": "Hello"}}
	}
	out := []map[string]any{}
	for _, m := range messages {
		role, rawContent := upstreamConversationRoleAndContent(m)
		content, metadata, err := c.conversationContent(ctx, rawContent)
		if err != nil {
			return nil, err
		}
		msg := map[string]any{"id": uuid4(), "author": map[string]any{"role": role}, "content": content}
		if len(metadata) > 0 {
			msg["metadata"] = metadata
		}
		out = append(out, msg)
	}
	return out, nil
}

func upstreamConversationRoleAndContent(m map[string]any) (string, any) {
	role := strings.ToLower(strings.TrimSpace(strAny(m["role"], "user")))
	switch role {
	case "assistant", "user":
		return role, m["content"]
	case "system", "developer":
		return "user", "System instructions:\n" + messageTextAny(m["content"])
	case "tool", "function":
		name := firstNonEmpty(strAny(m["name"], ""), strAny(m["tool_call_id"], ""), strAny(m["tool_use_id"], ""), "tool")
		return "user", "Tool result from " + name + ":\n" + messageTextAny(m["content"])
	default:
		return "user", messageTextAny(m["content"])
	}
}

func (c *UpstreamClient) conversationContent(ctx context.Context, raw any) (map[string]any, map[string]any, error) {
	text := messageTextAny(raw)
	images := extractImagesFromContent(raw)
	if len(images) == 0 {
		return map[string]any{"content_type": "text", "parts": []string{text}}, nil, nil
	}
	parts := []any{}
	attachments := []map[string]any{}
	if strings.TrimSpace(text) != "" {
		parts = append(parts, text)
	}
	for i, imageBytes := range images {
		uploaded, err := c.uploadImage(ctx, imageBytes, fmt.Sprintf("chat_image_%d", i+1), 120*time.Second)
		if err != nil {
			return nil, nil, err
		}
		fileID := strAny(uploaded["file_id"], "")
		parts = append(parts, map[string]any{"content_type": "image_asset_pointer", "asset_pointer": "file-service://" + fileID, "width": uploaded["width"], "height": uploaded["height"], "size_bytes": uploaded["file_size"]})
		attachments = append(attachments, map[string]any{"id": fileID, "mimeType": uploaded["mime_type"], "name": uploaded["file_name"], "size": uploaded["file_size"], "width": uploaded["width"], "height": uploaded["height"]})
	}
	metadata := map[string]any{"attachments": attachments}
	return map[string]any{"content_type": "multimodal_text", "parts": parts}, metadata, nil
}

func parsePowResources(html string) ([]string, string) {
	re := regexp.MustCompile(`<script[^>]+src=["']([^"']+)["']`)
	matches := re.FindAllStringSubmatch(html, -1)
	src := []string{}
	build := ""
	for _, m := range matches {
		src = append(src, m[1])
		if build == "" {
			if mm := regexp.MustCompile(`c/[^/]*/_`).FindStringSubmatch(m[1]); len(mm) > 0 {
				build = mm[0]
			}
		}
	}
	if build == "" {
		if m := regexp.MustCompile(`<html[^>]*data-build=["']([^"']*)`).FindStringSubmatch(html); len(m) > 1 {
			build = m[1]
		}
	}
	return src, build
}

func localTimezoneName() string {
	for _, value := range []string{os.Getenv("CHATGPT2API_UPSTREAM_TIMEZONE"), os.Getenv("TZ")} {
		if name := strings.TrimSpace(value); name != "" {
			return name
		}
	}
	if link, err := os.Readlink("/etc/localtime"); err == nil {
		if _, name, ok := strings.Cut(link, "/zoneinfo/"); ok {
			return name
		}
	}
	return "Asia/Shanghai"
}

func (c *UpstreamClient) timezoneInfo() (string, int, *time.Location) {
	name := c.timezone
	if name == "" {
		name = localTimezoneName()
	}
	location, err := time.LoadLocation(name)
	if err != nil {
		name = "Asia/Shanghai"
		location, _ = time.LoadLocation(name)
	}
	_, offsetSeconds := time.Now().In(location).Zone()
	return name, -offsetSeconds / 60, location
}

func (c *UpstreamClient) powDate() string {
	if c.browserDate != "" {
		return c.browserDate
	}
	name, _, location := c.timezoneInfo()
	date := time.Now().In(location)
	label, _ := date.Zone()
	switch name {
	case "Asia/Shanghai":
		label = "China Standard Time"
	case "America/Los_Angeles":
		if label == "PDT" {
			label = "Pacific Daylight Time"
		} else {
			label = "Pacific Standard Time"
		}
	}
	return date.Format("Mon Jan 02 2006 15:04:05 GMT-0700") + " (" + label + ")"
}

func buildPowConfig(ua string, scripts []string, dataBuild, date string, identity sentinelIdentity) []any {
	nav := []string{"webdriver−false", "vendor−Google Inc.", "hardwareConcurrency−32", "language−zh-CN", "cookieEnabled−true"}
	win := []string{"window", "document", "location", "navigator", "crypto", "fetch", "screen"}
	script := defaultPowScript
	if len(scripts) > 0 {
		script = scripts[rand.Intn(len(scripts))]
	}
	now := time.Now()
	cfg := []any{[]int{3000, 4000, 5000}[rand.Intn(3)], date, int64(4294705152), 1, ua, script, dataBuild, "en-US", "en-US,es-US,en,es", rand.Float64(), nav[rand.Intn(len(nav))], "location", win[rand.Intn(len(win))], float64(now.UnixNano()) / 1e6, uuid4(), "", []int{8, 16, 24, 32}[rand.Intn(4)], float64(now.UnixNano())/1e6 - 1000, 0, 0, 0, 0, 0, 0, 0}
	if identity.ScreenSize > 0 {
		cfg[0] = identity.ScreenSize
	}
	if identity.HeapLimit > 0 {
		cfg[2] = identity.HeapLimit
	}
	if identity.Language != "" {
		cfg[7] = identity.Language
	}
	if identity.Languages != "" {
		cfg[8] = identity.Languages
	}
	if identity.Vendor != "" {
		cfg[10] = "vendor−" + identity.Vendor
	}
	if identity.HardwareConcurrency > 0 {
		cfg[16] = identity.HardwareConcurrency
	}
	return cfg
}
func powGenerate(seed, diff string, cfg []any, limit int) (string, bool) {
	target := strings.ToLower(strings.TrimSpace(diff))
	if target == "" {
		return "", false
	}
	started := time.Now()
	for i := 0; i < limit; i++ {
		cfg[3] = i
		cfg[9] = time.Since(started).Milliseconds()
		enc := base64.StdEncoding.EncodeToString([]byte(jsonCompact(cfg)))
		digest := fmt.Sprintf("%08x", fnv1a32(seed+enc))
		if len(target) <= len(digest) && digest[:len(target)] <= target {
			return enc, true
		}
	}
	return "", false
}
func fnv1a32(s string) uint32 {
	h := uint32(2166136261)
	for _, ch := range s {
		h ^= uint32(ch)
		h *= 16777619
	}
	h ^= h >> 16
	h *= 2246822507
	h ^= h >> 13
	h *= 3266489909
	h ^= h >> 16
	return h
}
func buildLegacyRequirementsToken(ua string, scripts []string, dataBuild, date string, identity sentinelIdentity) string {
	return "gAAAAAC" + base64.StdEncoding.EncodeToString([]byte(jsonCompact(buildPowConfig(ua, scripts, dataBuild, date, identity))))
}
func buildProofToken(seed, diff, ua string, scripts []string, dataBuild, date string, identity sentinelIdentity) (string, error) {
	ans, ok := powGenerate(seed, diff, buildPowConfig(ua, scripts, dataBuild, date, identity), 500000)
	if !ok {
		return "", fmt.Errorf("failed to solve proof token: difficulty=%s", diff)
	}
	return "gAAAAAB" + ans + "~S", nil
}
func jsonCompact(v any) string { b, _ := json.Marshal(v); return string(b) }
func hexDecode(s string) ([]byte, error) {
	if len(s)%2 == 1 {
		s = "0" + s
	}
	out := make([]byte, len(s)/2)
	for i := 0; i < len(out); i++ {
		var x byte
		for _, c := range []byte{s[2*i], s[2*i+1]} {
			x <<= 4
			switch {
			case c >= '0' && c <= '9':
				x += c - '0'
			case c >= 'a' && c <= 'f':
				x += c - 'a' + 10
			case c >= 'A' && c <= 'F':
				x += c - 'A' + 10
			default:
				return nil, fmt.Errorf("bad hex")
			}
		}
		out[i] = x
	}
	return out, nil
}

func (s *Server) upstreamToken() (string, error) {
	return s.pickTextToken()
}

func (s *Server) upstreamClient() (*UpstreamClient, error) {
	account, err := s.pickTextAccountExcluding(nil, "")
	if err != nil {
		return nil, err
	}
	return s.newUpstreamClientForAccount(account)
}
func init() { rand.Seed(time.Now().UnixNano()) }
