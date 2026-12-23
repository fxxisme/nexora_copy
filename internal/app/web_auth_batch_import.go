package app

import (
	"errors"
	"net/http"
	"strings"
	"time"
)

// Import only a finished Web login's server-side results. No second login or
// client-provided token is needed, and the password/2FA never enter progress JSON.
func (s *Server) handleWebAuthBatchImport(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/codex-auth/batch/"), "/import")
	if id == "" || strings.Contains(id, "/") {
		writeErr(w, http.StatusBadRequest, "invalid progress id")
		return
	}
	job, ok := s.codexAuthJobs.getRaw(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "登录结果不存在或已过期，请重新登录")
		return
	}
	if job.Mode != string(authBatchModeWeb) || !job.Done {
		writeErr(w, http.StatusConflict, "仅支持已完成的普通网页登录任务")
		return
	}
	results := []Account{}
	positions := map[string]int{}
	for _, item := range job.Items {
		if item.Status != "success" {
			continue
		}
		a, err := webAuthBatchAccount(item)
		if err != nil {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		key := accountEmailKey(a.Email)
		if i, exists := positions[key]; exists {
			results[i] = a
		} else {
			positions[key] = len(results)
			results = append(results, a)
		}
	}
	if len(results) == 0 {
		writeErr(w, http.StatusBadRequest, "没有可添加的成功登录账号")
		return
	}
	added, updated := 0, 0
	err := s.store.updateIdentities(results, func(accounts []Account) []Account {
		for _, next := range results {
			index := -1
			for i := range accounts {
				if accountEmailKey(accounts[i].Email) == accountEmailKey(next.Email) {
					index = i
					break
				}
			}
			if index < 0 {
				if next.Type == "" {
					next.Type = "free"
				}
				accounts = append(accounts, next)
				added++
				continue
			}
			current := accounts[index]
			// Keep quota, usage counters, mailbox, group and proxy assignments.
			current.AccessToken, current.SourceType = next.AccessToken, "web"
			current.Email = next.Email
			current.ExportType = ""
			current.IsSignupToken = next.IsSignupToken
			current.Password, current.PasswordStatus = next.Password, next.PasswordStatus
			current.MFASecret, current.MFAStatus = next.MFASecret, next.MFAStatus
			current.RefreshToken, current.IDToken = next.RefreshToken, next.IDToken
			current.ClientID, current.ExpiresAt = next.ClientID, next.ExpiresAt
			if next.AccountID != nil {
				current.AccountID = next.AccountID
			}
			if next.UserID != nil {
				current.UserID = next.UserID
			}
			if next.Type != "" {
				current.Type = next.Type
			}
			if current.Status == AccountAbnormal {
				current.Status = AccountActive
				current.ImageQuotaUnknown = true
				current.QuotaCheckedAt = ""
				current.RateLimitedAt, current.RateLimitResetAt, current.RestoreAt = nil, nil, nil
			}
			accounts[index] = current
			updated++
		}
		return accounts
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "保存登录账号失败")
		return
	}
	s.clearCompletedRegisterRecovery(results)
	if s.logSvc != nil {
		s.logSvc.add("account", "批量网页登录添加账号", map[string]any{"added": added, "updated": updated})
	}
	writeJSON(w, http.StatusOK, map[string]any{"added": added, "updated": updated, "total": added + updated})
}

func webAuthBatchAccount(item codexAuthBatchItem) (Account, error) {
	if item.Credential == nil || item.Export == nil {
		return Account{}, errors.New("登录结果缺少凭据，请重新登录")
	}
	credential, result := item.Credential, item.Export
	email := strings.TrimSpace(result.Email)
	if email == "" || !strings.EqualFold(email, strings.TrimSpace(credential.Email)) {
		return Account{}, errors.New("登录结果与输入邮箱不一致，未添加账号")
	}
	access := strings.TrimSpace(result.Tokens["access_token"])
	if access == "" || strings.TrimSpace(credential.Password) == "" || strings.TrimSpace(credential.MFASecret) == "" {
		return Account{}, errors.New("登录结果缺少令牌、密码或 2FA 密钥")
	}
	secret := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(credential.MFASecret), " ", ""))
	if _, err := registerTOTP(secret, time.Now()); err != nil {
		return Account{}, errors.New("登录结果的 2FA 密钥格式无效")
	}
	a := accountFromRecord(access, "web", map[string]any{
		"email": email, "password": credential.Password, "password_status": "confirmed",
		"mfa_secret": secret, "mfa_status": "enabled", "image_quota_unknown": true,
		"refresh_token": result.Tokens["refresh_token"], "id_token": result.Tokens["id_token"],
		"client_id": webOAuthClientID, "account_id": result.ChatGPTAccountID, "user_id": result.ChatGPTUserID,
	})
	// Missing plan metadata must not downgrade an existing paid account.
	a.Type = ""
	if strings.TrimSpace(result.PlanType) != "" {
		a.Type = normalizeAccountType(result.PlanType)
	}
	a.ExpiresAt = result.Credentials["expires_at"]
	return a, nil
}
