package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	http "github.com/bogdanfinn/fhttp"
)

func TestAccountRefreshSeparatesUnknownAcrossEndpoints(t *testing.T) {
	s := importSafetyServer(t, "sqlite", "")
	s.accountLoginClientFactory = func(_ context.Context, a Account) (*UpstreamClient, error) {
		return &UpstreamClient{token: a.AccessToken, client: upstreamDoerFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case accountMePath:
				return upstreamTestResponse(200, fmt.Sprintf(`{"email":%q}`, ptrString(a.Email))), nil
			case accountCheckPath:
				return upstreamTestResponse(200, `{}`), nil
			case "/backend-api/conversation/init":
				switch a.AccessToken {
				case "zero":
					return upstreamTestResponse(200, `{"limits_progress":[{"feature_name":"image_gen","remaining":0}]}`), nil
				case "unknown":
					return upstreamTestResponse(200, `{"limits_progress":[]}`), nil
				}
			}
			return upstreamTestResponse(503, `{}`), nil
		})}, nil
	}
	check := func(p accountRefreshProgress) {
		t.Helper()
		if p.Processed != 3 || p.QuotaUnknown != 1 || p.Failed != 1 || p.Refreshed != 1 || len(p.Errors) != 1 {
			t.Fatalf("processed=%d known=%d unknown=%d failed=%d errors=%d", p.Processed, p.Refreshed, p.QuotaUnknown, p.Failed, len(p.Errors))
		}
	}
	body := `{"accounts":[{"email":"zero@example.com","access_token":"zero"},{"email":"unknown@example.com","access_token":"unknown"},{"email":"failed@example.com","access_token":"failure"}]}`
	response := importSafetyRequest(s, "async=1&stream=1", body)
	var last accountRefreshProgress
	decoder := json.NewDecoder(response.Body)
	for decoder.More() {
		if err := decoder.Decode(&last); err != nil {
			t.Fatal(err)
		}
	}
	if !last.Done {
		t.Fatal("missing final import progress")
	}
	check(last)
	req := httptest.NewRequest("POST", "/api/accounts/refresh?compact=1", strings.NewReader(`{"emails":[]}`))
	req.Header.Set("Authorization", "Bearer admin-key")
	w := httptest.NewRecorder()
	s.handleAccountsRefresh(w, req)
	var syncResult accountRefreshProgress
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &syncResult) != nil {
		t.Fatalf("invalid synchronous refresh response HTTP %d", w.Code)
	}
	check(syncResult)
	rows := s.store.LoadAccounts()
	id, err := s.accountRefreshJobs.create(len(rows))
	if err != nil {
		t.Fatal(err)
	}
	s.runAccountRefreshJob(t.Context(), id, rows)
	progress, _ := s.accountRefreshJobs.get(id)
	check(progress)
}

func TestQuotaRefreshPreservesRuntimeHolds(t *testing.T) {
	now := time.Now().UTC()
	until, limited := now.Add(time.Hour).Format(time.RFC3339), now.Add(-time.Minute).Format(time.RFC3339)
	for _, reason := range []AccountStatusReason{reasonRate, reasonQuota} {
		a := Account{Status: AccountLimited, StatusReason: reason, AccessToken: "mock", RateLimitedAt: &limited,
			LastErrorAt: limited, RateLimitResetAt: &until, RestoreAt: &until, ImageTimeoutCount: 2,
			ImageCooldownUntil: now.Add(time.Hour).UnixMilli(), ImageSuccessCooldownUntil: now.Add(time.Minute).UnixMilli(),
			ImageUploadCooldownUntil: now.Add(2 * time.Hour).UnixMilli()}
		before := a
		mergeRefreshedAccount(&a, Account{Status: AccountActive, Quota: 4, QuotaCheckedAt: nowISO()})
		if a.Status != AccountLimited || a.StatusReason != reason || a.Quota != 4 || ptrString(a.RateLimitResetAt) != until ||
			a.ImageCooldownUntil != before.ImageCooldownUntil || a.ImageSuccessCooldownUntil != before.ImageSuccessCooldownUntil ||
			a.ImageUploadCooldownUntil != before.ImageUploadCooldownUntil || a.ImageTimeoutCount != 2 || pendingQuotaProbe(a) {
			t.Fatalf("lost hold or scheduled another probe for %s", reason)
		}
		if accountQuotaRefreshDue(a, now) || !accountQuotaRefreshDue(a, now.Add(61*time.Minute)) {
			t.Fatalf("wrong recovery schedule for %s", reason)
		}
		expired := now.Add(-time.Second).Format(time.RFC3339)
		a.RateLimitResetAt, a.RestoreAt = &expired, &expired
		mergeRefreshedAccount(&a, Account{Status: AccountActive, Quota: 0, QuotaCheckedAt: nowISO()})
		if a.Status != AccountActive || a.StatusReason != "" || a.RateLimitedAt != nil || a.Quota != 0 || a.ImageQuotaUnknown {
			t.Fatal("an expired rejection was renewed by a zero balance")
		}
	}
}

