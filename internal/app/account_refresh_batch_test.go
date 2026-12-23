package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	http "github.com/bogdanfinn/fhttp"
)

func TestAccountRefreshBatchBoundsConcurrency(t *testing.T) {
	accounts := make([]Account, 20)
	for i := range accounts {
		accounts[i].AccessToken = fmt.Sprintf("token-%d", i)
	}
	var active, maximum atomic.Int32
	results := runAccountRefreshBatch(context.Background(), accounts, func(_ context.Context, _ Account) (quotaOutcome, error) {
		current := active.Add(1)
		for previous := maximum.Load(); current > previous && !maximum.CompareAndSwap(previous, current); previous = maximum.Load() {
		}
		time.Sleep(15 * time.Millisecond)
		active.Add(-1)
		return quotaConfirmed, nil
	}, nil)
	if maximum.Load() < 2 || maximum.Load() > 8 {
		t.Fatalf("maximum concurrent refreshes = %d, want 2..8", maximum.Load())
	}
	for i, result := range results {
		err := result.err
		if err != nil {
			t.Fatalf("account %d refresh: %v", i, err)
		}
	}
}

func TestAccountRefreshBatchHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	results := runAccountRefreshBatch(ctx, []Account{{AccessToken: "one"}}, func(context.Context, Account) (quotaOutcome, error) {
		t.Fatal("canceled batch sent an upstream request")
		return quotaConfirmed, nil
	}, nil)
	if len(results) != 1 || !errors.Is(results[0].err, context.Canceled) {
		t.Fatalf("canceled batch results = %v", results)
	}
}

func TestAccountRefreshBatchPreservesExistingTimeoutBudgets(t *testing.T) {
	email := "alias@icloud.com"
	accounts := []Account{{AccessToken: "icloud", Email: &email}, {AccessToken: "token-only"}}
	results := runAccountRefreshBatch(context.Background(), accounts, func(ctx context.Context, account Account) (quotaOutcome, error) {
		deadline, ok := ctx.Deadline()
		if !ok {
			return quotaNotChecked, errors.New("refresh context has no deadline")
		}
		remaining := time.Until(deadline)
		if account.AccessToken == "icloud" && remaining < 2*time.Minute {
			return quotaNotChecked, fmt.Errorf("iCloud account refresh only has %s", remaining)
		}
		if account.AccessToken == "token-only" && remaining > time.Minute {
			return quotaNotChecked, fmt.Errorf("token-only refresh has %s", remaining)
		}
		return quotaConfirmed, nil
	}, nil)
	for i, result := range results {
		err := result.err
		if err != nil {
			t.Fatalf("account %d: %v", i, err)
		}
	}
}

func TestAccountRefreshSlotSharedAndCancelable(t *testing.T) {
	s := &Server{accountPool: &accountPool{refreshSlots: make(chan struct{}, 1)}}
	release, err := s.acquireAccountRefreshSlot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.acquireAccountRefreshSlot(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting for occupied slot: %v", err)
	}
	release()
	releaseNext, err := s.acquireAccountRefreshSlot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	releaseNext()
}

