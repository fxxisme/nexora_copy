package app

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	http "github.com/bogdanfinn/fhttp"
)

const quotaReplyFixture = "你的套餐目前额度不足，暂时无法创建图像，不过 明天 18:04 后 会有更多额度可用。"

func TestQuotaResetClockUsesConversationZone(t *testing.T) {
	zone := time.FixedZone("UTC+8", 8*60*60)
	now := time.Date(2026, 12, 31, 0, 12, 19, 0, zone)
	for _, tc := range []struct {
		err  error
		want string
	}{
		{errors.New(quotaReplyFixture), "2027-01-01T10:04:00Z"},
		{errors.New("今天 08：05 后"), "2026-12-31T00:05:00Z"},
		{errors.New("tomorrow at 6:04 PM"), "2027-01-01T10:04:00Z"},
		{errors.New("今天 00:10 后"), "2026-12-30T16:17:19Z"},
		{errors.New("明日 24:60"), "2026-12-30T16:17:19Z"},
		{&upstreamStatusError{StatusCode: 429, Body: quotaReplyFixture, RetryAfter: 20 * time.Second}, "2026-12-30T16:12:39Z"},
	} {
		got := now.Add(rateLimitRestoreDelayAt(tc.err, now, zone)).UTC().Format(time.RFC3339)
		if got != tc.want {
			t.Errorf("%v reset = %s, want %s", tc.err, got, tc.want)
		}
	}
}

func TestQuotaRejectionOnlyClearsExplicitImageLimit(t *testing.T) {
	for _, tc := range []struct {
		body string
		want AccountStatusReason
	}{
		{`{"error":{"message":"too many requests"}}`, reasonRate},
		{`{"error":{"code":"usage_limit_reached","message":"usage limit reached"}}`, reasonRate},
		{`{"error":{"code":"rate_limit_exceeded","message":"图片生成额度已用完"}}`, reasonQuota},
	} {
		a := Account{Status: AccountActive, Quota: 5}
		applyAccountFailureState(&a, &upstreamStatusError{StatusCode: 429, Body: tc.body}, nowISO())
		if a.StatusReason != tc.want || (a.Quota == 0) != (tc.want == reasonQuota) || a.Fail != 1 {
			t.Errorf("body=%s reason=%s quota=%d failures=%d", tc.body, a.StatusReason, a.Quota, a.Fail)
		}
	}
}

