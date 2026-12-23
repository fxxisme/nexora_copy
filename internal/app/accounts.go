package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// handleAccountsImport exposes a dedicated batch-import path while reusing
// the existing account import, refresh and email-deduplication pipeline.
func (s *Server) handleAccountsImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.handleAccounts(w, r)
}

func (s *Server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		if v := r.URL.Query(); v.Has("page") || v.Has("page_size") || v.Has("status") {
			page, _ := strconv.Atoi(v.Get("page"))
			size, _ := strconv.Atoi(v.Get("page_size"))
			s.writeAccountPage(w, r, accountPageQuery{Page: page, Size: size, Status: v.Get("status"), Type: v.Get("type"), Group: v.Get("group_id"), Trial: v.Get("trial"), Search: v.Get("q")})
			return
		}
		s.writeAccountItems(w, r, map[string]any{"pending_registrations": s.pendingRegisterAccounts()})
	case http.MethodPost:
		var body struct {
			Tokens         []string         `json:"tokens"`
			Accounts       []map[string]any `json:"accounts"`
			AccountRecords []map[string]any `json:"account_records"`
			SourceType     string           `json:"source_type"`
			Data           *struct {
				Tokens         []string         `json:"tokens"`
				Accounts       []map[string]any `json:"accounts"`
				AccountRecords []map[string]any `json:"account_records"`
				SourceType     string           `json:"source_type"`
			} `json:"data"`
		}
		if !readBody(w, r, &body) {
			return
		}
		// Accept the Sub2API export envelope ({"data":{"accounts":[...]}})
		// in addition to Nexora's existing top-level import shape.
		if body.Data != nil {
			body.Tokens = append(body.Tokens, body.Data.Tokens...)
			body.Accounts = append(body.Accounts, body.Data.Accounts...)
			body.AccountRecords = append(body.AccountRecords, body.Data.AccountRecords...)
			if strings.TrimSpace(body.SourceType) == "" {
				body.SourceType = body.Data.SourceType
			}
		}
		source := strings.ToLower(strings.TrimSpace(body.SourceType))
		if source != "" && source != "web" && source != "codex" && source != "oauth_login" {
			writeErr(w, 400, "source_type must be web, codex or oauth_login")
			return
		}
		valid, invalid := validateImportRows(body.Tokens, append(body.Accounts, body.AccountRecords...))
		records, duplicates := prepareAccountImports(nil, valid)
		preview := r.URL.Query().Get("preview") == "1"
		if len(records) == 0 && !preview {
			if len(invalid) > 0 {
				writeErr(w, 400, invalid[0].Account+"："+invalid[0].Error)
				return
			}
			writeErr(w, 400, "tokens, accounts or account_records is required")
			return
		}
		for _, rec := range records {
			if raw, ok := rec["group_id"]; ok {
				groupID, valid := raw.(string)
				if !valid {
					writeErr(w, http.StatusBadRequest, "group_id must be a string")
					return
				}
				if err := s.store.ValidateAccountGroupID(groupID); err != nil {
					writeErr(w, http.StatusBadRequest, err.Error())
					return
				}
			}
			raw, hasProxy := rec["proxy"]
			legacyGroup, hasLegacyGroup := rec["proxy_group_id"]
			if !hasProxy && !hasLegacyGroup {
				continue
			}
			assignment, ok := raw.(string)
			if hasProxy && !ok {
				writeErr(w, http.StatusBadRequest, "proxy must be a string")
				return
			}
			if !hasProxy || strings.TrimSpace(assignment) == "" && hasLegacyGroup {
				groupID, ok := legacyGroup.(string)
				if !ok {
					writeErr(w, http.StatusBadRequest, "proxy_group_id must be a string")
					return
				}
				if strings.TrimSpace(groupID) != "" {
					assignment = "group:" + strings.TrimSpace(groupID)
				}
			}
			normalized, err := s.store.normalizeAccountProxyAssignment(assignment)
			if err != nil {
				writeErr(w, http.StatusBadRequest, "账号代理配置无效: "+err.Error())
				return
			}
			rec["proxy"] = normalized
		}
		added, skipped, signupTokens := 0, 0, 0
		batch := accountImportBatch{summary: accountImportProgress{Duplicates: duplicates, Invalid: len(invalid)}, retried: map[int64]bool{}}
		for _, rec := range records {
			item := accountFromImportRecord(source, rec)
			batch.items = append(batch.items, item)
			if item.RefreshToken != nil {
				batch.summary.RTProvided++
			}
			if item.IsSignupToken {
				signupTokens++
			}
		}
		if preview {
			s.previewImports(w, r, batch, invalid)
			return
		}
		total := len(records) + len(invalid)
		jobID, err := s.accountRefreshJobs.create(total)
		if err != nil {
			writeErr(w, 429, "后台任务已满，请稍后重试")
			return
		}
		var saved []Account
		positions := make([]int, len(batch.items))
		if err := s.store.updateIdentitiesTx(batch.items, func(accounts []Account) []Account {
			batch.started = time.Now()
			existing := map[string]int{}
			for i, a := range accounts {
				existing[importRowKey(a)] = i
			}
			for i, a := range batch.items {
				if idx, ok := existing[importRowKey(a)]; ok {
					positions[i] = idx
					skipped++
					if a.Email == nil {
						batch.retried[accounts[idx].ID] = true
						continue
					}
					if a.RefreshToken != nil && ptrString(a.RefreshToken) != ptrString(accounts[idx].RefreshToken) {
						batch.summary.RTWritten++
					}
					replaceImportedCredentials(&accounts[idx], a, records[i], source != "")
					batch.summary.Merged++
				} else {
					positions[i] = len(accounts)
					accounts = append(accounts, a)
					if a.RefreshToken != nil {
						batch.summary.RTWritten++
					}
					added++
				}
			}
			saved = accounts
			return accounts
		}, func(tx *sql.Tx) error {
			// This transaction still holds the collection lock. Exclude new
			// rows in this batch as well as future inserts, even on a retry.
			if added > 0 {
				batch.maxTargetID = saved[len(saved)-added].ID - 1
			} else if len(batch.retried) > 0 {
				if err := tx.QueryRow("SELECT COALESCE(MAX(id),0) FROM app_account_records").Scan(&batch.maxTargetID); err != nil {
					return err
				}
			}
			// Use the committed IDs and versions, in input order, for stale guards.
			for i, pos := range positions {
				batch.items[i] = saved[pos]
			}
			batch.summary.Added, batch.summary.Existing = added, skipped
			s.accountRefreshJobs.setImport(jobID, batch.summary)
			for i := range invalid {
				s.accountRefreshJobs.record(jobID, &invalid[i])
			}
			p, _ := s.accountRefreshJobs.get(jobID)
			return s.store.startImportProgress(tx, p)
		}); err != nil {
			s.accountRefreshJobs.discard(jobID)
			writeErr(w, http.StatusInternalServerError, "保存账号失败: "+err.Error())
			return
		}
		if r.URL.Query().Get("async") == "1" {
			if r.URL.Query().Get("stream") == "1" {
				s.streamAccountImport(w, r, jobID, &batch, signupTokens)
				return
			}
			go s.runImportJob(context.WithoutCancel(r.Context()), jobID, &batch)
			writeJSON(w, http.StatusAccepted, map[string]any{"progress_id": jobID, "total": total, "added": added, "skipped": skipped, "duplicates": duplicates, "signup_tokens": signupTokens, "items": []Account{}})
			return
		}
		progress, errs, err := s.runImportJob(r.Context(), jobID, &batch)
		if err != nil {
			writeErr(w, 500, "导入未完成: "+err.Error())
			return
		}
		for _, row := range invalid {
			errs = append(errs, map[string]any{"account": row.Account, "error": row.Error})
		}
		s.writeAccountItems(w, r, map[string]any{
			"progress_id": jobID, "total": total, "added": batch.summary.Added, "skipped": skipped,
			"duplicates": duplicates, "merged": batch.summary.Merged, "refreshed": progress.Refreshed,
			"signup_tokens": signupTokens, "errors": errs, "done": true, "import": progress.Import,
			"processed": progress.Processed, "failed": progress.Failed, "quota_unknown": progress.QuotaUnknown,
		})
	case http.MethodDelete:
		selection, ok := readAccountEmailSelection(w, r, false)
		if !ok {
			return
		}
		removed, err := s.deleteAccountsByEmail(r.Context(), selection.Emails)
		if err != nil {
			writeErr(w, http.StatusConflict, "删除账号失败: "+err.Error())
			return
		}
		if r.URL.Query().Get("compact") == "1" {
			writeJSON(w, 200, map[string]any{"removed": removed, "items": []Account{}})
			return
		}
		s.writeAccountItems(w, r, map[string]any{"removed": removed, "pending_registrations": s.pendingRegisterAccounts()})
	default:
		writeErr(w, 405, "method not allowed")
	}
}

