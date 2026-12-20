package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

func waitImageQueueSize(t *testing.T, q *imageFIFO, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for q.count() != n {
		if time.Now().After(deadline) {
			t.Fatalf("queue size=%d want=%d", q.count(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func imageHealthSnapshot(t *testing.T, s *Server) accountHealthStats {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/accounts/health", nil)
	req.Header.Set("Authorization", "Bearer test")
	rec := httptest.NewRecorder()
	s.handleAccountHealth(rec, req)
	var stats accountHealthStats
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &stats) != nil {
		t.Fatal(rec.Body.String())
	}
	return stats
}

func TestImageFIFOOrderAndCancellation(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	if err := store.SaveAccounts([]Account{{AccessToken: "test", Quota: 10}}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, cfg: Config{AuthKey: "test", ImageAccountConcurrency: 1}}
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	held, err := s.waitImageAccount(ctx, "gpt-image-2", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		index   int
		account Account
		err     error
	}
	done := make(chan result, 6)
	var cancels []context.CancelFunc
	for i := range 6 {
		job, cancel := context.WithCancel(ctx)
		cancels = append(cancels, cancel)
		go func() { a, err := s.waitImageAccount(job, "gpt-image-2", "", nil); done <- result{i, a, err} }()
		waitImageQueueSize(t, &store.imageQueue, i+1)
	}
	for _, i := range []int{2, 0} {
		cancels[i]()
		if got := <-done; got.index != i || !errors.Is(got.err, context.Canceled) {
			t.Fatalf("canceled waiter: %+v", got)
		}
	}
	if stats := imageHealthSnapshot(t, s); stats.Queued != 4 || stats.AccountQueued != 4 || stats.FreeSlots != 0 || stats.UsedSlots != 1 {
		t.Fatal(stats)
	}
	for _, want := range []int{1, 3, 4, 5} {
		if err := store.releaseImageAccount(held); err != nil {
			t.Fatal(err)
		}
		got := <-done
		if got.index != want || got.err != nil {
			t.Fatalf("granted %d instead of %d: %v", got.index, want, got.err)
		}
		held = got.account
	}
	if err := store.releaseImageAccount(held); err != nil {
		t.Fatal(err)
	}
	if stats := imageHealthSnapshot(t, s); stats.Queued != 0 || stats.FreeSlots != 1 || stats.UsedSlots != 0 {
		t.Fatal(stats)
	}
}

func TestImageFIFOSettingsAndSlotCounts(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	if err := store.SaveAccounts([]Account{{AccessToken: "test", Quota: 10}}); err != nil {
		t.Fatal(err)
	}
	s := &Server{root: t.TempDir(), store: store, cfg: Config{AuthKey: "test", Extra: map[string]any{}, ImageAccountConcurrency: 1}}
	cfg, err := loadConfig(filepath.Join(s.root, "config.json"))
	if err != nil || cfg.ImageAccountRetries != 2 || cfg.ImageCandidateLimit != 20 || !cfg.remoteImagePreflight() || cfg.ImageSuccessCooldownSecs != 0 || cfg.ImageQueueTimeoutSecs != 0 || cfg.ImageResultTimeoutSecs != 300 || cfg.ImageBatchConcurrency != 3 {
		t.Fatalf("default retries=%d/%d err=%v", cfg.ImageAccountRetries, cfg.ImageCandidateLimit, err)
	}
	s.cfg.ImageAccountRetries = cfg.ImageAccountRetries
	req := httptest.NewRequest("POST", "/api/settings", strings.NewReader(`{"image_account_concurrency":2,"image_account_retries":0,"image_candidate_limit":12,"image_account_remote_preflight":false,"image_success_cooldown_secs":30,"image_queue_timeout_secs":17,"image_result_timeout_secs":125,"image_batch_concurrency":4}`))
	req.Header.Set("Authorization", "Bearer test")
	rec := httptest.NewRecorder()
	s.handleSettings(rec, req)
	cfg, err = loadConfig(filepath.Join(s.root, "config.json"))
	if err != nil || rec.Code != 200 || cfg.remoteImagePreflight() || cfg.ImageSuccessCooldownSecs != 30 || cfg.ImageAccountRetries != 0 || cfg.ImageCandidateLimit != 12 || cfg.ImageAccountConcurrency != 2 || cfg.ImageQueueTimeoutSecs != 17 || cfg.ImageResultTimeoutSecs != 125 || cfg.ImageBatchConcurrency != 4 {
		t.Fatalf("settings code=%d retries=%d err=%v", rec.Code, cfg.ImageAccountRetries, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for range 2 {
		a, err := s.waitImageAccount(ctx, "gpt-image-2", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer store.releaseImageAccount(a)
	}
	if stats := imageHealthSnapshot(t, s); stats.InUse != 1 || stats.UsedSlots != 2 || stats.FreeSlots != 0 {
		t.Fatal(stats)
	}
}

func TestImageFIFOProxyPreservesCallerDeadline(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	group, err := store.SaveProxyGroup(proxyGroupInput{Name: "fifo", Nodes: []proxyNodeInput{{URL: "http://127.0.0.1:8080", ImageConcurrencyLimit: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, cfg: Config{AuthKey: "test"}}
	// The caller's deadline must be shorter than even the optional plan check.
	ctx, cancel := context.WithTimeout(t.Context(), imagePlanCheckTimeout-time.Second)
	defer cancel()
	route := proxyRoute{NodeID: group.Nodes[0].ID, URL: group.Nodes[0].URL}
	_, release, err := s.acquireImageProxyRoute(ctx, route)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	type probe struct {
		id       int
		deadline time.Time
	}
	// Each FIFO grant runs three probes concurrently on the same proxy slot.
	started := make(chan probe, 9)
	done := make(chan error, 3)
	for i := range 3 {
		go func() {
			client := &UpstreamClient{token: "test", proxyRoute: route, client: proxyRuntimeDoer(func(r *fhttp.Request) (*fhttp.Response, error) {
				// Public homepage warm-up can race with a failed account check.
				// It is not one of the three authenticated probes per grant.
				if r.URL.Path == "/" {
					return upstreamTestResponse(200, "<html></html>"), nil
				}
				deadline, _ := r.Context().Deadline()
				select {
				case started <- probe{i, deadline}:
				default:
					t.Errorf("unexpected extra probe %s", r.URL.Path)
				}
				return nil, &proxyConnectionError{cause: errors.New("test transport stopped")}
			})}
			_, _, err := s.generateImageWithReservedEgressExcluding(ctx, client, Account{}, "test", "gpt-image-2", "", "", nil, nil)
			done <- err
		}()
		waitImageQueueSize(t, &s.imageEgressQueue, i+1)
	}
	if stats := imageHealthSnapshot(t, s); stats.Queued != 3 || stats.ProxyQueued != 3 || stats.AccountQueued != 0 {
		t.Fatal(stats)
	}
	release()
	for range 3 {
		if err := <-done; !isProxyConnectionFailure(err) {
			t.Fatalf("unexpected proxy failure: %v", err)
		}
	}
	if len(started) != 9 {
		t.Fatalf("expected three probes per grant, got %d", len(started))
	}
	for n := range 9 {
		got := <-started
		if deadline, _ := ctx.Deadline(); !got.deadline.Equal(deadline) {
			t.Fatalf("caller deadline changed: %+v", got)
		}
		if want := n / 3; got.id != want {
			t.Fatalf("proxy granted to %d instead of %d", got.id, want)
		}
	}
	if s.imageEgressQueue.count() != 0 || len(s.imageEgressInflight) != 0 {
		t.Fatal("leaked proxy reservations")
	}
}

func TestImageLeaseRenewalAndLoss(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	if err := store.SaveAccounts([]Account{{AccessToken: "test", Quota: 10}}); err != nil {
		t.Fatal(err)
	}
	ttl := 900 * time.Millisecond
	a, err := store.acquireImageAccount(t.Context(), false, "", nil, 1, ttl)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := store.keepImageLease(t.Context(), a, ttl)
	defer stop()
	time.Sleep(time.Until(a.imageLeaseExpiry) + 50*time.Millisecond)
	if _, err := store.acquireImageAccount(ctx, false, "", nil, 1, ttl); !errors.Is(err, errImageSlotsBusy) {
		t.Fatalf("slot was not renewed: %v", err)
	}
	if err := store.releaseImageAccount(a); err != nil {
		t.Fatal(err)
	}
	next, err := store.acquireImageAccount(t.Context(), false, "", nil, 1, imageLeaseTTL)
	if err != nil {
		t.Fatal(err)
	}
	defer store.releaseImageAccount(next)
	select {
	case <-ctx.Done():
		if !errors.Is(context.Cause(ctx), errImageLeaseLost) {
			t.Fatal(context.Cause(ctx))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("old worker still running after its lease was released")
	}
	if err := store.releaseImageAccount(a); err != nil {
		t.Fatal(err)
	}
	if _, err := store.acquireImageAccount(t.Context(), false, "", nil, 1, ttl); !errors.Is(err, errImageSlotsBusy) {
		t.Fatal("stale worker released new lease", err)
	}
}

func TestImageAccountRetryLimitAndRelease(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	if err := store.SaveAccounts([]Account{{AccessToken: "a", Quota: 10}, {AccessToken: "b", Quota: 10}, {AccessToken: "c", Quota: 10}, {AccessToken: "d", Quota: 10}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		limit, want   int
		retry, cancel bool
	}{{0, 1, true, false}, {2, 3, true, false}, {2, 1, false, false}, {10, 3, true, false}, {2, 1, true, true}} {
		s := &Server{store: store, cfg: Config{ImageAccountRetries: tc.limit, ImageAccountConcurrency: 1}}
		seen := map[int64]bool{}
		ctx, cancel := context.WithCancel(t.Context())
		failure := &upstreamStatusError{StatusCode: 503, Path: "/backend-api/files"}
		_, err := s.withImageAccount(ctx, "gpt-image-2", "", func(attempt context.Context, a *Account) ([]upstreamImageResult, error, bool) {
			if seen[a.ID] {
				t.Fatal("same account retried")
			}
			seen[a.ID] = true
			if tc.cancel {
				cancel()
				<-attempt.Done()
			}
			return nil, failure, tc.retry
		})
		cancel()
		var wantErr error = failure
		if tc.cancel {
			wantErr = context.Canceled
		}
		if !errors.Is(err, wantErr) || len(seen) != tc.want {
			t.Fatalf("%+v attempts=%d err=%v", tc, len(seen), err)
		}
		stats, err := store.accountHealth(t.Context(), 1, time.Now())
		if err != nil || stats.UsedSlots != 0 || stats.FreeSlots != 4 {
			t.Fatal(stats, err)
		}
	}
}
