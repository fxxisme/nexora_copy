package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestStructuredAccountMigrationPreservesCredentialsAndMetadata(t *testing.T) {
	dir := t.TempDir()
	email, password, mfa, refresh, user := "person@example.com", "saved-password", "saved-2fa", "saved-refresh", "user-id"
	baseline := 5
	original := Account{AccessToken: "saved-token", Email: &email, Password: &password, PasswordStatus: "confirmed", MFASecret: &mfa, MFAStatus: "enabled", RefreshToken: &refresh, UserID: &user, RegistrationCompleted: true, Quota: 4, InitialQuota: 5, ImageQuotaBaseline: &baseline, WindowSuccess: 1, WindowResetAt: "2026-12-12T12:00:00Z", LimitsProgress: []map[string]any{{"limit": float64(5)}}, Mailbox: map[string]any{"code_api": "local"}, FP: map[string]string{"device": "saved-device"}, ExpiresAt: float64(123456)}
	raw, err := sql.Open("sqlite", filepath.Join(dir, "chatgpt2api.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("CREATE TABLE app_accounts (token_hash TEXT PRIMARY KEY,ordinal BIGINT NOT NULL,payload TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(original)
	if _, err := raw.Exec("INSERT INTO app_accounts VALUES (?,0,?)", hashKey(original.AccessToken), string(payload)); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	store := NewStore(dir)
	migrated := store.LoadAccounts()[0]
	expected := normalizeStoredAccount(original)
	expected.ID = migrated.ID
	if migrated.ID < 1 || !reflect.DeepEqual(migrated, expected) {
		t.Fatalf("account migration did not preserve fields")
	}
	if err := store.UpdateAccountByEmail(email, func(items []Account) []Account {
		items[0].Mailbox["code_api"] = "changed"
		items[0].AccessToken = "rotated"
		return items
	}); err != nil {
		t.Fatal(err)
	}
	if got := store.LoadAccounts()[0]; got.ID != migrated.ID || got.Mailbox["code_api"] != "changed" || ptrString(got.MFASecret) != mfa {
		t.Fatal("row update dropped identity, map mutation or MFA")
	}
	store.Close()
	store = NewStore(dir)
	defer store.Close()
	if got := store.LoadAccounts()[0]; got.ID != migrated.ID || got.AccessToken != "rotated" {
		t.Fatal("reopen reimported stale legacy rows")
	}
}
func TestStructuredTaskMigrationPreservesOwnerAndSettlement(t *testing.T) {
	dir := t.TempDir()
	tasks := []ImageTask{{ID: "same", OwnerID: "a", Status: "running", ChargedCount: 2, RequestedCount: 2, CreatedAt: nowISO()}, {ID: "same", OwnerID: "b", Status: "partial_success", QuotaSettled: true, Data: []map[string]any{{"url": "/images/result.png"}}}}
	data, _ := json.Marshal(tasks)
	if err := os.WriteFile(filepath.Join(dir, "image_tasks.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	store := NewStore(dir)
	defer store.Close()
	if !reflect.DeepEqual(store.LoadTasks(), tasks) {
		t.Fatal("task migration changed owner, charge or results")
	}
}
func TestImageTaskAdmissionHasNoOwnerLimitAcrossStores(t *testing.T) {
	dir := t.TempDir()
	a := NewStore(dir)
	defer a.Close()
	b := NewStore(dir)
	defer b.Close()
	start := make(chan struct{})
	results := make(chan error, 40)
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			store := a
			if i%2 == 0 {
				store = b
			}
			_, created, err := store.insertImageTask(ImageTask{ID: fmt.Sprint(i), OwnerID: "owner", Status: "queued"})
			if err == nil && !created {
				err = errors.New("not created")
			}
			results <- err
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	admitted := 0
	for err := range results {
		if err == nil {
			admitted++

		} else {
			t.Fatal(err)
		}
	}
	if admitted != 40 || len(a.LoadTasks()) != 40 {
		t.Fatalf("admitted %d tasks, want all 40", admitted)
	}
	first := a.LoadTasks()[0]
	if _, created, err := a.insertImageTask(first); err != nil || created {
		t.Fatal("idempotent request was not returned")
	}
	if _, created, err := a.insertImageTask(ImageTask{ID: "other", OwnerID: "other", Status: "queued"}); err != nil || !created {
		t.Fatal("another owner could not submit")
	}
}
func TestStructuredAccountRowUpdatesDoNotReadOtherAccounts(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	if err := store.SaveAccounts([]Account{{AccessToken: "good", Email: emailIdentityTestPtr("good@example.com"), Quota: 3}, {AccessToken: "corrupt", Quota: 3}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec("UPDATE app_account_records SET mailbox='{' WHERE access_token='corrupt'"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAccountByEmail("good@example.com", func(items []Account) []Account { items[0].Success++; return items }); err != nil {
		t.Fatal(err)
	}
	a, ok, err := store.AccountByEmail("good@example.com")
	if err != nil || !ok || a.Success != 1 {
		t.Fatal("row update decoded unrelated corrupt data")
	}
}
func TestImageAccountSelectionUsesCodexPlanAndStableExclusions(t *testing.T) {
	s := NewStore(t.TempDir())
	defer s.Close()
	if err := s.SaveAccounts([]Account{{AccessToken: "web", Quota: 3, Type: "Team"}, {AccessToken: "codex", Quota: 3, Type: "Team", SourceType: "codex"}}); err != nil {
		t.Fatal(err)
	}
	a, err := s.acquireImageAccount(context.Background(), true, "team", nil, 1, time.Minute)
	if err != nil || a.AccessToken != "codex" {
		t.Fatalf("plan selection: %v", err)
	}
	s.releaseImageAccount(a)
	if err := s.UpdateAccountByID(a.ID, func(items []Account) []Account { items[0].AccessToken = "new"; return items }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.acquireImageAccount(context.Background(), true, "team", map[string]bool{accountImageKey(a): true}, 1, time.Minute); err == nil {
		t.Fatal("token rotation bypassed stable exclusion")
	}
}

func TestMergedCredentialLeasesCanStillRelease(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	email := "same@example.com"
	if err := store.SaveAccounts([]Account{{AccessToken: "duplicate", Email: &email, Quota: 3}, {AccessToken: "duplicate", Quota: 3}}); err != nil {
		t.Fatal(err)
	}
	a, err := store.acquireImageAccount(context.Background(), false, "", nil, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.acquireImageAccount(context.Background(), false, "", nil, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	if err := s.mergeDiscoveredEmail(b, Account{Email: &email, Quota: 3}); err != nil {
		t.Fatal(err)
	}
	if store.LoadAccounts()[0].ImageInflight != 2 {
		t.Fatal("merge dropped inflight leases")
	}
	if err := store.releaseImageAccount(a); err != nil {
		t.Fatal(err)
	}
	if err := store.releaseImageAccount(b); err != nil {
		t.Fatal(err)
	}
	if store.LoadAccounts()[0].ImageInflight != 0 {
		t.Fatal("merged credential leases leaked")
	}
}
