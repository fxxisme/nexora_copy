package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestLastImageQuotaImmediatelyLimitsAccount(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	s := &Server{store: store}
	reset := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	if err := store.SaveAccounts([]Account{
		{AccessToken: "final", Status: AccountActive, Quota: 1, RestoreAt: &reset},
		{AccessToken: "unknown", Status: AccountActive, Quota: 1, ImageQuotaUnknown: true},
	}); err != nil {
		t.Fatal(err)
	}
	original := store.LoadAccounts()
	s.markAccountSuccessFor(original[0], true)
	s.markAccountSuccessFor(original[0], false)
	s.markAccountSuccessFor(original[1], true)
	rows := store.LoadAccounts()
	if a := rows[0]; a.Status != AccountLimited || a.StatusReason != reasonQuota || a.Quota != 0 ||
		a.Success != 2 || a.Fail != 0 || a.LastError != "" || a.RateLimitedAt == nil || ptrString(a.RateLimitResetAt) != reset {
		t.Fatalf("last image: status=%s reason=%s quota=%d success=%d", a.Status, a.StatusReason, a.Quota, a.Success)
	}
	if a := rows[1]; a.Status != AccountActive || !a.ImageQuotaUnknown || a.Quota != 1 {
		t.Fatal("an unknown quota was treated as an authoritative count")
	}
	page, err := store.accountPage(t.Context(), accountPageQuery{Status: "limited", Compact: true})
	if err != nil || page["total"] != 1 || page["items"].([]Account)[0].StatusReason != reasonQuota ||
		page["summary"].(map[string]int)["limited"] != 1 || page["summary"].(map[string]int)["active"] != 1 {
		t.Fatal("list and overview disagree about the exhausted account", err)
	}
	if err := s.applyAccountInfoRefresh(rows[0], Account{Status: AccountActive, Quota: 3, QuotaCheckedAt: nowISO()}); err != nil {
		t.Fatal(err)
	}
	if a := store.LoadAccounts()[0]; a.Status != AccountActive || a.StatusReason != "" || a.RateLimitedAt != nil || a.Quota != 3 {
		t.Fatal("confirmed positive quota did not clear the limit")
	}
}

func TestInvalidRefreshTokenState(t *testing.T) {
	account := Account{Status: "active", Quota: 3}
	err := errors.New(`GET /backend-api/me failed: status=401 body={"error":{"code":"unauthorized_unknown"}}`)
	if !isInvalidTokenErrorText(err) {
		t.Fatal("401 account refresh must be classified as an invalid token")
	}
	applyAccountFailureState(&account, err, "2026-10-15T00:00:00Z")
	if account.Status != "abnormal" || account.Quota != 0 || account.Fail != 1 {
		t.Fatalf("invalid token state: %+v", account)
	}

	if isInvalidTokenErrorText(errors.New("proxyconnect tcp: connection refused")) {
		t.Fatal("proxy failure must not invalidate an account")
	}

	oauthErr := &oauthRefreshError{StatusCode: 400, Code: "invalid_grant", Terminal: true}
	if !isInvalidTokenErrorText(oauthErr) {
		t.Fatal("terminal oauth refresh error must be classified as an invalid token")
	}

	account2 := Account{Status: AccountActive, Quota: 5}
	applyAccountFailureState(&account2, oauthErr, "2026-10-15T00:00:00Z")
	if account2.Status != AccountAbnormal || account2.Quota != 0 || account2.Fail != 1 {
		t.Fatalf("oauth terminal failure state: %+v", account2)
	}

	disabledAccount := Account{Status: AccountDisabled, Quota: 5}
	applyAccountFailureState(&disabledAccount, oauthErr, "2026-10-15T00:00:00Z")
	if disabledAccount.Status != AccountDisabled || disabledAccount.Quota != 5 || disabledAccount.Fail != 0 {
		t.Fatalf("disabled account should stay disabled: %+v", disabledAccount)
	}

	rateLimitErr := errors.New("POST /backend-api/conversation failed: status=429 body=too many requests")
	account3 := Account{Status: AccountActive, Quota: 5}
	applyAccountFailureState(&account3, rateLimitErr, "2026-10-15T00:00:00Z")
	if account3.Status != AccountLimited || account3.RestoreAt == nil {
		t.Fatalf("rate limit failure state: %+v", account3)
	}
}

func TestStructuredAccountErrorPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want AccountStatusReason
	}{
		{"explicit ban", &upstreamStatusError{StatusCode: 401, Body: `{"error": {"code": "account_deactivated"}}`}, reasonDeactivated},
		{"ordinary 403", &upstreamStatusError{StatusCode: 403, Body: `{"error":{"message":"prior code=account_deactivated"}}`}, ""},
		{"identity", &upstreamStatusError{StatusCode: 403, Body: `{"detail":{"code":"identity_verification_required"}}`}, reasonIdentity},
		{"invalidated", &upstreamStatusError{StatusCode: 403, Body: `{"error":"token_invalidated"}`}, reasonAuth},
		{"outage", &upstreamStatusError{StatusCode: 503, Body: `{"error":{"code":"account_deactivated","message":"HTTP 401"}}`}, ""},
		{"oauth client", &oauthRefreshError{StatusCode: 401, Code: "invalid_client"}, reasonOAuthClient},
		{"throttled", &oauthRefreshError{StatusCode: 429, Code: "invalid_client"}, reasonRate},
		{"mfa", &registerMFAHTTPError{Status: 403, Code: "account_deactivated"}, reasonDeactivated},
		{"registration", registerHTTPError("POST", "/test", 403, `{"error":{"code":"identity_verification"}}`), reasonIdentity},
		{"expired text", errors.New(`status_code=401`), reasonAuth},
		{"earlier ban", errors.New(`no_code；此前 Platform 接续失败: HTTP 403 code=account_deactivated`), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := fmt.Errorf("sensitive=fixture: %w", tc.err)
			if got := accountErrorReason(err); got != tc.want || strings.Contains(accountFailureReason(err), "fixture") {
				t.Fatalf("got %q, want %q; check redaction", got, tc.want)
			}
		})
	}
}

