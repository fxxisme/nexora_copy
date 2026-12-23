package app

import (
	"context"
	"errors"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

func TestImageRemotePreflightToggleAndPositiveQuota(t *testing.T) {
	for _, mode := range []string{"default", "disabled", "missing", "stale"} {
		t.Run(mode, func(t *testing.T) {
			store := NewStore(t.TempDir())
			defer store.Close()
			if err := store.SaveAccounts([]Account{{AccessToken: "fixture", SourceType: "codex", Type: "plus", Quota: 20}}); err != nil {
				t.Fatal(err)
			}
			s := &Server{store: store}
			if mode == "disabled" {
				off := false
				s.cfg.ImageAccountRemotePreflight = &off
			}
			var probes atomic.Int32
			var submissions atomic.Int32
			model := "plus-codex-gpt-image-2"
			ctx := timedImageRequest(httptest.NewRequest("POST", "/v1/images/edits", nil)).Context()
			_, err := s.withImageAccount(ctx, model, "", func(ctx context.Context, a *Account) ([]upstreamImageResult, error, bool) {
				client := &UpstreamClient{token: a.AccessToken, client: upstreamDoerFunc(func(req *fhttp.Request) (*fhttp.Response, error) {
					switch req.URL.Path {
					case accountMePath, accountCheckPath:
						probes.Add(1)
						return upstreamTestResponse(200, `{}`), nil
					case "/backend-api/conversation/init":
						probes.Add(1)
						if mode == "missing" {
							return upstreamTestResponse(200, `{}`), nil
						}
						if mode == "stale" {
							if err := store.UpdateAccountByID(a.ID, func(rows []Account) []Account {
								rows[0].Quota = 8
								rows[0].QuotaCheckedAt = nowISO()
								return rows
							}); err != nil {
								return nil, err
							}
						}
						return upstreamTestResponse(200, `{"limits_progress":[{"feature_name":"image_gen","remaining":3,"reset_after":"2099-01-01T00:00:00Z"}]}`), nil
					case "/backend-api/codex/responses":
						submissions.Add(1)
						return upstreamTestResponse(200, "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"image_generation_call\",\"result\":\"aW1hZ2U=\"}}\n\ndata: [DONE]\n\n"), nil
					default:
						return nil, errors.New("unexpected request")
					}
				})}
				return s.runImageAttemptWithClient(ctx, client, *a, "test", model, "", "", nil)
			})
			wantQuota, wantProbes := 19, int32(3)
			switch mode {
			case "default":
				wantQuota = 2
			case "disabled":
				wantProbes = 0
			case "stale":
				wantQuota = 7
			}
			got := store.LoadAccounts()[0]
			if err != nil || submissions.Load() != 1 || probes.Load() != wantProbes || got.Quota != wantQuota || got.ImageInflight != 0 || got.Success != 1 {
				t.Fatalf("quota=%d probes=%d submissions=%d success=%d err=%v", got.Quota, probes.Load(), submissions.Load(), got.Success, err)
			}
			if mode == "default" && (got.QuotaConfirmedAt == "" || got.LastConfirmedQuota == nil || *got.LastConfirmedQuota != 3 || ptrString(got.RestoreAt) != "2099-01-01T00:00:00Z") {
				t.Fatal("missing confirmed quota metadata")
			}
		})
	}
}

func TestImageIdentityCapacityAndSettlement(t *testing.T) {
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
			id := "shared-identity"
			if err := store.SaveAccounts([]Account{{AccessToken: "a", AccountID: &id, Quota: 4}, {AccessToken: "b", AccountID: &id, SourceType: "codex", Type: "plus", Quota: 3}}); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			stats, err := store.accountHealth(ctx, 5, time.Now())
			if err != nil || stats.Total != 2 || stats.Active != 2 || stats.Available != 1 || stats.FreeSlots != 3 || stats.Remaining != 3 {
				t.Fatalf("before: %+v err=%v", stats, err)
			}
			type result struct {
				a   Account
				err error
			}
			results := make(chan result, 12)
			start := make(chan struct{})
			for i := range 12 {
				go func() {
					<-start
					a, err := store.acquireImageAccount(ctx, i%2 == 0, "", nil, 1, time.Minute)
					results <- result{a, err}
				}()
			}
			close(start)
			var held Account
			for range 12 {
				r := <-results
				if errors.Is(r.err, errImageSlotsBusy) {
					continue
				}
				if r.err != nil || held.ID != 0 {
					t.Fatalf("overlapping leases: %d %d %v", held.ID, r.a.ID, r.err)
				}
				held = r.a
			}
			if held.ID == 0 {
				t.Fatal("no winner")
			}
			if _, err := store.acquireImageAccount(ctx, false, "", map[string]bool{accountImageKey(held): true}, 3, time.Minute); !errors.Is(err, errNoImageAccount) {
				t.Fatalf("retried same identity: %v", err)
			}
			stats, err = store.accountHealth(ctx, 1, time.Now())
			if err != nil || stats.InUse != 1 || stats.UsedSlots != 1 || stats.FreeSlots != 0 {
				t.Fatalf("busy: %+v %v", stats, err)
			}
			if err := store.syncImagePreflightQuota(ctx, held, Account{Quota: 2, Status: AccountActive, QuotaCheckedAt: nowISO()}); err != nil {
				t.Fatal(err)
			}
			held.imageSuccessCooldown = time.Minute
			if err := store.finishImageAccount(held.imageLeaseID, &held); err != nil {
				t.Fatal(err)
			}
			if err := store.finishImageAccount(held.imageLeaseID, &held); err != nil {
				t.Fatal(err)
			}
			rows := store.LoadAccounts()
			if rows[0].Quota != 1 || rows[1].Quota != 1 || rows[0].Success+rows[1].Success != 1 {
				t.Fatal("duplicate quota debit or success")
			}
			page, err := store.accountPage(ctx, accountPageQuery{})
			if err != nil || page["summary"].(map[string]int)["quota"] != 1 {
				t.Fatalf("summary: %v %v", page["summary"], err)
			}
			if _, err := store.acquireImageAccount(ctx, false, "", nil, 3, time.Minute); !errors.Is(err, errNoImageAccount) {
				t.Fatalf("success cooldown: %v", err)
			}
			for _, tc := range []struct {
				after time.Duration
				free  int
			}{{0, 0}, {2 * time.Minute, 1}} {
				stats, err = store.accountHealth(ctx, 3, time.Now().Add(tc.after))
				if err != nil || stats.Remaining != 1 || stats.FreeSlots != tc.free || stats.UsedSlots != 0 {
					t.Fatalf("after: %+v err=%v", stats, err)
				}
			}
		})
	}
}

