package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	"github.com/joho/godotenv"
)

// Opt in with one authorized email. This test only reads that account from the
// database, creates its own login session, and never calls the running server.
// Passwords, TOTP secrets, cookies, callback values and tokens stay in memory.
func TestLivePasswordMFAOAuth(t *testing.T) {
	email := strings.TrimSpace(os.Getenv("NEXORA_LIVE_OAUTH_EMAIL"))
	if email == "" {
		t.Skip("set NEXORA_LIVE_OAUTH_EMAIL for one authorized login")
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal("resolve project root")
	}
	env, err := godotenv.Read(filepath.Join(root, ".env"))
	if err != nil {
		t.Fatal("read database configuration")
	}
	dsn := firstNonEmpty(os.Getenv("DATABASE_URL"), env["DATABASE_URL"])
	if !strings.HasPrefix(dsn, "postgres") {
		t.Fatal("live login expects the configured PostgreSQL store")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal("open read-only database connection")
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal("start read-only database transaction")
	}
	defer tx.Rollback()
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT payload FROM app_accounts WHERE lower(payload::jsonb->>'email') = lower($1) LIMIT 1`, email).Scan(&raw)
	if err != nil {
		t.Fatal("selected account not found in database")
	}
	var account Account
	if json.Unmarshal([]byte(raw), &account) != nil || ptrString(account.Password) == "" || ptrString(account.MFASecret) == "" {
		t.Fatal("selected account must have saved password and 2FA")
	}
	_ = tx.Rollback()
	cfg, err := loadConfig(filepath.Join(root, "config.json"))
	if err != nil {
		t.Fatal("load login configuration")
	}
	getter := func() (string, error) {
		if bin := findCurlBinaryInDir(filepath.Join(root, "data", "bin", "curl-impersonate")); bin != "" {
			return bin, nil
		}
		return "", errors.New("local curl binary unavailable; downloads disabled in live test")
	}
	session, err := newRegisterSession(cfg.Proxy, 45, getter)
	if err != nil {
		t.Fatal("create private login session")
	}
	defer session.close()
	observe := func(path string, status int, body []byte) {
		t.Logf("HTTP %s status=%d", path, status)
		if path != "/api/accounts/password/verify" && path != "/api/accounts/mfa/verify" {
			return
		}
		var payload map[string]any
		if json.Unmarshal(body, &payload) != nil {
			return
		}
		callback, code := oauthContinueURLFromPayload(payload)
		t.Logf("auth response: page=%s callback=%s code_present=%t", registerPayloadPageType(payload), liveOAuthURLSummary(callback), code != "")
	}
	if session.curl != nil {
		session.curl = &liveOAuthObserver{next: session.curl, observe: observe}
	}
	base := session.client.Transport
	session.client.Transport = mfaRoundTripper(func(req *http.Request) (*http.Response, error) {
		resp, err := base.RoundTrip(req)
		if err == nil {
			body, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			resp.Body = io.NopCloser(bytes.NewReader(body))
			if readErr == nil {
				observe(req.URL.Path, resp.StatusCode, body)
			}
		}
		return resp, err
	})
	ctx = context.WithValue(ctx, accountRepairProgressKey{}, func(stage string) { t.Log(stage) })
	tokens, err := session.loginWithPassword(ctx, email, ptrString(account.Password), ptrString(account.MFASecret))
	if err != nil {
		message := redactCodexAuthError(err, CodexAuthCredential{Password: ptrString(account.Password), MFASecret: ptrString(account.MFASecret)})
		// Transport errors can contain authorization query parameters.
		message = regexp.MustCompile(`https?://[^\s"<>]+`).ReplaceAllString(message, "<url-redacted>")
		t.Fatal(message)
	}
	access := strAny(tokens["access_token"], "")
	meta := codexTokenMetadata(access, strAny(tokens["id_token"], ""))
	if access == "" || (meta["email"] != "" && !strings.EqualFold(meta["email"], email)) {
		t.Fatal("token missing or identity does not match selected account")
	}
	t.Logf("login complete: password_confirmed=%t access_token_present=%t refresh_token_present=%t", session.passwordConfirmed, access != "", strAny(tokens["refresh_token"], "") != "")
}

type liveOAuthObserver struct {
	next    upstreamHTTPDoer
	observe func(string, int, []byte)
}

func (o *liveOAuthObserver) Do(req *fhttp.Request) (*fhttp.Response, error) {
	resp, err := o.next.Do(req)
	if err == nil {
		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(body))
		if readErr == nil {
			o.observe(req.URL.Path, resp.StatusCode, body)
		}
	}
	return resp, err
}

func liveOAuthURLSummary(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "unparseable"
	}
	keys := make([]string, 0, len(u.Query()))
	for key := range u.Query() {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return u.Host + u.Path + " query_keys=" + strings.Join(keys, ",")
}
