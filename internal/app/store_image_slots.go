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

const imageServingSQL = servingAccountSQL + " AND (image_quota_unknown=TRUE OR quota>0)"
const imageDispatchOrder = "image_quota_unknown, is_signup_token, COALESCE(last_used_at,''), id"

func imageEligibleSQL(now string) string {
	return imageServingSQL +
		" AND (status<>'limited' OR (COALESCE(NULLIF(rate_limit_reset_at,''),NULLIF(restore_at,''),'')<>'' AND COALESCE(NULLIF(rate_limit_reset_at,''),NULLIF(restore_at,''),'')<=" + now + "))"
}

// The lease and counter are committed together. Lease IDs make release
// idempotent and independent of token rotation, deletion and other processes.
func (s *Store) acquireImageAccount(ctx context.Context, needCodex bool, plan string, excluded map[string]bool, limit int, ttl time.Duration) (Account, error) {
	defer monitorDB("image.acquire", time.Now())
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
	suffix := "WHERE " + where + " ORDER BY " + imageDispatchOrder + " LIMIT 1"
	if s.backend == "postgres" {
		suffix += " FOR UPDATE SKIP LOCKED"
	}
	items, err := readAccountColumns(tx, dispatchAccountCodec, suffix, args...)
	if err != nil {
		return Account{}, err
	}
	if len(items) == 0 {
		var busy bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM app_account_records WHERE "+eligibleWhere+")", argsForEligible...).Scan(&busy); err != nil {
			return Account{}, err
		}
		if err := tx.Commit(); err != nil {
			return Account{}, err
		}
		if busy {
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
	account.imageLeaseExpiry = time.Now().Add(ttl)
	if _, err := tx.Exec("INSERT INTO app_image_account_leases (id,account_id,expires_at) VALUES ("+s.placeholders(3, 1)+")", lease, account.ID, account.imageLeaseExpiry.UnixMilli()); err != nil {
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
	return s.finishImageAccount(a.imageLeaseID, nil)
}

// The lease is the idempotency key. A missing lease means the slot was already
// finalized or reclaimed. A nil outcome releases the slot without charging it.
func (s *Store) finishImageAccount(leaseID string, success *Account) error {
	if leaseID == "" {
		return nil
	}
	defer s.imageQueue.notify("")
	var lastErr error
	for attempt := range 3 {
		retry, err := s.finishImageLeaseTx(leaseID, success)
		if err == nil && !retry {
			return nil
		}
		lastErr = err
		if err != nil && attempt < 2 {
			time.Sleep(time.Duration(attempt+1) * 25 * time.Millisecond)
		}
	}
	if lastErr != nil {
		return lastErr
	}
	return errors.New("image lease changed accounts during release")
}

func (s *Store) finishImageLeaseTx(leaseID string, success *Account) (bool, error) {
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
	// Acquire the account lock before deleting the lease, as in expiry cleanup.
	columns := "id"
	if success != nil {
		columns = accountSelectColumns()
	}
	query := "SELECT " + columns + " FROM app_account_records WHERE id=" + s.bind(1)
	if s.backend == "postgres" {
		query += " FOR UPDATE"
	}
	row := tx.QueryRow(query, id)
	var current Account
	if success == nil {
		err = row.Scan(&current.ID)
	} else {
		current, err = scanAccount(row)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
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
	if success != nil {
		next := current
		applyAccountSuccess(&next, *success, true)
		if err := s.writeAccountTx(tx, current, next); err != nil {
			return false, err
		}
	}
	if _, err := tx.Exec("UPDATE app_account_records SET image_inflight=CASE WHEN image_inflight>0 THEN image_inflight-1 ELSE 0 END WHERE id="+s.bind(1), id); err != nil {
		return false, err
	}
	return false, tx.Commit()
}

func (s *Server) waitImageAccount(ctx context.Context, model, resolution string, excluded map[string]bool) (Account, error) {
	var account Account
	err := s.store.imageQueue.acquire(ctx, "", func() (bool, error) {
		var err error
		account, err = s.store.acquireImageAccount(ctx, isCodexImageRequest(model, resolution), codexPlanTypeFromModel(model), excluded, s.imageConcurrency(), imageLeaseTTL)
		if errors.Is(err, errImageSlotsBusy) {
			return true, nil
		}
		if err != nil && ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, err
	})
	return account, err
}

const imageLeaseTTL = 3 * time.Minute

var errImageLeaseLost = errors.New("生图账号并发租约已失效，请稍后重试")

// Renew by lease ID so an account merge or a token refresh cannot detach the
// worker from its slot. Never recreate a released or expired lease.
func (s *Store) keepImageLease(parent context.Context, a Account, ttl time.Duration) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		expires := a.imageLeaseExpiry
		timer := time.NewTimer(time.Until(expires.Add(-2 * ttl / 3)))
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			now := time.Now()
			// Leave a safety margin before another worker can reclaim the slot.
			cutoff := expires.Add(-ttl / 10)
			if !now.Before(cutoff) {
				cancel(errImageLeaseLost)
				return
			}
			writeCtx, stop := context.WithTimeout(ctx, min(5*time.Second, time.Until(cutoff)))
			result, err := s.db.ExecContext(writeCtx, "UPDATE app_image_account_leases SET expires_at="+s.bind(1)+" WHERE id="+s.bind(2)+" AND expires_at>"+s.bind(3), now.Add(ttl).UnixMilli(), a.imageLeaseID, now.UnixMilli())
			stop()
			if ctx.Err() != nil {
				return
			}
			var n int64
			if err == nil {
				n, err = result.RowsAffected()
			}
			if err != nil {
				traceLogf(ctx, "image lease renewal failed account=%d: %v", a.ID, err)
				timer.Reset(min(5*time.Second, time.Until(cutoff)))
				continue
			}
			if n != 1 {
				cancel(errImageLeaseLost)
				return
			}
			expires = now.Add(ttl)
			timer.Reset(time.Until(now.Add(ttl / 3)))
		}
	}()
	return ctx, func() { cancel(nil); <-done }
}
