package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	stdhttp "net/http"
	"net/url"
	"strings"
	"time"
)

// The MFA endpoint can return a ChatGPT session-manifest handoff instead of
// the final OAuth callback. A browser follows this URL once; the 303 Location
// contains the authorization code used by the OAuth token exchange.
func (s *registerSession) resolveOAuthContinueURL(ctx context.Context, rawURL string) (string, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "", nil
	}
	u, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(u.Host, "chatgpt.com") || strings.TrimRight(u.Path, "/") != "/api/auth/session-manifest-sync" {
		return "", nil
	}
	reportAccountRepairProgress(ctx, "解析 OAuth session manifest callback")
	resp, err := s.doNoRedirect(ctx, stdhttp.MethodGet, rawURL, map[string]string{
		"Accept":         "application/json, text/plain, */*",
		"Referer":        "https://chatgpt.com/",
		"Origin":         "https://chatgpt.com",
		"Sec-Fetch-Dest": "empty",
		"Sec-Fetch-Mode": "cors",
		"Sec-Fetch-Site": "same-origin",
	}, nil)
	if err != nil {
		return "", fmt.Errorf("获取 OAuth session manifest 失败: %w", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 300 || resp.StatusCode >= 400 {
		return "", fmt.Errorf("OAuth session manifest 未返回 callback: status=%d", resp.StatusCode)
	}
	location := strings.TrimSpace(resp.Header.Get("Location"))
	if location == "" {
		return "", errors.New("OAuth session manifest 响应缺少 Location")
	}
	resolved, err := resolveRedirectURL(rawURL, location)
	if err != nil {
		return "", fmt.Errorf("解析 OAuth callback 地址失败: %w", err)
	}
	return resolved, nil
}

func continueURLFromCreateAccountResponse(resp *stdhttp.Response) (string, error) {
	return continueURLFromResponse(resp, "")
}

func continueURLFromResponse(resp *stdhttp.Response, bodyText string) (string, error) {
	if resp == nil {
		return "", errors.New("create account response is nil")
	}
	bodyBytes := bytes.TrimSpace([]byte(bodyText))
	if len(bodyBytes) == 0 && resp.Body != nil {
		var err error
		bodyBytes, err = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return "", err
		}
		bodyBytes = bytes.TrimSpace(bodyBytes)
	}
	if len(bodyBytes) > 0 {
		var payload map[string]any
		if err := json.Unmarshal(bodyBytes, &payload); err == nil {
			if page, ok := payload["page"].(map[string]any); ok && strAny(page["type"], "") == "identity_verification" {
				return "", registerIdentityVerificationError("/verify-your-identity")
			}
			if continueURL, code := oauthContinueURLFromPayload(payload); continueURL != "" {
				if err := registerIdentityVerificationError(continueURL); err != nil {
					return "", err
				}
				if code != "" || isRegisterProfileURL(continueURL) {
					return continueURL, nil
				}
			}
		}
	}
	continueURL := strings.TrimSpace(resp.Header.Get("Location"))
	if err := registerAuthErrorFromLocation(continueURL); err != nil {
		return "", err
	}
	if continueURL != "" && (parseContinueCode(continueURL) != "" || isRegisterProfileURL(continueURL)) {
		return continueURL, nil
	}
	if resp.Request != nil && resp.Request.URL != nil {
		continueURL = strings.TrimSpace(resp.Request.URL.String())
		if err := registerAuthErrorFromLocation(continueURL); err != nil {
			return "", err
		}
		if continueURL != "" && (parseContinueCode(continueURL) != "" || isRegisterProfileURL(continueURL)) {
			return continueURL, nil
		}
	}
	return "", nil
}

