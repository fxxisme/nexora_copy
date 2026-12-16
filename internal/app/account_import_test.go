package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestImportHistoryAndPreview(t *testing.T) {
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
			s := &Server{store: store, cfg: Config{AuthKey: "admin-key"}, logSvc: &logService{store: store}}
			s.register = newRegisterService(t.TempDir(), store)
			s.register.server = s
			s.accountLoginClientFactory = func(context.Context, Account) (*UpstreamClient, error) { return nil, errors.New("private-value") }
			records := []map[string]string{}
			for i := range 105 {
				records = append(records, map[string]string{"email": fmt.Sprintf("user%d@example.com", i), "access_token": "shared-test-value"})
			}
			records = append(records, records[0], map[string]string{"email": "missing@example.com"})
			raw, _ := json.Marshal(map[string]any{"accounts": records})
			call := func(path string, handler http.HandlerFunc, method string) []byte {
				t.Helper()
				r := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
				r.Header.Set("Authorization", "Bearer admin-key")
				w := httptest.NewRecorder()
				handler(w, r)
				if w.Code >= 300 || strings.Contains(w.Body.String(), "shared-test-value") || strings.Contains(w.Body.String(), "private-value") {
					t.Fatalf("unexpected response %d", w.Code)
				}
				return w.Body.Bytes()
			}
			preview := call("/api/accounts/import?preview=1", s.handleAccountsImport, "POST")
			if len(store.LoadAccounts()) != 0 || !strings.Contains(string(preview), `"added":105`) {
				t.Fatal("preview changed data or counts")
			}
			var start accountRefreshProgress
			if json.Unmarshal(call("/api/accounts/import?async=1", s.handleAccountsImport, "POST"), &start) != nil || start.ID == "" || start.Total != 106 {
				t.Fatal("missing job")
			}
			for deadline := time.Now().Add(10 * time.Second); ; {
				var done bool
				if err := store.db.QueryRow("SELECT done FROM app_import_jobs WHERE id="+store.bind(1), start.ID).Scan(&done); err != nil {
					t.Fatal(err)
				}
				if done {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("job timeout")
				}
				time.Sleep(10 * time.Millisecond)
			}
			s.accountRefreshJobs.discard(start.ID)
			var p accountRefreshProgress
			if json.Unmarshal(call("/api/accounts/refresh/progress/"+start.ID, s.handleAccountsRefreshProgress, "GET"), &p) != nil || !p.Done || p.Total != start.Total || p.Processed != p.Total || p.Failed != 106 || p.Import == nil || p.Import.Invalid != 1 || p.Import.Duplicates != 1 {
				t.Fatal("progress not restored")
			}
			var page struct {
				Items []accountRefreshFailure
				More  bool
			}
			if json.Unmarshal(call("/api/accounts/import/history?id="+start.ID+"&page=6", s.handleImportHistory, "GET"), &page) != nil || len(page.Items) != 6 || page.More {
				t.Fatal("failure pagination lost records")
			}
			a, ok, _ := store.AccountByEmail("user0@example.com")
			if !ok {
				t.Fatal("account missing")
			}
			if err := store.updateObservedAccount(a, func(rows []Account) []Account { rows[0].Status = "disabled"; return rows }); err != nil {
				t.Fatal(err)
			}
			if other, ok, _ := store.AccountByEmail("user1@example.com"); !ok || other.Status == "disabled" {
				t.Fatal("cross-account update")
			}
			p.Done = false
			body, _ := json.Marshal(p)
			if _, err := store.db.Exec("UPDATE app_import_jobs SET updated=1,done=false,payload="+store.bind(1), string(body)); err != nil {
				t.Fatal(err)
			}
			var interrupted accountRefreshProgress
			if err := json.Unmarshal(call("/api/accounts/refresh/progress/"+start.ID, s.handleAccountsRefreshProgress, "GET"), &interrupted); err != nil || !interrupted.Done || interrupted.Import == nil || interrupted.Import.Error != importInterrupted {
				t.Fatal("progress poll missed interruption", err)
			}
			if !strings.Contains(string(call("/api/accounts/import/history", s.handleImportHistory, "GET")), "已中断") {
				t.Fatal("interruption not reported")
			}
			if err := store.persistImportProgress(p, nil); !errors.Is(err, errImportClosed) {
				t.Fatal("late heartbeat accepted after interruption", err)
			}
			recovered, err := readImportHistory(store.db.QueryRow("SELECT started,updated,payload FROM app_import_jobs WHERE done=TRUE AND id="+store.bind(1), p.ID))
			if err != nil || !recovered.Done || recovered.Import == nil || recovered.Import.Error != importInterrupted || recovered.Processed != p.Processed {
				t.Fatal("interruption was not persisted with original counts", err)
			}
			// The synchronous endpoint must commit the same history before returning.
			mixed := []map[string]string{records[0]}
			for range 201 {
				mixed = append(mixed, map[string]string{"email": "missing@example.com"})
			}
			raw, _ = json.Marshal(map[string]any{"accounts": mixed})
			var syncResult accountRefreshProgress
			if err := json.Unmarshal(call("/api/accounts/import?compact=1", s.handleAccountsImport, "POST"), &syncResult); err != nil || syncResult.ID == "" || syncResult.Total != 202 {
				t.Fatal("missing synchronous import summary", err)
			}
			s.accountRefreshJobs.discard(syncResult.ID)
			var saved accountRefreshProgress
			if err := json.Unmarshal(call("/api/accounts/refresh/progress/"+syncResult.ID, s.handleAccountsRefreshProgress, "GET"), &saved); err != nil || !saved.Done || saved.Import == nil || saved.Import.Invalid != 201 || saved.Total != syncResult.Total || saved.Failed != 202 || saved.Processed != saved.Total {
				t.Fatal("lost synchronous import history", err)
			}
			if err := json.Unmarshal(call("/api/accounts/import/history?id="+syncResult.ID+"&page=11", s.handleImportHistory, "GET"), &page); err != nil || len(page.Items) != 2 || page.More || page.Items[0].Account != "第 202 条" || page.Items[1].Account != "user0@example.com" {
				t.Fatal("invalid and runtime failure batches overlapped", err)
			}
		})
	}
}

