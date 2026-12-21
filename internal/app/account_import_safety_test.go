package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	http "github.com/bogdanfinn/fhttp"
)

func importSafetyServer(t *testing.T, backend, email string) *Server {
	t.Helper()
	dsn := ""
	if backend == "postgres" {
		dsn = postgresTestSchema(t)
	}
	store, err := openStore(t.TempDir(), backend, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	s := &Server{store: store, cfg: Config{AuthKey: "admin-key"}}
	s.register = newRegisterService(t.TempDir(), store)
	s.register.server = s
	s.accountPool = newAccountPool(&s.cfg)
	mockImportIdentity(s, email)
	return s
}

func mockImportIdentity(s *Server, email string) {
	mockImportIdentityWithQuota(s, email, 8)
}

func mockImportIdentityWithQuota(s *Server, email string, remaining int) {
	s.accountLoginClientFactory = func(ctx context.Context, a Account) (*UpstreamClient, error) {
		return &UpstreamClient{token: a.AccessToken, client: upstreamDoerFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/backend-api/me":
				return upstreamTestResponse(200, fmt.Sprintf(`{"email":%q}`, email)), nil
			case "/backend-api/conversation/init":
				return upstreamTestResponse(200, fmt.Sprintf(`{"limits_progress":[{"feature_name":"image_gen","remaining":%d}]}`, remaining)), nil
			case "/oauth/token":
				return upstreamTestResponse(200, `{"access_token":"rotated","refresh_token":"rotated-refresh"}`), nil
			}
			return upstreamTestResponse(200, `{}`), nil
		})}, nil
	}
}

func TestSelectedRefreshRechecksHeldAbnormalImport(t *testing.T) {
	email := "held@example.com"
	for _, tc := range []struct {
		name, returnedEmail string
		wantStatus          AccountStatus
		quota               int
		concurrentEdit      bool
	}{
		{"active", email, "active", 8, false},
		{"zero balance", email, "active", 0, false},
		{"identity mismatch", "different@example.com", "abnormal", 8, false},
		{"concurrent edit", email, "abnormal", 8, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := importSafetyServer(t, "sqlite", email)
			mockImportIdentityWithQuota(s, tc.returnedEmail, tc.quota)
			if err := s.store.SaveAccounts([]Account{{
				Email: &email, AccessToken: "fixture", Status: "abnormal", ImportPendingStatus: "abnormal",
				LastRefreshError: "授权失效", LastError: "授权失效", RefreshFailures: 1,
			}}); err != nil {
				t.Fatal(err)
			}
			if tc.concurrentEdit {
				factory := s.accountLoginClientFactory
				s.accountLoginClientFactory = func(ctx context.Context, a Account) (*UpstreamClient, error) {
					if err := s.store.UpdateAccountByID(a.ID, func(rows []Account) []Account {
						rows[0].Type = "plus"
						return rows
					}); err != nil {
						return nil, err
					}
					return factory(ctx, a)
				}
			}
			rows, missing, err := s.store.accountsForRefresh(t.Context(), []string{email})
			if err != nil || missing != 0 || len(rows) != 1 {
				t.Fatal("explicit selection did not include the held row", err)
			}
			id, err := s.accountRefreshJobs.create(len(rows))
			if err != nil {
				t.Fatal(err)
			}
			s.runAccountRefreshJob(t.Context(), id, rows)
			p, ok := s.accountRefreshJobs.get(id)
			if !ok || !p.Done || p.Processed != 1 {
				t.Fatal("missing terminal refresh progress")
			}
			row, ok, err := s.store.AccountByID(rows[0].ID)
			if err != nil || !ok || row.Status != tc.wantStatus {
				t.Fatalf("stored status=%q, want %q, err=%v", row.Status, tc.wantStatus, err)
			}
			if tc.wantStatus == "abnormal" {
				if p.Failed != 1 || row.ImportPendingStatus != "abnormal" || row.QuotaConfirmedAt != "" || (tc.concurrentEdit && row.Type != "plus") {
					t.Fatal("failed or stale refresh released the import hold")
				}
			} else if p.Refreshed != 1 || row.ImportPendingStatus != "" || row.Quota != tc.quota || row.QuotaConfirmedAt == "" || row.LastRefreshError != "" || row.LastError != "" {
				t.Fatal("verified account did not leave the abnormal list")
			}
		})
	}
}

