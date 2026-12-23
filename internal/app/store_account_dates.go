package app

import (
	"database/sql"
	"time"
)

func accountCreatedMS(value *string) any {
	if value == nil {
		return nil
	}
	t, err := parseTimeAny(*value)
	if err != nil {
		t, err = time.Parse(time.DateOnly, *value)
	}
	if err != nil {
		return nil
	}
	return t.UnixMilli()
}

func (s *Store) addAccountCreatedMS(tx *sql.Tx) error {
	if _, err := tx.Exec("ALTER TABLE app_account_records ADD COLUMN created_ms BIGINT"); err != nil {
		return err
	}
	rows, err := tx.Query("SELECT id,created_at FROM app_account_records WHERE created_at IS NOT NULL")
	if err != nil {
		return err
	}
	defer rows.Close()
	values := map[int64]int64{}
	for rows.Next() {
		var id int64
		var value string
		if err := rows.Scan(&id, &value); err != nil {
			return err
		}
		if ms, ok := accountCreatedMS(&value).(int64); ok {
			values[id] = ms
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	stmt, err := tx.Prepare("UPDATE app_account_records SET created_ms=" + s.bind(1) + " WHERE id=" + s.bind(2))
	if err != nil {
		return err
	}
	defer stmt.Close()
	for id, ms := range values {
		if _, err := stmt.Exec(ms, id); err != nil {
			return err
		}
	}
	return nil
}

// Derive the dispatch key and expiry in bounded pages on upgrade. Never
// persist an upstream identifier or a credential in a new plaintext column.
func (s *Store) addAccountDispatchFields(tx *sql.Tx, existing map[string]bool) error {
	if !existing["access_expires_unix"] {
		if _, err := tx.Exec("ALTER TABLE app_account_records ADD COLUMN access_expires_unix BIGINT NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	if !existing["image_identity"] {
		if _, err := tx.Exec("ALTER TABLE app_account_records ADD COLUMN image_identity TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	codec := accountProjection("access_token", "expires_at", "email", "user_id", "account_id")
	stmt, err := tx.Prepare("UPDATE app_account_records SET access_expires_unix=" + s.bind(1) + ",image_identity=" + s.bind(2) + " WHERE id=" + s.bind(3))
	if err != nil {
		return err
	}
	defer stmt.Close()
	var after int64
	for {
		page, err := readAccountColumns(tx, codec, "WHERE id>"+s.bind(1)+" ORDER BY id LIMIT 256", after)
		if err != nil {
			return err
		}
		for _, row := range page {
			after = row.ID
			if _, err := stmt.Exec(accountTokenTimes(row).ExpiresAt, imageIdentity(row), row.ID); err != nil {
				return err
			}
		}
		if len(page) < 256 {
			return nil
		}
	}
}
