package app

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	stdhttp "net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	registerAuthBase    = "https://auth.openai.com"
	registerPlatformURL = "https://platform.openai.com"
	outlookTokenURL     = "https://login.microsoftonline.com/common/oauth2/v2.0/token"
	registerAuth0Client = "eyJuYW1lIjoiYXV0aDAtc3BhLWpzIiwidmVyc2lvbiI6IjEuMjEuMCJ9"
)

type registerAuthRetryKey struct{}

type registerCallbackRetryKey struct{}

type registerFlowDebug struct {
	ClientID             string
	RedirectURI          string
	ScreenHint           string
	Referer              string
	Flow                 string
	SOTokenPresent       bool
	SentinelTokenPresent bool
	AccessFlowIDPresent  bool
}

func (d registerFlowDebug) String() string {
	parts := []string{}
	if strings.TrimSpace(d.ClientID) != "" {
		parts = append(parts, "client_id="+strings.TrimSpace(d.ClientID))
	}
	if strings.TrimSpace(d.RedirectURI) != "" {
		parts = append(parts, "redirect_uri="+strings.TrimSpace(d.RedirectURI))
	}
	if strings.TrimSpace(d.ScreenHint) != "" {
		parts = append(parts, "screen_hint="+strings.TrimSpace(d.ScreenHint))
	}
	if strings.TrimSpace(d.Referer) != "" {
		parts = append(parts, "referer="+strings.TrimSpace(d.Referer))
	}
	if strings.TrimSpace(d.Flow) != "" {
		parts = append(parts, "flow="+strings.TrimSpace(d.Flow))
	}
	parts = append(parts,
		fmt.Sprintf("so_token_present=%t", d.SOTokenPresent),
		fmt.Sprintf("sentinel_token_present=%t", d.SentinelTokenPresent),
		fmt.Sprintf("access_flow_id_present=%t", d.AccessFlowIDPresent),
	)
	return strings.Join(parts, " ")
}

func (s *registerSession) createSentinelToken(ctx context.Context, deviceID, flow string) (string, error) {
	p := sentinelRequirementsToken(deviceID, s.userAgent)
	body := map[string]any{"p": p, "id": deviceID, "flow": flow}
	b, _ := json.Marshal(body)
	req, err := stdhttp.NewRequestWithContext(ctx, stdhttp.MethodPost, "https://sentinel.openai.com/backend-api/sentinel/req", bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "text/plain;charset=UTF-8")
	req.Header.Set("Referer", "https://sentinel.openai.com/backend-api/sentinel/frame.html")
	req.Header.Set("Origin", "https://sentinel.openai.com")
	req.Header.Set("User-Agent", s.userAgent)
	s.setRegisterClientHintHeaders(req.Header)
	resp, err := s.doBytes(ctx, stdhttp.MethodPost, "https://sentinel.openai.com/backend-api/sentinel/req", map[string]string{
		"Content-Type":              "text/plain;charset=UTF-8",
		"Referer":                   "https://sentinel.openai.com/backend-api/sentinel/frame.html",
		"Origin":                    "https://sentinel.openai.com",
		"Sec-CH-UA":                 s.secCHUA,
		"Sec-CH-UA-Mobile":          "?0",
		"Sec-CH-UA-Platform":        s.registerSecCHUAPlatform(),
		"Sec-Fetch-Dest":            "empty",
		"Sec-Fetch-Mode":            "cors",
		"Sec-Fetch-Site":            "same-origin",
		"Sec-Fetch-Storage":         "none",
		"Sec-Fetch-User":            "?0",
		"Upgrade-Insecure-Requests": "0",
	}, b, bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var data map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		fallback, _ := json.Marshal(map[string]any{"p": sentinelRequirementsToken(deviceID, s.userAgent), "t": "", "c": "", "id": deviceID, "flow": flow})
		return string(fallback), nil
	}
	token := strings.TrimSpace(strAny(data["token"], ""))
	if resp.StatusCode != 200 || token == "" {
		return "", fmt.Errorf("sentinel_req_failed_%d", resp.StatusCode)
	}
	pow, _ := data["proofofwork"].(map[string]any)
	pValue := sentinelRequirementsToken(deviceID, s.userAgent)
	if boolAny(pow["required"], false) && strings.TrimSpace(strAny(pow["seed"], "")) != "" {
		pValue = sentinelProofToken(deviceID, s.userAgent, strAny(pow["seed"], ""), strAny(pow["difficulty"], "0"))
	}
	tValue := ""
	turnstile, _ := data["turnstile"].(map[string]any)
	turnstileRequired := boolAny(turnstile["required"], false)
	turnstileDX := strings.TrimSpace(strAny(turnstile["dx"], ""))
	if s.solverURL != "" && (turnstileRequired || turnstileDX != "") {
		// Turnstile uses the original requirements token, even when proof-of-work
		// produced a different p value for the auth header.
		solved, solveErr := s.solveTurnstileWithSolver(ctx, turnstileDX, p, data)
		if solveErr == nil && solved != "" {
			tValue = solved
		} else if turnstileRequired {
			return "", fmt.Errorf("sentinel turnstile required but solve failed: %w", solveErr)
		}
	}
	s.setAuthCookie("oai-sc", "0"+token)
	out, _ := json.Marshal(map[string]any{"p": pValue, "t": tValue, "c": token, "id": deviceID, "flow": flow})
	return string(out), nil
}

