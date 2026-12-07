package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/mail"
	"sort"
	"strings"
	"time"
)

// Email is the stable management identity. Tokens are upstream credentials and
// must never be accepted as selectors, including on refresh-all endpoints.
func normalizeAccountEmail(email string) string { return strings.ToLower(strings.TrimSpace(email)) }
func validAccountEmail(email string) bool {
	email = strings.TrimSpace(email)
	parsed, err := mail.ParseAddress(email)
	return err == nil && parsed.Address == email && strings.Contains(email, "@")
}
func rejectAccountTokenSelectors(w http.ResponseWriter, body map[string]any) bool {
	for _, key := range []string{"access_token", "access_tokens", "tokens"} {
		if _, ok := body[key]; ok {
			writeErr(w, http.StatusBadRequest, "账号操作请使用 email 或 emails，不能使用令牌定位账号")
			return false
		}
	}
	return true
}
func readAccountEmail(w http.ResponseWriter, r *http.Request) (string, bool) {
	var body map[string]any
	if !readBody(w, r, &body) || !rejectAccountTokenSelectors(w, body) {
		return "", false
	}
	email, ok := body["email"].(string)
	if !ok || !validAccountEmail(email) {
		writeErr(w, 400, "email is required")
		return "", false
	}
	return normalizeAccountEmail(email), true
}

type accountEmailSelection struct {
	Emails       []string
	RetryBlocked bool
}

func readAccountEmailSelection(w http.ResponseWriter, r *http.Request, allowAll bool) (accountEmailSelection, bool) {
	var body map[string]any
	out := accountEmailSelection{}
	if !readBody(w, r, &body) || !rejectAccountTokenSelectors(w, body) {
		return out, false
	}
	if body == nil {
		writeErr(w, 400, "request body must be an object")
		return out, false
	}
	for key := range body {
		if key != "emails" && key != "retry_blocked" {
			writeErr(w, 400, "账号操作请使用 emails")
			return out, false
		}
	}
	if value, exists := body["retry_blocked"]; exists {
		var ok bool
		out.RetryBlocked, ok = value.(bool)
		if !ok {
			writeErr(w, 400, "retry_blocked must be a boolean")
			return out, false
		}
	}
	if raw, exists := body["emails"]; exists {
		values, ok := raw.([]any)
		if !ok {
			writeErr(w, 400, "emails must be an array")
			return out, false
		}
		seen := map[string]bool{}
		for _, value := range values {
			email, ok := value.(string)
			if !ok || !validAccountEmail(email) {
				writeErr(w, 400, "emails contains an invalid email")
				return out, false
			}
			email = normalizeAccountEmail(email)
			if !seen[email] {
				seen[email] = true
				out.Emails = append(out.Emails, email)
			}
		}
	} else if len(body) != 0 || !allowAll {
		writeErr(w, 400, "emails is required")
		return out, false
	}
	if len(out.Emails) == 0 && !allowAll {
		writeErr(w, 400, "emails is required")
		return out, false
	}
	return out, true
}
func (s *Server) accountByEmail(email string) *Account {
	key := normalizeAccountEmail(email)
	if key == "" {
		return nil
	}
	for _, account := range s.store.LoadAccounts() {
		if accountEmailKey(account.Email) == key {
			return &account
		}
	}
	return nil
}
func redactAccountManagementError(err error, account Account, proxy string) string {
	message := err.Error()
	for _, secret := range []string{account.AccessToken, ptrString(account.RefreshToken), ptrString(account.IDToken), ptrString(account.Password), ptrString(account.MFASecret), account.Proxy, proxy} {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, "[redacted]")
		}
	}
	return truncateText(message, 500)
}
func (s *Server) refreshAccountByEmail(ctx context.Context, snapshot Account) error {
	current := s.accountByEmail(ptrString(snapshot.Email))
	if current == nil {
		return errors.New("account not found")
	}
	if err := s.refreshAccountInfo(ctx, *current); err != nil {
		return errors.New(redactAccountManagementError(err, *current, s.cfg.Proxy))
	}
	return nil
}

