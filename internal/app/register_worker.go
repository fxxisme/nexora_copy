package app

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"time"
)

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

type registerTaskResult struct {
	OK         bool
	TokenSaved bool
	Milestone  bool
	Message    string
	Stop       bool
	StopReason string
	Counted    bool
	Skipped    bool
}

type registerCapacityExhaustedError struct {
	message string
}

func (e registerCapacityExhaustedError) Error() string { return e.message }

type registerPasswordStepUnavailableError struct {
	message string
}

func (e registerPasswordStepUnavailableError) Error() string { return e.message }

type registerMailboxAlreadyRegisteredError struct {
	message string
}

func (e registerMailboxAlreadyRegisteredError) Error() string { return e.message }

func (s *registerService) probePasswordSignup(ctx context.Context, cfg RegisterConfig) error {
	route, err := s.resolveRegisterTaskProxy(ctx, cfg)
	if err != nil {
		return err
	}
	defer route.release()
	provider, err := s.createProviderWithProxy(cfg.Mail, route.current().URL)
	if err != nil {
		return err
	}
	defer provider.Close()
	if session, ok := provider.Session().(*registerSession); ok {
		session.proxyRoute = route.current()
		s.bindRegisterProxyAPI(session, cfg, 0)
	}
	probeEmail := "registration-probe-" + randomToken(12) + "@example.com"
	_, err = provider.Session().platformAuthorizeForRegistration(ctx, uuid4(), probeEmail)
	if err != nil {
		return fmt.Errorf("密码注册步骤预检失败: %w", err)
	}
	return nil
}

func (s *registerService) runRegisterJob(ctx context.Context) {
	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	jobID := strings.TrimSpace(cfg.Stats.JobID)
	threads := maxInt(cfg.Threads, 1)
	submitted := 0
	finished := 0
	skipped := 0
	done := 0
	success := 0
	fail := 0
	// A worker reports token persistence before optional credential completion,
	// then a terminal event. Buffer both so cancellation can always drain.
	results := make(chan registerTaskResult, 2*threads)
	var wg sync.WaitGroup
	consumeResult := func(result registerTaskResult) {
		if result.Milestone {
			done++
			success++
			s.updateRegisterStatsForJob(jobID, submitted, done, success, fail, submitted-finished, 0)
			return
		}
		finished++
		if result.Skipped {
			skipped++
		}
		if result.Counted && !result.TokenSaved {
			done++
			if result.OK {
				success++
			} else {
				fail++
			}
		}
		if result.Message != "" {
			level := "red"
			if result.Stop || result.Skipped {
				level = "yellow"
			}
			s.appendLog(result.Message, level)
		}
		// Persist each completed result, including results drained after the
		// user stopped the job, so the UI does not lag behind the live log.
		s.updateRegisterStatsForJob(jobID, submitted, done, success, fail, submitted-finished, 0)
	}
	// Prepare once per job, including jobs resumed on server startup, before
	// any probe or worker can use the dedicated Mihomo listeners.
	if s.server != nil && s.server.store != nil {
		if err := s.server.ensureRegisterMihomo(ctx); err != nil {
			s.appendLog("注册任务停止：准备 Mihomo 注册代理失败: "+err.Error(), "red")
			goto finish
		}
	}
	if s.passwordStepProbe != nil {
		if err := s.passwordStepProbe(ctx, cfg); err != nil {
			s.appendLog("注册任务停止（未领取邮箱）："+err.Error(), "red")
			goto finish
		}
	}
	for {
		select {
		case <-ctx.Done():
			goto finish
		default:
		}
		snapshot := s.snapshot()
		if !snapshot.Enabled {
			break
		}
		if s.registerTargetReached(snapshot, submitted-skipped) {
			break
		}
		running := submitted - finished
		for running < threads && !s.registerTargetReached(snapshot, submitted-skipped) && snapshot.Enabled && ctx.Err() == nil {
			submitted++
			running++
			wg.Add(1)
			index := submitted
			go func(jobIndex int, snapshot RegisterConfig) {
				defer wg.Done()
				tokenSaved := false
				taskCtx := context.WithValue(ctx, registerTokenSavedKey{}, func() {
					if !tokenSaved {
						tokenSaved = true
						results <- registerTaskResult{Milestone: true}
					}
				})
				run := s.registerTaskRunner
				if run == nil {
					run = s.runRegisterTask
				}
				ok, err := run(taskCtx, snapshot, jobIndex)
				result := registerTaskResult{OK: ok, Counted: true, TokenSaved: tokenSaved}
				if err != nil {
					result.Message = fmt.Sprintf("[任务%d] %s", jobIndex, err.Error())
					var registeredErr registerMailboxAlreadyRegisteredError
					var passwordStepErr registerPasswordStepUnavailableError
					result.Skipped = errors.As(err, &registeredErr)
					switch {
					case result.Skipped:
						result.Counted = false
					case shouldStopForRegisterCapacityExhausted(err):
						result.Stop = true
						result.StopReason = "邮箱 provider 暂无可用资源"
						result.Counted = false
					default:
						if errors.As(err, &passwordStepErr) {
							result.Stop = true
							result.StopReason = "上游未提供密码注册步骤"
						}
						if !tokenSaved {
							s.recordFailure(snapshot.Stats.JobID, jobIndex, err)
						}
					}
				}
				// Token success has already been counted. The terminal event
				// releases the worker slot without counting it a second time.
				results <- result
			}(index, snapshot)
		}
		s.updateRegisterStatsForJob(jobID, submitted, done, success, fail, running, 0)
		if running == 0 {
			time.Sleep(time.Duration(maxInt(snapshot.CheckInterval, 5)) * time.Second)
			continue
		}
		select {
		case result := <-results:
			consumeResult(result)
			if result.Stop {
				s.appendLog("注册任务停止："+result.StopReason, "yellow")
				goto finish
			}
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			goto finish
		}
	}
finish:
	wgDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(wgDone)
	}()
	for {
		select {
		case result := <-results:
			consumeResult(result)
		case <-wgDone:
			for {
				select {
				case result := <-results:
					consumeResult(result)
				default:
					goto drained
				}
			}
		}
	}
