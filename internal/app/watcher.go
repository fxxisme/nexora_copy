package app

import (
	"cmp"
	"context"
	"errors"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	defaultAccountRefreshInterval = 5 * time.Minute
	healthyQuotaInterval          = 6 * time.Hour
	keepalivePerRound             = 3
)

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
	if confirmed, err := parseAccountTime(a.QuotaConfirmedAt); err == nil {
		if rejected, err := parseAccountTime(ptrString(a.RateLimitedAt)); err == nil && !confirmed.Before(rejected) {
			return false
		}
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

type watchedCheck func(context.Context, Account, refreshMode) (quotaOutcome, error)

func (s *Server) refreshWatchedQuota(ctx context.Context, a Account, mode refreshMode) (quotaOutcome, error) {
	now := time.Now()
	if !accountQuotaRefreshDue(a, now) {
		return s.refreshAccountData(ctx, a, nil, nil, nil, mode)
	}
	reset, _ := parseAccountTime(ptrString(a.RateLimitResetAt))
	if pendingQuotaProbe(a) && (a.Quota > 0 || reset.After(now)) {
		if accountOAuthMaintenanceDue(a, now) {
			if _, err := s.refreshAccountData(ctx, a, nil, nil, nil, mode); err != nil {
				traceLogf(ctx, "scheduled OAuth refresh failed: %s", accountFailureReason(err))
			}
		}
		return s.checkQuotaProbe(ctx, quotaProbe{id: a.ID})
	}
	return s.refreshAccountData(ctx, a, nil, nil, (*UpstreamClient).getQuotaSnapshot, mode)
}

func (s *Server) probeImageQuota(parent context.Context, id int64) error {
	return s.runQuotaProbe(parent, quotaProbe{id: id})
}

func (s *Server) runQuotaProbe(parent context.Context, probe quotaProbe) error {
	_, err := s.checkQuotaProbe(parent, probe)
	return err
}

func (s *Server) checkQuotaProbe(parent context.Context, probe quotaProbe) (quotaOutcome, error) {
	id := probe.id
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	unlock, err := s.quotaProbeLocks.acquire(ctx, strconv.FormatInt(id, 10))
	if err != nil {
		return quotaNotChecked, err
	}
	defer unlock()
	release, err := s.acquireAccountRefreshSlot(ctx)
	if err != nil {
		return quotaNotChecked, err
	}
	defer release()
	a, ok, err := s.store.AccountByID(id)
	if err != nil || !ok || a.AccessToken == "" || a.ImportPendingStatus != "" {
		return quotaNotChecked, err
	}
	switch probe.kind {
	case quotaAfterRejection:
		if !pendingQuotaProbe(a) || !accountQuotaRefreshDue(a, time.Now()) {
			return quotaNotChecked, nil
		}
	case quotaAfterMultipleImages:
		// Another generation may already be reflected upstream but not yet
		// settled locally. Leave that balance to the next periodic check.
		if a.ImageInflight != 0 || (a.Status != AccountActive && !(a.Status == AccountLimited && a.StatusReason == reasonQuota)) {
			return quotaNotChecked, nil
		}
		checked, _ := parseAccountTime(a.QuotaConfirmedAt)
		if used, err := parseAccountTime(a.LastSuccessAt); err != nil || !checked.Before(used) {
			return quotaNotChecked, nil
		}
	case quotaAfterRepair:
		if a.Status != AccountActive || a.ImageInflight != 0 {
			return quotaNotChecked, nil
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
			return quotaNotChecked, err
		}
		a.Quota, a.ImageQuotaUnknown = 0, false
	}
	var info Account
	client, err := s.newAccountLoginClient(ctx, a)
	if err == nil {
		info, err = client.getQuotaSnapshot(ctx)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			s.recordRefreshFailure(a, err, probe.kind == quotaAfterRepair && accountErrorReason(err).status() != "")
		}
		return quotaNotChecked, err
	}
	// The upstream can still report the pre-generation balance. A later
	// scheduled refresh can reconcile increases, including a new reset window.
	if probe.kind == quotaAfterMultipleImages && !a.ImageQuotaUnknown && info.Quota > a.Quota {
		return quotaNotChecked, nil
	}
	if err := s.applyAccountInfoRefresh(a, info); err != nil {
		return quotaNotChecked, err
	}
	if info.ImageQuotaUnknown {
		return quotaUnknown, nil
	}
	return quotaConfirmed, nil
}

func (s *Server) runAccountQuotaWatcher(ctx context.Context, accounts []Account, refresh watchedCheck) {
	for ctx.Err() == nil {
		now := time.Now()
		if err := s.store.cleanupExpiredImageLeases(ctx); err != nil && ctx.Err() == nil {
			log.Printf("[account-quota-watcher] 清理过期生图占用失败: %v", err)
		}
		if err := s.runAccountQuotaRound(ctx, accounts, now, refresh); err != nil && ctx.Err() == nil {
			log.Printf("[account-quota-watcher] 读取批次失败: %v", err)
		}
		accounts = nil
		if ctx.Err() != nil {
			return
		}
		s.waitForAccountQuotaRefresh(ctx, now)
	}
}

