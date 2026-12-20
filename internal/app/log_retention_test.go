package app

import (
	"os"
	"path/filepath"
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
	for _, tc := range []struct{ days, remaining int }{{0, 5}, {3, 4}, {3, 4}} {
		s.cfg.LogRetentionDays = tc.days
		if err := s.cleanupExpiredData(t.Context(), now); err != nil {
			t.Fatal(err)
		}
		var got int
		if err := store.db.QueryRow("SELECT COUNT(*) FROM app_logs").Scan(&got); err != nil || got != tc.remaining {
			t.Fatalf("days=%d remaining=%d err=%v", tc.days, got, err)
		}
	}
	var old int
	if err := store.db.QueryRow("SELECT COUNT(*) FROM app_logs WHERE id='old'").Scan(&old); err != nil || old != 0 {
		t.Fatalf("expired log count=%d err=%v", old, err)
	}
}

func TestSharedRetentionForLocalImagesAndTasks(t *testing.T) {
	databaseBackends(t, func(t *testing.T, backend, dsn string) {
		dir := t.TempDir()
		store := upgradedStore(t, dir, backend, dsn)
		s := &Server{store: store, imagesDir: filepath.Join(dir, "images")}
		now := time.Date(2026, 12, 11, 17, 15, 0, 0, time.FixedZone("UTC+8", 8*3600))
		cutoff := time.Date(2026, 12, 9, 0, 0, 0, 0, now.Location())
		old := cutoff.Add(-time.Second)
		for _, entry := range []imageStorageEntry{
			{Rel: "2026/12/08/user.png", OwnerID: "alice"},
			{Rel: "gallery.png", OwnerID: "bob"},
			{Rel: "r2.png", R2: true, R2Key: "images/r2.png", OwnerID: "bob"},
			{Rel: "dav.png", WebDAV: true},
			{Rel: "midnight.png"}, {Rel: "pending.png"},
		} {
			modified := old
			if entry.Rel == "midnight.png" {
				modified = cutoff
			}
			path := filepath.Join(s.imagesDir, entry.Rel)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("test"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, modified, modified); err != nil {
				t.Fatal(err)
			}
			entry.CreatedAt = modified.Format(time.RFC3339)
			if entry.Rel == "pending.png" {
				if err := store.enqueueImageSync(entry, "queued"); err != nil {
					t.Fatal(err)
				}
			} else if err := store.putImageIndex(store.db, entry); err != nil {
				t.Fatal(err)
			}
			if entry.OwnerID == "bob" {
				if err := store.insertGallery(store.db, GalleryItem{ID: entry.Rel, ImageRel: entry.Rel, PublisherID: "bob", Status: "visible"}); err != nil {
					t.Fatal(err)
				}
				if err := store.setImageTags(t.Context(), entry.Rel, []string{"test"}); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := store.SaveTasks([]ImageTask{
			{ID: "expired", Status: "success", UpdatedAt: old.UTC().Format(time.RFC3339)},
			{ID: "midnight", Status: "error", UpdatedAt: cutoff.UTC().Format(time.RFC3339)},
			{ID: "active", Status: "running", UpdatedAt: old.Format(time.RFC3339)},
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.cleanupExpiredData(t.Context(), now); err != nil {
			t.Fatal(err)
		}
		if len(store.LoadTasks()) != 3 || len(s.imageIndex()) != 6 {
			t.Fatal("zero days must keep tasks and images")
		}
		s.cfg.LogRetentionDays = 3
		if err := s.cleanupExpiredData(t.Context(), now); err != nil {
			t.Fatal(err)
		}
		for _, rel := range []string{"2026/12/08/user.png", "gallery.png", "r2.png", "dav.png", "midnight.png", "pending.png"} {
			_, err := os.Stat(filepath.Join(s.imagesDir, rel))
			keep := rel == "midnight.png" || rel == "pending.png"
			if (keep && err != nil) || (!keep && !os.IsNotExist(err)) {
				t.Errorf("%s: keep=%t stat=%v", rel, keep, err)
			}
		}
		index := s.imageIndex()
		if len(index) != 4 || index["r2.png"].R2Key != "images/r2.png" || !index["dav.png"].WebDAV || index["midnight.png"].Rel == "" || index["pending.png"].Rel == "" {
			t.Fatalf("unexpected retained index: %+v", index)
		}
		if items, err := store.galleryRows(t.Context(), ""); err != nil || len(items) != 1 || items[0].ImageRel != "r2.png" {
			t.Fatalf("unexpected publications: %+v err=%v", items, err)
		}
		var tags int
		if err := store.db.QueryRow("SELECT COUNT(*) FROM app_image_tags").Scan(&tags); err != nil || tags != 1 {
			t.Fatalf("remaining tags=%d err=%v", tags, err)
		}
		if tasks := store.LoadTasks(); len(tasks) != 2 || tasks[0].ID != "midnight" || tasks[1].ID != "active" {
			t.Fatalf("unexpected retained tasks: %+v", tasks)
		}
	})
}