type accountImportBatch struct {
	started     time.Time
	maxTargetID int64
	jobID       string
	items       []Account
	retried     map[int64]bool
	summary     accountImportProgress
}

func (s *Server) runImportJob(ctx context.Context, id string, batch *accountImportBatch) (progress accountRefreshProgress, failures []map[string]any, resultErr error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	batch.jobID = id
	results := make(chan accountRefreshReport, importProgressBatchSize)
	stopped := make(chan error, 1)
	go func() {
		stopped <- s.trackImportProgress(id, results, cancel)
	}()
	defer func() {
		if recover() != nil {
			batch.summary.Error = "后台处理意外中断，请核对已入库账号"
			resultErr = errors.New(batch.summary.Error)
		} else if resultErr != nil {
			batch.summary.Error = "账号已入库，但导入收尾失败，请核对账号和待修复记录"
		}
		close(results)
		if err := <-stopped; err != nil {
			resultErr = err
			batch.summary.Error = errImportCheckpoint.Error()
			if errors.Is(err, errImportClosed) {
				batch.summary.Error = importInterrupted
			}
		}
		progress = s.accountRefreshJobs.takeImport(id, batch.summary)
	}()
	_, failures, resultErr = s.finishImport(ctx, batch, func(a Account, check accountCheckResult) {
		err := check.err
		var failure *accountRefreshFailure
		if errors.Is(err, errImportClosed) {
			cancel()
		}
		if err != nil {
			failure = &accountRefreshFailure{Account: firstNonEmpty(ptrString(a.Email), fmt.Sprintf("账号 #%d", a.ID)), Error: accountRefreshFailureReason(err)}
			if a.ID == 0 {
				failure.Account = "导入记录"
				failure.Error = "读取账号失败或账号已变更"
			}
		}
		results <- accountRefreshReport{failure: failure, unknown: check.outcome == quotaUnknown}
	})
	return
}

func (s *Server) finishImport(ctx context.Context, batch *accountImportBatch, report func(Account, accountCheckResult)) (int, []map[string]any, error) {
	items := batch.items
	work := make(map[int64]*importWork, len(items))
	for _, a := range items {
		work[a.ID] = &importWork{
			id: batch.jobID, started: batch.started, maxTargetID: batch.maxTargetID,
			targetEmail: accountEmailKey(a.Email), retried: batch.retried[a.ID],
		}
	}
	results := runAccountRefreshBatch(ctx, items, func(ctx context.Context, a Account) (outcome quotaOutcome, result error) {
		defer func() {
			if recover() != nil {
				result = errors.New("导入刷新意外中断")
			}
		}()
		if a.ID == 0 {
			return quotaNotChecked, errors.New("account changed before refresh")
		}
		unlock, err := s.accountImportLocks.acquire(ctx, fmt.Sprintf("id:%d", a.ID))
		if err != nil {
			return quotaNotChecked, err
		}
		defer unlock()
		fetch := func(client *UpstreamClient, ctx context.Context) (Account, error) {
			return client.getImportSnapshot(ctx, a)
		}
		return s.refreshAccountData(ctx, a, nil, work[a.ID], fetch, refreshManual)
	}, func(i int, check accountCheckResult) {
		if report != nil {
			report(items[i], check)
		}
	})
	refreshed, unknown := 0, 0
	errs := []map[string]any{}
	successful := make([]verifiedImportRow, 0, len(items))
	for i, result := range results {
		if result.err == nil {
			if result.outcome == quotaUnknown {
				unknown++
			} else {
				refreshed++
			}
			id := items[i].ID
			row := work[id]
			if row.targetID > 0 {
				id = row.targetID
				batch.summary.Merged++
				if !row.retried {
					batch.summary.Added--
				}
			}
			successful = append(successful, verifiedImportRow{id: id, email: row.targetEmail, refreshedAt: row.refreshedAt})
			continue
		}
		errs = append(errs, map[string]any{"email": ptrString(items[i].Email), "error": accountRefreshFailureReason(result.err)})
	}
	if len(successful) != 0 && ctx.Err() != nil {
		return refreshed, errs, ctx.Err()
	}
	if err := s.finishImportRecovery(batch.jobID, batch.started, successful); err != nil {
		return refreshed, errs, err
	}
	if s.logSvc != nil {
		s.logSvc.add("account", "新增账号", map[string]any{"added": batch.summary.Added, "skipped": batch.summary.Existing, "duplicates": batch.summary.Duplicates, "merged": batch.summary.Merged, "refreshed": refreshed, "quota_unknown": unknown})
	}
	return refreshed, errs, nil
}

