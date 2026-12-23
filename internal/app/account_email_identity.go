package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/mail"
	"sort"
	"strconv"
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
	if account, ok, _ := s.store.AccountByEmail(key); ok {
		return &account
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
func (s *Server) refreshAccountByEmail(ctx context.Context, snapshot Account) (quotaOutcome, error) {
	if snapshot.ID <= 0 || accountEmailKey(snapshot.Email) == "" {
		return quotaNotChecked, errImportChanged
	}
	current, ok, err := s.store.AccountByID(snapshot.ID)
	if err != nil {
		return quotaNotChecked, errors.New("读取账号失败")
	}
	if !ok || accountEmailKey(current.Email) != accountEmailKey(snapshot.Email) {
		return quotaNotChecked, errors.New("account not found")
	}
	outcome, err := s.refreshAccountData(ctx, current, nil, nil, (*UpstreamClient).GetUserInfo, refreshManual)
	if err != nil {
		return quotaNotChecked, errors.New(redactAccountManagementError(err, current, s.cfg.Proxy))
	}
	return outcome, nil
}

// An unidentified row cannot be addressed by email. Restrict this exception
// to a single ID and check the email again under the row lock.
func (s *Server) handleDeleteUnidentifiedAccount(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if r.Method != http.MethodDelete {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/api/accounts/unidentified/"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "无效的账号 ID")
		return
	}
	removed := false
	err = s.store.UpdateAccountByID(id, func(rows []Account) []Account {
		if accountEmailKey(rows[0].Email) != "" || rows[0].ImageInflight > 0 {
			return rows
		}
		removed = true
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "删除未识别邮箱记录失败")
		return
	}
	if !removed {
		writeErr(w, http.StatusConflict, "记录已变更或正在使用，请刷新列表")
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"removed": 1})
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
		cfg = s.register.cfg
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
	emails := make([]string, 0, len(targets))
	for email := range targets {
		emails = append(emails, email)
	}
	err := s.mutateIdentities(nil, emails, func(accounts []Account) []Account {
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
	}, func(tx *sql.Tx) error {
		doc, err := s.registerDocumentTx(tx, fallback)
		if err != nil {
			return err
		}
		next = doc.cfg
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
		return s.saveRecoveryTx(tx, doc, next)
	})
	if err != nil {
		return fallback, 0, err
	}
	return next, len(removed), nil
}

type registerDocument struct {
	cfg    RegisterConfig
	raw    map[string]json.RawMessage
	exists bool
}

// Read under the account collection lock. Patch only the two checkpoint
// arrays, preserving unrelated settings and fields from other app versions.
func (s *Store) registerDocumentTx(tx *sql.Tx, fallback RegisterConfig) (registerDocument, error) {
	var doc registerDocument
	query := "SELECT payload FROM app_documents WHERE name='register.json'"
	if s.backend == "postgres" {
		query += " FOR UPDATE"
	}
	var data []byte
	err := tx.QueryRow(query).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		fallback.Logs = nil
		data, err = json.Marshal(fallback)
	} else {
		doc.exists = err == nil
	}
	if err != nil {
		return doc, err
	}
	if err := json.Unmarshal(data, &doc.cfg); err != nil {
		return doc, err
	}
	if err := json.Unmarshal(data, &doc.raw); err != nil {
		return doc, err
	}
	return doc, nil
}

func (s *Store) saveRecoveryTx(tx *sql.Tx, doc registerDocument, next RegisterConfig) error {
	if doc.raw == nil {
		return errors.New("invalid register document")
	}
	for key, values := range map[string]any{"pending_passwords": next.PendingPasswords, "recovery_emails": next.RecoveryEmails} {
		data, err := json.Marshal(values)
		if err != nil {
			return err
		}
		if string(data) == "null" || string(data) == "[]" {
			delete(doc.raw, key)
		} else {
			doc.raw[key] = data
		}
	}
	data, err := json.Marshal(doc.raw)
	if err != nil {
		return err
	}
	query := "UPDATE app_documents SET payload=" + s.bind(1) + " WHERE name='register.json'"
	if !doc.exists {
		// A concurrent first save must not be overwritten by the fallback.
		query = "INSERT INTO app_documents(name,payload) VALUES ('register.json'," + s.bind(1) + ")"
	}
	_, err = tx.Exec(query, string(data))
	return err
}
