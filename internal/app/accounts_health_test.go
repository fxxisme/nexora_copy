package app

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestAccountHealth(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	checkAccountHealth(t, store)
	checkPoolQueries(t, store)
}

func TestAccountHealthPostgres(t *testing.T) {
	store, err := openStore(t.TempDir(), "postgres", postgresTestSchema(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	checkAccountHealth(t, store)
	checkPoolQueries(t, store)
}

func checkPoolQueries(t *testing.T, store *Store) {
	t.Helper()
	ctx := context.Background()
	email := "same@example.com"
	if err := store.SaveAccounts([]Account{{AccessToken: "a", Email: &email, Quota: 1}, {AccessToken: "b", Email: emailIdentityTestPtr("b@example.com"), Status: "banned"}, {AccessToken: "c", Quota: 2}, {AccessToken: "d", Type: "plus"}}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, accountPool: newAccountPool(&Config{})}
	for _, want := range []string{"a", "c", "a"} {
		a, err := s.pickTextAccountExcluding(nil, "free")
		if err != nil || a.AccessToken != want {
			t.Fatalf("rotation %s: %v", a.AccessToken, err)
		}
	}
	peerID := store.LoadAccounts()[2].ID
	a, err := s.pickTextAccountExcluding(map[int64]bool{peerID: true}, "free")
	if err != nil || a.AccessToken != "a" {
		t.Fatal("excluded account selected", err)
	}
	page, err := store.accountPage(ctx, accountPageQuery{Health: "unidentified", Compact: true})
	if err != nil || page["total"] != 2 {
		t.Fatal("unidentified email filter", err)
	}
	err = store.updateIdentities([]Account{{Email: &email}}, func(items []Account) []Account {
		if len(items) != 1 {
			t.Errorf("unexpected scope: %d", len(items))
		}
		items[0].Status = "disabled"
		return items
	})
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := store.db.QueryRow("SELECT COUNT(*) FROM app_account_history WHERE previous_status='active' AND next_status='disabled'").Scan(&n); err != nil || n != 1 {
		t.Fatal("history", n, err)
	}
	if _, ok, err := store.AccountByID(peerID); err != nil || !ok {
		t.Fatal("unrelated account lost", err)
	}
}

func TestRefreshFailureBackoff(t *testing.T) {
	now := time.Now()
	a := Account{AccessToken: "a", Status: "limited", LastRefreshAt: now.UTC().Format(time.RFC3339Nano), LastRefreshError: "请求超时", RefreshFailures: 3}
	if accountQuotaRefreshDue(a, now.Add(19*time.Minute)) || !accountQuotaRefreshDue(a, now.Add(20*time.Minute)) {
		t.Fatal("expected 20 minute delay")
	}
}

func checkAccountHealth(t *testing.T, store *Store) {
	ctx := context.Background()
	s := &Server{store: store}
	if err := store.SaveAccounts([]Account{
		{AccessToken: "one", Quota: 3}, {AccessToken: "two", ImageQuotaUnknown: true},
		{AccessToken: "blocked", Status: "disabled", Quota: 5}, {AccessToken: "zero"},
	}); err != nil {
		t.Fatal(err)
	}
	a, err := store.acquireImageAccount(ctx, false, "", nil, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	s.markAccountFailureFor(a, fmt.Errorf("%w status=401 secret", errImageStoragePUT), true, "")
	s.recordRefreshFailure(a, context.DeadlineExceeded, false)
	read := func() Account {
		got, ok, err := store.AccountByID(a.ID)
		if err != nil || !ok {
			t.Fatal(err)
		}
		return got
	}
	got := read()
	if got.Status != "active" || got.Fail != 0 || got.LastError != "图片上传失败" || got.LastErrorAt == "" || got.LastRefreshError != "请求超时" {
		t.Fatal(got)
	}
	now := time.Now()
	for _, outcome := range []string{"success", "partial_success", "failed", "started"} {
		if _, err := store.db.Exec(`INSERT INTO app_logs(id,event_day,log_type,endpoint,outcome,payload) VALUES (`+store.placeholders(6, 1)+`)`, outcome, now.Format("2006-01-02"), "call", "/v1/images/edits", outcome, "{}"); err != nil {
			t.Fatal(err)
		}
	}
	stats, err := store.accountHealth(ctx, 1, now)
	if err != nil || stats != (accountHealthStats{Total: 4, Active: 3, Remaining: 3, Uncounted: 1, Available: 1, InUse: 1, UsedSlots: 1, FreeSlots: 1, Unknown: 1, RefreshFailed: 1, Success: 2, Completed: 3}) {
		t.Fatal(stats, err)
	}
	if err := s.applyAccountInfoRefresh(got, Account{Quota: 3, Status: "active"}); err != nil {
		t.Fatal(err)
	}
	stats, err = store.accountHealth(ctx, 1, now.Add(2*time.Minute))
	if err != nil || stats.FreeSlots != 2 || stats.InUse != 0 || stats.UsedSlots != 0 || stats.RefreshFailed != 0 {
		t.Fatal(stats, err)
	}
	if _, err := store.db.Exec("UPDATE app_image_account_leases SET expires_at=0"); err != nil {
		t.Fatal(err)
	}
	if err := store.cleanupExpiredImageLeases(ctx); err != nil || read().ImageInflight != 0 {
		t.Fatalf("expired slot not reclaimed: %v", err)
	}
	s.markAccountFailureFor(a, errors.New("status=503 secret"), true, "")
	if read().ConsecutiveFailures != 1 {
		t.Fatal("missing failure")
	}
	s.markAccountSuccessFor(a, true)
	page, err := store.accountPage(ctx, accountPageQuery{Compact: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range page["items"].([]Account) {
		if row.ID == a.ID && row.LastSuccessAt != "" && row.ConsecutiveFailures == 0 && row.LastError == "上游请求失败" && row.LastRefreshAt != "" {
			return
		}
	}
	t.Fatal("compact page missing health history")
}