// Keep only the oldest three periodic renewals across the entire cursor scan.
// An expiring access token is urgent and does not consume this budget.
func (s *Server) runAccountQuotaRound(ctx context.Context, accounts []Account, now time.Time, refresh watchedCheck) error {
	type renewal struct {
		account Account
		anchor  time.Time
	}
	var oldest []renewal
	var confirmed, unknown, failed, maintenance int
	run := func(batch []Account, mode refreshMode) {
		results := runAccountRefreshBatch(ctx, batch, func(ctx context.Context, a Account) (quotaOutcome, error) {
			return refresh(ctx, a, mode)
		}, nil)
		for _, result := range results {
			switch {
			case result.err != nil:
				failed++
			case result.outcome == quotaUnknown:
				unknown++
			case result.outcome == quotaConfirmed:
				confirmed++
			default:
				maintenance++
			}
		}
	}
	scan := func(batch []Account) {
		var urgent, routine []Account
		for _, a := range batch {
			if accountOAuthMaintenanceDue(a, now) {
				claims := accountTokenTimes(a)
				if claims.needsRefresh(now) {
					urgent = append(urgent, a)
					continue
				}
				candidate := renewal{a, oauthMaintenanceAnchor(a, claims)}
				pos, _ := slices.BinarySearchFunc(oldest, candidate, func(x, y renewal) int {
					if order := x.anchor.Compare(y.anchor); order != 0 {
						return order
					}
					return cmp.Compare(x.account.ID, y.account.ID)
				})
				if pos < keepalivePerRound {
					oldest = slices.Insert(oldest, pos, candidate)
					if len(oldest) <= keepalivePerRound {
						continue
					}
					a = oldest[keepalivePerRound].account
					oldest = oldest[:keepalivePerRound]
				}
			}
			if !accountQuotaRefreshDue(a, now) {
				continue
			}
			if a.Status == AccountLimited || a.ImageQuotaUnknown || a.Quota <= 0 || a.LastRefreshError != "" || a.QuotaCheckedAt == "" {
				urgent = append(urgent, a)
			} else {
				routine = append(routine, a)
			}
		}
		run(append(urgent, routine...), refreshWithoutKeepalive)
	}
	if accounts != nil {
		scan(accounts)
	} else {
		var cursor, end int64
		if err := s.store.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(id),0) FROM app_account_records").Scan(&end); err != nil {
			return err
		}
		for cursor < end && ctx.Err() == nil {
			batch, err := readAccountColumns(s.store.db, quotaWatchCodec, "WHERE id>"+s.store.bind(1)+" AND id<="+s.store.bind(2)+" AND status IN ('active','limited') AND access_token<>'' ORDER BY id LIMIT 100", cursor, end)
			if err != nil {
				return err
			}
			if len(batch) == 0 {
				break
			}
			cursor = batch[len(batch)-1].ID
			scan(batch)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var renewals []Account
	for _, row := range oldest {
		renewals = append(renewals, row.account)
	}
	run(renewals, refreshScheduled)
	if confirmed+unknown+failed+maintenance > 0 {
		log.Printf("[account-quota-watcher] refreshed=%d quota_unknown=%d failed=%d maintenance_only=%d", confirmed, unknown, failed, maintenance)
	}
	return ctx.Err()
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
	checked, checkErr := parseAccountTime(a.QuotaCheckedAt)
	failed := a.LastRefreshError != "" && a.RefreshFailures > 0
	if failed {
		last, err := parseAccountTime(a.LastRefreshAt)
		limited, _ := parseAccountTime(ptrString(a.RateLimitedAt))
		if err == nil && !last.Before(limited) && !last.After(now) && now.Before(last.Add(defaultAccountRefreshInterval<<(min(7, a.RefreshFailures)-1))) {
			return false
		}
	}
	reset, resetErr := parseAccountTime(firstNonEmpty(ptrString(a.RateLimitResetAt), ptrString(a.RestoreAt)))
	if resetErr == nil && !now.Before(reset) && (checkErr != nil || checked.Before(reset)) {
		return true
	}
	unknownDelay := min(time.Hour, defaultAccountRefreshInterval<<min(4, max(0, a.QuotaUnknownChecks-1)))
	if pendingQuotaProbe(a) {
		rejected, _ := parseAccountTime(ptrString(a.RateLimitedAt))
		if a.ImageQuotaUnknown && checkErr == nil && !checked.Before(rejected) && !checked.After(now) {
			return !now.Before(checked.Add(unknownDelay))
		}
		return true
	}
	if resetErr == nil && now.Before(reset) && (a.Status == AccountLimited || (!a.ImageQuotaUnknown && a.Quota <= 0)) {
		return false
	}
	if failed || checkErr != nil || checked.After(now) {
		return true
	}
	interval := healthyQuotaInterval
	switch {
	case a.ImageQuotaUnknown:
		interval = unknownDelay
	case a.Status == AccountLimited || a.Quota <= 0:
		interval = defaultAccountRefreshInterval
	}
	return !now.Before(checked.Add(interval))
}
