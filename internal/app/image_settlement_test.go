package app

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestImageDispatchAndSettlement(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	checkImageDispatchAndSettlement(t, store)
}

func TestImageDispatchAndSettlementPostgres(t *testing.T) {
	store, err := openStore(t.TempDir(), "postgres", postgresTestSchema(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	checkImageDispatchAndSettlement(t, store)
}

func checkImageDispatchAndSettlement(t *testing.T, store *Store) {
	t.Helper()
	secret := "private fixture"
	now := nowISO()
	if err := store.SaveAccounts([]Account{
		{AccessToken: "unknown", ImageQuotaUnknown: true, Quota: 99},
		{AccessToken: "known", Quota: 2, LastUsedAt: &now, Password: &secret, Mailbox: map[string]any{"data": "fixture"}, FP: map[string]string{"user-agent": "test"}},
		{AccessToken: "empty", Quota: 0},
	}); err != nil {
		t.Fatal(err)
	}
	reserve := func() Account {
		a, err := store.acquireImageAccount(t.Context(), false, "", nil, 2, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	a, b, fallback := reserve(), reserve(), reserve()
	if a.AccessToken != "known" || b.ID != a.ID || fallback.AccessToken != "unknown" {
		t.Fatal("wrong quota priority or busy fallback")
	}
	if a.Password != nil || a.Mailbox != nil || a.FP["user-agent"] != "test" {
		t.Fatal("invalid dispatch projection")
	}
	// Concurrent duplicates must each consume their own lease at most once.
	results := make(chan error, 6)
	for _, slot := range []Account{a, b, a, b, fallback, fallback} {
		go func() { results <- store.finishImageAccount(slot.imageLeaseID, &slot) }()
	}
	for range 6 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	got, ok, err := store.AccountByID(a.ID)
	if err != nil || !ok || got.Quota != 0 || got.Success != 2 || got.WindowSuccess != 2 || got.ImageInflight != 0 || got.Status != AccountLimited || got.StatusReason != reasonQuota || ptrString(got.Password) != secret {
		t.Fatalf("success=%d quota=%d inflight=%d status=%s err=%v", got.Success, got.Quota, got.ImageInflight, got.Status, err)
	}
	var transitions int
	if err := store.db.QueryRow("SELECT count(*) FROM app_account_history WHERE next_status='limited'").Scan(&transitions); err != nil || transitions != 1 {
		t.Fatal("unexpected history", transitions, err)
	}
	other, _, err := store.AccountByID(fallback.ID)
	if err != nil || other.Quota != 99 || !other.ImageQuotaUnknown || other.Success != 1 || other.ImageInflight != 0 {
		t.Fatal("unknown quota was decremented or charged twice", err)
	}
}

func TestImageSettlementRollback(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	if err := store.SaveAccounts([]Account{{AccessToken: "a", Quota: 1}}); err != nil {
		t.Fatal(err)
	}
	a, err := store.acquireImageAccount(t.Context(), false, "", nil, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER fail_release BEFORE UPDATE OF image_inflight ON app_account_records BEGIN SELECT RAISE(ABORT,'release failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := store.finishImageAccount(a.imageLeaseID, &a); err == nil {
		t.Fatal("expected write failure")
	}
	row, _, err := store.AccountByID(a.ID)
	if err != nil || row.Quota != 1 || row.Success != 0 || row.ImageInflight != 1 || row.Status != AccountActive {
		t.Fatal("partial settlement persisted", err)
	}
	if _, err := store.db.Exec(`DROP TRIGGER fail_release`); err != nil {
		t.Fatal(err)
	}
	if err := store.finishImageAccount(a.imageLeaseID, &a); err != nil {
		t.Fatal(err)
	}
	row, _, err = store.AccountByID(a.ID)
	if err != nil || row.Quota != 0 || row.Success != 1 || row.ImageInflight != 0 || row.Status != AccountLimited {
		t.Fatal("rolled back lease could not be settled", err)
	}
}

func TestImageAttemptSettlesRefreshedSession(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	if err := store.SaveAccounts([]Account{{AccessToken: "a", Quota: 2}}); err != nil {
		t.Fatal(err)
	}
	s := Server{store: store}
	_, err := s.withImageAccount(t.Context(), "gpt-image-2", "", func(ctx context.Context, a *Account) ([]upstreamImageResult, error, bool) {
		if err := store.UpdateAccountByID(a.ID, func(rows []Account) []Account { rows[0].AccessToken = "new"; return rows }); err != nil {
			t.Fatal(err)
		}
		*a = Account{ID: a.ID, AccessToken: "new", Status: AccountActive}
		return []upstreamImageResult{{Bytes: []byte("ok")}}, nil, false
	})
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("input failed")
	_, err = s.generateImageWithInputLoader(t.Context(), "test", "gpt-image-2", "", "", func() ([][]byte, error) { return nil, failure })
	if !errors.Is(err, failure) {
		t.Fatal(err)
	}
	got := store.LoadAccounts()[0]
	if got.Success != 1 || got.Quota != 1 || got.ImageInflight != 0 {
		t.Fatal("unexpected charge or leaked slot")
	}
}