func TestLimitedWatcherRefreshPreservesConcurrentChanges(t *testing.T) {
	store := NewStore(t.TempDir())
	limitedAt := "2026-10-16T00:00:00Z"
	observed := Account{AccessToken: "token", Type: "Plus", Status: "limited", Fail: 1, RateLimitedAt: &limitedAt}
	if err := store.SaveAccounts([]Account{observed}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	if err := store.UpdateAccounts(func(accounts []Account) []Account {
		accounts[0].Success = 3
		return accounts
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.applyAccountInfoRefresh(observed, Account{Status: "active", Quota: 4}); err == nil {
		t.Fatal("stale watcher result overwrote concurrent image usage")
	}
	observed = store.LoadAccounts()[0]
	if err := s.applyAccountInfoRefresh(observed, Account{Status: "active", Type: "free", Quota: 4}); err != nil {
		t.Fatal(err)
	}
	account := store.LoadAccounts()[0]
	if account.Status != "active" || account.Type != "free" || account.Quota != 4 || account.Success != 3 || account.RateLimitedAt != nil {
		t.Fatalf("confirmed quota refresh = %+v", account)
	}
	if err := store.UpdateAccounts(func(accounts []Account) []Account {
		accounts[0].Status = "limited"
		accounts[0].Fail = 2
		return accounts
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.applyAccountInfoRefresh(observed, Account{Status: "active", Quota: 7}); err == nil {
		t.Fatal("stale watcher result overwrote concurrent rate limit")
	}
	account = store.LoadAccounts()[0]
	if account.Status != "limited" || account.Fail != 2 || account.Quota != 4 {
		t.Fatalf("stale watcher result changed account = %+v", account)
	}
}

func TestAccountInfoRefreshDoesNotOverwriteNewerUsage(t *testing.T) {
	store := NewStore(t.TempDir())
	observed := Account{AccessToken: "token", Status: "active", Quota: 5}
	if err := store.SaveAccounts([]Account{observed}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	if err := store.UpdateAccounts(func(accounts []Account) []Account {
		accounts[0].Fail++
		accounts[0].Status = "limited"
		accounts[0].Quota = 0
		return accounts
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.applyAccountInfoRefresh(observed, Account{Status: "active", Quota: 5}); err == nil {
		t.Fatal("stale account refresh unexpectedly succeeded")
	}
	account := store.LoadAccounts()[0]
	if account.Status != "limited" || account.Quota != 0 || account.Fail != 1 {
		t.Fatalf("stale refresh changed newer account state = %+v", account)
	}
}

func TestAccountRefreshAuthFailureRequiresSameCredentials(t *testing.T) {
	store := NewStore(t.TempDir())
	refresh := "old-refresh"
	observed := Account{AccessToken: "access-token", RefreshToken: &refresh, Status: "active", Quota: 5}
	if err := store.SaveAccounts([]Account{observed}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	if err := store.UpdateAccounts(func(accounts []Account) []Account {
		next := "new-refresh"
		accounts[0].RefreshToken = &next
		return accounts
	}); err != nil {
		t.Fatal(err)
	}
	s.markAccountRefreshAuthFailure(observed, errors.New("GET /backend-api/me failed: status=401"))
	account := store.LoadAccounts()[0]
	if account.Status != "active" || account.Fail != 0 || account.Quota != 5 {
		t.Fatalf("stale 401 invalidated refreshed account: %+v", account)
	}
}

func TestUnknownQuotaDoesNotReleaseLimitedAccount(t *testing.T) {
	limitedAt := "2026-10-16T00:00:00Z"
	account := Account{AccessToken: "token", Type: "Plus", Status: "limited", RateLimitedAt: &limitedAt}
	mergeRefreshedAccount(&account, Account{Status: "active", ImageQuotaUnknown: true})
	if account.Status != "limited" || account.Type != "Plus" || account.RateLimitedAt == nil {
		t.Fatalf("unknown quota refresh changed limited state = %+v", account)
	}
}

func TestGetUserInfoRequiresAllAccountChecks(t *testing.T) {
	client := &UpstreamClient{token: "token", client: upstreamDoerFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/backend-api/me":
			return upstreamTestResponse(200, `{"email":"user@example.com"}`), nil
		case "/backend-api/conversation/init":
			return upstreamTestResponse(503, "unavailable"), nil
		case "/backend-api/accounts/check/v4-2023-04-27":
			return upstreamTestResponse(200, `{"accounts":{"default":{"account":{"plan_type":"plus"}}}}`), nil
		default:
			t.Fatalf("unexpected account info path %s", req.URL.Path)
			return nil, nil
		}
	})}
	if _, err := client.GetUserInfo(context.Background()); err == nil || !strings.Contains(err.Error(), "conversation/init") {
		t.Fatalf("missing quota request should fail refresh: %v", err)
	}
}

func TestGetUserInfoPrefersAuthenticationFailure(t *testing.T) {
	client := &UpstreamClient{token: "token", client: upstreamDoerFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/backend-api/me":
			return upstreamTestResponse(200, `{"email":"user@example.com"}`), nil
		case "/backend-api/conversation/init":
			return upstreamTestResponse(503, "unavailable"), nil
		case "/backend-api/accounts/check/v4-2023-04-27":
			return upstreamTestResponse(401, `{"error":"unauthorized"}`), nil
		default:
			t.Fatalf("unexpected account info path %s", req.URL.Path)
			return nil, nil
		}
	})}
	if _, err := client.GetUserInfo(context.Background()); !isInvalidTokenErrorText(err) {
		t.Fatalf("authentication failure should take precedence: %v", err)
	}
}

func TestGetUserInfoKeepsUnknownQuotaWhenChecksSucceed(t *testing.T) {
	client := &UpstreamClient{token: "token", client: upstreamDoerFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/backend-api/me":
			return upstreamTestResponse(200, `{"email":"user@example.com"}`), nil
		case "/backend-api/conversation/init":
			return upstreamTestResponse(200, `{"limits_progress":[]}`), nil
		case "/backend-api/accounts/check/v4-2023-04-27":
			return upstreamTestResponse(200, `{"accounts":{"default":{"account":{}}}}`), nil
		default:
			t.Fatalf("unexpected account info path %s", req.URL.Path)
			return nil, nil
		}
	})}
	info, err := client.GetUserInfo(context.Background())
	if err != nil || info.Type != "" || !info.ImageQuotaUnknown {
		t.Fatalf("account info type=%q unknown=%t err=%v", info.Type, info.ImageQuotaUnknown, err)
	}
}

