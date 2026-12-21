package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

type accountRefreshFailure struct {
	Account string `json:"account"`
	Error   string `json:"error"`
	Code    string `json:"code,omitempty"`
}

type accountRefreshReport struct {
	failure *accountRefreshFailure
	partial *accountRefreshFailure
	unknown bool
}

type accountRefreshProgress struct {
	Import       *accountImportProgress  `json:"import,omitempty"`
	ID           string                  `json:"progress_id"`
	Total        int                     `json:"total"`
	Processed    int                     `json:"processed"`
	Refreshed    int                     `json:"refreshed"`
	Partial      int                     `json:"partial,omitempty"`
	PartialItems []accountRefreshFailure `json:"partial_items,omitempty"`
	QuotaUnknown int                     `json:"quota_unknown"`
	Failed       int                     `json:"failed"`
	Done         bool                    `json:"done"`
	Errors       []accountRefreshFailure `json:"errors"`
	updatedAt    time.Time
}

type accountImportProgress struct {
	Invalid    int    `json:"invalid"`
	Added      int    `json:"added"`
	Existing   int    `json:"existing"`
	Duplicates int    `json:"duplicates"`
	Merged     int    `json:"merged"`
	RTProvided int    `json:"rt_provided"`
	RTWritten  int    `json:"rt_written"`
	Error      string `json:"error,omitempty"`
}

func (j *accountRefreshJobs) setImport(id string, result accountImportProgress) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if p := j.items[id]; p != nil {
		p.Import = &result
		p.updatedAt = time.Now()
	}
}

func (j *accountRefreshJobs) discard(id string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	delete(j.items, id)
}

func (j *accountRefreshJobs) takeImport(id string, result accountImportProgress) accountRefreshProgress {
	j.mu.Lock()
	defer j.mu.Unlock()
	p := j.items[id]
	if p == nil {
		return accountRefreshProgress{ID: id, Done: true, Import: &accountImportProgress{Error: importInterrupted}, Errors: []accountRefreshFailure{}}
	}
	delete(j.items, id)
	p.Done, p.Import = true, &result
	return *p
}

type accountRefreshJobs struct {
	mu    sync.Mutex
	items map[string]*accountRefreshProgress
}

const (
	accountJobLimit     = 64
	accountJobRetention = 10 * time.Minute
)

func (s *Server) pruneJobCaches(now time.Time) {
	s.codexAuthJobs.mu.Lock()
	s.codexAuthJobs.pruneLocked(now)
	s.codexAuthJobs.mu.Unlock()
	for _, jobs := range []*accountRefreshJobs{&s.accountRefreshJobs, &s.accountRepairJobs} {
		jobs.mu.Lock()
		for id, p := range jobs.items {
			if p.Done && now.Sub(p.updatedAt) >= accountJobRetention {
				delete(jobs.items, id)
			}
		}
		jobs.mu.Unlock()
	}
}

func (j *accountRefreshJobs) create(total int) (string, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.items == nil {
		j.items = make(map[string]*accountRefreshProgress)
	}
	now := time.Now()
	active, completed := 0, 0
	var oldest *accountRefreshProgress
	for id, progress := range j.items {
		if !progress.Done {
			active++
			continue
		}
		if now.Sub(progress.updatedAt) >= accountJobRetention {
			delete(j.items, id)
			continue
		}
		completed++
		if oldest == nil || progress.updatedAt.Before(oldest.updatedAt) {
			oldest = progress
		}
	}
	if active >= accountJobLimit {
		return "", errors.New("too many account refresh jobs")
	}
	// Finished snapshots are a bounded polling cache, not execution slots.
	if completed >= accountJobLimit {
		delete(j.items, oldest.ID)
	}
	id := uuid4()
	j.items[id] = &accountRefreshProgress{ID: id, Total: total, Errors: []accountRefreshFailure{}, updatedAt: now}
	return id, nil
}

func (j *accountRefreshJobs) record(id string, failure *accountRefreshFailure) {
	j.recordReport(id, accountRefreshReport{failure: failure})
}

func (j *accountRefreshJobs) recordReport(id string, report accountRefreshReport) {
	j.mu.Lock()
	defer j.mu.Unlock()
	progress := j.items[id]
	if progress == nil || progress.Done {
		return
	}
	progress.Processed++
	switch {
	case report.failure != nil:
		progress.Failed++
		if len(progress.Errors) < 100 {
			progress.Errors = append(progress.Errors, *report.failure)
		}
	case report.partial != nil:
		progress.Partial++
		if len(progress.PartialItems) < 100 {
			progress.PartialItems = append(progress.PartialItems, *report.partial)
		}
	case report.unknown:
		progress.QuotaUnknown++
	default:
		progress.Refreshed++
	}
	progress.updatedAt = time.Now()
}

func (j *accountRefreshJobs) finish(id string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if progress := j.items[id]; progress != nil {
		progress.Done = true
		progress.updatedAt = time.Now()
	}
}

