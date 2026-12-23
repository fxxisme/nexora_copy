package app

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestImageIndexUpgradePreservesLegacyR2Keys(t *testing.T) {
	databaseBackends(t, func(t *testing.T, backend, dsn string) {
		dir := t.TempDir()
		driver := "pgx"
		if backend == "sqlite" {
			driver, dsn = "sqlite", filepath.Join(dir, "chatgpt2api.db")
		}
		db, err := sql.Open(driver, dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for _, stmt := range []string{
			`CREATE TABLE app_migrations (name TEXT PRIMARY KEY)`,
			`INSERT INTO app_migrations VALUES ('image_index_rows_v1')`,
			`CREATE TABLE app_image_index (rel TEXT PRIMARY KEY, size BIGINT NOT NULL, created_at TEXT NOT NULL, webdav BOOLEAN NOT NULL, r2 BOOLEAN NOT NULL, r2_key TEXT NOT NULL, r2_thumbnail_key TEXT NOT NULL, listed BOOLEAN NOT NULL DEFAULT TRUE)`,
			`INSERT INTO app_image_index VALUES ('2026/10/21/old.png',10,'2026-10-21',FALSE,TRUE,'archive/2026/10/21/old.png','',TRUE)`,
		} {
			if _, err = db.Exec(stmt); err != nil {
				t.Fatal(err)
			}
		}
		s := &Store{db: db, backend: backend, dir: dir}
		if err := s.migrateImageIndex(); err != nil {
			t.Fatal(err)
		}
		legacy, err := s.imageEntry("2026/10/21/old.png")
		if err != nil || legacy.R2Key != "archive/2026/10/21/old.png" || legacy.ImageID != "" || legacy.RequestID != "" {
			t.Fatalf("legacy entry after upgrade: %+v err=%v", legacy, err)
		}
		const id = "202612181423193357cd6f90e667c8f5cdd072ef"
		const base = "task_" + id
		for _, suffix := range []string{"-1", "-2"} {
			entry := imageStorageEntry{RequestID: id, ImageID: base + suffix, Rel: base + suffix + ".png"}
			if err := s.putImageIndex(db, entry); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.migrateImageIndex(); err != nil {
			t.Fatal(err)
		}
		if err := s.putImageIndex(db, imageStorageEntry{Rel: "duplicate.png", RequestID: id, ImageID: base + "-1"}); err == nil {
			t.Fatal("accepted two paths for one image ID")
		}
		rows, err := s.imageEntries()
		if err != nil || len(rows) != 3 || rows[base+"-2.png"].RequestID != id || rows[legacy.Rel] != legacy {
			t.Fatalf("index after restart: %+v err=%v", rows, err)
		}
	})
}

func TestImageIndexLegacyMigration(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			dsn := ""
			if backend == "postgres" {
				dsn = postgresTestSchema(t)
			}
			dir := t.TempDir()
			path := filepath.Join(dir, "image_index.json")
			if err := os.WriteFile(path, []byte(`{"broken":`), 0600); err != nil {
				t.Fatal(err)
			}
			if s, err := openStore(dir, backend, dsn); err == nil {
				s.Close()
				t.Fatal("invalid index accepted")
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatal(err)
			}
			entries := map[string]imageStorageEntry{"file.png": {Rel: "file.png", Size: 50, WebDAV: true, R2: true, R2Key: "bucket/file.png", R2ThumbnailKey: "thumb", CreatedAt: "2026-10-21T00:00:00Z"}}
			raw, err := json.Marshal(entries)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			s, err := openStore(dir, backend, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			got, err := s.imageEntries()
			if err != nil || !reflect.DeepEqual(entries, got) {
				t.Fatalf("import: %v %v", got, err)
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("legacy file still present")
			}
			if err := s.putImageIndex(s.db, imageStorageEntry{Rel: "file.png", Size: 75}); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			if err := s.migrateImageIndex(); err != nil {
				t.Fatal(err)
			}
			entry, err := s.imageEntry("file.png")
			if err != nil || entry.Size != 75 {
				t.Fatal("restart replayed obsolete index")
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("retry did not clean up imported file")
			}
		})
	}
}