func importSafetyRequest(s *Server, query, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/api/accounts/import?"+query, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer admin-key")
	w := httptest.NewRecorder()
	s.handleAccountsImport(w, req)
	return w
}

func importSafetyResult(t *testing.T, s *Server, w *httptest.ResponseRecorder) accountRefreshProgress {
	t.Helper()
	var p accountRefreshProgress
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil || p.ID == "" {
		t.Fatalf("invalid import response: HTTP %d", w.Code)
	}
	if !p.Done || p.Import == nil || p.Processed != p.Total || p.Processed != p.Refreshed+p.QuotaUnknown+p.Failed {
		t.Fatal("missing terminal progress")
	}
	assertImportCleared(t, s, p.ID)
	return p
}

// Pause the first request at the mock boundary, after its SQL commit.
func holdImport(t *testing.T, s *Server, body string) func() *httptest.ResponseRecorder {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	factory := s.accountLoginClientFactory
	var once sync.Once
	s.accountLoginClientFactory = func(ctx context.Context, a Account) (*UpstreamClient, error) {
		first := false
		once.Do(func() { first = true; close(entered) })
		if first {
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return factory(ctx, a)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- importSafetyRequest(s, "compact=1", body) }()
	finish := sync.OnceValue(func() *httptest.ResponseRecorder {
		close(release)
		select {
		case w := <-done:
			return w
		case <-time.After(10 * time.Second):
			t.Fatal("import did not stop")
			return nil
		}
	})
	t.Cleanup(func() { finish() })
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("import never reached mock")
	}
	return finish
}

func TestImportCommitsActiveBeforeQuotaAndPlanRefresh(t *testing.T) {
	const email = "claimed@example.com"
	const claims = `{"sub":"subject","https://api.openai.com/profile":{"email":" Claimed@Example.com "},"https://api.openai.com/auth":{"chatgpt_account_id":"workspace","chatgpt_user_id":"user-1","chatgpt_plan_type":"plus"}}`
	token := "fixture." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".test"
	body := fmt.Sprintf(`{"accounts":[{"email":%q,"access_token":"older"},{"access_token":%q},{"email":"other@example.com","access_token":%q}]}`, email, token, token)
	s := importSafetyServer(t, "sqlite", email)
	requests := 0
	s.accountLoginClientFactory = func(_ context.Context, a Account) (*UpstreamClient, error) {
		return &UpstreamClient{token: a.AccessToken, client: upstreamDoerFunc(func(r *http.Request) (*http.Response, error) {
			requests++
			if r.URL.Path == accountCheckPath {
				return upstreamTestResponse(200, `{"accounts":{"default":{"account":{"plan_type":"free"}},"workspace":{"account":{"plan_type":"team"}}}}`), nil
			}
			if r.URL.Path != "/backend-api/conversation/init" {
				t.Errorf("unexpected import request: %s", r.URL.Path)
			}
			return upstreamTestResponse(200, `{"limits_progress":[{"feature_name":"image_gen","remaining":8}]}`), nil
		})}, nil
	}
	resume := holdImport(t, s, body)
	before, ok, err := s.store.AccountByEmail(email)
	if err != nil || !ok || before.Status != AccountActive || before.ImportPendingStatus != "" || !before.ImageQuotaUnknown || before.LastRefreshAt != "" {
		t.Fatalf("account not active before refresh: status=%s unknown=%v err=%v", before.Status, before.ImageQuotaUnknown, err)
	}
	if before.AccessToken != token || before.Type != "Plus" || ptrString(before.UserID) != "user-1" || ptrString(before.AccountID) != "workspace" {
		t.Fatal("missing token claims on committed account")
	}
	p := importSafetyResult(t, s, resume())
	a, ok, err := s.store.AccountByID(before.ID)
	if err != nil || !ok || requests != 2 || a.Type != "Team" || p.Import.Added != 1 || p.Import.Duplicates != 1 || p.Import.Invalid != 1 || p.Refreshed != 1 || a.Status != AccountActive || a.ImageQuotaUnknown || a.Quota != 8 {
		t.Fatalf("unexpected quota refresh: requests=%d quota=%d progress=%+v err=%v", requests, a.Quota, p.Import, err)
	}
}

