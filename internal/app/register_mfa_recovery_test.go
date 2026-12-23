package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"
)

func TestMFAEnrollment401ReauthorizesSameAccountOnce(t *testing.T) {
	for _, scenario := range []string{"recovered", "still-rejected", "wrong-identity", "activation-rejected", "signup-blocked", "legacy-activated", "legacy-unconfirmed", "legacy-inactive", "legacy-status-unknown", "legacy-status-rejected", "legacy-totp-present"} {
		t.Run(scenario, func(t *testing.T) {
			s := pendingRecoveryTestServer(t)
			email, password := "mfa-repair@example.com", "confirmed-password"
			account := Account{Email: &email, Password: &password, PasswordStatus: "confirmed",
				AccessToken: "old-token", SourceType: "web", MFAStatus: "pending", RegistrationCompleted: true, Status: "active"}
			if strings.HasPrefix(scenario, "legacy-") {
				secret := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
				account.MFASecret = &secret
			}
			if err := s.store.SaveAccounts([]Account{account}); err != nil {
				t.Fatal(err)
			}
			logins, oldEnrolls, newEnrolls, activations := 0, 0, 0, 0
			proxyURL := "http://127.0.0.1:18001"
			factory := func(proxy string, _ int) (*registerSession, error) {
				if proxy != proxyURL {
					t.Fatal("MFA reauthorization changed the task route")
				}
				jar, _ := cookiejar.New(nil)
				return &registerSession{client: &http.Client{Jar: jar, Transport: mfaRoundTripper(func(req *http.Request) (*http.Response, error) {
					status, body := http.StatusOK, `{}`
					headers := make(http.Header)
					switch req.URL.Path {
					case "/api/accounts/authorize":
						logins++
						status = http.StatusFound
						headers.Set("Location", registerAuthBase+"/log-in/password")
						if scenario == "signup-blocked" {
							headers.Set("Location", registerAuthBase+"/create-account/password")
						}
					case "/log-in/password", "/create-account/password":
						body = "<html></html>"
					case "/backend-api/sentinel/req":
						body = `{"token":"synthetic-sentinel"}`
					case "/api/accounts/password/verify":
						body = `{"continue_url":"https://platform.openai.com/auth/callback?code=synthetic-code"}`
						if scenario == "legacy-activated" {
							body = `{"page":{"type":"mfa_challenge","payload":{"factor_id":"existing-factor","factors":[{"id":"existing-factor","factor_type":"totp"}]}}}`
						}
					case "/api/accounts/mfa/issue_challenge":
					case "/api/accounts/mfa/verify":
						body = `{"continue_url":"https://platform.openai.com/auth/callback?code=synthetic-code"}`
					case "/api/accounts/oauth/token":
						body = `{"access_token":"new-token","refresh_token":"new-refresh"}`
					case "/backend-api/me":
						if req.Header.Get("Authorization") != "Bearer new-token" {
							t.Error("new login was not checked with its own token")
						}
						body = `{"email":"mfa-repair@example.com"}`
						if scenario == "wrong-identity" {
							body = `{"email":"another@example.com"}`
						}
					case "/backend-api/accounts/mfa_info":
						if req.Method != http.MethodGet || req.Header.Get("Authorization") != "Bearer new-token" {
							t.Error("MFA status was not read using the new login")
						}
						body = `{"mfa_enabled":true,"factors":{"totp":[]}}`
						switch scenario {
						case "legacy-inactive":
							body = `{"mfa_enabled":false,"factors":{"totp":[]}}`
						case "legacy-status-unknown":
							body = `{}`
						case "legacy-status-rejected":
							status = http.StatusUnauthorized
						case "legacy-totp-present":
							body = `{"mfa_enabled":false,"factors":{"totp":[{"id":"existing"}]}}`
						}
					case "/backend-api/accounts/mfa/enroll":
						if req.Header.Get("Authorization") == "Bearer old-token" {
							oldEnrolls++
							if scenario != "activation-rejected" {
								status = http.StatusUnauthorized
								body = `{"detail":"opaque upstream message must not leak"}`
								break
							}
						} else if req.Header.Get("Authorization") == "Bearer new-token" {
							newEnrolls++
							if stored := s.accountByEmail(email); stored == nil || stored.AccessToken != "new-token" {
								t.Error("MFA retried before the new token was saved")
							}
							if scenario == "still-rejected" {
								status = http.StatusUnauthorized
								break
							}
						} else {
							t.Error("unexpected MFA bearer credential")
						}
						body = `{"secret":"JBSWY3DPEHPK3PXP","session_id":"synthetic-enrollment"}`
					case "/backend-api/accounts/mfa/user/activate_enrollment":
						activations++
						body = `{"success":true}`
						if scenario == "activation-rejected" {
							status = http.StatusUnauthorized
						}
					default:
						t.Errorf("unexpected registration/mailbox request during MFA recovery: %s", req.URL.Path)
						status = http.StatusBadRequest
					}
					return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
				})}}, nil
			}
			s.accountLoginSessionFactory = factory
			session, err := factory(proxyURL, 45)
			if err != nil {
				t.Fatal(err)
			}
			session.proxyRoute = proxyRoute{URL: proxyURL}
			defer session.close()
			err = s.register.completeRegisterMFA(t.Context(), session, account, "test-device")
			if (err == nil) != (scenario == "recovered" || scenario == "legacy-activated" || scenario == "legacy-inactive") {
				t.Fatalf("unexpected recovery outcome for %s: %v", scenario, err)
			}
			current := s.accountByEmail(email)
			wantOldEnrolls := 1
			if strings.HasPrefix(scenario, "legacy-") {
				wantOldEnrolls = 0
			}
			if current == nil || !current.RegistrationCompleted || current.PasswordStatus != "confirmed" ||
				ptrString(current.Password) != password || current.Status != "active" || oldEnrolls != wantOldEnrolls {
				t.Fatal("MFA failure changed account registration, password or serving status")
			}
			if err != nil && strings.Contains(err.Error(), "opaque upstream") {
				t.Fatal("MFA error exposed the upstream response")
			}
			switch scenario {
			case "recovered":
				if logins != 1 || newEnrolls != 1 || activations != 1 || current.AccessToken != "new-token" || current.MFAStatus != "enabled" {
					t.Fatal("MFA was not recovered with exactly one new authorization")
				}
			case "still-rejected":
				if logins != 1 || newEnrolls != 1 || activations != 0 || current.AccessToken != "new-token" {
					t.Fatal("persistent MFA rejection repeated authorization or lost its new token")
				}
			case "wrong-identity":
				if logins != 1 || newEnrolls != 0 || current.AccessToken != "old-token" {
					t.Fatal("wrong identity replaced the original account")
				}
			case "activation-rejected":
				if logins != 0 || newEnrolls != 0 || activations != 1 || ptrString(current.MFASecret) == "" {
					t.Fatal("activation rejection reauthorized/reenrolled or discarded its seed")
				}
			case "signup-blocked":
				if logins != 1 || newEnrolls != 0 || current.AccessToken != "old-token" {
					t.Fatal("MFA retry started signup or replaced the original token")
				}
			case "legacy-activated":
				if logins != 1 || newEnrolls != 0 || activations != 0 || current.MFAStatus != "enabled" ||
					ptrString(current.MFASecret) != ptrString(account.MFASecret) {
					t.Fatal("existing MFA was not confirmed using its original key")
				}
			case "legacy-unconfirmed":
				if logins != 1 || newEnrolls != 0 || activations != 0 || current.MFAStatus != "pending" ||
					ptrString(current.MFASecret) != ptrString(account.MFASecret) || !errors.Is(err, errRegisterMFAEnrollmentMissing) {
					t.Fatal("unconfirmed legacy key was discarded or reenrolled")
				}
			case "legacy-inactive":
				if logins != 1 || newEnrolls != 1 || activations != 1 || current.MFAStatus != "enabled" ||
					ptrString(current.MFASecret) != "JBSWY3DPEHPK3PXP" {
					t.Fatal("confirmed inactive MFA did not receive a complete new enrollment")
				}
			case "legacy-status-unknown", "legacy-status-rejected", "legacy-totp-present":
				if logins != 1 || newEnrolls != 0 || activations != 0 || current.MFAStatus != "pending" ||
					ptrString(current.MFASecret) != ptrString(account.MFASecret) {
					t.Fatal("unknown/existing MFA state allowed replacing the original seed")
				}
			}
		})
	}
}