// Hold recovery/MFA locks through deletion. An active repair must finish first;
// queued repairs recheck the email and cannot recreate a deleted pending record.
func (s *Server) deleteAccountsByEmail(ctx context.Context, emails []string) (int, error) {
	targets := map[string]bool{}
	for _, email := range emails {
		targets[normalizeAccountEmail(email)] = true
	}
	keys := make([]string, 0, len(targets))
	for email := range targets {
		keys = append(keys, email)
	}
	sort.Strings(keys)
	lockCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	releases := []func(){}
	defer func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}()
	for _, email := range keys {
		for _, locks := range []*accountOperationLocks{&s.accountRecoveryLocks, &s.accountMFALocks} {
			release, err := locks.acquire(lockCtx, accountOperationKey(email, ""))
			if err != nil {
				return 0, errors.New("所选账号正在修复或设置 2FA，请等待当前操作结束后删除")
			}
			releases = append(releases, release)
		}
	}
	cfg := RegisterConfig{}
	if s.register != nil {
		s.register.mu.Lock()
		defer s.register.mu.Unlock()
		cfg = s.register.snapshotLocked()
	}
	next, removed, err := s.store.deleteAccountEmails(targets, cfg)
	if err == nil && s.register != nil {
		s.register.cfg.PendingPasswords = next.PendingPasswords
		s.register.cfg.RecoveryEmails = next.RecoveryEmails
	}
	return removed, err
}

// Delete pool rows and registration credentials in one transaction, so deleted
// accounts cannot reappear in the abnormal list as orphaned pending records.
func (s *Store) deleteAccountEmails(targets map[string]bool, fallback RegisterConfig) (RegisterConfig, int, error) {
	next := fallback
	removed := map[string]bool{}
	err := replaceCollectionRows(s, accountRows, func(accounts []Account) []Account {
		out := make([]Account, 0, len(accounts))
		for _, account := range accounts {
			key := accountEmailKey(account.Email)
			if targets[key] {
				removed[key] = true
			} else {
				out = append(out, account)
			}
		}
		return out
	}, func(account Account) (string, error) {
		if account.AccessToken == "" {
			return "", errors.New("account access_token is required")
		}
		return hashKey(account.AccessToken), nil
	}, func(_, _ []Account, tx *sql.Tx) error {
		query := "SELECT payload FROM app_documents WHERE name = " + s.bind(1)
		if s.backend == "postgres" {
			query += " FOR UPDATE"
		}
		var raw string
		err := tx.QueryRow(query, "register.json").Scan(&raw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			if err = json.Unmarshal([]byte(raw), &next); err != nil {
				return err
			}
		}
		passwords := make([]registerPendingPassword, 0, len(next.PendingPasswords))
		for _, item := range next.PendingPasswords {
			key := normalizeAccountEmail(item.Email)
			if targets[key] {
				removed[key] = true
			} else {
				passwords = append(passwords, item)
			}
		}
		recovery := make([]registerRecoveryEmail, 0, len(next.RecoveryEmails))
		for _, item := range next.RecoveryEmails {
			key := normalizeAccountEmail(item.Email)
			if targets[key] {
				removed[key] = true
			} else {
				recovery = append(recovery, item)
			}
		}
		next.PendingPasswords = passwords
		next.RecoveryEmails = recovery
		next.Logs = nil
		for email := range targets {
			if _, err := tx.Exec("DELETE FROM app_documents WHERE name = "+s.bind(1), registerMFAEnrollmentDocument(email)); err != nil {
				return err
			}
		}
		data, err := json.Marshal(next)
		if err != nil {
			return err
		}
		_, err = tx.Exec("INSERT INTO app_documents (name,payload) VALUES ("+s.bind(1)+","+s.bind(2)+") ON CONFLICT (name) DO UPDATE SET payload=EXCLUDED.payload", "register.json", string(data))
		return err
	})
	if err != nil {
		return fallback, 0, err
	}
	return next, len(removed), nil
}
