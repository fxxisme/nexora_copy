package app

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	http "github.com/bogdanfinn/fhttp"
)

func TestAccountQuotaRefreshDue(t *testing.T) {
	now := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	fresh := now.Add(-time.Hour).Format(time.RFC3339)
	past := now.Add(-time.Minute).Format(time.RFC3339)
	future := now.Add(time.Hour).Format(time.RFC3339)
	for _, tc := range []struct {
		name string
		a    Account
		due  bool
	}{
		{"normal zero", Account{Status: "active", QuotaCheckedAt: fresh}, true},
		{"limited", Account{Status: "limited", RateLimitResetAt: &future, QuotaCheckedAt: fresh}, false},
		{"reset reached with quota remaining", Account{Status: "active", Quota: 2, RateLimitResetAt: &past, QuotaCheckedAt: fresh}, true},
		{"restore reached", Account{Status: "active", Quota: 2, RestoreAt: &past, QuotaCheckedAt: fresh}, true},
		{"legacy baseline", Account{Status: "active", Quota: 2}, true},
		{"fresh healthy", Account{Status: "active", Quota: 2, RateLimitResetAt: &future, QuotaCheckedAt: fresh}, false},
		{"first unknown retry", Account{Status: "active", ImageQuotaUnknown: true, QuotaCheckedAt: fresh}, true},
		{"persistent unknown still checked", Account{Status: "active", ImageQuotaUnknown: true, QuotaUnknownChecks: 6, QuotaCheckedAt: fresh}, true},
		{"repeated failure in backoff", Account{Status: "active", LastRefreshError: "请求超时", LastRefreshAt: fresh, RefreshFailures: 7}, false},
		{"pending import", Account{Status: "active", ImportPendingStatus: "active"}, false},
		{"abnormal", Account{Status: "abnormal"}, false},
		{"banned", Account{Status: "banned"}, false},
		{"disabled", Account{Status: "disabled"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.a.AccessToken = "token"
			if got := accountQuotaRefreshDue(tc.a, now); got != tc.due {
				t.Fatalf("due = %v, want %v", got, tc.due)
			}
			tc.a.AccessToken = ""
			if accountQuotaRefreshDue(tc.a, now) {
				t.Fatal("account without credentials selected")
			}
		})
	}
}

func TestQuotaWatcherRestoresExhaustedAccountsOnStartup(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	old := time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339)
	fresh := nowISO()
	accounts := []Account{
		{AccessToken: "local-zero", Status: "active", QuotaCheckedAt: old},
		{AccessToken: "upstream-zero", Status: "limited", RateLimitResetAt: &old},
		{AccessToken: "fresh", Status: "active", Quota: 2, QuotaCheckedAt: fresh},
		{AccessToken: "disabled", Status: "disabled"},
		{AccessToken: "failed", Status: "active", QuotaCheckedAt: old},
	}
	if err := store.SaveAccounts(accounts); err != nil {
		t.Fatal(err)
	}
	cfg := Config{ImageAccountConcurrency: 1}
	s := &Server{store: store, accountPool: newAccountPool(&cfg)}
	s.setAccountQuotaRefreshInterval(60)
	accounts = store.LoadAccounts()
	if token, err := s.pickAccountExcluding("gpt-image-2", "", map[string]bool{accountImageKey(accounts[2]): true}); err == nil {
		t.Fatalf("exhausted accounts unexpectedly selectable before refresh: %v", token)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	seen := map[string]bool{}
	done := make(chan struct{})
	go func() {
		s.runAccountQuotaWatcher(ctx, accounts, func(ctx context.Context, a Account, _ refreshMode) (quotaOutcome, error) {
			mu.Lock()
			seen[a.AccessToken] = true
			if len(seen) == 3 {
				defer cancel()
			}
			mu.Unlock()
			if a.AccessToken == "failed" {
				return quotaNotChecked, errors.New("temporary network failure")
			}
			client := &UpstreamClient{token: a.AccessToken, client: upstreamDoerFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/backend-api/me":
					return upstreamTestResponse(200, `{}`), nil
				case "/backend-api/conversation/init":
					return upstreamTestResponse(200, `{"limits_progress":[{"feature_name":"image_gen","remaining":3}]}`), nil
				case "/backend-api/accounts/check/v4-2023-04-27":
					return upstreamTestResponse(200, `{"accounts":{}}`), nil
				default:
					return nil, errors.New("unexpected upstream path")
				}
			})}
			// Keep the test's cancellation separate from the simulated upstream response.
			info, err := client.GetUserInfo(context.Background())
			if err != nil {
				return quotaNotChecked, err
			}
			return quotaConfirmed, s.applyAccountInfoRefresh(a, info)
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("startup waited for the hourly timer instead of refreshing immediately")
	}
	if len(seen) != 3 || !seen["local-zero"] || !seen["upstream-zero"] || seen["fresh"] || !seen["failed"] {
		t.Fatalf("selected accounts = %v", seen)
	}
	stored := store.LoadAccounts()
	for _, a := range stored[:2] {
		if a.Status != "active" || a.Quota != 3 || a.QuotaCheckedAt == "" {
			t.Fatalf("recovered account = %+v", a)
		}
	}
	if stored[4].Quota != 0 || stored[4].Status != "active" {
		t.Fatalf("network failure changed quota/status: %+v", stored[4])
	}
	if token, err := s.pickAccountExcluding("gpt-image-2", "", map[string]bool{accountImageKey(accounts[2]): true}); err != nil || token.AccessToken != "local-zero" {
		t.Fatalf("recovered account not selectable: %v, %v", token, err)
	}
}

