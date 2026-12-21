package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

type accountRepairProgressKey struct{}

type accountRepairProxyKey struct{}
type accountRepairProxy struct {
	route proxyRoute
	ref   string
}

// The override belongs to one repair task and never changes the stored account
// assignment or global proxy. Login, token refresh and MFA share this route.
func (s *Server) accountLoginProxyRoute(ctx context.Context, account Account) (proxyRoute, error) {
	if selected, ok := ctx.Value(accountRepairProxyKey{}).(accountRepairProxy); ok {
		return selected.route.current(), nil
	}
	return s.selectedProxyRouteForAccount(account)
}

func (s *Server) newAccountLoginClient(ctx context.Context, account Account) (*UpstreamClient, error) {
	if s.accountLoginClientFactory != nil {
		return s.accountLoginClientFactory(ctx, account)
	}
	route, err := s.accountLoginProxyRoute(ctx, account)
	if err != nil {
		return nil, err
	}
	return s.newUpstreamClientForRoute(account, route)
}

func (s *registerService) accountRepairProxyRoute(ctx context.Context) (proxyRoute, error) {
	if selected, ok := ctx.Value(accountRepairProxyKey{}).(accountRepairProxy); ok {
		return selected.route.current(), nil
	}
	return s.resolveRegisterTaskProxy(ctx, s.snapshot())
}

func reportAccountRepairProgress(ctx context.Context, stage string) {
	if report, ok := ctx.Value(accountRepairProgressKey{}).(func(string)); ok {
		report(stage)
	}
}

// Keep long authorization and mailbox requests visible without logging credentials.
func runAccountRepairWithProgress(ctx context.Context, interval time.Duration, log func(string), run func(context.Context) error) error {
	var mu sync.Mutex
	stage := "开始修复"
	started := time.Now()
	report := func(next string) {
		mu.Lock()
		defer mu.Unlock()
		stage = next
		log(stage)
	}
	report(stage)
	ctx = context.WithValue(ctx, accountRepairProgressKey{}, report)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				mu.Lock()
				log(fmt.Sprintf("%s（修复已用时 %d 秒）", stage, int(time.Since(started).Seconds())))
				mu.Unlock()
			}
		}
	}()
	defer func() { close(stop); <-done }()
	return run(ctx)
}

type accountOperationLocks struct {
	mu      sync.Mutex
	entries map[string]*accountOperationLock
}
type accountOperationLock struct {
	slot  chan struct{}
	users int
}

func accountOperationKey(email, token string) string {
	if email = strings.ToLower(strings.TrimSpace(email)); email != "" {
		return "email:" + email
	}
	return "token:" + token
}

func (l *accountOperationLocks) acquire(ctx context.Context, key string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.mu.Lock()
	if l.entries == nil {
		l.entries = map[string]*accountOperationLock{}
	}
	entry := l.entries[key]
	if entry == nil {
		entry = &accountOperationLock{slot: make(chan struct{}, 1)}
		l.entries[key] = entry
	}
	entry.users++
	l.mu.Unlock()
	drop := func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		entry.users--
		if entry.users == 0 {
			delete(l.entries, key)
		}
	}
	select {
	case entry.slot <- struct{}{}:
		return func() { <-entry.slot; drop() }, nil
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	}
}

type accountRepairTarget struct {
	account Account
	email   string
	pending bool
	// The worker writes the final outcome on its private job copy. The
	// coordinator receives it with the result, without reloading credentials.
	rtStatus repairRTStatus
}

type repairRTStatus string

const (
	repairRTMissing   repairRTStatus = rtIssueMissing
	repairRTInvalid   repairRTStatus = rtIssueInvalid
	repairRTRetry     repairRTStatus = rtIssueRetry
	repairRTUpdated   repairRTStatus = "updated"
	repairRTRefreshed repairRTStatus = "refreshed"
	repairRTSaved     repairRTStatus = "saved"
)

