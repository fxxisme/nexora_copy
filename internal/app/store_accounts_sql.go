package app

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
)

type collectionRows struct {
	table, keyColumn, name string
}

var accountRows = collectionRows{"app_accounts", "token_hash", "accounts"}

type rowQueryer interface {
	Query(string, ...any) (*sql.Rows, error)
}

type storedRow struct {
	ordinal int64
	payload string
}

func readCollectionRows[T any](queryer rowQueryer, spec collectionRows) ([]T, map[string]storedRow, error) {
	query := "SELECT " + spec.keyColumn + ", ordinal, payload FROM " + spec.table + " ORDER BY ordinal, " + spec.keyColumn
	rows, err := queryer.Query(query)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	items := []T{}
	stored := map[string]storedRow{}
	for rows.Next() {
		var key, payload string
		var ordinal int64
		if err := rows.Scan(&key, &ordinal, &payload); err != nil {
			return nil, nil, err
		}
		var item T
		if err := json.Unmarshal([]byte(payload), &item); err != nil {
			return nil, nil, fmt.Errorf("decode %s row %q: %w", spec.name, key, err)
		}
		items = append(items, item)
		stored[key] = storedRow{ordinal: ordinal, payload: payload}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return items, stored, nil
}

func loadAccountRows(s *Store) ([]Account, error) {
	items, err := readAccountRecords(s.db, "ORDER BY ordinal,id")
	return items, err
}

func lockCollectionRows(s *Store, tx *sql.Tx, name string) error {
	lock := "SELECT version FROM app_collection_locks WHERE name = " + s.bind(1)
	if s.backend == "postgres" {
		lock += " FOR UPDATE"
	}
	var version int64
	if err := tx.QueryRow(lock, name).Scan(&version); err != nil {
		return fmt.Errorf("lock %s collection: %w", name, err)
	}
	return nil
}

func replaceAccountRows(s *Store, mutate func([]Account) []Account) error {
	return replaceStructuredAccounts(s, mutate, nil)
}

func (s *Store) migrateAccountRows() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if s.backend == "postgres" {
		if _, err := tx.Exec("SELECT pg_advisory_xact_lock(hashtext('chatgpt2api_account_rows_v1'))"); err != nil {
			return err
		}
	}
	var marker string
	err = tx.QueryRow("SELECT name FROM app_migrations WHERE name = 'account_rows_v1'").Scan(&marker)
	if err == nil {
		return tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	accounts, err := legacyAccountDocument(tx, s)
	if err != nil {
		return err
	}
	keys, err := legacyAuthKeyDocument(tx, s)
	if err != nil {
		return err
	}
	var accountCount, keyCount int
	if err := tx.QueryRow("SELECT COUNT(*) FROM app_accounts").Scan(&accountCount); err != nil {
		return err
	}
	if err := tx.QueryRow("SELECT COUNT(*) FROM app_auth_keys").Scan(&keyCount); err != nil {
		return err
	}
	if accountCount == 0 {
		for i, account := range accounts {
			if account.AccessToken == "" {
				continue
			}
			encoded, err := json.Marshal(account)
			if err != nil {
				return err
			}
			query := "INSERT INTO app_accounts (token_hash, ordinal, payload) VALUES (" + s.bind(1) + ", " + s.bind(2) + ", " + s.bind(3) + ")"
			if _, err := tx.Exec(query, hashKey(account.AccessToken), i, string(encoded)); err != nil {
				return fmt.Errorf("migrate account %d: %w", i, err)
			}
			accountCount++
		}
	}
	if keyCount == 0 && len(keys) > 0 {
		if _, err := tx.Exec(`DELETE FROM app_migrations WHERE name='auth_key_columns_v1'`); err != nil {
			return err
		}
		for i, key := range normalizeKeys(keys) {
			encoded, err := json.Marshal(key)
			if err != nil {
				return err
			}
			query := "INSERT INTO app_auth_keys (key_id, ordinal, payload) VALUES (" + s.bind(1) + ", " + s.bind(2) + ", " + s.bind(3) + ")"
			if _, err := tx.Exec(query, key.ID, i, string(encoded)); err != nil {
				return fmt.Errorf("migrate auth key %d: %w", i, err)
			}
			keyCount++
		}
	}
	if _, err := tx.Exec("INSERT INTO app_migrations (name) VALUES ('account_rows_v1') ON CONFLICT (name) DO NOTHING"); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if accountCount > 0 || keyCount > 0 {
		log.Printf("storage migrated account rows: accounts=%d auth_keys=%d", accountCount, keyCount)
	}
	return nil
}

func legacyAccountDocument(tx *sql.Tx, s *Store) ([]Account, error) {
	var payload string
	err := tx.QueryRow("SELECT payload FROM app_documents WHERE name = "+s.bind(1), "accounts.json").Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var accounts []Account
	if err := json.Unmarshal([]byte(payload), &accounts); err != nil {
		return nil, fmt.Errorf("decode existing accounts document: %w", err)
	}
	return accounts, nil
}

func legacyAuthKeyDocument(tx *sql.Tx, s *Store) ([]UserKey, error) {
	var payload string
	err := tx.QueryRow("SELECT payload FROM app_documents WHERE name = "+s.bind(1), "auth_keys.json").Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var keys []UserKey
	if strings.HasPrefix(strings.TrimSpace(payload), "[") {
		if err := json.Unmarshal([]byte(payload), &keys); err != nil {
			return nil, fmt.Errorf("decode existing auth keys document: %w", err)
		}
	} else {
		var wrapped authKeysWrap
		if err := json.Unmarshal([]byte(payload), &wrapped); err != nil {
			return nil, fmt.Errorf("decode existing auth keys document: %w", err)
		}
		keys = wrapped.Items
	}
	return keys, nil
}