func TestImportSameEmailCommitsBeforeRefreshAndPreservesRestrictions(t *testing.T) {
	email := "existing@example.com"
	for _, status := range []AccountStatus{AccountActive, AccountDisabled, AccountBanned, AccountLimited} {
		t.Run(string(status), func(t *testing.T) {
			s := importSafetyServer(t, "sqlite", email)
			if err := s.store.SaveAccounts([]Account{{
				Email: &email, AccessToken: "old", Status: status, Quota: 3, Success: 7, Type: "Team",
			}}); err != nil {
				t.Fatal(err)
			}
			before, _, _ := s.store.AccountByEmail(email)
			resume := holdImport(t, s, `{"accounts":[{"email":"EXISTING@example.com","access_token":"new","status":"active"}]}`)
			a, ok, err := s.store.AccountByEmail(email)
			if err != nil || !ok || a.ID != before.ID || a.AccessToken != "new" || a.Status != status || a.Quota != 3 || a.Success != 7 || a.Type != "Team" {
				t.Fatalf("unexpected committed account: id=%d status=%s quota=%d err=%v", a.ID, a.Status, a.Quota, err)
			}
			p := importSafetyResult(t, s, resume())
			a, ok, err = s.store.AccountByID(before.ID)
			want := status
			if status == AccountLimited {
				want = AccountActive
			}
			if err != nil || !ok || a.Status != want || p.Import.Merged != 1 || p.Import.Added != 0 || p.Refreshed != 1 || a.Quota != 8 || a.Success != 7 {
				t.Fatalf("unexpected refreshed account: status=%s quota=%d progress=%+v err=%v", a.Status, a.Quota, p.Import, err)
			}
		})
	}
}

func TestImportRefreshTokenByEmail(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			email := "owner@example.com"
			s := importSafetyServer(t, backend, email)
			for _, tc := range []struct {
				name, rows, want  string
				provided, written int
			}{
				{"same AT", `{"email":"OWNER@example.com","access_token":"fixture-at","refresh_token":"fixture-one"}`, "fixture-one", 1, 1},
				{"no RT", `{"email":"owner@example.com","access_token":"different-at"}`, "fixture-original", 0, 0},
				{"same RT", `{"email":"owner@example.com","access_token":"different-at","refresh_token":"fixture-original"}`, "fixture-original", 1, 0},
				{"non-string", `{"email":"owner@example.com","access_token":"fixture-at","refresh_token":false}`, "fixture-original", 0, 0},
				{"camel case", `{"email":"owner@example.com","accessToken":"different-at","refreshToken":" fixture-two "}`, "fixture-two", 1, 1},
				{"duplicate blank", `{"email":"owner@example.com","access_token":"different-at","tokens":{"refresh_token":"fixture-three"}},{"email":"OWNER@example.com","access_token":"different-at","refresh_token":" "}`, "fixture-three", 1, 1},
				{"last nonempty", `{"email":"owner@example.com","access_token":"fixture-at","refresh_token":"fixture-one"},{"email":"owner@example.com","credentials":{"accessToken":"fixture-at","refreshToken":"fixture-two"}}`, "fixture-two", 1, 1},
			} {
				t.Run(tc.name, func(t *testing.T) {
					initial := "fixture-original"
					if err := s.store.SaveAccounts([]Account{{Email: &email, AccessToken: "fixture-at", RefreshToken: &initial}}); err != nil {
						t.Fatal(err)
					}
					before, ok, err := s.store.AccountByEmail(email)
					if err != nil || !ok {
						t.Fatal("missing original row", err)
					}
					if err := s.store.recordRefreshTokenIssue(before, rtIssueInvalid, ""); err != nil {
						t.Fatal(err)
					}
					body := `{"account_records":[` + tc.rows + `]}`
					preview := importSafetyRequest(s, "preview=1", body)
					var result struct {
						Summary accountImportProgress `json:"summary"`
					}
					if preview.Code != 200 || json.Unmarshal(preview.Body.Bytes(), &result) != nil || result.Summary.RTProvided != tc.provided || strings.Contains(preview.Body.String(), "fixture-") {
						t.Fatal("preview count incorrect or credentials exposed")
					}
					p := importSafetyResult(t, s, importSafetyRequest(s, "compact=1", body))
					a, ok, err := s.store.AccountByEmail(email)
					if err != nil || !ok || a.ID != before.ID || p.Import.Merged != 1 || p.Refreshed != 1 {
						t.Fatal("expected one merge and a successful quota check", err)
					}
					if p.Import.RTWritten != tc.written || p.Import.RTProvided != tc.provided {
						t.Errorf("unexpected import counts: %+v", p.Import)
					}
					if ptrString(a.RefreshToken) != tc.want || (a.RefreshTokenIssue == "") != (tc.written == 1) {
						t.Errorf("incorrect RT or issue after merge: matches=%t issue=%q", ptrString(a.RefreshToken) == tc.want, a.RefreshTokenIssue)
					}
				})
			}
		})
	}
}

