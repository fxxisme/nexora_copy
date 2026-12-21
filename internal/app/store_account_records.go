package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

var accountCodec = newStructSQLCodec[Account]("id", "image_inflight", "has_refresh_token")

const servingAccountSQL = "access_token<>'' AND status IN ('active','limited')"

// Projections are read-only. Mutations always start from the locked current row.
func accountProjection(names ...string) structSQLCodec[Account] {
	var codec structSQLCodec[Account]
	for _, field := range accountCodec.fields {
		if slices.Contains(names, field.name) {
			codec.fields = append(codec.fields, field)
		}
	}
	if len(codec.fields) != len(names) {
		panic("unknown or duplicate account projection column")
	}
	return codec
}

var dispatchAccountCodec = accountProjection(
	"access_token", "email", "type", "source_type", "group_id", "proxy", "fp", "default_model_slug",
	"status", "status_reason", "import_pending_status", "quota", "image_quota_unknown", "quota_checked_at", "rate_limited_at", "is_signup_token",
	"account_id", "user_id", "client_id", "last_success_at", "last_refresh_at", "last_error_at", "quota_confirmed_at", "restore_at", "rate_limit_reset_at",
)

var quotaWatchCodec = accountProjection(
	"access_token", "account_id", "email", "type", "source_type", "group_id", "proxy", "fp", "refresh_token", "default_model_slug",
	"status", "status_reason", "import_pending_status", "quota", "image_quota_unknown", "quota_checked_at", "quota_confirmed_at", "quota_unknown_checks",
	"rate_limited_at", "restore_at", "rate_limit_reset_at", "last_error_at", "last_refresh_at", "last_refresh_error", "refresh_failures", "success", "fail",
	"last_oauth_refresh_at", "oauth_refresh_retry_at", "expires_at", "created_at",
)

var accountListCodec = func() structSQLCodec[Account] {
	var codec structSQLCodec[Account]
	for _, field := range newStructSQLCodec[Account]().fields {
		switch field.name {
		case "has_refresh_token":
			// Only fetch the presence flag, never the token itself.
			field.name = "TRIM(COALESCE(refresh_token, '')) <> '' AS has_refresh_token"
			codec.fields = append(codec.fields, field)
		case "refresh_token_issue", "status_reason", "last_refresh_at", "last_refresh_error", "last_success_at", "consecutive_failures", "last_error", "last_error_at":
			codec.fields = append(codec.fields, field)
		case "group_id", "proxy", "type", "source_type", "is_signup_token", "status", "quota", "image_quota_baseline", "image_quota_unknown", "quota_confirmed_at", "last_confirmed_quota", "trial_state", "trial_promo_label", "trial_checked_at", "email", "mfa_status", "mfa_secret", "password", "limits_progress", "restore_at", "window_success", "window_fail", "window_started_at", "window_reset_at", "created_at", "updated_at":
			codec.fields = append(codec.fields, field)
		}
	}
	return codec
}()

func normalizeStoredAccount(a Account) Account {
	a.IsSignupToken = isSignupAccessToken(a.AccessToken)
	if a.Type == "" {
		a.Type = "free"
	}
	if a.Status == "" {
		a.Status = AccountActive
	}
	if a.ImportPendingStatus != "" && a.Status != AccountDisabled && a.Status != AccountBanned {
		a.Status = AccountAbnormal
	}
	if a.StatusReason.status() != a.Status {
		a.StatusReason = ""
	}
	if a.SourceType == "" {
		a.SourceType = "web"
	}
	if a.InitialQuota < a.Quota {
		a.InitialQuota = a.Quota
	}
	if email := accountEmailKey(a.Email); email != "" {
		a.Email = &email
		a.ImportReceipt = ""
	} else {
		a.Email = nil
	}
	return a
}