func (s *registerSession) solveTurnstileWithSolver(ctx context.Context, dx, p string, requirements map[string]any) (string, error) {
	endpoint := strings.TrimSpace(s.solverURL)
	if endpoint == "" {
		return "", errors.New("sentinel solver not configured")
	}
	endpoint = strings.TrimRight(endpoint, "/") + "/v1/turnstile"
	body, err := json.Marshal(map[string]any{"dx": dx, "p": p, "requirements": requirements})
	if err != nil {
		return "", errors.New("could not encode sentinel requirements")
	}
	req, err := stdhttp.NewRequestWithContext(ctx, stdhttp.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", errors.New("could not create sentinel solver request")
	}
	req.Header.Set("Content-Type", "application/json")
	if s.solverKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.solverKey)
	}
	client := &stdhttp.Client{Timeout: 90 * time.Second, Transport: &stdhttp.Transport{}}
	resp, err := client.Do(req)
	if err != nil {
		return "", errors.New("sentinel solver request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != stdhttp.StatusOK {
		return "", fmt.Errorf("sentinel solver HTTP %d", resp.StatusCode)
	}
	var result struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result); err != nil {
		return "", errors.New("could not decode sentinel solver response")
	}
	token := strings.TrimSpace(result.Token)
	if token == "" {
		return "", errors.New("sentinel solver returned an empty token")
	}
	if reason := invalidSentinelToken(token, p); reason != "" {
		return "", fmt.Errorf("sentinel solver returned invalid token: %s", reason)
	}
	return token, nil
}

