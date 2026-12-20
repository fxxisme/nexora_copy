package app

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

type poolSettings struct {
	maxOpen, maxIdle         int
	lifetime, idleTime, slow time.Duration
}

func readPoolSettings(backend string) (poolSettings, error) {
	var cfg poolSettings
	read := func(name string, def, minValue, maxValue int) (int, error) {
		key := "CHATGPT2API_DB_" + name
		raw := strings.TrimSpace(os.Getenv(key))
		if raw == "" {
			return def, nil
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n < minValue || n > maxValue {
			return 0, fmt.Errorf("%s must be between %d and %d", key, minValue, maxValue)
		}
		return n, nil
	}
	slow, err := read("SLOW_MS", 500, 0, 3600000)
	if err != nil {
		return cfg, err
	}
	cfg.slow = time.Duration(slow) * time.Millisecond
	if backend == "sqlite" {
		cfg.maxOpen, cfg.maxIdle = 1, 1
		return cfg, nil
	}
	if cfg.maxOpen, err = read("MAX_OPEN", 10, 1, 1000); err != nil {
		return cfg, err
	}
	if cfg.maxIdle, err = read("MAX_IDLE", min(2, cfg.maxOpen), 0, cfg.maxOpen); err != nil {
		return cfg, err
	}
	life, err := read("LIFETIME_SECONDS", 3600, 0, 604800)
	if err != nil {
		return cfg, err
	}
	idle, err := read("IDLE_SECONDS", 300, 0, 604800)
	if err != nil {
		return cfg, err
	}
	cfg.lifetime = time.Duration(life) * time.Second
	cfg.idleTime = time.Duration(idle) * time.Second
	return cfg, nil
}

type queryObservation struct {
	started time.Time
	verb    string
}
type queryTraceKey struct{}
type queryMonitor struct {
	threshold                       time.Duration
	slow, queries, elapsedMS, maxMS atomic.Int64
}

func (m *queryMonitor) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	verb, _, _ := strings.Cut(strings.TrimSpace(data.SQL), " ")
	verb = strings.ToUpper(verb)
	switch verb {
	case "SELECT", "INSERT", "UPDATE", "DELETE", "CREATE", "ALTER", "BEGIN", "COMMIT", "ROLLBACK":
	default:
		verb = "OTHER"
	}
	return context.WithValue(ctx, queryTraceKey{}, queryObservation{time.Now(), verb})
}
func (m *queryMonitor) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if q, ok := ctx.Value(queryTraceKey{}).(queryObservation); ok {
		m.observe(q.verb, time.Since(q.started))
	}
}
func (m *queryMonitor) observe(operation string, elapsed time.Duration) {
	ms := elapsed.Milliseconds()
	m.queries.Add(1)
	m.elapsedMS.Add(ms)
	for old := m.maxMS.Load(); ms > old; old = m.maxMS.Load() {
		if m.maxMS.CompareAndSwap(old, ms) {
			break
		}
	}
	if m.threshold > 0 && elapsed >= m.threshold {
		m.slow.Add(1)
		log.Printf("slow database operation=%s duration=%s", operation, elapsed)
	}
}

func (s *Store) openPool(driver, dsn string) error {
	settings, err := readPoolSettings(s.backend)
	if err != nil {
		return err
	}
	s.poolConfig = settings
	s.queryStats.threshold = settings.slow
	if s.backend == "postgres" {
		cfg, err := pgx.ParseConfig(dsn)
		if err != nil {
			return err
		}
		cfg.Tracer = &s.queryStats
		s.db = stdlib.OpenDB(*cfg)
	} else {
		s.db, err = sql.Open(driver, dsn)
		if err != nil {
			return err
		}
	}
	s.db.SetMaxOpenConns(settings.maxOpen)
	s.db.SetMaxIdleConns(settings.maxIdle)
	s.db.SetConnMaxLifetime(settings.lifetime)
	s.db.SetConnMaxIdleTime(settings.idleTime)
	return nil
}

func (s *Store) monitorDB(operation string, started time.Time) {
	// pgx reports individual statements. SQLite exposes operation-level timings.
	if s.backend == "sqlite" {
		s.queryStats.observe(operation, time.Since(started))
	}
}

func (s *Store) databaseDiagnostics(ctx context.Context) map[string]any {
	out := s.performanceStatus()
	if s.backend != "postgres" {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	var waits, oldest int64
	err := s.db.QueryRowContext(ctx, `SELECT count(*),COALESCE((EXTRACT(EPOCH FROM max(clock_timestamp()-waitstart))*1000)::bigint,0)
 FROM pg_locks l JOIN pg_stat_activity a ON a.pid=l.pid WHERE NOT l.granted AND a.datname=current_database() AND a.pid<>pg_backend_pid()`).Scan(&waits, &oldest)
	out["db_lock_stats_available"] = err == nil
	if err == nil {
		out["db_waiting_locks"], out["db_oldest_lock_wait_ms"] = waits, oldest
	}
	return out
}
