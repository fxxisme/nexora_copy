package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"
)

const (
	importProgressBatchSize = 100
	importHeartbeat         = 5 * time.Second
	importStaleAfter        = time.Minute
)

// Progress is short-lived. Keep the write fence and bounded polling snapshot
// in the same transaction as the initial account changes.
func (s *Store) startImportProgress(tx *sql.Tx, p accountRefreshProgress) error {
	body, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO app_import_progress(id,updated,done,payload) VALUES ("+s.placeholders(4, 1)+")", p.ID, time.Now().UnixMilli(), false, string(body))
	return err
}

var errImportClosed = errors.New("导入任务已结束")

// Fence writes in the same transaction as the account change. PostgreSQL
// shares this lock between workers, but a terminal DELETE must wait for them.
// SQLite starts all write transactions with BEGIN IMMEDIATE.
func (s *Store) checkImportOpen(tx *sql.Tx, id string) error {
	if id == "" {
		return nil
	}
	query := "SELECT done FROM app_import_progress WHERE id=" + s.bind(1)
	if s.backend == "postgres" {
		query += " FOR SHARE"
	}
	var done bool
	err := tx.QueryRow(query, id).Scan(&done)
	if errors.Is(err, sql.ErrNoRows) || done {
		return errImportClosed
	}
	return err
}

// Only active imports have a database checkpoint. Delete it before sending the
// result to the caller, including when the HTTP client has already left.
func (s *Server) trackImportProgress(id string, results <-chan accountRefreshReport, cancel context.CancelFunc) error {
	ticker := time.NewTicker(importHeartbeat)
	defer ticker.Stop()
	pending := 0
	for {
		finished := false
		select {
		case report, ok := <-results:
			if ok {
				s.accountRefreshJobs.recordReport(id, report)
				pending++
				if pending < importProgressBatchSize {
					continue
				}
			} else {
				finished = true
			}
		case <-ticker.C:
		}
		progress, _ := s.accountRefreshJobs.get(id)
		progress.Done = finished
		err := s.store.persistImportProgress(progress)
		for _, delay := range []time.Duration{25 * time.Millisecond, 100 * time.Millisecond} {
			if err == nil || errors.Is(err, errImportClosed) {
				break
			}
			time.Sleep(delay)
			err = s.store.persistImportProgress(progress)
		}
		if err != nil {
			cancel()
			if !errors.Is(err, errImportClosed) {
				log.Printf("更新导入进度失败: %s: %v", id, err)
				if !finished {
					progress.Done = true
					if cleanupErr := s.store.persistImportProgress(progress); cleanupErr != nil && !errors.Is(cleanupErr, errImportClosed) {
						log.Printf("清理导入进度失败: %s: %v", id, cleanupErr)
					}
				}
				err = errImportCheckpoint
			}
			for range results {
			}
			return err
		}
		if finished {
			return nil
		}
		pending = 0
	}
}

var errImportCheckpoint = errors.New("导入进度更新失败，请核对已入库账号")

func (s *Store) persistImportProgress(p accountRefreshProgress) error {
	b := s.bind
	var result sql.Result
	var err error
	if p.Done {
		result, err = s.db.Exec("DELETE FROM app_import_progress WHERE id="+b(1)+" AND done=FALSE", p.ID)
	} else {
		body, marshalErr := json.Marshal(p)
		if marshalErr != nil {
			return marshalErr
		}
		result, err = s.db.Exec("UPDATE app_import_progress SET updated="+b(1)+",payload="+b(2)+" WHERE id="+b(3)+" AND done=FALSE", time.Now().UnixMilli(), string(body), p.ID)
	}
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return errImportClosed
	}
	return nil
}

const importInterrupted = "导入已中断，请核对已处理记录后重新导入"

// Remove abandoned checkpoints and any completed rows left by an older build.
// A concurrent heartbeat either renews the row first or sees errImportClosed.
func (s *Store) interruptStaleImports(ctx context.Context, now time.Time) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM app_import_progress WHERE done=TRUE OR updated<"+s.bind(1), now.Add(-importStaleAfter).UnixMilli())
	return err
}

func (s *Store) loadImportProgress(ctx context.Context, id string) (accountRefreshProgress, error) {
	var p accountRefreshProgress
	var updated int64
	var payload string
	err := s.db.QueryRowContext(ctx, "SELECT updated,payload FROM app_import_progress WHERE done=FALSE AND id="+s.bind(1), id).Scan(&updated, &payload)
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		return p, err
	}
	p.updatedAt = time.UnixMilli(updated)
	return p, nil
}

// The response owns the final snapshot, so even a job faster than the first
// browser poll can report its outcome without retaining a completed job.
func (s *Server) streamAccountImport(w http.ResponseWriter, r *http.Request, id string, batch *accountImportBatch, signupTokens int) {
	initial, _ := s.accountRefreshJobs.get(id)
	final := make(chan accountRefreshProgress, 1)
	ctx := context.WithoutCancel(r.Context())
	go func() {
		progress, _, _ := s.runImportJob(ctx, id, batch)
		final <- progress
	}()
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusAccepted)
	enc := json.NewEncoder(w)
	flush := http.NewResponseController(w).Flush
	if err := enc.Encode(struct {
		accountRefreshProgress
		SignupTokens int `json:"signup_tokens"`
	}{initial, signupTokens}); err != nil || flush() != nil {
		return
	}
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case progress := <-final:
			_ = enc.Encode(progress)
			return
		case <-ticker.C:
			if progress, ok := s.accountRefreshJobs.get(id); ok {
				if err := enc.Encode(progress); err != nil || flush() != nil {
					return
				}
			}
		}
	}
}
