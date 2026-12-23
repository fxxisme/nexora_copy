package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const registerProxyAPIRotationLimit = 2
const registerProxyAPIExtractionAttempts = 5

var registerProxyWhitelistIPPattern = regexp.MustCompile(`(?i)([0-9a-f:.]+)\]?\s+not added to whitelist`)

type registerProxyAPITransientError struct{ error }

func (e registerProxyAPITransientError) Unwrap() error { return e.error }

type RegisterProxyAPIConfig struct {
	Enabled  bool   `json:"enabled"`
	Mode     string `json:"mode"`
	URL      string `json:"url"`
	Protocol string `json:"protocol"`
	Template string `json:"template"`
}

func normalizeRegisterProxyAPI(cfg RegisterProxyAPIConfig) RegisterProxyAPIConfig {
	cfg.Mode = strings.ToLower(strings.TrimSpace(cfg.Mode))
	if cfg.Mode == "" {
		cfg.Mode = "api"
	}
	cfg.URL = strings.TrimSpace(cfg.URL)
	cfg.Template = strings.TrimSpace(cfg.Template)
	cfg.Protocol = strings.ToLower(strings.TrimSpace(cfg.Protocol))
	if cfg.Protocol == "" {
		cfg.Protocol = "http"
	}
	return cfg
}

func validateRegisterProxyAPI(cfg RegisterProxyAPIConfig) error {
	if !cfg.Enabled {
		return nil
	}
	cfg = normalizeRegisterProxyAPI(cfg)
	if cfg.Mode == "session" {
		_, err := registerProxySessionURL(cfg.Template, "validation")
		return err
	}
	if cfg.Mode == "rotating" {
		_, err := registerProxyRotatingURL(cfg.Template)
		return err
	}
	if cfg.Mode != "api" {
		return errors.New("动态住宅代理模式仅支持 api、session 或 rotating")
	}
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.Fragment != "" {
		return errors.New("请填写完整的住宅代理提取 API 地址（http:// 或 https://）")
	}
	switch cfg.Protocol {
	case "http", "https", "socks5", "socks5h":
		return nil
	default:
		return errors.New("住宅代理协议仅支持 http、https、socks5、socks5h")
	}
}

// Only the username may contain the session placeholder. A task gets one
// materialized route and retains it until it explicitly requests a replacement.
// The provider, not this application, assigns the corresponding public IP.
func registerProxySessionURL(template, sessionID string) (string, error) {
	const placeholder = "{session}"
	if !strings.Contains(template, placeholder) {
		return "", errors.New("账密动态会话地址需在用户名中包含 {session}，例如 http://用户名-region-US-sid-{session}-t-10:密码@主机:端口")
	}
	normalized, err := normalizeProxyURL(strings.ReplaceAll(template, placeholder, sessionID))
	if err != nil {
		return "", errors.New("账密动态会话代理地址无效，请填写完整的 http://用户名:密码@主机:端口")
	}
	u, _ := url.Parse(normalized)
	if u.User == nil || u.Port() == "" {
		return "", errors.New("账密动态会话代理必须包含用户名、密码和端口")
	}
	password, hasPassword := u.User.Password()
	if !hasPassword || password == "" {
		return "", errors.New("账密动态会话代理缺少密码")
	}
	// Inspect the template with an unambiguous marker rather than requiring
	// URL escaping for the braces used by the user-facing placeholder.
	marked, err := url.Parse(strings.ReplaceAll(template, placeholder, "NEXORASESSIONMARKER"))
	if err != nil || marked.User == nil || !strings.Contains(marked.User.Username(), "NEXORASESSIONMARKER") ||
		strings.Contains(marked.Host, "NEXORASESSIONMARKER") {
		return "", errors.New("{session} 只能填写在代理用户名中")
	}
	markedPassword, _ := marked.User.Password()
	if strings.Contains(markedPassword, "NEXORASESSIONMARKER") {
		return "", errors.New("{session} 只能填写在代理用户名中，不能用于密码")
	}
	return normalized, nil
}

