package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"
	"time"
)

func TestPendingMFAKeySurvivesUpdatesAndRestart(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	email, secret := "partial@icloud.com", "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	if err := s.register.savePendingPassword(email, "password", "待接续"); err != nil {
		t.Fatal(err)
	}
	if err := s.register.savePendingMFA("PARTIAL@icloud.com", "pending", secret); err != nil {
		t.Fatal(err)
	}
	if err := s.register.savePendingPassword(email, "password", "重新修复"); err != nil {
		t.Fatal(err)
	}
	if err := s.register.confirmPendingPassword(email, "password"); err != nil {
		t.Fatal(err)
	}
	reloaded := newRegisterService(t.TempDir(), s.store)
	items := reloaded.snapshot().PendingPasswords
	if len(items) != 1 || items[0].MFASecret != secret || items[0].MFAStatus != "pending" || items[0].PasswordStatus != "confirmed" {
		t.Fatal("state/password update or restart lost the saved MFA key")
	}
}

func TestPendingRegistrationUsesSavedMFAKey(t *testing.T) {
	for _, source := range []string{"checkpoint", "session", "exchange-fails", "checkpoint-save-fails", "pooled-pending", "missing"} {
		t.Run(source, func(t *testing.T) {
			s := pendingRecoveryTestServer(t)
			email, password, secret := "partial@icloud.com", "password", "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
			if err := s.register.savePendingPassword(email, password, "待接续"); err != nil {
				t.Fatal(err)
			}
			if source == "checkpoint" || source == "checkpoint-save-fails" {
				if err := s.register.savePendingMFA(email, "pending", secret); err != nil {
					t.Fatal(err)
				}
				s.register = newRegisterService(t.TempDir(), s.store)
				s.register.server = s
			}
			jar, _ := cookiejar.New(nil)
			requests := []string{}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			session := &registerSession{client: &http.Client{Jar: jar, Transport: mfaRoundTripper(func(req *http.Request) (*http.Response, error) {
				requests = append(requests, req.URL.Path)
				status, body := http.StatusOK, `{}`
				headers := http.Header{}
				switch req.URL.Path {
				case "/api/accounts/authorize":
					status = http.StatusFound
					headers.Set("Location", registerAuthBase+"/log-in/password")
				case "/log-in/password":
					body = "<html></html>"
				case "/backend-api/sentinel/req":
					body = `{"token":"sentinel-token"}`
				case "/api/accounts/password/verify":
					body = `{"page":{"type":"mfa_challenge","payload":{"factor_id":"factor","factors":[{"id":"factor","factor_type":"totp"}]}}}`
				case "/api/accounts/mfa/issue_challenge":
				case "/api/accounts/mfa/verify":
					var input map[string]string
					if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
						t.Fatal(err)
					}
					code := input["code"]
					matched := false
					for offset := -1; offset <= 1; offset++ {
						expected, _ := registerTOTP(secret, time.Now().Add(time.Duration(offset)*30*time.Second))
						matched = matched || code == expected
					}
					if !matched {
						t.Error("MFA challenge did not use this email's saved key")
					}
					body = `{"continue_url":"https://platform.openai.com/auth/callback?code=oauth-code","page":{"type":"external_url"}}`
				case "/api/accounts/oauth/token":
					body = `{"access_token":"saved-token","refresh_token":"saved-refresh"}`
					if source == "exchange-fails" {
						status, body = http.StatusBadRequest, `{"error":{"code":"invalid_grant"}}`
					}
					if source == "checkpoint-save-fails" {
						// Account rows still work; only the secondary recovery
						// document store is unavailable after successful login.
						closed := NewStore(t.TempDir())
						_ = closed.Close()
						s.register.store = closed
					}
				default:
					t.Errorf("unexpected request after existing MFA: %s", req.URL.Path)
					status = http.StatusBadRequest
				}
				return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})}}
			if source == "session" || source == "exchange-fails" {
				session.loginMFASecret = secret
			}
			s.register.signupBrowserFactory = func(context.Context, *registerSession, string, string, registerProfileConfig, func(context.Context, time.Time) (string, error)) (map[string]any, error) {
				t.Fatal("MFA login must not fall back to signup")
				return nil, nil
			}
			saved := 0
			ctx = context.WithValue(ctx, registerTokenSavedKey{}, func() {
				saved++
				cancel() // Do not start an unrelated background profile refresh.
			})
			provider := &passwordlessRegisterTestProvider{registerProviderBase{sess: session}, t}
			if source == "pooled-pending" {
				s.accountLoginSessionFactory = func(string, int) (*registerSession, error) { return session, nil }
				old := Account{AccessToken: "old-token", Email: &email, Password: &password, MFAStatus: "pending", MFASecret: &secret}
				next, err := s.reLoginAccountWithPasswordSecret(ctx, old, "")
				if err != nil || next.AccessToken != "saved-token" || ptrString(next.MFASecret) != secret || next.MFAStatus != "enabled" {
					t.Fatal("pooled recovery ignored a saved key whose activation status was uncertain")
				}
				return
			}
			err := s.register.resumePendingRegisterAccount(ctx, provider, &registerMailbox{Address: email}, password, 1)
			accounts := s.store.LoadAccounts()
			if source == "missing" {
				if !errors.Is(err, errRegisterMFASecretMissing) || len(accounts) != 0 || saved != 0 ||
					strings.Contains(strings.Join(requests, ","), "/mfa/") {
					t.Fatal("missing key triggered MFA guesses, token persistence or an unrelated fallback")
				}
				if s.register.pendingPasswordForEmail(email) != password {
					t.Fatal("missing key discarded the saved password")
				}
				return
			}
			if source == "exchange-fails" {
				reloaded := newRegisterService(t.TempDir(), s.store)
				key, status := reloaded.pendingMFAForEmail(email)
				if err == nil || len(accounts) != 0 || saved != 0 || key != secret || status != "enabled" {
					t.Fatal("OAuth exchange failure discarded a key already verified upstream")
				}
				return
			}
			if err != nil || saved != 1 || len(accounts) != 1 || accounts[0].AccessToken != "saved-token" ||
				ptrString(accounts[0].MFASecret) != secret || accounts[0].MFAStatus != "enabled" {
				t.Fatal("saved MFA key was not used and retained when the recovered token entered the pool")
			}
			want := "/api/accounts/authorize,/log-in/password,/backend-api/sentinel/req,/api/accounts/password/verify,/api/accounts/mfa/issue_challenge,/backend-api/sentinel/req,/api/accounts/mfa/verify,/api/accounts/oauth/token"
			if strings.Join(requests, ",") != want {
				t.Fatal("pending recovery did not follow password -> MFA -> OAuth token")
			}
		})
	}
}

