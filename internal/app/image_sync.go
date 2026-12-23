package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const localPNGTarget = "local-png"

// Persist the destination identity, never the credentials. Rotating a password
// resumes pending jobs, but changing buckets cannot redirect old images.
func (cfg imageStorageSettings) syncTarget() string {
	var fields []string
	switch cfg.Mode {
	case "local":
		if cfg.CompressGeneratedBeforeUpload {
			return localPNGTarget
		}
		return ""
	case "both":
		fields = []string{cfg.Mode, cfg.WebDAVURL, cfg.RootPath, cfg.Username}
	case "r2_both":
		fields = []string{cfg.Mode, cfg.R2Endpoint, cfg.R2Bucket, cfg.R2Prefix}
	default:
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(fields, "\x00"))))
}

func (s *Server) initImageSync() {
	settings := s.configuredImageStorage()
	s.storageSettings.Store(&settings)
	s.imageSyncWake = make(chan struct{}, 2)
}

func (s *Server) notifyImageSync() {
	select {
	case s.imageSyncWake <- struct{}{}:
	default:
	}
}

func (s *Server) queueStoredImage(ctx context.Context, cfg imageStorageSettings, baseURL string, entry imageStorageEntry, data []byte) (storedImage, error) {
	now := time.Now()
	rel := entry.Rel
	unlock, err := s.imageSyncLocks.acquire(ctx, rel)
	if err != nil {
		return storedImage{}, err
	}
	defer unlock()
	path := filepath.Join(s.imagesDir, filepath.FromSlash(rel))
	if err = writeStoredImageFile(ctx, path, data, true); err != nil {
		return storedImage{}, err
	}
	endIndex := imageBreakdown(ctx, "store_index_ms")
	target := cfg.syncTarget()
	if target != localPNGTarget {
		// A later settings change must not silently upload a queued original.
		if cfg.CompressGeneratedBeforeUpload {
			target += ":png"
		} else {
			target += ":raw"
		}
	}
	err = s.store.enqueueImageSync(entry, target)
	endIndex()
	if err != nil {
		_ = os.Remove(path)
		return storedImage{}, err
	}
	s.notifyImageSync()
	traceLogf(ctx, "image stored locally sync=queued elapsed_ms=%d", time.Since(now).Milliseconds())
	return storedImage{Rel: rel, URL: s.imageURLForEntry(baseURL, rel, entry), Data: data}, nil
}

func (s *Store) enqueueImageSync(entry imageStorageEntry, target string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.putImageIndex(tx, entry); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO app_image_sync_jobs(rel,target,attempts,next_at) VALUES ("+s.placeholders(4, 1)+")", entry.Rel, target, 0, time.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) deleteImageIndex(rel string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("DELETE FROM app_image_sync_jobs WHERE rel="+s.bind(1), rel); err != nil {
		return err
	}
	if err = s.removeImageReferences(tx, rel); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM app_image_index WHERE rel="+s.bind(1), rel); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) imageSyncPending(rel string) (bool, error) {
	var pending bool
	err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM app_image_sync_jobs WHERE rel="+s.bind(1)+")", rel).Scan(&pending)
	return pending, err
}

func (s *Store) pendingImageSyncPaths(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT rel FROM app_image_sync_jobs")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pending := map[string]bool{}
	for rows.Next() {
		var rel string
		if err := rows.Scan(&rel); err != nil {
			return nil, err
		}
		pending[relClean(rel)] = true
	}
	return pending, rows.Err()
}

func (s *Server) runImageSync(ctx context.Context) {
	for ctx.Err() == nil {
		cfg := s.imageStorageSettings()
		worked, err := s.syncNextImage(ctx, cfg, firstNonEmpty(cfg.syncTarget(), localPNGTarget))
		if err != nil && ctx.Err() == nil {
			log.Printf("[image-sync] queue error: %v", err)
		}
		if worked && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-s.imageSyncWake:
		case <-time.After(15 * time.Second):
		}
	}
}

