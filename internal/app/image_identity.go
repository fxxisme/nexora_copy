package app

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Credentials remain separate admin records. Only capacity, balance and
// cooldowns are scoped to the upstream identity, across Web and Codex.
func imageIdentity(a Account) string {
	for _, field := range []struct{ kind, value string }{
		{"account", chatGPTAccountID(a.AccessToken)},
		{"account", ptrString(a.AccountID)},
		{"user", ptrString(a.UserID)},
		{"email", accountEmailKey(a.Email)},
	} {
		if id := strings.TrimSpace(field.value); id != "" {
			return hashKey(field.kind + ":" + strings.ToLower(id))
		}
	}
	return storedAccountKey(a)
}

// Lock siblings in the same order for probe updates and lease settlement.
// Only the requested identity is read, even on very large pools.
func (s *Store) imagePeersTx(tx *sql.Tx, id int64) ([]Account, int, error) {
	suffix := "WHERE image_identity=(SELECT image_identity FROM app_account_records WHERE id=" + s.bind(1) + ") ORDER BY id"
	if s.backend == "postgres" {
		suffix += " FOR UPDATE"
	}
	rows, err := readAccountRecords(tx, suffix, id)
	if err != nil {
		return nil, -1, err
	}
	for i := range rows {
		if rows[i].ID == id {
			return rows, i, nil
		}
	}
	return nil, -1, sql.ErrNoRows
}

func sameImageQuotaVersion(a, b Account) bool {
	return a.Status == b.Status && a.StatusReason == b.StatusReason && a.Quota == b.Quota &&
		a.ImageQuotaUnknown == b.ImageQuotaUnknown && a.QuotaCheckedAt == b.QuotaCheckedAt &&
		a.QuotaConfirmedAt == b.QuotaConfirmedAt && a.LastSuccessAt == b.LastSuccessAt &&
		a.LastErrorAt == b.LastErrorAt && a.LastRefreshAt == b.LastRefreshAt &&
		ptrString(a.RestoreAt) == ptrString(b.RestoreAt) && ptrString(a.RateLimitResetAt) == ptrString(b.RateLimitResetAt) &&
		ptrString(a.RateLimitedAt) == ptrString(b.RateLimitedAt)
}

// An identity lock serializes admission with sibling probes and settlements.
// Do not use the lease expiry for ordering: a heartbeat can change it.
func (s *Store) admittedImagePeersTx(ctx context.Context, tx *sql.Tx, a Account) (int, error) {
	if a.imageLeaseID == "" {
		return 0, nil
	}
	query := `SELECT COUNT(CASE WHEN id=` + s.bind(1) + ` AND account_id=` + s.bind(2) + ` THEN 1 END),
		COUNT(CASE WHEN id<>` + s.bind(3) + ` AND admitted THEN 1 END)
		FROM app_image_account_leases WHERE account_id IN
		(SELECT id FROM app_account_records WHERE image_identity=` + s.bind(4) + `) AND expires_at>` + s.bind(5)
	var live, admitted int
	if err := tx.QueryRowContext(ctx, query, a.imageLeaseID, a.ID, a.imageLeaseID, imageIdentity(a), time.Now().UnixMilli()).Scan(&live, &admitted); err != nil {
		return 0, err
	}
	if live != 1 {
		return 0, errImageLeaseLost
	}
	return admitted, nil
}

func imageQuotaSnapshotStale(peers []Account, current, observed Account) bool {
	if !sameImageQuotaVersion(current, observed) {
		return true
	}
	start := ptrString(observed.LastUsedAt)
	for _, peer := range peers {
		if peer.ID != current.ID && peer.Status.available() && (peer.QuotaCheckedAt > start ||
			peer.LastSuccessAt > start || peer.LastErrorAt > start || peer.LastRefreshAt > start ||
			ptrString(peer.RateLimitedAt) > start) {
			return true
		}
	}
	return false
}