func registerAuthErrorFromLocation(location string) error {
	location = strings.TrimSpace(location)
	if location == "" {
		return nil
	}
	if err := registerIdentityVerificationError(location); err != nil {
		return err
	}
	u, err := url.Parse(location)
	if err != nil {
		return nil
	}
	payloadText := strings.TrimSpace(u.Query().Get("payload"))
	if payloadText == "" {
		return nil
	}
	var decoded []byte
	for _, enc := range []*base64.Encoding{base64.RawURLEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.StdEncoding} {
		decoded, err = enc.DecodeString(payloadText)
		if err == nil {
			break
		}
	}
	if err != nil || len(decoded) == 0 {
		return nil
	}
	var payload map[string]any
	if err := json.Unmarshal(decoded, &payload); err != nil {
		return nil
	}
	code := strings.TrimSpace(firstNonEmpty(strAny(payload["errorCode"], ""), strAny(payload["code"], "")))
	message := strings.TrimSpace(firstNonEmpty(strAny(payload["error"], ""), strAny(payload["message"], "")))
	kind := strings.TrimSpace(strAny(payload["kind"], ""))
	requestID := strings.TrimSpace(strAny(payload["requestId"], ""))
	parts := []string{}
	if code != "" {
		parts = append(parts, "code="+code)
	}
	if kind != "" {
		parts = append(parts, "kind="+kind)
	}
	if message != "" {
		parts = append(parts, "message="+message)
	}
	if requestID != "" {
		parts = append(parts, "request_id="+requestID)
	}
	switch code {
	case "registration_disallowed":
		parts = append(parts, "hint=OpenAI 拒绝创建该账号，通常是邮箱别名/域名/IP/风控环境被判定不可注册，建议换新别名或代理")
	case "invalid_auth_step":
		parts = append(parts, "hint=授权会话步骤与注册请求不匹配，请核对授权页最终路径和当前会话")
	case "invalid_state":
		parts = append(parts, "hint=登录会话已失效，需要重新开始注册流程")
	}
	if len(parts) == 0 {
		parts = append(parts, "payload="+truncateText(string(decoded), 300))
	}
	return fmt.Errorf("create account failed: %s", strings.Join(parts, " "))
}

func registerIdentityVerificationError(raw string) error {
	u, err := url.Parse(raw)
	if err == nil && (u.Host == "" || u.Host == "auth.openai.com") && strings.TrimRight(u.Path, "/") == "/verify-your-identity" {
		return errors.New("当前授权流程返回身份验证步骤（/verify-your-identity），身份验证未完成，已暂停自动修复")
	}
	return nil
}

func (s *registerSession) exchangeTokens(ctx context.Context, codeVerifier, code string) (map[string]any, error) {
	if strings.TrimSpace(codeVerifier) == "" {
		return nil, errors.New("oauth code_verifier is empty")
	}
	if strings.TrimSpace(code) == "" {
		return nil, errors.New("oauth callback code is empty")
	}
	oauth := s.oauthConfig()
	if oauth.clientID == codexOAuthClientID {
		return s.exchangeCodexTokens(ctx, oauth, codeVerifier, code)
	}
	body := map[string]any{
		"client_id":     oauth.clientID,
		"code_verifier": codeVerifier,
		"grant_type":    "authorization_code",
		"code":          code,
		"redirect_uri":  oauth.redirectURI,
	}
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	headers := map[string]string{
		"Content-Type": "application/json",
		"Accept":       "*/*",
		"Origin":       registerPlatformURL,
		"Referer":      oauth.referer,
		"Auth0-Client": registerAuth0Client,
	}
	var lastErr error
	for attempt := 1; attempt <= 2; attempt++ {
		resp, err := s.doBytes(ctx, stdhttp.MethodPost, oauth.tokenURL, headers, b, bytes.NewReader(b))
		if err == nil {
			if resp.StatusCode != 200 {
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
				resp.Body.Close()
				lastErr = registerHTTPError(stdhttp.MethodPost, oauth.tokenURL, resp.StatusCode, string(body))
			} else {
				var out map[string]any
				decodeErr := json.NewDecoder(resp.Body).Decode(&out)
				resp.Body.Close()
				if decodeErr == nil {
					return out, nil
				}
				lastErr = decodeErr
			}
		} else {
			lastErr = err
		}
		if attempt == 2 || ctx.Err() != nil || !registerShouldRetryOAuthToken(lastErr) {
			return nil, lastErr
		}
		if s.client != nil {
			s.client.CloseIdleConnections()
		}
		reportAccountRepairProgress(ctx, "OAuth token 请求暂时失败，重试一次")
		if !sleepContext(ctx, 500*time.Millisecond) {
			return nil, ctx.Err()
		}
	}
	return nil, lastErr
}

func registerShouldRetryOAuthToken(err error) bool {
	var exhausted *accountNetworkRetryExhaustedError
	if err == nil || errors.As(err, &exhausted) {
		return false
	}
	text := strings.ToLower(err.Error())
	return isTransientRegisterNetworkError(err) ||
		strings.Contains(text, "status=500") ||
		strings.Contains(text, "status=502") ||
		strings.Contains(text, "status=503") ||
		strings.Contains(text, "status=504")
}

func parseContinueCode(raw string) string {
	return parseContinueCodeDepth(raw, 0)
}