// Use literal rotating credentials without adding a sticky session identifier.
func registerProxyRotatingURL(raw string) (string, error) {
	if strings.Contains(raw, "{session}") {
		return "", errors.New("账密轮换 IP 地址不使用 {session}，请复制供应商 Rotating IP 的完整账密代理地址")
	}
	normalized, err := normalizeProxyURL(raw)
	if err != nil || normalized == "" {
		return "", errors.New("账密轮换 IP 地址无效，请填写完整的 协议://用户名:密码@主机:端口")
	}
	u, _ := url.Parse(normalized)
	if u.User == nil || u.Port() == "" {
		return "", errors.New("账密轮换 IP 地址必须包含用户名、密码和端口")
	}
	password, hasPassword := u.User.Password()
	if !hasPassword || password == "" || u.User.Username() == "" {
		return "", errors.New("账密轮换 IP 地址缺少用户名或密码")
	}
	if strings.HasSuffix(strings.ToLower(u.Hostname()), ".1024proxy.io") &&
		strings.Contains(u.User.Username(), "-sid-") {
		return "", errors.New("1024proxy Rotating IP 用户名不能包含 -sid-，请使用后台生成的 Rotating IP 地址")
	}
	return normalized, nil
}

// Extraction uses the configured system proxy. Never include supplier URLs,
// response bodies or proxy credentials in errors.
func (s *registerService) fetchRegisterProxyAPI(ctx context.Context, cfg RegisterProxyAPIConfig) (proxyRoute, error) {
	routes, err := s.fetchRegisterProxyAPIBatch(ctx, cfg)
	if err != nil {
		return proxyRoute{}, err
	}
	return routes[0], nil
}

func (s *registerService) fetchRegisterProxyAPIBatch(ctx context.Context, cfg RegisterProxyAPIConfig) ([]proxyRoute, error) {
	cfg = normalizeRegisterProxyAPI(cfg)
	if err := validateRegisterProxyAPI(cfg); err != nil {
		return nil, err
	}
	if !cfg.Enabled {
		return nil, errors.New("动态住宅代理 API 未启用")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.Mode == "session" {
		proxyURL, err := registerProxySessionURL(cfg.Template, randID(8))
		return []proxyRoute{{URL: proxyURL}}, err
	}
	if cfg.Mode == "rotating" {
		proxyURL, err := registerProxyRotatingURL(cfg.Template)
		return []proxyRoute{{URL: proxyURL}}, err
	}
	var egress string
	if s.server != nil {
		var err error
		egress, err = s.server.selectedProxy()
		if err != nil || strings.TrimSpace(egress) == "" {
			return nil, errors.New("住宅代理提取需要可用的系统代理，请检查全局代理配置")
		}
	}
	transport, err := newProxyHTTPTransport(egress)
	if err != nil {
		return nil, errors.New("住宅代理提取使用的系统代理地址无效")
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	for attempt := 1; ; attempt++ {
		route, err := requestRegisterProxyAPIBatch(ctx, cfg, client)
		if err == nil {
			return route, nil
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("住宅代理提取中断: %w", ctx.Err())
		}
		var transient registerProxyAPITransientError
		if !errors.As(err, &transient) {
			return nil, err
		}
		if attempt == registerProxyAPIExtractionAttempts {
			return nil, fmt.Errorf("住宅代理提取失败（已尝试 %d 次）: %w", attempt, err)
		}
		delay := time.Duration(attempt) * time.Second
		reportAccountRepairProgress(ctx, fmt.Sprintf("住宅代理提取暂时失败，%d 秒后进行第 %d/%d 次尝试：%s", attempt, attempt+1, registerProxyAPIExtractionAttempts, err))
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("住宅代理提取中断: %w", ctx.Err())
		case <-timer.C:
		}
	}
}

func requestRegisterProxyAPIBatch(ctx context.Context, cfg RegisterProxyAPIConfig, client *http.Client) ([]proxyRoute, error) {
	count, err := registerProxyAPIBatchCount(cfg.URL)
	if err != nil {
		return nil, err
	}
	timeout := 12 * time.Second
	if count > 1 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.URL, nil)
	if err != nil {
		return nil, errors.New("住宅代理提取 API 地址无效")
	}
	req.Header.Set("Accept", "text/plain, application/json")
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, registerProxyAPITransientError{fmt.Errorf("住宅代理提取中断: %w", ctx.Err())}
		}
		return nil, registerProxyAPITransientError{fmt.Errorf("住宅代理提取 API 连接失败（%s），请检查地址和网络", registerProxyAPIConnectionReason(err))}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("住宅代理提取 API 返回 HTTP %d，请检查供应商授权、白名单和套餐", resp.StatusCode)
		switch resp.StatusCode {
		case http.StatusRequestTimeout, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return nil, registerProxyAPITransientError{err}
		default:
			return nil, err
		}
	}
	const maxResponse = 8 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, registerProxyAPITransientError{fmt.Errorf("住宅代理提取中断: %w", ctx.Err())}
		}
		return nil, registerProxyAPITransientError{errors.New("读取住宅代理提取结果失败")}
	}
	if len(body) > maxResponse {
		return nil, errors.New("住宅代理提取结果超过 8 MiB，请减少单批提取数量")
	}
	proxy, err := parseRegisterProxyAPIBatchResponse(body, cfg.Protocol)
	if err != nil {
		return nil, err
	}
	routes := make([]proxyRoute, len(proxy))
	for i, address := range proxy {
		routes[i] = proxyRoute{URL: address}
	}
	return routes, nil
}