// Quota is an observation, not a debit. The lease is charged exactly once
// when a result is delivered, even when a second preflight finishes late.
func (s *Store) syncImagePreflightQuota(ctx context.Context, observed, info Account) error {
	if observed.ID == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	peers, index, err := s.imagePeersTx(tx, observed.ID)
	if err != nil {
		return err
	}
	current := peers[index]
	if !sameAccountSession(current, observed) || !current.Status.available() || current.ImportPendingStatus != "" ||
		imageIdentity(current) != imageIdentity(observed) {
		return errImportChanged
	}
	admitted, err := s.admittedImagePeersTx(ctx, tx, observed)
	if err != nil {
		return err
	}
	syncQuota := !info.ImageQuotaUnknown && info.Quota >= 0
	if syncQuota && imageQuotaSnapshotStale(peers, current, observed) {
		imageTimingFrom(ctx).add("preflight_quota_stale", 1)
		syncQuota = false
	}
	var denied AccountStatusReason
	for _, peer := range peers {
		if !peer.Status.available() || peer.ImportPendingStatus != "" {
			continue
		}
		if syncQuota {
			next := peer
			mergeRefreshedAccount(&next, info)
			if err := s.writeAccountTx(tx, peer, next); err != nil {
				return err
			}
			peer = next
		}
		if !peer.ImageQuotaUnknown && peer.Quota <= admitted {
			denied = reasonQuota
		} else if peer.Status == AccountLimited && denied == "" {
			reset, err := parseAccountTime(firstNonEmpty(ptrString(peer.RateLimitResetAt), ptrString(peer.RestoreAt)))
			if err != nil || reset.After(time.Now()) {
				denied = reasonRate
			}
		}
	}
	if observed.imageLeaseID != "" && denied == "" && (info.ImageQuotaUnknown || info.Quota > 0) {
		res, err := tx.ExecContext(ctx, "UPDATE app_image_account_leases SET admitted=TRUE WHERE id="+s.bind(1)+" AND account_id="+s.bind(2)+" AND expires_at>"+s.bind(3),
			observed.imageLeaseID, observed.ID, time.Now().UnixMilli())
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return errImageLeaseLost
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if syncQuota {
		s.imageMiss.invalidate()
		imageTimingFrom(ctx).add("preflight_quota_synced", 1)
	}
	if denied != "" && (info.ImageQuotaUnknown || info.Quota != 0) {
		imageTimingFrom(ctx).add("preflight_local_denials", 1)
		return &imagePreflightError{reason: denied, localDecision: true}
	}
	return nil
}

func (s *Store) settleImagePeersTx(tx *sql.Tx, peers []Account, index int, success Account) error {
	current := peers[index]
	if !sameAccountSession(current, success) || current.Status.protected() || imageIdentity(current) != imageIdentity(success) {
		return nil
	}
	next := current
	// Until the next confirmed refresh, use the smallest known balance.
	for _, peer := range peers {
		if peer.Status.available() && !peer.ImageQuotaUnknown && (next.ImageQuotaUnknown || peer.Quota < next.Quota) {
			next.Quota, next.ImageQuotaUnknown = peer.Quota, false
		}
	}
	applyAccountSuccess(&next, success, true)
	until := int64(0)
	if success.imageSuccessCooldown > 0 {
		until = time.Now().Add(success.imageSuccessCooldown).UnixMilli()
	}
	for i, peer := range peers {
		updated := peer
		if i == index {
			updated = next
		}
		updated.ImageTimeoutCount, updated.ImageCooldownUntil = 0, 0
		updated.ImageSuccessCooldownUntil = max(peer.ImageSuccessCooldownUntil, until)
		if i != index && peer.Status.available() && next.Status.available() && !next.ImageQuotaUnknown {
			updated.Quota, updated.ImageQuotaUnknown = next.Quota, false
			if next.Quota == 0 {
				markImageQuotaExhausted(&updated, next.LastSuccessAt)
			}
		}
		if err := s.writeAccountTx(tx, peer, updated); err != nil {
			return err
		}
	}
	return nil
}

func isImageResultTimeout(err error) bool {
	var timeout *imageTimeoutError
	return errors.As(err, &timeout) && (timeout.code == "image_generation_timeout" || timeout.code == "image_poll_timeout")
}

func (s *Store) recordImageCooldown(observed Account, cause error, now time.Time, location *time.Location) error {
	if observed.ID <= 0 || (!isImageResultTimeout(cause) && !isImageUploadLimited(cause)) {
		return nil
	}
	defer s.imageMiss.invalidate()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	peers, index, err := s.imagePeersTx(tx, observed.ID)
	if err != nil {
		return err
	}
	if !sameAccountSession(peers[index], observed) || !peers[index].Status.available() ||
		imageIdentity(peers[index]) != imageIdentity(observed) {
		return nil
	}
	var count int
	for _, peer := range peers {
		count = max(count, peer.ImageTimeoutCount)
	}
	count = min(count+1, 8)
	upload := isImageUploadLimited(cause)
	delay := time.Duration(count) * 15 * time.Minute
	if upload {
		delay = rateLimitRestoreDelayAt(cause, now, location)
	}
	until := now.Add(delay).UnixMilli()
	for i, peer := range peers {
		next := peer
		if upload {
			next.ImageUploadCooldownUntil = max(peer.ImageUploadCooldownUntil, until)
		} else {
			next.ImageTimeoutCount = count
			next.ImageCooldownUntil = max(peer.ImageCooldownUntil, until)
		}
		if i == index {
			next.LastErrorAt, next.LastError = now.UTC().Format(time.RFC3339Nano), "生图结果超时"
			if upload {
				next.LastError = "参考图上传限流"
			}
		}
		if err := s.writeAccountTx(tx, peer, next); err != nil {
			return err
		}
	}
	return tx.Commit()
}