func (j *accountRefreshJobs) get(id string) (accountRefreshProgress, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	progress := j.items[id]
	if progress == nil {
		return accountRefreshProgress{}, false
	}
	if progress.Done && time.Since(progress.updatedAt) >= accountJobRetention {
		delete(j.items, id)
		return accountRefreshProgress{}, false
	}
	copy := *progress
	copy.Errors = append([]accountRefreshFailure{}, progress.Errors...)
	copy.PartialItems = append([]accountRefreshFailure(nil), progress.PartialItems...)
	return copy, true
}

func (s *Server) handleAccountsRefreshStart(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	selection, ok := readAccountEmailSelection(w, r, true)
	if !ok {
		return
	}
	selected, missing, err := s.store.accountsForRefresh(r.Context(), selection.Emails)
	if err != nil {
		writeErr(w, 500, "读取账号失败")
		return
	}
	if len(selected) == 0 && missing == 0 {
		writeErr(w, http.StatusBadRequest, "no accounts to refresh")
		return
	}
	id, err := s.accountRefreshJobs.create(len(selected) + missing)
	if err != nil {
		writeErr(w, http.StatusTooManyRequests, err.Error())
		return
	}
	for range missing {
		s.accountRefreshJobs.record(id, &accountRefreshFailure{Account: "已删除账号", Error: "account not found"})
	}
	ctx := context.WithoutCancel(r.Context())
	go s.runAccountRefreshJob(ctx, id, selected)
	writeJSON(w, http.StatusAccepted, map[string]any{"progress_id": id, "total": len(selected) + missing})
}

func (s *Store) accountsForRefresh(ctx context.Context, emails []string) ([]Account, int, error) {
	var items []Account
	var err error
	if len(emails) == 0 {
		rows, queryErr := s.db.QueryContext(ctx, `SELECT id,email,status FROM app_account_records WHERE email<>'' AND status NOT IN ('abnormal','banned') ORDER BY ordinal,id`)
		if queryErr != nil {
			return nil, 0, queryErr
		}
		defer rows.Close()
		for rows.Next() {
			var a Account
			if err := rows.Scan(&a.ID, &a.Email, &a.Status); err != nil {
				return nil, 0, err
			}
			items = append(items, a)
		}
		err = rows.Err()
	} else {
		items, err = s.selectedAccounts(ctx, emails)
	}
	if err != nil {
		return nil, 0, err
	}
	selected, missing := selectAccountsForRefresh(items, emails)
	return selected, missing, nil
}

func selectAccountsForRefresh(accounts []Account, emails []string) ([]Account, int) {
	want := map[string]bool{}
	for _, email := range emails {
		if email = normalizeAccountEmail(email); email != "" {
			want[email] = true
		}
	}
	all := len(emails) == 0
	selected := []Account{}
	seen := map[string]bool{}
	for _, account := range accounts {
		if seen[accountEmailKey(account.Email)] {
			continue
		}
		if accountEmailKey(account.Email) == "" || (all && isAbnormalAccountStatus(account.Status)) {
			continue
		}
		if all || want[accountEmailKey(account.Email)] {
			selected = append(selected, account)
			seen[accountEmailKey(account.Email)] = true
			delete(want, accountEmailKey(account.Email))
		}
	}
	return selected, len(want)
}

func (s *Server) runAccountRefreshJob(ctx context.Context, id string, accounts []Account) {
	defer s.accountRefreshJobs.finish(id)
	runAccountRefreshBatch(ctx, accounts, s.refreshAccountByEmail, func(index int, check accountCheckResult) {
		err := check.err
		if err == nil {
			s.accountRefreshJobs.recordReport(id, accountRefreshReport{unknown: check.outcome == quotaUnknown})
			return
		}
		account := accounts[index]
		label := ptrString(account.Email)
		if label == "" {
			label = fmt.Sprintf("账号 #%d", index+1)
		}
		message := err.Error()
		for _, secret := range []string{account.AccessToken, ptrString(account.RefreshToken), ptrString(account.IDToken), ptrString(account.Password), account.Proxy, s.cfg.Proxy} {
			if secret != "" {
				message = strings.ReplaceAll(message, secret, "[redacted]")
			}
		}
		s.accountRefreshJobs.record(id, &accountRefreshFailure{Account: label, Error: truncateText(message, 500)})
	})
}

func (s *Server) handleAccountsRefreshProgress(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/accounts/refresh/progress/")
	if id == "" || strings.Contains(id, "/") {
		writeErr(w, http.StatusBadRequest, "invalid progress id")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	progress, ok := s.accountRefreshJobs.get(id)
	if !ok && s.store != nil {
		item, err := s.store.loadImportProgress(r.Context(), id)
		if err == nil && !item.Done && time.Since(item.updatedAt) > importStaleAfter {
			if err = s.store.interruptStaleImports(r.Context(), time.Now()); err == nil {
				item, err = s.store.loadImportProgress(r.Context(), id)
			}
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusInternalServerError, "读取导入进度失败")
			return
		}
		if err == nil {
			progress, ok = item, true
		}
	}
	if !ok {
		writeErr(w, http.StatusNotFound, "progress not found")
		return
	}
	writeJSON(w, http.StatusOK, progress)
}