// Legacy exports require every row. Stream one ordered snapshot without building
// a second in-memory copy of the entire pool.
func (s *Server) writeAccountItems(w http.ResponseWriter, r *http.Request, meta map[string]any) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet && (r.URL.Query().Get("compact") == "1" || r.Context().Err() != nil) {
		meta["items"] = []Account{}
		writeJSON(w, 200, meta)
		return
	}
	rows, err := s.store.db.QueryContext(r.Context(), "SELECT "+accountSelectColumns()+" FROM app_account_records ORDER BY ordinal,id")
	if err != nil {
		writeErr(w, 500, "读取账号失败")
		return
	}
	defer rows.Close()
	header, err := json.Marshal(meta)
	if err != nil {
		writeErr(w, 500, "编码账号失败")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(header[:len(header)-1])
	if len(meta) > 0 {
		w.Write([]byte(","))
	}
	w.Write([]byte(`"items":[`))
	enc := json.NewEncoder(w)
	first := true
	now := time.Now()
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		if r.Method == http.MethodGet {
			advanceAccountWindowStats(&a, now)
		}
		if !first {
			w.Write([]byte(","))
		}
		first = false
		if enc.Encode(a) != nil {
			return
		}
	}
	if rows.Err() != nil {
		panic(http.ErrAbortHandler)
	}
	w.Write([]byte("]}"))
}

func accountEmailKey(email *string) string {
	return normalizeAccountEmail(ptrString(email))
}

func mergeImportedEmails(accounts []Account, incoming int, failed bool) ([]Account, int) {
	current := accounts[incoming]
	email := accountEmailKey(current.Email)
	for idx := range accounts {
		if idx == incoming || email == "" || accountEmailKey(accounts[idx].Email) != email {
			continue
		}
		if !failed {
			previous := &accounts[idx]
			status := previous.Status
			mergeAccount(previous, current)
			previous.AccessToken, previous.IsSignupToken = current.AccessToken, current.IsSignupToken
			previous.Status, previous.Type, previous.SourceType = current.Status, current.Type, current.SourceType
			previous.Quota, previous.ImageQuotaUnknown = current.Quota, current.ImageQuotaUnknown
			previous.LastRefreshAt, previous.LastRefreshError = current.LastRefreshAt, current.LastRefreshError
			if status == AccountDisabled || status == AccountBanned {
				previous.Status = status
			}
		}
		return append(accounts[:incoming], accounts[incoming+1:]...), 1
	}
	return accounts, 0
}

