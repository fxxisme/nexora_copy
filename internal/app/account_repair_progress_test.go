package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAccountPageTracksActiveRepairsOnly(t *testing.T) {
	s := importSafetyServer(t, "sqlite", "test@example.com")
	check := func(body string, want bool) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/accounts/query", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer admin-key")
		rec := httptest.NewRecorder()
		s.handleAccountQuery(rec, req)
		var page map[string]any
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &page) != nil {
			t.Fatalf("account query failed: HTTP %d", rec.Code)
		}
		running, present := page["repair_running"]
		if present != want || (want && running != true) {
			t.Fatalf("unexpected repair marker: %v, want running=%v", running, want)
		}
	}
	s.register.cfg.Enabled = true
	s.register.cfg.Stats.JobKind = "register"
	check(`{}`, false)
	s.register.cfg.Stats.JobKind = "repair_abnormal"
	check(`{"compact":true,"skip_stats":true}`, true)
	check(`{"emails_only":true}`, false)
	s.register.cfg.Enabled = false
	s.register.cfg.Stats.Running = 1
	check(`{}`, true)
	s.register.cfg.Stats.Running = 0
	check(`{}`, false)
	id, err := s.accountRepairJobs.create(1)
	if err != nil {
		t.Fatal(err)
	}
	check(`{}`, true)
	s.accountRepairJobs.finish(id)
	check(`{}`, false)
}

func TestAccountRepairStartOnlySelectsAbnormalAccounts(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(`{"auth-key":"admin-key"}`), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(t.Context())
	if err := s.store.SaveAccounts([]Account{
		{AccessToken: "normal", Email: emailIdentityTestPtr("normal@example.com"), Status: "active"},
		{AccessToken: "abnormal", Email: emailIdentityTestPtr("abnormal@example.com"), Status: "abnormal"},
	}); err != nil {
		t.Fatal(err)
	}
	request := func(method, path, body string, admin bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if admin {
			req.Header.Set("Authorization", "Bearer admin-key")
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	path := "/api/accounts/repair/start"
	body := `{"emails":["normal@example.com","abnormal@example.com","abnormal@example.com"]}`
	if rec := request(http.MethodPost, path, body, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous start status=%d", rec.Code)
	}
	if rec := request(http.MethodPost, path, `{"emails":["normal@example.com"]}`, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("normal-only start status=%d", rec.Code)
	}
	rec := request(http.MethodPost, path, body, true)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start status=%d: %s", rec.Code, rec.Body.String())
	}
	var started struct {
		ID    string `json:"progress_id"`
		Total int    `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil || started.ID == "" || started.Total != 1 {
		t.Fatalf("start response=%s err=%v", rec.Body.String(), err)
	}
	progressPath := "/api/accounts/repair/progress/" + started.ID
	if rec := request(http.MethodGet, progressPath, "", false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous progress status=%d", rec.Code)
	}
	deadline := time.Now().Add(time.Second)
	for {
		rec = request(http.MethodGet, progressPath, "", true)
		if rec.Code != http.StatusOK {
			t.Fatalf("progress status=%d", rec.Code)
		}
		var progress accountRefreshProgress
		if err := json.Unmarshal(rec.Body.Bytes(), &progress); err != nil {
			t.Fatal(err)
		}
		if progress.Done {
			if progress.Total != 1 || progress.Processed != 1 || progress.Failed != 1 || progress.Refreshed != 0 {
				t.Fatalf("unexpected progress: %+v", progress)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("repair job did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	if accounts := s.store.LoadAccounts(); len(accounts) != 2 || accounts[0].Status != "active" || accounts[1].Status != "abnormal" {
		t.Fatalf("repair changed unrelated accounts: %+v", accounts)
	}
}
