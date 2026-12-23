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
var errNoImageAccount = errors.New("no available image quota")
var errNoCodexImageAccount = errors.New("no available codex Plus/Team/Pro account")

func imageAccountConcurrency(n int) int {
	if n < 1 {
		return 3
	}
	return n
}
func accountImageKey(a Account) string { return fmt.Sprintf("account:%d", a.ID) }

const imageServingSQL = servingAccountSQL + " AND (image_quota_unknown=TRUE OR quota>0)"
const imageDispatchOrder = "image_quota_unknown, image_identity, is_signup_token, id"
const imageSharedQuotaSQL = `MIN(CASE WHEN status IN ('active','limited') AND NOT image_quota_unknown THEN quota END)`

func imagePeerBlockedSQL(nowMS, now string) string {
	return `image_cooldown_until_ms>` + nowMS + ` OR (status='limited' AND
		COALESCE(NULLIF(rate_limit_reset_at,''),NULLIF(restore_at,''),'9999')>` + now + `)
		OR (status IN ('active','limited') AND NOT image_quota_unknown AND quota<=0)`
}

func imageEligibleSQL(epoch, now string) string {
	return imageServingSQL +
		" AND (access_expires_unix<=0 OR access_expires_unix>" + epoch + ")" +
		" AND (status<>'limited' OR (COALESCE(NULLIF(rate_limit_reset_at,''),NULLIF(restore_at,''),'')<>'' AND COALESCE(NULLIF(rate_limit_reset_at,''),NULLIF(restore_at,''),'')<=" + now + "))"
}

type imageCursorKey struct {
	imageMissKey
	unknown bool
}

// Seek past the entire identity, including other credentials for the same
// upstream account. The cursor is local to a queue and quota tier; leases
// and the shared balance are still enforced across instances by SQL.
func (s *Store) nextImageIdentity(tx *sql.Tx, key imageMissKey, where, tail string, args []any) ([]Account, error) {
	for _, unknown := range []bool{false, true} {
		filter := "WHERE " + where + " AND image_quota_unknown=" + s.bind(len(args)+1)
		params := append(args, unknown)
		cursor, _ := s.imageCursors.Load(imageCursorKey{key, unknown})
		order := " ORDER BY image_identity, is_signup_token, id" + tail
		if cursor != nil {
			items, err := readAccountColumns(tx, dispatchAccountCodec, filter+" AND image_identity>"+s.bind(len(params)+1)+order, append(params, cursor)...)
			if err != nil || len(items) != 0 {
				return items, err
			}
		} else {
			// Prefer a login credential to seed the ring. Subsequent seeks
			// move past the whole identity, regardless of credential kind.
			order = " ORDER BY is_signup_token, id" + tail
		}
		items, err := readAccountColumns(tx, dispatchAccountCodec, filter+order, params...)
		if err != nil || len(items) != 0 {
			return items, err
		}
	}
	return nil, nil
}

// The lease and counter are committed together. Lease IDs make release
// idempotent and independent of token rotation, deletion and other processes.
func (s *Store) acquireImageAccount(ctx context.Context, needCodex bool, plan string, excluded map[string]bool, limit int, ttl time.Duration) (Account, error) {
	return s.acquireImageAccountForID(ctx, needCodex, plan, excluded, limit, ttl, 0)
}