func TestQuotaRefreshRejectsConcurrentStateChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Account)
	}{
		{"quota", func(a *Account) { a.Quota = 2 }},
		{"usage", func(a *Account) { a.Success++ }},
		{"disabled", func(a *Account) { a.Status = "disabled" }},
		{"newer check", func(a *Account) { a.QuotaCheckedAt = nowISO() }},
		{"token rotated", func(a *Account) { a.AccessToken = "new-token" }},
		{"refresh token rotated", func(a *Account) { a.RefreshToken = quotaTestString("new-rt") }},
		{"new rate limit", func(a *Account) { a.RateLimitedAt = quotaTestString(nowISO()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := NewStore(t.TempDir())
			defer store.Close()
			observed := Account{AccessToken: "token", Status: "active", RefreshToken: quotaTestString("old-rt")}
			if err := store.SaveAccounts([]Account{observed}); err != nil {
				t.Fatal(err)
			}
			if err := store.UpdateAccounts(func(items []Account) []Account {
				tc.change(&items[0])
				return items
			}); err != nil {
				t.Fatal(err)
			}
			s := &Server{store: store}
			if err := s.applyAccountInfoRefresh(observed, Account{Status: "active", Quota: 9}); err == nil {
				t.Fatal("stale refresh succeeded")
			}
			if a := store.LoadAccounts()[0]; a.Quota == 9 {
				t.Fatal("stale quota overwrote current account")
			}
		})
	}
}

func quotaTestString(value string) *string { return &value }

func TestQuotaRefreshReplacesOldResetAndPersistsCheckTime(t *testing.T) {
	old := "2026-11-04T00:00:00Z"
	next := "2026-11-06T00:00:00Z"
	for _, status := range []AccountStatus{AccountActive, AccountLimited} {
		a := Account{Status: status, RestoreAt: &old, RateLimitResetAt: &old}
		mergeRefreshedAccount(&a, Account{Status: "active", Quota: 3, RestoreAt: &next, RateLimitResetAt: &next, QuotaCheckedAt: nowISO()})
		if a.Status != "active" || ptrString(a.RestoreAt) != next || ptrString(a.RateLimitResetAt) != next || a.QuotaCheckedAt == "" {
			t.Fatalf("new quota window not retained: %+v", a)
		}
		mergeRefreshedAccount(&a, Account{Status: "active", ImageQuotaUnknown: true, QuotaCheckedAt: nowISO()})
		if ptrString(a.RestoreAt) != next || ptrString(a.RateLimitResetAt) != next || !a.ImageQuotaUnknown || a.LastConfirmedQuota == nil || *a.LastConfirmedQuota != 3 || a.Quota != 3 {
			t.Fatalf("last confirmed quota or window lost: %+v", a)
		}
	}
}

