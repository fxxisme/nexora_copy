package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestRepairRechecksHeldImportBeforeReportingSuccess(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			email := "held@example.com"
			s := importSafetyServer(t, backend, "different@example.com")
			if err := s.store.SaveAccounts([]Account{{
				Email: &email, AccessToken: "fixture", Status: "abnormal", ImportPendingStatus: "abnormal",
				LastRefreshError: "授权失效", LastError: "授权失效", RefreshFailures: 1,
			}}); err != nil {
				t.Fatal(err)
			}
			row, ok, err := s.store.AccountByEmail(email)
			if err != nil || !ok {
				t.Fatal("missing imported row", err)
			}
			target := accountRepairTarget{account: row, email: email}
			if err := s.finishAccountRepair(t.Context(), &target); err == nil || !strings.Contains(err.Error(), errImportIdentity.Error()) {
				t.Fatalf("mismatched identity reported success: %v", err)
			}
			current, ok, err := s.store.AccountByID(row.ID)
			if err != nil || !ok || current.Status != "abnormal" || current.ImportPendingStatus == "" {
				t.Fatal("identity mismatch released the hold", err)
			}
			mockImportIdentity(s, email)
			if err := s.finishAccountRepair(t.Context(), &target); err != nil {
				t.Fatal(err)
			}
			current, ok, err = s.store.AccountByID(row.ID)
			if err != nil || !ok || current.Status != "active" || current.ImportPendingStatus != "" || current.LastRefreshError != "" ||
				current.LastError != "" || current.RefreshFailures != 0 || current.Quota != 8 || current.QuotaConfirmedAt == "" {
				t.Fatal("repair did not persist verified account state", err)
			}
			for status, want := range map[string]int{"abnormal": 0, "active": 1, "all": 1} {
				page, err := s.store.accountPage(t.Context(), accountPageQuery{Status: status, Compact: true})
				if err != nil || page["total"] != want {
					t.Fatalf("status %s: total=%v err=%v", status, page["total"], err)
				}
				stats := page["summary"].(map[string]int)
				if stats["active"] != 1 || stats["abnormal"] != 0 || stats["quota"] != 8 {
					t.Fatalf("stale pool summary: %v", stats)
				}
			}
		})
	}
}

