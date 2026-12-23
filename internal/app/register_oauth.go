package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

type registerOAuthConfig struct {
	clientID     string
	authorizeURL string
	redirectURI  string
	tokenURL     string
	referer      string
}

// Authorizing and exchanging a code must use the same client and redirect.
// Codex uses the CLI OAuth endpoints; Platform's Auth0 wrapper issues codes
// for the Web client and cannot be mixed with a Codex token exchange.
func (s *registerSession) oauthConfig() registerOAuthConfig {
	clientID := firstNonEmpty(strings.TrimSpace(s.oauthClientID), webOAuthClientID)
	if clientID == codexOAuthClientID {
		return registerOAuthConfig{
			clientID:     clientID,
			authorizeURL: registerAuthBase + "/oauth/authorize",
			redirectURI:  "http://127.0.0.1:1455/auth/callback",
			tokenURL:     codexOAuthTokenURL,
			referer:      registerAuthBase + "/",
		}
	}
	return registerOAuthConfig{
		clientID:     clientID,
		authorizeURL: registerAuthBase + "/api/accounts/authorize",
		redirectURI:  registerPlatformURL + "/auth/callback",
		tokenURL:     registerAuthBase + "/api/accounts/oauth/token",
		referer:      registerPlatformURL + "/",
	}
}

type codexAuthorizationWorkspace struct {
	id   string
	kind string
}

func preferredCodexWorkspace(payload map[string]any) (codexAuthorizationWorkspace, error) {
	authSession := mapAny(payload["oai-client-auth-session"])
	workspaces, _ := authSession["workspaces"].([]any)
	if len(workspaces) == 0 {
		workspaces, _ = payload["workspaces"].([]any)
	}
	var personal codexAuthorizationWorkspace
	hasOrganization := false
	for _, raw := range workspaces {
		workspace := mapAny(raw)
		id := strings.TrimSpace(strAny(workspace["id"], ""))
		kind := strings.ToLower(strings.TrimSpace(strAny(workspace["kind"], "")))
		switch kind {
		case "organization":
			hasOrganization = true
			if id != "" {
				return codexAuthorizationWorkspace{id: id, kind: kind}, nil
			}
		case "personal":
			if personal.id == "" && id != "" {
				personal = codexAuthorizationWorkspace{id: id, kind: kind}
			}
		}
	}
	if hasOrganization {
		return codexAuthorizationWorkspace{}, errors.New("Codex Team 工作区信息不完整，未改选个人工作区")
	}
	if personal.id != "" {
		return personal, nil
	}
	return codexAuthorizationWorkspace{}, errors.New("Codex 授权未返回可用工作区，请重新发起授权")
}

func (s *registerSession) completeCodexWorkspaceSelection(ctx context.Context, deviceID string, payload map[string]any) (map[string]any, error) {
	if s.oauthConfig().clientID != codexOAuthClientID {
		return payload, nil
	}
	continueURL, code := oauthContinueURLFromPayload(payload)
	if code != "" {
		return payload, nil
	}
	const consentPath = "/sign-in-with-chatgpt/codex/consent"
	u, _ := url.Parse(continueURL)
	isConsentURL := u != nil && (u.Host == "" || u.Host == "auth.openai.com") && strings.TrimRight(u.Path, "/") == consentPath
	if registerPayloadPageType(payload) != "sign_in_with_chatgpt_codex_consent" && !isConsentURL {
		return payload, nil
	}
	workspace, err := preferredCodexWorkspace(payload)
	if err != nil {
		return nil, err
	}
	if workspace.kind == "organization" {
		reportAccountRepairProgress(ctx, "选择 Team 工作区")
	} else {
		reportAccountRepairProgress(ctx, "未发现 Team 工作区，选择个人工作区")
	}
	headers := s.registerCommonJSONHeaders(deviceID, registerAuthBase+consentPath)
	text, _, err := s.requestTextResponse(ctx, http.MethodPost, registerAuthBase+"/api/accounts/workspace/select", headers, map[string]string{
		"workspace_id": workspace.id,
	}, http.StatusOK)
	if err != nil {
		return nil, fmt.Errorf("Codex 工作区选择失败，未改选其他工作区: %w", err)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(text), &result); err != nil {
		return nil, fmt.Errorf("解析 Codex 工作区选择响应: %w", err)
	}
	continueURL, code = oauthContinueURLFromPayload(result)
	if code == "" {
		resolvedURL, err := s.resolveOAuthContinueURL(ctx, continueURL)
		if err != nil {
			return nil, err
		}
		if resolvedURL != "" {
			result["continue_url"] = resolvedURL
			code = parseContinueCode(resolvedURL)
		}
	}
	if code == "" {
		return nil, fmt.Errorf("Codex 工作区选择后未返回授权码 (page=%s)", registerPayloadPageType(result))
	}
	s.oauthWorkspaceID = workspace.id
	return result, nil
}

func (s *registerSession) exchangeCodexTokens(ctx context.Context, oauth registerOAuthConfig, codeVerifier, code string) (map[string]any, error) {
	form := url.Values{
		"client_id":     {oauth.clientID},
		"code_verifier": {codeVerifier},
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {oauth.redirectURI},
	}
	body := []byte(form.Encode())
	headers := map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
		"Accept":       "application/json",
		"Origin":       registerAuthBase,
		"Referer":      oauth.referer,
	}
	// A timeout, EOF, 5xx or malformed success can occur after the one-time
	// code was consumed. Send it once, without redirects or the shared retry
	// wrappers. A fresh authorization is required if its result is unknown.
	session := *s
	client := *s.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	session.client = &client
	resp, err := session.doBytesOnce(ctx, http.MethodPost, oauth.tokenURL, headers, body, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("Codex token 兑换结果未确认，请重新发起授权: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("Codex 授权码兑换失败，请重新发起授权: %w", registerHTTPError(http.MethodPost, oauth.tokenURL, resp.StatusCode, string(raw)))
	}
	var tokens map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&tokens); err != nil {
		return nil, fmt.Errorf("Codex token 响应不完整，请重新发起授权: %w", err)
	}
	if strings.TrimSpace(strAny(tokens["access_token"], "")) == "" {
		return nil, errors.New("Codex token 响应缺少 access_token，请重新发起授权")
	}
	if s.oauthWorkspaceID != "" {
		meta := codexTokenMetadata(strAny(tokens["access_token"], ""), strAny(tokens["id_token"], ""))
		if meta["chatgpt_account_id"] != s.oauthWorkspaceID {
			return nil, errors.New("Codex 返回的令牌与所选工作区不一致，未完成授权")
		}
	}
	return tokens, nil
}
