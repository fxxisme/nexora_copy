package app

import (
	"context"
	"errors"
	"log"
	"strconv"
	"strings"
	"time"
)

const defaultAccountRefreshInterval = 5 * time.Minute

type quotaProbeKind uint8

const (
	quotaAfterRejection quotaProbeKind = iota
	quotaAfterMultipleImages
	quotaAfterRepair
)

type quotaProbe struct {
	id   int64
	kind quotaProbeKind
}

func (s *Server) enqueueQuotaProbe(probe quotaProbe) bool {
	select {
	case s.quotaProbes <- probe:
		return true
	default:
		// The scheduled refresh is the fallback when the queue is full.
		return false
	}
}

// Only an upstream rejection needs an immediate check. Consuming the last
// local credit also sets RateLimitedAt, but does not record a failed call.
func pendingQuotaProbe(a Account) bool {
	if a.Status != AccountLimited || a.StatusReason != reasonQuota || a.ImportPendingStatus != "" || a.AccessToken == "" {
		return false
	}
	if a.Quota > 0 { // Earlier versions retained the pre-rejection estimate.
		return true
	}
	return a.LastErrorAt != "" && a.LastErrorAt == ptrString(a.RateLimitedAt) && a.QuotaConfirmedAt != a.LastErrorAt
}

func (s *Server) runQuotaProbes(ctx context.Context) {
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case probe := <-s.quotaProbes:
			if err := s.runQuotaProbe(ctx, probe); err != nil && ctx.Err() == nil {
				log.Printf("[account-quota-watcher] account_id=%d 额度核对失败: %s", probe.id, accountFailureReason(err))
			}
		}
	}
}

// The quota endpoint may also return profile defaults. Only a full refresh
// should change those, including when a rejected image is probed immediately.
func (c *UpstreamClient) getQuotaSnapshot(ctx context.Context) (Account, error) {
	info, err := c.getImageQuota(ctx)
	info.DefaultModelSlug = nil
	return info, err
}

func (s *Server) refreshWatchedQuota(ctx context.Context, a Account) error {
	now := time.Now()
	quotaDue := accountQuotaRefreshDue(a, now)
	if !quotaDue {
		if !accountOAuthMaintenanceDue(a, now) {
			return nil
		}
		return s.refreshAccountData(ctx, a, nil, nil, nil, true)
	}
	reset, _ := parseAccountTime(ptrString(a.RateLimitResetAt))
	if pendingQuotaProbe(a) && (a.Quota > 0 || reset.After(now)) {
		if accountOAuthMaintenanceDue(a, now) {
			if err := s.refreshAccountData(ctx, a, nil, nil, nil, true); err != nil {
				traceLogf(ctx, "scheduled OAuth refresh failed: %s", accountFailureReason(err))
			}
		}
		return s.probeImageQuota(ctx, a.ID)
	}
	return s.refreshAccountData(ctx, a, nil, nil, (*UpstreamClient).getQuotaSnapshot, true)
}

func (s *Server) probeImageQuota(parent context.Context, id int64) error {
	return s.runQuotaProbe(parent, quotaProbe{id: id})
}

func (s *Server) runQuotaProbe(parent context.Context, probe quotaProbe) error {
	id := probe.id
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	unlock, err := s.quotaProbeLocks.acquire(ctx, strconv.FormatInt(id, 10))
	if err != nil {
		return err
	}
	defer unlock()
	release, err := s.acquireAccountRefreshSlot(ctx)
	if err != nil {
		return err
	}
	defer release()
	a, ok, err := s.store.AccountByID(id)
	if err != nil || !ok || a.AccessToken == "" || a.ImportPendingStatus != "" {
		return err
	}
	switch probe.kind {
	case quotaAfterRejection:
		if !pendingQuotaProbe(a) || !accountQuotaRefreshDue(a, time.Now()) {
			return nil
		}
	case quotaAfterMultipleImages:
		// Another generation may already be reflected upstream but not yet
		// settled locally. Leave that balance to the next periodic check.
		if a.ImageInflight != 0 || (a.Status != AccountActive && !(a.Status == AccountLimited && a.StatusReason == reasonQuota)) {
			return nil
		}
		checked, _ := parseAccountTime(a.QuotaConfirmedAt)
		if used, err := parseAccountTime(a.LastSuccessAt); err != nil || !checked.Before(used) {
			return nil
		}
	case quotaAfterRepair:
		if a.Status != AccountActive || a.ImageInflight != 0 {
			return nil
		}
	}
	if probe.kind == quotaAfterRejection && a.Quota > 0 {
		// Correct legacy estimates even if the network check fails.
		if err := s.updateAccountState(a, func(rows []Account) []Account {
			for i := range rows {
				if sameAccountSession(rows[i], a) && pendingQuotaProbe(rows[i]) {
					rows[i].Quota, rows[i].ImageQuotaUnknown = 0, false
				}
			}
			return rows
		}); err != nil {
			return err
		}
		a.Quota, a.ImageQuotaUnknown = 0, false
	}
	var info Account
	client, err := s.newAccountLoginClient(ctx, a)
	if err == nil {
		info, err = client.getQuotaSnapshot(ctx)
	}
	if err == nil && info.ImageQuotaUnknown && probe.kind != quotaAfterRepair {
		err = errors.New("image_gen quota unavailable")
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			s.recordRefreshFailure(a, err, probe.kind == quotaAfterRepair && accountErrorReason(err).status() != "")
		}
		return err
	}
	// The upstream can still report the pre-generation balance. A later
	// scheduled refresh can reconcile increases, including a new reset window.
	if probe.kind == quotaAfterMultipleImages && !a.ImageQuotaUnknown && info.Quota > a.Quota {
		return nil
	}
	return s.applyAccountInfoRefresh(a, info)
}