func (s *Server) syncNextImage(ctx context.Context, cfg imageStorageSettings, target string) (bool, error) {
	store := s.store
	now := time.Now().Unix()
	// Claim in one statement. An interrupted process leaves a bounded lease.
	query := `UPDATE app_image_sync_jobs SET next_at=` + store.bind(1) + `,attempts=attempts+1
 WHERE rel=(SELECT rel FROM app_image_sync_jobs WHERE target IN (` + store.placeholders(4, 2) + `) AND next_at<=` + store.bind(6) + ` ORDER BY next_at,rel LIMIT 1)
 AND next_at<=` + store.bind(7) + ` RETURNING rel, attempts, target`
	var rel, jobTarget string
	var attempts int
	err := store.db.QueryRowContext(ctx, query, now+180, target, target+":png", target+":raw", localPNGTarget, now, now).Scan(&rel, &attempts, &jobTarget)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	switch jobTarget {
	case localPNGTarget:
		cfg = imageStorageSettings{Mode: "local", CompressGeneratedBeforeUpload: true}
	case target + ":png":
		cfg.CompressGeneratedBeforeUpload = true
	case target + ":raw":
		cfg.CompressGeneratedBeforeUpload = false
	}
	unlock, err := s.imageSyncLocks.acquire(ctx, rel)
	if err == nil {
		defer unlock()
		pending, checkErr := store.imageSyncPending(rel)
		if checkErr != nil || !pending {
			return true, checkErr
		}
		uploadCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		var size int64
		size, err = s.processQueuedImage(uploadCtx, cfg, rel)
		cancel()
		if err == nil {
			return true, store.completeImageSync(rel, cfg, attempts, size)
		}
	}
	delay := min(time.Hour, 15*time.Second<<min(attempts-1, 8))
	if ctx.Err() != nil {
		delay = 0
	} else {
		// Transport errors may include signed URLs. Never log their raw text.
		log.Printf("[image-sync] processing failed rel=%s attempt=%d retry_in=%s compression_failed=%t error_type=%T", rel, attempts, delay, errors.Is(err, errGeneratedPNGCompression), err)
	}
	_, err = store.db.Exec("UPDATE app_image_sync_jobs SET next_at="+store.bind(1)+" WHERE rel="+store.bind(2)+" AND attempts="+store.bind(3), time.Now().Add(delay).Unix(), rel, attempts)
	return true, err
}

func (s *Server) processQueuedImage(ctx context.Context, cfg imageStorageSettings, rel string) (int64, error) {
	path, err := s.imagePath(rel)
	if err != nil {
		return 0, err
	}
	original, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	data, err := cfg.prepareGeneratedImage(ctx, original, nil)
	if err != nil {
		return 0, err
	}
	if cfg.Mode == "local" {
		if len(data) < len(original) {
			err = writeStoredImageFile(ctx, path, data, true)
		}
		return int64(len(data)), err
	}
	if cfg.Mode == "r2_both" {
		return 0, cfg.r2Put(ctx, rel, data)
	}
	return 0, cfg.put(ctx, rel, data)
}

func (s *Store) completeImageSync(rel string, cfg imageStorageSettings, attempts int, localSize int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec("DELETE FROM app_image_sync_jobs WHERE rel="+s.bind(1)+" AND attempts="+s.bind(2), rel, attempts)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if cfg.Mode == "local" {
		_, err = tx.Exec("UPDATE app_image_index SET size="+s.bind(1)+" WHERE rel="+s.bind(2), localSize, rel)
	} else if cfg.Mode == "r2_both" {
		_, err = tx.Exec("UPDATE app_image_index SET listed=TRUE,r2=TRUE,r2_key="+s.bind(1)+" WHERE rel="+s.bind(2), cfg.r2Key(rel), rel)
	} else {
		_, err = tx.Exec("UPDATE app_image_index SET listed=TRUE,webdav=TRUE WHERE rel="+s.bind(1), rel)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}
