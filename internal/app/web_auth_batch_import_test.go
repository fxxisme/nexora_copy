package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func webAuthBatchTestResult(email, token string) codexAuthBatchItem {
	return codexAuthBatchItem{
		Email: email, Status: "success",
		Credential: &CodexAuthCredential{Email: email, Password: "accepted-password", MFASecret: "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"},
		Export:     &codexAuthExport{Email: email, AuthMode: "web", Tokens: map[string]string{"access_token": token, "refresh_token": "new-refresh", "id_token": "new-id"}, Credentials: map[string]string{"expires_at": "2026-12-01T00:00:00Z"}},
	}
}

func addWebAuthBatchTestJob(t *testing.T, s *Server, mode authBatchMode, done bool, items ...codexAuthBatchItem) string {
	t.Helper()
	id, err := s.codexAuthJobs.create(make([]CodexAuthCredential, len(items)), mode)
	if err != nil {
		t.Fatal(err)
	}
	for i, item := range items {
		s.codexAuthJobs.update(id, i, item)
	}
	if done {
		s.codexAuthJobs.finish(id)
	}
	return id
}

func callWebAuthBatchImport(s *Server, id, key, method string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/codex-auth/batch/"+id+"/import", nil)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	return rec
}

func TestWebAuthBatchImportUpsertsEmailAndPreservesAccountSettings(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	s.mux = http.NewServeMux()
	s.routes()
	email, oldPassword, oldSecret := "Existing@Example.com", "old-password", "old-secret"
	created := "2026-01-01T00:00:00Z"
	group, err := s.store.SaveAccountGroup(accountGroupInput{Name: "my-group", Proxy: "direct"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.SaveAccounts([]Account{{AccessToken: "old-token", Email: &email, Password: &oldPassword, MFASecret: &oldSecret, Status: "abnormal", Type: "Plus", Quota: 4, Success: 9, Fail: 2, GroupID: group.ID, Proxy: "direct", CreatedAt: &created}}); err != nil {
		t.Fatal(err)
	}
	if err := s.register.savePendingPassword(email, "old-password", "待接续"); err != nil {
		t.Fatal(err)
	}
	if err := s.register.recordRecoveryEmail(email, "2FA 待完成"); err != nil {
		t.Fatal(err)
	}
	id := addWebAuthBatchTestJob(t, s, authBatchModeWeb, true,
		webAuthBatchTestResult("existing@example.COM", "new-token"),
		webAuthBatchTestResult("new@example.com", "new-account-token"),
		webAuthBatchTestResult("NEW@example.com", "new-account-token-latest"),
		codexAuthBatchItem{Email: "failed@example.com", Status: "failed", Error: "login failed"},
	)
	for attempt := 0; attempt < 2; attempt++ {
		rec := callWebAuthBatchImport(s, id, "admin-key", http.MethodPost)
		if rec.Code != 200 {
			t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
		}
		var result struct{ Added, Updated, Total int }
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if result.Total != 2 || (attempt == 0 && (result.Added != 1 || result.Updated != 1)) || (attempt == 1 && (result.Added != 0 || result.Updated != 2)) {
			t.Fatalf("unexpected import counts: %+v", result)
		}
		for _, secret := range []string{"accepted-password", "new-token", "new-refresh", "GEZDGNBV"} {
			if strings.Contains(rec.Body.String(), secret) {
				t.Fatal("import response leaked credentials")
			}
		}
	}
	accounts := s.store.LoadAccounts()
	if len(accounts) != 2 {
		t.Fatalf("duplicate email or failed login imported: %d", len(accounts))
	}
	old, added := accounts[0], accounts[1]
	if old.AccessToken != "new-token" || old.Status != "active" || old.Type != "Plus" || old.Quota != 4 || old.Success != 9 || old.Fail != 2 || old.GroupID != group.ID || old.Proxy != "direct" || ptrString(old.CreatedAt) != created {
		t.Fatal("upsert lost account settings or did not replace expired token")
	}
	if old.PasswordStatus != "confirmed" || old.MFAStatus != "enabled" || ptrString(old.Password) != "accepted-password" || ptrString(old.MFASecret) != "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ" || ptrString(old.RefreshToken) != "new-refresh" || ptrString(old.ClientID) != webOAuthClientID {
		t.Fatal("upsert did not save successful login credentials")
	}
	if added.AccessToken != "new-account-token-latest" || added.Type != "free" || !added.ImageQuotaUnknown || added.SourceType != "web" {
		t.Fatal("new account metadata or same-batch deduplication is incorrect")
	}
	if s.register.hasRecoveryEmail(email) || s.register.pendingPasswordForEmail(email) != "" {
		t.Fatal("completed account retained stale recovery records")
	}
	progress, ok := s.codexAuthJobs.get(id)
	if !ok {
		t.Fatal("missing progress")
	}
	raw, _ := json.Marshal(progress)
	if strings.Contains(string(raw), "accepted-password") || strings.Contains(string(raw), "new-refresh") || progress.Items[0].Credential != nil || progress.Items[0].Export != nil {
		t.Fatal("progress exposed login secrets")
	}
}

func TestWebAuthBatchImportRequiresCompletedWebJobAndAdmin(t *testing.T) {
	for _, tc := range []struct {
		name, key, method string
		mode              authBatchMode
		done, expired     bool
		want              int
	}{
		{"no-auth", "", http.MethodPost, authBatchModeWeb, true, false, 401},
		{"wrong-method", "admin-key", http.MethodGet, authBatchModeWeb, true, false, 405},
		{"running", "admin-key", http.MethodPost, authBatchModeWeb, false, false, 409},
		{"codex", "admin-key", http.MethodPost, authBatchModeCodex, true, false, 409},
		{"expired", "admin-key", http.MethodPost, authBatchModeWeb, true, true, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := pendingRecoveryTestServer(t)
			s.mux = http.NewServeMux()
			s.routes()
			id := addWebAuthBatchTestJob(t, s, tc.mode, tc.done, webAuthBatchTestResult("user@example.com", "token"))
			if tc.expired {
				s.codexAuthJobs.items[id].updatedAt = time.Now().Add(-31 * time.Minute)
			}
			if rec := callWebAuthBatchImport(s, id, tc.key, tc.method); rec.Code != tc.want {
				t.Fatalf("status=%d want=%d", rec.Code, tc.want)
			}
			if len(s.store.LoadAccounts()) != 0 {
				t.Fatal("rejected import wrote accounts")
			}
		})
	}
}

func TestWebAuthBatchImportRejectsIdentityConflictsAtomically(t *testing.T) {
	for _, mismatch := range []bool{false, true} {
		t.Run(map[bool]string{false: "existing-token-other-email", true: "login-email-mismatch"}[mismatch], func(t *testing.T) {
			s := pendingRecoveryTestServer(t)
			s.mux = http.NewServeMux()
			s.routes()
			email := "original@example.com"
			if err := s.store.SaveAccounts([]Account{{AccessToken: "conflicting-token", Email: &email, Status: "active"}}); err != nil {
				t.Fatal(err)
			}
			bad := webAuthBatchTestResult("other@example.com", "conflicting-token")
			if mismatch {
				bad.Export.Email = "wrong@example.com"
			}
			id := addWebAuthBatchTestJob(t, s, authBatchModeWeb, true, webAuthBatchTestResult("new@example.com", "new-token"), bad)
			wantStatus, wantRows := 200, 3
			if mismatch {
				wantStatus, wantRows = 409, 1
			}
			if rec := callWebAuthBatchImport(s, id, "admin-key", http.MethodPost); rec.Code != wantStatus {
				t.Fatalf("conflicting import status=%d", rec.Code)
			}
			if accounts := s.store.LoadAccounts(); len(accounts) != wantRows || ptrString(accounts[0].Email) != email || accounts[0].AccessToken != "conflicting-token" {
				t.Fatal("conflicting batch partially changed records")
			}
		})
	}
}

func TestWebAuthBatchImportPreservesDisabledAndLimitedStatus(t *testing.T) {
	for _, status := range []AccountStatus{AccountDisabled, AccountBanned, AccountLimited} {
		t.Run(string(status), func(t *testing.T) {
			s := pendingRecoveryTestServer(t)
			s.mux = http.NewServeMux()
			s.routes()
			email, reset := "user@example.com", "2026-12-01T00:00:00Z"
			if err := s.store.SaveAccounts([]Account{{Email: &email, AccessToken: "old", Status: status, RestoreAt: &reset}}); err != nil {
				t.Fatal(err)
			}
			id := addWebAuthBatchTestJob(t, s, authBatchModeWeb, true, webAuthBatchTestResult(email, "new"))
			if rec := callWebAuthBatchImport(s, id, "admin-key", http.MethodPost); rec.Code != 200 {
				t.Fatalf("import status=%d", rec.Code)
			}
			if a := s.store.LoadAccounts()[0]; a.Status != status || ptrString(a.RestoreAt) != reset || a.AccessToken != "new" {
				t.Fatal("login import unexpectedly reenabled a disabled or limited account")
			}
		})
	}
}

func TestWebAuthBatchImportLeavesUnidentifiedPeerAlone(t *testing.T) {
	for _, withOldEmailRecord := range []bool{false, true} {
		t.Run(map[bool]string{false: "token-only", true: "token-and-old-email"}[withOldEmailRecord], func(t *testing.T) {
			s := pendingRecoveryTestServer(t)
			s.mux = http.NewServeMux()
			s.routes()
			accounts := []Account{{AccessToken: "new-token", Status: "active"}}
			email := "existing@example.com"
			if withOldEmailRecord {
				accounts = append(accounts, Account{Email: &email, AccessToken: "old-token", Status: "abnormal", Type: "Plus", Success: 7, Proxy: "direct"})
			}
			if err := s.store.SaveAccounts(accounts); err != nil {
				t.Fatal(err)
			}
			id := addWebAuthBatchTestJob(t, s, authBatchModeWeb, true, webAuthBatchTestResult(email, "new-token"))
			if rec := callWebAuthBatchImport(s, id, "admin-key", http.MethodPost); rec.Code != 200 {
				t.Fatalf("import status=%d", rec.Code)
			}
			got := s.store.LoadAccounts()
			if len(got) != 2 || got[0].Email != nil || ptrString(got[1].Email) != email || got[1].AccessToken != "new-token" {
				t.Fatal("import changed the unidentified peer")
			}
			if withOldEmailRecord && (got[1].Type != "Plus" || got[1].Success != 7 || got[1].Proxy != "direct") {
				t.Fatal("merging token-only duplicate lost original account settings")
			}
		})
	}
}
