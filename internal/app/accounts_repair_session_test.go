package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type recoverySessionBlockingBody struct {
	ctx    context.Context
	closed *atomic.Bool
}

func (b *recoverySessionBlockingBody) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (b *recoverySessionBlockingBody) Close() error {
	b.closed.Store(true)
	return nil
}

func TestRecoverySessionRetriesTimedOutReadWithFreshDeadline(t *testing.T) {
	for _, failure := range []string{"headers", "body", "persistent"} {
		t.Run(failure, func(t *testing.T) {
			s := pendingRecoveryTestServer(t)
			email, password := "partial@example.com", "candidate"
			account := Account{
				AccessToken: "saved-token", Email: &email, Password: &password, Status: "active",
				RegistrationCompleted: true, PasswordStatus: "unverified", MFAStatus: "pending",
			}
			if err := s.store.SaveAccounts([]Account{account}); err != nil {
				t.Fatal(err)
			}
			if err := s.register.savePendingPassword(email, password, "密码和 2FA 待补全"); err != nil {
				t.Fatal(err)
			}
			calls, rotations := 0, 0
			closed := &atomic.Bool{}
			s.accountLoginSessionFactory = func(string, int) (*registerSession, error) {
				return &registerSession{
					networkProxyRotationsRemaining: 2,
					networkRetryProxy: func(ctx context.Context) error {
						if ctx.Err() != nil {
							t.Error("retry reused the expired attempt context")
						}
						rotations++
						return nil
					},
					client: &http.Client{Transport: mfaRoundTripper(func(r *http.Request) (*http.Response, error) {
						calls++
						if r.Method != http.MethodGet || r.URL.Path != "/backend-api/me" || r.Header.Get("Authorization") != "Bearer saved-token" {
							t.Error("session check replayed authorization or changed the token")
						}
						if failure == "persistent" || calls == 1 {
							if failure == "body" {
								return &http.Response{StatusCode: 200, Header: make(http.Header), Body: &recoverySessionBlockingBody{r.Context(), closed}, Request: r}, nil
							}
							<-r.Context().Done()
							return nil, r.Context().Err()
						}
						if r.Context().Err() != nil {
							t.Error("later request did not get a fresh attempt deadline")
						}
						return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"email":"partial@example.com"}`)), Request: r}, nil
					})},
				}, nil
			}
			// This is the same task-local proxy context installed by repair.
			ctx := context.WithValue(t.Context(), accountRepairProxyKey{}, accountRepairProxy{})
			valid, err := s.validateRecoverySessionWithAttemptTimeout(ctx, account, 20*time.Millisecond)
			if failure == "persistent" {
				var exhausted *accountNetworkRetryExhaustedError
				if valid || !errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &exhausted) || calls != 3 || rotations != 2 {
					t.Fatalf("timeouts did not stop at three attempts: calls=%d rotations=%d err=%v", calls, rotations, err)
				}
			} else if !valid || err != nil || calls != 2 || rotations != 1 {
				t.Fatalf("one timed-out read was not recovered: valid=%t calls=%d rotations=%d err=%v", valid, calls, rotations, err)
			}
			if failure == "body" && !closed.Load() {
				t.Fatal("timed-out response body was not closed before retry")
			}
			got := s.store.LoadAccounts()[0]
			if ctx.Err() != nil || got.AccessToken != account.AccessToken || got.Status != "active" ||
				got.PasswordStatus != "unverified" || got.MFAStatus != "pending" || !s.hasRegisterRecovery(got) {
				t.Fatal("read timeout changed the account or discarded its repair state")
			}
		})
	}
}

func TestRecoverySessionParentCancellationStopsRetry(t *testing.T) {
	for _, cancellation := range []string{"cancel", "deadline"} {
		t.Run(cancellation, func(t *testing.T) {
			s := pendingRecoveryTestServer(t)
			email := "partial@example.com"
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer cancel()
			calls, rotations := 0, 0
			s.accountLoginSessionFactory = func(string, int) (*registerSession, error) {
				return &registerSession{
					networkProxyRotationsRemaining: 2,
					networkRetryProxy:              func(context.Context) error { rotations++; return nil },
					client: &http.Client{Transport: mfaRoundTripper(func(r *http.Request) (*http.Response, error) {
						calls++
						if cancellation == "cancel" {
							cancel()
						}
						<-r.Context().Done()
						return nil, r.Context().Err()
					})},
				}, nil
			}
			ctx = context.WithValue(ctx, accountRepairProxyKey{}, accountRepairProxy{})
			started := time.Now()
			valid, err := s.validateRecoverySessionWithAttemptTimeout(ctx, Account{AccessToken: "saved-token", Email: &email}, time.Second)
			if valid || !errors.Is(err, ctx.Err()) || calls != 1 || rotations != 0 || time.Since(started) > time.Second {
				t.Fatalf("parent cancellation did not stop immediately: calls=%d rotations=%d err=%v", calls, rotations, err)
			}
		})
	}
}

func TestRepairExistingSessionCompletesPasswordAndMFA(t *testing.T) {
	for _, failPassword := range []bool{false, true} {
		t.Run(map[bool]string{false: "complete", true: "keep-partial-on-failure"}[failPassword], func(t *testing.T) {
			s := pendingRecoveryTestServer(t)
			email, password := "partial@example.com", "candidate"
			account := Account{AccessToken: "existing-token", Email: &email, Password: &password, SourceType: "web", Status: "abnormal", PasswordStatus: "unverified", MFAStatus: "pending"}
			if err := s.store.SaveAccounts([]Account{account}); err != nil {
				t.Fatal(err)
			}
			if err := s.register.savePendingPassword(email, password, "待接续"); err != nil {
				t.Fatal(err)
			}
			passwordCalls, enrolls := 0, 0
			factory := func(string, int) (*registerSession, error) {
				return &registerSession{client: &http.Client{Transport: mfaRoundTripper(func(r *http.Request) (*http.Response, error) {
					body := `{}`
					switch r.URL.Path {
					case "/backend-api/me":
						body = `{"email":"PARTIAL@example.com"}`
					case "/backend-api/accounts/add_password/eligibility":
						body = `{"eligible":true}`
					case "/backend-api/accounts/mfa/enroll":
						enrolls++
						if s.store.LoadAccounts()[0].PasswordStatus != "confirmed" {
							t.Error("MFA before password persistence")
						}
						body = `{"secret":"GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ","session_id":"test"}`
					case "/backend-api/accounts/mfa/user/activate_enrollment":
						body = `{"success":true}`
					default:
						t.Errorf("unexpected request, valid session must not reauthorize: %s", r.URL.Path)
					}
					return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				})}}, nil
			}
			s.accountLoginSessionFactory = factory
			s.register.mfaSessionFactory = func(p string) (*registerSession, error) { return factory(p, 45) }
			s.register.passwordBrowserFactory = func(_ context.Context, _ *registerSession, a Account, add bool, _ func(context.Context, time.Time) (string, error)) (map[string]any, error) {
				passwordCalls++
				if !add || a.AccessToken != account.AccessToken {
					t.Fatal("wrong account/password flow")
				}
				if failPassword {
					return nil, errors.New("mail unavailable")
				}
				return map[string]any{"access_token": "password-token", "email": email}, nil
			}
			err := s.repairAbnormalAccount(context.Background(), account)
			got := s.store.LoadAccounts()[0]
			if passwordCalls != 1 {
				t.Fatal("password setup not called once")
			}
			if failPassword {
				if err == nil || got.Status != "abnormal" || enrolls != 0 || !s.hasRegisterRecovery(got) {
					t.Fatal("failed password setup lost recovery state")
				}
			} else if err != nil || got.Status != "active" || got.PasswordStatus != "confirmed" || got.MFAStatus != "enabled" || ptrString(got.MFASecret) == "" || enrolls != 1 || s.hasRegisterRecovery(got) {
				t.Fatalf("incomplete repair: err=%v status=%s", err, got.Status)
			}
		})
	}
}

func TestValidateRecoverySessionDoesNotTrustWrongIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, body   string
		status       int
		transportErr bool
		wantErr      bool
	}{
		{"same-email", `{"email":"partial@example.com"}`, 200, false, false},
		{"wrong-email", `{"email":"other@example.com"}`, 200, false, true},
		{"missing-email", `{}`, 200, false, true},
		{"invalid-json", `not-json`, 200, false, true},
		{"expired", `{"error":{"code":"token_expired"}}`, 401, false, false},
		{"deactivated", `{"error":{"code":"account_deactivated"}}`, 403, false, true},
		{"transport-error", ``, 0, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := pendingRecoveryTestServer(t)
			email := "partial@example.com"
			s.accountLoginSessionFactory = func(string, int) (*registerSession, error) {
				return &registerSession{client: &http.Client{Transport: mfaRoundTripper(func(r *http.Request) (*http.Response, error) {
					if r.Header.Get("Authorization") != "Bearer saved-token" {
						t.Error("missing saved token")
					}
					if tc.transportErr {
						return nil, errors.New("connection reset by peer")
					}
					return &http.Response{StatusCode: tc.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.body)), Request: r}, nil
				})}}, nil
			}
			valid, err := s.validateRecoverySession(context.Background(), Account{AccessToken: "saved-token", Email: &email})
			if (err != nil) != tc.wantErr || valid != (tc.name == "same-email") {
				t.Fatalf("valid=%v err=%v", valid, err)
			}
		})
	}
}