func accountFromRecord(token, source string, rec map[string]any) Account {
	typ := strings.TrimSpace(strAny(rec["type"], strAny(rec["plan_type"], "free")))
	// Sub2API uses type=oauth to describe the credential mechanism. Nexora's
	// Type field is the account plan, so an OAuth record without plan metadata
	// must remain a free account until the profile refresh supplies the plan.
	if strings.EqualFold(typ, "oauth") || strings.EqualFold(typ, "setup-token") || strings.EqualFold(typ, "apikey") {
		typ = strings.TrimSpace(strAny(rec["plan_type"], "free"))
	}
	if strings.EqualFold(typ, "codex") {
		typ = "free"
		source = "codex"
	}
	if typ == "" {
		typ = "free"
	}
	if strings.EqualFold(strAny(rec["export_type"], ""), "codex") {
		source = "codex"
	}
	if recordSource := strings.ToLower(strings.TrimSpace(strAny(rec["source_type"], ""))); recordSource == "web" || recordSource == "codex" || recordSource == "oauth_login" {
		source = recordSource
	}
	status := AccountStatus(strings.TrimSpace(strAny(rec["status"], "")))
	if status == "" {
		status = AccountActive
	}
	now := nowISO()
	a := Account{AccessToken: token, Type: typ, SourceType: source, IsSignupToken: isSignupAccessToken(token), Status: status, Quota: intAny(rec["quota"], 0), Success: intAny(rec["success"], 0), Fail: intAny(rec["fail"], 0), CreatedAt: &now, UpdatedAt: &now, ImageQuotaUnknown: boolAny(rec["image_quota_unknown"], false)}
	a.WindowSuccess = max(0, intAny(rec["window_success"], 0))
	a.WindowFail = max(0, intAny(rec["window_fail"], 0))
	a.WindowStartedAt = strAny(rec["window_started_at"], "")
	a.WindowResetAt = strAny(rec["window_reset_at"], "")
	a.Proxy = strings.TrimSpace(strAny(rec["proxy"], ""))
	a.GroupID = strings.TrimSpace(strAny(rec["group_id"], ""))
	a.ExportType = strings.TrimSpace(strAny(rec["export_type"], ""))
	if strings.EqualFold(strAny(rec["type"], ""), "codex") {
		a.ExportType = "codex"
	}
	if v := strings.TrimSpace(strAny(rec["created_at"], "")); v != "" {
		a.CreatedAt = &v
	}
	if v := strings.TrimSpace(strAny(rec["updated_at"], "")); v != "" {
		a.UpdatedAt = &v
	}
	if v := strings.TrimSpace(strAny(rec["password"], "")); v != "" {
		a.Password = &v
		a.PasswordStatus = normalizePasswordStatus(strAny(rec["password_status"], ""))
	}
	if v := strings.TrimSpace(strAny(rec["email_password"], "")); v != "" {
		a.EmailPassword = &v
	}
	if raw, ok := rec["mailbox"].(map[string]any); ok {
		a.Mailbox = make(map[string]any, len(raw))
		for k, v := range raw {
			a.Mailbox[k] = v
		}
	}
	mailboxFields := []struct{ source, target string }{
		{"mailbox_provider", "provider"},
		{"mailbox_refresh_token", "refresh_token"},
		{"mailbox_client_id", "client_id"},
		{"mailbox_email", "login_email"},
		{"mailbox_login_email", "login_email"},
		{"imap_host", "imap_host"},
	}
	for _, field := range mailboxFields {
		if v := strings.TrimSpace(strAny(rec[field.source], "")); v != "" {
			if a.Mailbox == nil {
				a.Mailbox = map[string]any{}
			}
			a.Mailbox[field.target] = v
		}
	}
	if v := firstNonEmpty(strings.TrimSpace(strAny(rec["mailbox_password"], "")), ptrString(a.EmailPassword)); v != "" {
		if a.Mailbox == nil {
			a.Mailbox = map[string]any{}
		}
		a.Mailbox["password"] = v
	}
	if v := strings.TrimSpace(strAny(rec["email"], "")); v != "" {
		a.Email = &v
	}
	a.MFAStatus = strings.TrimSpace(strAny(rec["mfa_status"], ""))
	a.RegistrationCompleted = boolAny(rec["registration_completed"], false)
	if v := strings.TrimSpace(strAny(rec["mfa_secret"], "")); v != "" {
		a.MFASecret = &v
	}
	if v := strings.TrimSpace(strAny(rec["user_id"], "")); v != "" {
		a.UserID = &v
	}
	if v := strings.TrimSpace(strAny(rec["refresh_token"], "")); v != "" {
		a.RefreshToken = &v
	}
	if v := strings.TrimSpace(strAny(rec["id_token"], "")); v != "" {
		a.IDToken = &v
	}
	if v := strings.TrimSpace(strAny(rec["account_id"], strAny(rec["chatgpt_account_id"], ""))); v != "" {
		a.AccountID = &v
	}
	if v := strings.TrimSpace(strAny(rec["client_id"], "")); v != "" {
		a.ClientID = &v
	}
	if v, ok := rec["expires_at"]; ok && v != nil {
		a.ExpiresAt = v
	}
	if v := strings.TrimSpace(strAny(rec["default_model_slug"], "")); v != "" {
		a.DefaultModelSlug = &v
	}
	if v := strings.TrimSpace(strAny(rec["restore_at"], "")); v != "" {
		a.RestoreAt = &v
	}
	if v := strings.TrimSpace(strAny(rec["rate_limited_at"], "")); v != "" {
		a.RateLimitedAt = &v
	}
	if v := strings.TrimSpace(strAny(rec["rate_limit_reset_at"], "")); v != "" {
		a.RateLimitResetAt = &v
	}
	if arr, ok := rec["limits_progress"].([]any); ok {
		for _, item := range arr {
			if m, ok := item.(map[string]any); ok {
				a.LimitsProgress = append(a.LimitsProgress, m)
			}
		}
	}
	a.FP = accountFPFromRecord(rec)
	if a.InitialQuota < a.Quota {
		a.InitialQuota = a.Quota
	}
	return a
}
func accountFPFromRecord(rec map[string]any) map[string]string {
	fp := map[string]string{}
	if raw, ok := rec["fp"].(map[string]any); ok {
		for k, v := range raw {
			if s := strings.TrimSpace(strAny(v, "")); s != "" {
				fp[strings.ToLower(strings.TrimSpace(k))] = s
			}
		}
	}
	for _, key := range []string{"user-agent", "impersonate", "oai-device-id", "oai-session-id", "sec-ch-ua", "sec-ch-ua-mobile", "sec-ch-ua-platform"} {
		if s := strings.TrimSpace(strAny(rec[key], "")); s != "" {
			fp[key] = s
		}
	}
	if len(fp) == 0 {
		return nil
	}
	return fp
}