func TestMFAActivationResumesOriginalEnrollmentAfterRestart(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	email := "resume-mfa@example.com"
	if err := s.store.SaveAccounts([]Account{{Email: &email, AccessToken: "old-token", RegistrationCompleted: true, Status: "active", MFAStatus: "pending"}}); err != nil {
		t.Fatal(err)
	}
	secret := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	firstActivation := true
	enrolls, activations := 0, 0
	request := func(path string, body map[string]string) (map[string]any, error) {
		switch path {
		case "/enroll":
			enrolls++
			return map[string]any{"secret": secret, "session_id": "original-enrollment"}, nil
		case "/user/activate_enrollment":
			activations++
			if body["session_id"] != "original-enrollment" {
				t.Fatal("activation did not use the original session")
			}
			checkpoint, err := s.store.loadRegisterMFAEnrollment(email)
			if err != nil || checkpoint.Secret != secret || checkpoint.SessionID != "original-enrollment" {
				t.Fatal("activation started before its checkpoint was persisted", err)
			}
			if firstActivation {
				return nil, io.EOF
			}
			return map[string]any{"success": true}, nil
		default:
			t.Fatal("unexpected MFA request")
			return nil, nil
		}
	}
	if err := s.register.enableRegisterMFAWithRequest(t.Context(), s.store.LoadAccounts()[0], request); err == nil {
		t.Fatal("activation disconnect was ignored")
	}
	// Token rotation does not change the email identity or its enrollment.
	if err := s.store.UpdateAccounts(func(items []Account) []Account {
		items[0].AccessToken = "new-token"
		return items
	}); err != nil {
		t.Fatal(err)
	}
	firstActivation = false
	reloaded := newRegisterService(t.TempDir(), s.store)
	reloaded.server = s
	if err := reloaded.enableRegisterMFAWithRequest(t.Context(), s.store.LoadAccounts()[0], request); err != nil {
		t.Fatal(err)
	}
	current := s.accountByEmail(email)
	if enrolls != 1 || activations != 2 || current.MFAStatus != "enabled" || ptrString(current.MFASecret) != secret {
		t.Fatal("MFA resume reenrolled or replaced the original secret")
	}
}