func generateRegisterPKCE() (string, string, error) {
	raw := make([]byte, 64)
	if _, err := crand.Read(raw); err != nil {
		return "", "", err
	}
	verifier := base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

func randomURLToken(n int) string {
	if n <= 0 {
		n = 32
	}
	raw := make([]byte, n)
	if _, err := crand.Read(raw); err != nil {
		return randID(n)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func registerRandomDecimalID() string {
	var raw [8]byte
	if _, err := crand.Read(raw[:]); err != nil {
		return strconv.FormatUint(uint64(rand.Int63()), 10)
	}
	return strconv.FormatUint(binary.BigEndian.Uint64(raw[:]), 10)
}

func registerTraceParent() string {
	var trace [16]byte
	var parent [8]byte
	if _, err := crand.Read(trace[:]); err != nil {
		return "00-" + strings.ReplaceAll(uuid4(), "-", "") + "-" + fmt.Sprintf("%016x", rand.Uint64()) + "-01"
	}
	if _, err := crand.Read(parent[:]); err != nil {
		return "00-" + base64.RawURLEncoding.EncodeToString(trace[:])[:32] + "-" + fmt.Sprintf("%016x", rand.Uint64()) + "-01"
	}
	return fmt.Sprintf("00-%x-%x-01", trace, parent)
}

func sentinelConfig(deviceID, ua string) []any {
	perf := 1000 + rand.Float64()*49000
	choices := func(values ...string) string { return values[rand.Intn(len(values))] }
	return []any{
		"1920x1080",
		time.Now().UTC().Format("Mon Jan 02 2006 15:04:05") + " GMT+0000 (Coordinated Universal Time)",
		4294705152,
		rand.Float64(),
		ua,
		"https://sentinel.openai.com/sentinel/20260124ceb8/sdk.js",
		nil,
		nil,
		"en-US",
		rand.Float64(),
		choices("vendorSub-undefined", "plugins-undefined", "mimeTypes-undefined", "hardwareConcurrency-undefined"),
		choices("location", "implementation", "URL", "documentURI", "compatMode"),
		choices("Object", "Function", "Array", "Number", "parseFloat", "undefined"),
		perf,
		deviceID,
		"",
		[]int{4, 8, 12, 16}[rand.Intn(4)],
		float64(time.Now().UnixMilli()) - perf,
	}
}

func sentinelB64(data any) string {
	b, _ := json.Marshal(data)
	return base64.StdEncoding.EncodeToString(b)
}

func sentinelRequirementsToken(deviceID, ua string) string {
	data := sentinelConfig(deviceID, ua)
	data[3] = 1
	data[9] = int(5 + rand.Float64()*45)
	return "gAAAAAC" + sentinelB64(data)
}

func sentinelFNV1a32(text string) string {
	var h uint32 = 2166136261
	for _, ch := range text {
		h ^= uint32(ch)
		h *= 16777619
	}
	h ^= h >> 16
	h *= 2246822507
	h ^= h >> 13
	h *= 3266489909
	h ^= h >> 16
	return fmt.Sprintf("%08x", h)
}

func registerMinInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func sentinelProofToken(deviceID, ua, seed, difficulty string) string {
	start := time.Now()
	data := sentinelConfig(deviceID, ua)
	if difficulty == "" {
		difficulty = "0"
	}
	for i := 0; i < 500000; i++ {
		data[3] = i
		data[9] = int(time.Since(start).Milliseconds())
		payload := sentinelB64(data)
		hash := sentinelFNV1a32(seed + payload)
		prefixLen := registerMinInt(len(hash), len(difficulty))
		if prefixLen == 0 || hash[:prefixLen] <= difficulty {
			return "gAAAAAB" + payload + "~S"
		}
	}
	return "gAAAAABwQ8Lk5FbGpA2NcR9dShT6gYjU7VxZ4D" + sentinelB64(nil)
}

func (s *registerSession) platformAuthorize(ctx context.Context, deviceID, email string) (string, error) {
	return s.platformAuthorizeWithHint(ctx, deviceID, email, "signup")
}

func (s *registerSession) platformAuthorizeForRegistration(ctx context.Context, deviceID, email string) (string, error) {
	verifier, err := s.platformAuthorizeRetry(ctx, deviceID, email, "signup", true)
	if err != nil {
		return "", err
	}
	switch {
	case s.lastAuthorizeLanding == "signup path=/create-account/password":
		// 老流程：服务端直接落到密码注册页。
	case strings.HasPrefix(s.lastAuthorizeLanding, "verification path=/email-verification"):
		// 新流程：服务端先停在邮箱验证过场页。同一会话直接打开密码注册页，
		// 提交密码后再走 sendOTP/validateOTP。
		passwordURL := registerAuthBase + "/create-account/password"
		if token := registerAuthPageToken(s.lastAuthorizeURL); token != "" {
			passwordURL += "?auth_page=" + url.QueryEscape(token)
		}
		if err := s.visitAuthPage(ctx, passwordURL, registerAuthBase+"/email-verification"); err != nil {
			return "", registerPageRequestError(err, passwordURL, fmt.Sprintf("打开密码注册页失败（%s）", s.lastAuthorizeLanding))
		}
	default:
		return "", registerPasswordStepUnavailableError{
			message: fmt.Sprintf("上游未进入密码注册页（%s）", s.lastAuthorizeLanding),
		}
	}
	return verifier, nil
}

func registerAuthPageToken(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(u.Query().Get("auth_page"))
}

func (s *registerSession) platformAuthorizeEmailOTP(ctx context.Context, deviceID, email string) (string, error) {
	verifier, err := s.platformAuthorizeRetry(ctx, deviceID, email, "signup", true)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(s.lastAuthorizeLanding, "verification path=") {
		return "", fmt.Errorf("带邮箱授权未进入邮箱验证页: %s", s.lastAuthorizeLanding)
	}
	return verifier, nil
}

func (s *registerSession) platformAuthorizeWithHint(ctx context.Context, deviceID, email, screenHint string) (string, error) {
	includeLoginHint := true
	codeVerifier, err := s.platformAuthorizeRetry(ctx, deviceID, email, screenHint, includeLoginHint)
	if err != nil {
		return "", err
	}
	if strings.EqualFold(strings.TrimSpace(screenHint), "signup") && strings.HasPrefix(s.lastAuthorizeLanding, "login path=") {
		return "", fmt.Errorf("授权进入登录页，当前邮箱或会话不在注册步骤: %s", s.lastAuthorizeLanding)
	}
	if !strings.EqualFold(strings.TrimSpace(screenHint), "signup") &&
		strings.Contains(strings.ToLower(s.lastAuthorizeLanding), "login") &&
		includeLoginHint {
		codeVerifier, err = s.platformAuthorizeRetry(ctx, deviceID, email, screenHint, false)
		if err != nil {
			return "", err
		}
	}
	return codeVerifier, nil
}

func (s *registerSession) platformAuthorizeRetry(ctx context.Context, deviceID, email, screenHint string, includeLoginHint bool) (string, error) {
	for attempt := 0; attempt < 2; attempt++ {
		verifier, err := s.platformAuthorizeOnce(ctx, deviceID, email, screenHint, includeLoginHint)
		var exhausted *accountNetworkRetryExhaustedError
		if err == nil || errors.As(err, &exhausted) || attempt == 1 || (!errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF)) {
			return verifier, err
		}
		s.client.CloseIdleConnections()
		timer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return "", ctx.Err()
		case <-timer.C:
		}
	}
	return "", errors.New("authorization retry exhausted")
}

func (s *registerSession) platformAuthorizeOnce(ctx context.Context, deviceID, email, screenHint string, includeLoginHint bool) (string, error) {
	codeVerifier, codeChallenge, err := generateRegisterPKCE()
	if err != nil {
		return "", err
	}
	s.oauthWorkspaceID = ""
	if u, err := url.Parse(registerAuthBase); err == nil {
		s.client.Jar.SetCookies(u, []*stdhttp.Cookie{{Name: "oai-did", Value: deviceID, Path: "/"}})
	}
	params := url.Values{}
	oauth := s.oauthConfig()
	params.Set("client_id", oauth.clientID)
	params.Set("redirect_uri", oauth.redirectURI)
	params.Set("device_id", deviceID)
	params.Set("screen_hint", firstNonEmpty(strings.TrimSpace(screenHint), "signup"))
	params.Set("max_age", "0")
	if includeLoginHint {
		params.Set("login_hint", email)
	}
	params.Set("scope", "openid profile email offline_access")
	params.Set("response_type", "code")
	params.Set("response_mode", "query")
	params.Set("state", randomURLToken(32))
	params.Set("nonce", randomURLToken(32))
	params.Set("code_challenge", codeChallenge)
	params.Set("code_challenge_method", "S256")
	if oauth.clientID == codexOAuthClientID {
		params.Set("id_token_add_organizations", "true")
		params.Set("codex_cli_simplified_flow", "true")
		params.Set("originator", "codex_cli_rs")
	} else {
		params.Set("issuer", registerAuthBase)
		params.Set("audience", "https://api.openai.com/v1")
		params.Set("auth0Client", registerAuth0Client)
	}
	targetURL := oauth.authorizeURL + "?" + params.Encode()
	s.lastAuthorizeDebug = registerFlowDebug{
		ClientID:            oauth.clientID,
		RedirectURI:         oauth.redirectURI,
		ScreenHint:          params.Get("screen_hint"),
		Referer:             oauth.referer,
		AccessFlowIDPresent: strings.TrimSpace(s.accessFlowID) != "",
	}
	text, resp, err := s.requestTextFollowRedirect(ctx, stdhttp.MethodGet, targetURL, map[string]string{
		"Accept":                      "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8",
		"DNT":                         "1",
		"Referer":                     oauth.referer,
		"Sec-GPC":                     "1",
		"Sec-CH-UA-Arch":              s.registerSecCHUAArch(),
		"Sec-CH-UA-Bitness":           `"64"`,
		"Sec-CH-UA-Full-Version":      registerFullVersion(s),
		"Sec-CH-UA-Full-Version-List": registerFullVersionList(s),
		"Sec-CH-UA-Model":             `""`,
		"Sec-CH-UA-Platform-Version":  s.registerSecCHUAPlatformVersion(),
		"Sec-Fetch-Dest":              "document",
		"Sec-Fetch-Mode":              "navigate",
		"Sec-Fetch-Site":              "same-origin",
		"Sec-Fetch-User":              "?1",
		"Upgrade-Insecure-Requests":   "1",
		"X-Curl-Follow-Redirect":      "1",
	}, nil, 10, 200)
	if err != nil {
		return "", registerPageRequestError(err, targetURL, "授权入口请求失败")
	}
	finalURL := ""
	if resp != nil && resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	s.lastAuthorizeLanding = authorizeLandingSummary(finalURL, text)
	s.lastAuthorizeURL = finalURL
	if !includeLoginHint {
		s.lastAuthorizeLanding += " no-login-hint"
	}
	return codeVerifier, nil
}

func authorizeLandingSummary(finalURL, body string) string {
	lowerURL := strings.ToLower(strings.TrimSpace(finalURL))
	lowerBody := strings.ToLower(body)
	landing := "unknown"
	switch {
	case strings.Contains(lowerURL, "/log-in-or-create-account"):
		landing = "choice"
	case strings.Contains(lowerURL, "/email-verification"):
		landing = "verification"
	case strings.Contains(lowerURL, "/create-account") || strings.Contains(lowerURL, "/signup"):
		landing = "signup"
	case strings.Contains(lowerURL, "/log-in") || strings.Contains(lowerURL, "/login"):
		landing = "login"
	case strings.Contains(lowerBody, "create-account/password") || strings.Contains(lowerBody, "create_account"):
		landing = "signup"
	case strings.Contains(lowerBody, "password_verification"):
		landing = "login"
	case strings.Contains(lowerBody, "cf-challenge") || strings.Contains(lowerBody, "cloudflare"):
		landing = "cloudflare"
	}
	if finalURL == "" {
		return landing
	}
	if parsed, err := url.Parse(finalURL); err == nil {
		return landing + " path=" + parsed.Path
	}
	return landing
}

func (s *registerSession) registerJSONHeaders(deviceID, referer string) map[string]string {
	headers := s.registerCommonJSONHeaders(deviceID, referer)
	headers["X-OpenAI-Device-ID"] = deviceID
	headers["X-OpenAI-Target-Path"] = "/api/accounts/user/register"
	headers["X-OpenAI-Target-Route"] = "/api/accounts/user/register"
	headers["X-OpenAI-Sentinel-Flow"] = "username_password_create"
	return headers
}

func (s *registerSession) registerCommonJSONHeaders(deviceID, referer string) map[string]string {
	headers := map[string]string{
		"Accept":                      "application/json",
		"Accept-Language":             s.registerAcceptLanguage(),
		"Cache-Control":               "no-cache",
		"Content-Type":                "application/json",
		"DNT":                         "1",
		"Origin":                      registerAuthBase,
		"Referer":                     referer,
		"Oai-Device-Id":               deviceID,
		"Priority":                    "u=1, i",
		"Sec-GPC":                     "1",
		"Sec-CH-UA-Arch":              s.registerSecCHUAArch(),
		"Sec-CH-UA-Bitness":           `"64"`,
		"Sec-CH-UA-Full-Version":      registerFullVersion(s),
		"Sec-CH-UA-Full-Version-List": registerFullVersionList(s),
		"Sec-CH-UA-Model":             `""`,
		"Sec-CH-UA-Platform-Version":  s.registerSecCHUAPlatformVersion(),
		"Sec-Fetch-Dest":              "empty",
		"Sec-Fetch-Mode":              "cors",
		"Sec-Fetch-Site":              "same-origin",
		"traceparent":                 registerTraceParent(),
		"tracestate":                  "dd=s:1;o:rum",
		"x-datadog-origin":            "rum",
		"x-datadog-parent-id":         registerRandomDecimalID(),
		"x-datadog-sampling-priority": "1",
		"x-datadog-trace-id":          registerRandomDecimalID(),
	}
	if strings.TrimSpace(s.accessFlowID) != "" {
		headers["X-Access-Flow-Invocation-Id"] = strings.TrimSpace(s.accessFlowID)
	}
	if strings.TrimSpace(s.documentNavigationID) != "" {
		headers["X-OpenAI-Document-Navigation-Id"] = strings.TrimSpace(s.documentNavigationID)
	}
	if strings.TrimSpace(s.sentinelSOToken) != "" {
		headers["OpenAI-Sentinel-SO-Token"] = strings.TrimSpace(s.sentinelSOToken)
	}
	return headers
}
