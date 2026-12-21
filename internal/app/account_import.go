package app

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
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
	formatErrors := 0
	for _, row := range invalid {
		if row.Code == "invalid_format" {
			formatErrors++
		}
	}
	writeJSON(w, 200, map[string]any{"summary": batch.summary, "unknown": unknown, "unidentified_email": unknown,
		"format_errors": formatErrors, "identity_conflicts": len(invalid) - formatErrors, "errors": invalid[:min(10, len(invalid))]})
}

// Opaque credentials need a profile lookup. Reject malformed JWT payloads
// locally without attempting to infer identity from broken claims.
func invalidImportToken(token string) bool {
	if strings.IndexFunc(token, unicode.IsSpace) >= 0 {
		return true
	}
	if strings.Count(token, ".") != 2 && !strings.HasPrefix(token, "eyJ") {
		return false
	}
	parts := strings.Split(token, ".")
	return len(parts) != 3 || parts[0] == "" || parts[2] == "" || tokenClaims(token) == nil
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
		token, _ := row["access_token"].(string)
		token = strings.TrimSpace(token)
		rawEmail, emailIsString := row["email"].(string)
		email := normalizeAccountEmail(rawEmail)
		reason := ""
		if token == "" {
			reason = "缺少访问令牌"
		} else if invalidImportToken(token) || invalidImportToken(strAny(row["id_token"], "")) {
			reason = "令牌格式错误"
		} else if (row["email"] != nil && !emailIsString) || (email != "" && !validAccountEmail(email)) {
			reason = "邮箱格式错误"
		}
		if rawStatus, ok := row["status"]; ok {
			status, isString := rawStatus.(string)
			if !isString || !AccountStatus(status).valid() {
				reason = "账号状态无效"
			}
		}
		for _, value := range []string{token, strAny(row["id_token"], "")} {
			if reason != "" {
				break
			}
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
			code := "invalid_format"
			if reason == errImportIdentity.Error() {
				code = "identity_conflict"
			}
			invalid = append(invalid, accountRefreshFailure{Account: fmt.Sprintf("第 %d 条", i+1), Error: reason, Code: code})
			continue
		}
		if email != "" {
			row["email"] = email
		}
		valid = append(valid, row)
	}
	return valid, invalid
}

// Resolve metadata before the write transaction. A quota snapshot does not
// include the profile or plan, so fill missing fields from the selected token.
func accountFromImportRecord(source string, rec map[string]any) Account {
	token := strAny(rec["access_token"], "")
	meta := codexTokenMetadata(token, strAny(rec["id_token"], ""))
	if source == "" && strAny(rec["source_type"], "") == "" && !strings.EqualFold(strAny(rec["export_type"], ""), "codex") && !strings.EqualFold(strAny(rec["type"], ""), "codex") {
		switch firstNonEmpty(strAny(rec["client_id"], ""), meta["client_id"]) {
		case codexOAuthClientID:
			rec["source_type"] = "codex"
		case webOAuthClientID:
			rec["source_type"] = "web"
		}
	}
	a := accountFromRecord(token, firstNonEmpty(source, "web"), rec)
	if client := meta["client_id"]; a.ClientID == nil &&
		((client == codexOAuthClientID && a.SourceType == "codex") || (client == webOAuthClientID && a.SourceType == "web")) {
		a.ClientID = &client
	}
	if rec["quota"] == nil {
		a.ImageQuotaUnknown = true
	}
	workspace := strings.TrimSpace(meta["chatgpt_account_id"])
	if a.AccountID == nil && workspace != "" {
		a.AccountID = &workspace
	}
	if user := strings.TrimSpace(meta["chatgpt_user_id"]); a.UserID == nil && user != "" {
		a.UserID = &user
	}
	if plan := strings.TrimSpace(meta["plan_type"]); plan != "" && ptrString(a.AccountID) == workspace && !explicitImportPlan(rec) {
		a.Type = normalizeAccountType(plan)
		if a.Email != nil {
			// Keep the plan on a same-email merge as well as on first insert.
			rec["plan_type"] = a.Type
		}
	}
	// Opaque tokens without a supplied email cannot participate in email
	// deduplication until the profile lookup identifies them.
	if a.Email == nil {
		a.ImportReceipt = pendingImportReceipt(a.SourceType, rec)
		a.ImportPendingStatus = a.Status
		if !a.Status.protected() {
			a.Status = AccountAbnormal
		}
		a.LastError = "导入待识别邮箱"
	}
	return a
}

func explicitImportPlan(rec map[string]any) bool {
	if strings.TrimSpace(strAny(rec["plan_type"], "")) != "" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(strAny(rec["type"], ""))) {
	case "", "oauth", "setup-token", "apikey", "codex":
		return false
	}
	return true
}

func replaceImportedCredentials(cur *Account, incoming Account, rec map[string]any, explicitSource bool) {
	releaseImportHold(cur)
	status, reason := cur.Status, cur.StatusReason
	if ptrString(cur.AccountID) != "" && strAny(rec["account_id"], "") == "" && strAny(rec["chatgpt_account_id"], "") == "" {
		// An inferred default workspace and its plan cannot replace a selection.
		if incoming.AccountID != nil && ptrString(cur.AccountID) != ptrString(incoming.AccountID) {
			incoming.Type = cur.Type
		}
		incoming.AccountID = nil
	}
	if cur.AccessToken != incoming.AccessToken {
		cur.AccessToken = incoming.AccessToken
		cur.ExpiresAt = nil
		if status == AccountAbnormal && (reason == reasonAuth || reason == reasonOAuthClient) {
			cur.finishAuthorization()
			cur.ImageQuotaUnknown = true
		}
	}
	if until, err := parseAccountTime(firstNonEmpty(ptrString(cur.RateLimitResetAt), ptrString(cur.RestoreAt))); status == AccountLimited && err == nil && until.After(time.Now()) {
		// Exports can carry an older quota window than the live account.
		incoming.RestoreAt, incoming.RateLimitResetAt, incoming.RateLimitedAt = nil, nil, nil
	}
	mergeImportedAccount(cur, incoming, rec, explicitSource)
	if status.protected() || ((status == AccountLimited || reason == reasonIdentity) && cur.Status == AccountActive) {
		cur.Status, cur.StatusReason = status, reason
	}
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
			if selected := ptrString(items[dst].AccountID); selected != "" {
				if firstNonEmpty(ptrString(incoming.AccountID), ptrString(info.AccountID)) != selected {
					info.Type, info.TrialCheckedAt = "", ""
				}
				incoming.AccountID = nil
			}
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
	// A blank or non-string RT is absent. In particular it must not shadow a
	// previous non-empty value when the batch is deduplicated by email.
	delete(result, "refresh_token")
	for _, key := range []string{"access_token", "refresh_token", "id_token", "email", "client_id", "expires_at", "account_id", "chatgpt_account_id", "chatgpt_user_id", "plan_type", "auth_mode", "password", "mfa_secret", "password_status", "mfa_status"} {
		values := []any{record[key]}
		if key == "access_token" {
			values = append(values, record["accessToken"], record["token"])
		} else if key == "refresh_token" {
			values = append(values, record["refreshToken"])
		} else if key == "account_id" {
			values = append(values, record["chatgpt_account_id"])
		}
		for _, nested := range []map[string]any{credentials, tokens, auth} {
			values = append(values, nested[key])
			switch key {
			case "access_token":
				values = append(values, nested["accessToken"])
			case "refresh_token":
				values = append(values, nested["refreshToken"])
			}
		}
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
