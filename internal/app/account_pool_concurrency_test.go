package app

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestImageAccountSlotsAreSharedAcrossStores(t *testing.T) {
	dir := t.TempDir()
	a := NewStore(dir)
	defer a.Close()
	if err := a.SaveAccounts([]Account{{AccessToken: "account-1", Quota: 10}}); err != nil {
		t.Fatal(err)
	}
	b := NewStore(dir)
	defer b.Close()
	start := make(chan struct{})
	results := make(chan Account, 20)
	errs := make(chan error, 20)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			store := a
			if i%2 == 0 {
				store = b
			}
			account, err := store.acquireImageAccount(context.Background(), false, "", nil, 3, time.Minute)
			results <- account
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	close(errs)
	success, busy := 0, 0
	for err := range errs {
		if err == nil {
			success++
		} else if errors.Is(err, errImageSlotsBusy) {
			busy++
		} else {
			t.Fatal(err)
		}
	}
	if success != 3 || busy != 17 || a.LoadAccounts()[0].ImageInflight != 3 {
		t.Fatalf("slots success=%d busy=%d inflight=%d", success, busy, a.LoadAccounts()[0].ImageInflight)
	}
	for account := range results {
		if account.ID > 0 {
			if err := b.releaseImageAccount(account); err != nil {
				t.Fatal(err)
			}
			if err := a.releaseImageAccount(account); err != nil {
				t.Fatal(err)
			}
		}
	}
	if a.LoadAccounts()[0].ImageInflight != 0 {
		t.Fatal("release was not idempotent")
	}
}
func TestImageAccountSlotsReleaseAfterTokenRotationAndExpire(t *testing.T) {
	s := NewStore(t.TempDir())
	defer s.Close()
	if err := s.SaveAccounts([]Account{{AccessToken: "old", Quota: 3}}); err != nil {
		t.Fatal(err)
	}
	a, err := s.acquireImageAccount(context.Background(), false, "", nil, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateAccountByID(a.ID, func(items []Account) []Account {
		items[0].AccessToken = "new"
		items[0].ImageInflight = 0
		return items
	}); err != nil {
		t.Fatal(err)
	}
	current := s.LoadAccounts()[0]
	if current.ID != a.ID || current.ImageInflight != 1 {
		t.Fatalf("rotation changed identity or slots: %+v", current)
	}
	if err := s.releaseImageAccount(a); err != nil {
		t.Fatal(err)
	}
	next, err := s.acquireImageAccount(context.Background(), false, "", nil, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE app_image_account_leases SET expires_at=0"); err != nil {
		t.Fatal(err)
	}
	recovered, err := s.acquireImageAccount(context.Background(), false, "", nil, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.releaseImageAccount(next); err != nil {
		t.Fatal(err)
	}
	if s.LoadAccounts()[0].ImageInflight != 1 {
		t.Fatal("expired lease released a newer slot")
	}
	if err := s.releaseImageAccount(recovered); err != nil {
		t.Fatal(err)
	}
}
func TestImageAccountSlotsWaitUntilReleaseAndHonorCancellation(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	if err := store.SaveAccounts([]Account{{AccessToken: "account", Quota: 3}}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, cfg: Config{ImageAccountConcurrency: 1}}
	first, err := s.waitImageAccount(context.Background(), "gpt-image-2", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := s.waitImageAccount(ctx, "gpt-image-2", "", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait error %v", err)
	}
	ready := make(chan Account, 1)
	go func() { a, _ := s.waitImageAccount(context.Background(), "gpt-image-2", "", nil); ready <- a }()
	if err := store.releaseImageAccount(first); err != nil {
		t.Fatal(err)
	}
	select {
	case a := <-ready:
		if a.ID != first.ID {
			t.Fatal("wrong resumed account")
		}
		store.releaseImageAccount(a)
	case <-time.After(time.Second):
		t.Fatal("waiter did not resume")
	}
}
