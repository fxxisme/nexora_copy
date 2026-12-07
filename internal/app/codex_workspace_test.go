package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func codexWorkspaceTestToken(accountID, plan string) string {
	body, _ := json.Marshal(map[string]any{
		"email": "user@example.com",
		"https://api.openai.com/auth": map[string]string{
			"chatgpt_account_id": accountID,
			"chatgpt_plan_type":  plan,
		},
	})
	return "test." + base64.RawURLEncoding.EncodeToString(body) + ".test"
}

func TestCodexPasswordMFASelectsTeamBeforePersonal(t *testing.T) {
	for _, tc := range []struct {
		name       string
		workspaces []map[string]string
		wantID     string
		wantPlan   string
	}{
		{
			name: "personal listed before team",
			workspaces: []map[string]string{
				{"id": "personal-workspace", "kind": "personal"},
				{"id": "team-workspace", "kind": "organization", "name": "Test Team"},
			},
			wantID: "team-workspace", wantPlan: "team",
		},
		{
			name: "team listed before personal",
			workspaces: []map[string]string{
				{"id": "team-workspace", "kind": "organization"},
				{"id": "personal-workspace", "kind": "personal"},
			},
			wantID: "team-workspace", wantPlan: "business",
		},
		{
			name: "only personal",
			workspaces: []map[string]string{
				{"id": "personal-workspace", "kind": "personal"},
			},
			wantID: "personal-workspace", wantPlan: "free",
		},
		{
			name: "multiple teams select first available",
			workspaces: []map[string]string{
				{"id": "personal-workspace", "kind": "personal"},
				{"id": "first-team", "kind": "organization"},
				{"id": "second-team", "kind": "organization"},
			},
			wantID: "first-team", wantPlan: "team",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, err := newRegisterSession("", 30, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.close()
			session.oauthClientID = codexOAuthClientID
			session.accessFlowID = "test-flow"
			session.documentNavigationID = "test-navigation"
			var calls []string
			session.client.Transport = mfaRoundTripper(func(req *http.Request) (*http.Response, error) {
				calls = append(calls, req.URL.Path)
				status, body := http.StatusOK, `{}`
				headers := make(http.Header)
				switch req.URL.Path {
				case "/oauth/authorize":
					status = http.StatusFound
					headers.Set("Location", registerAuthBase+"/log-in/password")
					headers.Add("Set-Cookie", "auth-session=test-session; Path=/; Secure; HttpOnly")
				case "/log-in/password":
					body = "<html></html>"
				case "/backend-api/sentinel/req":
					body = `{"token":"sentinel-token"}`
				case "/api/accounts/password/verify":
					body = `{"page":{"type":"mfa_challenge","payload":{"factor_id":"factor-id","factors":[{"id":"factor-id","factor_type":"totp"}]}}}`
				case "/api/accounts/mfa/issue_challenge":
				case "/api/accounts/mfa/verify":
					encoded, _ := json.Marshal(map[string]any{
						"continue_url": registerAuthBase + "/sign-in-with-chatgpt/codex/consent",
						"page":         map[string]any{"type": "sign_in_with_chatgpt_codex_consent"},
						"oai-client-auth-session": map[string]any{
							"workspaces": tc.workspaces,
						},
					})
					body = string(encoded)
				case "/api/accounts/workspace/select":
					if req.Method != http.MethodPost || req.Header.Get("Referer") != registerAuthBase+"/sign-in-with-chatgpt/codex/consent" || req.Header.Get("X-Access-Flow-Invocation-Id") != "test-flow" || req.Header.Get("X-OpenAI-Document-Navigation-Id") != "test-navigation" {
						t.Fatal("workspace selection lost the active authorization context")
					}
					if cookie, err := req.Cookie("auth-session"); err != nil || cookie.Value != "test-session" {
						t.Fatal("workspace selection lost the authentication cookie")
					}
					var input map[string]any
					if err := json.NewDecoder(req.Body).Decode(&input); err != nil || input["workspace_id"] != tc.wantID || len(input) != 1 {
						t.Fatalf("selected wrong workspace, want %s", tc.wantID)
					}
					body = `{"continue_url":"http://127.0.0.1:1455/auth/callback?code=selected-workspace-code","page":{"type":"external_url"}}`
				case "/oauth/token":
					if err := req.ParseForm(); err != nil || req.PostForm.Get("code") != "selected-workspace-code" {
						t.Fatal("token exchange did not use the selected workspace's code")
					}
					token := codexWorkspaceTestToken(tc.wantID, tc.wantPlan)
					encoded, _ := json.Marshal(map[string]any{"access_token": token, "id_token": token, "refresh_token": "test-refresh"})
					body = string(encoded)
				default:
					t.Fatalf("unexpected request: %s", req.URL.Path)
				}
				return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})
			tokens, err := session.loginWithPassword(context.Background(), "user@example.com", "saved-password", "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ")
			if err != nil {
				t.Fatal(err)
			}
			meta := codexTokenMetadata(strAny(tokens["access_token"], ""), strAny(tokens["id_token"], ""))
			if meta["chatgpt_account_id"] != tc.wantID || meta["plan_type"] != tc.wantPlan {
				t.Fatal("exported token metadata does not match the selected workspace")
			}
			want := "/oauth/authorize,/log-in/password,/backend-api/sentinel/req,/api/accounts/password/verify,/api/accounts/mfa/issue_challenge,/backend-api/sentinel/req,/api/accounts/mfa/verify,/api/accounts/workspace/select,/oauth/token"
			if strings.Join(calls, ",") != want {
				t.Fatalf("unexpected authorization sequence: %v", calls)
			}
		})
	}
}

