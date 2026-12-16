package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAccountStatusAPIContract(t *testing.T) {
	s := &Server{cfg: Config{AuthKey: "admin-key"}, store: NewStore(t.TempDir()), mux: http.NewServeMux()}
	defer s.store.Close()
	s.routes()
	email := "status@example.com"
	if err := s.store.SaveAccounts([]Account{{Email: &email, AccessToken: "fixture", Status: AccountAbnormal, StatusReason: reasonIdentity}}); err != nil {
		t.Fatal(err)
	}
	request := func(path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		method := http.MethodPost
		if body == "" {
			method = http.MethodGet
		}
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer admin-key")
		rec := httptest.NewRecorder()
		s.mux.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s: got %d, want %d: %s", path, body, rec.Code, want, rec.Body.String())
		}
		return rec
	}
	for _, status := range []string{"active", "limited", "abnormal", "banned", "disabled"} {
		edit := request("/api/accounts/update?compact=1", fmt.Sprintf(`{"email":%q,"status":%q}`, email, status), 200)
		var result struct{ Item Account }
		saved, found, err := s.store.AccountByEmail(email)
		if err != nil || !found || json.Unmarshal(edit.Body.Bytes(), &result) != nil || result.Item.Status != saved.Status ||
			result.Item.StatusReason != saved.StatusReason || ptrString(result.Item.UpdatedAt) != ptrString(saved.UpdatedAt) {
			t.Fatalf("edit response differs from saved %s account", status)
		}
		for _, rec := range []*httptest.ResponseRecorder{
			request("/api/accounts/query", fmt.Sprintf(`{"status":%q,"compact":true}`, status), 200),
			request("/api/accounts?status="+status, "", 200),
		} {
			var page struct {
				Items   []Account
				Summary map[string]int
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || len(page.Items) != 1 ||
				page.Items[0].Status != AccountStatus(status) || page.Items[0].StatusReason != "" || page.Summary[status] != 1 {
				t.Fatalf("incorrect %s account or stale reason: %v %s", status, err, rec.Body.String())
			}
		}
	}
	for _, raw := range []string{`"正常"`, `1`, `"invalid"`, `" active "`} {
		request("/api/accounts/query", `{"status":`+raw+`}`, 400)
		request("/api/accounts/update", `{"email":"status@example.com","status":`+raw+`}`, 400)
		request("/api/accounts/update", `{"emails":["status@example.com"],"status":`+raw+`}`, 400)
		request("/api/accounts/import", `{"accounts":[{"access_token":"invalid","status":`+raw+`}]}`, 400)
	}
	request("/api/accounts?status=1", "", 400)
	if got := s.store.LoadAccounts(); len(got) != 1 || got[0].Status != AccountDisabled {
		t.Fatal("invalid input modified the account pool")
	}
	if err := s.store.UpdateAccountByEmail(email, func(rows []Account) []Account {
		rows[0].ImportPendingStatus = AccountActive
		return rows
	}); err != nil {
		t.Fatal(err)
	}
	edit := request("/api/accounts/update?compact=1", `{"email":"status@example.com","status":"active"}`, 200)
	var result struct{ Item Account }
	if err := json.Unmarshal(edit.Body.Bytes(), &result); err != nil || result.Item.Status != AccountAbnormal {
		t.Fatal("single edit reported an unverified import as active")
	}
	request("/api/accounts/update?compact=1", `{"emails":["status@example.com"],"status":"disabled"}`, 200)
	request("/api/accounts/update?compact=1", `{"emails":["status@example.com"],"status":"active"}`, 200)
	saved, found, err := s.store.AccountByEmail(email)
	if err != nil || !found || saved.Status != AccountAbnormal || saved.ImportPendingStatus != AccountActive {
		t.Fatal("batch edit lost the import hold")
	}
}

func TestAccountsUpdateBatchStatus(t *testing.T) {
	s := &Server{cfg: Config{AuthKey: "admin-key"}, store: NewStore(t.TempDir()), mux: http.NewServeMux()}
	s.routes()
	if err := s.store.SaveAccounts([]Account{
		{AccessToken: "first", Email: emailIdentityTestPtr("first@example.com"), Status: "active"},
		{AccessToken: "second", Email: emailIdentityTestPtr("second@example.com"), Status: "abnormal"},
		{AccessToken: "third", Email: emailIdentityTestPtr("third@example.com"), Status: "active"},
	}); err != nil {
		t.Fatal(err)
	}
	request := func(auth, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/accounts/update", strings.NewReader(body))
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		rec := httptest.NewRecorder()
		s.mux.ServeHTTP(rec, req)
		return rec
	}
	if rec := request("", `{"emails":["first@example.com"],"status":"disabled"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status=%d", rec.Code)
	}
	if rec := request("admin-key", `{"emails":["first@example.com"],"status":"abnormal"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid status=%d", rec.Code)
	}
	if rec := request("admin-key", `{"emails":["first@example.com",1],"status":"disabled"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid token status=%d", rec.Code)
	}
	if rec := request("admin-key", `{"emails":["first@example.com","second@example.com","missing@example.com"],"status":"disabled"}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"updated":2`) {
		t.Fatalf("batch status=%d body=%s", rec.Code, rec.Body.String())
	}
	accounts := s.store.LoadAccounts()
	if accounts[0].Status != "disabled" || accounts[1].Status != "disabled" || accounts[2].Status != "active" {
		t.Fatalf("accounts=%+v", accounts)
	}
}
