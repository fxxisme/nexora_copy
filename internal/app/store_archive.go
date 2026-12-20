package app

import (
	"database/sql"
	"errors"
)

// Move only superseded sources. A byte-for-byte copy and the version marker
// must commit in the same transaction as the removal from the live tables.
func (s *Store) archiveLegacyRows(tx *sql.Tx) error {
	if err := execStatements(tx, `CREATE TABLE IF NOT EXISTS app_legacy_archive(
 source TEXT NOT NULL,object_key TEXT NOT NULL,ordinal BIGINT NOT NULL,payload TEXT NOT NULL,archived_at TEXT NOT NULL,
 PRIMARY KEY(source,object_key))`); err != nil {
		return err
	}
	var ready int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM app_migrations WHERE name IN ('account_rows_v1','account_columns_v2','auth_key_columns_v1','image_task_rows_v2','image_task_results_v1','image_catalog_v1','gallery_rows_v1','chat_conversations_v1')`).Scan(&ready); err != nil {
		return err
	}
	if ready != 8 {
		return errors.New("source migrations incomplete")
	}
	const names = `('accounts.json','auth_keys.json','image_tasks.json','chat_conversations.json','image_tags.json','gallery.json')`
	now := nowISO()
	for _, spec := range []struct{ table, key, ordinal, filter string }{{"app_accounts", "token_hash", "ordinal", "1=1"}, {"app_documents", "name", "0", "name IN " + names}} {
		source := "'" + spec.table + "'"
		if _, err := tx.Exec(`INSERT INTO app_legacy_archive(source,object_key,ordinal,payload,archived_at) SELECT `+source+","+spec.key+","+spec.ordinal+",payload,"+s.bind(1)+" FROM "+spec.table+" WHERE "+spec.filter+" ON CONFLICT(source,object_key) DO NOTHING", now); err != nil {
			return err
		}
		matches := "a.source=" + source + " AND a.object_key=old." + spec.key + " AND a.payload=old.payload"
		if spec.ordinal != "0" {
			matches += " AND a.ordinal=old.ordinal"
		}
		var incomplete bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM " + spec.table + " old WHERE " + spec.filter + " AND NOT EXISTS(SELECT 1 FROM app_legacy_archive a WHERE " + matches + "))").Scan(&incomplete); err != nil {
			return err
		}
		if incomplete {
			return errors.New("legacy archive mismatch: " + spec.table)
		}
		if _, err := tx.Exec("DELETE FROM " + spec.table + " AS old WHERE " + spec.filter + " AND EXISTS(SELECT 1 FROM app_legacy_archive a WHERE " + matches + ")"); err != nil {
			return err
		}
	}
	return nil
}