func repairTokenStatus(before, current Account) repairRTStatus {
	rt := strings.TrimSpace(ptrString(current.RefreshToken))
	switch {
	case rt == "":
		return repairRTMissing
	case current.RefreshTokenIssue == rtIssueInvalid:
		return repairRTInvalid
	case current.RefreshTokenIssue == rtIssueRetry:
		return repairRTRetry
	case rt != strings.TrimSpace(ptrString(before.RefreshToken)):
		return repairRTUpdated
	case current.LastOAuthRefreshAt != "" && current.LastOAuthRefreshAt != before.LastOAuthRefreshAt:
		return repairRTRefreshed
	default:
		return repairRTSaved
	}
}

func (r repairRTStatus) partial() bool {
	return r == repairRTMissing || r == repairRTInvalid || r == repairRTRetry
}

func (r repairRTStatus) message() string {
	switch r {
	case repairRTMissing:
		return "自动授权未获取 RT，需本人重新授权"
	case repairRTInvalid:
		return "RT 已失效，需本人重新授权"
	case repairRTRetry:
		return "RT 刷新未确认，保留原记录等待复查"
	case repairRTUpdated:
		return "已保存新 RT"
	case repairRTRefreshed:
		return "原 RT 刷新成功"
	default:
		return "沿用已保存的 RT，本次未验证"
	}
}

func (a Account) needsCredentialCompletion() bool {
	return a.Status == AccountActive && a.RegistrationCompleted && !registerCredentialsComplete(a)
}

func accountNeedsRefreshTokenRepair(a Account) bool {
	return strings.TrimSpace(ptrString(a.RefreshToken)) == "" ||
		a.RefreshTokenIssue == rtIssueMissing ||
		a.RefreshTokenIssue == rtIssueInvalid
}

func needsAccountRepair(a Account) bool {
	if a.AccessToken == "" || a.StatusReason == reasonIdentity {
		return false
	}
	if a.Status == AccountAbnormal || a.needsCredentialCompletion() {
		return true
	}
	return a.Status.available() &&
		(a.RefreshTokenIssue == rtIssueMissing || a.RefreshTokenIssue == rtIssueInvalid ||
			(a.RegistrationCompleted && accountNeedsRefreshTokenRepair(a)))
}

func (target accountRepairTarget) rtOnly() bool {
	// A missing, invalid or retry-pending RT must go through the normal
	// reauthorization flow. Keep this local-only path for future repair
	// metadata checks, but never use it to skip credential recovery.
	return !target.pending &&
		target.account.Status.available() &&
		!target.account.needsCredentialCompletion() &&
		!accountNeedsRefreshTokenRepair(target.account)
}

func (s *Server) prepareAccountRepair(ctx context.Context, targets []accountRepairTarget) error {
	for _, target := range targets {
		if !target.rtOnly() {
			return s.ensureAccountRepairMihomo(ctx)
		}
	}
	return nil
}

func accountRepairTargets(accounts []Account, pending []string) []accountRepairTarget {
	targets := []accountRepairTarget{}
	seen := map[string]bool{}
	for _, account := range accounts {
		if !needsAccountRepair(account) {
			continue
		}
		email := strings.TrimSpace(ptrString(account.Email))
		key := accountOperationKey(email, account.AccessToken)
		if seen[key] {
			continue
		}
		seen[key] = true
		targets = append(targets, accountRepairTarget{account: account, email: email})
	}
	for _, email := range pending {
		email = strings.TrimSpace(email)
		key := accountOperationKey(email, "")
		if email == "" || seen[key] {
			continue
		}
		seen[key] = true
		targets = append(targets, accountRepairTarget{email: email, pending: true})
	}
	return targets
}

func (s *Server) accountRepairThreads() int {
	if s.register == nil {
		return 1
	}
	return maxInt(s.register.snapshot().Threads, 1)
}