func TestImportPreviewFormatIdentityAndSource(t *testing.T) {
	s := importSafetyServer(t, "sqlite", "resolved@example.com")
	claims := fmt.Sprintf(`{"email":"token@example.com","client_id":%q}`, codexOAuthClientID)
	token := "fixture." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".test"
	body := fmt.Sprintf(`{"tokens":["opaque","broken.not-json.signature",%q],"accounts":[{"email":"mismatch@example.com","access_token":%q},{"access_token":42},{"access_token":"ok","email":"invalid"}]}`, token, token)
	w := importSafetyRequest(s, "preview=1", body)
	var preview struct {
		Invalid      int                   `json:"format_errors"`
		Conflict     int                   `json:"identity_conflicts"`
		Unidentified int                   `json:"unidentified_email"`
		Summary      accountImportProgress `json:"summary"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &preview) != nil || preview.Invalid != 3 || preview.Conflict != 1 ||
		preview.Unidentified != 1 || preview.Summary.Invalid != 4 || preview.Summary.Added != 2 || strings.Contains(w.Body.String(), token) || len(s.store.LoadAccounts()) != 0 {
		t.Fatalf("incorrect or unredacted preview: %+v", preview)
	}
	for _, tc := range []struct{ source, fields, want string }{
		{"", "", "codex"},
		{"web", "", "web"},
		{"", `,"source_type":"web"`, "web"},
		{"", `,"client_id":"` + webOAuthClientID + `"`, "web"},
	} {
		body := fmt.Sprintf(`{"source_type":%q,"accounts":[{"access_token":%q%s}]}`, tc.source, token, tc.fields)
		importSafetyResult(t, s, importSafetyRequest(s, "compact=1", body))
		a, ok, err := s.store.AccountByEmail("token@example.com")
		if err != nil || !ok || a.SourceType != tc.want {
			t.Fatalf("source=%s want=%s err=%v", a.SourceType, tc.want, err)
		}
	}
}

func TestImportOptionalPlanFailurePreservesQuotaAndWorkspace(t *testing.T) {
	for _, code := range []int{200, 401, 503} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			s := importSafetyServer(t, "sqlite", "")
			s.accountLoginClientFactory = func(_ context.Context, a Account) (*UpstreamClient, error) {
				return &UpstreamClient{token: a.AccessToken, client: upstreamDoerFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == accountCheckPath {
						return upstreamTestResponse(code, `{"accounts":{"default":{"account":{"account_id":"other","plan_type":"free"}}}}`), nil
					}
					return upstreamTestResponse(200, `{"limits_progress":[{"feature_name":"image_gen","remaining":4}]}`), nil
				})}, nil
			}
			body := `{"accounts":[{"email":"a@example.com","access_token":"fixture","plan_type":"Plus","account_id":"chosen"}]}`
			p := importSafetyResult(t, s, importSafetyRequest(s, "compact=1", body))
			a, ok, err := s.store.AccountByEmail("a@example.com")
			if err != nil || !ok || p.Refreshed != 1 || a.Type != "Plus" || a.Quota != 4 || a.Status != AccountActive || ptrString(a.AccountID) != "chosen" {
				t.Fatalf("optional plan changed import: type=%s status=%s quota=%d err=%v", a.Type, a.Status, a.Quota, err)
			}
		})
	}
}

func TestQuotaWatcherKeepaliveBudgetAcrossPages(t *testing.T) {
	s := importSafetyServer(t, "sqlite", "")
	now := time.Now().UTC()
	var rows []Account
	for i := range 105 {
		email := fmt.Sprintf("row%d@example.com", i)
		a := Account{AccessToken: fmt.Sprintf("fixture-%d", i), Email: &email, RefreshToken: quotaTestString("rt"),
			Quota: 3, QuotaCheckedAt: nowISO(), LastOAuthRefreshAt: now.Add(-time.Duration(80+i) * time.Hour).Format(time.RFC3339)}
		if i == 0 || i == 101 || i == 104 {
			a.QuotaCheckedAt = ""
		}
		if i == 1 {
			a.ExpiresAt = now.Add(2 * time.Hour).Unix()
		}
		rows = append(rows, a)
	}
	if err := s.store.SaveAccounts(rows); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var rotated, checked []string
	s.accountLoginClientFactory = func(_ context.Context, a Account) (*UpstreamClient, error) {
		return &UpstreamClient{token: a.AccessToken, client: upstreamDoerFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			switch r.URL.Path {
			case "/oauth/token":
				rotated = append(rotated, ptrString(a.Email))
				return upstreamTestResponse(200, fmt.Sprintf(`{"access_token":%q}`, "renewed-"+a.AccessToken)), nil
			case "/backend-api/conversation/init":
				checked = append(checked, ptrString(a.Email))
				return upstreamTestResponse(200, `{"limits_progress":[{"feature_name":"image_gen","remaining":3}]}`), nil
			}
			return nil, fmt.Errorf("unexpected endpoint %s", r.URL.Path)
		})}, nil
	}
	if err := s.runAccountQuotaRound(t.Context(), nil, now, s.refreshWatchedQuota); err != nil {
		t.Fatal(err)
	}
	slices.Sort(rotated)
	slices.Sort(checked)
	if !slices.Equal(rotated, []string{"row102@example.com", "row103@example.com", "row104@example.com", "row1@example.com"}) ||
		!slices.Equal(checked, []string{"row0@example.com", "row101@example.com", "row104@example.com"}) {
		t.Fatalf("rotated=%v checked=%v", rotated, checked)
	}
}

func TestImportSubscriptionFallbackAndZeroBalance(t *testing.T) {
	s := importSafetyServer(t, "sqlite", "")
	s.accountLoginClientFactory = func(_ context.Context, a Account) (*UpstreamClient, error) {
		return &UpstreamClient{token: a.AccessToken, client: upstreamDoerFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == accountCheckPath {
				return upstreamTestResponse(200, `{"accounts":{"a":{"account":{"plan_type":"free"}},"b":{"account":{"account_id":"chosen","plan_type":"pro"},"entitlement":{"has_active_subscription":true}}}}`), nil
			}
			return upstreamTestResponse(200, `{"limits_progress":[{"feature_name":"image_gen","remaining":0}]}`), nil
		})}, nil
	}
	body := `{"accounts":[{"email":"a@example.com","access_token":"fixture"}]}`
	importSafetyResult(t, s, importSafetyRequest(s, "compact=1", body))
	a, ok, err := s.store.AccountByEmail("a@example.com")
	if err != nil || !ok || a.Type != "Pro" || ptrString(a.AccountID) != "chosen" || a.Status != AccountActive || a.RateLimitedAt != nil {
		t.Fatalf("plan=%s status=%s err=%v", a.Type, a.Status, err)
	}
	page, err := s.store.accountPage(t.Context(), accountPageQuery{Type: "pro", Compact: true})
	if err != nil || page["total"] != 1 || page["summary"].(map[string]int)["unlimited"] != 0 {
		t.Fatal("confirmed zero displayed as unlimited", err)
	}
	health, err := s.store.accountHealth(t.Context(), 1, time.Now())
	if err != nil || health.Active != 1 || health.Unlimited != 0 || health.FreeSlots != 0 || health.Unknown != 0 {
		t.Fatalf("health=%+v err=%v", health, err)
	}
	if _, err := s.store.acquireImageAccount(t.Context(), false, "", nil, 1, time.Minute); err == nil {
		t.Fatal("confirmed zero account was dispatched")
	}
}
