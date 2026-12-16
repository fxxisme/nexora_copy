package app

import (
	"testing"
	"time"
)

func TestLogRetentionCalendarBoundary(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	s := &Server{store: store}
	for _, row := range [][3]string{{"old", "2026-12-08", "success"}, {"first-kept", "2026-12-09", "error"}, {"today", "2026-12-11", ""}, {"unfinished", "2026-12-01", "started"}, {"undated", "", ""}} {
		if _, err := store.db.Exec("INSERT INTO app_logs(id,event_day,outcome,payload) VALUES (?,?,?,'{}')", row[0], row[1], row[2]); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.Local)
	for _, tc := range []struct{ days, removed int64 }{{0, 0}, {3, 1}, {3, 0}} {
		s.logRetentionDays.Store(tc.days)
		got, err := s.cleanupExpiredLogs(now)
		if err != nil || got != tc.removed {
			t.Fatalf("days=%d removed=%d err=%v", tc.days, got, err)
		}
	}
	var old int
	if err := store.db.QueryRow("SELECT COUNT(*) FROM app_logs WHERE id='old'").Scan(&old); err != nil || old != 0 {
		t.Fatalf("expired log count=%d err=%v", old, err)
	}
}