func TestImportCheckpointRollsBackPartialFailureBatch(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	p := accountRefreshProgress{ID: uuid4(), Total: 102, Import: &accountImportProgress{}}
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := store.startImportHistory(tx, p, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`CREATE TRIGGER fail_last_chunk BEFORE INSERT ON app_import_failures
		WHEN NEW.position > 100 BEGIN SELECT RAISE(ABORT, 'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	p.Processed, p.Failed, p.Done = p.Total, p.Total, true
	if err := store.persistImportProgress(p, make([]accountRefreshFailure, p.Failed)); err == nil {
		t.Fatal("failed batch unexpectedly committed")
	}
	var n int
	saved, err := readImportHistory(store.db.QueryRow("SELECT started,updated,payload FROM app_import_jobs WHERE done=FALSE"))
	if err != nil || saved.Done || saved.Processed != 0 {
		t.Fatal("progress advanced without its failure records", err)
	}
	if err := store.db.QueryRow("SELECT COUNT(*) FROM app_import_failures").Scan(&n); err != nil || n != 0 {
		t.Fatal("partial failure batch committed", err)
	}
}

func TestFailedImportPreservesRecoveryAndSharedTokenPeer(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	s.logSvc = &logService{store: s.store}
	first, peer := "first@example.com", "peer@example.com"
	if err := s.store.SaveAccounts([]Account{
		{Email: &first, AccessToken: "shared", Status: "abnormal"},
		{Email: &peer, AccessToken: "shared", Status: "abnormal"},
	}); err != nil {
		t.Fatal(err)
	}
	s.register.cfg.RecoveryEmails = []registerRecoveryEmail{{Email: first}, {Email: peer}}
	s.accountLoginClientFactory = func(context.Context, Account) (*UpstreamClient, error) {
		return nil, errors.New("fixture failure")
	}
	r := httptest.NewRequest("POST", "/api/accounts/import?compact=1", strings.NewReader(`{"accounts":[{"email":"first@example.com","access_token":"shared"}]}`))
	r.Header.Set("Authorization", "Bearer admin-key")
	w := httptest.NewRecorder()
	s.handleAccountsImport(w, r)
	rows := s.store.LoadAccounts()
	if w.Code != 200 || len(rows) != 2 {
		t.Fatalf("import status=%d rows=%d", w.Code, len(rows))
	}
	for _, row := range rows {
		if row.Status != "abnormal" || row.RegistrationCompleted || !s.register.hasRecoveryEmail(ptrString(row.Email)) {
			t.Fatal("failed replacement changed recovery state")
		}
	}
}

func TestAsyncImportReturnsBeforeRefreshAndFinishesMerge(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	s.logSvc = &logService{store: s.store}
	email := "existing@example.com"
	if err := s.store.SaveAccounts([]Account{{Email: &email, AccessToken: "old"}}); err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	defer func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	}()
	s.accountLoginClientFactory = func(ctx context.Context, a Account) (*UpstreamClient, error) {
		if a.AccessToken == "test-private" {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-gate:
			}
		}
		return nil, errors.New("upstream failure test-private")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest("POST", "/api/accounts/import?async=1", strings.NewReader(`{"tokens":["other","other"],"accounts":[{"email":"existing@example.com","access_token":"test-private"}]}`)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer admin-key")
	rec := httptest.NewRecorder()
	returned := make(chan struct{})
	go func() { s.handleAccountsImport(rec, req); close(returned) }()
	select {
	case <-returned:
	case <-time.After(3 * time.Second):
		t.Fatal("import waited for blocked refresh")
	}
	cancel()
	var start accountRefreshProgress
	if rec.Code != 202 || json.Unmarshal(rec.Body.Bytes(), &start) != nil || start.ID == "" || start.Total != 2 || strings.Contains(rec.Body.String(), "test-private") {
		t.Fatal("invalid async response")
	}
	if rows := s.store.LoadAccounts(); len(rows) != 2 || rows[1].AccessToken != "other" {
		t.Fatal("new row not committed before return")
	}
	if a, ok, _ := s.store.AccountByEmail(email); !ok || a.AccessToken != "old" {
		t.Fatal("unverified replacement overwrote original account")
	}
	wait := func(done bool) accountRefreshProgress {
		t.Helper()
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			p, ok := s.accountRefreshJobs.get(start.ID)
			if ok && p.Done == done && p.Processed > 0 {
				return p
			}
		}
		t.Fatal("missing progress")
		return accountRefreshProgress{}
	}
	if p := wait(false); p.Processed != 1 || p.Import == nil || p.Import.Duplicates != 1 {
		t.Fatal("invalid intermediate counts")
	}
	close(gate)
	p := wait(true)
	raw, _ := json.Marshal(p)
	if p.Processed != 2 || p.Failed != 2 || p.Import.Merged != 0 || p.Import.Added != 1 || p.Import.Error != "" || strings.Contains(string(raw), "test-private") {
		t.Fatal("invalid final result")
	}
	if a, ok, _ := s.store.AccountByEmail(email); !ok || a.AccessToken != "old" {
		t.Fatal("failed refresh replaced existing account")
	}
}

func TestMixedImportUsesEmailBeforeTokenFallback(t *testing.T) {
	rows, n := prepareAccountImports([]string{"same", "only"}, []map[string]any{
		{"email": " A@example.com ", "access_token": "same"},
		{"email": "b@example.com", "access_token": "same"},
		{"email": "a@example.com", "access_token": "rotated"},
	})
	if n != 2 || len(rows) != 3 || rows[1]["access_token"] != "rotated" || rows[2]["email"] != "b@example.com" {
		t.Fatal("mixed import did not retain one row per email")
	}
}

func TestImportDeduplicatesByEmailNotToken(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	s.logSvc = &logService{store: s.store}
	email := "owner@example.com"
	if err := s.store.SaveAccounts([]Account{{AccessToken: "original", Email: &email, Status: "disabled"}}); err != nil {
		t.Fatal(err)
	}
	original := s.store.LoadAccounts()[0]
	body := `{"accounts":[{"access_token":"a","email":"A@example.com"},{"access_token":"original","email":" a@example.com "},{"access_token":"original","email":"OWNER@example.com"}]}`
	for range 2 {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequest(http.MethodPost, "/api/accounts", strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer admin-key")
		res := httptest.NewRecorder()
		s.handleAccounts(res, req)
		items := s.store.LoadAccounts()
		var result struct {
			Duplicates int `json:"duplicates"`
		}
		if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &result) != nil || result.Duplicates != 1 || len(items) != 2 || items[0].ID != original.ID || items[0].Status != "disabled" || ptrString(items[0].Email) != email || ptrString(items[1].Email) != "a@example.com" || items[1].AccessToken != "original" {
			t.Fatalf("email import status=%d rows=%d", res.Code, len(items))
		}
	}
	if _, _, err := s.store.resolveAccount(Account{AccessToken: "original"}); !errors.Is(err, errImportChanged) {
		t.Fatal("ambiguous token resolved to a single account")
	}
}

func TestImportKeepsHistoricalRowsAndRestrictedStatus(t *testing.T) {
	email := "owner@example.com"
	for _, status := range []AccountStatus{AccountDisabled, AccountBanned} {
		rows := []Account{
			{ID: 1, Email: &email, AccessToken: "before", Status: status},
			{ID: 2, Email: &email, AccessToken: "history", Status: "abnormal"},
			{ID: 3, Email: &email, AccessToken: "new", Status: "active"},
		}
		got, n := mergeImportedEmails(rows, 2, false)
		if n != 1 || len(got) != 2 || got[0].ID != 1 || got[0].Status != status || got[1].AccessToken != "history" {
			t.Fatalf("unexpected merge for %s", status)
		}
	}
}

func TestNormalizeNestedAccountImport(t *testing.T) {
	for _, mode := range []string{"web", "codex"} {
		t.Run(mode, func(t *testing.T) {
			record := map[string]any{
				"auth_mode": mode, "email": "fixture@example.com", "password": "fixture-password", "mfa_secret": "fixture-secret",
				"tokens":      map[string]any{"access_token": "at", "refresh_token": "rt", "id_token": "id"},
				"credentials": map[string]any{"access_token": "at", "client_id": "client", "chatgpt_user_id": "user", "chatgpt_account_id": "account", "expires_at": "2026-12-01T00:00:00Z", "group_id": "remote-group", "proxy": "remote-proxy"},
			}
			normalized := normalizeAccountImportRecord(record)
			account := accountFromRecord(strAny(normalized["access_token"], ""), "web", normalized)
			if account.SourceType != mode || account.AccessToken != "at" || ptrString(account.RefreshToken) != "rt" || ptrString(account.IDToken) != "id" || ptrString(account.UserID) != "user" || ptrString(account.AccountID) != "account" || ptrString(account.ClientID) != "client" || account.ExpiresAt != "2026-12-01T00:00:00Z" || ptrString(account.Password) != "fixture-password" || ptrString(account.MFASecret) != "fixture-secret" {
				t.Fatal("nested import lost credentials or source")
			}
			if account.GroupID != "" || account.Proxy != "" || record["access_token"] != nil || account.PasswordStatus == "confirmed" {
				t.Fatal("normalization modified input, applied remote assignments, or invented password confirmation")
			}
		})
	}
	flat := normalizeAccountImportRecord(map[string]any{"access_token": "top", "source_type": "web", "credentials": map[string]any{"access_token": "nested", "auth_mode": "codex"}})
	if flat["access_token"] != "top" || flat["source_type"] != "web" {
		t.Fatal("nested credentials overwrote explicit fields")
	}
}

func TestNormalizeSub2APIEnvelopeRecord(t *testing.T) {
	record := normalizeAccountImportRecord(map[string]any{
		"name": "sub2api@example.com",
		"type": "oauth",
		"credentials": map[string]any{
			"token":         "sub2api-access",
			"refresh_token": "sub2api-refresh",
		},
	})
	account := accountFromRecord(strAny(record["access_token"], ""), "web", record)
	if record["access_token"] != "sub2api-access" || record["email"] != "sub2api@example.com" || ptrString(account.RefreshToken) != "sub2api-refresh" {
		t.Fatalf("Sub2API credentials were not normalized: %#v", record)
	}
	if account.Type != "free" {
		t.Fatalf("credential type was treated as plan: %q", account.Type)
	}
}

func TestStandaloneExportCredentialsRoundTrip(t *testing.T) {
	for _, mode := range []authBatchMode{authBatchModeWeb, authBatchModeCodex} {
		t.Run(string(mode), func(t *testing.T) {
			s := pendingRecoveryTestServer(t)
			s.logSvc = &logService{store: s.store}
			credential := CodexAuthCredential{Email: "fixture@example.com", Password: "fixture-password", MFASecret: "fixture-mfa-secret"}
			id, err := s.codexAuthJobs.create([]CodexAuthCredential{credential, credential}, mode)
			if err != nil {
				t.Fatal(err)
			}
			result := &codexAuthExport{AuthMode: string(mode), Email: credential.Email, Tokens: map[string]string{"access_token": "fixture-at", "refresh_token": "fixture-rt", "id_token": "fixture-id"}, Credentials: map[string]string{"client_id": "fixture-client", "expires_at": "2026-12-01T00:00:00Z"}}
			s.codexAuthJobs.update(id, 0, codexAuthBatchItem{Index: 1, Email: credential.Email, Status: "success", Export: result, Credential: &credential})
			s.codexAuthJobs.update(id, 1, codexAuthBatchItem{Index: 2, Status: "failed", Export: result, Credential: &credential})
			s.codexAuthJobs.finish(id)
			req := httptest.NewRequest(http.MethodGet, "/api/codex-auth/batch/"+id+"/export", nil)
			req.Header.Set("Authorization", "Bearer admin-key")
			response := httptest.NewRecorder()
			s.handleCodexAuthBatchExport(response, req)
			fileNameOK := response.Header().Get("Content-Disposition") == `attachment; filename="web-sub2api.json"`
			if mode == authBatchModeCodex {
				fileNameOK = regexp.MustCompile(`^attachment; filename="codex-sub2api-[0-9]{13}\.json"$`).MatchString(response.Header().Get("Content-Disposition"))
			}
			if response.Code != http.StatusOK || !fileNameOK || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("export failed or used incorrect mode filename")
			}
			var records []map[string]any
			if err := json.Unmarshal(response.Body.Bytes(), &records); err != nil || len(records) != 1 {
				t.Fatal("export must contain only successful accounts")
			}
			if records[0]["password"] != credential.Password || records[0]["mfa_secret"] != credential.MFASecret {
				t.Fatal("download omitted input password or MFA secret")
			}
			progressReq := httptest.NewRequest(http.MethodGet, "/api/codex-auth/batch/"+id, nil)
			progressReq.Header.Set("Authorization", "Bearer admin-key")
			progress := httptest.NewRecorder()
			s.handleCodexAuthBatchProgress(progress, progressReq)
			for _, secret := range []string{credential.Password, credential.MFASecret, "fixture-at", "fixture-rt"} {
				if strings.Contains(progress.Body.String(), secret) {
					t.Fatal("progress endpoint exposed export credentials")
				}
			}
			// Cancel only the profile refresh to verify persistence without any
			// real upstream request or use of the supplied user's credentials.
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			body, _ := json.Marshal(map[string]any{"account_records": records})
			for range 2 {
				importReq := httptest.NewRequest(http.MethodPost, "/api/accounts", strings.NewReader(string(body))).WithContext(ctx)
				importReq.Header.Set("Authorization", "Bearer admin-key")
				imported := httptest.NewRecorder()
				s.handleAccounts(imported, importReq)
				if imported.Code != http.StatusOK {
					t.Fatalf("nested account import status=%d", imported.Code)
				}
			}
			accounts := s.store.LoadAccounts()
			if len(accounts) != 1 || accounts[0].AccessToken != "fixture-at" || accounts[0].SourceType != string(mode) || ptrString(accounts[0].Password) != credential.Password || ptrString(accounts[0].MFASecret) != credential.MFASecret || ptrString(accounts[0].RefreshToken) != "fixture-rt" || accounts[0].ExpiresAt != "2026-12-01T00:00:00Z" {
				t.Fatal("export/import round trip lost credentials or created duplicates")
			}
		})
	}
}

func TestSub2APIImportEndpointIsIdempotent(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	s.logSvc = &logService{store: s.store}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	body := `{"data":{"type":"sub2api-data","version":1,"accounts":[{"name":"sub2api@example.com","platform":"openai","type":"oauth","credentials":{"token":"sub2api-at","refresh_token":"sub2api-rt"}}]}}`
	for range 2 {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/data", strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer admin-key")
		response := httptest.NewRecorder()
		s.handleAccountsImport(response, req)
		if response.Code != http.StatusOK {
			t.Fatalf("Sub2API import status=%d body=%s", response.Code, response.Body.String())
		}
	}
	accounts := s.store.LoadAccounts()
	if len(accounts) != 1 || accounts[0].AccessToken != "sub2api-at" || ptrString(accounts[0].Email) != "sub2api@example.com" || ptrString(accounts[0].RefreshToken) != "sub2api-rt" {
		t.Fatalf("Sub2API import was not normalized/idempotent: %+v", accounts)
	}
}
