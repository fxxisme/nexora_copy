package app

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	http "github.com/bogdanfinn/fhttp"
)

func TestAccountRefreshNeverStartsInteractiveLogin(t *testing.T) {
	for _, tc := range []struct {
		name, credentials         string
		wantStatus                AccountStatus
		infoStatus, refreshStatus int
		refreshCode               string
		preflight, stale          bool
	}{
		{name: "expired password and 2FA", credentials: "password", infoStatus: 401, wantStatus: "abnormal"},
		{name: "expired mailbox credentials", credentials: "mailbox", infoStatus: 401, wantStatus: "abnormal"},
		{name: "revoked refresh token", credentials: "password", infoStatus: 401, refreshStatus: 400, wantStatus: "abnormal"},
		{name: "temporary renewal failure", credentials: "password", infoStatus: 401, refreshStatus: 503, wantStatus: "active"},
		{name: "renew after 401", credentials: "password", infoStatus: 401, refreshStatus: 200, wantStatus: "active"},
		{name: "renew before expiry", credentials: "password", infoStatus: 401, refreshStatus: 200, preflight: true, wantStatus: "active"},
		{name: "revoked preflight renewal", credentials: "password", infoStatus: 401, refreshStatus: 400, preflight: true, wantStatus: "abnormal"},
		{name: "temporary preflight renewal", credentials: "password", infoStatus: 401, refreshStatus: 503, preflight: true, wantStatus: "active"},
		{name: "client rejected after 401", infoStatus: 401, refreshStatus: 401, refreshCode: "invalid_client", wantStatus: "abnormal"},
		{name: "preflight client rejected and access invalid", infoStatus: 401, refreshStatus: 400, refreshCode: "invalid_client", preflight: true, wantStatus: "abnormal"},
		{name: "preflight client rejected but access valid", infoStatus: 200, refreshStatus: 401, refreshCode: "invalid_client", preflight: true, wantStatus: "active"},
		{name: "client error during throttling", infoStatus: 401, refreshStatus: 429, refreshCode: "invalid_client", wantStatus: "active"},
		{name: "client error during upstream outage", infoStatus: 401, refreshStatus: 503, refreshCode: "invalid_client", wantStatus: "active"},
		{name: "deactivated", credentials: "password", infoStatus: 403, wantStatus: "banned"},
		{name: "upstream unavailable", credentials: "password", infoStatus: 503, wantStatus: "active"},
		{name: "credentials changed during refresh", credentials: "password", infoStatus: 401, stale: true, wantStatus: "active"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := pendingRecoveryTestServer(t)
			email, password, secret, refresh := "refresh@example.com", "saved-password", "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ", "saved-refresh"
			observed := Account{AccessToken: "old-access", Email: &email, Status: "active", Proxy: "direct", Quota: 5, Fail: 2}
			if tc.credentials == "password" {
				observed.Password = &password
				observed.PasswordStatus = "confirmed"
				observed.MFASecret = &secret
				observed.MFAStatus = "enabled"
			} else {
				observed.EmailPassword = &password
				observed.Mailbox = map[string]any{"password": password}
			}
			if tc.refreshStatus > 0 {
				observed.RefreshToken = &refresh
			}
			if tc.preflight {
				observed.AccessToken = testAccessToken(t, time.Now().Add(-time.Hour).Unix())
			}
			if err := s.store.SaveAccounts([]Account{observed}); err != nil {
				t.Fatal(err)
			}
			var loginCalls, renewals atomic.Int32
			s.accountLoginSessionFactory = func(string, int) (*registerSession, error) {
				loginCalls.Add(1)
				return nil, errors.New("interactive login must not start during refresh")
			}
			s.accountLoginClientFactory = func(ctx context.Context, a Account) (*UpstreamClient, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return &UpstreamClient{token: a.AccessToken, client: upstreamDoerFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/oauth/token" {
						renewals.Add(1)
						if r.Method != http.MethodPost {
							t.Errorf("renewal used %s", r.Method)
						}
						if err := r.ParseForm(); err != nil {
							t.Error(err)
						}
						if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != refresh {
							t.Error("refresh did not use the saved refresh token")
						}
						body := `{"error":"` + firstNonEmpty(tc.refreshCode, "invalid_grant") + `"}`
						if tc.refreshStatus == 200 {
							body = `{"access_token":"renewed-access","refresh_token":"renewed-refresh","expires_in":3600}`
						}
						return upstreamTestResponse(tc.refreshStatus, body), nil
					}
					switch r.URL.Path {
					case "/backend-api/me":
						if tc.stale {
							if err := s.store.updateObservedAccount(observed, func(items []Account) []Account { items[0].AccessToken = "newer-access"; return items }); err != nil {
								t.Error(err)
							}
						}
						if a.AccessToken != "renewed-access" && tc.infoStatus != 200 {
							code := "upstream_unavailable"
							if tc.infoStatus == 401 {
								code = "token_revoked"
							} else if tc.infoStatus == 403 {
								code = "account_deactivated"
							}
							return upstreamTestResponse(tc.infoStatus, `{"error":{"code":"`+code+`"}}`), nil
						}
						return upstreamTestResponse(200, `{"email":"refresh@example.com"}`), nil
					case "/backend-api/conversation/init":
						return upstreamTestResponse(200, `{"limits_progress":[{"feature_name":"image_gen","remaining":4}]}`), nil
					case "/backend-api/accounts/check/v4-2023-04-27":
						return upstreamTestResponse(200, `{"accounts":{"default":{"account":{"plan_type":"free"}}}}`), nil
					default:
						t.Errorf("refresh sent an unexpected request: %s", r.URL.Path)
						return upstreamTestResponse(500, `{}`), nil
					}
				})}, nil
			}
			finalToken := ""
			err := s.refreshAccountInfoWithFinalToken(context.Background(), observed, func(token string) { finalToken = token })
			wantSuccess := tc.refreshStatus == 200 || tc.infoStatus == 200
			if wantSuccess != (err == nil) {
				t.Fatalf("refresh error=%v", err)
			}
			if loginCalls.Load() != 0 {
				t.Fatalf("refresh started %d login sessions", loginCalls.Load())
			}
			wantRenewals := int32(0)
			if tc.refreshStatus > 0 {
				wantRenewals = 1
			}
			if renewals.Load() != wantRenewals {
				t.Fatalf("renewals=%d want %d", renewals.Load(), wantRenewals)
			}
			got := s.store.LoadAccounts()[0]
			if got.Status != tc.wantStatus {
				t.Fatalf("status=%s want %s", got.Status, tc.wantStatus)
			}
			if tc.refreshCode == "invalid_client" && tc.wantStatus == "abnormal" {
				if got.RefreshFailures != 1 || !strings.Contains(got.LastRefreshError, "invalid_client") || !strings.Contains(err.Error(), "invalid_client") {
					t.Fatalf("client rejection not recorded once with its reason: failures=%d reason=%q err=%v", got.RefreshFailures, got.LastRefreshError, err)
				}
				page, pageErr := s.store.accountPage(t.Context(), accountPageQuery{Status: "abnormal", Compact: true})
				if pageErr != nil || page["total"] != 1 || page["summary"].(map[string]int)["abnormal"] != 1 {
					t.Fatal("abnormal filter and summary must include this account", pageErr)
				}
			}
			wantQuota, wantFailures := 5, 2
			if wantSuccess {
				wantQuota = 4
			} else if tc.wantStatus != "active" {
				wantQuota, wantFailures = 0, 3
			}
			if got.Quota != wantQuota || got.Fail != wantFailures {
				t.Fatal("refresh changed quota or failure counts incorrectly")
			}
			if ptrString(got.Password) != ptrString(observed.Password) || ptrString(got.MFASecret) != ptrString(observed.MFASecret) || ptrString(got.EmailPassword) != ptrString(observed.EmailPassword) {
				t.Fatal("refresh changed saved login credentials")
			}
			wantToken := observed.AccessToken
			if tc.refreshStatus == 200 {
				wantToken = "renewed-access"
			}
			if finalToken != wantToken {
				t.Fatal("refresh did not report the token it used")
			}
			if tc.stale {
				wantToken = "newer-access"
			}
			if got.AccessToken != wantToken {
				t.Fatal("refresh lost a newer credential")
			}
		})
	}
}