func (s *Server) repairAccountTarget(ctx context.Context, target *accountRepairTarget, index int) error {
	// Metadata-only repair items can finish locally. Missing, invalid or
	// retry-pending RTs never take this path: they must reauthorize first.
	a := target.account
	if target.rtOnly() {
		current, found, err := s.store.resolveAccount(a)
		if err != nil || !found || accountEmailKey(current.Email) != accountEmailKey(a.Email) || !current.Status.available() || current.needsCredentialCompletion() {
			return errors.New("账号已变更，请刷新列表")
		}
		target.rtStatus = repairTokenStatus(a, current)
		return nil
	}
	var route proxyRoute
	var err error
	ref := ""
	if s.register != nil {
		ref = strings.TrimSpace(s.register.snapshot().Proxy)
	}
	if s.register != nil && s.register.snapshot().ProxyAPI.Enabled {
		ref = "dynamic"
		route, err = s.register.resolveRegisterTaskProxy(ctx, s.register.snapshot(), index)
	} else if ref != "" {
		route, err = s.register.resolveRegisterProxy(ref)
	} else if !target.pending {
		route, err = s.selectedProxyRouteForAccountFiltered(target.account, allowRegisterProxyNode)
	}
	if err != nil {
		return fmt.Errorf("选择修复代理失败: %w", err)
	}
	defer route.release()
	attempted := map[string]bool{}
	for {
		if route.URL != "" {
			attempted[route.URL] = true
		}
		err = s.repairAccountTargetOnRoute(ctx, *target, index, route, ref)
		if err == nil {
			if route.NodeID != "" && s.store != nil {
				_ = s.store.recordProxyNodeRuntimeResult(route, true)
			}
			return s.finishAccountRepair(ctx, target)
		}
		if isAccountDeactivatedError(err) || isIdentityVerificationError(err) || ctx.Err() != nil || !isTransientRegisterNetworkError(err) || route.NodeID == "" || !strings.HasPrefix(ref, "group:") {
			return redactProxyTransportError(err, route.URL)
		}
		if s.store != nil {
			_ = s.store.recordProxyNodeRuntimeResult(route, false)
		}
		if s.register == nil {
			return redactProxyTransportError(err, route.URL)
		}
		next, nextErr := s.register.nextRegisterMFAProxy(ref, route, attempted)
		if nextErr != nil {
			return fmt.Errorf("切换修复代理节点失败: %w; 原因: %v", nextErr, redactProxyTransportError(err, route.URL))
		}
		if next.NodeID == "" {
			return fmt.Errorf("修复代理组无其他可用节点: %w", redactProxyTransportError(err, route.URL))
		}
		s.register.appendLog(fmt.Sprintf("[任务%d] %s 代理节点[%s]连接失败，切换到[%s]重试", index, target.email, route.NodeID, next.NodeID), "yellow")
		route = next
	}
}

// Saving account details alone does not verify an imported identity. Keep
// reconciliation outside the retry loop so a failed check cannot repeat login.
func (s *Server) finishAccountRepair(ctx context.Context, target *accountRepairTarget) error {
	observed := target.account
	if observed.Email == nil && target.email != "" {
		observed.Email = &target.email
	}
	load := func() (Account, error) {
		current, found, err := s.store.resolveAccount(observed)
		if err != nil {
			return Account{}, errors.New("无法确认修复后的号池状态")
		}
		if !found || (accountEmailKey(observed.Email) != "" && accountEmailKey(current.Email) != accountEmailKey(observed.Email)) {
			return Account{}, errors.New("原账号已删除或邮箱已变更，无法确认修复结果")
		}
		return current, nil
	}
	current, err := load()
	if err != nil {
		return err
	}
	reportAccountRepairProgress(ctx, "检查刷新令牌："+repairTokenStatus(target.account, current).message())
	if current.Status == AccountAbnormal && current.ImportPendingStatus != "" {
		if accountEmailKey(current.Email) == "" {
			return errImportNoEmail
		}
		observed = current
		reportAccountRepairProgress(ctx, "核验导入邮箱并更新号池")
		if err := s.refreshAccountInfo(ctx, current); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("号池核验未完成：%s", accountFailureReason(err))
		}
		current, err = load()
		if err != nil {
			return err
		}
	} else if current.Status == AccountActive && current.ImportPendingStatus == "" &&
		(current.QuotaCheckedAt == "" || current.QuotaCheckedAt == observed.QuotaCheckedAt) {
		// A full import check already fetched quota. Other repairs only restore
		// authorization, so refresh the balance before publishing completion.
		reportAccountRepairProgress(ctx, "同步修复后的图片额度")
		if err := s.runQuotaProbe(ctx, quotaProbe{id: current.ID, kind: quotaAfterRepair}); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			reportAccountRepairProgress(ctx, "额度核对未完成，等待定时巡检："+accountFailureReason(err))
		}
		current, err = load()
		if err != nil {
			return err
		}
	}
	if current.ImportPendingStatus != "" {
		return errors.New("导入邮箱尚未核验通过")
	}
	if current.Status != AccountActive && current.Status != AccountLimited {
		return fmt.Errorf("修复后号池状态为「%s」", current.Status)
	}
	// Quota or import verification can rotate the token or discover revocation.
	// A usable session with a missing RT must not trigger another login.
	target.rtStatus = repairTokenStatus(target.account, current)
	if target.rtStatus == repairRTMissing && !current.RegistrationCompleted {
		if err := s.store.recordRefreshTokenIssue(current, rtIssueMissing, ""); err != nil {
			return errors.New("记录修复后缺失的 RT 状态失败")
		}
	}
	return nil
}