func TestGetUserInfoRejectsMalformedRemaining(t *testing.T) {
	for _, tc := range []struct {
		field   string
		status  AccountStatus
		unknown bool
	}{
		{"", "active", true}, {`,"remaining":null`, "active", true}, {`,"remaining":"0"`, "active", true}, {`,"remaining":-1`, "active", true}, {`,"remaining":0.5`, "active", true}, {`,"remaining":0`, "active", false}, {`,"remaining":4`, "active", false},
	} {
		client := &UpstreamClient{token: "fixture", client: upstreamDoerFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/backend-api/conversation/init" {
				return upstreamTestResponse(200, `{"limits_progress":[{"feature_name":"image_gen"`+tc.field+`}]}`), nil
			}
			return upstreamTestResponse(200, `{}`), nil
		})}
		info, err := client.GetUserInfo(context.Background())
		if err != nil || info.ImageQuotaUnknown != tc.unknown || info.Status != tc.status {
			t.Fatalf("field %q: unknown=%t status=%s err=%v", tc.field, info.ImageQuotaUnknown, info.Status, err)
		}
	}
}

func TestParseAccountTrial(t *testing.T) {
	tests := []struct {
		name, payload, state, promoID, label string
	}{
		{"free trial", `{"account":{"plan_type":"free"},"entitlement":{"subscription_plan":"chatgptfreeplan"},"eligible_promo_campaigns":{"plus":{"id":"plus-1-month-free"}}}`, "eligible", "plus-1-month-free", "一个月免费"},
		{"discount", `{"account":{"plan_type":"free"},"eligible_promo_campaigns":{"plus":{"id":"half-off","metadata":{"discount":{"percentage":50},"duration":{"num_periods":2}}}}}`, "discount", "half-off", "2个月5折"},
		{"subscribed", `{"account":{"plan_type":"plus"},"eligible_promo_campaigns":{"plus":{"id":"plus-1-month-free"}}}`, "subscribed", "", "已订阅"},
		{"no campaign", `{"account":{"plan_type":"free"}}`, "not-eligible", "", "无优惠"},
		{"team only", `{"account":{"plan_type":"free"},"eligible_promo_campaigns":{"team":{"id":"team-1-month-free"}}}`, "eligible", "team-1-month-free", "Team 一个月免费"},
		{"business discount", `{"account":{"plan_type":"free"},"eligible_promo_campaigns":{"business":{"id":"half","metadata":{"discount":{"percentage":50},"duration":{"num_periods":2}}}}}`, "discount", "half", "Team 2个月5折"},
		{"both products", `{"account":{"plan_type":"free"},"eligible_promo_campaigns":{"plus":{"id":"coupon"},"team":{"id":"team-1-month-free"}}}`, "eligible", "team-1-month-free", "Plus 优惠券 · Team 一个月免费"},
		{"missing account", `{"eligible_promo_campaigns":{}}`, "unknown", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var entry map[string]any
			if err := json.Unmarshal([]byte(tt.payload), &entry); err != nil {
				t.Fatal(err)
			}
			state, promoID, label := parseAccountTrial(entry)
			if state != tt.state || promoID != tt.promoID || label != tt.label {
				t.Fatalf("got (%q, %q, %q), want (%q, %q, %q)", state, promoID, label, tt.state, tt.promoID, tt.label)
			}
		})
	}
}

