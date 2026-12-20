package app

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestImageDispatchRotatesEligibleIdentities(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			dsn := ""
			if backend == "postgres" {
				dsn = postgresTestSchema(t)
			}
			store, err := openStore(t.TempDir(), backend, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			now := time.Now().UTC()
			recent := now.Add(-time.Minute).Format(time.RFC3339Nano)
			old := now.Add(-time.Hour).Format(time.RFC3339Nano)
			expired := "fixture." + base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d}`, now.Add(-time.Hour).Unix()))) + ".fixture"
			if err := store.SaveAccounts([]Account{
				{AccessToken: expired, ExpiresAt: now.Add(time.Hour).Unix(), Quota: 3, LastSuccessAt: recent},
				{AccessToken: "expired-metadata", ExpiresAt: now.Add(-time.Hour).UnixMilli(), Quota: 3},
				{AccessToken: "unknown", ImageQuotaUnknown: true, LastSuccessAt: recent},
				{AccessToken: "refresh-failed", Quota: 3, QuotaConfirmedAt: recent, LastRefreshError: "timeout", LastRefreshAt: nowISO()},
				{AccessToken: "unverified", Quota: 3},
				{AccessToken: "old", Quota: 3, LastSuccessAt: old},
				{AccessToken: "confirmed", Quota: 3, QuotaConfirmedAt: recent, LastErrorAt: old, LastUsedAt: &old},
				{AccessToken: "success", Quota: 3, LastSuccessAt: recent, LastUsedAt: &recent},
			}); err != nil {
				t.Fatal(err)
			}
			// Rebuild the derived field from the old schema, including JWT
			// precedence and the codec's numeric millisecond representation.
			if _, err := store.db.Exec("ALTER TABLE app_account_records DROP COLUMN access_expires_unix"); err != nil {
				t.Fatal(err)
			}
			if err := store.migrateStructuredAccounts(); err != nil {
				t.Fatal(err)
			}
			health, err := store.accountHealth(t.Context(), 1, now)
			if err != nil || health.Available != 6 || health.FreeSlots != 6 {
				t.Fatalf("health out of sync with eligibility: %+v err=%v", health, err)
			}
			seen := map[string]bool{}
			for i := range 6 {
				a, err := store.acquireImageAccount(t.Context(), false, "", seen, 1, time.Minute)
				if err != nil || seen[accountImageKey(a)] || a.ImageQuotaUnknown != (i == 5) || a.AccessToken == expired || a.AccessToken == "expired-metadata" {
					t.Fatalf("wrong eligible identity at position %d: %d err=%v", i, a.ID, err)
				}
				seen[accountImageKey(a)] = true
				if err := store.releaseImageAccount(a); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := store.acquireImageAccount(t.Context(), false, "", seen, 1, time.Minute); !errors.Is(err, errNoImageAccount) {
				t.Fatalf("selected an expired credential: %v", err)
			}
			id := store.LoadAccounts()[0].ID
			if err := store.UpdateAccountByID(id, func(rows []Account) []Account {
				rows[0].AccessToken = "updated"
				return rows
			}); err != nil {
				t.Fatal(err)
			}
			a, err := store.acquireImageAccount(t.Context(), false, "", seen, 1, time.Minute)
			if err != nil || a.ID != id {
				t.Fatalf("updated credential still excluded: %v", err)
			}
			if err := store.releaseImageAccount(a); err != nil {
				t.Fatal(err)
			}
		})
	}
}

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
	const limit = 3 // The known balance, not the concurrency setting, must cap this account.
	reserve := func() Account {
		a, err := store.acquireImageAccount(t.Context(), false, "", nil, limit, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	a, b, fallback := reserve(), reserve(), reserve()
	if a.AccessToken != "known" || b.ID != a.ID || fallback.AccessToken != "unknown" {
		t.Fatal("wrong quota priority or busy fallback")
	}
	health, err := store.accountHealth(t.Context(), limit, time.Now())
	if err != nil || health.Available != 1 || health.UsedSlots != 3 || health.FreeSlots != 2 {
		t.Fatalf("reserved quota counted as free: %+v err=%v", health, err)
	}
	exclude := map[string]bool{accountImageKey(fallback): true}
	if _, err := store.acquireImageAccount(t.Context(), false, "", exclude, limit, time.Minute); !errors.Is(err, errImageSlotsBusy) {
		t.Fatalf("fully reserved balance should wait for settlement: %v", err)
	}
	if err := store.releaseImageAccount(b); err != nil {
		t.Fatal(err)
	}
	if b = reserve(); b.ID != a.ID {
		t.Fatal("an unsuccessful attempt must release its quota reservation")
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