func TestLegacyPendingMFASeedNeverReenrolls(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	email, secret := "legacy-mfa@example.com", "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	if err := s.store.SaveAccounts([]Account{{Email: &email, AccessToken: "old-token", MFAStatus: "pending", MFASecret: &secret}}); err != nil {
		t.Fatal(err)
	}
	err := s.register.enableRegisterMFAWithRequest(context.Background(), s.store.LoadAccounts()[0], func(string, map[string]string) (map[string]any, error) {
		t.Fatal("legacy pending seed was overwritten through reenrollment")
		return nil, nil
	})
	if !errors.Is(err, errRegisterMFAEnrollmentMissing) || ptrString(s.accountByEmail(email).MFASecret) != secret {
		t.Fatal("legacy pending seed was not preserved")
	}
}

func TestDeleteAccountRemovesPrivateMFAEnrollment(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	email := "deleted-mfa@example.com"
	if err := s.store.SaveAccounts([]Account{{Email: &email, AccessToken: "old-token", Status: "abnormal"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.saveRegisterMFAEnrollment(registerMFAEnrollmentCheckpoint{
		Email: email, Secret: "synthetic-seed", SessionID: "synthetic-session", TokenHash: registerMFATokenHash("old-token"),
	}); err != nil {
		t.Fatal(err)
	}
	if removed, err := s.deleteAccountsByEmail(t.Context(), []string{email}); err != nil || removed != 1 {
		t.Fatal("account deletion failed", err)
	}
	value, err := s.store.loadRegisterMFAEnrollment(email)
	if err != nil || value.Secret != "" || value.SessionID != "" {
		t.Fatal("account deletion retained its MFA activation credentials", err)
	}
}