func TestImportLateQuotaCannotOverwriteEditedAccount(t *testing.T) {
	email := "changed@example.com"
	s := importSafetyServer(t, "sqlite", email)
	if err := s.store.SaveAccounts([]Account{{Email: &email, AccessToken: "old", Quota: 3}}); err != nil {
		t.Fatal(err)
	}
	resume := holdImport(t, s, `{"accounts":[{"email":"changed@example.com","access_token":"new"}]}`)
	a, _, _ := s.store.AccountByEmail(email)
	if err := s.store.UpdateAccountByID(a.ID, func(rows []Account) []Account {
		rows[0].Type = "Team"
		return rows
	}); err != nil {
		t.Fatal(err)
	}
	p := importSafetyResult(t, s, resume())
	a, ok, err := s.store.AccountByEmail(email)
	if err != nil || !ok || a.AccessToken != "new" || a.Quota != 3 || a.Type != "Team" || a.LastRefreshAt != "" || p.Failed != 1 || p.Import.Merged != 1 {
		t.Fatalf("late quota overwrote a newer version: quota=%d failed=%d merged=%d err=%v", a.Quota, p.Failed, p.Import.Merged, err)
	}
}

func TestImportQuotaOutcomes(t *testing.T) {
	const email = "quota@example.com"
	for _, tc := range []struct {
		name    string
		code    int
		body    string
		status  AccountStatus
		unknown bool
	}{
		{"zero", 200, `{"limits_progress":[{"feature_name":"image_gen","remaining":0}]}`, AccountActive, false},
		{"missing", 200, `{"limits_progress":[]}`, AccountActive, true},
		{"transient", 503, `{}`, AccountActive, true},
		{"banned", 403, `{"error":{"code":"account_deactivated"}}`, AccountBanned, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := importSafetyServer(t, "sqlite", email)
			s.accountLoginClientFactory = func(_ context.Context, a Account) (*UpstreamClient, error) {
				return &UpstreamClient{token: a.AccessToken, client: upstreamDoerFunc(func(r *http.Request) (*http.Response, error) {
					return upstreamTestResponse(tc.code, tc.body), nil
				})}, nil
			}
			p := importSafetyResult(t, s, importSafetyRequest(s, "compact=1", `{"accounts":[{"email":"quota@example.com","access_token":"fixture"}]}`))
			a, ok, err := s.store.AccountByEmail(email)
			if (p.QuotaUnknown == 1) != (tc.code == 200 && tc.unknown) || err != nil || !ok || a.Status != tc.status || a.ImageQuotaUnknown != tc.unknown || a.ImportPendingStatus != "" || (p.Failed == 1) != (tc.code != 200) {
				t.Fatalf("status=%s unknown=%v failed=%d err=%v", a.Status, a.ImageQuotaUnknown, p.Failed, err)
			}
		})
	}
}

