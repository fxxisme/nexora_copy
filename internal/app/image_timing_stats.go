package app

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// Bound both the DB read and the in-memory sort, even without a date filter.
const imageStatsWindow = 1000

type imagePercentiles struct {
	Samples int   `json:"samples"`
	P50     int64 `json:"p50_ms"`
	P95     int64 `json:"p95_ms"`
}

type imageTimingStats struct {
	Scanned   int                         `json:"scanned"`
	Requests  int                         `json:"requests"`
	Truncated bool                        `json:"truncated"`
	Stages    map[string]imagePercentiles `json:"stages"`
	CacheHits int64                       `json:"cache_hits"`
	CacheMiss int64                       `json:"cache_misses"`
	Stored    int64                       `json:"cache_stores"`
	Mismatch  int64                       `json:"version_mismatches"`
	Checked   int64                       `json:"versions_checked"`
}

func (s *Store) imageTimingStats(ctx context.Context, q logQuery) (imageTimingStats, error) {
	defer s.monitorDB("logs.image_timing", time.Now())
	stats := imageTimingStats{Stages: make(map[string]imagePercentiles)}
	q.typ = "call"
	where, args := s.logQueryWhere(q)
	args = append(args, imageStatsWindow+1)
	rows, err := s.db.QueryContext(ctx, `SELECT payload FROM app_logs WHERE `+where+
		` AND outcome IN ('success','failed','partial_success') ORDER BY seq DESC LIMIT `+s.bind(len(args)), args...)
	if err != nil {
		return stats, err
	}
	defer rows.Close()
	series := make(map[string][]int64)
	for rows.Next() {
		if stats.Scanned == imageStatsWindow {
			stats.Truncated = true
			break
		}
		stats.Scanned++
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return stats, err
		}
		var row struct {
			Detail struct {
				Duration *int64           `json:"duration_ms"`
				Timing   map[string]int64 `json:"image_timing"`
			} `json:"detail"`
		}
		if json.Unmarshal(payload, &row) != nil || len(row.Detail.Timing) == 0 {
			continue
		}
		stats.Requests++
		m := row.Detail.Timing
		if _, split := m["account_queue_ms"]; split {
			delete(m, "queue_ms")
		} else if _, split := m["proxy_queue_ms"]; split {
			delete(m, "queue_ms")
		}
		if row.Detail.Duration != nil {
			m["duration_ms"] = *row.Detail.Duration
		}
		for name, ms := range m {
			if ms >= 0 && strings.HasSuffix(name, "_ms") {
				series[name] = append(series[name], ms)
			}
		}
		// Older logs recorded hits without misses; exclude those observations
		// from the ratio instead of presenting an inflated hit rate.
		if _, observed := m["bootstrap_remaining_ms"]; observed {
			stats.CacheHits += m["bootstrap_cache_hits"]
		}
		stats.CacheMiss += m["bootstrap_miss_absent"] + m["bootstrap_miss_expired"] + m["bootstrap_miss_unshared"]
		stats.Stored += m["bootstrap_cache_stores"]
		stats.Mismatch += m["bootstrap_version_mismatch"]
		stats.Checked += m["bootstrap_version_match"] + m["bootstrap_version_mismatch"]
	}
	if err := rows.Err(); err != nil {
		return stats, err
	}
	for name, samples := range series {
		slices.Sort(samples)
		n := len(samples)
		// Nearest rank: missing stages never become zero-duration samples.
		stats.Stages[name] = imagePercentiles{Samples: n, P50: samples[(n-1)/2], P95: samples[(95*n-1)/100]}
	}
	return stats, nil
}