func (s *Store) prepareAccountWriteTx(tx *sql.Tx, before, a Account) (Account, error) {
	if (a.Status != "" && !a.Status.valid()) || (a.ImportPendingStatus != "" && !a.ImportPendingStatus.valid()) {
		return Account{}, errors.New("invalid account status")
	}
	a = normalizeStoredAccount(a)
	if ptrString(before.RefreshToken) != ptrString(a.RefreshToken) {
		a.RefreshTokenIssue = ""
		if before.LastOAuthRefreshAt == a.LastOAuthRefreshAt {
			a.LastOAuthRefreshAt, a.OAuthRefreshRetryAt = "", ""
		}
	}
	if storedAccountKey(a) == "" {
		return Account{}, errors.New("account access_token is required")
	}
	if err := s.validateAccountReferencesTx(tx, before, a); err != nil {
		return Account{}, err
	}
	return a, nil
}

func (s *Store) migrateStructuredAccounts() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockCollectionRows(s, tx, "accounts"); err != nil {
		return err
	}
	primary := "INTEGER PRIMARY KEY AUTOINCREMENT"
	if s.backend == "postgres" {
		primary = "BIGSERIAL PRIMARY KEY"
	}
	columns := append([]string{"id " + primary, "ordinal BIGINT NOT NULL", "token_hash TEXT NOT NULL", "image_inflight BIGINT NOT NULL DEFAULT 0"}, accountCodec.definitions()...)
	if _, err := tx.Exec("CREATE TABLE IF NOT EXISTS app_account_records (" + strings.Join(columns, ",") + ")"); err != nil {
		return err
	}
	// CREATE TABLE IF NOT EXISTS only initializes new installations. Upgrade the
	// existing table before any index or account query can use a new field.
	query := "SELECT name FROM pragma_table_info('app_account_records')"
	if s.backend == "postgres" {
		query = "SELECT attname FROM pg_attribute WHERE attrelid='app_account_records'::regclass AND attnum>0 AND NOT attisdropped"
	}
	rows, err := tx.Query(query)
	if err != nil {
		return err
	}
	existing := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, field := range accountCodec.fields {
		if !existing[field.name] {
			if _, err := tx.Exec("ALTER TABLE app_account_records ADD COLUMN " + field.name + " " + field.definition); err != nil {
				return fmt.Errorf("add account column %s: %w", field.name, err)
			}
		}
	}
	if !existing["refresh_token_issue"] {
		// Only carry forward explicit renewal rejections from the old structured
		// diagnostics. An access-token 401 alone says nothing about the RT.
		var matches []string
		for _, status := range []string{"400", "401"} {
			for _, code := range []string{"invalid_grant", "invalid_refresh_token", "refresh_token_invalidated"} {
				suffix := "令牌刷新 HTTP " + status + " " + strings.ReplaceAll(code, "_", "!_") + "）"
				matches = append(matches, "last_refresh_error LIKE '%"+suffix+"' ESCAPE '!'")
			}
		}
		if _, err := tx.Exec(`UPDATE app_account_records SET refresh_token_issue='invalid'
			WHERE status='abnormal' AND status_reason='authorization_invalid' AND TRIM(refresh_token)<>''
			AND last_refresh_at<>'' AND last_oauth_refresh_at<=last_refresh_at AND (` + strings.Join(matches, " OR ") + ")"); err != nil {
			return fmt.Errorf("migrate refresh token issues: %w", err)
		}
	}
	if !existing["created_ms"] {
		if err := s.addAccountCreatedMS(tx); err != nil {
			return err
		}
	}
	if !existing["access_expires_unix"] || !existing["image_identity"] {
		if err := s.addAccountDispatchFields(tx, existing); err != nil {
			return fmt.Errorf("add account dispatch fields: %w", err)
		}
	}
	if err := s.removeTokenUniqueness(tx, columns); err != nil {
		return err
	}
	for _, stmt := range []string{
		"CREATE INDEX IF NOT EXISTS app_account_ordinal_idx ON app_account_records (ordinal,id)",
		"CREATE TABLE IF NOT EXISTS app_account_history (seq " + primary + ",account_id BIGINT NOT NULL REFERENCES app_account_records(id) ON DELETE CASCADE,changed_at TEXT NOT NULL,previous_status TEXT NOT NULL,next_status TEXT NOT NULL,reason TEXT NOT NULL)",
		"CREATE INDEX IF NOT EXISTS app_account_history_idx ON app_account_history(account_id,seq)",
		"CREATE INDEX IF NOT EXISTS app_account_created_idx ON app_account_records (created_ms)",
		"CREATE INDEX IF NOT EXISTS app_account_page_v2_idx ON app_account_records (" + accountPageOrder + ")",
		"DROP INDEX IF EXISTS app_account_page_idx",
		"CREATE INDEX IF NOT EXISTS app_account_token_idx ON app_account_records (token_hash)",
		"CREATE INDEX IF NOT EXISTS app_account_image_identity_idx ON app_account_records (image_identity,id)",
		"CREATE INDEX IF NOT EXISTS app_account_receipt_idx ON app_account_records (import_receipt) WHERE import_receipt<>'' AND email IS NULL",
		"CREATE INDEX IF NOT EXISTS app_account_image_idx ON app_account_records (status, source_type, is_signup_token, last_used_at, id)",
		"CREATE INDEX IF NOT EXISTS app_account_dispatch_identity_idx ON app_account_records (" + imageDispatchOrder + ") WHERE " + imageServingSQL,
		"CREATE INDEX IF NOT EXISTS app_account_group_idx ON app_account_records (group_id)",
		"DROP INDEX IF EXISTS app_account_reauthorize_idx",
		"CREATE INDEX IF NOT EXISTS app_account_repair_idx ON app_account_records (email) WHERE " + pooledRepairSQL,
		"CREATE TABLE IF NOT EXISTS app_image_account_leases (id TEXT PRIMARY KEY, account_id BIGINT NOT NULL REFERENCES app_account_records(id) ON DELETE CASCADE, expires_at BIGINT NOT NULL)",
		"CREATE INDEX IF NOT EXISTS app_image_lease_expiry_idx ON app_image_account_leases (expires_at)",
		"CREATE INDEX IF NOT EXISTS app_image_lease_account_idx ON app_image_account_leases (account_id,expires_at)",
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	// Leases held by older workers may already be generating. Count them as
	// admitted until they are settled or expire.
	if err := s.addMissingColumns(tx, "app_image_account_leases", "admitted BOOLEAN NOT NULL DEFAULT TRUE"); err != nil {
		return err
	}
	var marker string
	err = tx.QueryRow("SELECT name FROM app_migrations WHERE name = 'account_columns_v2'").Scan(&marker)
	if err == nil {
		return s.finishAccountEmailMigration(tx)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	items, _, err := readCollectionRows[Account](tx, accountRows)
	if err != nil {
		return err
	}
	inserts := make([]accountInsert, 0, len(items))
	for i := range items {
		item := &items[i]
		item.ID, item.ImageInflight = 0, 0
		item.Status = migratedAccountStatus(item.Status)
		item.ImportPendingStatus = migratedAccountStatus(item.ImportPendingStatus)
		inserts = append(inserts, accountInsert{ordinal: int64(i), row: item})
	}
	if err := s.insertAccountRowsTx(tx, inserts, migrateAccountRows); err != nil {
		return fmt.Errorf("migrate structured accounts: %w", err)
	}
	if _, err := tx.Exec("INSERT INTO app_migrations (name) VALUES ('account_columns_v2')"); err != nil {
		return err
	}
	return s.finishAccountEmailMigration(tx)
}

func accountSelectColumns() string { return "id,image_inflight," + accountCodec.columns() }
func scanAccount(row sqlScanner) (Account, error) {
	var id int64
	var inflight int
	a, err := accountCodec.scan(row, &id, &inflight)
	a.ID, a.ImageInflight = id, inflight
	return a, err
}
func readAccountRecords(q rowQueryer, suffix string, args ...any) ([]Account, error) {
	return readAccountColumns(q, accountCodec, suffix, args...)
}
func readAccountColumns(q rowQueryer, codec structSQLCodec[Account], suffix string, args ...any) ([]Account, error) {
	rows, err := q.Query("SELECT id,image_inflight,"+codec.columns()+" FROM app_account_records "+suffix, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Account{}
	for rows.Next() {
		var id int64
		var inflight int
		a, err := codec.scan(rows, &id, &inflight)
		a.ID, a.ImageInflight = id, inflight
		if err != nil {
			return nil, err
		}
		items = append(items, a)
	}
	return items, rows.Err()
}
func (s *Store) AccountByEmail(email string) (Account, bool, error) {
	return s.findAccount("email", normalizeAccountEmail(email))
}
func (s *Store) AccountByID(id int64) (Account, bool, error) { return s.findAccount("id", id) }
func (s *Store) findAccount(column string, value any) (Account, bool, error) {
	a, err := scanAccount(s.db.QueryRow("SELECT "+accountSelectColumns()+" FROM app_account_records WHERE "+column+"="+s.bind(1)+" ORDER BY id LIMIT 1", value))
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, false, nil
	}
	return a, err == nil, err
}

// Banned email-only records are administrative entries and have no serving credential.
func storedAccountKey(a Account) string {
	if a.AccessToken == "" && a.Status == AccountBanned && validAccountEmail(ptrString(a.Email)) {
		return "banned-email:" + accountEmailKey(a.Email)
	}
	if a.AccessToken == "" {
		return ""
	}
	return hashKey(a.AccessToken)
}

type accountInsert struct {
	ordinal int64
	row     *Account
}

type accountInsertMode uint8

const (
	insertAccountRows accountInsertMode = iota
	insertAccountRowsWithIDs
	migrateAccountRows
)

// Ordinary inserts and legacy imports share one statement. Migration carries
// forward existing references and unknown timestamps instead of creating them.
func (s *Store) insertAccountRowsTx(tx *sql.Tx, inserts []accountInsert, mode accountInsertMode) error {
	if len(inserts) > 0 {
		defer s.imageMiss.invalidate()
	}
	for batch := range slices.Chunk(inserts, 100) {
		values := make([]any, 0, len(batch)*(5+len(accountCodec.fields)))
		groups := make([]string, 0, len(batch))
		var byOrdinal map[int64]*Account
		if mode == insertAccountRowsWithIDs {
			byOrdinal = make(map[int64]*Account, len(batch))
		}
		for _, insert := range batch {
			next := *insert.row
			var before Account
			if mode == migrateAccountRows {
				before = next
			} else if strings.TrimSpace(ptrString(next.UpdatedAt)) == "" {
				now := nowISO()
				next.UpdatedAt = &now
			}
			next, err := s.prepareAccountWriteTx(tx, before, next)
			if err != nil {
				return fmt.Errorf("account %d: %w", insert.ordinal, err)
			}
			fields, err := accountCodec.values(next)
			if err != nil {
				return err
			}
			groups = append(groups, "("+s.placeholders(5+len(fields), len(values)+1)+")")
			values = append(values, insert.ordinal, storedAccountKey(next), accountCreatedMS(next.CreatedAt), accountTokenTimes(next).ExpiresAt, imageIdentity(next))
			values = append(values, fields...)
			if byOrdinal != nil {
				*insert.row = next
				byOrdinal[insert.ordinal] = insert.row
			}
		}
		query := "INSERT INTO app_account_records (ordinal,token_hash,created_ms,access_expires_unix,image_identity," + accountCodec.columns() + ") VALUES " + strings.Join(groups, ",")
		if byOrdinal == nil {
			if _, err := tx.Exec(query, values...); err != nil {
				return err
			}
			continue
		}
		rows, err := tx.Query(query+" RETURNING ordinal,id", values...)
		if err != nil {
			return err
		}
		// Neither database guarantees that RETURNING follows input order.
		for rows.Next() {
			var ordinal, id int64
			if err := rows.Scan(&ordinal, &id); err != nil {
				rows.Close()
				return err
			}
			row := byOrdinal[ordinal]
			if row == nil {
				rows.Close()
				return errors.New("unexpected account insert ordinal")
			}
			row.ID = id
			delete(byOrdinal, ordinal)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(byOrdinal) > 0 {
			return errors.New("missing account insert result")
		}
	}
	return nil
}

// Only changed columns are written. Inflight is owned exclusively by lease SQL,
// so a token refresh or a stale administrative snapshot cannot reset slots.
func (s *Store) writeAccountTx(tx *sql.Tx, before, next Account) error {
	return s.writeAccountVersionTx(tx, before, &next)
}

// A caller continuing a multi-step refresh must compare against the exact
// version it wrote, without rereading a possibly newer concurrent revision.
func (s *Store) writeAccountVersionTx(tx *sql.Tx, before Account, row *Account) error {
	next, err := s.prepareAccountWriteTx(tx, before, *row)
	if err != nil {
		return err
	}
	// This timestamp belongs to the successful local write, not a caller's
	// potentially stale snapshot. No-op saves keep the previous timestamp.
	next.UpdatedAt = before.UpdatedAt
	oldValues, err := accountCodec.values(before)
	if err != nil {
		return err
	}
	newValues, err := accountCodec.values(next)
	if err != nil {
		return err
	}
	sets, args := []string{}, []any{}
	for i, field := range accountCodec.fields {
		if reflect.DeepEqual(oldValues[i], newValues[i]) {
			continue
		}
		args = append(args, newValues[i])
		sets = append(sets, field.name+"="+s.bind(len(args)))
		if field.name == "created_at" {
			args = append(args, accountCreatedMS(next.CreatedAt))
			sets = append(sets, "created_ms="+s.bind(len(args)))
		}
	}
	if storedAccountKey(next) != storedAccountKey(before) {
		args = append(args, storedAccountKey(next))
		sets = append(sets, "token_hash="+s.bind(len(args)))
	}
	if next.AccessToken != before.AccessToken || !reflect.DeepEqual(before.ExpiresAt, next.ExpiresAt) {
		args = append(args, accountTokenTimes(next).ExpiresAt)
		sets = append(sets, "access_expires_unix="+s.bind(len(args)))
	}
	if next.AccessToken != before.AccessToken || ptrString(next.AccountID) != ptrString(before.AccountID) ||
		ptrString(next.UserID) != ptrString(before.UserID) || accountEmailKey(next.Email) != accountEmailKey(before.Email) {
		args = append(args, imageIdentity(next))
		sets = append(sets, "image_identity="+s.bind(len(args)))
	}
	if len(sets) == 0 {
		*row = next
		return nil
	}
	defer s.imageMiss.invalidate()
	updatedAt := nowISO()
	args = append(args, updatedAt)
	sets = append(sets, "updated_at="+s.bind(len(args)))
	args = append(args, before.ID)
	_, err = tx.Exec("UPDATE app_account_records SET "+strings.Join(sets, ",")+" WHERE id="+s.bind(len(args)), args...)
	profileChanged := accountEmailKey(before.Email) != accountEmailKey(next.Email) || before.GroupID != next.GroupID || before.Proxy != next.Proxy || before.SourceType != next.SourceType || before.Type != next.Type || before.AccessToken != next.AccessToken || before.MFAStatus != next.MFAStatus || before.PasswordStatus != next.PasswordStatus
	if err == nil && (before.Status != next.Status || profileChanged) {
		reason := "账号资料或管理操作"
		switch {
		case profileChanged && before.Status == next.Status:
			reason = "账号资料更新"
		case next.StatusReason != "":
			reason = next.StatusReason.label()
		case next.LastRefreshAt != before.LastRefreshAt:
			reason = firstNonEmpty(next.LastRefreshError, "额度刷新")
		case next.LastErrorAt != before.LastErrorAt:
			reason = next.LastError
		case next.LastSuccessAt != before.LastSuccessAt:
			reason = "调用成功"
		}
		_, err = tx.Exec("INSERT INTO app_account_history(account_id,changed_at,previous_status,next_status,reason) VALUES ("+s.placeholders(5, 1)+")", before.ID, nowISO(), before.Status, next.Status, reason)
	}
	if err == nil {
		next.UpdatedAt = &updatedAt
		*row = next
	}
	return err
}
func (s *Store) validateAccountReferencesTx(tx *sql.Tx, before, next Account) error {
	if id := strings.TrimSpace(next.GroupID); id != "" && id != before.GroupID {
		var exists int
		if err := tx.QueryRow("SELECT COUNT(*) FROM app_account_groups WHERE id="+s.bind(1), id).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return errors.New("账号组不存在")
		}
	}
	if next.Proxy != before.Proxy && strings.HasPrefix(next.Proxy, "group:") {
		if err := lockCollectionRows(s, tx, "proxy_references"); err != nil {
			return err
		}
		return s.ensureProxyGroupExistsTx(tx, strings.TrimPrefix(next.Proxy, "group:"))
	}
	return nil
}
func (s *Store) deleteAccountIDTx(tx *sql.Tx, id int64) error {
	defer s.imageMiss.invalidate()
	if _, err := tx.Exec("DELETE FROM app_image_account_leases WHERE account_id="+s.bind(1), id); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM app_account_records WHERE id="+s.bind(1), id)
	return err
}

// Row-scoped updates lock only the selected account on PostgreSQL. Callbacks
// retain the old collection signature to allow existing conditional merges, but
// receive a single row, never the whole pool. Returning no rows deletes it.
func (s *Store) UpdateAccountByID(id int64, mutate func([]Account) []Account) error {
	return s.updateAccountRecord("id", id, mutate, "")
}
func (s *Store) UpdateAccountByEmail(email string, mutate func([]Account) []Account) error {
	return s.updateAccountRecord("email", normalizeAccountEmail(email), mutate, "")
}
func (s *Store) updateAccountRecord(column string, value any, mutate func([]Account) []Account, importID string) error {
	defer s.imageMiss.invalidate()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if column == "email" {
		if err := lockCollectionRows(s, tx, "accounts"); err != nil {
			return err
		}
	}
	suffix := "WHERE " + column + "=" + s.bind(1) + " ORDER BY id LIMIT 2"
	if s.backend == "postgres" {
		suffix += " FOR UPDATE"
	}
	items, err := readAccountRecords(tx, suffix, value)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return tx.Commit()
	}
	if len(items) > 1 {
		return errors.New("account identity is not unique")
	}
	before, err := cloneSQLRecord(items[0])
	if err != nil {
		return err
	}
	next := mutate(items)
	if len(next) > 1 {
		return errors.New("single account update cannot insert rows")
	}
	if len(next) == 0 {
		err = s.deleteAccountIDTx(tx, before.ID)
	} else {
		err = s.writeAccountVersionTx(tx, before, &next[0])
	}
	if err != nil {
		return err
	}
	if err := s.checkImportOpen(tx, importID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) updateSelectedAccounts(ctx context.Context, emails []string, mutate func([]Account)) (int, error) {
	defer s.imageMiss.invalidate()
	if len(emails) == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// Serialize group removal with assignment without locking unrelated accounts.
	if err := lockCollectionRows(s, tx, accountRows.name); err != nil {
		return 0, err
	}
	filter, arg := s.accountEmailFilter(emails)
	if s.backend == "postgres" {
		filter += " FOR UPDATE"
	}
	items, err := readAccountRecords(tx, filter, arg)
	if err != nil {
		return 0, err
	}
	before, err := cloneSQLRecord(items)
	if err != nil {
		return 0, err
	}
	mutate(items)
	for i := range items {
		if err := s.writeAccountVersionTx(tx, before[i], &items[i]); err != nil {
			return 0, err
		}
	}
	return len(items), tx.Commit()
}

func replaceStructuredAccounts(s *Store, mutate func([]Account) []Account, extra func(*sql.Tx) error) error {
	return s.mutateIdentities(nil, nil, mutate, extra)
}

func (s *Store) updateIdentities(items []Account, mutate func([]Account) []Account) error {
	return s.updateIdentitiesTx(items, mutate, nil)
}
func (s *Store) updateIdentitiesTx(items []Account, mutate func([]Account) []Account, extra func(*sql.Tx) error) error {
	ids := make([]int64, 0, len(items))
	emails := make([]string, 0, len(items))
	var receipts []string
	for _, item := range items {
		if item.ID > 0 {
			ids = append(ids, item.ID)
		} else if email := accountEmailKey(item.Email); email != "" {
			emails = append(emails, email)
		} else if item.ImportReceipt != "" {
			receipts = append(receipts, item.ImportReceipt)
		}
	}
	return s.mutateAccountSet(ids, emails, receipts, mutate, extra, nil)
}

func (s *Store) mutateIdentities(scope []int64, emails []string, mutate func([]Account) []Account, extra func(*sql.Tx) error) error {
	return s.mutateAccountSet(scope, emails, nil, mutate, extra, nil)
}

func (s *Store) mutateAccountSet(scope []int64, emails, receipts []string, mutate func([]Account) []Account, extra func(*sql.Tx) error, mergedInto map[int64]int64) error {
	defer s.imageMiss.invalidate()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockCollectionRows(s, tx, "accounts"); err != nil {
		return err
	}
	suffix := "ORDER BY ordinal,id"
	var args []any
	var ordinal int64
	scoped := scope != nil || emails != nil
	if scoped {
		idsJSON, _ := json.Marshal(append([]int64{}, scope...))
		emailsJSON, _ := json.Marshal(append([]string{}, emails...))
		filter := "WHERE id IN (SELECT value FROM json_each(?)) OR email IN (SELECT value FROM json_each(?)) "
		if s.backend == "postgres" {
			filter = "WHERE id IN (SELECT json_array_elements_text($1::json)::bigint) OR email IN (SELECT json_array_elements_text($2::json)) "
		}
		args = []any{string(idsJSON), string(emailsJSON)}
		if len(receipts) != 0 {
			receiptFilter, data := s.pendingReceiptFilter(receipts, 3)
			filter += "OR (" + receiptFilter + ") "
			args = append(args, data)
		}
		suffix = filter + suffix
		if err := tx.QueryRow("SELECT COALESCE(MAX(ordinal),-1)+1 FROM app_account_records").Scan(&ordinal); err != nil {
			return err
		}
	}
	if s.backend == "postgres" {
		suffix += " FOR UPDATE"
	}
	original, err := readAccountRecords(tx, suffix, args...)
	if err != nil {
		return err
	}
	// Preserve immutable snapshots even if a callback edits its input slice.
	before, err := cloneSQLRecord(original)
	if err != nil {
		return err
	}
	desired := mutate(original)
	byID, byKey := map[int64]Account{}, map[string]Account{}
	for _, a := range before {
		byID[a.ID] = a
		if key := accountRowKey(a); key != "" {
			byKey[key] = a
		}
	}
	seen := map[int64]bool{}
	// Resolve identity before deleting merged rows and transferring leases.
	retained := map[int64]bool{}
	for _, next := range desired {
		old, ok := byID[next.ID]
		if next.ID == 0 {
			old, ok = byKey[accountRowKey(next)]
		}
		if ok {
			retained[old.ID] = true
		}
	}
	for _, old := range before {
		if retained[old.ID] {
			continue
		}
		if id := mergedInto[old.ID]; id > 0 && retained[id] {
			if err := s.moveAccountReferences(tx, old.ID, id); err != nil {
				return err
			}
		}
		if err := s.deleteAccountIDTx(tx, old.ID); err != nil {
			return err
		}
	}

	var inserts []accountInsert
	for i, next := range desired {
		old, exists := byID[next.ID]
		if next.ID == 0 {
			old, exists = byKey[accountRowKey(next)]
		}
		if exists {
			if seen[old.ID] {
				return errors.New("duplicate accounts id")
			}
			seen[old.ID] = true
			if err := s.writeAccountVersionTx(tx, old, &desired[i]); err != nil {
				return err
			}
			if scoped {
				continue
			}
			if _, err := tx.Exec("UPDATE app_account_records SET ordinal="+s.bind(1)+" WHERE id="+s.bind(2)+" AND ordinal<>"+s.bind(3), i, old.ID, i); err != nil {
				return err
			}
		} else {
			inserts = append(inserts, accountInsert{ordinal: ordinal + int64(i), row: &desired[i]})
		}
	}
	mode := insertAccountRows
	if scoped && extra != nil {
		mode = insertAccountRowsWithIDs
	}
	if err := s.insertAccountRowsTx(tx, inserts, mode); err != nil {
		return err
	}
	if extra != nil {
		if err := extra(tx); err != nil {
			return err
		}
	}
	return tx.Commit()
}
