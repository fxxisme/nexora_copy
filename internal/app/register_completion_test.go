package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestRegisterSuccessCountPrecedesCredentialCompletion(t *testing.T) {
	for _, cancelCompletion := range []bool{false, true} {
		t.Run(map[bool]string{false: "password-fails", true: "canceled-after-token"}[cancelCompletion], func(t *testing.T) {
			s := pendingRecoveryTestServer(t)
			s.register.passwordStepProbe = nil
			s.register.cfg.Enabled = true
			s.register.cfg.Total = 1
			s.register.cfg.Threads = 1
			s.register.cfg.Stats.JobID = "token-success-job"
			session, _ := newRegisterSession("", 10, nil)
			defer session.close()
			session.client.Transport = mfaRoundTripper(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/backend-api/accounts/add_password/eligibility" {
					t.Error("unexpected request during completion fixture")
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"eligible":true}`))}, nil
			})
			mailbox := &registerMailbox{Address: "email-only@example.com", Provider: "test"}
			provider := &passwordlessRegisterTestProvider{registerProviderBase{sess: session}, t}
			entered, finish := make(chan struct{}), make(chan struct{})
			release := func() {
				select {
				case <-finish:
				default:
					close(finish)
				}
			}
			defer release()
			s.register.passwordBrowserFactory = func(ctx context.Context, _ *registerSession, _ Account, _ bool, _ func(context.Context, time.Time) (string, error)) (map[string]any, error) {
				close(entered)
				select {
				case <-finish:
					return nil, errors.New("local password completion failed")
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			s.register.registerTaskRunner = func(ctx context.Context, _ RegisterConfig, _ int) (bool, error) {
				err := s.register.completeRecoveredRegisterAccount(ctx, provider, mailbox, "candidate", map[string]any{
					"access_token": "saved-token", "refresh_token": "saved-refresh",
				}, 1)
				return err == nil, err
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan struct{})
			go func() { s.register.runRegisterJob(ctx); close(done) }()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("credential completion did not start")
			}
			deadline := time.Now().Add(3 * time.Second)
			for s.register.snapshot().Stats.Success != 1 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			state := s.register.snapshot()
			accounts := s.store.LoadAccounts()
			if state.Stats.Success != 1 || state.Stats.Fail != 0 || state.Stats.Running != 1 ||
				len(accounts) != 1 || accounts[0].AccessToken != "saved-token" || ptrString(accounts[0].RefreshToken) != "saved-refresh" ||
				accounts[0].Status != "active" || !accounts[0].RegistrationCompleted {
				t.Fatal("token persistence did not increment success while credentials were still running")
			}
			if cancelCompletion {
				cancel()
			} else {
				release()
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("register job did not finish after credential failure/cancellation")
			}
			state = s.register.snapshot()
			accounts = s.store.LoadAccounts()
			if state.Stats.Success != 1 || state.Stats.Fail != 0 || state.Stats.Done != 1 || state.Stats.Running != 0 ||
				len(state.Failures) != 0 || len(accounts) != 1 || accounts[0].AccessToken != "saved-token" ||
				!s.register.hasRecoveryEmail(mailbox.Address) || s.pendingRepairCount() != 1 || accounts[0].Status != "active" {
				t.Fatal("optional completion failure lost a token, counted twice or became a registration failure")
			}
			pool := newAccountPool(&Config{})
			if token, err := pool.pickTextToken(accounts, ""); err != nil || token != "saved-token" {
				t.Fatal("optional credentials incorrectly blocked use of the saved token")
			}
			if len(accountRepairTargets(accounts, nil)) != 1 ||
				len(selectAbnormalAccounts(accounts, []string{mailbox.Address})) != 1 {
				t.Fatal("normal account with pending credentials missing from repair selection")
			}
			if err := s.reconcileRegisterRecoveryAccounts(); err != nil || s.store.LoadAccounts()[0].Status != "active" {
				t.Fatal("restart reconciliation incorrectly marked token-success account abnormal")
			}
		})
	}
}

func TestRegisterTokenNotCountedUnlessDurablySaved(t *testing.T) {
	for _, failure := range []string{"missing-token", "wrong-email", "store-failure"} {
		t.Run(failure, func(t *testing.T) {
			s := pendingRecoveryTestServer(t)
			session, _ := newRegisterSession("", 10, nil)
			defer session.close()
			provider := &passwordlessRegisterTestProvider{registerProviderBase{sess: session}, t}
			mailbox := &registerMailbox{Address: "email-only@example.com"}
			tokens := map[string]any{"access_token": "fixture-token"}
			switch failure {
			case "missing-token":
				delete(tokens, "access_token")
			case "wrong-email":
				tokens["email"] = "other@example.com"
			case "store-failure":
				if err := s.store.Close(); err != nil {
					t.Fatal(err)
				}
			}
			saved := 0
			ctx := context.WithValue(t.Context(), registerTokenSavedKey{}, func() { saved++ })
			if err := s.register.completeRecoveredRegisterAccount(ctx, provider, mailbox, "candidate", tokens, 1); err == nil || saved != 0 {
				t.Fatal("unpersisted or mismatched token counted as registered")
			}
		})
	}
}

func TestRegisteredTokenRepairReusesSavedLoginWithoutRegistration(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	email, password := "email-only@example.com", "candidate"
	failPassword := true
	requests := map[string]int{}
	factory := func(string) (*registerSession, error) {
		session, _ := newRegisterSession("", 10, nil)
		session.client.Transport = mfaRoundTripper(func(req *http.Request) (*http.Response, error) {
			requests[req.URL.Path]++
			body := `{}`
			switch req.URL.Path {
			case "/backend-api/me":
				if req.Header.Get("Authorization") != "Bearer initial-token" {
					t.Error("repair did not reuse the stored token")
				}
				body = `{"email":"email-only@example.com"}`
			case "/backend-api/accounts/add_password/eligibility":
				body = `{"eligible":true}`
			case "/backend-api/accounts/mfa/enroll":
				body = `{"secret":"GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ","session_id":"fixture-session"}`
			case "/backend-api/accounts/mfa/user/activate_enrollment":
				body = `{"success":true}`
			default:
				t.Errorf("repair restarted registration or email authorization: %s", req.URL.Path)
			}
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		return session, nil
	}
	session, _ := factory("")
	defer session.close()
	provider := &passwordlessRegisterTestProvider{registerProviderBase{sess: session}, t}
	s.register.passwordBrowserFactory = func(ctx context.Context, session *registerSession, account Account, _ bool, _ func(context.Context, time.Time) (string, error)) (map[string]any, error) {
		if failPassword {
			return nil, errors.New("fixture initial completion failed")
		}
		if account.AccessToken != "initial-token" {
			t.Fatal("password supplementation lost stored login")
		}
		return map[string]any{"access_token": "password-token", "email": email}, nil
	}
	if err := s.register.completeRecoveredRegisterAccount(t.Context(), provider, &registerMailbox{Address: email}, password,
		map[string]any{"access_token": "initial-token"}, 1); err != nil {
		t.Fatal(err)
	}
	failPassword = false
	s.accountLoginSessionFactory = func(proxy string, _ int) (*registerSession, error) { return factory(proxy) }
	s.register.mfaSessionFactory = factory
	if err := s.repairAbnormalAccount(t.Context(), s.store.LoadAccounts()[0]); err != nil {
		t.Fatal(err)
	}
	accounts := s.store.LoadAccounts()
	if len(accounts) != 1 || accounts[0].AccessToken != "password-token" || accounts[0].Status != "active" ||
		!registerCredentialsComplete(accounts[0]) || s.register.hasRecoveryEmail(email) || s.pendingRepairCount() != 0 ||
		requests["/backend-api/me"] != 1 {
		t.Fatal("registered token repair failed to complete and clear credentials without restarting registration")
	}
}

func TestRegisterTokenReimportUpdatesEmailWithoutDuplicatingAccount(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	email := "email-only@example.com"
	var originalID int64
	for i, source := range []string{"web", "codex"} {
		token := []string{"first-token", "second-token"}[i]
		if err := s.register.importRegisterAccount(map[string]any{"email": email, "access_token": token, "source_type": source}); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			originalID = s.store.LoadAccounts()[0].ID
		}
	}
	accounts := s.store.LoadAccounts()
	if len(accounts) != 1 || accounts[0].ID != originalID || accounts[0].SourceType != "codex" || accounts[0].AccessToken != "second-token" {
		t.Fatal("updated token created a duplicate email")
	}
	if err := s.register.importRegisterAccount(map[string]any{"email": "other@example.com", "access_token": "second-token"}); err != nil || len(s.store.LoadAccounts()) != 2 {
		t.Fatal("token assigned to another email overwrote the account")
	}
}