func TestGetUserInfoTreatsTrialProbeFailureAsUnknown(t *testing.T) {
	client := &UpstreamClient{token: "token", client: upstreamDoerFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/backend-api/me":
			return upstreamTestResponse(200, `{"email":"user@example.com"}`), nil
		case "/backend-api/conversation/init":
			return upstreamTestResponse(200, `{"limits_progress":[]}`), nil
		case "/backend-api/accounts/check/v4-2023-04-27":
			return upstreamTestResponse(503, "unavailable"), nil
		default:
			t.Fatalf("unexpected account info path %s", req.URL.Path)
			return nil, nil
		}
	})}
	info, err := client.GetUserInfo(context.Background())
	if err != nil || info.TrialState != "unknown" || info.TrialCheckedAt == "" {
		t.Fatalf("trial probe failure: state=%q checked=%q err=%v", info.TrialState, info.TrialCheckedAt, err)
	}
}

func TestGetUserInfoUsesStoredAccountForTrial(t *testing.T) {
	client := &UpstreamClient{accountID: "account-123", token: codexWorkspaceTestToken("other", "free"), client: upstreamDoerFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/backend-api/me":
			return upstreamTestResponse(200, `{"email":"user@example.com"}`), nil
		case "/backend-api/conversation/init":
			return upstreamTestResponse(200, `{"limits_progress":[]}`), nil
		case "/backend-api/accounts/check/v4-2023-04-27":
			if req.Header.Get("ChatGPT-Account-Id") != "account-123" {
				t.Fatalf("account header = %q", req.Header.Get("ChatGPT-Account-Id"))
			}
			return upstreamTestResponse(200, `{"accounts":{"default":{"account":{"plan_type":"free"}},"account-123":{"account":{"plan_type":"free"},"eligible_promo_campaigns":{"plus":{"id":"plus-1-month-free"}}}}}}`), nil
		default:
			t.Fatalf("unexpected account info path %s", req.URL.Path)
			return nil, nil
		}
	})}
	info, err := client.GetUserInfo(context.Background())
	if err != nil || info.TrialState != "eligible" || info.TrialPromoLabel != "一个月免费" {
		t.Fatalf("stored account trial: state=%q label=%q err=%v", info.TrialState, info.TrialPromoLabel, err)
	}
}

func TestChineseImageQuotaFailureSetsRestoreTime(t *testing.T) {
	err := errors.New("你已达到 Free 套餐的图像生成请求上限。上限将在 12小时 后重置")
	if !isRateLimitErrorText(err) || rateLimitRestoreDelay(err) != 12*time.Hour {
		t.Fatalf("quota error classification=%t delay=%s", isRateLimitErrorText(err), rateLimitRestoreDelay(err))
	}
}

func TestRefreshAccountInfoMarksAuthFailureAsAbnormal(t *testing.T) {
	store := NewStore(t.TempDir())
	account := Account{AccessToken: "token-401", Status: AccountActive, Quota: 5}
	if err := store.SaveAccounts([]Account{account}); err != nil {
		t.Fatal(err)
	}
	account = store.LoadAccounts()[0]
	s := &Server{store: store}
	err := errors.New("GET /backend-api/me failed: status=401 body=unauthorized")
	s.markAccountRefreshAuthFailure(account, err)
	updated := store.LoadAccounts()[0]
	if updated.Status != AccountAbnormal || updated.Quota != 0 || updated.Fail != 1 {
		t.Fatalf("account status = %q quota = %d fail = %d, want abnormal 0 1", updated.Status, updated.Quota, updated.Fail)
	}
}

func TestRefreshAccountInfoMarksRateLimit(t *testing.T) {
	store := NewStore(t.TempDir())
	account := Account{AccessToken: "token-429", Status: AccountActive, Quota: 5}
	if err := store.SaveAccounts([]Account{account}); err != nil {
		t.Fatal(err)
	}
	account = store.LoadAccounts()[0]
	s := &Server{store: store}
	err := errors.New("GET /backend-api/me failed: status=429 body=too many requests")
	s.recordRefreshFailure(account, err, true)
	updated := store.LoadAccounts()[0]
	if updated.Status != AccountLimited || updated.StatusReason != reasonRate || updated.RateLimitResetAt == nil {
		t.Fatalf("account status = %q restoreAt = %v, want 限流", updated.Status, updated.RestoreAt)
	}
}