func TestImportRejectedSessionReportsChecksWithoutPrivateData(t *testing.T) {
	const email = "reimport@example.com"
	s := importSafetyServer(t, "sqlite", email)
	s.accountLoginClientFactory = func(_ context.Context, a Account) (*UpstreamClient, error) {
		return &UpstreamClient{token: a.AccessToken, client: upstreamDoerFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/backend-api/conversation/init":
				return upstreamTestResponse(401, `{"error":{"code":"token_revoked","message":"private-detail"}}`), nil
			case "/oauth/token":
				return upstreamTestResponse(400, `{"error":"invalid_grant","error_description":"private-detail"}`), nil
			default:
				t.Errorf("unexpected path %s", r.URL.Path)
				return upstreamTestResponse(500, `{}`), nil
			}
		})}, nil
	}
	const body = `{"accounts":[{"email":"reimport@example.com","status":"active","access_token":"fixture","refresh_token":"fixture-rt","quota":5}]}`
	p := importSafetyResult(t, s, importSafetyRequest(s, "compact=1", body))
	row, ok, err := s.store.AccountByEmail(email)
	if !ok || err != nil || row.Status != AccountAbnormal || row.StatusReason != reasonAuth || row.ImportPendingStatus != "" {
		t.Fatalf("status=%s reason=%s hold=%s err=%v", row.Status, row.StatusReason, row.ImportPendingStatus, err)
	}
	const want = "授权失效（图片额度 HTTP 401 token_revoked；令牌刷新 HTTP 400 invalid_grant）"
	if p.Failed != 1 || len(p.Errors) != 1 || p.Errors[0].Error != want || row.LastRefreshError != want {
		t.Fatalf("progress=%v stored=%q", p.Errors, row.LastRefreshError)
	}
	mockImportIdentity(s, email)
	if _, err := s.refreshAccountByEmail(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	row, ok, err = s.store.AccountByEmail(email)
	if !ok || err != nil || row.Status != AccountActive || row.LastRefreshError != "" || row.ImportPendingStatus != "" {
		t.Fatalf("successful recheck retained a stale failure: status=%s err=%v", row.Status, err)
	}
}