func TestMFAEnrollmentSavesKeyBeforeActivation(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	email, secret := "partial@icloud.com", "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	if err := s.register.savePendingPassword(email, "password", "待补全"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.SaveAccounts([]Account{{AccessToken: "token", Email: &email, MFAStatus: "pending"}}); err != nil {
		t.Fatal(err)
	}
	err := s.register.enableRegisterMFAWithRequest(t.Context(), s.store.LoadAccounts()[0], func(path string, body map[string]string) (map[string]any, error) {
		if path == "/enroll" {
			return map[string]any{"secret": secret, "session_id": "enrollment"}, nil
		}
		reloaded := newRegisterService(t.TempDir(), s.store)
		pending := reloaded.snapshot().PendingPasswords
		accounts := s.store.LoadAccounts()
		if len(pending) != 1 || pending[0].MFASecret != secret || len(accounts) != 1 || ptrString(accounts[0].MFASecret) != secret {
			t.Fatal("activation started before the MFA key was durably saved")
		}
		return nil, io.EOF // Activation may have succeeded before the connection closed.
	})
	if err == nil || ptrString(s.store.LoadAccounts()[0].MFASecret) != secret {
		t.Fatal("activation disconnect discarded the enrollment key")
	}
	err = s.register.enableRegisterMFAWithRequest(t.Context(), s.store.LoadAccounts()[0], func(string, map[string]string) (map[string]any, error) {
		return nil, errors.New("HTTP 409")
	})
	account := s.store.LoadAccounts()[0]
	if err == nil || ptrString(account.MFASecret) != secret || account.MFAStatus != "pending" {
		t.Fatal("a later failed enrollment discarded the uncertain activation's key")
	}
}

func TestMFAEnrollmentRequiresSavedTokenAndPreservesEnabledKey(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	request := func(string, map[string]string) (map[string]any, error) {
		t.Fatal("enrollment called without durable token or with MFA already enabled")
		return nil, nil
	}
	if err := s.register.enableRegisterMFAWithRequest(t.Context(), Account{AccessToken: "missing-token"}, request); err == nil {
		t.Fatal("enrollment accepted a missing token")
	}
	secret, email := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ", "partial@icloud.com"
	if err := s.store.SaveAccounts([]Account{{AccessToken: "token", Email: &email, MFASecret: &secret, MFAStatus: "enabled"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.register.enableRegisterMFAWithRequest(t.Context(), s.store.LoadAccounts()[0], request); err != nil {
		t.Fatal(err)
	}
}
