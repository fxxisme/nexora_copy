package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"
	"time"
)

type passwordlessRegisterTestProvider struct {
	registerProviderBase
	t *testing.T
}

func (p *passwordlessRegisterTestProvider) Name() string { return "test" }
func (p *passwordlessRegisterTestProvider) Close()       {}
func (p *passwordlessRegisterTestProvider) CreateMailbox(string) (*registerMailbox, error) {
	p.t.Fatal("continuation must not claim another mailbox")
	return nil, nil
}
func (p *passwordlessRegisterTestProvider) WaitForCode(_ context.Context, mailbox *registerMailbox) (string, error) {
	if mailbox.Address != "email-only@example.com" || mailbox.CodeNotBefore.IsZero() {
		p.t.Fatal("OTP must use the original mailbox and current authorization boundary")
	}
	return "123456", nil
}

// Token persistence completes registration. Password and MFA follow, with
// durable intermediate credentials even when either optional operation fails.
func TestEmailOnlyRegistrationAndRepair(t *testing.T) {
	for _, entry := range []string{"registration", "repair"} {
		for _, failure := range []string{"", "otp", "profile", "password", "enroll", "activate"} {
			t.Run(entry+"/"+firstNonEmpty(failure, "complete"), func(t *testing.T) {
				s := pendingRecoveryTestServer(t)
				email, password := "email-only@example.com", "candidate-password"
				mailbox := &registerMailbox{Address: email, Provider: "test", Token: "mailbox-token"}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var steps []string
				jar, _ := cookiejar.New(nil)
				session := &registerSession{client: &http.Client{Jar: jar, Transport: mfaRoundTripper(func(req *http.Request) (*http.Response, error) {
					status, body := http.StatusOK, `{}`
					headers := make(http.Header)
					step := ""
					switch req.URL.Path {
					case "/api/accounts/authorize":
						pending := s.register.snapshot().PendingPasswords
						if len(pending) != 1 || pending[0].Password != password || pending[0].PasswordStatus == "confirmed" || pending[0].Mailbox == nil || pending[0].Mailbox.Token != mailbox.Token || !s.register.hasRecoveryEmail(email) {
							t.Fatal("email-only registration did not persist unconfirmed credentials and mailbox before authorization")
						}
						status = http.StatusFound
						headers.Set("Location", registerAuthBase+"/email-verification")
					case "/email-verification", "/about-you":
						body = "<html></html>"
					case "/backend-api/sentinel/req":
						body = `{"token":"fixture-token"}`
					case "/api/accounts/email-otp/send", "/api/accounts/email-otp/resend":
					case "/api/accounts/email-otp/validate":
						step, body = "otp", `{"continue_url":"https://auth.openai.com/about-you"}`
					case "/api/accounts/create_account":
						step, body = "profile", `{"continue_url":"https://platform.openai.com/auth/callback?code=fixture-code"}`
					case "/api/accounts/oauth/token":
						step, body = "token", `{"access_token":"initial-token","refresh_token":"initial-rt"}`
					case "/backend-api/accounts/add_password/eligibility":
						step, body = "eligibility", `{"eligible":true}`
					case "/backend-api/accounts/mfa/enroll":
						step, body = "enroll", `{"secret":"GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ","session_id":"fixture-session"}`
						current := s.store.LoadAccounts()
						if len(current) != 1 || current[0].AccessToken != "password-token" || current[0].PasswordStatus != "confirmed" ||
							req.Header.Get("Authorization") != "Bearer password-token" {
							t.Fatal("MFA must use the persisted post-password token and confirmed password")
						}
					case "/backend-api/accounts/mfa/user/activate_enrollment":
						step, body = "activate", `{"success":true}`
						if failure == "" {
							cancel() // Suppress the unrelated live account-info refresh.
						}
					default:
						t.Fatalf("unexpected request from email-only flow: %s", req.URL.Path)
					}
					if step != "" {
						steps = append(steps, step)
						if failure == step {
							status, body = http.StatusBadRequest, `{"error":{"code":"fixture_rejected","message":"fixture failure"}}`
						}
					}
					return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
				})}}
				provider := &passwordlessRegisterTestProvider{registerProviderBase{sess: session}, t}
				s.register.passwordBrowserFactory = func(_ context.Context, session *registerSession, account Account, add bool, _ func(context.Context, time.Time) (string, error)) (map[string]any, error) {
					steps = append(steps, "password")
					current := s.store.LoadAccounts()
					if !add || len(current) != 1 || current[0].AccessToken != "initial-token" ||
						account.AccessToken != "initial-token" || account.PasswordStatus == "confirmed" || ptrString(account.Password) != password {
						t.Fatal("token must be saved before attempting to add a password")
					}
					if failure == "password" {
						return nil, errors.New("fixture password failure")
					}
					if err := session.onPasswordAccepted(); err != nil {
						return nil, err
					}
					return map[string]any{"access_token": "password-token", "email": email}, nil
				}
				var err error
				if entry == "registration" {
					err = s.register.registerWithDeferredPassword(ctx, provider, mailbox, password, 1)
				} else {
					ctx = context.WithValue(ctx, registerCredentialRepairKey{}, true)
					for _, saveErr := range []error{s.register.savePendingPassword(email, password, "待接续"), s.register.savePendingMailbox(email, mailbox), s.register.recordRecoveryEmail(email, "待接续")} {
						if saveErr != nil {
							t.Fatal(saveErr)
						}
					}
					err = s.register.resumePendingRegisterAccount(ctx, provider, mailbox, password, 1)
				}
				wantSteps := []string{"otp", "profile", "token", "eligibility", "password", "enroll", "activate"}
				if failure != "" {
					for i, step := range wantSteps {
						if step == failure {
							wantSteps = wantSteps[:i+1]
							break
						}
					}
				}
				if failure == "otp" {
					wantSteps = []string{"otp", "otp"} // Existing validation retries once.
				}
				wantError := failure == "otp" || failure == "profile" || (entry == "repair" && failure != "")
				if (err != nil) != wantError || strings.Join(steps, ",") != strings.Join(wantSteps, ",") {
					t.Fatalf("err=%v steps=%v want=%v", err, steps, wantSteps)
				}
				accounts := s.store.LoadAccounts()
				if failure == "otp" || failure == "profile" {
					if len(accounts) != 0 || s.register.pendingPasswordForEmail(email) != password || !s.register.hasRecoveryEmail(email) {
						t.Fatal("failed signup lost its pending credentials or entered the serving pool")
					}
					return
				}
				if failure == "" {
					if len(accounts) != 1 || ptrString(accounts[0].Password) != password {
						t.Fatal("registered account or candidate password lost")
					}
					current := accounts[0]
					if current.Status != "active" || current.PasswordStatus != "confirmed" || current.MFAStatus != "enabled" || ptrString(current.MFASecret) == "" || s.register.hasRecoveryEmail(email) || s.register.pendingPasswordForEmail(email) != "" {
						t.Fatal("signup must finish both password and MFA before becoming normal")
					}
				} else {
					if len(accounts) != 1 || accounts[0].AccessToken == "" || !s.register.hasRecoveryEmail(email) || s.register.pendingPasswordForEmail(email) != password {
						t.Fatal("optional credential failure lost a successful registration or its recovery state")
					}
					if !accounts[0].RegistrationCompleted || accounts[0].Status != "active" {
						t.Fatal("optional credentials failure incorrectly marked a registered account abnormal")
					}
					if failure == "password" && accounts[0].AccessToken != "initial-token" {
						t.Fatal("password failure lost initial login token")
					}
					if failure != "password" && (accounts[0].AccessToken != "password-token" || accounts[0].PasswordStatus != "confirmed") {
						t.Fatal("MFA failure lost updated token or confirmed password")
					}
					if failure == "activate" && ptrString(accounts[0].MFASecret) == "" {
						t.Fatal("MFA activation failure lost the enrolled secret")
					}
				}
			})
		}
	}
}