func TestQueuedRefreshRejectsRecreatedEmail(t *testing.T) {
	email := "recreated@example.com"
	s := importSafetyServer(t, "sqlite", email)
	for _, selection := range [][]string{nil, {email}} {
		if err := s.store.SaveAccounts([]Account{{Email: &email, AccessToken: "old"}}); err != nil {
			t.Fatal(err)
		}
		rows, missing, err := s.store.accountsForRefresh(t.Context(), selection)
		if err != nil || missing != 0 || len(rows) != 1 || rows[0].ID <= 0 {
			t.Fatal("missing refresh snapshot", err)
		}
		if err := s.store.UpdateAccountByID(rows[0].ID, func([]Account) []Account { return nil }); err != nil {
			t.Fatal(err)
		}
		if err := s.store.SaveAccounts([]Account{{Email: &email, AccessToken: "new", Quota: 1}}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.refreshAccountByEmail(t.Context(), rows[0]); err == nil {
			t.Fatal("refresh silently followed a recreated email")
		}
		a, ok, err := s.store.AccountByEmail(email)
		if err != nil || !ok || a.ID == rows[0].ID || a.Quota != 1 || a.LastRefreshAt != "" {
			t.Fatal("queued refresh modified a replacement row", err)
		}
	}
}

func TestImportLateDiscoveryCannotOverwriteNewerAccount(t *testing.T) {
	const body = `{"tokens":["early"]}`
	email := "retained@example.com"
	for _, scenario := range []string{"new", "updated", "retry-with-backdated-insert"} {
		t.Run(scenario, func(t *testing.T) {
			s := importSafetyServer(t, "sqlite", email)
			if scenario == "updated" {
				if err := s.store.SaveAccounts([]Account{{Email: &email, AccessToken: "old"}}); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "retry-with-backdated-insert" {
				mockImportIdentity(s, "")
				importSafetyResult(t, s, importSafetyRequest(s, "compact=1", body))
				mockImportIdentity(s, email)
			}
			resume := holdImport(t, s, body)
			if scenario == "retry-with-backdated-insert" {
				old := "2000-01-01T00:00:00Z"
				a := Account{Email: &email, UpdatedAt: &old, AccessToken: "later"}
				if err := s.store.updateIdentities([]Account{a}, func(rows []Account) []Account { return append(rows, a) }); err != nil {
					t.Fatal(err)
				}
			} else {
				later := importSafetyRequest(s, "compact=1", `{"accounts":[{"email":"retained@example.com","access_token":"later"}]}`)
				if importSafetyResult(t, s, later).Refreshed != 1 {
					t.Fatal("newer import failed")
				}
			}
			p := importSafetyResult(t, s, resume())
			a, ok, err := s.store.AccountByEmail(email)
			if err != nil || !ok || a.AccessToken != "later" || p.Failed != 1 || len(p.Errors) != 1 || p.Errors[0].Error != errImportChanged.Error() {
				t.Fatal("late discovery overwrote a newer account or reported success", err)
			}
		})
	}
}

func TestImportInterruptedBeforeHeartbeatRejectsWrites(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			email := "existing@example.com"
			s := importSafetyServer(t, backend, email)
			if err := s.store.SaveAccounts([]Account{{Email: &email, AccessToken: "original", Quota: 1}}); err != nil {
				t.Fatal(err)
			}
			resume := holdImport(t, s, `{"accounts":[{"email":"existing@example.com","access_token":"candidate"}]}`)
			var id string
			if err := s.store.db.QueryRow("SELECT id FROM app_import_progress WHERE done=FALSE").Scan(&id); err != nil {
				t.Fatal(err)
			}
			if err := s.store.interruptStaleImports(t.Context(), time.Now().Add(2*importStaleAfter)); err != nil {
				t.Fatal(err)
			}
			if w := resume(); w.Code != 500 {
				t.Fatalf("interrupted import returned HTTP %d", w.Code)
			}
			assertImportCleared(t, s, id)
			a, ok, err := s.store.AccountByEmail(email)
			if err != nil || !ok || a.Quota != 1 || a.AccessToken != "candidate" || a.LastRefreshAt != "" {
				t.Fatal("late successful response changed retained row", err)
			}
			if err := s.recordRefreshFailureForJob(a, errors.New("token_revoked"), true, id); !errors.Is(err, errImportClosed) {
				t.Fatal("closed job accepted a failure", err)
			}
			after, ok, err := s.store.AccountByID(a.ID)
			if err != nil || !ok || after.RefreshFailures != 0 || after.Status != "active" {
				t.Fatal("late failure modified account", err)
			}
		})
	}
}

func TestImportFailedCheckpointClearsProgress(t *testing.T) {
	s := importSafetyServer(t, "sqlite", "")
	_, err := s.store.db.Exec(`CREATE TRIGGER reject_heartbeat BEFORE UPDATE ON app_import_progress
		BEGIN SELECT RAISE(ABORT,'injected failure'); END`)
	if err != nil {
		t.Fatal(err)
	}
	tokens := make([]string, importProgressBatchSize)
	for i := range tokens {
		tokens[i] = fmt.Sprintf("fixture-%d", i)
	}
	body, _ := json.Marshal(map[string]any{"tokens": tokens})
	w := importSafetyRequest(s, "compact=1", string(body))
	if w.Code != 500 || !strings.Contains(w.Body.String(), errImportCheckpoint.Error()) {
		t.Fatalf("failed heartbeat returned HTTP %d", w.Code)
	}
	var n int
	if err := s.store.db.QueryRow("SELECT COUNT(*) FROM app_import_progress").Scan(&n); err != nil || n != 0 || len(s.accountRefreshJobs.items) != 0 {
		t.Fatal("failed import retained progress", err)
	}
}