drained:
	s.mu.Lock()
	if jobID != "" && s.cfg.Stats.JobID != jobID {
		// Reset/restart may have created a newer job while this one was
		// draining. Never let the old worker overwrite the newer job's
		// counters, enabled state, logs, or cancel function.
		s.mu.Unlock()
		return
	}
	s.cfg.Enabled = false
	s.cfg.Stats.Running = 0
	s.cfg.Stats.Queued = 0
	s.cfg.Stats.Done = done
	s.cfg.Stats.Success = success
	s.cfg.Stats.Fail = fail
	s.cfg.Stats.FinishedAt = nowISO()
	s.cfg.Stats.UpdatedAt = nowISO()
	s.logs = append(s.logs, registerLogItem{Time: nowISO(), Text: fmt.Sprintf("注册任务结束，成功%d，失败%d，跳过%d", success, fail, skipped), Level: "yellow"})
	s.cancel = nil
	_ = s.saveLocked()
	s.mu.Unlock()
}

func isRegisterCapacityExhaustedError(err error) bool {
	if err == nil {
		return false
	}
	var capacityErr registerCapacityExhaustedError
	if errors.As(err, &capacityErr) {
		return true
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "暂无可用别名") ||
		strings.Contains(text, "别名池为空") ||
		strings.Contains(text, "邮箱池暂无可用") ||
		strings.Contains(text, "mailbox pool") ||
		strings.Contains(text, "alias pool")
}

func shouldStopForRegisterCapacityExhausted(err error) bool {
	var capacityErr registerCapacityExhaustedError
	return errors.As(err, &capacityErr)
}

func (s *registerService) updateRegisterStats(submitted, done, success, fail, running int) {
	s.updateRegisterStatsForJob("", submitted, done, success, fail, running, 0)
}