func parseRegisterProxyAPIResponse(body []byte, protocol string) (string, error) {
	routes, err := parseRegisterProxyAPIBatchResponse(body, protocol)
	if err != nil {
		return "", err
	}
	return routes[0], nil
}

func parseRegisterProxyAPIBatchResponse(body []byte, protocol string) ([]string, error) {
	text := strings.TrimSpace(strings.TrimPrefix(string(body), "\ufeff"))
	if strings.Contains(strings.ToLower(text), "not added to whitelist") {
		_, err := parseRegisterProxyAPIAddress(body, protocol)
		return nil, err
	}
	var values []string
	var collect func(any, int)
	collect = func(value any, depth int) {
		if depth > 8 {
			return
		}
		switch v := value.(type) {
		case string:
			values = append(values, strings.Split(v, "\n")...)
		case []any:
			for _, item := range v {
				collect(item, depth+1)
			}
		case map[string]any:
			for _, key := range []string{"data", "proxies", "list", "proxy", "url"} {
				collect(v[key], depth+1)
			}
		}
	}
	_, _, addressErr := net.SplitHostPort(strings.TrimSpace(strings.SplitN(text, "\n", 2)[0]))
	if strings.HasPrefix(text, "{") || strings.HasPrefix(text, `"`) || (strings.HasPrefix(text, "[") && addressErr != nil) {
		var data any
		if json.Unmarshal([]byte(text), &data) != nil {
			return nil, errors.New("住宅代理提取 API 返回无效 JSON")
		}
		collect(data, 0)
	} else {
		collect(text, 0)
	}
	var routes []string
	seen := map[string]bool{}
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			continue
		}
		address, err := parseRegisterProxyAPIAddress([]byte(value), protocol)
		if err != nil {
			return nil, err
		}
		if !seen[address] {
			seen[address] = true
			routes = append(routes, address)
		}
	}
	if len(routes) == 0 {
		return nil, errors.New("住宅代理提取 API 未返回有效代理地址")
	}
	return routes, nil
}

func parseRegisterProxyAPIAddress(body []byte, protocol string) (string, error) {
	text := strings.TrimSpace(strings.TrimPrefix(string(body), "\ufeff"))
	if text == "" {
		return "", errors.New("住宅代理提取 API 返回空结果")
	}
	if strings.Contains(strings.ToLower(text), "not added to whitelist") {
		for _, match := range registerProxyWhitelistIPPattern.FindAllStringSubmatch(text, -1) {
			if ip := net.ParseIP(match[1]); ip != nil {
				return "", fmt.Errorf("住宅代理供应商拒绝提取：当前服务出口 IP %s 未加入白名单，请在供应商后台添加此 IP", ip)
			}
		}
		return "", errors.New("住宅代理供应商拒绝提取：当前服务出口 IP 未加入白名单，请在供应商后台添加实际出口 IP")
	}
	raw := text
	if raw == "" || strings.ContainsAny(raw, " \t\r<>") {
		return "", errors.New("住宅代理提取结果不是有效代理地址，请设置为 URL 或每行一个代理地址")
	}
	if !strings.Contains(raw, "://") {
		// Some providers return host:port:user:password instead of URL userinfo.
		if !strings.ContainsAny(raw, "@[]") {
			parts := strings.SplitN(raw, ":", 4)
			if len(parts) == 4 {
				raw = url.UserPassword(parts[2], parts[3]).String() + "@" + parts[0] + ":" + parts[1]
			}
		}
		raw = protocol + "://" + raw
	}
	normalized, err := normalizeProxyURL(raw)
	if err != nil {
		return "", errors.New("住宅代理提取结果的协议或地址无效")
	}
	u, _ := url.Parse(normalized)
	if u.Port() == "" {
		return "", errors.New("住宅代理提取结果缺少端口，请检查供应商 API 返回格式")
	}
	return normalized, nil
}