func TestQuotaProbeReconcilesOnlyConfirmedCounts(t *testing.T) {
	reset := time.Now().UTC().Add(12 * time.Hour).Format(time.RFC3339)
	for _, tc := range []struct {
		name, body string
		remaining  int
	}{
		{"zero", fmt.Sprintf(`{"limits_progress":[{"feature_name":"image_gen","remaining":0,"reset_after":%q}]}`, reset), 0},
		{"no reset", `{"limits_progress":[{"feature_name":"image_gen","remaining":0}]}`, 0},
		{"positive", `{"limits_progress":[{"feature_name":"image_gen","remaining":3}]}`, 3},
		{"other feature", `{"limits_progress":[{"feature_name":"other","remaining":6}]}`, -1},
		{"bad remaining", `{"limits_progress":[{"feature_name":"image_gen","remaining":-1}]}`, -1},
		{"network failure", "", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := NewStore(t.TempDir())
			defer store.Close()
			prior, confirmed := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), 25
			a := Account{AccessToken: "fixture", Status: AccountActive, Quota: 5, Success: 20, Type: "free",
				QuotaCheckedAt: prior, QuotaConfirmedAt: prior, LastConfirmedQuota: &confirmed}
			if err := store.SaveAccounts([]Account{a}); err != nil {
				t.Fatal(err)
			}
			s := &Server{store: store, quotaProbes: make(chan quotaProbe, 1)}
			calls := 0
			s.accountLoginClientFactory = func(context.Context, Account) (*UpstreamClient, error) {
				return &UpstreamClient{client: upstreamDoerFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					if req.Method != "POST" || req.URL.Path != "/backend-api/conversation/init" {
						t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
					}
					if tc.body == "" {
						return nil, errors.New("private request details")
					}
					return upstreamTestResponse(200, tc.body), nil
				})}, nil
			}
			s.markAccountFailureFor(store.LoadAccounts()[0], errors.New(quotaReplyFixture), true, "")
			limited := store.LoadAccounts()[0]
			if limited.Quota != 0 || limited.StatusReason != reasonQuota || limited.QuotaConfirmedAt != prior ||
				!accountQuotaRefreshDue(limited, time.Now()) || len(s.quotaProbes) != 1 {
				t.Fatalf("rejection not queued correctly: quota=%d reason=%s", limited.Quota, limited.StatusReason)
			}
			outcome, err := s.checkQuotaProbe(t.Context(), <-s.quotaProbes)
			if (err != nil) != (tc.body == "") || (outcome == quotaUnknown) != (tc.remaining < 0 && tc.body != "") {
				t.Fatalf("unexpected probe outcome=%d err=%v", outcome, err)
			}
			got := store.LoadAccounts()[0]
			if got.Success != 20 || got.Fail != 1 || got.Type != "free" || got.Quota != max(0, tc.remaining) || got.LastConfirmedQuota == nil {
				t.Fatalf("quota=%d success=%d fail=%d type=%s", got.Quota, got.Success, got.Fail, got.Type)
			}
			if tc.remaining < 0 {
				if got.QuotaConfirmedAt != prior || *got.LastConfirmedQuota != confirmed || (got.RefreshFailures == 1) != (tc.body == "") ||
					got.ImageQuotaUnknown != (tc.body != "") || accountQuotaRefreshDue(got, time.Now()) {
					t.Fatal("unknown or failed probe changed confirmation, counted a false failure or skipped backoff")
				}
			} else if got.QuotaConfirmedAt == prior || *got.LastConfirmedQuota != tc.remaining || got.RefreshFailures != 0 {
				t.Fatal("missing upstream confirmation")
			}
			if got.Status != AccountLimited || got.StatusReason != reasonQuota || ptrString(got.RateLimitedAt) != ptrString(limited.RateLimitedAt) || ptrString(got.RateLimitResetAt) != ptrString(limited.RateLimitResetAt) || ptrString(got.RestoreAt) != ptrString(limited.RestoreAt) {
				t.Fatal("quota observation changed a live rejection deadline")
			}
			if err := s.probeImageQuota(t.Context(), got.ID); err != nil || calls != 1 {
				t.Fatalf("duplicate check calls=%d err=%v", calls, err)
			}
		})
	}
}

func TestQuotaProbeLegacyRecordAndConcurrentDisable(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	limited := nowISO()
	reset := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	a := Account{AccessToken: "fixture", Status: AccountLimited, StatusReason: reasonQuota, Quota: 5,
		RateLimitedAt: &limited, LastErrorAt: limited, RateLimitResetAt: &reset}
	if err := store.SaveAccounts([]Account{a}); err != nil {
		t.Fatal(err)
	}
	a = store.LoadAccounts()[0]
	if !accountQuotaRefreshDue(a, time.Now()) {
		t.Fatal("legacy positive balance skipped until reset")
	}
	s := &Server{store: store}
	s.accountLoginClientFactory = func(context.Context, Account) (*UpstreamClient, error) {
		return &UpstreamClient{client: upstreamDoerFunc(func(*http.Request) (*http.Response, error) {
			if err := store.UpdateAccountByID(a.ID, func(rows []Account) []Account {
				if rows[0].Quota != 0 {
					t.Error("legacy estimate still visible while checking")
				}
				rows[0].Status = AccountDisabled
				return rows
			}); err != nil {
				t.Fatal(err)
			}
			return upstreamTestResponse(200, `{"limits_progress":[{"feature_name":"image_gen","remaining":5}]}`), nil
		})}, nil
	}
	if _, err := s.refreshWatchedQuota(t.Context(), a, refreshScheduled); err == nil {
		t.Fatal("stale response was accepted")
	}
	if got := store.LoadAccounts()[0]; got.Status != AccountDisabled || got.Quota != 0 {
		t.Fatalf("stale probe overwrote status=%s quota=%d", got.Status, got.Quota)
	}
}