func (s *registerService) updateRegisterStatsForJob(jobID string, submitted, done, success, fail, running, queued int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if jobID != "" && s.cfg.Stats.JobID != jobID {
		return
	}
	s.cfg.Stats.Done = done
	s.cfg.Stats.Success = success
	s.cfg.Stats.Fail = fail
	s.cfg.Stats.Running = running
	s.cfg.Stats.Queued = maxInt(queued, 0)
	s.cfg.Stats.Threads = maxInt(s.cfg.Threads, 1)
	s.cfg.Stats.CurrentQuota = s.currentRegisterQuota()
	s.cfg.Stats.CurrentAvailable = s.currentRegisterAvailable()
	s.cfg.Stats.UpdatedAt = nowISO()
	if started := strings.TrimSpace(s.cfg.Stats.StartedAt); started != "" {
		if st, err := time.Parse(time.RFC3339Nano, started); err == nil {
			elapsed := time.Since(st).Seconds()
			s.cfg.Stats.ElapsedSeconds = round1(elapsed)
			if success > 0 {
				s.cfg.Stats.AvgSeconds = round1(elapsed / float64(success))
			}
			if success+fail > 0 {
				s.cfg.Stats.SuccessRate = round1(float64(success) * 100 / float64(success+fail))
			}
		}
	}
	_ = s.saveLocked()
}

func round1(v float64) float64 {
	return float64(int(v*10+0.5)) / 10
}

func (s *registerService) registerTargetReached(cfg RegisterConfig, submitted int) bool {
	switch strings.TrimSpace(cfg.Mode) {
	case "quota":
		return s.currentRegisterQuota() >= cfg.TargetQuota
	case "available":
		return s.currentRegisterAvailable() >= cfg.TargetAvailable
	default:
		return submitted >= cfg.Total
	}
}

func (s *registerService) currentRegisterQuota() int {
	sum := 0
	if s != nil && s.server != nil && s.server.store != nil {
		_ = s.server.store.db.QueryRow("SELECT COALESCE(SUM(quota),0) FROM app_account_records WHERE status='active'").Scan(&sum)
	}
	return sum
}

func (s *registerService) currentRegisterAvailable() int {
	count := 0
	if s != nil && s.server != nil && s.server.store != nil {
		_ = s.server.store.db.QueryRow("SELECT COUNT(*) FROM app_account_records WHERE status='active'").Scan(&count)
	}
	return count
}

