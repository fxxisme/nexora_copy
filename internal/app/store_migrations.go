package app

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Each step commits its rows, schema changes and version together. Existing
// installations keep the original named markers and never replay old imports.
type storeMigration struct {
	name string
	run  func(*sql.Tx) error
}

func (s *Store) migrations() []storeMigration {
	return []storeMigration{
		{"auth_key_columns_v1", s.migrateAuthKeys},
		{"chat_conversations_v1", s.migrateConversations},
		{"image_catalog_v1", s.migrateImageCatalog},
		{"gallery_rows_v1", s.migrateGallery},
		{"log_metrics_v1", s.migrateLogMetrics},
		{"image_task_results_v1", s.migrateTaskResults},
		{"legacy_archive_v1", s.archiveLegacyRows},
		{"drop_import_history_v1", s.dropImportHistory},
		{"drop_image_metadata_v1", func(tx *sql.Tx) error {
			return s.dropObsoleteTables(tx, "app_image_metadata")
		}},
	}
}

func (s *Store) dropImportHistory(tx *sql.Tx) error {
	return s.dropObsoleteTables(tx, "app_import_failures", "app_import_jobs")
}

func (s *Store) dropObsoleteTables(tx *sql.Tx, tables ...string) error {
	// Never fall through to a different schema on the PostgreSQL search path.
	schema := "main"
	if s.backend == "postgres" {
		if err := tx.QueryRow(`SELECT quote_ident(current_schema())`).Scan(&schema); err != nil {
			return err
		}
	}
	for _, table := range tables {
		if _, err := tx.Exec("DROP TABLE IF EXISTS " + schema + "." + table); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) runMigrations() error {
	for _, step := range s.migrations() {
		if err := s.runMigration(step); err != nil {
			return fmt.Errorf("migration %s: %w", step.name, err)
		}
	}
	return nil
}

func (s *Store) runMigration(step storeMigration) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if s.backend == "postgres" {
		if _, err = tx.Exec("SELECT pg_advisory_xact_lock(hashtext('nexora_store_migrations'))"); err != nil {
			return err
		}
	}
	var done bool
	if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM app_migrations WHERE name="+s.bind(1)+")", step.name).Scan(&done); err != nil {
		return err
	}
	if !done {
		if err = step.run(tx); err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO app_migrations(name) VALUES ("+s.bind(1)+")", step.name); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func execStatements(tx *sql.Tx, statements ...string) error {
	for _, stmt := range statements {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// Read a fixed result shape: a cached SELECT * becomes invalid on PostgreSQL
// as soon as this migration adds a column to the underlying table.
func (s *Store) addMissingColumns(tx *sql.Tx, table string, definitions ...string) error {
	query := `SELECT name FROM pragma_table_info(?)`
	if s.backend == "postgres" {
		query = `SELECT attname FROM pg_attribute WHERE attrelid=$1::text::regclass AND attnum>0 AND NOT attisdropped`
	}
	rows, err := tx.Query(query, table)
	if err != nil {
		return err
	}
	defer rows.Close()
	existing := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, def := range definitions {
		name, _, _ := strings.Cut(def, " ")
		if existing[name] {
			continue
		}
		if _, err := tx.Exec("ALTER TABLE " + table + " ADD COLUMN " + def); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) legacyDocumentTx(tx *sql.Tx, name string, dest any) error {
	var raw string
	err := tx.QueryRow("SELECT payload FROM app_documents WHERE name="+s.bind(1), name).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = json.Unmarshal([]byte(raw), dest); err != nil {
		return fmt.Errorf("decode legacy %s: %w", name, err)
	}
	return nil
}
