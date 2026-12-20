package app

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestAccountPageFiltersAndGlobalStats(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "data"))
	defer s.Close()
	checkAccountPages(t, s)
}

func TestAccountPagePostgres(t *testing.T) {
	s, err := openStore(t.TempDir(), "postgres", postgresTestSchema(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	checkAccountPages(t, s)
}

func checkAccountPages(t *testing.T, s *Store) {
	t.Helper()
	email, created := "a_b@example.com", "2026-12-16T00:00:00+08:00"
	rt, blank := "saved-test-refresh-token", "   "
	if err := s.SaveAccounts([]Account{
		{AccessToken: "unknown", Quota: 100, ImageQuotaUnknown: true},
		{AccessToken: "small", Quota: 1, RefreshToken: &blank},
		{AccessToken: "big", Quota: 5, Email: &email, CreatedAt: &created, TrialState: "discount", TrialPromoLabel: "Team 50%", RefreshToken: &rt},
		{AccessToken: "pro", Type: "pro"},
		{AccessToken: "ban", Status: "banned"},
		{AccessToken: "bad", Status: "abnormal"},
	}); err != nil {
		t.Fatal(err)
	}
	get := func(q accountPageQuery) map[string]any {
		t.Helper()
		result, err := s.accountPage(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	for i, want := range []string{"pro", "big", "small", "unknown", "unknown"} {
		data := get(accountPageQuery{Page: i + 1, Size: 1})
		rows := data["items"].([]Account)
		if data["total"] != 4 || data["page"] != min(4, i+1) || len(rows) != 1 || rows[0].AccessToken != want {
			t.Fatalf("page %d: %v", i+1, data)
		}
		stats := data["summary"].(map[string]int)
		if stats["total"] != 6 || stats["quota"] != 6 || stats["pendingQuota"] != 1 || stats["unlimited"] != 1 {
			t.Fatal(stats)
		}
	}
	from := time.Date(2026, 12, 15, 16, 0, 0, 0, time.UTC).UnixMilli()
	until := from + 1
	q := accountPageQuery{From: &from, Until: &until, Search: "A_B", Trial: "team-offer", EmailsOnly: true}
	if got := get(q)["emails"].([]string); len(got) != 1 || got[0] != email {
		t.Fatal(got)
	}
	q.Until = &from
	if len(get(q)["emails"].([]string)) != 0 {
		t.Fatal("end date must be exclusive")
	}
	if get(accountPageQuery{Status: "banned"})["total"] != 1 {
		t.Fatal("missing banned account")
	}
	page := get(accountPageQuery{Page: 2, Size: 1, SkipStats: true})
	if page["total"] != 4 || page["items"].([]Account)[0].AccessToken != "big" {
		t.Fatal("skipping statistics changed the page")
	}
	for _, key := range []string{"summary", "groups", "types"} {
		if _, ok := page[key]; ok {
			t.Fatalf("unexpected statistics: %s", key)
		}
	}
	items, err := s.selectedAccounts(t.Context(), []string{email, email, "deleted@example.com"})
	if err != nil || len(items) != 1 || items[0].AccessToken != "big" {
		t.Fatalf("selected rows: %d, error: %v", len(items), err)
	}
	if items, err := s.selectedAccounts(t.Context(), nil); err != nil || len(items) != 0 {
		t.Fatalf("empty selection: %d, error: %v", len(items), err)
	}
	compact := get(accountPageQuery{Search: "big", Compact: true})["items"].([]Account)
	if len(compact) != 1 || compact[0].AccessToken != "" || compact[0].Quota != 5 {
		t.Fatal("compact page or exact search failed")
	}
	// Both presence and absence must be explicit on the wire, without the RT.
	payload, err := json.Marshal(get(accountPageQuery{Compact: true, SkipStats: true})["items"])
	if err != nil {
		t.Fatal(err)
	}
	var listed []map[string]any
	if err := json.Unmarshal(payload, &listed); err != nil || len(listed) != 4 {
		t.Fatalf("compact results: %d, error: %v", len(listed), err)
	}
	for _, row := range listed {
		_, exposed := row["refresh_token"]
		if exposed || row["has_refresh_token"] != (row["email"] == email) {
			t.Fatal("compact page must report only the correct refresh token presence")
		}
	}
	if get(accountPageQuery{Search: "bi"})["total"] != 0 {
		t.Fatal("unexpected partial token match")
	}
	n, err := s.updateSelectedAccounts(t.Context(), []string{email}, func(items []Account) { items[0].Status = "disabled" })
	if err != nil || n != 1 || get(accountPageQuery{Status: "disabled"})["total"] != 1 {
		t.Fatalf("batch update: %d %v", n, err)
	}
	selected, missing, err := s.accountsForRefresh(t.Context(), []string{email, "missing@example.com"})
	if err != nil || len(selected) != 1 || missing != 1 {
		t.Fatalf("refresh selection: %d %d %v", len(selected), missing, err)
	}
	checkCleanupAndLogCursor(t, s)
}

func checkCleanupAndLogCursor(t *testing.T, s *Store) {
	t.Helper()
	tasks := []ImageTask{{ID: "running", OwnerID: "u", Status: "running", UpdatedAt: "2000-01-01T00:00:00Z"}, {ID: "recent", OwnerID: "u", Status: "success", UpdatedAt: nowISO()}}
	for i := range 253 {
		tasks = append(tasks, ImageTask{ID: fmt.Sprint(i), OwnerID: "u", Status: "partial_success", UpdatedAt: "2000-01-01 12:00:00"})
	}
	if err := s.SaveTasks(tasks); err != nil {
		t.Fatal(err)
	}
	if n, err := s.deleteExpiredTasks(t.Context(), time.Now().Add(-time.Hour)); err != nil || n != 253 || len(s.LoadTasks()) != 2 {
		t.Fatalf("cleanup: %d %v", n, err)
	}
	l := &logService{store: s}
	for i := range 6 {
		l.addWithID(fmt.Sprint(i), "call", "test", nil)
	}
	first, err := s.queryLogPage(logQuery{typ: "call"}, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	l.addWithID("new", "call", "test", nil)
	next, err := s.logWindow(logQuery{typ: "call"}, 2, 0, first.LastSeq, false)
	if err != nil || len(next.Items) != 2 || next.Items[0]["id"] != "3" {
		t.Fatalf("next: %+v %v", next, err)
	}
	prev, err := s.logWindow(logQuery{typ: "call"}, 2, 0, next.FirstSeq, true)
	if err != nil || len(prev.Items) != 2 || prev.Items[0]["id"] != "5" {
		t.Fatalf("prev: %+v %v", prev, err)
	}
}

func TestAccountPageActiveUnknownMatchesHealth(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	if err := store.SaveAccounts([]Account{
		{AccessToken: "known", Quota: 25}, {AccessToken: "missing", ImageQuotaUnknown: true, Quota: 4},
		{AccessToken: "limited", Status: AccountLimited, ImageQuotaUnknown: true}, {AccessToken: "disabled", Status: AccountDisabled, Quota: 10},
		{AccessToken: "unlimited", Type: "pro", ImageQuotaUnknown: true},
	}); err != nil {
		t.Fatal(err)
	}
	page, err := store.accountPage(t.Context(), accountPageQuery{Status: "active", Health: "unknown"})
	if err != nil {
		t.Fatal(err)
	}
	stats := page["summary"].(map[string]int)
	health, err := store.accountHealth(t.Context(), 1, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if page["total"] != 1 || page["items"].([]Account)[0].AccessToken != "missing" || stats["pendingQuota"] != 1 || stats["quota"] != 25 || stats["unlimited"] != 1 || health.Unknown != 1 || health.Remaining != 25 || health.Unlimited != 1 || health.Active != 3 {
		t.Fatalf("counts page=%v health=%+v", stats, health)
	}
}