func (s *Store) acquireImageAccountForID(ctx context.Context, needCodex bool, plan string, excluded map[string]bool, limit int, ttl time.Duration, onlyID int64) (Account, error) {
	if err := ctx.Err(); err != nil {
		return Account{}, err
	}
	upload, _ := ctx.Value(imageUploadRequiredKey{}).(bool)
	key := imageMissKey{needCodex, upload, strings.ToLower(plan)}
	var version uint64
	if len(excluded) == 0 && onlyID == 0 {
		var miss error
		version, miss = s.imageMiss.lookup(key)
		if miss != nil {
			imageTimingFrom(ctx).add("image_no_candidate_cache_hits", 1)
			return Account{}, miss
		}
	}
	defer s.monitorDB("image.acquire", time.Now())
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
	observed := time.Now().UTC()
	where := imageEligibleSQL(bind(observed.Unix()), bind(observed.Format(time.RFC3339Nano)))
	if onlyID != 0 {
		where += " AND id=" + bind(onlyID)
	}
	if needCodex {
		where += " AND LOWER(source_type)='codex'"
		if plan != "" {
			where += " AND LOWER(type)=" + bind(strings.ToLower(plan))
		} else {
			where += " AND LOWER(type) IN ('plus','pro','team')"
		}
	}
	// A long series of rejected candidates must not add a correlated
	// subquery or another level of SQL expression nesting per candidate.
	var excludedIDs []int64
	var excludedIdentities []string
	for key, skip := range excluded {
		if !skip {
			continue
		}
		if strings.HasPrefix(key, "account:") {
			if id, err := strconv.ParseInt(strings.TrimPrefix(key, "account:"), 10, 64); err == nil {
				excludedIDs = append(excludedIDs, id)
			}
		}
		if strings.HasPrefix(key, "identity:") {
			excludedIdentities = append(excludedIdentities, strings.TrimPrefix(key, "identity:"))
		}
	}
	if len(excludedIDs) > 0 {
		where += " AND image_identity NOT IN (SELECT image_identity FROM app_account_records WHERE id IN (" + s.placeholders(len(excludedIDs), len(args)+1) + "))"
		for _, id := range excludedIDs {
			args = append(args, id)
		}
	}
	if len(excludedIdentities) > 0 {
		where += " AND image_identity NOT IN (" + s.placeholders(len(excludedIdentities), len(args)+1) + ")"
		for _, identity := range excludedIdentities {
			args = append(args, identity)
		}
	}
	// The peer index bounds all of these checks to a single upstream identity.
	peers := " FROM app_account_records peer WHERE peer.image_identity=app_account_records.image_identity"
	blocked := imagePeerBlockedSQL(bind(observed.UnixMilli()), bind(observed.Format(time.RFC3339Nano)))
	where += " AND NOT EXISTS (SELECT 1" + peers + " AND (" + blocked + " OR image_success_cooldown_until_ms>" + bind(observed.UnixMilli()) + "))"
	beforeUpload := where
	withoutUploadArgs := len(args)
	if upload {
		where += " AND NOT EXISTS (SELECT 1" + peers + " AND image_upload_cooldown_until_ms>" + bind(observed.UnixMilli()) + ")"
	}
	eligibleWhere := where
	argsForEligible := append([]any(nil), args...)
	// Each live lease reserves one possible success. Treat a fully reserved
	// balance as busy until settlement, even on the fallback selection path.
	where += " AND (SELECT SUM(image_inflight)<" + bind(max(1, limit)) + " AND (" +
		imageSharedQuotaSQL + " IS NULL OR SUM(image_inflight)<" + imageSharedQuotaSQL + ")" + peers + ")"
	tail := " LIMIT 1"
	if s.backend == "postgres" {
		tail += " FOR UPDATE SKIP LOCKED"
	}
	var items []Account
	if onlyID != 0 {
		items, err = readAccountColumns(tx, dispatchAccountCodec, "WHERE "+where+tail, args...)
	} else {
		items, err = s.nextImageIdentity(tx, key, where, tail, args)
	}
	if err != nil {
		return Account{}, err
	}
	if len(items) == 0 {
		var busy bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM app_account_records WHERE "+eligibleWhere+")", argsForEligible...).Scan(&busy); err != nil {
			return Account{}, err
		}
		miss := errNoImageAccount
		if needCodex {
			miss = errNoCodexImageAccount
		}
		if !busy && upload {
			var otherwiseAvailable bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM app_account_records WHERE "+beforeUpload+")", args[:withoutUploadArgs]...).Scan(&otherwiseAvailable); err != nil {
				return Account{}, err
			}
			if otherwiseAvailable {
				miss = errImageUploadLimited
			}
		}
		if err := tx.Commit(); err != nil {
			return Account{}, err
		}
		if busy {
			return Account{}, errImageSlotsBusy
		}
		if len(excluded) == 0 && onlyID == 0 {
			s.imageMiss.remember(key, version, miss)
		}
		return Account{}, miss
	}
	account := items[0]
	if s.backend == "postgres" {
		// SKIP LOCKED can choose a different row for the same identity.
		// Serialize its reservations and recheck in a fresh READ COMMITTED
		// snapshot. The transaction lock is automatically released on exit.
		var reserved bool
		if err := tx.QueryRowContext(ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended($1, 1181))", imageIdentity(account)).Scan(&reserved); err != nil {
			return Account{}, err
		}
		if !reserved {
			return Account{}, errImageSlotsBusy
		}
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM app_account_records WHERE "+where+" AND id="+s.bind(len(args)+1)+")", append(args, account.ID)...).Scan(&reserved); err != nil {
			return Account{}, err
		}
		if !reserved {
			return Account{}, errImageSlotsBusy
		}
	}
	lease := randID(24)
	now := nowISO()
	if _, err := tx.Exec("UPDATE app_account_records SET image_inflight=image_inflight+1,last_used_at="+s.bind(1)+",updated_at="+s.bind(2)+" WHERE id="+s.bind(3), now, now, account.ID); err != nil {
		return Account{}, err
	}
	account.imageLeaseExpiry = time.Now().Add(ttl)
	preflight, _ := ctx.Value(imageRemotePreflightKey{}).(bool)
	if _, err := tx.Exec("INSERT INTO app_image_account_leases (id,account_id,expires_at,admitted) VALUES ("+s.placeholders(4, 1)+")", lease, account.ID, account.imageLeaseExpiry.UnixMilli(), !preflight); err != nil {
		return Account{}, err
	}
	if err := tx.Commit(); err != nil {
		return Account{}, err
	}
	if onlyID == 0 {
		s.imageCursors.Store(imageCursorKey{key, account.ImageQuotaUnknown}, imageIdentity(account))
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
	defer s.imageQueue.notifyAll()
	defer s.imageMiss.invalidate()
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
	defer s.monitorDB("image.settle", time.Now())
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
	var peers []Account
	var index int
	if success == nil {
		query := "SELECT id FROM app_account_records WHERE id=" + s.bind(1)
		if s.backend == "postgres" {
			query += " FOR UPDATE"
		}
		err = tx.QueryRow(query, id).Scan(&id)
	} else {
		peers, index, err = s.imagePeersTx(tx, id)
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
		if err := s.settleImagePeersTx(tx, peers, index, *success); err != nil {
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
	codex, plan := isCodexImageRequest(model, resolution), codexPlanTypeFromModel(model)
	key := "web"
	if codex {
		key = "codex:" + plan
	} else if upload, _ := ctx.Value(imageUploadRequiredKey{}).(bool); upload {
		key = "web:upload"
	}
	err := s.store.imageQueue.acquire(ctx, key, func() (bool, error) {
		if state := imageRequestFrom(ctx); state != nil {
			if stopped := state.stopReason(); stopped != nil {
				return false, stopped
			}
		}
		var err error
		account, err = s.store.acquireImageAccount(ctx, codex, plan, excluded, s.imageConcurrency(), imageLeaseTTL)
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
