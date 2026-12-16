package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func emailIdentityTestPtr(value string) *string { return &value }
func emailIdentityRequest(t *testing.T, s *Server, method, path, body string, handler http.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+s.cfg.AuthKey)
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

func TestAccountManagementRejectsTokenSelectors(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	for _, endpoint := range []struct {
		method, path string
		handler      http.HandlerFunc
	}{
		{"DELETE", "/api/accounts", s.handleAccounts},
		{"POST", "/api/accounts/update", s.handleAccountsUpdate},
		{"POST", "/api/accounts/refresh", s.handleAccountsRefresh},
		{"POST", "/api/accounts/refresh/start", s.handleAccountsRefreshStart},
		{"POST", "/api/accounts/repair/start", s.handleAccountsRepairStart},
		{"POST", "/api/accounts/mfa/code", s.handleAccountMFACode},
		{"POST", "/api/accounts/mfa/login", s.handleAccountMFALogin},
		{"POST", "/api/accounts/mfa/setup", s.handleAccountMFASetup},
	} {
		for _, selector := range []string{`"access_token":"old-token"`, `"access_tokens":[]`, `"tokens":["old-token"]`} {
			rec := emailIdentityRequest(t, s, endpoint.method, endpoint.path, `{`+selector+`,"email":"one@example.com","emails":["one@example.com"]}`, endpoint.handler)
			if rec.Code != 400 {
				t.Fatalf("%s accepted token selector: status=%d", endpoint.path, rec.Code)
			}
		}
	}
}
func TestEmailManagementSurvivesTokenRotation(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	email, secret := "One@Example.com", "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	if err := s.store.SaveAccounts([]Account{{AccessToken: "old-token", Email: &email, Status: "abnormal", MFAStatus: "enabled", MFASecret: &secret}}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.UpdateAccounts(func(items []Account) []Account { items[0].AccessToken = "rotated-token"; return items }); err != nil {
		t.Fatal(err)
	}
	rec := emailIdentityRequest(t, s, "POST", "/api/accounts/update", `{"email":"  ONE@example.com ","password":"saved-password"}`, s.handleAccountsUpdate)
	if rec.Code != 200 || ptrString(s.store.LoadAccounts()[0].Password) != "saved-password" || s.store.LoadAccounts()[0].AccessToken != "rotated-token" {
		t.Fatal("email edit failed after rotation")
	}
	rec = emailIdentityRequest(t, s, "POST", "/api/accounts/mfa/code", `{"email":"one@EXAMPLE.com"}`, s.handleAccountMFACode)
	if rec.Code != 200 {
		t.Fatalf("MFA code failed: %d", rec.Code)
	}
	selected, missing := selectAccountsForRefresh(s.store.LoadAccounts(), []string{" ONE@example.com ", "one@example.com"})
	if len(selected) != 1 || missing != 0 || selected[0].AccessToken != "rotated-token" {
		t.Fatal("refresh selection lost rotated account")
	}
	if len(selectAbnormalAccounts(s.store.LoadAccounts(), []string{"one@example.com"})) != 1 {
		t.Fatal("repair selection lost rotated account")
	}
	rec = emailIdentityRequest(t, s, "DELETE", "/api/accounts", `{"emails":["one@example.com","ONE@example.com"]}`, s.handleAccounts)
	if rec.Code != 200 || len(s.store.LoadAccounts()) != 0 {
		t.Fatal("email deletion failed after rotation")
	}
}
func TestEmailDeletionCleansPoolAndPendingAtomically(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	for _, email := range []string{"pooled@example.com", "pending@example.com", "keep@example.com"} {
		if err := s.register.savePendingPassword(email, "private-password", "pending"); err != nil {
			t.Fatal(err)
		}
		if err := s.register.recordRecoveryEmail(strings.ToUpper(email), "pending"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.store.SaveAccounts([]Account{
		{AccessToken: "first", Email: emailIdentityTestPtr("pooled@example.com"), Status: "abnormal"},
		{AccessToken: "banned", Email: emailIdentityTestPtr("banned@example.com"), Status: "banned"},
	}); err != nil {
		t.Fatal(err)
	}
	rec := emailIdentityRequest(t, s, "DELETE", "/api/accounts", `{"emails":["POOLED@example.com","pending@example.com"]}`, s.handleAccounts)
	var result struct {
		Removed int                      `json:"removed"`
		Pending []pendingRegisterAccount `json:"pending_registrations"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if rec.Code != 200 || result.Removed != 2 || len(result.Pending) != 1 || result.Pending[0].Email != "keep@example.com" {
		t.Fatalf("incorrect deletion result: %d removed=%d pending=%d", rec.Code, result.Removed, len(result.Pending))
	}
	if items := s.store.LoadAccounts(); len(items) != 1 || items[0].Status != "banned" {
		t.Fatal("deletion changed unrelated account")
	}
	cfg := newRegisterService(t.TempDir(), s.store).snapshot()
	if len(cfg.PendingPasswords) != 1 || len(cfg.RecoveryEmails) != 1 || cfg.PendingPasswords[0].Password != "private-password" {
		t.Fatal("pending cleanup not persisted or unrelated credentials lost")
	}
	if err := s.repairPendingRegistration(context.Background(), "pending@example.com"); err == nil || !strings.Contains(err.Error(), "已删除") {
		t.Fatal("queued repair recreated deleted registration")
	}
}
func TestEmailDeletionRollsBackPoolOnDocumentFailure(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	if err := s.store.SaveAccounts([]Account{{AccessToken: "token", Email: emailIdentityTestPtr("one@example.com")}}); err != nil {
		t.Fatal(err)
	}
	if err := s.register.savePendingPassword("one@example.com", "private-password", "pending"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.db.Exec(`CREATE TRIGGER fail_register_update BEFORE UPDATE ON app_documents WHEN NEW.name='register.json' BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.deleteAccountsByEmail(context.Background(), []string{"one@example.com"}); err == nil {
		t.Fatal("expected transactional failure")
	}
	if len(s.store.LoadAccounts()) != 1 || s.register.pendingPasswordForEmail("one@example.com") == "" {
		t.Fatal("partial deletion after rollback")
	}
}
func TestEmailDeletionDoesNotRaceActiveRepair(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	release, err := s.accountRecoveryLocks.acquire(context.Background(), accountOperationKey("one@example.com", ""))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err = s.deleteAccountsByEmail(context.Background(), []string{"one@example.com"}); err == nil || errors.Is(err, context.Canceled) {
		t.Fatal("deletion ignored active repair")
	}
}

func TestPendingMFACodePreservesStatus(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	email, secret := "pending@example.com", "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	if err := s.store.SaveAccounts([]Account{{AccessToken: "test-token", Email: &email, MFAStatus: "pending"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.saveRegisterMFAEnrollment(registerMFAEnrollmentCheckpoint{Email: email, Secret: secret}); err != nil {
		t.Fatal(err)
	}
	rec := emailIdentityRequest(t, s, "POST", "/api/accounts/mfa/code", `{"email":"pending@example.com"}`, s.handleAccountMFACode)
	var result struct {
		Code string `json:"code"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &result) != nil || len(result.Code) != 6 || s.store.LoadAccounts()[0].MFAStatus != "pending" {
		t.Fatalf("pending 2FA code request failed: HTTP %d", rec.Code)
	}
}
