package app

import (
	"database/sql"
	"strings"
)

// Only the one-time migration reads legacy labels. API and storage writes
// use AccountStatus directly.
var oldAccountStatuses = []struct {
	legacy AccountStatus
	value  AccountStatus
}{
	{"正常", AccountActive}, {"限流", AccountLimited}, {"异常", AccountAbnormal},
	{"封号", AccountBanned}, {"禁用", AccountDisabled},
}

func migratedAccountStatus(status AccountStatus) AccountStatus {
	for _, pair := range oldAccountStatuses {
		if status == pair.legacy {
			return pair.value
		}
	}
	if status != "" && !status.valid() {
		return AccountAbnormal
	}
	return status
}

func (s *Store) migrateAccountStatuses(tx *sql.Tx) error {
	var done int
	if err := tx.QueryRow("SELECT COUNT(*) FROM app_migrations WHERE name='account_status_codes_v1'").Scan(&done); err != nil {
		return err
	}
	if done == 0 {
		// Keep the conversion set-based, including the deferred import state.
		// IDs, usage counters, leases and updated_at must not change.
		convert := func(column, empty string) string {
			var expr strings.Builder
			expr.WriteString("CASE " + column + " WHEN '' THEN '" + empty + "'")
			for _, pair := range oldAccountStatuses {
				value := string(pair.value)
				expr.WriteString(" WHEN '" + string(pair.legacy) + "' THEN '" + value + "' WHEN '" + value + "' THEN '" + value + "'")
			}
			return expr.String() + " ELSE 'abnormal' END"
		}
		for _, stmt := range []string{
			"DROP INDEX IF EXISTS app_account_text_idx",
			"UPDATE app_account_records SET status=" + convert("status", "active") + ",import_pending_status=" + convert("import_pending_status", ""),
			"UPDATE app_account_history SET previous_status=" + convert("previous_status", "") + ",next_status=" + convert("next_status", ""),
			"INSERT INTO app_migrations(name) VALUES ('account_status_codes_v1')",
		} {
			if _, err := tx.Exec(stmt); err != nil {
				return err
			}
		}
	}
	_, err := tx.Exec("CREATE INDEX IF NOT EXISTS app_account_text_idx ON app_account_records (is_signup_token,id) WHERE " + servingAccountSQL)
	return err
}