func (s *Server) runAccountQuotaWatcher(ctx context.Context, accounts []Account, refresh func(context.Context, Account) error) {
	for ctx.Err() == nil {
		now := time.Now()
		if err := s.store.cleanupExpiredImageLeases(ctx); err != nil && ctx.Err() == nil {
			log.Printf("[account-quota-watcher] 清理过期生图占用失败: %v", err)
		}
		if accounts != nil {
			s.refreshAccountQuotas(ctx, accounts, now, refresh)
			accounts = nil
		} else {
			var cursor, end int64
			err := s.store.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(id),0) FROM app_account_records").Scan(&end)
			for err == nil && cursor < end && ctx.Err() == nil {
				var batch []Account
				batch, err = readAccountColumns(s.store.db, quotaWatchCodec, "WHERE id>"+s.store.bind(1)+" AND id<="+s.store.bind(2)+" AND status IN ('active','limited') AND access_token<>'' ORDER BY id LIMIT 100", cursor, end)
				if len(batch) == 0 || err != nil {
					break
				}
				cursor = batch[len(batch)-1].ID
				s.refreshAccountQuotas(ctx, batch, now, refresh)
			}
			if err != nil && ctx.Err() == nil {
				log.Printf("[account-quota-watcher] 读取批次失败: %v", err)
			}
		}
		if ctx.Err() != nil {
			return
		}
		s.waitForAccountQuotaRefresh(ctx, now)
	}
}

func (s *Server) setAccountQuotaRefreshInterval(minutes int) {
	interval := time.Duration(minutes) * time.Minute
	if interval <= 0 {
		interval = defaultAccountRefreshInterval
	}
	s.quotaRefreshInterval.Store(int64(interval))
	select {
	case s.quotaRefreshChanged <- struct{}{}:
	default:
	}
}

func (s *Server) waitForAccountQuotaRefresh(ctx context.Context, started time.Time) {
	next := func() time.Duration {
		d := time.Duration(s.quotaRefreshInterval.Load())
		if d <= 0 {
			d = defaultAccountRefreshInterval
		}
		return time.Until(started.Add(d))
	}
	timer := time.NewTimer(next())
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			return
		case <-s.quotaRefreshChanged:
			timer.Reset(next())
		}
	}
}

func accountQuotaRefreshDue(a Account, now time.Time) bool {
	if strings.TrimSpace(a.AccessToken) == "" || !a.Status.available() || a.ImportPendingStatus != "" {
		return false
	}
	if a.Status == AccountActive {
		return true
	}
	if a.LastRefreshError != "" && a.RefreshFailures > 0 {
		last, err := parseAccountTime(a.LastRefreshAt)
		limited, _ := parseAccountTime(ptrString(a.RateLimitedAt))
		if err == nil && !last.Before(limited) && !last.After(now) && now.Before(last.Add(5*time.Minute<<(min(7, a.RefreshFailures)-1))) {
			return false
		}
	}
	if pendingQuotaProbe(a) {
		return true
	}
	checkedAt, err := parseAccountTime(a.QuotaCheckedAt)
	for _, reset := range []string{ptrString(a.RateLimitResetAt), ptrString(a.RestoreAt)} {
		at, parseErr := parseAccountTime(reset)
		if parseErr != nil {
			continue
		}
		if now.Before(at) {
			return false
		}
		if !now.Before(at) && (err != nil || checkedAt.Before(at)) {
			return true
		}
	}
	return true
}

func (s *Server) refreshAccountQuotas(ctx context.Context, accounts []Account, now time.Time, refresh func(context.Context, Account) error) {
	var selected []Account
	for _, a := range accounts {
		if accountQuotaRefreshDue(a, now) || accountOAuthMaintenanceDue(a, now) {
			selected = append(selected, a)
		}
	}
	if len(selected) == 0 {
		return
	}
	log.Printf("[account-quota-watcher] checking %d accounts", len(selected))
	results := runAccountRefreshBatch(ctx, selected, refresh)
	failed := 0
	for _, err := range results {
		if err != nil {
			failed++
		}
	}
	log.Printf("[account-quota-watcher] refreshed=%d failed=%d", len(selected)-failed, failed)
}