func (s *Server) repairAccountTargetOnRoute(ctx context.Context, target accountRepairTarget, index int, route proxyRoute, ref string) error {
	ctx = context.WithValue(ctx, accountRepairProxyKey{}, accountRepairProxy{route: route, ref: ref})
	var err error
	if route.NodeID != "" {
		reportAccountRepairProgress(ctx, "修复代理节点["+route.NodeID+"]")
	} else if ref == "dynamic" {
		message := "修复使用本任务独占的 Sticky 住宅代理"
		if s.register != nil && s.register.snapshot().ProxyAPI.Mode == "session" {
			message = "修复使用本任务独立的住宅代理会话"
		} else if s.register != nil && s.register.snapshot().ProxyAPI.Mode == "rotating" {
			message = "修复使用账密 Rotating IP 住宅网关"
		}
		reportAccountRepairProgress(ctx, message)
	} else if route.URL != "" {
		reportAccountRepairProgress(ctx, "修复使用固定代理")
	} else {
		reportAccountRepairProgress(ctx, "修复使用直连")
	}
	if target.pending {
		err = s.repairPendingRegistration(ctx, target.email, index)
	} else {
		err = s.repairAbnormalAccount(ctx, target.account)
	}
	if err != nil {
		return err
	}
	return nil
}

func accountRepairTimeout(mail RegisterMailConfig) time.Duration {
	waitSeconds := maxInt(mail.WaitTimeout, 30)
	for _, provider := range mail.Providers {
		if !boolAny(provider["enable"], true) {
			continue
		}
		waitSeconds = maxInt(waitSeconds, intAny(provider["wait_timeout"], 0))
	}
	// Platform continuation, Web signup and password setup can each require a
	// fresh email OTP. Leave separate time for authorization, profile and MFA.
	return 6*time.Minute + 3*time.Duration(waitSeconds)*time.Second
}

// Callbacks run on the coordinator, so counts and logs reflect completed work
// consistently even when workers finish at the same time.
func runAccountRepairTargets(ctx context.Context, targets []accountRepairTarget, threads int,
	timeout time.Duration,
	run func(context.Context, *accountRepairTarget, int) error,
	started func(), finished func(accountRepairTarget, int, error), shouldSubmit ...func() bool) {
	workers := min(maxInt(threads, 1), len(targets))
	if workers == 0 {
		return
	}
	type job struct {
		target accountRepairTarget
		index  int
		err    error
	}
	jobs := make(chan job)
	results := make(chan job, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range jobs {
				itemCtx, cancel := context.WithTimeout(ctx, timeout)
				item.err = run(itemCtx, &item.target, item.index)
				cancel()
				results <- item
			}
		}()
	}
	defer func() { close(jobs); wg.Wait() }()
	next, active := 0, 0
	cancelled := ctx.Done()
	for next < len(targets) || active > 0 {
		if ctx.Err() != nil || (len(shouldSubmit) > 0 && shouldSubmit[0] != nil && !shouldSubmit[0]()) {
			next = len(targets)
		}
		var send chan job
		var item job
		if next < len(targets) && active < workers {
			send = jobs
			item = job{target: targets[next], index: next + 1}
		}
		if send == nil && active == 0 {
			break
		}
		select {
		case send <- item:
			next++
			active++
			if started != nil {
				started()
			}
		case result := <-results:
			active--
			if finished != nil {
				finished(result.target, result.index, result.err)
			}
		case <-cancelled:
			next = len(targets)
			cancelled = nil
		}
	}
}
