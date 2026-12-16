package app

import (
	"log"
	"sync/atomic"
	"time"
)

var serviceMetrics struct {
	slow, uploads, failures, retries, uploadMS atomic.Int64
}

func monitorDB(operation string, started time.Time) {
	if elapsed := time.Since(started); elapsed >= 500*time.Millisecond {
		serviceMetrics.slow.Add(1)
		log.Printf("slow database operation=%s duration=%s", operation, elapsed)
	}
}

func (s *Store) performanceStatus() map[string]any {
	pool := s.db.Stats()
	return map[string]any{
		"db_open": pool.OpenConnections, "db_in_use": pool.InUse, "db_idle": pool.Idle,
		"db_wait_count": pool.WaitCount, "db_wait_ms": pool.WaitDuration.Milliseconds(),
		"slow_db_operations": serviceMetrics.slow.Load(),
		"upload_count":       serviceMetrics.uploads.Load(), "upload_failed": serviceMetrics.failures.Load(),
		"upload_retries": serviceMetrics.retries.Load(), "upload_total_ms": serviceMetrics.uploadMS.Load(),
	}
}