func TestImportUnidentifiedRetryAndDelete(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			s := importSafetyServer(t, backend, "")
			const body = `{"accounts":[{"access_token":"only-fixture","cpa_file_name":"first.json"}]}`
			renamed := strings.Replace(body, "first.json", "renamed.json", 1)
			done := make(chan *httptest.ResponseRecorder, 2)
			for _, data := range []string{body, renamed} {
				go func() { done <- importSafetyRequest(s, "compact=1", data) }()
			}
			added := 0
			for range 2 {
				p := importSafetyResult(t, s, <-done)
				if p.Failed != 1 || p.Refreshed != 0 || len(p.Errors) != 1 || p.Errors[0].Error != errImportNoEmail.Error() {
					t.Fatal("unidentified row incorrectly counted as success")
				}
				added += p.Import.Added
			}
			rows := s.store.LoadAccounts()
			if added != 1 || len(rows) != 1 || rows[0].Status != "abnormal" || rows[0].Email != nil || rows[0].ImportReceipt == "" {
				t.Fatalf("retry created extra rows: added=%d rows=%d", added, len(rows))
			}
			w := importSafetyRequest(s, "preview=1", renamed)
			var preview struct {
				Summary accountImportProgress
				Unknown int
			}
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &preview) != nil || preview.Unknown != 1 || preview.Summary.Existing != 1 || preview.Summary.Added != 0 || strings.Contains(w.Body.String(), "only-fixture") {
				t.Fatal("preview missed the existing unidentified row or disclosed input")
			}
			remove := func(id string, admin bool, want int) {
				t.Helper()
				r := httptest.NewRequest("DELETE", "/api/accounts/unidentified/"+id, nil)
				if admin {
					r.Header.Set("Authorization", "Bearer admin-key")
				}
				w := httptest.NewRecorder()
				s.handleDeleteUnidentifiedAccount(w, r)
				if w.Code != want {
					t.Fatalf("delete got HTTP %d, want %d", w.Code, want)
				}
			}
			id := fmt.Sprint(rows[0].ID)
			remove(id, false, 401)
			remove("invalid", true, 400)
			remove(id, true, 200)
			remove(id, true, 409)
			if len(s.store.LoadAccounts()) != 0 {
				t.Fatal("unidentified row still present after deletion")
			}
			importSafetyResult(t, s, importSafetyRequest(s, "compact=1", body))
			id = fmt.Sprint(s.store.LoadAccounts()[0].ID)
			mockImportIdentity(s, "identified@example.com")
			p := importSafetyResult(t, s, importSafetyRequest(s, "compact=1", renamed))
			remove(id, true, 409)
			a, ok, err := s.store.AccountByEmail("identified@example.com")
			if err != nil || !ok || fmt.Sprint(a.ID) != id || a.ImportReceipt != "" || a.ImportPendingStatus != "" || p.Refreshed != 1 || p.Import.Existing != 1 {
				t.Fatal("identification lost the original row or kept a pending receipt", err)
			}
		})
	}
}