func TestStaleAccountResultsRespectNewRestrictionsAndTokens(t *testing.T) {
	for _, change := range []string{"disabled", "banned", "rotated"} {
		t.Run(change, func(t *testing.T) {
			store := NewStore(t.TempDir())
			defer store.Close()
			s := &Server{store: store, cfg: Config{AutoRemoveInvalidAccounts: true, AutoRemoveRateLimitedAccounts: true}}
			email := "state@example.com"
			if err := store.SaveAccounts([]Account{{Email: &email, AccessToken: "old", Status: AccountActive, Quota: 5}}); err != nil {
				t.Fatal(err)
			}
			observed := store.LoadAccounts()[0]
			if err := store.UpdateAccountByID(observed.ID, func(items []Account) []Account {
				if change == "rotated" {
					items[0].AccessToken = "new"
				} else {
					items[0].Status = AccountStatus(change)
				}
				return items
			}); err != nil {
				t.Fatal(err)
			}
			want := store.LoadAccounts()[0]
			for _, err := range []error{errors.New("status=429"), errors.New("status=401"), errors.New("code=account_deactivated")} {
				s.markAccountFailureFor(observed, err, true, "")
				s.recordRefreshFailure(observed, err, true)
				if err := s.recordObservedFailure(observed, err); err != nil {
					t.Fatal(err)
				}
			}
			s.markAccountSuccessFor(observed, true)
			if err := s.persistReLoginAccount(observed.AccessToken, observed); err == nil {
				t.Fatal("a stale repair succeeded")
			}
			got, found, err := store.AccountByID(observed.ID)
			if err != nil || !found || got.Status != want.Status || got.AccessToken != want.AccessToken ||
				got.Quota != 5 || got.Fail != 0 || got.Success != 0 || got.LastError != "" || got.LastRefreshError != "" {
				t.Fatalf("stale request changed account: found=%v status=%s err=%v", found, got.Status, err)
			}
		})
	}
}

func TestAccountDeactivatedIsBannedButOther403IsNot(t *testing.T) {
	account := Account{Status: "active", Quota: 5}
	err := errors.New(`POST /api/accounts/mfa/verify failed: status=403 code=account_deactivated type=invalid_request_error`)
	if !isAccountDeactivatedError(err) {
		t.Fatal("account_deactivated must be recognized")
	}
	applyAccountFailureState(&account, err, "2026-10-28T00:00:00Z")
	if account.Status != "banned" || account.Quota != 0 {
		t.Fatalf("deactivated account state: %+v", account)
	}
	applyAccountFailureState(&account, errors.New("status=401"), "2026-10-28T00:01:00Z")
	if account.Status != "banned" {
		t.Fatalf("later auth error changed banned state: %+v", account)
	}
	if isInvalidTokenErrorText(errors.New(`POST /api/accounts/mfa/verify failed: status=403 code=invalid_state`)) {
		t.Fatal("ordinary 403 must not mark the account deactivated")
	}
}

func TestIdentityVerificationPausesRepairWithoutBanning(t *testing.T) {
	account := Account{Status: "active", Quota: 5}
	err := errors.New("当前授权流程返回身份验证步骤（/verify-your-identity），账号标记为封号")
	if !isIdentityVerificationError(err) {
		t.Fatal("identity verification must be recognized")
	}
	applyAccountFailureState(&account, err, "2026-11-07T00:00:00Z")
	if account.Status != AccountAbnormal || account.StatusReason != reasonIdentity || account.Quota != 5 {
		t.Fatalf("identity verification state: %+v", account)
	}
	account.AccessToken = "test"
	if len(accountRepairTargets([]Account{account}, nil)) != 0 {
		t.Fatal("identity hold entered automatic repair")
	}
	applyAccountFailureState(&account, errors.New("HTTP 429"), nowISO())
	if account.Status != AccountAbnormal || account.StatusReason != reasonIdentity {
		t.Fatal("temporary throttling cleared the identity hold")
	}
	applyAccountFailureState(&account, errors.New("HTTP 403 code=account_deactivated"), nowISO())
	if account.Status != AccountBanned || account.StatusReason != reasonDeactivated {
		t.Fatal("explicit deactivation was ignored")
	}
}

func TestBannedAccountIsNotSelectedFromPool(t *testing.T) {
	cfg := Config{ImageAccountConcurrency: 1}
	accounts := []Account{
		{AccessToken: "banned", Status: "banned", Type: "plus", Quota: 10},
		{AccessToken: "healthy", Status: "active", Type: "plus", Quota: 10},
	}
	store := NewStore(t.TempDir())
	defer store.Close()
	if err := store.SaveAccounts(accounts); err != nil {
		t.Fatal(err)
	}
	a, err := store.acquireImageAccount(context.Background(), false, "", nil, 1, time.Minute)
	if err != nil || a.AccessToken != "healthy" {
		t.Fatalf("image account=%s err=%v", a.AccessToken, err)
	}
	store.releaseImageAccount(a)
	if token, err := newAccountPool(&cfg).pickTextToken(accounts, ""); err != nil || token != "healthy" {
		t.Fatalf("text pool selected %q, err=%v", token, err)
	}
}