func TestMultipleImageQuotaReconciliation(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		candidates, remaining, want int
	}{
		{"single output", 1, 13, 14},
		{"two charged", 2, 13, 13},
		{"two pointers one charge", 2, 14, 14},
		{"upstream balance has not caught up", 2, 15, 14},
		{"exhausted", 2, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := NewStore(t.TempDir())
			defer store.Close()
			if err := store.SaveAccounts([]Account{{AccessToken: "fixture", Status: AccountActive, Quota: 15}}); err != nil {
				t.Fatal(err)
			}
			s := &Server{store: store, quotaProbes: make(chan quotaProbe, 1)}
			calls := 0
			s.accountLoginClientFactory = func(context.Context, Account) (*UpstreamClient, error) {
				return &UpstreamClient{client: upstreamDoerFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					if r.URL.Path != "/backend-api/conversation/init" {
						t.Fatalf("unexpected call %s", r.URL.Path)
					}
					return upstreamTestResponse(200, fmt.Sprintf(`{"limits_progress":[{"feature_name":"image_gen","remaining":%d}]}`, tc.remaining)), nil
				})}, nil
			}
			_, err := s.withImageAccount(t.Context(), "gpt-image-2", "", func(context.Context, *Account) ([]upstreamImageResult, error, bool) {
				return []upstreamImageResult{{Bytes: []byte("result"), candidateCount: tc.candidates}}, nil, false
			})
			a := store.LoadAccounts()[0]
			if err != nil || calls != 0 || a.Quota != 14 || a.ImageInflight != 0 || a.Success != 1 || (len(s.quotaProbes) == 1) != (tc.candidates > 1) {
				t.Fatalf("settlement: err=%v calls=%d quota=%d busy=%d queued=%d", err, calls, a.Quota, a.ImageInflight, len(s.quotaProbes))
			}
			if tc.candidates > 1 {
				probe := <-s.quotaProbes
				if err := s.runQuotaProbe(t.Context(), probe); err != nil || calls != 1 {
					t.Fatalf("quota probe: err=%v calls=%d", err, calls)
				}
				if tc.remaining <= 14 {
					if err := s.runQuotaProbe(t.Context(), probe); err != nil || calls != 1 {
						t.Fatalf("duplicate probe: err=%v calls=%d", err, calls)
					}
				}
			}
			a = store.LoadAccounts()[0]
			if a.Quota != tc.want || a.Success != 1 || a.Fail != 0 || a.Status != AccountActive {
				t.Fatalf("quota=%d status=%s success=%d fail=%d", a.Quota, a.Status, a.Success, a.Fail)
			}
		})
	}
}

func TestRepairRefreshesQuotaBeforeReturning(t *testing.T) {
	for _, remaining := range []int{0, 8} {
		t.Run(fmt.Sprint(remaining), func(t *testing.T) {
			email := "repaired@example.com"
			s := importSafetyServer(t, "sqlite", email)
			mockImportIdentityWithQuota(s, email, remaining)
			if err := s.store.SaveAccounts([]Account{{Email: &email, AccessToken: "fixture", Status: AccountActive, Quota: 0}}); err != nil {
				t.Fatal(err)
			}
			observed := s.store.LoadAccounts()[0]
			observed.Status = AccountAbnormal
			if err := s.finishAccountRepair(t.Context(), &accountRepairTarget{account: observed}); err != nil {
				t.Fatal(err)
			}
			got := s.store.LoadAccounts()[0]
			if got.Quota != remaining || got.QuotaConfirmedAt == "" || got.Status != AccountActive {
				t.Fatalf("quota=%d status=%s checked=%s", got.Quota, got.Status, got.QuotaConfirmedAt)
			}
		})
	}
}
