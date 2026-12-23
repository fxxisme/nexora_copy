package app

import (
	"context"
	"testing"
	"time"
)

func TestAccountUpdatedAtTracksChangesWithoutTouchingOtherRows(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	created, updated := "2026-01-01T00:00:00Z", "2026-01-02T00:00:00Z"
	email, peerEmail := "changed@example.com", "peer@example.com"
	if err := store.SaveAccounts([]Account{
		{AccessToken: "target", Email: &email, Quota: 3, CreatedAt: &created, UpdatedAt: &updated},
		{AccessToken: "peer", Email: &peerEmail, CreatedAt: &created, UpdatedAt: &updated},
	}); err != nil {
		t.Fatal(err)
	}
	original, _, _ := store.AccountByEmail(email)
	if ptrString(original.UpdatedAt) != updated {
		t.Fatal("new account lost imported update time")
	}
	if err := store.SaveAccounts(store.LoadAccounts()); err != nil {
		t.Fatal(err)
	}
	unchanged, _, _ := store.AccountByEmail(email)
	if ptrString(unchanged.UpdatedAt) != updated {
		t.Fatal("no-op collection save changed update time")
	}
	start := time.Now()
	if err := store.UpdateAccountByEmail(email, func(accounts []Account) []Account {
		accounts[0].Quota++
		return accounts
	}); err != nil {
		t.Fatal(err)
	}
	changed, _, err := store.AccountByEmail(email)
	if err != nil {
		t.Fatal(err)
	}
	stamp, err := time.Parse(time.RFC3339Nano, ptrString(changed.UpdatedAt))
	if err != nil || stamp.Before(start) || stamp.After(time.Now()) ||
		changed.ID != original.ID || ptrString(changed.CreatedAt) != created || changed.Quota != 4 {
		t.Fatal("account change did not record its actual write time and preserve creation")
	}
	peer, _, _ := store.AccountByEmail(peerEmail)
	if ptrString(peer.UpdatedAt) != updated {
		t.Fatal("single-account write changed the peer timestamp")
	}
	if err := store.UpdateAccountByEmail(email, func(accounts []Account) []Account {
		stale := "2000-01-01T00:00:00Z"
		accounts[0].UpdatedAt = &stale
		return accounts
	}); err != nil {
		t.Fatal(err)
	}
	unchanged, _, _ = store.AccountByEmail(email)
	if ptrString(unchanged.UpdatedAt) != ptrString(changed.UpdatedAt) {
		t.Fatal("timestamp-only stale snapshot overwrote actual write time")
	}
}

func TestAccountUpdatedAtColumnUpgradePreservesUnknownHistory(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	created := "2026-01-01T00:00:00Z"
	if err := store.SaveAccounts([]Account{{AccessToken: "legacy", Email: emailIdentityTestPtr("legacy@example.com"), CreatedAt: &created}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec("ALTER TABLE app_account_records DROP COLUMN updated_at"); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = NewStore(dir)
	defer store.Close()
	legacy, found, err := store.AccountByEmail("legacy@example.com")
	if err != nil || !found || legacy.UpdatedAt != nil || ptrString(legacy.CreatedAt) != created {
		t.Fatal("column upgrade fabricated historical update time or lost creation")
	}
	if err := store.UpdateAccountByEmail("legacy@example.com", func(accounts []Account) []Account {
		accounts[0].Status = "disabled"
		return accounts
	}); err != nil {
		t.Fatal(err)
	}
	changed, _, err := store.AccountByEmail("legacy@example.com")
	if err != nil || changed.UpdatedAt == nil || ptrString(changed.CreatedAt) != created {
		t.Fatal("upgraded account did not record its first actual update")
	}
}

func TestImageAccountUseUpdatesTimestampButReleaseDoesNot(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	old := "2026-01-01T00:00:00Z"
	if err := store.SaveAccounts([]Account{{AccessToken: "image", Quota: 3, UpdatedAt: &old}}); err != nil {
		t.Fatal(err)
	}
	account, err := store.acquireImageAccount(context.Background(), false, "", nil, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if ptrString(account.UpdatedAt) == old || ptrString(account.UpdatedAt) != ptrString(account.LastUsedAt) {
		t.Fatal("image use did not update both timestamps")
	}
	store.releaseImageAccount(account)
	saved, _, err := store.AccountByID(account.ID)
	if err != nil || ptrString(saved.UpdatedAt) != ptrString(account.UpdatedAt) || saved.ImageInflight != 0 {
		t.Fatal("lease release changed account timestamp or did not release the slot")
	}
}