func keysOf(m map[string]map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func mergeImportedAccount(dst *Account, src Account, rec map[string]any, explicitSource bool) {
	if _, explicit := rec["password_status"]; !explicit && src.Password != nil && ptrString(dst.Password) == ptrString(src.Password) {
		// An export without status metadata is not a new password attempt.
		src.PasswordStatus = ""
	}
	if _, ok := rec["group_id"]; ok {
		dst.GroupID = src.GroupID
	}
	if _, ok := rec["proxy"]; ok {
		dst.Proxy = src.Proxy
	}
	if strings.TrimSpace(strAny(rec["type"], strAny(rec["plan_type"], ""))) == "" {
		src.Type = ""
	}
	if strings.TrimSpace(strAny(rec["status"], "")) == "" {
		src.Status = ""
	}
	if !explicitSource && strings.TrimSpace(strAny(rec["source_type"], strAny(rec["export_type"], ""))) == "" && !strings.EqualFold(strAny(rec["type"], ""), "codex") {
		src.SourceType = ""
	}
	if _, ok := rec["quota"]; !ok {
		src.Quota = dst.Quota
		src.ImageQuotaUnknown = dst.ImageQuotaUnknown
	}
	mergeAccount(dst, src)
}

func mergeAccount(dst *Account, src Account) {
	dst.RegistrationCompleted = dst.RegistrationCompleted || src.RegistrationCompleted
	if src.Proxy != "" {
		dst.Proxy = src.Proxy
	}
	if src.ExportType != "" {
		dst.ExportType = src.ExportType
	}
	if dst.CreatedAt == nil && src.CreatedAt != nil {
		dst.CreatedAt = src.CreatedAt
	}
	if src.Password != nil {
		if ptrString(dst.Password) != *src.Password {
			dst.PasswordStatus = "unverified"
		}
		dst.Password = src.Password
		if src.PasswordStatus != "" {
			dst.PasswordStatus = normalizePasswordStatus(src.PasswordStatus)
		}
	}
	if src.EmailPassword != nil {
		if dst.Password != nil && *dst.Password == *src.EmailPassword && src.Password == nil {
			dst.Password = nil
		}
		dst.EmailPassword = src.EmailPassword
	}
	if len(src.Mailbox) > 0 {
		if dst.Mailbox == nil {
			dst.Mailbox = map[string]any{}
		}
		for k, v := range src.Mailbox {
			dst.Mailbox[k] = v
		}
	}
	if src.Type != "" {
		dst.Type = src.Type
	}
	if src.TrialCheckedAt != "" {
		dst.TrialState = src.TrialState
		dst.TrialPromoID = src.TrialPromoID
		dst.TrialPromoLabel = src.TrialPromoLabel
		dst.TrialCheckedAt = src.TrialCheckedAt
	}
	if src.QuotaCheckedAt != "" {
		dst.QuotaCheckedAt = src.QuotaCheckedAt
	}
	if src.ImageQuotaBaseline != nil {
		dst.ImageQuotaBaseline = src.ImageQuotaBaseline
	}
	if src.SourceType != "" {
		dst.SourceType = src.SourceType
	}
	if src.Status != "" {
		dst.Status = src.Status
	}
	if !src.ImageQuotaUnknown || src.Quota != 0 || len(src.LimitsProgress) > 0 {
		dst.Quota = src.Quota
	}
	if src.Email != nil {
		dst.Email = src.Email
	}
	if src.MFAStatus != "" {
		dst.MFAStatus = src.MFAStatus
	}
	if src.MFASecret != nil {
		dst.MFASecret = src.MFASecret
	}
	if src.UserID != nil {
		dst.UserID = src.UserID
	}
	if src.RefreshToken != nil {
		dst.RefreshToken = src.RefreshToken
	}
	if src.IDToken != nil {
		dst.IDToken = src.IDToken
	}
	if src.AccountID != nil {
		dst.AccountID = src.AccountID
	}
	if src.ClientID != nil {
		dst.ClientID = src.ClientID
	}
	if src.ExpiresAt != nil {
		dst.ExpiresAt = src.ExpiresAt
	}
	if src.DefaultModelSlug != nil {
		dst.DefaultModelSlug = src.DefaultModelSlug
	}
	if src.RestoreAt != nil {
		dst.RestoreAt = src.RestoreAt
	}
	if src.RateLimitedAt != nil {
		dst.RateLimitedAt = src.RateLimitedAt
	}
	if src.RateLimitResetAt != nil {
		dst.RateLimitResetAt = src.RateLimitResetAt
	}
	if len(src.LimitsProgress) > 0 {
		dst.LimitsProgress = src.LimitsProgress
		dst.ImageQuotaUnknown = src.ImageQuotaUnknown
	}
	if src.Quota > 0 || src.RestoreAt != nil || src.DefaultModelSlug != nil {
		dst.ImageQuotaUnknown = src.ImageQuotaUnknown
	}
	if len(src.FP) > 0 {
		if dst.FP == nil {
			dst.FP = map[string]string{}
		}
		for k, v := range src.FP {
			if strings.TrimSpace(v) != "" {
				dst.FP[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
			}
		}
	}
	if dst.InitialQuota < dst.Quota {
		dst.InitialQuota = dst.Quota
	}
}

func mergeRefreshedAccount(dst *Account, info Account) {
	// A late default-workspace observation must not override a selected workspace.
	if ptrString(dst.AccountID) != "" {
		info.AccountID = nil
	}
	status := dst.Status
	previousQuota, previousReset, previousRateReset := dst.Quota, dst.RestoreAt, dst.RateLimitResetAt
	now := time.Now()
	holdUntil, _ := parseAccountTime(firstNonEmpty(ptrString(previousRateReset), ptrString(previousReset)))
	// A local debit is only an estimate. A real rejection has its own
	// deadline, independent of the balance seen by conversation/init.
	lastSuccess, _ := parseAccountTime(dst.LastSuccessAt)
	limitedAt, _ := parseAccountTime(ptrString(dst.RateLimitedAt))
	localDebit := dst.StatusReason == reasonQuota && dst.LastErrorAt != ptrString(dst.RateLimitedAt) &&
		!limitedAt.IsZero() && !lastSuccess.Before(limitedAt)
	held := status == AccountLimited && holdUntil.After(now) && !localDebit
	baseline := refreshedImageQuotaBaseline(*dst, info)
	refreshAccountWindowStats(dst, info, now)
	info.SourceType, info.Status, info.RateLimitedAt = "", "", nil
	mergeAccount(dst, info)
	dst.ImageQuotaBaseline = baseline
	if info.ImageQuotaUnknown {
		dst.ImageQuotaUnknown = true
		dst.Quota = previousQuota
		dst.RestoreAt, dst.RateLimitResetAt = previousReset, previousRateReset
		dst.QuotaUnknownChecks = min(dst.QuotaUnknownChecks+1, 6)
		dst.Status = status
		return
	}
	dst.QuotaUnknownChecks = 0
	dst.QuotaConfirmedAt = info.QuotaCheckedAt
	dst.LastConfirmedQuota = &info.Quota
	dst.ImageQuotaUnknown = false
	if held {
		dst.RestoreAt, dst.RateLimitResetAt = previousReset, previousRateReset
		return
	}
	dst.RestoreAt, dst.RateLimitResetAt = info.RestoreAt, info.RateLimitResetAt
	if status.available() {
		dst.Status, dst.StatusReason, dst.RateLimitedAt = AccountActive, "", nil
	}
}

// The upstream exposes remaining quota, not the full allowance. Track an
// observed maximum within the same reset window for a reference percentage.
func refreshedImageQuotaBaseline(previous, info Account) *int {
	if info.ImageQuotaUnknown {
		return nil
	}
	baseline := max(0, info.Quota)
	previousReset, previousErr := parseAccountTime(accountQuotaWindowReset(previous))
	currentReset, currentErr := parseAccountTime(ptrString(info.RestoreAt))
	if previous.ImageQuotaBaseline != nil && previousErr == nil && currentErr == nil && previousReset.Equal(currentReset) {
		baseline = max(baseline, *previous.ImageQuotaBaseline)
	}
	return &baseline
}

type quotaOutcome uint8

const (
	quotaNotChecked quotaOutcome = iota
	quotaConfirmed
	quotaUnknown
)

type accountCheckResult struct {
	outcome quotaOutcome
	err     error
}

type accountCheck func(context.Context, Account) (quotaOutcome, error)

func runAccountRefreshBatch(parent context.Context, accounts []Account, refresh accountCheck, report func(int, accountCheckResult)) []accountCheckResult {
	results := make([]accountCheckResult, len(accounts))
	if len(accounts) == 0 {
		return results
	}
	jobs := make(chan int)
	var workers sync.WaitGroup
	for range min(len(accounts), 8) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for i := range jobs {
				if err := parent.Err(); err != nil {
					results[i].err = err
					if report != nil {
						report(i, results[i])
					}
					continue
				}
				timeout := 45 * time.Second
				if ptrString(accounts[i].Password) != "" || ptrString(accounts[i].EmailPassword) != "" ||
					strings.HasSuffix(strings.ToLower(ptrString(accounts[i].Email)), "@icloud.com") ||
					(accounts[i].Mailbox != nil && (strAny(accounts[i].Mailbox["password"], "") != "" ||
						strAny(accounts[i].Mailbox["refresh_token"], "") != "")) {
					timeout = 180 * time.Second
				}
				ctx, cancel := context.WithTimeout(parent, timeout)
				results[i].outcome, results[i].err = refresh(ctx, accounts[i])
				cancel()
				if report != nil {
					report(i, results[i])
				}
			}
		}()
	}
	for i := range accounts {
		jobs <- i
	}
	close(jobs)
	workers.Wait()
	return results
}

