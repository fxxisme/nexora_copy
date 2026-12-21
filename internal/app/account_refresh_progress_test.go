package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSelectAccountsForRefreshOnlyIncludesRequestedEmails(t *testing.T) {
	accounts := []Account{{AccessToken: "first", Email: emailIdentityTestPtr("first@example.com")}, {AccessToken: "second", Email: emailIdentityTestPtr("second@example.com")}, {AccessToken: "third", Email: emailIdentityTestPtr("third@example.com")}}
	selected, missing := selectAccountsForRefresh(accounts, []string{" SECOND@example.com ", "missing@example.com", "second@example.com"})
	if len(selected) != 1 || selected[0].AccessToken != "second" || missing != 1 {
		t.Fatalf("selected=%+v missing=%d", selected, missing)
	}
	selected, missing = selectAccountsForRefresh(accounts, nil)
	if len(selected) != len(accounts) || missing != 0 {
		t.Fatalf("all accounts selected=%+v missing=%d", selected, missing)
	}
	selected, missing = selectAccountsForRefresh(accounts, []string{" ", ""})
	if len(selected) != 0 || missing != 0 {
		t.Fatalf("blank explicit selection refreshed accounts: selected=%+v missing=%d", selected, missing)
	}
}

func TestRefreshAllExcludesAbnormalAndBannedAccounts(t *testing.T) {
	accounts := []Account{
		{AccessToken: "normal", Email: emailIdentityTestPtr("normal@example.com"), Status: "active"},
		{AccessToken: "abnormal", Email: emailIdentityTestPtr("abnormal@example.com"), Status: "abnormal"},
		{AccessToken: "banned", Email: emailIdentityTestPtr("banned@example.com"), Status: "banned"},
		{AccessToken: "limited", Email: emailIdentityTestPtr("limited@example.com"), Status: "limited"},
		{AccessToken: "disabled", Email: emailIdentityTestPtr("disabled@example.com"), Status: "disabled"},
	}
	selected, missing := selectAccountsForRefresh(accounts, nil)
	if missing != 0 || len(selected) != 3 || selected[0].AccessToken != "normal" || selected[1].AccessToken != "limited" || selected[2].AccessToken != "disabled" {
		t.Fatalf("unexpected refresh-all selection: %+v missing=%d", selected, missing)
	}
	selected, missing = selectAccountsForRefresh(accounts, []string{"abnormal@example.com", "banned@example.com"})
	if missing != 0 || len(selected) != 2 {
		t.Fatal("explicit refresh selection was changed by refresh-all filtering")
	}
}