func TestImagePreflightConcurrentQuotaDrop(t *testing.T) {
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
			id := "shared"
			if err := store.SaveAccounts([]Account{{AccessToken: "a", AccountID: &id, Quota: 3}, {AccessToken: "b", AccountID: &id, Quota: 3}}); err != nil {
				t.Fatal(err)
			}
			s := &Server{store: store, cfg: Config{AutoRemoveRateLimitedAccounts: true}}
			ctx := context.WithValue(t.Context(), imageRemotePreflightKey{}, true)
			var leases [3]Account
			for i := range leases {
				leases[i], err = store.acquireImageAccount(ctx, false, "", nil, 3, time.Minute)
				if err != nil {
					t.Fatal(err)
				}
			}
			// All three workers acquired their slots before the upstream
			// returned a smaller balance. Hold the winner until all have checked.
			type outcome struct {
				a   Account
				err error
			}
			results := make(chan outcome, len(leases))
			for _, a := range leases {
				go func() {
					results <- outcome{a, store.syncImagePreflightQuota(ctx, a, Account{Quota: 1, Status: AccountActive, QuotaCheckedAt: nowISO()})}
				}()
			}
			var winner Account
			for range leases {
				r := <-results
				if r.err == nil {
					if winner.ID != 0 {
						t.Fatal("multiple submissions for one credit")
					}
					winner = r.a
					continue
				}
				if accountErrorReason(r.err) != reasonQuota || !shouldRetryImageAccount(r.err) {
					t.Fatalf("unexpected denial: %v", r.err)
				}
				s.markAccountFailureFor(r.a, r.err, true, "")
				if err := store.releaseImageAccount(r.a); err != nil {
					t.Fatal(err)
				}
			}
			if winner.ID == 0 {
				t.Fatal("no worker admitted")
			}
			if err := store.finishImageAccount(winner.imageLeaseID, &winner); err != nil {
				t.Fatal(err)
			}
			rows := store.LoadAccounts()
			if len(rows) != 2 || rows[0].Success+rows[1].Success != 1 {
				t.Fatal("local denial removed a sibling or double-charged the request")
			}
			for _, row := range rows {
				if row.Status != AccountLimited || row.Quota != 0 || row.ImageInflight != 0 || row.Fail != 0 || row.ConsecutiveFailures != 0 {
					t.Fatalf("bad settlement: status=%s quota=%d in-flight=%d failures=%d", row.Status, row.Quota, row.ImageInflight, row.Fail)
				}
			}
		})
	}
}

