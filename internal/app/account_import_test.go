package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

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
