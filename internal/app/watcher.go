package app

import (
	"context"
	"log"
	"strings"
	"time"
)

const defaultAccountRefreshInterval = 5 * time.Minute

func (s *Server) runAccountQuotaWatcher(ctx context.Context, accounts []Account, refresh func(context.Context, Account) error) {
	for ctx.Err() == nil {
		if err := s.store.cleanupExpiredImageLeases(ctx); err != nil && ctx.Err() == nil {
			log.Printf("[account-quota-watcher] 清理过期生图占用失败: %v", err)
		}
		now := time.Now()
		if accounts != nil {
			s.refreshAccountQuotas(ctx, accounts, now, refresh)
			accounts = nil
		} else {
			var cursor, end int64
			err := s.store.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(id),0) FROM app_account_records").Scan(&end)
			for err == nil && cursor < end && ctx.Err() == nil {
				var batch []Account
				batch, err = readAccountRecords(s.store.db, "WHERE id>"+s.store.bind(1)+" AND id<="+s.store.bind(2)+" AND status IN ('active','limited') AND access_token<>'' ORDER BY id LIMIT 100", cursor, end)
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
		s.waitForAccountQuotaRefresh(ctx)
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

func (s *Server) waitForAccountQuotaRefresh(ctx context.Context) {
	interval := func() time.Duration {
		if d := time.Duration(s.quotaRefreshInterval.Load()); d > 0 {
			return d
		}
		return defaultAccountRefreshInterval
	}
	timer := time.NewTimer(interval())
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			return
		case <-s.quotaRefreshChanged:
			timer.Reset(interval())
		}
	}
}

func accountQuotaRefreshDue(a Account, now time.Time) bool {
	if strings.TrimSpace(a.AccessToken) == "" || (a.Status != AccountActive && a.Status != AccountLimited) {
		return false
	}
	if a.LastRefreshError != "" && a.RefreshFailures > 0 {
		if last, err := parseAccountTime(a.LastRefreshAt); err == nil && !last.After(now) && now.Before(last.Add(5*time.Minute<<(min(7, a.RefreshFailures)-1))) {
			return false
		}
	}
	checkedAt, err := parseAccountTime(a.QuotaCheckedAt)
	exhausted := a.Status == AccountLimited || (!a.ImageQuotaUnknown && a.Quota <= 0)
	for _, reset := range []string{ptrString(a.RateLimitResetAt), ptrString(a.RestoreAt)} {
		at, parseErr := parseAccountTime(reset)
		if parseErr != nil {
			continue
		}
		if exhausted && now.Before(at) {
			return false
		}
		if !now.Before(at) && (err != nil || checkedAt.Before(at)) {
			return true
		}
	}
	if a.ImageQuotaUnknown {
		delay := 5 * time.Minute << (max(1, min(a.QuotaUnknownChecks, 6)) - 1)
		return err != nil || !now.Before(checkedAt.Add(delay))
	}
	return exhausted || err != nil || !now.Before(checkedAt.Add(24*time.Hour))
}

func (s *Server) refreshAccountQuotas(ctx context.Context, accounts []Account, now time.Time, refresh func(context.Context, Account) error) {
	var selected []Account
	for _, a := range accounts {
		if accountQuotaRefreshDue(a, now) {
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
