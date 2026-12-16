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