func TestRefreshAllRoutesSkipPoolContainingOnlyAbnormalAccounts(t *testing.T) {
	s := &Server{cfg: Config{AuthKey: "admin-key"}, store: NewStore(t.TempDir())}
	defer s.store.Close()
	accounts := []Account{{AccessToken: "abnormal", Email: emailIdentityTestPtr("abnormal@example.com"), Status: "abnormal"}, {AccessToken: "banned", Email: emailIdentityTestPtr("banned@example.com"), Status: "banned"}}
	if err := s.store.SaveAccounts(accounts); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		status  int
	}{
		{"sync", s.handleAccountsRefresh, http.StatusOK},
		{"async", s.handleAccountsRefreshStart, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/accounts/refresh", strings.NewReader(`{"emails":[]}`))
			req.Header.Set("Authorization", "Bearer admin-key")
			rec := httptest.NewRecorder()
			tc.handler(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if tc.name == "sync" {
				var body struct {
					Refreshed int              `json:"refreshed"`
					Errors    []map[string]any `json:"errors"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Refreshed != 0 || len(body.Errors) != 0 {
					t.Fatalf("excluded accounts were refreshed: %s", rec.Body.String())
				}
			}
		})
	}
	for i, current := range s.store.LoadAccounts() {
		if current.Status != accounts[i].Status || current.Fail != 0 || current.QuotaCheckedAt != "" {
			t.Fatal("refresh-all changed an excluded account")
		}
	}
}

func TestAccountRefreshProgressReportsConcurrentResults(t *testing.T) {
	jobs := &accountRefreshJobs{}
	id, err := jobs.create(20)
	if err != nil {
		t.Fatal(err)
	}
	accounts := make([]Account, 20)
	for i := range accounts {
		accounts[i].AccessToken = fmt.Sprintf("token-%d", i)
	}
	runAccountRefreshBatch(context.Background(), accounts, func(_ context.Context, account Account) (quotaOutcome, error) {
		if strings.HasSuffix(account.AccessToken, "1") {
			return quotaNotChecked, errors.New("test failure")
		}
		return quotaConfirmed, nil
	}, func(index int, result accountCheckResult) {
		err := result.err
		if err != nil {
			jobs.record(id, &accountRefreshFailure{Account: accounts[index].AccessToken, Error: err.Error()})
		} else {
			jobs.record(id, nil)
		}
	})
	jobs.finish(id)
	progress, ok := jobs.get(id)
	if !ok || !progress.Done || progress.Processed != 20 || progress.Refreshed != 18 || progress.Failed != 2 || len(progress.Errors) != 2 {
		t.Fatalf("progress=%+v exists=%t", progress, ok)
	}
	progress.Errors[0].Error = "changed"
	again, _ := jobs.get(id)
	if again.Errors[0].Error == "changed" {
		t.Fatal("progress snapshot aliases stored errors")
	}
}

func TestAccountRefreshProgressRoutesRequireAdmin(t *testing.T) {
	s := &Server{cfg: Config{AuthKey: "admin-key"}, store: NewStore(t.TempDir()), mux: http.NewServeMux()}
	s.routes()
	start := func(auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/accounts/refresh/start", strings.NewReader(`{"emails":["deleted-token@example.com"]}`))
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		rec := httptest.NewRecorder()
		s.mux.ServeHTTP(rec, req)
		return rec
	}
	if rec := start(""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized start status=%d", rec.Code)
	}
	rec := start("admin-key")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start status=%d body=%s", rec.Code, rec.Body.String())
	}
	var started struct {
		ID string `json:"progress_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil || started.ID == "" {
		t.Fatalf("start response=%s err=%v", rec.Body.String(), err)
	}
	path := "/api/accounts/refresh/progress/" + started.ID
	check := func(auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		rec := httptest.NewRecorder()
		s.mux.ServeHTTP(rec, req)
		return rec
	}
	if rec := check(""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized progress status=%d", rec.Code)
	}
	deadline := time.Now().Add(time.Second)
	for {
		rec = check("admin-key")
		if rec.Code != http.StatusOK {
			t.Fatalf("progress status=%d body=%s", rec.Code, rec.Body.String())
		}
		var progress accountRefreshProgress
		if err := json.Unmarshal(rec.Body.Bytes(), &progress); err != nil {
			t.Fatal(err)
		}
		if progress.Done {
			if progress.Total != 1 || progress.Processed != 1 || progress.Failed != 1 || strings.Contains(rec.Body.String(), "deleted-token") {
				t.Fatalf("unexpected progress=%s", rec.Body.String())
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("refresh progress did not finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestAccountRefreshRejectsInvalidExplicitSelection(t *testing.T) {
	s := &Server{cfg: Config{AuthKey: "admin-key"}, store: NewStore(t.TempDir())}
	defer s.store.Close()
	if err := s.store.SaveAccounts([]Account{{AccessToken: "existing-token", Email: emailIdentityTestPtr("existing-token@example.com"), Status: "active"}}); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, path, body string
		handler          http.HandlerFunc
	}{
		{name: "start blank selection", path: "/api/accounts/refresh/start", body: `{"emails":[" "]}`, handler: s.handleAccountsRefreshStart},
		{name: "sync blank selection", path: "/api/accounts/refresh", body: `{"emails":[" "]}`, handler: s.handleAccountsRefresh},
		{name: "sync malformed body", path: "/api/accounts/refresh", body: `{broken`, handler: s.handleAccountsRefresh},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, test.path, strings.NewReader(test.body))
			req.Header.Set("Authorization", "Bearer admin-key")
			rec := httptest.NewRecorder()
			test.handler(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("invalid selection status=%d body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestAccountRefreshProgressStoreConcurrentRead(t *testing.T) {
	jobs := &accountRefreshJobs{}
	id, err := jobs.create(100)
	if err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	for range 10 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for range 10 {
				jobs.record(id, nil)
				_, _ = jobs.get(id)
			}
		}()
	}
	workers.Wait()
	progress, _ := jobs.get(id)
	if progress.Processed != 100 {
		t.Fatalf("processed=%d", progress.Processed)
	}
}

func TestAccountRefreshProgressKeepsActiveJobsUntilCompletion(t *testing.T) {
	jobs := &accountRefreshJobs{}
	id, err := jobs.create(1)
	if err != nil {
		t.Fatal(err)
	}
	jobs.mu.Lock()
	jobs.items[id].updatedAt = time.Now().Add(-2 * time.Hour)
	jobs.mu.Unlock()
	if _, ok := jobs.get(id); !ok {
		t.Fatal("active job expired before completion")
	}
	if _, err := jobs.create(1); err != nil {
		t.Fatal(err)
	}
	jobs.finish(id)
	jobs.mu.Lock()
	jobs.items[id].updatedAt = time.Now().Add(-11 * time.Minute)
	jobs.mu.Unlock()
	if _, ok := jobs.get(id); ok {
		t.Fatal("completed job was retained past its TTL")
	}
}

func TestAccountJobLimitCountsOnlyActiveJobs(t *testing.T) {
	var jobs accountRefreshJobs
	for range 2 * accountJobLimit {
		id, err := jobs.create(1)
		if err != nil {
			t.Fatal("completed jobs exhausted execution capacity", err)
		}
		jobs.finish(id)
	}
	if len(jobs.items) > accountJobLimit {
		t.Fatal("completed progress cache grew without bound")
	}
	var active []string
	for range accountJobLimit {
		id, err := jobs.create(1)
		if err != nil {
			t.Fatal("completed history blocked a running job", err)
		}
		active = append(active, id)
	}
	if _, err := jobs.create(1); err == nil {
		t.Fatal("running jobs exceeded the concurrency limit")
	}
	jobs.finish(active[0])
	if _, err := jobs.create(1); err != nil {
		t.Fatal("completed job did not release its slot", err)
	}
	for _, id := range active[1:] {
		if p, ok := jobs.get(id); !ok || p.Done {
			t.Fatal("evicted an active job")
		}
	}
}