func TestQuotaWatcherIntervalChangesWhileWaiting(t *testing.T) {
	s := &Server{quotaRefreshChanged: make(chan struct{}, 1)}
	s.setAccountQuotaRefreshInterval(0)
	if got := time.Duration(s.quotaRefreshInterval.Load()); got != 5*time.Minute {
		t.Fatalf("default interval = %s", got)
	}
	<-s.quotaRefreshChanged
	s.quotaRefreshInterval.Store(int64(time.Hour))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		s.waitForAccountQuotaRefresh(ctx, time.Now())
		close(done)
	}()
	s.quotaRefreshInterval.Store(int64(5 * time.Millisecond))
	s.quotaRefreshChanged <- struct{}{}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("interval change did not reschedule the pending timer")
	}
}

func TestQuotaWatcherSeparatesProfileRefresh(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	email, slug := "test@example.com", "original"
	a := Account{AccessToken: "fixture", Email: &email, Type: "plus", TrialState: "eligible", TrialCheckedAt: "prior", DefaultModelSlug: &slug, Quota: 2, Success: 4, Fail: 1, QuotaCheckedAt: "prior", LastRefreshAt: "prior"}
	if err := store.SaveAccounts([]Account{a}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	calls := map[string]int{}
	s.accountLoginClientFactory = func(ctx context.Context, a Account) (*UpstreamClient, error) {
		return &UpstreamClient{token: a.AccessToken, client: upstreamDoerFunc(func(req *http.Request) (*http.Response, error) {
			calls[req.URL.Path]++
			switch req.URL.Path {
			case "/backend-api/conversation/init":
				return upstreamTestResponse(200, `{"default_model_slug":"new-model","limits_progress":[{"feature_name":"image_gen","remaining":5}]}`), nil
			case "/backend-api/me":
				return upstreamTestResponse(200, `{"email":"test@example.com","id":"user"}`), nil
			case "/backend-api/accounts/check/v4-2023-04-27":
				return upstreamTestResponse(200, `{"accounts":{"default":{"account":{"plan_type":"team"}}}}`), nil
			default:
				return nil, errors.New("unexpected upstream call")
			}
		})}, nil
	}
	rows, err := readAccountColumns(store.db, quotaWatchCodec, "ORDER BY id")
	if err != nil || len(rows) != 1 {
		t.Fatal(err)
	}
	if _, err := s.refreshWatchedQuota(t.Context(), rows[0], refreshScheduled); err != nil {
		t.Fatal(err)
	}
	got := store.LoadAccounts()[0]
	if len(calls) != 1 || calls["/backend-api/conversation/init"] != 1 || got.Quota != 5 || got.QuotaConfirmedAt == "" || got.Type != "plus" || got.TrialCheckedAt != "prior" || got.TrialState != "eligible" || ptrString(got.DefaultModelSlug) != slug || got.UserID != nil {
		t.Fatal("scheduled quota check changed profile or requested extra endpoints", calls)
	}
	if err := s.refreshAccountInfo(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	got = store.LoadAccounts()[0]
	if len(calls) != 3 || calls["/backend-api/conversation/init"] != 2 || got.Type != "Team" || ptrString(got.UserID) != "user" || ptrString(got.DefaultModelSlug) != "new-model" || got.TrialCheckedAt == "prior" {
		t.Fatal("manual refresh skipped full profile", calls)
	}
}

func TestQuotaWatcherRefreshesOAuthIndependentlyOfQuotaAge(t *testing.T) {
	for _, test := range []struct {
		name      string
		oauthAge  time.Duration
		lifetime  time.Duration
		wantOAuth bool
	}{
		{"keepalive", 72 * time.Hour, 7 * 24 * time.Hour, true},
		{"expiring access token", time.Hour, 24 * time.Hour, true},
		{"fresh credentials", time.Hour, 7 * 24 * time.Hour, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := NewStore(t.TempDir())
			defer store.Close()
			now := time.Now()
			oldToken := testAccessToken(t, now.Add(test.lifetime).Unix())
			newToken := testAccessToken(t, now.Add(10*24*time.Hour).Unix())
			oldOAuthAt := now.Add(-test.oauthAge).UTC().Format(time.RFC3339Nano)
			if err := store.SaveAccounts([]Account{{
				AccessToken: oldToken, RefreshToken: quotaTestString("old-rt"),
				Status: AccountActive, Quota: 2, LastOAuthRefreshAt: oldOAuthAt,
				LastRefreshAt: nowISO(), QuotaCheckedAt: nowISO(),
			}}); err != nil {
				t.Fatal(err)
			}
			s := &Server{store: store}
			oauth, quota := 0, 0
			s.accountLoginClientFactory = func(_ context.Context, a Account) (*UpstreamClient, error) {
				return &UpstreamClient{token: a.AccessToken, client: upstreamDoerFunc(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/oauth/token":
						oauth++
						return upstreamTestResponse(200, `{"access_token":"`+newToken+`","refresh_token":"new-rt"}`), nil
					case "/backend-api/conversation/init":
						quota++
						wantToken := oldToken
						if test.wantOAuth {
							wantToken = newToken
						}
						if a.AccessToken != wantToken {
							t.Fatal("quota request used the wrong credential")
						}
						return upstreamTestResponse(200, `{"limits_progress":[{"feature_name":"image_gen","remaining":5}]}`), nil
					}
					return nil, errors.New("unexpected upstream request")
				})}, nil
			}
			for range 2 {
				rows, err := readAccountColumns(store.db, quotaWatchCodec, "ORDER BY id")
				if err != nil || len(rows) != 1 {
					t.Fatal("could not read account", err)
				}
				if _, err := s.refreshWatchedQuota(t.Context(), rows[0], refreshScheduled); err != nil {
					t.Fatal(err)
				}
			}
			got := store.LoadAccounts()[0]
			if quota != 0 || (oauth == 1) != test.wantOAuth || oauth > 1 || got.Quota != 2 {
				t.Fatalf("oauth=%d quota=%d remaining=%d", oauth, quota, got.Quota)
			}
			if test.wantOAuth && (got.LastOAuthRefreshAt == oldOAuthAt || ptrString(got.RefreshToken) != "new-rt") {
				t.Fatal("OAuth rotation time or refresh token was not saved")
			}
		})
	}
}