func TestImportDiscoveryUsesRetainedQuotaAndCurrentRecovery(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			email, password, factor := "destination@example.com", "fixture", "fixture"
			s := importSafetyServer(t, backend, email)
			if err := s.store.SaveAccounts([]Account{{
				Email: &email, AccessToken: "old", Quota: 1, Success: 7, Status: "active",
				Password: &password, PasswordStatus: "confirmed", MFASecret: &factor, MFAStatus: "enabled",
			}}); err != nil {
				t.Fatal(err)
			}
			before := s.store.LoadAccounts()[0]
			s.register.cfg.RecoveryEmails = []registerRecoveryEmail{{Email: email}}
			// Simulate a newer copy of the document written by a second instance.
			doc := map[string]any{
				"threads": 17, "other_version_setting": "keep",
				"recovery_emails":   []registerRecoveryEmail{{Email: email}, {Email: "other@example.com"}},
				"pending_passwords": []registerPendingPassword{{Email: email}, {Email: "other@example.com"}},
			}
			if err := s.store.SaveDocument("register.json", doc); err != nil {
				t.Fatal(err)
			}
			expired := testAccessToken(t, time.Now().Add(-time.Hour).Unix())
			body := fmt.Sprintf(`{"accounts":[{"access_token":%q,"refresh_token":"fixture-refresh"}]}`, expired)
			p := importSafetyResult(t, s, importSafetyRequest(s, "compact=1", body))
			rows := s.store.LoadAccounts()
			if len(rows) != 1 || rows[0].ID != before.ID || p.Import.Merged != 1 || p.Import.Added != 0 || p.Refreshed != 1 {
				t.Fatalf("unexpected merge: rows=%d merged=%d added=%d refreshed=%d", len(rows), p.Import.Merged, p.Import.Added, p.Refreshed)
			}
			a := rows[0]
			if !a.RegistrationCompleted || a.Success != 7 || a.AccessToken != "rotated" || a.Quota != 8 || a.LastConfirmedQuota == nil || *a.LastConfirmedQuota != 8 || a.QuotaConfirmedAt == "" {
				t.Fatal("retained row lost its credential revision, counters or quota confirmation")
			}
			var saved struct {
				RegisterConfig
				Other string `json:"other_version_setting"`
			}
			if err := s.store.LoadDocument("register.json", &saved); err != nil || saved.Threads != 17 || saved.Other != "keep" ||
				len(saved.RecoveryEmails) != 1 || saved.RecoveryEmails[0].Email != "other@example.com" ||
				len(saved.PendingPasswords) != 1 || saved.PendingPasswords[0].Email != "other@example.com" {
				t.Fatal("recovery cleanup lost unrelated document fields", err)
			}
		})
	}
}

func TestImportDoesNotClearNewerRecovery(t *testing.T) {
	email := "updated@example.com"
	s := importSafetyServer(t, "sqlite", email)
	resume := holdImport(t, s, `{"accounts":[{"email":"updated@example.com","access_token":"fixture","password":"fixture","password_status":"confirmed","mfa_secret":"fixture","mfa_status":"enabled"}]}`)
	if err := s.register.recordRecoveryEmail(email, "newer checkpoint"); err != nil {
		t.Fatal(err)
	}
	p := importSafetyResult(t, s, resume())
	var saved RegisterConfig
	if err := s.store.LoadDocument("register.json", &saved); err != nil || p.Refreshed != 1 || len(saved.RecoveryEmails) != 1 || saved.RecoveryEmails[0].Step != "newer checkpoint" {
		t.Fatal("import removed a recovery checkpoint it did not own", err)
	}
}

func TestImportCrossSourcePreservesRestrictionsAndConfirmedState(t *testing.T) {
	for _, status := range []AccountStatus{AccountDisabled, AccountBanned} {
		t.Run(string(status), func(t *testing.T) {
			email, password, factor := "existing@example.com", "fixture", "fixture"
			s := importSafetyServer(t, "sqlite", email)
			if err := s.store.SaveAccounts([]Account{{
				Email: &email, SourceType: "codex", AccessToken: "old", Status: status,
				Password: &password, PasswordStatus: "confirmed", MFASecret: &factor, MFAStatus: "enabled",
			}}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			provider := &passwordlessRegisterTestProvider{registerProviderBase{}, t}
			if err := s.register.saveRegisteredAccountAndCompleteCredentials(ctx, provider, &registerMailbox{Address: email}, password, map[string]any{"access_token": "new"}, 1); err != nil {
				t.Fatal(err)
			}
			a, ok, err := s.store.AccountByEmail(email)
			if err != nil || !ok || a.Status != status || a.PasswordStatus != "confirmed" || a.MFAStatus != "enabled" || ptrString(a.MFASecret) != factor {
				t.Fatal("cross-source update downgraded an existing restriction or confirmed state", err)
			}
			s.markAccountRefreshAuthFailure(a, errors.New("token_revoked"))
			a, ok, err = s.store.AccountByID(a.ID)
			if err != nil || !ok || a.Status != status {
				t.Fatal("authentication failure dropped a restriction", err)
			}
		})
	}
}
