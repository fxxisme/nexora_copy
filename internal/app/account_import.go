package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

var errImportChanged = errors.New("账号已变更，本次更新未写入")
var errImportIdentity = errors.New("邮箱与账号身份不一致")
var errImportNoEmail = errors.New("未识别到有效邮箱，请核对账号后重新导入")

type importWork struct {
	id          string
	started     time.Time
	maxTargetID int64
	targetID    int64
	targetEmail string
	refreshedAt string
	retried     bool
}

type verifiedImportRow struct {
	id          int64
	email       string
	refreshedAt string
}

func (w *importWork) jobID() string {
	if w == nil {
		return ""
	}
	return w.id
}

func releaseImportHold(a *Account) {
	if a.ImportPendingStatus == "" {
		return
	}
	if a.Status != AccountDisabled && a.Status != AccountBanned {
		a.Status = a.ImportPendingStatus
	}
	a.ImportPendingStatus, a.ImportReceipt, a.LastError = "", "", ""
}

// A receipt identifies one unresolved submission, never a serving account.
// File names are transport metadata and may change when a user retries.
func pendingImportReceipt(source string, record map[string]any) string {
	data := make(map[string]any, len(record))
	for k, v := range record {
		if k != "cpa_file_name" {
			data[k] = v
		}
	}
	encoded, _ := json.Marshal(data)
	return hashKey("pending-import:" + source + ":" + string(encoded))
}

func importRowKey(a Account) string {
	if a.Email == nil && a.ImportReceipt != "" {
		return "pending:" + a.ImportReceipt
	}
	return accountRowKey(a)
}

func (s *Store) pendingReceiptFilter(receipts []string, pos int) (string, string) {
	data, _ := json.Marshal(receipts)
	selection := "SELECT value FROM json_each(?)"
	if s.backend == "postgres" {
		selection = "SELECT json_array_elements_text(" + s.bind(pos) + "::json)"
	}
	return "email IS NULL AND import_pending_status<>'' AND import_receipt<>'' AND import_receipt IN (" + selection + ")", string(data)
}