func TestQuotaWatcherExpiryAfterSQLRoundTrip(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	expiry := now.Add(12 * time.Hour)
	store := NewStore(t.TempDir())
	defer store.Close()
	values := []any{expiry.Unix(), expiry.UnixMilli(), strconv.FormatInt(expiry.Unix(), 10),
		strconv.FormatInt(expiry.UnixMilli(), 10), expiry.Format(time.RFC3339)}
	var accounts []Account
	for i, v := range values {
		accounts = append(accounts, Account{
			AccessToken: "opaque-" + strconv.Itoa(i), RefreshToken: quotaTestString("fixture"),
			LastOAuthRefreshAt: now.Add(-36 * time.Hour).Format(time.RFC3339), ExpiresAt: v,
		})
	}
	if err := store.SaveAccounts(accounts); err != nil {
		t.Fatal(err)
	}
	rows, err := readAccountColumns(store.db, quotaWatchCodec, "ORDER BY id")
	if err != nil || len(rows) != len(values) {
		t.Fatalf("read expiry fixtures: count=%d err=%v", len(rows), err)
	}
	for _, a := range rows {
		if accountOAuthMaintenanceDue(a, expiry.Add(-24*time.Hour-time.Second)) ||
			!accountOAuthMaintenanceDue(a, expiry.Add(-24*time.Hour)) || !accountOAuthMaintenanceDue(a, now) {
			t.Errorf("24h renewal window incorrect for %T %v", a.ExpiresAt, a.ExpiresAt)
		}
	}
}

func TestQuotaWatcherShortLivedAccessToken(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name   string
		token  string
		expiry any
	}{
		{"JWT", testAccessToken(t, now.Add(12*time.Hour).Unix()), nil},
		{"opaque", "fixture", float64(now.Add(12 * time.Hour).UnixMilli())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := Account{Status: AccountActive, AccessToken: tc.token, RefreshToken: quotaTestString("fixture"),
				ExpiresAt: tc.expiry, LastOAuthRefreshAt: now.Format(time.RFC3339)}
			if accountOAuthMaintenanceDue(a, now.Add(5*time.Minute)) || accountOAuthMaintenanceDue(a, now.Add(9*time.Hour)) {
				t.Fatal("recently issued short-lived credential would rotate again")
			}
			if !accountOAuthMaintenanceDue(a, now.Add(10*time.Hour)) || !accountOAuthMaintenanceDue(a, now.Add(12*time.Hour)) {
				t.Fatal("short-lived credential did not refresh near expiry")
			}
		})
	}
}
