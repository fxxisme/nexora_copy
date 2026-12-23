package app

import (
	"database/sql"
	"strings"
)

func accountRowKey(a Account) string {
	if email := accountEmailKey(a.Email); email != "" {
		return "email:" + email
	}
	return ""
}

func (s *Store) removeTokenUniqueness(tx *sql.Tx, columns []string) error {
	if s.backend == "postgres" {
		_, err := tx.Exec("ALTER TABLE app_account_records DROP CONSTRAINT IF EXISTS app_account_records_token_hash_key")
		return err
	}
	var unique int
	if err := tx.QueryRow(`SELECT count(*) FROM pragma_index_list('app_account_records') i
		WHERE i."unique"=1 AND EXISTS (SELECT 1 FROM pragma_index_info(i.name) WHERE name='token_hash')`).Scan(&unique); err != nil || unique == 0 {
		return err
	}
	// SQLite cannot drop an inline UNIQUE constraint. Save child rows before
	// dropping the parent, including when foreign key cascades are enabled.
	var children []string
	for _, table := range []string{"app_account_history", "app_image_account_leases"} {
		var exists int
		if err := tx.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?", table).Scan(&exists); err != nil {
			return err
		}
		if exists != 0 {
			if _, err := tx.Exec("CREATE TEMP TABLE saved_" + table + " AS SELECT * FROM " + table); err != nil {
				return err
			}
			children = append(children, table)
		}
	}
	names := "id,ordinal,token_hash,image_inflight,created_ms,access_expires_unix,image_identity," + accountCodec.columns()
	for _, stmt := range []string{
		"CREATE TABLE app_account_rebuild (" + strings.Join(columns, ",") + ",created_ms BIGINT,access_expires_unix BIGINT NOT NULL DEFAULT 0,image_identity TEXT NOT NULL DEFAULT '')",
		"INSERT INTO app_account_rebuild (" + names + ") SELECT " + names + " FROM app_account_records",
		"UPDATE sqlite_sequence SET seq=max(seq,coalesce((SELECT seq FROM sqlite_sequence WHERE name='app_account_records'),0)) WHERE name='app_account_rebuild'",
		"DROP TABLE app_account_records",
		"ALTER TABLE app_account_rebuild RENAME TO app_account_records",
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	for _, table := range children {
		if _, err := tx.Exec("INSERT OR IGNORE INTO " + table + " SELECT * FROM saved_" + table); err != nil {
			return err
		}
		if _, err := tx.Exec("DROP TABLE saved_" + table); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) moveAccountReferences(tx *sql.Tx, from, to int64) error {
	for _, table := range []string{"app_account_history", "app_image_account_leases"} {
		if _, err := tx.Exec("UPDATE "+table+" SET account_id="+s.bind(1)+" WHERE account_id="+s.bind(2), to, from); err != nil {
			return err
		}
	}
	_, err := tx.Exec("UPDATE app_account_records SET image_inflight=(SELECT COUNT(*) FROM app_image_account_leases WHERE account_id="+s.bind(1)+") WHERE id="+s.bind(2), to, to)
	return err
}

func (s *Store) finishAccountEmailMigration(tx *sql.Tx) error {
	if err := s.migrateAccountStatuses(tx); err != nil {
		return err
	}
	var migrated int
	if err := tx.QueryRow("SELECT count(*) FROM app_migrations WHERE name='account_email_unique_v1'").Scan(&migrated); err != nil {
		return err
	}
	if migrated == 0 {
		if _, err := tx.Exec("UPDATE app_account_records SET email=NULLIF(lower(trim(email)),'') WHERE email='' OR email<>lower(trim(email))"); err != nil {
			return err
		}
		rows, err := readAccountRecords(tx, `WHERE email IN (SELECT email FROM app_account_records WHERE email IS NOT NULL GROUP BY email HAVING count(*)>1)
			ORDER BY email, CASE status WHEN 'banned' THEN 0 WHEN 'disabled' THEN 1 WHEN 'abnormal' THEN 3 ELSE 2 END, updated_at DESC NULLS LAST,id`)
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			if _, err := tx.Exec(`CREATE TABLE app_account_email_archive AS SELECT * FROM app_account_records
				WHERE email IN (SELECT email FROM app_account_records WHERE email IS NOT NULL GROUP BY email HAVING count(*)>1)`); err != nil {
				return err
			}
		}
		for len(rows) > 0 {
			base := rows[0]
			keep := base
			rows = rows[1:]
			for len(rows) > 0 && accountEmailKey(rows[0].Email) == accountEmailKey(base.Email) {
				old := rows[0]
				rows = rows[1:]
				if keep.Password == nil {
					keep.Password, keep.PasswordStatus = old.Password, old.PasswordStatus
				}
				if keep.MFASecret == nil {
					keep.MFASecret, keep.MFAStatus = old.MFASecret, old.MFAStatus
				}
				if keep.GroupID == "" {
					keep.GroupID = old.GroupID
				}
				keep.Success += old.Success
				keep.Fail += old.Fail
				if err := s.moveAccountReferences(tx, old.ID, keep.ID); err != nil {
					return err
				}
				if err := s.deleteAccountIDTx(tx, old.ID); err != nil {
					return err
				}
			}
			if err := s.writeAccountTx(tx, base, keep); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("INSERT INTO app_migrations(name) VALUES ('account_email_unique_v1')"); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("CREATE UNIQUE INDEX IF NOT EXISTS app_account_email_unique_idx ON app_account_records (lower(trim(email))) WHERE trim(email)<>''"); err != nil {
		return err
	}
	if _, err := tx.Exec("CREATE INDEX IF NOT EXISTS app_account_email_idx ON app_account_records(email)"); err != nil {
		return err
	}
	return tx.Commit()
}