// Hold the registration lock before the account transaction, as deletion does.
// Clearing a checkpoint must commit with the retained account, or not at all.
func (s *Server) finishImportRecovery(jobID string, started time.Time, successful []verifiedImportRow) error {
	if s.register == nil || len(successful) == 0 {
		return nil
	}
	s.register.mu.Lock()
	defer s.register.mu.Unlock()
	tx, err := s.store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockCollectionRows(s.store, tx, "accounts"); err != nil {
		return err
	}
	doc, err := s.store.registerDocumentTx(tx, s.register.cfg)
	if err != nil {
		return err
	}
	cfg := doc.cfg
	recovery := registerRecoveryStatesFrom(cfg)
	// A repair started while the import was in flight owns its new checkpoint.
	excludeNewer := func(email, updated string) {
		if at, err := parseAccountTime(updated); err == nil && !started.IsZero() && at.After(started) {
			delete(recovery, normalizeAccountEmail(email))
		}
	}
	for _, p := range cfg.PendingPasswords {
		excludeNewer(p.Email, p.UpdatedAt)
	}
	for _, p := range cfg.RecoveryEmails {
		excludeNewer(p.Email, p.UpdatedAt)
	}
	versions := make(map[int64]verifiedImportRow)
	var ids []int64
	for _, a := range successful {
		if _, ok := recovery[a.email]; ok {
			versions[a.id] = a
			ids = append(ids, a.id)
		}
	}
	passwords, complete := map[string]bool{}, map[string]bool{}
	if len(ids) > 0 {
		data, _ := json.Marshal(ids)
		filter := "WHERE id IN (SELECT value FROM json_each(?)) ORDER BY id"
		if s.store.backend == "postgres" {
			filter = "WHERE id IN (SELECT json_array_elements_text($1::json)::bigint) ORDER BY id FOR UPDATE"
		}
		rows, err := readAccountRecords(tx, filter, string(data))
		if err != nil {
			return err
		}
		for i := range rows {
			a := &rows[i]
			email := accountEmailKey(a.Email)
			version := versions[a.ID]
			if email != version.email || a.LastRefreshAt == "" || a.LastRefreshAt != version.refreshedAt || a.ImportPendingStatus != "" {
				continue
			}
			before := *a
			markRegisteredRecoveryAccounts(rows[i:i+1], recovery)
			if err := s.store.writeAccountTx(tx, before, *a); err != nil {
				return err
			}
			if a.PasswordStatus == "confirmed" && ptrString(a.Password) != "" {
				passwords[email] = true
				complete[email] = a.MFAStatus == "enabled" && ptrString(a.MFASecret) != ""
			}
		}
	}
	if len(passwords) != 0 {
		cfg.PendingPasswords = slices.DeleteFunc(cfg.PendingPasswords, func(p registerPendingPassword) bool { return passwords[normalizeAccountEmail(p.Email)] })
		cfg.RecoveryEmails = slices.DeleteFunc(cfg.RecoveryEmails, func(p registerRecoveryEmail) bool { return complete[normalizeAccountEmail(p.Email)] })
		if err := s.store.saveRecoveryTx(tx, doc, cfg); err != nil {
			return err
		}
	}
	if err := s.store.checkImportOpen(tx, jobID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.register.cfg.PendingPasswords, s.register.cfg.RecoveryEmails = cfg.PendingPasswords, cfg.RecoveryEmails
	return nil
}

func (s *Server) previewImports(w http.ResponseWriter, r *http.Request, batch accountImportBatch, invalid []accountRefreshFailure) {
	emails := []string{}
	var receipts []string
	for _, a := range batch.items {
		if a.Email != nil {
			emails = append(emails, accountEmailKey(a.Email))
		} else {
			receipts = append(receipts, a.ImportReceipt)
		}
	}
	filter, arg := s.store.accountEmailPredicate(emails)
	args := []any{arg}
	if len(receipts) != 0 {
		receiptFilter, data := s.store.pendingReceiptFilter(receipts, 2)
		filter += " OR (" + receiptFilter + ")"
		args = append(args, data)
	}
	rows, err := s.store.db.QueryContext(r.Context(), "SELECT email,import_receipt FROM app_account_records"+filter, args...)
	if err != nil {
		writeErr(w, 500, "读取预览失败")
		return
	}
	defer rows.Close()
	known := map[string]bool{}
	for rows.Next() {
		var item Account
		if err := rows.Scan(&item.Email, &item.ImportReceipt); err != nil {
			writeErr(w, 500, "读取预览失败")
			return
		}
		known[importRowKey(item)] = true
	}
	if rows.Err() != nil {
		writeErr(w, 500, "读取预览失败")
		return
	}
	unknown := 0
	for _, a := range batch.items {
		if a.Email == nil {
			unknown++
		}
		if known[importRowKey(a)] {
			batch.summary.Existing++
		} else {
			batch.summary.Added++
		}
	}
	writeJSON(w, 200, map[string]any{"summary": batch.summary, "unknown": unknown, "errors": invalid[:min(10, len(invalid))]})
}

func validateImportRows(tokens []string, records []map[string]any) ([]map[string]any, []accountRefreshFailure) {
	var valid []map[string]any
	var invalid []accountRefreshFailure
	input := make([]map[string]any, 0, len(tokens)+len(records))
	for _, t := range tokens {
		input = append(input, map[string]any{"access_token": t})
	}
	for i, raw := range append(input, records...) {
		row := normalizeAccountImportRecord(raw)
		token := strings.TrimSpace(strAny(row["access_token"], ""))
		email := normalizeAccountEmail(strAny(row["email"], ""))
		reason := ""
		if token == "" {
			reason = "缺少访问令牌"
		}
		if rawStatus, ok := row["status"]; ok {
			status, isString := rawStatus.(string)
			if !isString || !AccountStatus(status).valid() {
				reason = "账号状态无效"
			}
		}
		for _, value := range []string{token, strAny(row["id_token"], "")} {
			claim := normalizeAccountEmail(codexTokenMetadata(value, "")["email"])
			if claim == "" {
				continue
			}
			if email != "" && claim != email {
				reason = errImportIdentity.Error()
				break
			}
			email = claim
		}
		if email != "" && !validAccountEmail(email) {
			reason = "邮箱格式错误"
		}
		if reason != "" {
			invalid = append(invalid, accountRefreshFailure{Account: fmt.Sprintf("第 %d 条", i+1), Error: reason})
			continue
		}
		if email != "" {
			row["email"] = email
		}
		valid = append(valid, row)
	}
	return valid, invalid
}

func (s *Server) verifyReplacement(ctx context.Context, before, candidate Account, work *importWork) error {
	release, err := s.acquireAccountRefreshSlot(ctx)
	if err != nil {
		return err
	}
	defer release()
	client, err := s.newAccountLoginClient(ctx, candidate)
	if err != nil {
		return err
	}
	info, err := client.GetUserInfo(ctx)
	if err != nil {
		return err
	}
	if email := accountEmailKey(info.Email); !validAccountEmail(email) {
		return errImportNoEmail
	} else if email != accountEmailKey(candidate.Email) {
		return errImportIdentity
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	mergeRefreshedAccount(&candidate, info)
	candidate.LastRefreshAt, candidate.LastRefreshError, candidate.RefreshFailures = nowISO(), "", 0
	written := false
	err = s.store.updateAccountRecord("id", before.ID, func(rows []Account) []Account {
		a := rows[0]
		if a.AccessToken != before.AccessToken || ptrString(a.UpdatedAt) != ptrString(before.UpdatedAt) || accountEmailKey(a.Email) != accountEmailKey(before.Email) {
			return rows
		}
		rows[0] = candidate
		written = true
		return rows
	}, work.id)
	if err != nil {
		return err
	}
	if !written {
		return errImportChanged
	}
	work.refreshedAt = candidate.LastRefreshAt
	return nil
}

func (s *Server) mergeDiscoveredEmail(observed, info Account) error {
	return s.mergeDiscoveredEmailForJob(observed, info, nil)
}

func (s *Server) mergeDiscoveredEmailForJob(observed, info Account, work *importWork) error {
	updated := false
	mergedInto := map[int64]int64{}
	err := s.store.mutateAccountSet([]int64{observed.ID}, []string{accountEmailKey(info.Email)}, nil, func(items []Account) []Account {
		src, dst := -1, -1
		for i, a := range items {
			if a.ID == observed.ID && a.AccessToken == observed.AccessToken && a.Email == nil && a.Status == observed.Status && a.LastRefreshAt == observed.LastRefreshAt && ptrString(a.UpdatedAt) == ptrString(observed.UpdatedAt) {
				src = i
			}
			if accountEmailKey(a.Email) == accountEmailKey(info.Email) {
				dst = i
			}
		}
		if src < 0 {
			return items
		}
		if dst >= 0 && work != nil {
			// The destination was unknown at submission. Never replace a row
			// created or modified after this import took its snapshot.
			changed, _ := parseAccountTime(ptrString(items[dst].UpdatedAt))
			if !work.started.IsZero() && (items[dst].ID > work.maxTargetID || changed.After(work.started)) {
				return items
			}
		}
		releaseImportHold(&items[src])
		if items[src].Status == AccountAbnormal && items[src].LastError == "导入待识别邮箱" {
			items[src].Status = AccountActive
			items[src].LastError = ""
		}
		target := src
		if dst >= 0 {
			mergedInto[observed.ID] = items[dst].ID
			releaseImportHold(&items[dst])
			// Merge credentials first. Apply the quota observation once, against
			// the retained row's own baseline, counters and reset window.
			incoming := items[src]
			incoming.Email = info.Email
			incoming.Quota, incoming.ImageQuotaUnknown = items[dst].Quota, items[dst].ImageQuotaUnknown
			incoming.RestoreAt, incoming.RateLimitedAt, incoming.RateLimitResetAt = nil, nil, nil
			incoming.LimitsProgress = nil
			if info.Type == "" {
				incoming.Type = items[dst].Type
			}
			if items[dst].Status == AccountLimited {
				incoming.Status = AccountLimited
			}
			pair, _ := mergeImportedEmails([]Account{items[dst], incoming}, 1, false)
			items[dst], target = pair[0], dst
		}
		mergeRefreshedAccount(&items[target], info)
		items[target].LastRefreshAt, items[target].LastRefreshError, items[target].RefreshFailures = nowISO(), "", 0
		if work != nil {
			work.refreshedAt = items[target].LastRefreshAt
		}
		updated = true
		if dst < 0 {
			return items
		}
		return append(items[:src], items[src+1:]...)
	}, func(tx *sql.Tx) error { return s.store.checkImportOpen(tx, work.jobID()) }, mergedInto)
	if err != nil {
		return err
	}
	if !updated {
		return errImportChanged
	}
	if work != nil {
		work.targetID = mergedInto[observed.ID]
		work.targetEmail = accountEmailKey(info.Email)
	}
	return nil
}

func prepareAccountImports(tokens []string, records []map[string]any) ([]map[string]any, int) {
	input := make([]map[string]any, 0, len(tokens)+len(records))
	for _, token := range tokens {
		input = append(input, map[string]any{"access_token": token})
	}
	input = append(input, records...)
	rows := make([]map[string]any, 0, len(input))
	positions := map[string]int{}
	namedTokens := map[string]bool{}
	duplicates := 0
	for _, raw := range input {
		rec := normalizeAccountImportRecord(raw)
		token := strings.TrimSpace(strAny(rec["access_token"], ""))
		if token == "" {
			continue
		}
		email := normalizeAccountEmail(strAny(rec["email"], ""))
		if email == "" {
			email = normalizeAccountEmail(codexTokenMetadata(token, strAny(rec["id_token"], ""))["email"])
		}
		key := "token:" + token
		if email != "" {
			namedTokens[token] = true
			key = "email:" + email
			rec["email"] = email
		}
		if i, ok := positions[key]; ok {
			duplicates++
			for k, v := range rows[i] {
				if _, exists := rec[k]; !exists {
					rec[k] = v
				}
			}
			rows[i] = rec
			continue
		}
		positions[key] = len(rows)
		rows = append(rows, rec)
	}
	out := rows[:0]
	for _, row := range rows {
		if normalizeAccountEmail(strAny(row["email"], "")) == "" && namedTokens[strAny(row["access_token"], "")] {
			duplicates++
			continue
		}
		out = append(out, row)
	}
	return out, duplicates
}

// Accept both flat CPA records and the nested tokens/credentials used by the
// standalone Web/Codex export. Keep explicit top-level fields authoritative.
func normalizeAccountImportRecord(record map[string]any) map[string]any {
	result := make(map[string]any, len(record))
	for key, value := range record {
		result[key] = value
	}
	credentials, _ := record["credentials"].(map[string]any)
	if credentials == nil {
		credentials, _ = record["credential"].(map[string]any)
	}
	tokens, _ := record["tokens"].(map[string]any)
	auth, _ := record["auth"].(map[string]any)
	for _, key := range []string{"access_token", "refresh_token", "id_token", "email", "client_id", "expires_at", "chatgpt_account_id", "chatgpt_user_id", "plan_type", "auth_mode", "password", "mfa_secret", "password_status", "mfa_status"} {
		values := []any{record[key]}
		if key == "access_token" {
			values = append(values, record["accessToken"], record["token"])
		}
		values = append(values, credentials[key], tokens[key], auth[key])
		if key == "access_token" {
			values = append(values, credentials["token"], tokens["token"], auth["token"])
		}
		for _, value := range values {
			if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
				result[key] = strings.TrimSpace(text)
				break
			}
		}
	}
	if strings.TrimSpace(strAny(result["source_type"], "")) == "" {
		if mode := strAny(result["auth_mode"], ""); mode == "web" || mode == "codex" {
			result["source_type"] = mode
		}
	}
	if strings.TrimSpace(strAny(result["user_id"], "")) == "" {
		if userID := strAny(result["chatgpt_user_id"], ""); userID != "" {
			result["user_id"] = userID
		}
	}
	if strings.TrimSpace(strAny(result["email"], "")) == "" {
		// Sub2API commonly puts the mailbox in name when exporting an OAuth
		// account. Preserve it for email-keyed idempotent merges if it is an
		// email address; normal display names are ignored.
		name := strings.TrimSpace(strAny(result["name"], ""))
		if strings.Contains(name, "@") {
			result["email"] = name
		}
	}
	return result
}
