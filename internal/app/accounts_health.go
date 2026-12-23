package app

import (
	"context"
	"net/http"
	"strconv"
	"time"
)

type accountHealthStats struct {
	Total         int `json:"total"`
	Active        int `json:"active"`
	Unlimited     int `json:"unlimited"`
	Remaining     int `json:"remaining_quota"`
	Uncounted     int `json:"uncounted_quota"`
	Available     int `json:"available"`
	InUse         int `json:"in_use"`
	FreeSlots     int `json:"free_slots"`
	UsedSlots     int `json:"used_slots"`
	Queued        int `json:"queued"`
	AccountQueued int `json:"account_queued"`
	ProxyQueued   int `json:"proxy_queued"`
	TaskQueued    int `json:"task_queued"`
	Unknown       int `json:"unknown"`
	RefreshFailed int `json:"refresh_failed"`
	Success       int `json:"success"`
	Completed     int `json:"completed"`
}

func (s *Server) handleAccountHistory(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, 400, "无效账号 ID")
		return
	}
	query := `SELECT changed_at,previous_status,next_status,reason FROM app_account_history WHERE account_id=` + s.store.bind(1) + ` ORDER BY seq DESC LIMIT 50`
	rows, err := s.store.db.QueryContext(r.Context(), query, id)
	if err != nil {
		writeErr(w, 500, "读取历史失败")
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var at, from, to, reason string
		if err := rows.Scan(&at, &from, &to, &reason); err != nil {
			writeErr(w, 500, "读取历史失败")
			return
		}
		items = append(items, map[string]any{"at": at, "from": from, "to": to, "reason": reason})
	}
	if rows.Err() != nil {
		writeErr(w, 500, "读取历史失败")
		return
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (s *Server) handleAccountHealth(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	stats, err := s.store.accountHealth(r.Context(), s.imageConcurrency(), time.Now())
	if err != nil {
		writeErr(w, 500, "号池统计暂不可用")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	stats.AccountQueued = s.store.imageQueue.count()
	stats.ProxyQueued = s.imageEgressQueue.count()
	runner := s.taskRunner()
	runner.mu.Lock()
	stats.TaskQueued = len(runner.queue)
	runner.mu.Unlock()
	stats.Queued = stats.AccountQueued + stats.ProxyQueued + stats.TaskQueued
	writeJSON(w, 200, stats)
}

func (s *Store) accountHealth(ctx context.Context, limit int, now time.Time) (accountHealthStats, error) {
	var stats accountHealthStats
	// Expired leases can remain until the next acquisition. Count only live ones.
	query := `WITH busy AS (
		SELECT account_id, COUNT(*) AS used FROM app_image_account_leases
		WHERE expires_at > ` + s.bind(1) + ` GROUP BY account_id
	), pool AS (
		SELECT status,type,last_refresh_error,` + imageQuotaSummaryColumns + `,
		SUM(COALESCE(used,0)) OVER (PARTITION BY image_identity) AS occupied,
		MAX(CASE WHEN ` + imageEligibleSQL(s.bind(2), s.bind(3)) + ` THEN CAST(` + s.bind(4) + ` AS BIGINT) ELSE 0 END)
			OVER (PARTITION BY image_identity) AS slot_limit,
		MAX(CASE WHEN ` + imagePeerBlockedSQL(s.bind(5), s.bind(6)) + ` OR image_success_cooldown_until_ms>` + s.bind(7) + ` THEN 1 ELSE 0 END)
			OVER (PARTITION BY image_identity) AS blocked
		FROM app_account_records a LEFT JOIN busy ON busy.account_id=a.id
	), capacity AS (
		SELECT *, (CASE WHEN blocked=1 OR quota_rank<>1 THEN 0 WHEN shared_quota<slot_limit THEN shared_quota ELSE slot_limit END)-occupied AS free
		FROM pool
	)
	SELECT COUNT(CASE WHEN free>0 THEN 1 END), COUNT(CASE WHEN quota_rank=1 AND occupied>0 THEN 1 END),
	COALESCE(SUM(CASE WHEN free>0 THEN free ELSE 0 END),0), COALESCE(SUM(CASE WHEN quota_rank=1 THEN occupied ELSE 0 END),0),
	COUNT(CASE WHEN last_refresh_error<>'' THEN 1 END), COUNT(*), COUNT(CASE WHEN status='active' THEN 1 END),
	` + accountQuotaStatsSQL + `
	FROM capacity`
	utc := now.UTC().Format(time.RFC3339Nano)
	err := s.db.QueryRowContext(ctx, query, now.UnixMilli(), now.Unix(), utc, limit, now.UnixMilli(), utc, now.UnixMilli()).
		Scan(&stats.Available, &stats.InUse, &stats.FreeSlots, &stats.UsedSlots, &stats.RefreshFailed, &stats.Total, &stats.Active, &stats.Unknown, &stats.Remaining, &stats.Unlimited)
	stats.Uncounted = stats.Unknown + stats.Unlimited
	if err != nil {
		return stats, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(CASE WHEN outcome IN ('success','partial_success') THEN 1 END),COUNT(*)
		FROM app_logs WHERE event_day=`+s.bind(1)+` AND log_type='call'
		AND endpoint IN ('/v1/images/generations','/v1/images/edits','/api/image-tasks/generations','/api/image-tasks/edits')
		AND outcome IN ('success','partial_success','failed')`, now.Format("2006-01-02")).Scan(&stats.Success, &stats.Completed)
	return stats, err
}
