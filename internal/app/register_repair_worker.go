package app

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

func (s *registerService) runRepairAbnormalJob(ctx context.Context) {
	cfg := s.snapshot()
	threads := maxInt(cfg.Threads, 1)
	targets := []accountRepairTarget{}
	if s.server != nil && s.server.store != nil {
		filter, args := s.server.pooledRepairFilter()
		accounts, loadErr := readAccountRecords(s.server.store.db, filter+` ORDER BY ordinal,id`, args...)
		if loadErr != nil {
			s.appendLog("读取待修复账号失败", "red")
		}
		pending := []string{}
		for _, item := range s.server.pendingRegisterAccounts() {
			if !item.repairable() {
				continue
			}
			pending = append(pending, item.Email)
		}
		targets = accountRepairTargets(accounts, pending)
		if err := s.server.prepareAccountRepair(ctx, targets); err != nil {
			s.appendLog("异常账号修复停止：准备 Mihomo 代理失败: "+err.Error(), "red")
			s.mu.Lock()
			s.cfg.Enabled = false
			s.cfg.Stats.Running = 0
			s.cfg.Stats.FinishedAt = nowISO()
			s.cfg.Stats.UpdatedAt = nowISO()
			s.cancel = nil
			_ = s.saveLocked()
			s.mu.Unlock()
			return
		}
	}
	actualWorkers := min(maxInt(threads, 1), len(targets))
	s.appendLog(fmt.Sprintf("待修复账号 %d 个（含异常、注册待接续和凭据补全），配置线程数=%d，实际并发=%d，排队=%d", len(targets), threads, actualWorkers, maxInt(len(targets)-actualWorkers, 0)), "yellow")
	s.mu.Lock()
	if s.cfg.Stats.JobID == cfg.Stats.JobID {
		s.cfg.Stats.Threads = threads
		s.cfg.Stats.RepairTotal = len(targets)
		s.cfg.Stats.Running = 0
		s.cfg.Stats.Queued = len(targets)
		s.cfg.Stats.UpdatedAt = nowISO()
		_ = s.saveLocked()
	}
	s.mu.Unlock()
	success, partial, fail, canceled := 0, 0, 0, 0
	updateCounts := func(stats *RegisterStats) {
		stats.Success, stats.Partial, stats.Fail = success, partial, fail
		stats.Done = success + partial + fail
		if stats.Done > 0 {
			stats.SuccessRate = round1(float64(success) * 100 / float64(stats.Done))
		}
		if start, err := parseAccountTime(stats.StartedAt); err == nil {
			stats.ElapsedSeconds = round1(time.Since(start).Seconds())
			if stats.Done > 0 {
				stats.AvgSeconds = round1(stats.ElapsedSeconds / float64(stats.Done))
			}
		}
	}
	runAccountRepairTargets(ctx, targets, threads, accountRepairTimeout(cfg.Mail), func(ctx context.Context, target *accountRepairTarget, index int) error {
		return runAccountRepairWithProgress(ctx, 15*time.Second, func(message string) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.cfg.Stats.JobID != cfg.Stats.JobID {
				return
			}
			s.logs = append(s.logs, registerLogItem{Time: nowISO(), Text: fmt.Sprintf("[任务%d] %s %s", index, target.email, message), Level: "yellow"})
			if len(s.logs) > 300 {
				s.logs = s.logs[len(s.logs)-300:]
			}
			s.cfg.Stats.UpdatedAt = nowISO()
			_ = s.saveLocked()
		}, func(ctx context.Context) error {
			return s.server.repairAccountTarget(ctx, target, index)
		})
	}, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.cfg.Stats.JobID != cfg.Stats.JobID {
			return
		}
		s.cfg.Stats.Running++
		s.cfg.Stats.Queued = maxInt(s.cfg.Stats.Queued-1, 0)
		s.cfg.Stats.Threads = threads
		s.cfg.Stats.UpdatedAt = nowISO()
		_ = s.saveLocked()
	}, func(item accountRepairTarget, index int, err error) {
		if s.snapshot().Stats.JobID != cfg.Stats.JobID {
			return
		}
		if err == nil && item.rtStatus.partial() {
			partial++
			s.appendLog(fmt.Sprintf("[任务%d] %s 部分修复：%s", index, item.email, item.rtStatus.message()), "yellow")
		} else if err == nil {
			success++
			s.appendLog(fmt.Sprintf("[任务%d] %s 异常账号修复成功：%s", index, item.email, item.rtStatus.message()), "green")
		} else if errors.Is(err, context.Canceled) && errors.Is(ctx.Err(), context.Canceled) {
			canceled++
			s.appendLog(fmt.Sprintf("[任务%d] %s 修复已取消，保留当前进度供下次接续", index, item.email), "yellow")
		} else {
			fail++
			message := err.Error()
			for _, secret := range []string{item.account.AccessToken, ptrString(item.account.Password), ptrString(item.account.MFASecret), ptrString(item.account.RefreshToken), ptrString(item.account.IDToken)} {
				if secret != "" {
					message = strings.ReplaceAll(message, secret, "[redacted]")
				}
			}
			message = fmt.Sprintf("[任务%d] %s 异常账号修复失败: %s", index, item.email, truncateText(message, 500))
			s.appendLog(message, "red")
			s.recordFailure(cfg.Stats.JobID, index, errors.New(message))
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.cfg.Stats.JobID != cfg.Stats.JobID {
			return
		}
		updateCounts(&s.cfg.Stats)
		s.cfg.Stats.Running--
		s.cfg.Stats.UpdatedAt = nowISO()
		_ = s.saveLocked()
	}, func() bool {
		snapshot := s.snapshot()
		return snapshot.Enabled && snapshot.Stats.JobID == cfg.Stats.JobID
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.Stats.JobID != cfg.Stats.JobID {
		return
	}
	stopped := !s.cfg.Enabled || ctx.Err() != nil
	s.cfg.Enabled = false
	updateCounts(&s.cfg.Stats)
	s.cfg.Stats.Running = 0
	s.cfg.Stats.Queued = 0
	s.cfg.Stats.FinishedAt = nowISO()
	s.cfg.Stats.UpdatedAt = nowISO()
	message := fmt.Sprintf("异常账号修复结束，成功%d，部分修复%d，失败%d", success, partial, fail)
	if stopped {
		message = fmt.Sprintf("异常账号修复已停止，成功%d，部分修复%d，失败%d，未处理%d", success, partial, fail, len(targets)-s.cfg.Stats.Done-canceled)
		if canceled > 0 {
			message += fmt.Sprintf("，取消%d", canceled)
		}
	}
	s.logs = append(s.logs, registerLogItem{Time: nowISO(), Text: message, Level: "yellow"})
	s.cancel = nil
	_ = s.saveLocked()
}

func shouldFallbackPendingRegistrationToBrowser(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || isAccountDeactivatedError(err) || isRateLimitErrorText(err) {
		return false
	}
	if registerMailboxReceivedNoCode(err) {
		return true
	}
	text := strings.ToLower(err.Error())
	for _, marker := range []string{
		"registration_disallowed",
		"oauth callback code",
		"password verify response missing oauth code",
		"session is no longer valid",
		"invalid_state",
		"invalid_auth_step",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// A working mailbox returning no new code is different from an unreachable
// provider. A fresh browser authorization can establish the correct OTP step,
// but must not disguise provider errors or cancellation as another login.
func registerMailboxReceivedNoCode(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || isRateLimitErrorText(err) || isAccountDeactivatedError(err) {
		return false
	}
	message := err.Error()
	if !strings.Contains(message, "获取邮箱验证码失败") {
		return false
	}
	if strings.Contains(message, "no_code") {
		return true
	}
	_, after, ok := strings.Cut(message, "无新验证码")
	if !ok {
		return false
	}
	count, _, ok := strings.Cut(after, "次")
	n, parseErr := strconv.Atoi(count)
	return ok && parseErr == nil && n > 0
}

func (s *registerService) resumePendingRegisterAccount(ctx context.Context, provider registerProvider, mailbox *registerMailbox, password string, index int) error {
	session, ok := provider.Session().(*registerSession)
	if !ok {
		return errors.New("注册会话不可用于密码接续")
	}
	email := strings.TrimSpace(mailbox.Address)
	cfg := s.snapshot()
	profile := registerProfileConfig{Name: cfg.ProfileName, Birthdate: cfg.ProfileBirthdate}
	previousHook := session.onPasswordAccepted
	session.onPasswordAccepted = func() error { return s.confirmPendingPassword(email, password) }
	defer func() { session.onPasswordAccepted = previousHook }()
	if secret, _ := s.pendingMFAForEmail(email); secret != "" && secret != session.loginMFASecret {
		session.loginMFASecret = secret
		session.loginMFAConfirmed = false
	}
	// A historical OTP timeout says nothing about this authorization session.
	// Inspect the current Platform response before considering Web fallback.
	// The mailbox provider owns the configured OTP wait. Preserve the repair
	// deadline here so authorization time does not consume a separate fixed
	// 30-second budget and prematurely cancel a 120-second code wait.
	tokens, err := session.loginWithPasswordContinuation(ctx, email, password, session.loginMFASecret, &profile, func(ctx context.Context, notBefore time.Time) (string, error) {
		mailbox.CodeNotBefore = notBefore
		return provider.WaitForCode(ctx, mailbox)
	})
	if err != nil && session.loginMFAConfirmed {
		if saveErr := s.savePendingMFA(email, "enabled", session.loginMFASecret); saveErr != nil {
			return fmt.Errorf("%w；保存已验证的 2FA 密钥失败: %v", err, saveErr)
		}
	}
	if errors.Is(err, errICloudNoCodeAtDeadline) {
		return fmt.Errorf("接续注册未完成: %w", err)
	}
	if err != nil && (isInvalidLoginPassword(err) || session.passwordLoginRejected) {
		// A persisted candidate can come from an interrupted registration and
		// therefore be rejected by the login form. Reset it with a fresh mailbox
		// OTP before treating the registration as unrecoverable.
		reportAccountRepairProgress(ctx, "保存密码未生效，改用邮箱验证码重置密码")
		resetTokens, resetErr := s.resetPendingRegisterPasswordForRepair(ctx, provider, mailbox, password, session.proxyRoute.URL)
		if resetErr == nil {
			session.passwordConfirmed = true
			tokens, err = resetTokens, nil
		} else {
			err = fmt.Errorf("候选密码登录失败，邮箱重置密码也未完成: %w", resetErr)
		}
	}
	if shouldFallbackPendingRegistrationToBrowser(err) {
		platformErr := err
		// A stored candidate does not prove an account exists. The Platform
		// signup and ChatGPT Web signup have different authorization sessions.
		reportAccountRepairProgress(ctx, "Platform 接续未完成，改用 ChatGPT Web 接续")
		s.appendLog(fmt.Sprintf("[任务%d] %s Platform 接续未完成，交给 ChatGPT Web 页面判断注册状态", index, email), "yellow")
		tokens, err = s.resumePendingRegisterInBrowser(ctx, session, provider, mailbox, password, profile)
		if err == nil {
			session.passwordConfirmed = session.passwordConfirmed || boolAny(tokens["password_confirmed"], false)
		} else {
			err = fmt.Errorf("ChatGPT Web 接续失败: %w；此前 Platform 接续失败: %s", err, platformErr)
		}
	}
	if err != nil {
		return fmt.Errorf("接续注册未完成: %w", err)
	}
	return s.completeRecoveredRegisterAccount(ctx, provider, mailbox, password, tokens, index)
}

func (s *registerService) resumePendingRegisterInBrowser(ctx context.Context, session *registerSession, provider registerProvider, mailbox *registerMailbox, password string, profile registerProfileConfig) (map[string]any, error) {
	email := strings.TrimSpace(mailbox.Address)
	setup := s.signupBrowserFactory
	if setup == nil {
		setup = registerPendingInBrowser
	}
	tokens, err := setup(ctx, session, email, password, profile, func(ctx context.Context, notBefore time.Time) (string, error) {
		mailbox.CodeNotBefore = notBefore
		return provider.WaitForCode(ctx, mailbox)
	})
	// The saved candidate may belong to an interrupted registration and
	// therefore be rejected by the login form. In that case use the
	// mailbox-bound password reset flow before declaring the registration
	// unrecoverable. Reset success is the only point at which the candidate
	// becomes trusted for the subsequent MFA step.
	if err != nil && isInvalidLoginPassword(err) {
		reportAccountRepairProgress(ctx, "保存密码未生效，改用邮箱验证码重置密码")
		resetTokens, resetErr := s.resetPendingRegisterPasswordForRepair(ctx, provider, mailbox, password, session.proxyRoute.URL)
		if resetErr == nil {
			session.passwordConfirmed = true
			tokens, err = resetTokens, nil
		} else {
			err = fmt.Errorf("候选密码登录失败，邮箱重置密码也未完成: %w", resetErr)
		}
	}
	if err == nil {
		session.passwordConfirmed = session.passwordConfirmed || boolAny(tokens["password_confirmed"], false)
	}
	return tokens, err
}
