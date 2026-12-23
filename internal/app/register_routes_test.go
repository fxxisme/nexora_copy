package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRegisterResetClearsHistoryAndKeepsRecovery(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	defer store.Close()
	s := &Server{store: store, register: newRegisterService(dir, store), cfg: Config{AuthKey: "test"}}
	const email = "pending@example.test"
	if err := store.SaveAccounts([]Account{
		{Email: emailIdentityTestPtr(email), AccessToken: "test-access-token", Status: AccountActive, RegistrationCompleted: true},
	}); err != nil {
		t.Fatal(err)
	}
	s.register.cfg.Stats = RegisterStats{JobID: "old-job", Done: 2, Fail: 1, Success: 1}
	s.register.cfg.Threads = 7
	if err := s.register.recordRecoveryEmail(email, "pending"); err != nil {
		t.Fatal(err)
	}
	if err := s.register.savePendingPassword(email, "fixture", "pending"); err != nil {
		t.Fatal(err)
	}
	s.register.appendLog("failed", "red")
	s.register.recordFailure("old-job", 1, errors.New("failed"))
	pending := s.pendingRepairCount()
	if pending == 0 || len(newRegisterService(dir, store).snapshot().Failures) != 1 {
		t.Fatal("expected pending recovery and persisted failure before reset")
	}
	req := httptest.NewRequest(http.MethodPost, "/api/register/reset", nil)
	req.Header.Set("Authorization", "Bearer test")
	rec := httptest.NewRecorder()
	s.handleRegisterReset(rec, req)
	var response struct {
		Register RegisterConfig `json:"register"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &response) != nil || response.Register.Stats.PendingRepair != pending {
		t.Fatalf("reset response status=%d pending=%d, want %d", rec.Code, response.Register.Stats.PendingRepair, pending)
	}
	s.register.recordFailure("old-job", 2, errors.New("late failure"))
	reloaded := newRegisterService(dir, store)
	if reloaded.initErr != nil {
		t.Fatal(reloaded.initErr)
	}
	for _, cfg := range []RegisterConfig{response.Register, s.register.snapshot(), reloaded.snapshot()} {
		if len(cfg.Logs) != 0 || len(cfg.Failures) != 0 || cfg.Stats.Done != 0 || cfg.Stats.Success != 0 || cfg.Stats.Fail != 0 {
			t.Fatal("reset left stale history or counters")
		}
		if cfg.Threads != 7 || cfg.Stats.Threads != 7 || len(cfg.RecoveryEmails) != 1 || cfg.RecoveryEmails[0].Email != email ||
			len(cfg.PendingPasswords) != 1 || cfg.PendingPasswords[0].Password != "fixture" {
			t.Fatal("reset changed settings or recovery data")
		}
	}
}

func TestRegisterResetDoesNotReportSuccessOnWriteFailure(t *testing.T) {
	svc := newRegisterService(t.TempDir())
	svc.cfg.Stats = RegisterStats{JobID: "job", Fail: 1}
	svc.appendLog("failed", "red")
	svc.recordFailure("job", 1, errors.New("failed"))
	svc.path = t.TempDir() // a directory cannot be replaced by the JSON file
	if _, err := svc.reset(); err == nil {
		t.Fatal("expected reset to report a storage error")
	}
	if cfg := svc.snapshot(); len(cfg.Logs) != 1 || len(cfg.Failures) != 1 || cfg.Stats.Fail != 1 {
		t.Fatal("failed write discarded the previous state")
	}
}

func TestRegisterRoutesAreAvailableToAdmin(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(`{"auth-key":"admin-key"}`), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(t.Context())
	if s.register == nil || s.register.server != s {
		t.Fatal("register service was not initialized")
	}
	s.register.runFunc = func(ctx context.Context) { <-ctx.Done() }

	request := func(method, path, body string, authorized bool) (int, RegisterConfig) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if authorized {
			req.Header.Set("Authorization", "Bearer admin-key")
		}
		rec := httptest.NewRecorder()
		s.mux.ServeHTTP(rec, req)
		var response struct {
			Register RegisterConfig `json:"register"`
		}
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
		}
		return rec.Code, response.Register
	}

	if status, _ := request(http.MethodGet, "/api/register", "", false); status != http.StatusUnauthorized {
		t.Fatalf("anonymous status = %d, want 401", status)
	}
	if status, cfg := request(http.MethodGet, "/api/register", "", true); status != http.StatusOK || cfg.Total != 10 {
		t.Fatalf("initial register response: status=%d config=%+v", status, cfg)
	}
	if status, cfg := request(http.MethodPost, "/api/register", `{"total":1}`, true); status != http.StatusOK || cfg.Total != 1 {
		t.Fatalf("update register response: status=%d config=%+v", status, cfg)
	}
	if status, cfg := request(http.MethodPost, "/api/register", `{"mail":{"providers":[{"type":"icloud_api","enable":true}]}}`, true); status != http.StatusOK || len(cfg.Mail.Providers) != 1 {
		t.Fatalf("mail provider was not saved: status=%d providers=%+v", status, cfg.Mail.Providers)
	}
	if err := s.register.load(); err != nil {
		t.Fatal(err)
	}
	if len(s.register.snapshot().Mail.Providers) != 1 {
		t.Fatal("mail provider was not persisted")
	}
	if status, cfg := request(http.MethodPost, "/api/register/start", "", true); status != http.StatusOK || !cfg.Enabled {
		t.Fatalf("start register response: status=%d config=%+v", status, cfg)
	}
	if status, cfg := request(http.MethodPost, "/api/register/reset", "", true); status != http.StatusOK || cfg.Enabled {
		t.Fatalf("reset register response: status=%d config=%+v", status, cfg)
	}
	if status, cfg := request(http.MethodPost, "/api/register/repair", "", true); status != http.StatusOK || !cfg.Enabled || cfg.Stats.JobKind != "repair_abnormal" {
		t.Fatalf("register repair response: status=%d config=%+v", status, cfg)
	}
	if status, cfg := request(http.MethodPost, "/api/register/reset", "", true); status != http.StatusOK || cfg.Enabled {
		t.Fatalf("reset after register repair: status=%d config=%+v", status, cfg)
	}
}