func parseContinueCodeDepth(raw string, depth int) string {
	if depth > 3 {
		return ""
	}
	raw = strings.TrimSpace(html.UnescapeString(raw))
	if raw == "" {
		return ""
	}
	// A few browser-facing envelopes serialize the callback as a JSON string
	// inside page.payload.url. Decode only small JSON objects/arrays here so a
	// nested {"url":"...?...code=..."} value is handled without treating
	// unrelated response fields as OAuth material.
	if strings.HasPrefix(raw, "{") || strings.HasPrefix(raw, "[") {
		var nested any
		if json.Unmarshal([]byte(raw), &nested) == nil {
			if object, ok := nested.(map[string]any); ok {
				if code := strings.TrimSpace(strAny(object["code"], "")); code != "" {
					return code
				}
				if callback, ok := object["continue_url"].(string); ok {
					if code := parseContinueCodeDepth(callback, depth+1); code != "" {
						return code
					}
				}
				if callback, ok := object["callback_url"].(string); ok {
					if code := parseContinueCodeDepth(callback, depth+1); code != "" {
						return code
					}
				}
				if callback, ok := object["url"].(string); ok {
					if code := parseContinueCodeDepth(callback, depth+1); code != "" {
						return code
					}
				}
			}
		}
	}
	for attempt := 0; attempt < 3; attempt++ {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		if code := strings.TrimSpace(u.Query().Get("code")); code != "" {
			return code
		}
		// A few callback responses put query parameters in the URL fragment.
		// Accept that form without logging or persisting the raw callback URL.
		if fragment := strings.TrimSpace(u.Fragment); fragment != "" {
			if values, err := url.ParseQuery(fragment); err == nil {
				if code := strings.TrimSpace(values.Get("code")); code != "" {
					return code
				}
				for _, values := range values {
					for _, value := range values {
						if code := parseContinueCodeDepth(value, depth+1); code != "" {
							return code
						}
					}
				}
			}
			if code := parseContinueCodeDepth(fragment, depth+1); code != "" {
				return code
			}
		}
		// Some auth responses wrap the real OAuth callback in a query or
		// fragment parameter such as callback_url/continue_url. Parse those
		// values recursively so an external_url wrapper cannot be mistaken for
		// a successful password verification without an OAuth code.
		for _, values := range u.Query() {
			for _, value := range values {
				if code := parseContinueCodeDepth(value, depth+1); code != "" {
					return code
				}
			}
		}
		// Some JSON envelopes double-encode the callback URL. Decode one layer
		// at a time and retry parsing, while keeping the number of passes bounded.
		decoded, err := url.PathUnescape(raw)
		if err != nil || decoded == raw {
			decoded, err = url.QueryUnescape(raw)
		}
		if err != nil || decoded == raw {
			break
		}
		raw = decoded
	}
	return ""
}

// oauthContinueURLFromPayload extracts a callback or next-step URL from the
// small JSON envelopes returned by the auth API. The provider has returned the
// callback both as top-level continue_url and as page.payload.url over time.
// Keep the traversal restricted to URL-like fields so unrelated error/code
// fields can never be mistaken for an OAuth callback.
func oauthContinueURLFromPayload(payload map[string]any) (string, string) {
	if len(payload) == 0 {
		return "", ""
	}
	var candidates []string
	var walk func(any, string)
	walk = func(value any, key string) {
		switch item := value.(type) {
		case map[string]any:
			for _, name := range []string{"continue_url", "callback_url", "redirect_uri", "location", "next_url", "url"} {
				if nested, ok := item[name]; ok {
					walk(nested, name)
				}
			}
			for name, nested := range item {
				if name == "continue_url" || name == "callback_url" || name == "redirect_uri" || name == "location" || name == "next_url" || name == "url" {
					continue
				}
				if _, ok := nested.(map[string]any); ok {
					walk(nested, name)
				}
			}
		case string:
			text := strings.TrimSpace(html.UnescapeString(item))
			if text == "" || key == "" {
				return
			}
			candidates = append(candidates, text)
		}
	}
	walk(payload, "root")
	var fallback string
	for _, candidate := range candidates {
		if fallback == "" {
			fallback = candidate
		}
		if code := parseContinueCode(candidate); code != "" {
			return candidate, code
		}
	}
	return fallback, ""
}

func registerPayloadPageType(payload map[string]any) string {
	page, _ := payload["page"].(map[string]any)
	return strings.TrimSpace(strAny(page["type"], "unknown"))
}
