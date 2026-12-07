package app

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"

	fhttp "github.com/bogdanfinn/fhttp"
)

func TestBatchOAuthPasswordMFAUsesConsistentClient(t *testing.T) {
	for _, tc := range []struct {
		name          string
		sessionClient string
		clientID      string
		authorizePath string
		tokenPath     string
		redirectURI   string
	}{
		{
			name: "registration default", clientID: webOAuthClientID,
			authorizePath: "/api/accounts/authorize", tokenPath: "/api/accounts/oauth/token",
			redirectURI: registerPlatformURL + "/auth/callback",
		},
		{
			name: "web", sessionClient: webOAuthClientID, clientID: webOAuthClientID,
			authorizePath: "/api/accounts/authorize", tokenPath: "/api/accounts/oauth/token",
			redirectURI: registerPlatformURL + "/auth/callback",
		},
		{
			name: "codex", sessionClient: codexOAuthClientID, clientID: codexOAuthClientID,
			authorizePath: "/oauth/authorize", tokenPath: "/oauth/token",
			redirectURI: "http://127.0.0.1:1455/auth/callback",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jar, err := cookiejar.New(nil)
			if err != nil {
				t.Fatal(err)
			}
			var authorize url.Values
			var calls []string
			session := &registerSession{oauthClientID: tc.sessionClient, client: &http.Client{Jar: jar}}
			session.client.Transport = mfaRoundTripper(func(req *http.Request) (*http.Response, error) {
				calls = append(calls, req.URL.Path)
				status, body := http.StatusOK, `{}`
				headers := make(http.Header)
				switch req.URL.Path {
				case "/api/accounts/authorize", "/oauth/authorize":
					authorize = req.URL.Query()
					if req.URL.Path != tc.authorizePath || authorize.Get("client_id") != tc.clientID || authorize.Get("redirect_uri") != tc.redirectURI {
						t.Fatalf("authorization used wrong client: path=%s client=%s redirect=%s", req.URL.Path, authorize.Get("client_id"), authorize.Get("redirect_uri"))
					}
					if authorize.Get("login_hint") != "user@example.com" || authorize.Get("code_challenge_method") != "S256" || authorize.Get("state") == "" {
						t.Fatal("authorization lost email, PKCE or state")
					}
					if tc.sessionClient == codexOAuthClientID {
						if authorize.Get("id_token_add_organizations") != "true" || authorize.Get("codex_cli_simplified_flow") != "true" {
							t.Fatal("missing Codex authorization parameters")
						}
						if authorize.Has("audience") || authorize.Has("auth0Client") {
							t.Fatal("Codex authorization contains Platform parameters")
						}
					}
					status = http.StatusFound
					headers.Set("Location", registerAuthBase+"/log-in/password")
				case "/log-in/password":
					body = "<html></html>"
				case "/backend-api/sentinel/req":
					body = `{"token":"sentinel-token"}`
				case "/api/accounts/password/verify":
					var input map[string]any
					if err := json.NewDecoder(req.Body).Decode(&input); err != nil || input["password"] != "saved-password" {
						t.Fatal("password not submitted correctly")
					}
					body = `{"page":{"type":"mfa_challenge","payload":{"factor_id":"factor-id","factors":[{"id":"factor-id","factor_type":"totp"}]}}}`
				case "/api/accounts/mfa/issue_challenge":
				case "/api/accounts/mfa/verify":
					var input map[string]any
					if err := json.NewDecoder(req.Body).Decode(&input); err != nil || len(strAny(input["code"], "")) != 6 {
						t.Fatal("missing TOTP verification")
					}
					callback := tc.redirectURI + "?code=one-time-code&state=" + url.QueryEscape(authorize.Get("state"))
					encoded, _ := json.Marshal(map[string]any{"continue_url": callback, "page": map[string]any{"type": "external_url"}})
					body = string(encoded)
				case "/api/accounts/oauth/token", "/oauth/token":
					if req.URL.Path != tc.tokenPath {
						t.Fatalf("token path=%s, want %s", req.URL.Path, tc.tokenPath)
					}
					var input map[string]any
					if tc.sessionClient == codexOAuthClientID {
						if req.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
							t.Fatal("Codex token exchange must use form encoding")
						}
						if err := req.ParseForm(); err != nil {
							t.Fatal(err)
						}
						input = make(map[string]any)
						for key := range req.PostForm {
							input[key] = req.PostForm.Get(key)
						}
					} else {
						if req.Header.Get("Content-Type") != "application/json" {
							t.Fatal("Web token exchange must retain JSON encoding")
						}
						if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
							t.Fatal(err)
						}
					}
					if input["client_id"] != authorize.Get("client_id") || input["redirect_uri"] != authorize.Get("redirect_uri") || input["code"] != "one-time-code" || input["grant_type"] != "authorization_code" {
						t.Fatal("token exchange does not match the authorization request")
					}
					hash := sha256.Sum256([]byte(strAny(input["code_verifier"], "")))
					if base64.RawURLEncoding.EncodeToString(hash[:]) != authorize.Get("code_challenge") {
						t.Fatal("token exchange used a different PKCE verifier")
					}
					body = `{"access_token":"test-access","refresh_token":"test-refresh","id_token":"test-id"}`
				default:
					t.Fatalf("unexpected request: %s", req.URL.Path)
				}
				return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})
			tokens, err := session.loginWithPassword(context.Background(), "user@example.com", "saved-password", "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ")
			if err != nil || strAny(tokens["access_token"], "") != "test-access" {
				t.Fatalf("login failed: %v", err)
			}
			want := []string{tc.authorizePath, "/log-in/password", "/backend-api/sentinel/req", "/api/accounts/password/verify", "/api/accounts/mfa/issue_challenge", "/backend-api/sentinel/req", "/api/accounts/mfa/verify", tc.tokenPath}
			if strings.Join(calls, ",") != strings.Join(want, ",") {
				t.Fatalf("requests=%v, want %v", calls, want)
			}
		})
	}
}