func (s *registerService) runRegisterTask(ctx context.Context, cfg RegisterConfig, index int) (ok bool, err error) {
	s.appendLog(fmt.Sprintf("[任务%d] 任务启动", index), "yellow")
	route, err := s.resolveRegisterTaskProxy(ctx, cfg, index)
	if err != nil {
		return false, fmt.Errorf("选择注册代理失败: %w", err)
	}
	defer route.release()
	defer func() {
		if route.NodeID == "" || s.server == nil || s.server.store == nil {
			return
		}
		if !ok && ctx.Err() == nil && isTransientRegisterNetworkError(err) {
			_ = s.server.store.recordProxyNodeRuntimeResult(route, false)
			s.appendLog(fmt.Sprintf("[任务%d] 注册代理节点[%s] 连接失败，已暂时跳过", index, route.NodeID), "yellow")
		}
	}()
	if route.NodeID != "" {
		s.appendLog(fmt.Sprintf("[任务%d] 注册代理节点[%s]", index, route.NodeID), "yellow")
	} else if cfg.ProxyAPI.Enabled {
		message := "已分配本任务独占的 Sticky 住宅代理"
		if cfg.ProxyAPI.Mode == "session" {
			message = "已生成本任务独立的住宅代理会话"
		} else if cfg.ProxyAPI.Mode == "rotating" {
			message = "本任务使用账密 Rotating IP 住宅网关"
		}
		s.appendLog(fmt.Sprintf("[任务%d] %s", index, message), "yellow")
	}
	var provider registerProvider
	var mailbox *registerMailbox
	var createErrors []string
	createAttempts := 0
	capacityExhaustedAttempts := 0
	for attempt := 0; attempt < maxInt(s.enabledRegisterProviderCount(cfg.Mail), 1); attempt++ {
		provider, err = s.createProviderWithProxy(cfg.Mail, route.current().URL)
		if err != nil {
			createErrors = append(createErrors, err.Error())
			createAttempts++
			if isRegisterCapacityExhaustedError(err) {
				capacityExhaustedAttempts++
			}
			continue
		}
		if session, ok := provider.Session().(*registerSession); ok {
			session.proxyRoute = route.current()
			s.bindRegisterNetworkRetry(session, index)
			s.bindRegisterProxyAPI(session, cfg, index)
		}
		mailbox, err = provider.CreateMailbox("")
		if err == nil {
			break
		}
		createErrors = append(createErrors, fmt.Sprintf("%s: %s", provider.Name(), err.Error()))
		createAttempts++
		if isRegisterCapacityExhaustedError(err) {
			capacityExhaustedAttempts++
		}
		provider.Close()
		provider = nil
	}
	if provider == nil || mailbox == nil {
		if len(createErrors) > 0 {
			message := strings.Join(createErrors, "; ")
			if createAttempts > 0 && capacityExhaustedAttempts == createAttempts {
				return false, registerCapacityExhaustedError{message: message}
			}
			return false, errors.New(message)
		}
		return false, errors.New("创建邮箱失败")
	}
	email := strings.TrimSpace(mailbox.Address)
	defer provider.Close()
	mailbox.CodeNotBefore = time.Now().UTC()
	if email == "" {
		return false, errors.New("邮箱服务未返回 address")
	}
	if s.server != nil {
		lockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), registerMailboxReleaseTimeout)
		unlock, lockErr := s.server.accountRecoveryLocks.acquire(lockCtx, accountOperationKey(email, ""))
		cancel()
		if lockErr != nil {
			return false, fmt.Errorf("%s 等待邮箱状态确认失败: %w", email, lockErr)
		}
		defer unlock()
	}
	s.markRegistrationActive(email)
	defer s.markRegistrationInactive(email)
	label := strings.TrimSpace(firstNonEmpty(mailbox.Label, mailbox.ProviderRef, mailbox.Provider))
	if label != "" {
		s.appendLog(fmt.Sprintf("[任务%d] 邮箱创建完成[%s]: %s", index, label, email), "yellow")
	} else {
		s.appendLog(fmt.Sprintf("[任务%d] 邮箱创建完成: %s", index, email), "yellow")
	}
	_, banned, existingClaim := s.registerClaimCheckpoint(email)
	if held, err := s.registrationMailboxInUse(email); err != nil {
		if !existingClaim {
			if saveErr := s.rememberRegisterClaim(mailbox, ""); saveErr != nil {
				err = errors.Join(err, fmt.Errorf("保存邮箱领取记录失败: %w", saveErr))
			}
		}
		return false, fmt.Errorf("%s 检查号池账号失败: %w", email, err)
	} else if held {
		return false, registerMailboxAlreadyRegisteredError{message: fmt.Sprintf("%s 已在号池，跳过注册", email)}
	}
	fail := func(err error) (bool, error) {
		reason := fmt.Errorf("%s: %w", email, err)
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), registerMailboxReleaseTimeout)
		defer cancel()
		if cleanupErr := s.discardUnregisteredMailbox(cleanupCtx, cfg, mailbox, provider, banned || accountErrorReason(err) == reasonDeactivated); cleanupErr != nil {
			s.appendLog(fmt.Sprintf("[任务%d] 邮箱清理失败[%s]: %s", index, email, cleanupErr), "red")
		}
		if isRegisterContextCanceled(err) {
			return false, err
		}
		return false, reason
	}
	if existingClaim {
		return fail(errors.New("此前注册未取得令牌，清理旧记录并释放邮箱"))
	}
	password := cfg.FixedPassword
	if strings.TrimSpace(password) == "" {
		password = randomPassword()
	}
	if err := s.rememberRegisterClaim(mailbox, password); err != nil {
		return fail(fmt.Errorf("保存邮箱领取记录失败: %w", err))
	}
	deviceID := uuid4()
	s.appendLog(fmt.Sprintf("[任务%d] 开始授权注册页", index), "yellow")
	codeVerifier, err := provider.Session().platformAuthorizeForRegistration(ctx, deviceID, email)
	if err != nil {
		return fail(err)
	}
	landing := ""
	if rs, ok := provider.Session().(*registerSession); ok {
		landing = strings.TrimSpace(rs.lastAuthorizeLanding)
	}
	if landing != "" {
		s.appendLog(fmt.Sprintf("[任务%d] 授权注册页完成[%s]", index, landing), "yellow")
	} else {
		s.appendLog(fmt.Sprintf("[任务%d] 授权注册页完成", index), "yellow")
	}
	if rs, ok := provider.Session().(*registerSession); ok {
		s.appendLog(fmt.Sprintf("[任务%d] 授权注册页调试[%s]", index, rs.lastAuthorizeDebug.String()), "yellow")
	}
	s.appendLog(fmt.Sprintf("[任务%d] 开始提交注册密码", index), "yellow")
	if err := provider.Session().registerUser(ctx, deviceID, email, password); err != nil {
		return fail(err)
	}
	if err := s.savePendingPassword(email, password, "注册接口已接受"); err != nil {
		s.appendLog(fmt.Sprintf("[任务%d] 注册密码已提交，但更新待处理状态失败: %s", index, err.Error()), "red")
	}
	s.appendLog(fmt.Sprintf("[任务%d] 提交注册密码完成", index), "yellow")
	s.appendLog(fmt.Sprintf("[任务%d] 开始发送验证码", index), "yellow")
	if err := provider.Session().sendOTP(ctx, deviceID); err != nil {
		return fail(err)
	}
	s.appendLog(fmt.Sprintf("[任务%d] 发送验证码完成", index), "yellow")
	validated := false
	aboutYouURL := ""
	triedCodes := map[string]bool{}
	for attempt := 1; attempt <= 3; attempt++ {
		s.appendLog(fmt.Sprintf("[任务%d] 开始等待注册验证码", index), "yellow")
		code, err := provider.WaitForCode(ctx, mailbox)
		if err != nil {
			return fail(err)
		}
		if strings.TrimSpace(code) == "" {
			return fail(errors.New("等待注册验证码超时"))
		}
		code = strings.TrimSpace(code)
		if triedCodes[code] {
			if attempt < 3 {
				s.appendLog(fmt.Sprintf("[任务%d] 收到重复验证码，继续等待下一封验证码", index), "yellow")
				time.Sleep(time.Duration(maxInt(cfg.Mail.WaitInterval, 2)) * time.Second)
				continue
			}
			return fail(errors.New("重复收到相同验证码"))
		}
		triedCodes[code] = true
		codeRecipient := ""
		if mailbox.Extra != nil {
			codeRecipient = strings.TrimSpace(strAny(mailbox.Extra["imap_message_recipient"], ""))
		}
		if codeRecipient != "" {
			s.appendLog(fmt.Sprintf("[任务%d] 收到注册验证码 for %s matched %s", index, email, codeRecipient), "yellow")
		} else {
			s.appendLog(fmt.Sprintf("[任务%d] 收到注册验证码 for %s", index, email), "yellow")
		}
		s.appendLog(fmt.Sprintf("[任务%d] 开始校验验证码", index), "yellow")
		nextURL, err := provider.Session().validateOTP(ctx, deviceID, code)
		if err != nil {
			if isWrongEmailOTPCode(err) && attempt < 3 {
				s.appendLog(fmt.Sprintf("[任务%d] 验证码错误，继续等待下一封验证码", index), "yellow")
				continue
			}
			return fail(err)
		}
		if strings.TrimSpace(nextURL) != "" {
			aboutYouURL = strings.TrimSpace(nextURL)
			s.appendLog(fmt.Sprintf("[任务%d] 验证码校验返回下一步[%s]", index, truncateText(nextURL, 160)), "yellow")
		}
		validated = true
		break
	}
	if !validated {
		return fail(errors.New("验证码校验失败"))
	}
	s.appendLog(fmt.Sprintf("[任务%d] 验证码校验完成", index), "yellow")
	if rs, ok := provider.Session().(*registerSession); ok {
		s.appendLog(fmt.Sprintf("[任务%d] 验证码校验调试[%s]", index, rs.lastValidateOTPDebug.String()), "yellow")
	}
	s.appendLog(fmt.Sprintf("[任务%d] 开始进入账号资料页", index), "yellow")
	if err := provider.Session().visitAuthPage(ctx, aboutYouURL, registerAuthBase+"/email-verification"); err != nil {
		return fail(err)
	}
	s.appendLog(fmt.Sprintf("[任务%d] 进入账号资料页完成", index), "yellow")
	s.appendLog(fmt.Sprintf("[任务%d] 开始创建账号资料", index), "yellow")
	if rs, ok := provider.Session().(*registerSession); ok {
		rs.lastCreateDebug = registerFlowDebug{
			Referer:             registerAuthBase + "/about-you",
			Flow:                "oauth_create_account",
			SOTokenPresent:      strings.TrimSpace(rs.sentinelSOToken) != "",
			AccessFlowIDPresent: strings.TrimSpace(rs.accessFlowID) != "",
		}
		s.appendLog(fmt.Sprintf("[任务%d] 创建账号资料调试[%s]", index, rs.lastCreateDebug.String()), "yellow")
	}
	continueURL, err := provider.Session().createAccount(ctx, deviceID, registerProfileConfig{
		Name:      cfg.ProfileName,
		Birthdate: cfg.ProfileBirthdate,
	})
	if err != nil {
		if rs, ok := provider.Session().(*registerSession); ok {
			s.appendLog(fmt.Sprintf("[任务%d] 创建账号资料失败调试[%s]", index, rs.lastCreateDebug.String()), "red")
		}
		return fail(err)
	}
	s.appendLog(fmt.Sprintf("[任务%d] 创建账号资料完成", index), "yellow")
	if rs, ok := provider.Session().(*registerSession); ok {
		s.appendLog(fmt.Sprintf("[任务%d] 创建账号资料完成调试[%s]", index, rs.lastCreateDebug.String()), "yellow")
	}
	oauthCode := parseContinueCode(continueURL)
	s.appendLog(fmt.Sprintf("[任务%d] 开始换 token", index), "yellow")
	tokens, err := provider.Session().exchangeTokens(ctx, codeVerifier, oauthCode)
	if err != nil {
		return fail(err)
	}
	s.appendLog(fmt.Sprintf("[任务%d] token 换取完成", index), "yellow")
	accessToken := strings.TrimSpace(strAny(tokens["access_token"], ""))
	if accessToken == "" {
		return fail(errors.New("token换取失败"))
	}
	if session, ok := provider.Session().(*registerSession); ok {
		// The password-registration endpoint accepted this password earlier.
		session.passwordConfirmed = true
	}
	if err := s.completeRecoveredRegisterAccount(ctx, provider, mailbox, password, tokens, index); err != nil {
		return fail(err)
	}
	return true, nil
}

func isRegisterContextCanceled(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func randomPassword() string {
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789!@#$%"
	b := make([]byte, 16)
	for i := range b {
		b[i] = chars[rand.Intn(len(chars))]
	}
	return string(b)
}

func randomToken(n int) string {
	src := strings.ReplaceAll(uuid4()+uuid4(), "-", "")
	if n >= len(src) {
		return src
	}
	return src[:n]
}