func TestCodexTeamSelectionFailureDoesNotSelectPersonal(t *testing.T) {
	for _, tc := range []struct {
		name        string
		workspaces  []any
		status      int
		response    string
		wantSelects int
	}{
		{
			name: "team rejected",
			workspaces: []any{
				map[string]any{"id": "personal-workspace", "kind": "personal"},
				map[string]any{"id": "team-workspace", "kind": "organization"},
			},
			status: http.StatusForbidden, response: `{"error":{"code":"access_denied"}}`, wantSelects: 1,
		},
		{
			name: "team response missing callback",
			workspaces: []any{
				map[string]any{"id": "personal-workspace", "kind": "personal"},
				map[string]any{"id": "team-workspace", "kind": "organization"},
			},
			status: http.StatusOK, response: `{"page":{"type":"sign_in_with_chatgpt_codex_consent"}}`, wantSelects: 1,
		},
		{
			name: "team missing ID",
			workspaces: []any{
				map[string]any{"id": "personal-workspace", "kind": "personal"},
				map[string]any{"kind": "organization"},
			},
		},
		{name: "workspace list missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selects := 0
			session := &registerSession{oauthClientID: codexOAuthClientID, client: &http.Client{
				Transport: mfaRoundTripper(func(req *http.Request) (*http.Response, error) {
					selects++
					var input map[string]any
					if req.URL.Path != "/api/accounts/workspace/select" || json.NewDecoder(req.Body).Decode(&input) != nil || input["workspace_id"] != "team-workspace" {
						t.Fatal("selected personal workspace or restarted authorization after Team selection failed")
					}
					return &http.Response{StatusCode: tc.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.response)), Request: req}, nil
				}),
			}}
			_, err := session.completeCodexWorkspaceSelection(context.Background(), "device-id", map[string]any{
				"page": map[string]any{"type": "sign_in_with_chatgpt_codex_consent"},
				"oai-client-auth-session": map[string]any{
					"workspaces": tc.workspaces,
				},
			})
			if err == nil || selects != tc.wantSelects || session.oauthWorkspaceID != "" {
				t.Fatalf("selects=%d, expected=%d, err=%v", selects, tc.wantSelects, err)
			}
		})
	}
}

func TestCodexSelectedTeamRejectsPersonalToken(t *testing.T) {
	requests := 0
	session := &registerSession{oauthClientID: codexOAuthClientID, oauthWorkspaceID: "team-workspace", client: &http.Client{
		Transport: mfaRoundTripper(func(req *http.Request) (*http.Response, error) {
			requests++
			token := codexWorkspaceTestToken("personal-workspace", "free")
			body, _ := json.Marshal(map[string]any{"access_token": token, "id_token": token})
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(body))), Request: req}, nil
		}),
	}}
	tokens, err := session.exchangeTokens(context.Background(), "verifier", "one-time-code")
	if err == nil || !strings.Contains(err.Error(), "所选工作区不一致") || tokens != nil || requests != 1 {
		t.Fatalf("personal token was accepted for Team: requests=%d err=%v", requests, err)
	}
}

func TestCodexMetadataKeepsAuthorizedWorkspaceAndAccessExpiry(t *testing.T) {
	accessClaims := map[string]any{
		"exp": 2000000000,
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "personal-workspace",
			"chatgpt_plan_type":  "free",
		},
	}
	idClaims := map[string]any{
		"exp": 1900000000,
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "team-workspace",
			"chatgpt_plan_type":  "team",
		},
	}
	token := func(claims map[string]any) string {
		raw, _ := json.Marshal(claims)
		return "test." + base64.RawURLEncoding.EncodeToString(raw) + ".test"
	}
	meta := codexTokenMetadata(token(accessClaims), token(idClaims))
	if meta["chatgpt_account_id"] != "team-workspace" || meta["plan_type"] != "team" || meta["expires_at"] != time.Unix(2000000000, 0).UTC().Format(time.RFC3339) {
		t.Fatal("metadata lost the authorized workspace or the access token expiry")
	}
	delete(idClaims["https://api.openai.com/auth"].(map[string]any), "chatgpt_plan_type")
	meta = codexTokenMetadata(token(accessClaims), token(idClaims))
	if meta["chatgpt_account_id"] != "team-workspace" || meta["plan_type"] != "" {
		t.Fatal("mixed the personal plan into the Team workspace")
	}
}