func TestCodexTokenExchangeDoesNotReplayConsumedCode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		err    error
	}{
		{name: "invalid grant", status: 400, body: `{"error":"invalid_grant"}`},
		{name: "timeout after write", err: context.DeadlineExceeded},
		{name: "connection lost after write", err: io.EOF},
		{name: "server error", status: 503, body: `{"error":"temporarily_unavailable"}`},
		{name: "truncated success", status: 200, body: `{"access_token":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts := 0
			session := &registerSession{oauthClientID: codexOAuthClientID, client: &http.Client{
				Transport: mfaRoundTripper(func(req *http.Request) (*http.Response, error) {
					attempts++
					if tc.err != nil {
						return nil, tc.err
					}
					return &http.Response{StatusCode: tc.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.body)), Request: req}, nil
				}),
			}}
			_, err := session.exchangeTokens(context.Background(), "verifier", "one-time-code")
			if err == nil || attempts != 1 {
				t.Fatalf("attempts=%d, err=%v", attempts, err)
			}
			if tc.err != nil && !errors.Is(err, tc.err) {
				t.Fatalf("lost transport error: %v", err)
			}
		})
	}
}

func TestCodexTokenExchangeDoesNotFollowRedirect(t *testing.T) {
	attempts := 0
	session := &registerSession{oauthClientID: codexOAuthClientID, client: &http.Client{
		Transport: mfaRoundTripper(func(req *http.Request) (*http.Response, error) {
			attempts++
			return &http.Response{
				StatusCode: http.StatusTemporaryRedirect,
				Header:     http.Header{"Location": []string{registerAuthBase + "/unexpected-token-endpoint"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		}),
	}}
	if _, err := session.exchangeTokens(context.Background(), "verifier", "one-time-code"); err == nil || attempts != 1 {
		t.Fatalf("attempts=%d, err=%v", attempts, err)
	}
}

func TestCodexTokenExchangeWithCurl(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "success"},
		{name: "connection lost", err: io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, err := newRegisterSession("", 30, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.close()
			session.oauthClientID = codexOAuthClientID
			session.client.Transport = mfaRoundTripper(func(req *http.Request) (*http.Response, error) {
				t.Fatal("Codex exchange unexpectedly used the standard transport")
				return nil, errors.New("unexpected transport")
			})
			attempts := 0
			session.curl = upstreamDoerFunc(func(req *fhttp.Request) (*fhttp.Response, error) {
				attempts++
				raw, err := io.ReadAll(req.Body)
				if err != nil {
					t.Fatal(err)
				}
				form, err := url.ParseQuery(string(raw))
				if err != nil || req.URL.String() != codexOAuthTokenURL || form.Get("client_id") != codexOAuthClientID || form.Get("code") != "code+with&reserved=characters" || form.Get("code_verifier") != "test-verifier" {
					t.Fatal("curl lost the Codex token endpoint or form encoding")
				}
				if req.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
					t.Fatal("curl lost the form content type")
				}
				if tc.err != nil {
					return nil, tc.err
				}
				return upstreamTestResponse(http.StatusOK, `{"access_token":"test-access"}`), nil
			})
			tokens, err := session.exchangeTokens(context.Background(), "test-verifier", "code+with&reserved=characters")
			if attempts != 1 {
				t.Fatalf("attempts=%d, want 1", attempts)
			}
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Fatalf("lost transport error: %v", err)
				}
			} else if err != nil || strAny(tokens["access_token"], "") != "test-access" {
				t.Fatalf("exchange failed: %v", err)
			}
		})
	}
}
