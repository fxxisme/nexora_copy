package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

var errImageSlotsBusy = errors.New("image account concurrency slots are busy")

func imageAccountConcurrency(n int) int {
	if n < 1 {
		return 3
	}
	return n
}
func accountImageKey(a Account) string { return fmt.Sprintf("account:%d", a.ID) }

func imageEligibleSQL(now string) string {
	return servingAccountSQL + " AND (image_quota_unknown=TRUE OR quota>0)" +
		" AND (status<>'limited' OR (COALESCE(NULLIF(rate_limit_reset_at,''),NULLIF(restore_at,''),'')<>'' AND COALESCE(NULLIF(rate_limit_reset_at,''),NULLIF(restore_at,''),'')<=" + now + "))"
}

// The lease and counter are committed together. Lease IDs make release
// idempotent and independent of token rotation, deletion and other processes.
func (s *Store) acquireImageAccount(ctx context.Context, needCodex bool, plan string, excluded map[string]bool, limit int, ttl time.Duration) (Account, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Account{}, err
	}
	defer tx.Rollback()
	if err := s.expireImageLeasesTx(tx); err != nil {
		return Account{}, err
	}
	args := []any{}
	bind := func(value any) string { args = append(args, value); return s.bind(len(args)) }
	where := imageEligibleSQL(bind(nowISO()))
	if needCodex {
		where += " AND LOWER(source_type)='codex'"
		if plan != "" {
			where += " AND LOWER(type)=" + bind(strings.ToLower(plan))
		} else {
			where += " AND LOWER(type) IN ('plus','pro','team')"
		}
	}
	for key, skip := range excluded {
		if !skip {
			continue
		}
		if strings.HasPrefix(key, "account:") {
			if id, err := strconv.ParseInt(strings.TrimPrefix(key, "account:"), 10, 64); err == nil {
				where += " AND id<>" + bind(id)
			}
		}
	}
	eligibleWhere := where
	argsForEligible := append([]any(nil), args...)
	where += " AND image_inflight<" + bind(max(1, limit))
	suffix := "WHERE " + where + " ORDER BY is_signup_token ASC,COALESCE(last_used_at,'') ASC,id ASC LIMIT 1"
	if s.backend == "postgres" {
		suffix += " FOR UPDATE SKIP LOCKED"
	}
	items, err := readAccountRecords(tx, suffix, args...)
	if err != nil {
		return Account{}, err
	}
	if len(items) == 0 {
		var count int
		if err := tx.QueryRow("SELECT COUNT(*) FROM app_account_records WHERE "+eligibleWhere, argsForEligible...).Scan(&count); err != nil {
			return Account{}, err
		}
		if err := tx.Commit(); err != nil {
			return Account{}, err
		}
		if count > 0 {
			return Account{}, errImageSlotsBusy
		}
		if needCodex {
			return Account{}, errors.New("no available codex Plus/Team/Pro account")
		}
		return Account{}, errors.New("no available image quota")
	}
	account := items[0]
	lease := randID(24)
	now := nowISO()
	if _, err := tx.Exec("UPDATE app_account_records SET image_inflight=image_inflight+1,last_used_at="+s.bind(1)+",updated_at="+s.bind(2)+" WHERE id="+s.bind(3), now, now, account.ID); err != nil {
		return Account{}, err
	}
	if _, err := tx.Exec("INSERT INTO app_image_account_leases (id,account_id,expires_at) VALUES ("+s.placeholders(3, 1)+")", lease, account.ID, time.Now().Add(ttl).UnixMilli()); err != nil {
		return Account{}, err
	}
	if err := tx.Commit(); err != nil {
		return Account{}, err
	}
	account.imageLeaseID, account.ImageInflight = lease, account.ImageInflight+1
	account.LastUsedAt, account.UpdatedAt = &now, &now
	return account, nil
}
func (s *Store) cleanupExpiredImageLeases(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.expireImageLeasesTx(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) expireImageLeasesTx(tx *sql.Tx) error {
	rows, err := tx.Query("SELECT DISTINCT account_id FROM app_image_account_leases WHERE expires_at<="+s.bind(1)+" ORDER BY account_id", time.Now().UnixMilli())
	if err != nil {
		return err
	}
	ids := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, id := range ids {
		// Same lock order as acquire/release: account, then its leases.
		query := "SELECT id FROM app_account_records WHERE id=" + s.bind(1)
		if s.backend == "postgres" {
			query += " FOR UPDATE SKIP LOCKED"
		}
		var locked int64
		if err := tx.QueryRow(query, id).Scan(&locked); errors.Is(err, sql.ErrNoRows) {
			continue
		} else if err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM app_image_account_leases WHERE account_id="+s.bind(1)+" AND expires_at<="+s.bind(2), id, time.Now().UnixMilli()); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE app_account_records SET image_inflight=(SELECT COUNT(*) FROM app_image_account_leases WHERE account_id="+s.bind(1)+") WHERE id="+s.bind(2), id, id); err != nil {
			return err
		}
	}
	return nil
}
func (s *Store) releaseImageAccount(a Account) error {
	if a.imageLeaseID == "" {
		return nil
	}
	for range 3 {
		retry, err := s.releaseImageLease(a.imageLeaseID)
		if !retry || err != nil {
			return err
		}
	}
	return errors.New("image lease changed accounts during release")
}
func (s *Store) releaseImageLease(leaseID string) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var id int64
	if err := tx.QueryRow("SELECT account_id FROM app_image_account_leases WHERE id="+s.bind(1), leaseID).Scan(&id); errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	query := "SELECT id FROM app_account_records WHERE id=" + s.bind(1)
	if s.backend == "postgres" {
		query += " FOR UPDATE"
	}
	var locked int64
	if err := tx.QueryRow(query, id).Scan(&locked); errors.Is(err, sql.ErrNoRows) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	result, err := tx.Exec("DELETE FROM app_image_account_leases WHERE id="+s.bind(1)+" AND account_id="+s.bind(2), leaseID, id)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		return true, nil
	}
	if _, err := tx.Exec("UPDATE app_account_records SET image_inflight=CASE WHEN image_inflight>0 THEN image_inflight-1 ELSE 0 END WHERE id="+s.bind(1), id); err != nil {
		return false, err
	}
	return false, tx.Commit()
}

func (s *Server) waitImageAccount(ctx context.Context, model, resolution string, excluded map[string]bool) (Account, error) {
	for {
		account, err := s.store.acquireImageAccount(ctx, isCodexImageRequest(model, resolution), codexPlanTypeFromModel(model), excluded, imageAccountConcurrency(s.cfg.ImageAccountConcurrency), s.imageRequestTimeout()+time.Minute)
		if !errors.Is(err, errImageSlotsBusy) {
			return account, err
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return Account{}, ctx.Err()
		case <-timer.C:
		}
	}
}