func (s *registerService) resolveRegisterTaskProxy(ctx context.Context, cfg RegisterConfig, index ...int) (proxyRoute, error) {
	if cfg.ProxyAPI.Enabled {
		if _, ok := ctx.Value(accountRepairProgressKey{}).(func(string)); !ok && len(index) > 0 {
			ctx = context.WithValue(ctx, accountRepairProgressKey{}, func(stage string) {
				s.appendLog(fmt.Sprintf("[任务%d] %s", index[0], stage), "yellow")
			})
		}
		if normalizeRegisterProxyAPI(cfg.ProxyAPI).Mode == "api" {
			lease, err := s.acquireRegisterProxyLease(ctx, cfg, nil)
			if err != nil {
				return proxyRoute{}, err
			}
			return lease.route(), nil
		}
		return s.fetchRegisterProxyAPI(ctx, cfg.ProxyAPI)
	}
	return s.resolveRegisterProxy(cfg.Proxy)
}

func (s *registerService) bindRegisterProxyAPI(session *registerSession, cfg RegisterConfig, index int) {
	if !cfg.ProxyAPI.Enabled || session == nil {
		return
	}
	session.proxyRotationsRemaining = registerProxyAPIRotationLimit
	session.rotateProxy = func(ctx context.Context) error {
		action := "领取新的独占 Sticky 住宅出口"
		if cfg.ProxyAPI.Mode == "session" {
			action = "生成新的住宅代理会话"
		} else if cfg.ProxyAPI.Mode == "rotating" {
			action = "重新连接账密轮换住宅网关"
		}
		s.appendLog(fmt.Sprintf("[任务%d] 检测到 Cloudflare 挑战，%s（剩余切换次数 %d）", index, action, session.proxyRotationsRemaining), "yellow")
		if normalizeRegisterProxyAPI(cfg.ProxyAPI).Mode == "api" {
			return s.rotateRegisterProxyLease(ctx, session, cfg)
		}
		route, err := s.resolveRegisterTaskProxy(ctx, cfg, index)
		if err != nil {
			return err
		}
		if err := session.switchRegisterProxy(route.URL); err != nil {
			return err
		}
		s.appendLog(fmt.Sprintf("[任务%d] 已更新住宅代理连接，重试当前请求", index), "yellow")
		return nil
	}
}

func (s *registerSession) switchRegisterProxy(proxyURL string) error {
	transportProxy := proxyURL
	var relay *proxyChainRelay
	var err error
	if s.systemProxyURL != "" && proxyURL != "" {
		relay, err = newProxyChainRelay(s.systemProxyURL, proxyURL)
		if err != nil {
			return err
		}
		transportProxy = relay.URL
	}
	transport, err := newProxyHTTPTransport(transportProxy)
	if err != nil {
		relay.close()
		return errors.New("切换住宅代理失败：代理地址无效")
	}
	var nextCurl upstreamHTTPDoer
	if s.curl != nil {
		current, ok := s.curl.(*curlImpersonateClient)
		if !ok {
			relay.close()
			transport.CloseIdleConnections()
			return errors.New("当前注册传输不支持切换住宅代理")
		}
		nextCurl, err = newCurlImpersonateClient(transportProxy, current.binGetter)
		if err != nil {
			relay.close()
			transport.CloseIdleConnections()
			return err
		}
	}
	s.client.CloseIdleConnections()
	s.browserAuthProxy.close()
	s.browserAuthProxy = nil
	s.proxyRelay.close()
	s.client.Transport = transport
	s.curl = nextCurl
	s.proxyRelay = relay
	s.proxyURL = proxyURL
	s.proxyRoute = proxyRoute{URL: proxyURL}
	return nil
}

