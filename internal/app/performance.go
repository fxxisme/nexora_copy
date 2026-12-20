package app

import (
	"sync/atomic"
)

var serviceMetrics struct {
	uploads, failures, retries, uploadMS atomic.Int64
}

func (s *Store) performanceStatus() map[string]any {
	pool := s.db.Stats()
	return map[string]any{
		"db_open": pool.OpenConnections, "db_in_use": pool.InUse, "db_idle": pool.Idle,
		"db_wait_count": pool.WaitCount, "db_wait_ms": pool.WaitDuration.Milliseconds(),
		"slow_db_operations": s.queryStats.slow.Load(),
		"db_max_open":        pool.MaxOpenConnections, "db_max_idle": s.poolConfig.maxIdle, "db_max_lifetime_ms": s.poolConfig.lifetime.Milliseconds(), "db_idle_timeout_ms": s.poolConfig.idleTime.Milliseconds(),
		"db_closed_idle": pool.MaxIdleClosed, "db_closed_idle_timeout": pool.MaxIdleTimeClosed, "db_closed_lifetime": pool.MaxLifetimeClosed,
		"db_slow_ms": s.poolConfig.slow.Milliseconds(), "db_operations": s.queryStats.queries.Load(), "db_operation_total_ms": s.queryStats.elapsedMS.Load(), "db_operation_max_ms": s.queryStats.maxMS.Load(),
		"upload_count": serviceMetrics.uploads.Load(), "upload_failed": serviceMetrics.failures.Load(),
		"upload_retries": serviceMetrics.retries.Load(), "upload_total_ms": serviceMetrics.uploadMS.Load(),
	}
}