func (s *Server) refreshAccountInfo(ctx context.Context, a Account) error {
	return s.refreshAccountInfoWithFinalToken(ctx, a, nil)
}

func (s *Server) refreshAccountInfoWithFinalToken(ctx context.Context, a Account, onToken func(string)) (result error) {
	_, err := s.refreshAccountData(ctx, a, onToken, nil, (*UpstreamClient).GetUserInfo, refreshManual)
	return err
}

type refreshMode uint8

const (
	refreshManual refreshMode = iota
	refreshScheduled
	refreshWithoutKeepalive
)

// Profile and quota-only refreshes share credential rotation, failure handling
// and stale guards. Only unresolved imports require a remote email.
func (s *Server) refreshAccountData(ctx context.Context, a Account, onToken func(string), work *importWork, fetch func(*UpstreamClient, context.Context) (Account, error), mode refreshMode) (outcome quotaOutcome, result error) {
	scheduled := mode != refreshManual
	if onToken != nil {
		defer func() { onToken(a.AccessToken) }()
	}
	release, err := s.acquireAccountRefreshSlot(ctx)
	if err != nil {
		return quotaNotChecked, err
	}
	defer release()
	recordFailure := fetch != nil
	applyFailure := false
	defer func() {
		if recordFailure && result != nil && !errors.Is(result, context.Canceled) && !errors.Is(result, errImportClosed) && !errors.Is(result, errImportChanged) {
			if err := s.recordRefreshFailureForJob(a, result, applyFailure, work.jobID()); errors.Is(err, errImportClosed) {
				result = err
			}
		}
	}()
	refreshOAuth := func() (Account, error) {
		next, err := s.refreshObservedOAuthForJob(ctx, a, codexOAuthTokenURL, work.jobID())
		if scheduled && err != nil && !errors.Is(err, context.Canceled) {
			s.deferScheduledOAuthRefresh(a, err)
		}
		return next, err
	}
	var preflightErr error
	var wantsRefresh bool
	if scheduled {
		wantsRefresh = accountOAuthMaintenanceDue(a, time.Now()) && (mode != refreshWithoutKeepalive || accountTokenTimes(a).needsRefresh(time.Now()))
	} else {
		wantsRefresh = ptrString(a.RefreshToken) != "" && (accountTokenTimes(a).needsRefresh(time.Now()) || isSignupAccessToken(a.AccessToken))
	}
	if wantsRefresh {
		if refreshed, err := refreshOAuth(); err == nil {
			a = refreshed
		} else if errors.Is(err, errImportClosed) {
			return quotaNotChecked, err
		} else {
			preflightErr = err
		}
	}
	if fetch == nil {
		return quotaNotChecked, preflightErr
	}
	client, err := s.newAccountLoginClient(ctx, a)
	if err != nil {
		return quotaNotChecked, err
	}
	info, err := fetch(client, ctx)
	if isInvalidTokenErrorText(err) && ptrString(a.RefreshToken) != "" {
		refreshErr := preflightErr
		if refreshErr == nil && (!scheduled || (!wantsRefresh && !oauthMaintenanceDeferred(a, time.Now()))) {
			var refreshed Account
			refreshed, refreshErr = refreshOAuth()
			if refreshErr == nil {
				a = refreshed
				client, err = s.newAccountLoginClient(ctx, a)
				if err == nil {
					info, err = fetch(client, ctx)
				}
			}
		}
		if refreshErr != nil && !terminalOAuthRefreshError(refreshErr) {
			// A rejected OAuth client only makes the account unusable when
			// the account API has also rejected its current access token.
			applyFailure = isOAuthClientRejection(refreshErr) || isIdentityVerificationError(refreshErr) || isAccountDeactivatedError(refreshErr)
			return quotaNotChecked, withAccountCheckDetails(fmt.Errorf("oauth refresh after account authentication failure: %w", refreshErr), err, refreshErr)
		}
		if refreshErr != nil {
			err = withAccountCheckDetails(err, err, refreshErr)
		}
	}
	if err == nil {
		if err := ctx.Err(); err != nil {
			return quotaNotChecked, err
		}
		if a.ImportPendingStatus != "" {
			if !validAccountEmail(accountEmailKey(info.Email)) {
				return quotaNotChecked, errImportNoEmail
			}
			if a.Email != nil && accountEmailKey(a.Email) != accountEmailKey(info.Email) {
				return quotaNotChecked, errImportIdentity
			}
		}
		recordFailure = false
		if err := s.applyAccountInfoRefreshForJob(a, info, work); err != nil {
			return quotaNotChecked, err
		}
		if info.ImageQuotaUnknown {
			return quotaUnknown, nil
		}
		return quotaConfirmed, nil
	}
	reason := accountErrorReason(err)
	applyFailure = reason.status() != "" && reason != reasonOAuthClient
	return quotaNotChecked, err
}

