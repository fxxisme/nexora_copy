package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestImageTimingStatsFilteredAcrossPages(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	logs := &logService{store: store}
	for i := 0; i < 20; i++ {
		m := map[string]int{"sse_ms": i * 10, "bootstrap_cache_hits": 1}
		if i == 0 {
			m["poll_ms"] = 800
			m["bootstrap_miss_absent"] = 2
			m["bootstrap_cache_stores"] = 1
			m["bootstrap_version_mismatch"] = 1
		}
		if i == 1 {
			m["bootstrap_remaining_ms"] = 900
		}
		logs.add("call", "sample", map[string]any{"status": "success", "duration_ms": i * 100, "image_timing": m})
	}
	for _, status := range []string{"started", "failed"} {
		logs.add("call", "sample", map[string]any{"status": status, "duration_ms": 99999, "image_timing": map[string]int{"poll_ms": 5000}})
	}
	logs.add("call", "sample", map[string]any{"status": "success", "duration_ms": 99999})
	logs.add("call", "other", map[string]any{"status": "success", "image_timing": map[string]int{"sse_ms": 9000}})
	s := &Server{cfg: Config{AuthKey: "admin-key"}, logSvc: logs}
	req := httptest.NewRequest(http.MethodGet, "/api/logs?image_timing_stats=true&q=sample&status=success&page_size=2", nil)
	req.Header.Set("Authorization", "Bearer admin-key")
	rec := httptest.NewRecorder()
	s.handleLogs(rec, req)
	var got imageTimingStats
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.Scanned != 21 || got.Requests != 20 ||
		got.Stages["duration_ms"] != (imagePercentiles{20, 900, 1800}) ||
		got.Stages["sse_ms"] != (imagePercentiles{20, 90, 180}) || got.Stages["poll_ms"] != (imagePercentiles{1, 800, 800}) ||
		got.CacheHits != 1 || got.CacheMiss != 2 || got.Stored != 1 || got.Mismatch != 1 || got.Checked != 1 {
		t.Fatalf("unexpected stats: %d %s", rec.Code, rec.Body.String())
	}
}
