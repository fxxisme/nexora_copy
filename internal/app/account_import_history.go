package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	importFailureBatchSize = 100
	importHeartbeat        = 5 * time.Second
	importStaleAfter       = time.Minute
)

func (s *Store) saveImportFailures(tx *sql.Tx, id string, offset int, failures []accountRefreshFailure) error {
	for len(failures) > 0 {
		n := min(len(failures), importFailureBatchSize)
		args := make([]any, 0, n*4)
		values := make([]string, 0, n)
		for i, f := range failures[:n] {
			values = append(values, "("+s.placeholders(4, len(args)+1)+")")
			args = append(args, id, offset+i+1, f.Account, f.Error)
		}
		query := "INSERT INTO app_import_failures(job_id,position,account,reason) VALUES " + strings.Join(values, ",")
		if _, err := tx.Exec(query, args...); err != nil {
			return err
		}
		offset += n
		failures = failures[n:]
	}
	return nil
}

func (s *Store) startImportHistory(tx *sql.Tx, p accountRefreshProgress, invalid []accountRefreshFailure) error {
	now := time.Now().UnixMilli()
	body, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO app_import_jobs(id,started,updated,done,payload) VALUES ("+s.placeholders(5, 1)+")", p.ID, now, now, false, string(body)); err != nil {
		return err
	}
	return s.saveImportFailures(tx, p.ID, 0, invalid)
}

var errImportClosed = errors.New("导入任务已结束")

