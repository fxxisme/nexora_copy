package app

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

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