func (s *registerService) newRegisterTaskSession(proxyURL string, timeout int, binGetter func() (string, error)) (*registerSession, error) {
	solverURL, solverKey := "", ""
	if s != nil && s.server != nil {
		solverURL, solverKey = s.server.cfg.SentinelSolverURL, s.server.cfg.SentinelSolverKey
	}
	session, err := newRegisterSession(proxyURL, timeout, binGetter, solverURL, solverKey)
	if err != nil {
		return nil, err
	}
	if s == nil || s.server == nil || proxyURL == "" || !s.snapshot().ProxyAPI.Enabled {
		return session, nil
	}
	systemProxy, err := s.server.selectedProxy()
	if err != nil || strings.TrimSpace(systemProxy) == "" {
		session.close()
		return nil, errors.New("连接住宅网关需要可用的系统代理，请检查全局代理配置")
	}
	normalizedSystem, err := normalizeProxyURL(systemProxy)
	if err != nil {
		session.close()
		return nil, errors.New("系统代理地址无效")
	}
	if session.proxyURL == normalizedSystem {
		return session, nil
	}
	session.systemProxyURL = systemProxy
	if err := session.switchRegisterProxy(proxyURL); err != nil {
		session.close()
		return nil, err
	}
	outer, _ := url.Parse(normalizedSystem)
	gateway, _ := url.Parse(session.proxyURL)
	s.appendLog(fmt.Sprintf("代理线路：系统代理[%s://%s] → 住宅网关[%s://%s] → 上游", outer.Scheme, outer.Host, gateway.Scheme, gateway.Host), "yellow")
	return session, nil
}

// Preserve the response stream when inspecting a denial. Only a positively
// identified Cloudflare challenge on an OpenAI host triggers a bounded switch;
// proxy CONNECT denials, ordinary 403s and account errors do not.
func (s *registerSession) requestWithProxyRotation(ctx context.Context, rawURL string, request func() (*http.Response, error)) (*http.Response, error) {
	u, _ := url.Parse(rawURL)
	if u != nil && u.Hostname() == "auth.openai.com" && u.Path == "/create-account/password" {
		// An access challenge on the password page must reach the caller as a refusal.
		resp, err := request()
		if err == nil && resp != nil && (resp.StatusCode == http.StatusForbidden ||
			strings.EqualFold(resp.Header.Get("Cf-Mitigated"), "challenge")) {
			resp.Body.Close()
			return nil, registerPasswordStepUnavailableError{message: "密码注册页返回访问拒绝"}
		}
		return resp, err
	}
	eligible := u != nil && (u.Hostname() == "auth.openai.com" || u.Hostname() == "chatgpt.com" || u.Hostname() == "sentinel.openai.com")
	if s.proxyRoute.lease != nil && s.rotateProxy == nil {
		lease := s.proxyRoute.lease
		s.rotateProxy = func(ctx context.Context) error {
			return lease.service.rotateRegisterProxyLease(ctx, s, RegisterConfig{ProxyAPI: lease.config})
		}
		s.proxyRotationsRemaining = registerProxyAPIRotationLimit
	}
	for {
		resp, err := request()
		if err != nil || resp == nil || s.rotateProxy == nil || !eligible || s.proxyRotationsRemaining <= 0 || (resp.StatusCode != 403 && resp.StatusCode != 503) {
			return resp, err
		}
		originalBody := resp.Body
		prefix, err := io.ReadAll(io.LimitReader(originalBody, 16<<10))
		if err != nil {
			originalBody.Close()
			return nil, err
		}
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(prefix), originalBody), originalBody}
		if !strings.EqualFold(resp.Header.Get("Cf-Mitigated"), "challenge") && !isRegisterCloudflareChallenge(resp.StatusCode, strings.ToLower(string(prefix))) {
			return resp, nil
		}
		resp.Body.Close()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.proxyRotationsRemaining--
		if err := s.rotateProxy(ctx); err != nil {
			return nil, fmt.Errorf("Cloudflare 挑战后提取住宅代理失败: %w", err)
		}
	}
}