func TestRepairResultRejectsUnresolvedOrReplacedRow(t *testing.T) {
	email := "replaced@example.com"
	s := importSafetyServer(t, "sqlite", email)
	if err := s.store.SaveAccounts([]Account{{Email: &email, AccessToken: "original", Status: "abnormal"}}); err != nil {
		t.Fatal(err)
	}
	row, ok, err := s.store.AccountByEmail(email)
	if err != nil || !ok {
		t.Fatal("missing original row", err)
	}
	target := accountRepairTarget{account: row, email: email}
	for _, status := range []AccountStatus{AccountAbnormal, AccountBanned, AccountDisabled} {
		if err := s.store.UpdateAccountByID(row.ID, func(rows []Account) []Account {
			rows[0].Status = status
			return rows
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.finishAccountRepair(t.Context(), &target); err == nil || !strings.Contains(err.Error(), string(status)) {
			t.Fatalf("unexpected result for %s: %v", status, err)
		}
	}
	if err := s.store.UpdateAccountByID(row.ID, func([]Account) []Account { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.store.SaveAccounts([]Account{{Email: &email, AccessToken: "replacement", Status: "active"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.finishAccountRepair(t.Context(), &target); err == nil {
		t.Fatal("same-email replacement counted as the original repair")
	}
}

func TestAccountRepairProgressShowsStageWhileWorkerWaits(t *testing.T) {
	logs := make(chan string, 20)
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- runAccountRepairWithProgress(context.Background(), 5*time.Millisecond, func(message string) {
			logs <- message
		}, func(ctx context.Context) error {
			reportAccountRepairProgress(ctx, "等待邮箱验证码")
			<-release
			return nil
		})
	}()
	for _, want := range []string{"开始修复", "等待邮箱验证码", "等待邮箱验证码（修复已用时"} {
		select {
		case message := <-logs:
			if !strings.HasPrefix(message, want) {
				t.Errorf("progress=%q, want prefix %q", message, want)
			}
		case <-time.After(time.Second):
			t.Error("waiting repair has no visible progress")
		}
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("progress reporter did not stop with worker")
	}
}

func TestRepairTargetsRotateProxyPoolOncePerTask(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	group, err := s.store.SaveProxyGroup(proxyGroupInput{Name: "repair", Strategy: "round_robin", Nodes: []proxyNodeInput{
		{Name: "a", URL: "http://127.0.0.1:18001"}, {Name: "b", URL: "http://127.0.0.1:18002"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	s.register.cfg.Proxy = "group:" + group.ID
	email, password := "repair@example.com", "test-password"
	account := Account{AccessToken: "token", Email: &email, Password: &password, Status: "abnormal", Proxy: "direct"}
	if err := s.store.SaveAccounts([]Account{account}); err != nil {
		t.Fatal(err)
	}
	var proxies, stages []string
	s.accountLoginSessionFactory = func(proxy string, _ int) (*registerSession, error) {
		proxies = append(proxies, proxy)
		return nil, errors.New("stop before real authorization")
	}
	ctx := context.WithValue(context.Background(), accountRepairProgressKey{}, func(stage string) { stages = append(stages, stage) })
	for i := 0; i < 3; i++ {
		if err := s.repairAccountTarget(ctx, &accountRepairTarget{account: account, email: email}, i+1); err == nil {
			t.Fatal("expected mocked authorization failure")
		}
	}
	if len(proxies) != 3 || proxies[0] != group.Nodes[0].URL || proxies[1] != group.Nodes[1].URL || proxies[2] != group.Nodes[0].URL {
		t.Fatalf("incorrect repair rotation: %v", proxies)
	}
	if len(stages) != 3 || !strings.Contains(stages[0], group.Nodes[0].ID) || !strings.Contains(stages[1], group.Nodes[1].ID) {
		t.Fatalf("missing node diagnostics: %v", stages)
	}
	// Ordinary login retains its account proxy policy.
	_, _ = s.reLoginAccountWithPassword(context.Background(), account)
	if proxies[3] != "" || s.store.LoadAccounts()[0].Proxy != "direct" {
		t.Fatal("repair proxy leaked into normal login or persisted account settings")
	}
	// An invalid configured pool must fail before starting authorization.
	s.register.cfg.Proxy = "group:missing"
	if err := s.repairAccountTarget(ctx, &accountRepairTarget{account: account}, 4); err == nil || len(proxies) != 4 {
		t.Fatal("repair silently fell back from an unavailable configured proxy pool")
	}
}

func TestRepairTargetRetriesTransientProxyFailure(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	group, err := s.store.SaveProxyGroup(proxyGroupInput{Name: "repair-failover", Strategy: "round_robin", Nodes: []proxyNodeInput{
		{Name: "first", URL: "http://127.0.0.1:18101"}, {Name: "second", URL: "http://127.0.0.1:18102"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	s.register.cfg.Proxy = "group:" + group.ID
	email, password := "failover@example.com", "saved-password"
	account := Account{AccessToken: "failover-token", Email: &email, Password: &password, Status: "abnormal"}
	if err := s.store.SaveAccounts([]Account{account}); err != nil {
		t.Fatal(err)
	}
	var proxies []string
	s.accountLoginSessionFactory = func(proxy string, _ int) (*registerSession, error) {
		proxies = append(proxies, proxy)
		if len(proxies) == 1 {
			return nil, fmt.Errorf("dial chatgpt: %w", syscall.ECONNRESET)
		}
		return nil, errors.New("second node unavailable")
	}
	err = s.repairAccountTarget(context.Background(), &accountRepairTarget{account: account, email: email}, 1)
	if err == nil || len(proxies) != 2 || proxies[0] != group.Nodes[0].URL || proxies[1] != group.Nodes[1].URL {
		t.Fatalf("transient repair failure did not rotate once: err=%v proxies=%v", err, proxies)
	}
}

func TestMailboxPollingCancellationRetainsDiagnostics(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	_, err := waitForRegisterCode(ctx, &registerMailbox{Address: "test@example.com"}, 180, 2, func() ([]map[string]any, error) {
		cancel()
		return nil, errors.New("mail provider unavailable")
	})
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "最近轮询邮件0封") || !strings.Contains(err.Error(), "mail provider unavailable") {
		t.Fatalf("polling diagnostics lost: %v", err)
	}
}

func TestStopAbnormalRepairKeepsRunningWorkersAlive(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.register.cancel = cancel
	s.register.cfg.Enabled = true
	s.register.cfg.Stats.JobKind = "repair_abnormal"
	result := s.register.stop()
	if result.Enabled || ctx.Err() != nil {
		t.Fatal("stop must disable submission without canceling running workers")
	}
}

func TestStoppedRepairFinishesActiveMFAAndLeavesQueueUntouched(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	s.register.cfg.Threads = 5
	s.register.cfg.Enabled = true
	s.register.cfg.Stats = RegisterStats{JobID: "cancel-repair", JobKind: "repair_abnormal", Threads: 5}
	secret := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	accounts := []Account{}
	for i := 0; i < 8; i++ {
		email := fmt.Sprintf("cancel%d@icloud.com", i)
		accounts = append(accounts, Account{AccessToken: fmt.Sprintf("cancel-token%d", i), Email: &email, Status: "abnormal", MFAStatus: "pending", MFASecret: &secret})
	}
	if err := s.store.SaveAccounts(accounts); err != nil {
		t.Fatal(err)
	}
	for _, account := range accounts {
		if err := s.store.saveRegisterMFAEnrollment(registerMFAEnrollmentCheckpoint{
			Email: ptrString(account.Email), Secret: secret, SessionID: "session", TokenHash: registerMFATokenHash(account.AccessToken),
		}); err != nil {
			t.Fatal(err)
		}
	}
	entered := make(chan struct{}, 8)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	s.register.mfaSessionFactory = func(string) (*registerSession, error) {
		return &registerSession{client: &http.Client{Transport: mfaRoundTripper(func(req *http.Request) (*http.Response, error) {
			body := `{"success":true}`
			if strings.HasSuffix(req.URL.Path, "/enroll") {
				t.Error("pending MFA must resume activation instead of reenrolling")
			}
			if strings.HasSuffix(req.URL.Path, "/activate_enrollment") {
				entered <- struct{}{}
				select {
				case <-release:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		})}}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.register.cancel = cancel
	done := make(chan struct{})
	go func() { defer close(done); s.register.runRepairAbnormalJob(ctx) }()
	for i := 0; i < 5; i++ {
		select {
		case <-entered:
		// Resumed activation may wait up to five seconds for a fresh TOTP.
		case <-time.After(8 * time.Second):
			cancel()
			<-done
			t.Fatal("repair workers did not enter activation")
		}
	}
	s.register.stop()
	if ctx.Err() != nil || s.register.snapshot().Stats.Running != 5 {
		t.Fatal("stop canceled active repair requests")
	}
	// Clicking repair again while draining must not cancel/restart the batch.
	if result := s.register.repairAbnormal(); result.Stats.JobID != "cancel-repair" || result.Enabled || ctx.Err() != nil {
		t.Fatal("repair restarted before active workers drained")
	}
	unblock()
	// MFA can wait up to five seconds for a fresh TOTP window.
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("repair did not finish active accounts")
	}
	cfg := s.register.snapshot()
	if cfg.Stats.Fail != 0 || cfg.Stats.Success != 0 || cfg.Stats.Partial != 5 || cfg.Stats.Done != 5 || cfg.Stats.Running != 0 || len(cfg.Failures) != 0 {
		t.Fatalf("active tasks did not finish normally: %+v", cfg.Stats)
	}
	for _, log := range cfg.Logs {
		if strings.Contains(log.Text, "修复失败") {
			t.Fatalf("cancellation logged as failure: %s", log.Text)
		}
	}
	last := cfg.Logs[len(cfg.Logs)-1].Text
	if !strings.Contains(last, "成功0，部分修复5，失败0，未处理3") {
		t.Fatalf("incorrect stop summary: %s", last)
	}
	for i, account := range s.store.LoadAccounts() {
		if i < 5 {
			if account.MFAStatus != "enabled" || account.Status != "active" {
				t.Fatal("active account did not finish MFA")
			}
		} else if account.MFAStatus != "pending" || ptrString(account.MFASecret) != secret || account.Status != "abnormal" {
			t.Fatalf("queued account was processed after stop: %s", ptrString(account.Email))
		}
	}
}

func TestAccountRepairTargetsDeduplicateEmailAcrossPoolAndPending(t *testing.T) {
	first, second := " amicus.medias-9q@icloud.com ", "AMICUS.MEDIAS-9Q@icloud.com"
	accounts := []Account{{AccessToken: "first", Email: &first, Status: "abnormal"}, {AccessToken: "second", Email: &second, Status: "abnormal"}, {AccessToken: "normal", Status: "active"}, {AccessToken: "no-email", Status: "abnormal"}}
	targets := accountRepairTargets(accounts, []string{second, "other@icloud.com", " OTHER@icloud.com ", ""})
	if len(targets) != 3 || targets[0].account.AccessToken != "first" || targets[1].pending || !targets[2].pending {
		t.Fatalf("duplicate repair targets: %+v", targets)
	}
}

func TestAccountRepairWorkersUseConfiguredThreadsAndAccurateCounts(t *testing.T) {
	targets := []accountRepairTarget{}
	for i := 0; i < 13; i++ {
		targets = append(targets, accountRepairTarget{email: fmt.Sprintf("%d@icloud.com", i)})
	}
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	entered := make(chan int, len(targets))
	done := make(chan struct{})
	running, peak, success, failed := 0, 0, 0, 0
	go func() {
		defer close(done)
		runAccountRepairTargets(context.Background(), targets, 5, time.Minute, func(ctx context.Context, _ *accountRepairTarget, index int) error {
			entered <- index
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
			if index == 3 {
				return errors.New("test failure")
			}
			return nil
		}, func() {
			running++
			if running > peak {
				peak = running
			}
		}, func(_ accountRepairTarget, _ int, err error) {
			running--
			if err == nil {
				success++
			} else {
				failed++
			}
		})
	}()
	for i := 0; i < 5; i++ {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("configured five workers did not run concurrently")
		}
	}
	select {
	case <-entered:
		t.Fatal("worker limit exceeded before a worker finished")
	default:
	}
	unblock()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker batch did not finish")
	}
	if running != 0 || peak != 5 || success != 12 || failed != 1 {
		t.Fatalf("running=%d peak=%d success=%d failed=%d", running, peak, success, failed)
	}
}

func TestAccountRepairCancellationStopsQueuedTasks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{}, 8)
	done := make(chan struct{})
	var calls atomic.Int32
	targets := make([]accountRepairTarget, 8)
	go func() {
		defer close(done)
		runAccountRepairTargets(ctx, targets, 2, time.Minute, func(ctx context.Context, _ *accountRepairTarget, _ int) error {
			calls.Add(1)
			entered <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		}, nil, nil)
	}()
	for i := 0; i < 2; i++ {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("workers did not start")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancelled workers did not drain")
	}
	if calls.Load() != 2 {
		t.Fatalf("queued tasks started after cancellation: %d", calls.Load())
	}
}

func TestAccountOperationLocksAllowDifferentEmailsAndCancelSameEmailWait(t *testing.T) {
	var locks accountOperationLocks
	release, err := locks.acquire(context.Background(), accountOperationKey(" user@icloud.com ", "first"))
	if err != nil {
		t.Fatal(err)
	}
	other, err := locks.acquire(context.Background(), accountOperationKey("other@icloud.com", "second"))
	if err != nil {
		t.Fatal(err)
	}
	other()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := locks.acquire(ctx, accountOperationKey("USER@icloud.com", "rotated")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("same mailbox was not protected: %v", err)
	}
	release()
	locks.mu.Lock()
	defer locks.mu.Unlock()
	if len(locks.entries) != 0 {
		t.Fatalf("operation locks not released: %d", len(locks.entries))
	}
}

func TestPendingRepairsRunLoginAndMFAConcurrently(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	s.register.cfg.Mail = RegisterMailConfig{RequestTimeout: 2, Providers: []map[string]any{{"type": "icloud_api", "enable": true, "api_base": "http://127.0.0.1:1", "api_key": "test-key"}}}
	const count = 5
	cancels := map[string]context.CancelFunc{}
	contexts := map[string]context.Context{}
	for i := 0; i < count; i++ {
		email := fmt.Sprintf("partial%d@icloud.com", i)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cancels[email] = cancel
		contexts[email] = ctx
		if err := s.register.savePendingPassword(email, "saved-password", "注册接口已接受"); err != nil {
			t.Fatal(err)
		}
	}
	entered := make(chan string, count)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	s.register.recoverySessionFactory = func(string) (*registerSession, error) {
		jar, _ := cookiejar.New(nil)
		email := ""
		return &registerSession{client: &http.Client{Jar: jar, Transport: mfaRoundTripper(func(req *http.Request) (*http.Response, error) {
			status, body := 200, `{}`
			headers := make(http.Header)
			switch req.URL.Path {
			case "/api/accounts/authorize":
				email = req.URL.Query().Get("login_hint")
				status = 302
				headers.Set("Location", registerAuthBase+"/log-in/password")
			case "/log-in/password":
				body = "<html></html>"
			case "/backend-api/sentinel/req":
				body = `{"token":"sentinel"}`
			case "/api/accounts/password/verify":
				body = `{"continue_url":"https://platform.openai.com/auth/callback?code=code"}`
			case "/api/accounts/oauth/token":
				body = fmt.Sprintf(`{"access_token":%q}`, "token-"+email)
			case "/backend-api/accounts/mfa/enroll":
				entered <- email
				<-release
				body = `{"secret":"GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ","session_id":"session"}`
			case "/backend-api/accounts/mfa/user/activate_enrollment":
				body = `{"success":true}`
				cancels[email]()
			default:
				t.Errorf("unexpected request: %s", req.URL.Path)
				status = 400
			}
			return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		})}}, nil
	}
	results := make(chan error, count)
	for email, ctx := range contexts {
		go func() { results <- s.repairPendingRegistration(ctx, email) }()
	}
	for i := 0; i < count; i++ {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			unblock()
			for j := 0; j < count; j++ {
				<-results
			}
			t.Fatal("different accounts were serialized during login or MFA")
		}
	}
	unblock()
	for i := 0; i < count; i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	accounts := s.store.LoadAccounts()
	if len(accounts) != count || len(s.pendingRegisterAccounts()) != 0 {
		t.Fatalf("completed repairs lost: accounts=%d pending=%d", len(accounts), len(s.pendingRegisterAccounts()))
	}
	for _, account := range accounts {
		if account.Status != "active" || account.MFAStatus != "enabled" {
			t.Fatalf("incomplete repair: %+v", account)
		}
	}
	// A stale duplicate candidate must not attempt to log in again or fail after
	// the first task has already completed and cleared its pending record.
	s.register.recoverySessionFactory = func(string) (*registerSession, error) {
		t.Fatal("duplicate repair opened a new session")
		return nil, nil
	}
	if err := s.repairPendingRegistration(context.Background(), "partial0@icloud.com"); err != nil {
		t.Fatalf("completed account was reported failed: %v", err)
	}
}

func TestRegisterRepairJobReportsFiveActiveWorkers(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	s.register.cfg.Threads = 5
	s.register.cfg.Enabled = true
	s.register.cfg.Stats = RegisterStats{JobID: "repair-job", JobKind: "repair_abnormal", Threads: 5}
	accounts := []Account{}
	for i := 0; i < 8; i++ {
		email := fmt.Sprintf("account%d@icloud.com", i)
		accounts = append(accounts, Account{AccessToken: fmt.Sprintf("token%d", i), Email: &email, Status: "abnormal", MFAStatus: "pending"})
	}
	if err := s.store.SaveAccounts(accounts); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{}, 8)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	s.register.mfaSessionFactory = func(string) (*registerSession, error) {
		return &registerSession{client: &http.Client{Transport: mfaRoundTripper(func(req *http.Request) (*http.Response, error) {
			body := `{"success":true}`
			if strings.HasSuffix(req.URL.Path, "/enroll") {
				entered <- struct{}{}
				<-release
				body = `{"secret":"GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ","session_id":"session"}`
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		})}}, nil
	}
	done := make(chan struct{})
	go func() { defer close(done); s.register.runRepairAbnormalJob(context.Background()) }()
	for i := 0; i < 5; i++ {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			unblock()
			<-done
			t.Fatal("repair job did not use configured workers")
		}
	}
	stats := s.register.snapshot().Stats
	if stats.Running != 5 || stats.Threads != 5 || stats.Done != 0 {
		unblock()
		<-done
		t.Fatalf("incorrect live worker count: %+v", stats)
	}
	unblock()
	<-done
	stats = s.register.snapshot().Stats
	if stats.Running != 0 || stats.Success != 0 || stats.Partial != 8 || stats.Fail != 0 || stats.Done != 8 || stats.FinishedAt == "" {
		t.Fatalf("incorrect final repair counts: %+v", stats)
	}
}

func TestRepairBudgetAllowsSeparateOTPStages(t *testing.T) {
	mail := RegisterMailConfig{WaitTimeout: 180, Providers: []map[string]any{{"type": "icloud_api", "wait_timeout": 240}}}
	finished := false
	runAccountRepairTargets(context.Background(), []accountRepairTarget{{pending: true}}, 1, accountRepairTimeout(mail), func(ctx context.Context, _ *accountRepairTarget, _ int) error {
		deadline, ok := ctx.Deadline()
		// A Platform continuation, a Web fallback and password setup may each
		// wait for a new code. The task budget must leave time for all three.
		if !ok || time.Until(deadline) < 3*240*time.Second+2*time.Minute {
			t.Error("whole-account deadline truncates independent OTP stages")
		}
		return nil
	}, nil, func(_ accountRepairTarget, _ int, err error) {
		finished = err == nil
	})
	if !finished {
		t.Fatal("repair did not finish")
	}
}
