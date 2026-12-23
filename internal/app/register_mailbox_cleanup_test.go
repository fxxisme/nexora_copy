package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCanceledRegistrationReleasesMailboxWithoutToken(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	const email = "canceled@icloud.com"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	released := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/mailboxes/claim":
			cancel()
			_, _ = w.Write([]byte(`{"success":true,"mailbox":{"email":"canceled@icloud.com","api_active":true,"icloud_active":true}}`))
		case "/api/v1/mailboxes/canceled@icloud.com/release":
			released++
			_, _ = w.Write([]byte(`{"success":true}`))
		default:
			t.Errorf("unexpected mailbox request: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()
	cfg := s.register.snapshot()
	cfg.Mail = RegisterMailConfig{RequestTimeout: 2, Providers: []map[string]any{
		{"type": "icloud_api", "api_base": api.URL, "api_key": "test-key"},
	}}
	if ok, err := s.register.runRegisterTask(ctx, cfg, 1); ok || !errors.Is(err, context.Canceled) || released != 1 {
		t.Fatalf("ok=%t err=%v releases=%d", ok, err, released)
	}
	reloaded := newRegisterService(t.TempDir(), s.store)
	if _, _, exists := reloaded.registerClaimCheckpoint(email); exists || s.pendingRepairCount() != 0 {
		t.Fatal("canceled registration remained in storage or entered repair")
	}
}

func TestCleanupRetriesFailedReleaseAndProtectsRegisteredMailboxes(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	const (
		noToken = "no-token@icloud.com"
		saved   = "saved@icloud.com"
		banned  = "banned@icloud.com"
		active  = "in-flight@icloud.com"
	)
	released := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/mailboxes/no-token@icloud.com/release" {
			t.Errorf("unexpected mailbox request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		released++
		if released == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer api.Close()
	s.register.cfg.Mail = RegisterMailConfig{RequestTimeout: 2, Providers: []map[string]any{
		{"type": "icloud_api", "api_base": api.URL, "api_key": "test-key"},
	}}
	if err := s.store.SaveAccounts([]Account{
		{Email: emailIdentityTestPtr(saved), AccessToken: "saved-test-token", Status: AccountActive},
	}); err != nil {
		t.Fatal(err)
	}
	for _, email := range []string{noToken, saved, banned, active} {
		if err := s.register.savePendingPassword(email, "candidate", "尚未取得令牌"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.register.recordRecoveryEmail(banned, "account_deactivated"); err != nil {
		t.Fatal(err)
	}
	s.register.markRegistrationActive(active)
	defer s.register.markRegistrationInactive(active)

	s.cleanupUnregisteredMailboxes(t.Context())
	if _, _, exists := s.register.registerClaimCheckpoint(noToken); released != 1 || !exists || s.pendingRepairCount() != 0 {
		t.Fatal("failed release lost its retry record or entered pending repair")
	}

	s.cleanupUnregisteredMailboxes(t.Context())
	s.cleanupUnregisteredMailboxes(t.Context())
	if released != 2 {
		t.Fatalf("releases = %d, want exactly two attempts", released)
	}
	reloaded := newRegisterService(t.TempDir(), s.store)
	for _, email := range []string{noToken, banned} {
		if _, _, exists := reloaded.registerClaimCheckpoint(email); exists {
			t.Fatalf("cleanup did not remove checkpoint for %s", email)
		}
	}
	for _, email := range []string{saved, active} {
		if _, _, exists := reloaded.registerClaimCheckpoint(email); !exists {
			t.Fatalf("cleanup removed a protected checkpoint for %s", email)
		}
	}
	if row, found, err := s.store.AccountByEmail(banned); err != nil || !found || row.Status != AccountBanned {
		t.Fatalf("banned mailbox was not archived: found=%t status=%s err=%v", found, row.Status, err)
	}
}