func TestImageCapabilityCooldownAndMissCache(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	ctx := timedImageRequest(httptest.NewRequest("POST", "/v1/images/edits", nil)).Context()
	upload := context.WithValue(ctx, imageUploadRequiredKey{}, true)
	acquire := func(ctx context.Context) (Account, error) {
		return store.acquireImageAccount(ctx, false, "", nil, 1, time.Minute)
	}
	for range 2 {
		if _, err := acquire(upload); !errors.Is(err, errNoImageAccount) {
			t.Fatal(err)
		}
	}
	if imageTimingFrom(ctx).values["image_no_candidate_cache_hits"] != 1 {
		t.Fatal("missing scoped negative cache")
	}
	if err := store.SaveAccounts([]Account{{AccessToken: "a", Quota: 4}}); err != nil {
		t.Fatal(err)
	}
	a, err := acquire(upload)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, cfg: Config{AutoRemoveRateLimitedAccounts: true}}
	limited := &upstreamStatusError{Path: "/backend-api/files", StatusCode: 429, RetryAfter: time.Hour, Body: `{"error":{"message":"file upload limit reached"}}`}
	s.markAccountFailureFor(a, limited, true, "")
	if err := store.releaseImageAccount(a); err != nil {
		t.Fatal(err)
	}
	if _, err = acquire(upload); !errors.Is(err, errImageUploadLimited) || imageGenerationErrorDetails(err).Code != "image_upload_rate_limited" {
		t.Fatalf("upload still eligible: %v", err)
	}
	a, err = acquire(ctx)
	if err != nil {
		t.Fatal("normal generation blocked", err)
	}
	row := store.LoadAccounts()[0]
	if row.Quota != 4 || row.Status != AccountActive || row.ImageUploadCooldownUntil < time.Now().Add(59*time.Minute).UnixMilli() {
		t.Fatal("not isolated to uploads")
	}
	if err := store.releaseImageAccount(a); err != nil {
		t.Fatal(err)
	}
	s.markAccountFailureFor(a, &imageTimeoutError{code: "image_download_timeout", cause: context.DeadlineExceeded}, true, "")
	if store.LoadAccounts()[0].ImageTimeoutCount != 0 {
		t.Fatal("download changed result cooldown")
	}
	now := time.Now()
	resultTimeout := &imageTimeoutError{code: "image_poll_timeout", cause: context.DeadlineExceeded}
	for i := 1; i <= 9; i++ {
		if err := store.recordImageCooldown(a, resultTimeout, now, nil); err != nil {
			t.Fatal(err)
		}
		row = store.LoadAccounts()[0]
		if row.ImageTimeoutCount != min(i, 8) || row.ImageCooldownUntil != now.Add(time.Duration(min(i, 8))*15*time.Minute).UnixMilli() {
			t.Fatalf("step %d: %d %d", i, row.ImageTimeoutCount, row.ImageCooldownUntil)
		}
	}
	if _, err = acquire(ctx); !errors.Is(err, errNoImageAccount) {
		t.Fatalf("cooldown ignored: %v", err)
	}
	if err := store.UpdateAccountByID(a.ID, func(rows []Account) []Account {
		rows[0].ImageCooldownUntil = now.Add(-time.Second).UnixMilli()
		return rows
	}); err != nil {
		t.Fatal(err)
	}
	a, err = acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.finishImageAccount(a.imageLeaseID, &a); err != nil {
		t.Fatal(err)
	}
	row = store.LoadAccounts()[0]
	if row.ImageTimeoutCount != 0 || row.ImageCooldownUntil != 0 || row.Quota != 3 || row.ImageUploadCooldownUntil == 0 {
		t.Fatal("success should only clear timeout cooldown")
	}
	if isImageUploadLimited(&upstreamStatusError{StatusCode: 429, Path: "/backend-api/f/conversation"}) || isImageUploadLimited(errImageStoragePUT) {
		t.Fatal("unrelated errors marked as upload limits")
	}
}
