package app

import (
	"context"
	"net/http"
	"strings"
)

func selectAbnormalAccounts(accounts []Account, emails []string) []Account {
	want := make(map[string]bool, len(emails))
	for _, email := range emails {
		if email = normalizeAccountEmail(email); email != "" {
			want[email] = true
		}
	}
	selected := make([]Account, 0, len(want))
	for _, account := range accounts {
		if needsAccountRepair(account) && want[accountEmailKey(account.Email)] {
			selected = append(selected, account)
			delete(want, accountEmailKey(account.Email))
		}
	}
	return selected
}

func (s *Server) accountRepairRunning() bool {
	if s.register != nil {
		s.register.mu.RLock()
		running := s.register.cfg.Stats.JobKind == "repair_abnormal" && (s.register.cfg.Enabled || s.register.cfg.Stats.Running > 0)
		s.register.mu.RUnlock()
		if running {
			return true
		}
	}
	s.accountRepairJobs.mu.Lock()
	defer s.accountRepairJobs.mu.Unlock()
	for _, job := range s.accountRepairJobs.items {
		if !job.Done {
			return true
		}
	}
	return false
}

func (s *Server) handleAccountsRepairStart(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	selection, ok := readAccountEmailSelection(w, r, false)
	if !ok {
		return
	}
	items, loadErr := s.store.selectedAccounts(r.Context(), selection.Emails)
	if loadErr != nil {
		writeErr(w, 500, "读取账号失败")
		return
	}
	selected := selectAbnormalAccounts(items, selection.Emails)
	// Only include pending records eligible for automatic repair.
	pending := s.selectPendingRegisterEmails(selection.Emails, true)
	skipped := 0
	if len(selected)+len(pending) == 0 {
		writeErr(w, http.StatusBadRequest, "请选择待修复账号")
		return
	}
	targets := accountRepairTargets(selected, pending)
	id, err := s.accountRepairJobs.create(len(targets))
	if err != nil {
		writeErr(w, http.StatusTooManyRequests, err.Error())
		return
	}
	go s.runAccountRepairJob(context.WithoutCancel(r.Context()), id, selected, pending)
	writeJSON(w, http.StatusAccepted, map[string]any{"progress_id": id, "total": len(targets), "skipped": skipped})
}

func (s *Server) runAccountRepairJob(ctx context.Context, id string, accounts []Account, pendingEmails []string) {
	defer s.accountRepairJobs.finish(id)
	targets := accountRepairTargets(accounts, pendingEmails)
	if err := s.prepareAccountRepair(ctx, targets); err != nil {
		for _, target := range targets {
			s.accountRepairJobs.record(id, &accountRefreshFailure{Account: firstNonEmpty(target.email, "账号"), Error: "准备 Mihomo 修复代理失败: " + err.Error()})
		}
		return
	}
	mail := RegisterMailConfig{}
	if s.register != nil {
		mail = s.register.snapshot().Mail
	}
	runAccountRepairTargets(ctx, targets, s.accountRepairThreads(), accountRepairTimeout(mail), s.repairAccountTarget, nil, func(item accountRepairTarget, _ int, err error) {
		if err == nil && item.rtStatus.partial() {
			s.accountRepairJobs.recordReport(id, accountRefreshReport{partial: &accountRefreshFailure{
				Account: firstNonEmpty(item.email, "账号"), Code: "rt_" + string(item.rtStatus), Error: item.rtStatus.message(),
			}})
			return
		}
		if err == nil {
			s.accountRepairJobs.record(id, nil)
			return
		}
		message := err.Error()
		for _, secret := range []string{item.account.AccessToken, ptrString(item.account.Password), ptrString(item.account.MFASecret), ptrString(item.account.RefreshToken), ptrString(item.account.IDToken), item.account.Proxy, s.cfg.Proxy} {
			if secret != "" {
				message = strings.ReplaceAll(message, secret, "[redacted]")
			}
		}
		s.accountRepairJobs.record(id, &accountRefreshFailure{Account: firstNonEmpty(item.email, "账号"), Error: truncateText(message, 500)})
	})
}

func (s *Server) handleAccountsRepairProgress(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/accounts/repair/progress/")
	if id == "" || strings.Contains(id, "/") {
		writeErr(w, http.StatusBadRequest, "invalid progress id")
		return
	}
	progress, ok := s.accountRepairJobs.get(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "progress not found")
		return
	}
	writeJSON(w, http.StatusOK, progress)
}