func (s *Server) markAccountRefreshAuthFailure(observed Account, err error) {
	s.recordRefreshFailure(observed, err, true)
}

func (s *Server) recordRefreshFailure(observed Account, err error, authFailure bool) {
	s.recordRefreshFailureForJob(observed, err, authFailure, "")
}

func (s *Server) recordRefreshFailureForJob(observed Account, err error, applyFailure bool, importID string) error {
	return s.store.updateObservedAccountForJob(observed, func(current []Account) []Account {
		for i := range current {
			if importID != "" && ptrString(current[i].UpdatedAt) != ptrString(observed.UpdatedAt) {
				return current
			}
			if sameAccountSession(current[i], observed) && ptrString(current[i].RefreshToken) == ptrString(observed.RefreshToken) &&
				current[i].LastRefreshAt == observed.LastRefreshAt && current[i].Status == observed.Status &&
				current[i].StatusReason == observed.StatusReason && current[i].ImportPendingStatus == observed.ImportPendingStatus &&
				ptrString(current[i].RateLimitedAt) == ptrString(observed.RateLimitedAt) && current[i].QuotaCheckedAt == observed.QuotaCheckedAt {
				current[i].LastRefreshAt, current[i].LastRefreshError = nowISO(), accountRefreshFailureReason(err)
				if current[i].ImportPendingStatus != "" {
					current[i].LastError = current[i].LastRefreshError
				}
				current[i].RefreshFailures = min(7, current[i].RefreshFailures+1)
				if applyFailure {
					applyAccountFailureState(&current[i], err, current[i].LastRefreshAt)
				}
				break
			}
		}
		return current
	}, importID)
}

