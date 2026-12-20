package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
)

var keyCodec = func() structSQLCodec[UserKey] {
	c := newStructSQLCodec[UserKey]()
	for i, f := range c.fields {
		switch f.name {
		case "id":
			c.fields[i].name = "key_id"
		case "key":
			c.fields[i].name = "key_value"
		}
	}
	return c
}()

// Quota transactions need the limits and period counters, never key material.
var quotaCodec = func() structSQLCodec[UserKey] {
	var c structSQLCodec[UserKey]
	for _, f := range keyCodec.fields {
		if f.name == "key_id" || f.name == "enabled" || strings.HasPrefix(f.name, "image_") || strings.HasPrefix(f.name, "chat_") {
			c.fields = append(c.fields, f)
		}
	}
	return c
}()

var errDuplicateKey = errors.New("用户密钥已存在")

func (s *Store) migrateAuthKeys(tx *sql.Tx) error {
	if err := s.addMissingColumns(tx, "app_auth_keys", keyCodec.definitions()...); err != nil {
		return err
	}
	if _, err := tx.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS app_auth_key_hash_idx ON app_auth_keys(key_hash) WHERE key_hash<>''`); err != nil {
		return err
	}
	rows, err := tx.Query("SELECT key_id,payload FROM app_auth_keys WHERE payload<>'{}' ORDER BY ordinal,key_id")
	if err != nil {
		return err
	}
	defer rows.Close()
	var keys []UserKey
	for rows.Next() {
		var id, raw string
		var k UserKey
		if err := rows.Scan(&id, &raw); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(raw), &k); err != nil {
			return fmt.Errorf("decode legacy key %q: %w", id, err)
		}
		if k.ID != "" && k.ID != id {
			return fmt.Errorf("legacy key ID mismatch for %q", id)
		}
		k.ID = id
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, k := range normalizeKeys(keys) {
		if err := s.saveAuthKeyTx(tx, k); err != nil {
			return fmt.Errorf("migrate user key %q: %w", k.ID, err)
		}
	}
	return nil
}

func keyWriteError(err error) error {
	if err != nil && (strings.Contains(err.Error(), "app_auth_key_hash_idx") || strings.Contains(err.Error(), "app_auth_keys.key_hash")) {
		return errDuplicateKey
	}
	return err
}

func (s *Store) authenticateKey(ctx context.Context, hash string) (UserKey, error) {
	defer s.monitorDB("auth.lookup", time.Now())
	var k UserKey
	// Touch only the matched row. RETURNING also prevents accepting a revoked
	// key between a read and a later last-used update.
	err := s.db.QueryRowContext(ctx, `UPDATE app_auth_keys SET last_used_at=`+s.bind(1)+` WHERE key_hash=`+s.bind(2)+` AND key_hash<>'' AND enabled=TRUE RETURNING key_id,name,role,account_tier`, nowISO(), hash).Scan(&k.ID, &k.Name, &k.Role, &k.AccountTier)
	return k, err
}

func (s *Store) authKey(ctx context.Context, id string) (UserKey, error) {
	return keyCodec.scan(s.db.QueryRowContext(ctx, "SELECT "+keyCodec.columns()+" FROM app_auth_keys WHERE key_id="+s.bind(1), id))
}

func (s *Store) loadKeyTx(tx *sql.Tx, id string, codec structSQLCodec[UserKey]) (UserKey, bool, error) {
	query := "SELECT " + codec.columns() + " FROM app_auth_keys WHERE key_id=" + s.bind(1)
	if s.backend == "postgres" {
		query += " FOR UPDATE"
	}
	k, err := codec.scan(tx.QueryRow(query, id))
	if errors.Is(err, sql.ErrNoRows) {
		return UserKey{}, false, nil
	}
	return k, err == nil, err
}

func (s *Store) loadQuotaTx(tx *sql.Tx, id string) (UserKey, bool, error) {
	return s.loadKeyTx(tx, id, quotaCodec)
}

func (s *Store) saveQuotaTx(tx *sql.Tx, k UserKey) error {
	args := []any{k.ImageDailyUsed, k.ImageMonthlyUsed, k.ImageTotalUsed, k.ImageDailyResetAt, k.ImageMonthlyResetAt,
		k.ChatDailyUsed, k.ChatMonthlyUsed, k.ChatTotalUsed, k.ChatDailyResetAt, k.ChatMonthlyResetAt, k.ID}
	result, err := tx.Exec(`UPDATE app_auth_keys SET (image_daily_used,image_monthly_used,image_total_used,image_daily_reset_at,image_monthly_reset_at,
 chat_daily_used,chat_monthly_used,chat_total_used,chat_daily_reset_at,chat_monthly_reset_at)=(`+s.placeholders(10, 1)+`) WHERE key_id=`+s.bind(11), args...)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return sql.ErrNoRows
	}
	return err
}

func (s *Store) saveAuthKeyTx(tx *sql.Tx, k UserKey) error {
	args, err := keyCodec.values(k)
	if err != nil {
		return err
	}
	sets := []string{"payload='{}'"}
	for i, f := range keyCodec.fields[1:] {
		sets = append(sets, f.name+"="+s.bind(i+1))
	}
	result, err := tx.Exec("UPDATE app_auth_keys SET "+strings.Join(sets, ",")+" WHERE key_id="+s.bind(len(args)), append(args[1:], k.ID)...)
	if err != nil {
		return keyWriteError(err)
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return sql.ErrNoRows
	}
	return err
}

func (s *Store) mutateAuthKey(id string, mutate func(*UserKey) bool) (UserKey, bool, error) {
	return s.mutateKey(id, keyCodec, mutate, s.saveAuthKeyTx)
}

func (s *Store) mutateQuota(id string, mutate func(*UserKey) bool) (bool, error) {
	_, ok, err := s.mutateKey(id, quotaCodec, mutate, s.saveQuotaTx)
	return ok, err
}

func (s *Store) mutateKey(id string, codec structSQLCodec[UserKey], mutate func(*UserKey) bool, save func(*sql.Tx, UserKey) error) (UserKey, bool, error) {
	defer s.monitorDB("auth.update", time.Now())
	tx, err := s.db.Begin()
	if err != nil {
		return UserKey{}, false, err
	}
	defer tx.Rollback()
	k, ok, err := s.loadKeyTx(tx, id, codec)
	if err != nil || !ok || !mutate(&k) {
		return UserKey{}, false, err
	}
	if err = save(tx, k); err != nil {
		return UserKey{}, false, err
	}
	err = tx.Commit()
	return k, err == nil, err
}

func (s *Store) insertAuthKey(db storeExecer, k UserKey, ordinal int) error {
	args, err := keyCodec.values(k)
	if err != nil {
		return err
	}
	args = append(args, ordinal)
	_, err = db.Exec("INSERT INTO app_auth_keys ("+keyCodec.columns()+",ordinal,payload) VALUES ("+s.placeholders(len(args), 1)+",'{}')", args...)
	return keyWriteError(err)
}

func readAuthKeyRows(q rowQueryer, suffix string) ([]UserKey, error) {
	rows, err := q.Query("SELECT " + keyCodec.columns() + " FROM app_auth_keys ORDER BY ordinal,key_id" + suffix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []UserKey
	for rows.Next() {
		k, err := keyCodec.scan(rows)
		if err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

// Bulk replacement is only used by import/maintenance. Lock the rows too so a
// concurrent per-user debit or refund can never be overwritten by a stale copy.
func replaceAuthKeyRows(s *Store, mutate func([]UserKey) []UserKey) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockCollectionRows(s, tx, "auth_keys"); err != nil {
		return err
	}
	suffix := ""
	if s.backend == "postgres" {
		suffix = " FOR UPDATE"
	}
	keys, err := readAuthKeyRows(tx, suffix)
	if err != nil {
		return err
	}
	before := make(map[string]UserKey, len(keys))
	for _, k := range keys {
		if k.LastUsedAt != nil {
			v := *k.LastUsedAt
			k.LastUsedAt = &v
		}
		before[k.ID] = k
	}
	next := normalizeKeys(mutate(append([]UserKey(nil), keys...)))
	seen := map[string]bool{}
	for _, k := range next {
		if seen[k.ID] {
			return errors.New("duplicate user key ID")
		}
		seen[k.ID] = true
	}
	for id := range before {
		if !seen[id] {
			if _, err = tx.Exec("DELETE FROM app_auth_keys WHERE key_id="+s.bind(1), id); err != nil {
				return err
			}
		}
	}
	for i, k := range next {
		if old, exists := before[k.ID]; !exists {
			if err = s.insertAuthKey(tx, k, i); err != nil {
				return err
			}
		} else {
			if !reflect.DeepEqual(k, old) {
				if err = s.saveAuthKeyTx(tx, k); err != nil {
					return err
				}
			}
			if i >= len(keys) || keys[i].ID != k.ID {
				if _, err = tx.Exec("UPDATE app_auth_keys SET ordinal="+s.bind(1)+" WHERE key_id="+s.bind(2), i, k.ID); err != nil {
					return err
				}
			}
		}
	}
	return tx.Commit()
}

func (s *Store) createAuthKey(k UserKey) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockCollectionRows(s, tx, "auth_keys"); err != nil {
		return err
	}
	var ordinal int
	if err = tx.QueryRow("SELECT COALESCE(MAX(ordinal),-1)+1 FROM app_auth_keys").Scan(&ordinal); err != nil {
		return err
	}
	if err = s.insertAuthKey(tx, k, ordinal); err != nil {
		return err
	}
	return tx.Commit()
}