// Fence writes in the same transaction as the account change. PostgreSQL
// shares this lock between workers, but a terminal UPDATE must wait for them.
// SQLite starts all write transactions with BEGIN IMMEDIATE.
func (s *Store) checkImportOpen(tx *sql.Tx, id string) error {
	if id == "" {
		return nil
	}
	query := "SELECT done FROM app_import_jobs WHERE id=" + s.bind(1)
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

// One writer orders worker results, so progress and failure positions advance
// together. Closing results publishes the final summary to this goroutine.
func (s *Server) trackImportProgress(id string, results <-chan *accountRefreshFailure, summary *accountImportProgress, cancel context.CancelFunc) error {
	ticker := time.NewTicker(importHeartbeat)
	defer ticker.Stop()
	pending := make([]accountRefreshFailure, 0, importFailureBatchSize)
	for {
		done := false
		select {
		case failure, ok := <-results:
			if ok {
				s.accountRefreshJobs.record(id, failure)
				if failure != nil {
					pending = append(pending, *failure)
				}
				if len(pending) < importFailureBatchSize {
					continue
				}
			} else {
				done = true
			}
		case <-ticker.C:
		}
		p, _ := s.accountRefreshJobs.get(id)
		if done {
			p.Import, p.Done = summary, true
		}
		err := s.store.persistImportProgress(p, pending)
		for _, delay := range []time.Duration{25 * time.Millisecond, 100 * time.Millisecond} {
			if err == nil || errors.Is(err, errImportClosed) {
				break
			}
			time.Sleep(delay)
			err = s.store.persistImportProgress(p, pending)
		}
		if err != nil {
			cancel()
			if errors.Is(err, errImportClosed) {
				s.accountRefreshJobs.discard(id)
			} else {
				log.Printf("保存导入进度失败: %s", id)
				err = s.failImportCheckpoint(id)
			}
			for range results {
			}
			return err
		}
		pending = pending[:0]
		if done {
			s.accountRefreshJobs.setImport(id, *summary, true)
			return nil
		}
	}
}

var errImportCheckpoint = errors.New("导入进度保存失败，仅保留已提交的明细，请核对已入库账号")

// Never publish uncommitted counts. If even the job table is unavailable,
// discard the cache so polling falls back to the durable checkpoint.
func (s *Server) failImportCheckpoint(id string) error {
	item, err := readImportHistory(s.store.db.QueryRow("SELECT started,updated,payload FROM app_import_jobs WHERE id="+s.store.bind(1), id))
	if err == nil && !item.Done && item.Import != nil {
		item.Done = true
		item.Import.Error = errImportCheckpoint.Error()
		err = s.store.persistImportProgress(item.accountRefreshProgress, nil)
	}
	if err != nil || !item.Done {
		s.accountRefreshJobs.discard(id)
	} else {
		s.accountRefreshJobs.restore(item.accountRefreshProgress)
	}
	return errImportCheckpoint
}

func (s *Store) persistImportProgress(p accountRefreshProgress, failures []accountRefreshFailure) error {
	body, err := json.Marshal(p)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	b := s.bind
	result, err := tx.Exec("UPDATE app_import_jobs SET updated="+b(1)+",done="+b(2)+",payload="+b(3)+" WHERE id="+b(4)+" AND done=FALSE", time.Now().UnixMilli(), p.Done, string(body), p.ID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return errImportClosed
	}
	if err := s.saveImportFailures(tx, p.ID, p.Failed-len(failures), failures); err != nil {
		return err
	}
	return tx.Commit()
}

type importHistoryItem struct {
	accountRefreshProgress
	Started int64 `json:"started"`
	Updated int64 `json:"updated"`
}

const importInterrupted = "导入已中断，请核对已处理记录后重新导入"

// The predicate and the payload update run in one statement. A concurrent
// heartbeat either renews the job first or sees a terminal row and stops.
func (s *Store) interruptStaleImports(ctx context.Context, now time.Time) error {
	query := `UPDATE app_import_jobs SET updated=?, done=TRUE,
		payload=json_set(payload,'$.done',json('true'),'$.import.error',?)
		WHERE done=FALSE AND updated<?`
	if s.backend == "postgres" {
		query = `UPDATE app_import_jobs SET updated=$1, done=TRUE,
			payload=jsonb_set(jsonb_set(payload::jsonb,'{done}','true'),'{import,error}',to_jsonb($2::text))::text
			WHERE done=FALSE AND updated<$3`
	}
	_, err := s.db.ExecContext(ctx, query, now.UnixMilli(), importInterrupted, now.Add(-importStaleAfter).UnixMilli())
	return err
}

func readImportHistory(row sqlScanner) (importHistoryItem, error) {
	var item importHistoryItem
	var payload string
	if err := row.Scan(&item.Started, &item.Updated, &payload); err != nil {
		return item, err
	}
	if err := json.Unmarshal([]byte(payload), &item.accountRefreshProgress); err != nil {
		return item, err
	}
	return item, nil
}

func (s *Server) handleImportHistory(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = min(max(page, 1), 1000000)
	const size = 20
	fail := func() { writeErr(w, 500, "读取导入历史失败") }
	b := s.store.bind
	if id := r.URL.Query().Get("id"); id != "" {
		rows, err := s.store.db.QueryContext(r.Context(), "SELECT account,reason FROM app_import_failures WHERE job_id="+b(1)+" ORDER BY position LIMIT 21 OFFSET "+b(2), id, (page-1)*size)
		if err != nil {
			fail()
			return
		}
		defer rows.Close()
		items := []accountRefreshFailure{}
		for rows.Next() {
			var f accountRefreshFailure
			if err := rows.Scan(&f.Account, &f.Error); err != nil {
				fail()
				return
			}
			items = append(items, f)
		}
		if rows.Err() != nil {
			fail()
			return
		}
		writeJSON(w, 200, map[string]any{"items": items[:min(size, len(items))], "more": len(items) > size})
		return
	}
	if err := s.store.interruptStaleImports(r.Context(), time.Now()); err != nil {
		fail()
		return
	}
	rows, err := s.store.db.QueryContext(r.Context(), "SELECT started,updated,payload FROM app_import_jobs ORDER BY started DESC,id LIMIT 21 OFFSET "+b(1), (page-1)*size)
	if err != nil {
		fail()
		return
	}
	defer rows.Close()
	items := []importHistoryItem{}
	for rows.Next() {
		item, err := readImportHistory(rows)
		if err != nil {
			fail()
			return
		}
		item.Errors = nil
		items = append(items, item)
	}
	if rows.Err() != nil {
		fail()
		return
	}
	writeJSON(w, 200, map[string]any{"items": items[:min(size, len(items))], "more": len(items) > size})
}