func (s *Server) acquireAccountRefreshSlot(ctx context.Context) (func(), error) {
	if s.accountPool == nil || s.accountPool.refreshSlots == nil {
		return func() {}, nil
	}
	select {
	case s.accountPool.refreshSlots <- struct{}{}:
		return func() { <-s.accountPool.refreshSlots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Server) applyAccountInfoRefresh(observed, info Account) error {
	return s.applyAccountInfoRefreshForJob(observed, info, nil)
}

func (s *Server) applyAccountInfoRefreshForJob(observed, info Account, work *importWork) error {
	updated := false
	stale := false
	if email := accountEmailKey(info.Email); email != "" {
		if observed.Email == nil && observed.ID > 0 {
			return s.mergeDiscoveredEmailForJob(observed, info, work)
		}
		if observed.Email != nil && email != accountEmailKey(observed.Email) {
			return errors.New("刷新返回的邮箱与账号不一致")
		}
	}
	err := s.store.updateObservedAccountForJob(observed, func(current []Account) []Account {
		for i := range current {
			if current[i].AccessToken != observed.AccessToken {
				continue
			}
			if current[i].ImageInflight != observed.ImageInflight || current[i].Success != observed.Success || current[i].Fail != observed.Fail || current[i].Status != observed.Status ||
				current[i].StatusReason != observed.StatusReason || current[i].LastRefreshAt != observed.LastRefreshAt ||
				current[i].Quota != observed.Quota || current[i].ImageQuotaUnknown != observed.ImageQuotaUnknown ||
				current[i].QuotaCheckedAt != observed.QuotaCheckedAt ||
				ptrString(current[i].RefreshToken) != ptrString(observed.RefreshToken) ||
				ptrString(current[i].RateLimitedAt) != ptrString(observed.RateLimitedAt) ||
				ptrString(current[i].RateLimitResetAt) != ptrString(observed.RateLimitResetAt) ||
				ptrString(current[i].RestoreAt) != ptrString(observed.RestoreAt) {
				stale = true
				break
			}
			if work != nil && ptrString(current[i].UpdatedAt) != ptrString(observed.UpdatedAt) {
				return current
			}
			if accountEmailKey(current[i].Email) != accountEmailKey(observed.Email) || current[i].ImportPendingStatus != observed.ImportPendingStatus ||
				(current[i].ImportPendingStatus != "" && (!validAccountEmail(accountEmailKey(info.Email)) || ptrString(current[i].UpdatedAt) != ptrString(observed.UpdatedAt))) {
				stale = true
				break
			}
			// An explicit profile recheck can resolve an authorization failure.
			// A quota-only response has no identity and cannot release this hold.
			rechecked := work == nil && current[i].Status == AccountAbnormal &&
				(current[i].ImportPendingStatus == AccountAbnormal || current[i].StatusReason == reasonAuth || current[i].StatusReason == reasonOAuthClient) &&
				info.Email != nil && accountEmailKey(current[i].Email) == accountEmailKey(info.Email) && info.Status.available()
			releaseImportHold(&current[i])
			if rechecked {
				current[i].finishAuthorization()
			}
			mergeRefreshedAccount(&current[i], info)
			current[i].LastRefreshAt, current[i].LastRefreshError = nowISO(), ""
			if work != nil {
				work.refreshedAt = current[i].LastRefreshAt
			}
			current[i].RefreshFailures = 0
			updated = true
			break
		}
		return current
	}, work.jobID())
	if err != nil {
		return err
	}
	if stale {
		return errors.New("account state changed during refresh")
	}
	if !updated {
		return errors.New("account credentials changed during refresh")
	}
	return nil
}

func (s *Server) handleAccountsRefresh(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	selection, ok := readAccountEmailSelection(w, r, true)
	if !ok {
		return
	}
	selected, missing, loadErr := s.store.accountsForRefresh(r.Context(), selection.Emails)
	if loadErr != nil {
		writeErr(w, 500, "读取账号失败")
		return
	}
	refreshed, unknown := 0, 0
	errs := []map[string]any{}
	for range missing {
		errs = append(errs, map[string]any{"email": "已删除账号", "error": "account not found"})
	}
	results := runAccountRefreshBatch(r.Context(), selected, s.refreshAccountByEmail, nil)
	for i, check := range results {
		err := check.err
		account := selected[i]
		if err != nil {
			errs = append(errs, map[string]any{"email": ptrString(account.Email), "error": redactAccountManagementError(err, account, s.cfg.Proxy)})
		} else if check.outcome == quotaUnknown {
			unknown++
		} else {
			refreshed++
		}
	}
	s.writeAccountItems(w, r, map[string]any{"refreshed": refreshed, "quota_unknown": unknown, "failed": len(errs), "processed": len(results) + missing, "errors": errs})
}
func (s *Server) handleAccountsUpdate(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body map[string]any
	if !readBody(w, r, &body) {
		return
	}
	if !rejectAccountTokenSelectors(w, body) {
		return
	}
	rawEmails, batch := body["emails"]
	var emails []string
	if batch {
		values, ok := rawEmails.([]any)
		if !ok || len(values) == 0 {
			writeErr(w, http.StatusBadRequest, "emails is required")
			return
		}
		targets := make(map[string]bool, len(values))
		for _, value := range values {
			email, ok := value.(string)
			if !ok || !validAccountEmail(email) {
				writeErr(w, http.StatusBadRequest, "emails contains an invalid email")
				return
			}
			email = normalizeAccountEmail(email)
			if !targets[email] {
				targets[email] = true
				emails = append(emails, email)
			}
		}
	} else {
		email, ok := body["email"].(string)
		if !ok || !validAccountEmail(email) {
			writeErr(w, 400, "email is required")
			return
		}
		emails = []string{normalizeAccountEmail(email)}
	}
	rawStatus, hasStatus := body["status"]
	value, _ := rawStatus.(string)
	status := AccountStatus(value)
	if hasStatus && !status.valid() {
		writeErr(w, http.StatusBadRequest, "invalid account status")
		return
	}
	if batch && hasStatus && status != AccountActive && status != AccountDisabled {
		writeErr(w, http.StatusBadRequest, "status must be active or disabled")
		return
	}
	rawGroup, hasGroup := body["group_id"]
	var groupID string
	if hasGroup {
		var valid bool
		groupID, valid = rawGroup.(string)
		if !valid {
			writeErr(w, http.StatusBadRequest, "group_id must be a string")
			return
		}
		groupID = strings.TrimSpace(groupID)
		if err := s.store.ValidateAccountGroupID(groupID); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	} else if batch && !hasStatus {
		writeErr(w, http.StatusBadRequest, "status or group_id is required")
		return
	}
	if !batch && !s.validateSingleAccountEdit(w, body) {
		return
	}
	var updated *Account
	recovery := s.registerRecoveryStates()
	count, err := s.store.updateSelectedAccounts(r.Context(), emails, func(accounts []Account) {
		for i := range accounts {
			a := &accounts[i]
			if hasStatus {
				a.Status = status
			}
			if hasGroup {
				a.GroupID = groupID
			}
			if !batch {
				applySingleAccountEdit(a, body)
				updated = a
			}
		}
		markRegisteredRecoveryAccounts(accounts, recovery)
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "更新账号失败: "+err.Error())
		return
	}
	if batch {
		s.writeAccountItems(w, r, map[string]any{"updated": count})
		return
	}
	if updated == nil {
		writeErr(w, 404, "account not found")
		return
	}
	s.clearCompletedRegisterRecovery([]Account{*updated})
	s.writeAccountItems(w, r, map[string]any{"item": updated})
}

func (s *Server) validateSingleAccountEdit(w http.ResponseWriter, body map[string]any) bool {
	if raw, ok := body["proxy"]; ok {
		assignment, valid := raw.(string)
		if !valid {
			writeErr(w, http.StatusBadRequest, "proxy must be a string")
			return false
		}
		normalized, err := s.store.normalizeAccountProxyAssignment(assignment)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "账号代理配置无效: "+err.Error())
			return false
		}
		body["proxy"] = normalized
	}
	if raw, ok := body["password"]; ok {
		if _, valid := raw.(string); !valid {
			writeErr(w, http.StatusBadRequest, "password must be a string")
			return false
		}
	}
	if raw, ok := body["mfa_secret"]; ok {
		secret, valid := raw.(string)
		if !valid {
			writeErr(w, http.StatusBadRequest, "mfa_secret must be a string")
			return false
		}
		secret = strings.ToUpper(strings.Join(strings.Fields(secret), ""))
		if secret != "" {
			if _, err := registerTOTP(secret, time.Now()); err != nil {
				writeErr(w, http.StatusBadRequest, "2FA 密钥格式无效")
				return false
			}
		}
		body["mfa_secret"] = secret
	}
	return true
}

func applySingleAccountEdit(a *Account, body map[string]any) {
	if v, ok := body["type"]; ok {
		a.Type = strAny(v, a.Type)
	}
	if v, ok := body["quota"]; ok {
		a.Quota = intAny(v, a.Quota)
	}
	if v, ok := body["proxy"]; ok {
		a.Proxy = v.(string)
	}
	if password, ok := body["password"].(string); ok {
		if ptrString(a.Password) != password {
			a.PasswordStatus = "unverified"
		}
		a.Password = &password
	}
	if secret, ok := body["mfa_secret"].(string); ok {
		if secret == "" {
			a.MFASecret = nil
			a.MFAStatus = ""
		} else {
			a.MFASecret = &secret
			a.MFAStatus = "enabled"
		}
	}
}
