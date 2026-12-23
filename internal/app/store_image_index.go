package app

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
)

const imageStorageColumns = "rel,size,created_at,webdav,r2,r2_key,r2_thumbnail_key"
const imageIndexColumns = imageStorageColumns + ",request_id,image_id,owner_id,is_edit"
const imageIndexSchema = `CREATE TABLE IF NOT EXISTS app_image_index (rel TEXT PRIMARY KEY, size BIGINT NOT NULL, created_at TEXT NOT NULL, webdav BOOLEAN NOT NULL, r2 BOOLEAN NOT NULL, r2_key TEXT NOT NULL, r2_thumbnail_key TEXT NOT NULL)`

func (s *Store) migrateImageIndex() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if s.backend == "postgres" {
		if _, err = tx.Exec("SELECT pg_advisory_xact_lock(hashtext('image_index_rows_v1'))"); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(imageIndexSchema); err != nil {
		return err
	}
	if err = s.addMissingColumns(tx, "app_image_index", "listed BOOLEAN NOT NULL DEFAULT TRUE",
		"request_id TEXT NOT NULL DEFAULT ''", "image_id TEXT NOT NULL DEFAULT ''",
		"owner_id TEXT NOT NULL DEFAULT ''", "is_edit BOOLEAN NOT NULL DEFAULT FALSE"); err != nil {
		return err
	}
	// Legacy rows retain their original paths and have no verifiable request ID.
	if err = execStatements(tx,
		`CREATE INDEX IF NOT EXISTS app_image_index_owner_idx ON app_image_index(owner_id,created_at DESC,rel DESC)`,
		`CREATE INDEX IF NOT EXISTS app_image_request_idx ON app_image_index(request_id) WHERE request_id<>''`,
		`CREATE UNIQUE INDEX IF NOT EXISTS app_image_id_idx ON app_image_index(image_id) WHERE image_id<>''`); err != nil {
		return err
	}
	if _, err = tx.Exec(`CREATE TABLE IF NOT EXISTS app_image_sync_jobs (
		rel TEXT PRIMARY KEY REFERENCES app_image_index(rel) ON DELETE CASCADE,
		target TEXT NOT NULL, attempts INTEGER NOT NULL, next_at BIGINT NOT NULL)`); err != nil {
		return err
	}
	if _, err = tx.Exec(`CREATE INDEX IF NOT EXISTS app_image_sync_due ON app_image_sync_jobs(target,next_at,rel)`); err != nil {
		return err
	}
	var done bool
	if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM app_migrations WHERE name='image_index_rows_v1')").Scan(&done); err != nil {
		return err
	}
	path := s.path("image_index.json")
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	digest := fmt.Sprintf("image_index_import_%x", sha256.Sum256(raw))
	if done {
		if raw == nil {
			return tx.Commit()
		}
		var matches bool
		if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM app_migrations WHERE name="+s.bind(1)+")", digest).Scan(&matches); err != nil {
			return err
		}
		if !matches {
			return fmt.Errorf("legacy image index differs from committed import; preserved %s", path)
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		return removeMigratedIndex(path)
	}
	count := 0
	if raw != nil {
		var entries map[string]imageStorageEntry
		if err = json.Unmarshal(raw, &entries); err != nil {
			return fmt.Errorf("decode legacy image index: %w", err)
		}
		if entries == nil {
			return errors.New("invalid legacy image index: expected object")
		}
		for rel, e := range entries {
			if rel == "" || (e.Rel != "" && e.Rel != rel) {
				return fmt.Errorf("invalid image index path %q", rel)
			}
			e.Rel = rel
			if err = s.putImageIndex(tx, e); err != nil {
				return err
			}
			var stored imageStorageEntry
			if stored, err = scanImageEntry(tx.QueryRow("SELECT "+imageIndexColumns+" FROM app_image_index WHERE rel="+s.bind(1), rel)); err != nil {
				return err
			}
			if stored != e {
				return fmt.Errorf("image index verification failed for %q", rel)
			}
		}
		count = len(entries)
		if _, err = tx.Exec("INSERT INTO app_migrations(name) VALUES ("+s.bind(1)+")", digest); err != nil {
			return err
		}
	}
	if _, err = tx.Exec("INSERT INTO app_migrations(name) VALUES ('image_index_rows_v1')"); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if raw != nil {
		log.Printf("图片索引已迁入 app_image_index，已核对 %d 条", count)
		return removeMigratedIndex(path)
	}
	return nil
}

type storeExecer interface {
	Exec(string, ...any) (sql.Result, error)
}

func (s *Store) putImageIndex(db storeExecer, e imageStorageEntry) error {
	_, err := db.Exec("INSERT INTO app_image_index ("+imageIndexColumns+") VALUES ("+s.placeholders(11, 1)+`) ON CONFLICT(rel) DO UPDATE SET
		listed=TRUE,size=excluded.size,created_at=excluded.created_at,webdav=excluded.webdav,r2=excluded.r2,
		r2_key=excluded.r2_key,r2_thumbnail_key=excluded.r2_thumbnail_key,
		request_id=COALESCE(NULLIF(app_image_index.request_id,''),excluded.request_id),
		image_id=COALESCE(NULLIF(app_image_index.image_id,''),excluded.image_id)`,
		e.Rel, e.Size, e.CreatedAt, e.WebDAV, e.R2, e.R2Key, e.R2ThumbnailKey, e.RequestID, e.ImageID, e.OwnerID, e.IsEdit)
	return err
}
func scanImageEntry(row sqlScanner) (imageStorageEntry, error) {
	var e imageStorageEntry
	err := row.Scan(&e.Rel, &e.Size, &e.CreatedAt, &e.WebDAV, &e.R2, &e.R2Key, &e.R2ThumbnailKey, &e.RequestID, &e.ImageID, &e.OwnerID, &e.IsEdit)
	return e, err
}
func (s *Store) imageEntry(rel string) (imageStorageEntry, error) {
	e, err := scanImageEntry(s.db.QueryRow("SELECT "+imageIndexColumns+" FROM app_image_index WHERE rel="+s.bind(1), rel))
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return e, err
}
func (s *Store) imageEntries() (map[string]imageStorageEntry, error) {
	rows, err := s.db.Query("SELECT " + imageIndexColumns + " FROM app_image_index")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]imageStorageEntry{}
	for rows.Next() {
		e, err := scanImageEntry(rows)
		if err != nil {
			return nil, err
		}
		out[e.Rel] = e
	}
	return out, rows.Err()
}

func removeMigratedIndex(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
