package app

import (
	"context"
	"errors"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultImageUploadSeconds    = 300
	defaultImagePollSeconds      = 300
	imageAccountPreflightTimeout = 10 * time.Second
	imagePlanCheckTimeout        = 3 * time.Second
)

type imagePreflightCountKey struct{}

func (s *Server) imageConcurrency() int {
	s.imageSettingsMu.RLock()
	defer s.imageSettingsMu.RUnlock()
	return imageAccountConcurrency(s.cfg.ImageAccountConcurrency)
}

func (s *Server) imageGenerationOptions() imageGenerationOptions {
	s.imageSettingsMu.RLock()
	defer s.imageSettingsMu.RUnlock()
	return normalizeImageGenerationOptions(imageGenerationOptions{
		Timeout:                     time.Duration(s.cfg.ImagePollTimeoutSecs) * time.Second,
		PollInterval:                time.Duration(s.cfg.ImagePollIntervalSecs) * time.Second,
		PollInitialWait:             time.Duration(s.cfg.ImagePollInitialWaitSecs) * time.Second,
		UploadTimeout:               time.Duration(s.cfg.ImageUploadTimeoutSecs) * time.Second,
		DisableReferenceCompression: !s.imageStorageSettings().CompressReferenceBeforeUpload,
	})
}

func (s *Server) generateImageWithPool(ctx context.Context, prompt, model, size, resolution string, refs [][]byte) ([]upstreamImageResult, error) {
	return s.generateImageWithInputLoader(ctx, prompt, model, size, resolution, func() ([][]byte, error) { return refs, nil })
}

func (s *Server) generateImageWithInputLoader(ctx context.Context, prompt, model, size, resolution string, load func() ([][]byte, error)) ([]upstreamImageResult, error) {
	return s.withImageAccount(ctx, model, resolution, func(ctx context.Context, account *Account) ([]upstreamImageResult, error, bool) {
		return s.runImageAttempt(ctx, *account, prompt, model, size, resolution, load)
	})
}

func (s *Server) withImageAccount(ctx context.Context, model, resolution string, generate func(context.Context, *Account) ([]upstreamImageResult, error, bool)) ([]upstreamImageResult, error) {
	s.imageSettingsMu.RLock()
	retries := s.cfg.ImageAccountRetries
	s.imageSettingsMu.RUnlock()
	excluded := map[string]bool{}
	// Each requested output has its own retry budget, even when sharing timing data.
	ctx = context.WithValue(ctx, imagePreflightCountKey{}, new(atomic.Int32))
	var lastErr error
	for attempt := 0; ; attempt++ {
		traceLogf(ctx, "├─ image account attempt %d model=%s resolution=%s excluded=%d", attempt+1, model, resolution, len(excluded))
		waitStarted := time.Now()
		endQueue := imageStage(ctx, "account_queue_ms")
		account, err := s.waitImageAccount(ctx, model, resolution, excluded)
		endQueue()
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, imageQueueDeadline(err, "image_account_queue_timeout", "等待可用生图账号", waitStarted)
			}
			if lastErr != nil && ctx.Err() == nil {
				return nil, lastErr
			}
			return nil, err
		}
		if attempt > 0 {
			imageTimingFrom(ctx).add("account_switches", 1)
		}
		excluded[accountImageKey(account)] = true
		items, err, retry := func() ([]upstreamImageResult, error, bool) {
			leaseID := account.imageLeaseID
			var success *Account
			var multiple bool
			defer func() {
				if err := s.store.finishImageAccount(leaseID, success); err != nil {
					// A completed generation must never be submitted again due to a local write failure.
					log.Printf("[image-pool] account_id=%d success=%t 结算生图租约失败: %v", account.ID, success != nil, err)
				} else if multiple {
					if s.enqueueQuotaProbe(quotaProbe{id: account.ID, kind: quotaAfterMultipleImages}) {
						imageTimingFrom(ctx).add("quota_rechecks_queued", 1)
					} else {
						imageTimingFrom(ctx).add("quota_rechecks_deferred", 1)
					}
				}
			}()
			leaseCtx, stop := s.store.keepImageLease(ctx, account, imageLeaseTTL)
			defer stop()
			results, err, retry := generate(leaseCtx, &account)
			if err == nil && len(results) > 0 {
				success = &account
				multiple = results[0].candidateCount > 1 || len(results) > 1
			}
			return results, err, retry
		}()
		if err == nil {
			return items, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !retry || attempt >= retries {
			return nil, err
		}
		lastErr = err
		traceLogf(ctx, "│  ├─ retry with another image account")
	}
}

func (s *Server) runImageAttempt(ctx context.Context, account Account, prompt, model, size, resolution string, load func() ([][]byte, error)) ([]upstreamImageResult, error, bool) {
	// Spooled edit inputs must not occupy heap while waiting for an account.
	refs, err := load()
	if err != nil {
		return nil, err, false
	}
	client, err := s.newUpstreamClientForAccount(account)
	if err != nil {
		return nil, err, false
	}
	return s.runImageAttemptWithClient(ctx, client, account, prompt, model, size, resolution, refs)
}

func (s *Server) runImageAttemptWithClient(ctx context.Context, client *UpstreamClient, actualAccount Account, prompt, model, size, resolution string, refs [][]byte) ([]upstreamImageResult, error, bool) {
	traceLogf(ctx, "│  ├─ selected image account %s", accountLabel(actualAccount))
	items, client, err := s.generateImageWithReservedEgressExcluding(ctx, client, actualAccount, prompt, model, size, resolution, refs, nil)
	attemptedRoutes := map[string]bool{}
	if client != nil {
		attemptedRoutes[client.proxyRoute.URL] = true
	}
	for canRetryImageProxyPreflight(ctx, client, err, model, resolution) {
		sibling, siblingErr := s.newGroupSiblingUpstreamClientForAccount(actualAccount, client.proxyRoute, attemptedRoutes)
		if siblingErr != nil {
			traceLogf(ctx, "│  ├─ image group sibling unavailable: %v", siblingErr)
			break
		}
		if sibling == nil {
			break
		}
		traceLogf(ctx, "│  ├─ retry image preflight with group sibling")
		items, client, err = s.generateImageWithReservedEgressExcluding(ctx, sibling, actualAccount, prompt, model, size, resolution, refs, attemptedRoutes)
		if client != nil {
			attemptedRoutes[client.proxyRoute.URL] = true
		}
	}
	if shouldRetryImageWithFallback(ctx, actualAccount, client, err, model, resolution) {
		fallback, fallbackErr := s.newFallbackUpstreamClientForAccount(actualAccount, client.proxyRoute)
		if fallbackErr != nil {
			traceLogf(ctx, "│  ├─ image fallback unavailable: %v", fallbackErr)
		} else if fallback != nil {
			traceLogf(ctx, "│  ├─ retry image preflight with fallback outlet")
			items, client, err = s.generateImageWithReservedEgressExcluding(ctx, fallback, actualAccount, prompt, model, size, resolution, refs, nil)
		}
	}
	if cause := context.Cause(ctx); cause != nil {
		return nil, cause, false
	}
	if err == nil && len(items) == 0 {
		err = errNoImageGenerated
	}
	if err == nil {
		return items, nil, false
	}
	traceLogf(ctx, "│  └─ image account attempt failed error=%v", err)
	var location *time.Location
	if client != nil && quotaResetClock.MatchString(err.Error()) {
		_, _, location = client.timezoneInfo()
	}
	s.markAccountFailureInZone(actualAccount, err, true, "", location)
	return nil, err, shouldRetryImageAccount(err)
}

func (s *Server) generateImageWithReservedEgress(ctx context.Context, client *UpstreamClient, account Account, prompt, model, size, resolution string, refs [][]byte) ([]upstreamImageResult, *UpstreamClient, error) {
	return s.generateImageWithReservedEgressExcluding(ctx, client, account, prompt, model, size, resolution, refs, nil)
}

func (s *Server) generateImageWithReservedEgressExcluding(ctx context.Context, client *UpstreamClient, account Account, prompt, model, size, resolution string, refs [][]byte, excluded map[string]bool) ([]upstreamImageResult, *UpstreamClient, error) {
	waitStarted := time.Now()
	endQueue := imageStage(ctx, "proxy_queue_ms")
	route, release, err := s.acquireImageProxyRouteExcluding(ctx, client.proxyRoute, excluded)
	endQueue()
	if err != nil {
		return nil, client, imageQueueDeadline(err, "image_proxy_queue_timeout", "等待可用生图代理出口", waitStarted)
	}
	defer release()
	if route != client.proxyRoute {
		client, err = s.newUpstreamClientForRoute(account, route)
		if err != nil {
			return nil, client, &proxyConnectionError{cause: redactProxyTransportError(err, route.URL)}
		}
	}
	opts := s.imageGenerationOptions()
	opts.CheckAccount = true
	items, err := client.GenerateImage(ctx, prompt, model, size, resolution, refs, opts)
	return items, client, imageDeadline(err, "image_generation_timeout", "等待上游生图结果")
}

func (c *UpstreamClient) checkImageAccount(ctx context.Context) error {
	return c.checkImageAccountReady(ctx, nil)
}

// requiredReady only permits preparation without image bytes or a prompt.
// The caller must still wait for the full result before transmitting either.
func (c *UpstreamClient) checkImageAccountReady(ctx context.Context, requiredReady chan<- struct{}) error {
	defer imageStage(ctx, "account_preflight_ms")()
	metrics := imageTimingFrom(ctx)
	if n, ok := ctx.Value(imagePreflightCountKey{}).(*atomic.Int32); ok && n.Add(1) > 1 {
		metrics.add("preflight_retries", 1)
	}
	probeCtx, cancel := context.WithTimeout(ctx, imageAccountPreflightTimeout)
	defer cancel()
	// Use the same account and reserved route for all three calls. Unlike a
	// manual refresh, each endpoint gets one request within the shared budget.
	var exhausted *Account
	checks := [...]struct {
		name     string
		optional bool
		run      func() error
	}{
		{"preflight_me_ms", false, func() error {
			_, err := c.getJSON(probeCtx, "GET", accountMePath, map[string]string{"Accept": "application/json"}, nil)
			return err
		}},
		{"preflight_init_ms", false, func() error {
			info, err := c.getQuotaSnapshot(probeCtx)
			if err == nil && !info.ImageQuotaUnknown && info.Quota == 0 {
				exhausted = &info
				cancel()
			}
			return err
		}},
		{"preflight_check_ms", true, func() error {
			planCtx, stop := context.WithTimeout(probeCtx, imagePlanCheckTimeout)
			defer stop()
			_, err := c.getJSON(planCtx, "GET", accountCheckURL, accountCheckHeaders(), nil)
			return err
		}},
	}
	var required, plan sync.WaitGroup
	var errs [len(checks)]error
	var reasons [len(checks)]AccountStatusReason
	for i, check := range checks {
		group := &required
		if check.optional {
			group = &plan
		}
		group.Go(func() {
			start := time.Now()
			errs[i] = check.run()
			metrics.add(check.name, time.Since(start).Milliseconds())
			reasons[i] = accountErrorReason(errs[i])
			switch reasons[i] {
			case reasonAuth, reasonOAuthClient, reasonIdentity, reasonDeactivated, reasonRate, reasonQuota:
				cancel()
			}
		})
	}
	required.Wait()
	if requiredReady != nil && probeCtx.Err() == nil && errs[0] == nil && errs[1] == nil {
		close(requiredReady)
	}
	finishPlanWait := imageBreakdown(ctx, "preflight_plan_tail_ms")
	plan.Wait()
	finishPlanWait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Prefer explicit decisions over secondary errors from canceled requests.
	for _, reason := range [...]AccountStatusReason{reasonDeactivated, reasonIdentity, reasonOAuthClient, reasonAuth} {
		for i, got := range reasons {
			if got == reason {
				metrics.add("account_preflight_auth_failures", 1)
				return &imagePreflightError{reason: reason, cause: errs[i]}
			}
		}
	}
	if exhausted != nil {
		return &imagePreflightError{reason: reasonQuota, exhausted: exhausted}
	}
	for i, reason := range reasons {
		if reason == reasonRate || reason == reasonQuota {
			return errs[i]
		}
	}
	if err := probeCtx.Err(); err != nil {
		metrics.add("preflight_timeouts", 1)
		return imageDeadline(err, "image_account_preflight_timeout", "生图账号预检")
	}
	for i, err := range errs {
		if err == nil {
			continue
		}
		// A plan lookup is supplementary. Keep explicit denials and throttles
		// authoritative even if the two required checks succeeded.
		if checks[i].optional && optionalPlanCheckUnavailable(err) {
			metrics.add("preflight_check_skipped", 1)
			continue
		}
		var network net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &network) && network.Timeout()) {
			metrics.add("preflight_timeouts", 1)
			return &imageTimeoutError{code: "image_account_preflight_timeout", message: "生图账号预检超时，请稍后重试", cause: err}
		}
		return err
	}
	return nil
}

func optionalPlanCheckUnavailable(err error) bool {
	var status *upstreamStatusError
	if errors.As(err, &status) {
		return status.StatusCode == 404 || status.StatusCode == 408 || status.StatusCode >= 500
	}
	return !errors.Is(err, context.Canceled)
}

func shouldRetryImageWithFallback(ctx context.Context, account Account, client *UpstreamClient, err error, model, resolution string) bool {
	return account.Proxy == "" && client != nil && !client.proxyRoute.Bound && canRetryImageProxyPreflight(ctx, client, err, model, resolution)
}

func canRetryImageProxyPreflight(ctx context.Context, client *UpstreamClient, err error, model, resolution string) bool {
	return err != nil && ctx.Err() == nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) && client != nil && client.proxyRoute.URL != "" &&
		!isCodexImageRequest(model, resolution) && !client.imageConversationStarted && isProxyConnectionFailure(err)
}

func (s *Server) generateImagesWithPool(ctx context.Context, prompt, model, size, resolution string, refs [][]byte, n int) ([]upstreamImageResult, error) {
	if n <= 1 {
		return s.generateImageWithPool(ctx, prompt, model, size, resolution, refs)
	}
	limit := s.imageConcurrency()
	if limit > n {
		limit = n
	}
	sem := make(chan struct{}, limit)
	results := make([][]upstreamImageResult, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case <-ctx.Done():
				errs[i] = imageDeadline(ctx.Err(), "image_slot_timeout", "等待批量生图任务执行")
				return
			case sem <- struct{}{}:
			}
			defer func() { <-sem }()
			items, err := s.generateImageWithPool(ctx, prompt, model, size, resolution, refs)
			if err != nil {
				errs[i] = err
				return
			}
			results[i] = items
		}()
	}
	wg.Wait()
	out := []upstreamImageResult{}
	var lastErr error
	for i := 0; i < n; i++ {
		if len(results[i]) > 0 {
			out = append(out, results[i][0])
		}
		if errs[i] != nil {
			lastErr = errs[i]
		}
	}
	if len(out) > 0 {
		return out, nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("upstream returned no image")
}

func shouldRetryImageAccount(err error) bool {
	if err == nil || errors.Is(err, errImageStoragePUT) || errors.Is(err, context.Canceled) {
		return false
	}
	var timeout *imageTimeoutError
	if errors.As(err, &timeout) {
		return timeout.code == "image_account_preflight_timeout"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var preflight *imagePreflightError
	if errors.As(err, &preflight) || isImageDeliveryFailure(err) {
		return true
	}
	if isImageTextReplyFailure(err) || isImagePrepareRejection(err) {
		return false
	}
	if errors.Is(err, errNoImageGenerated) {
		return true
	}
	return isRateLimitErrorText(err) || isInvalidTokenErrorText(err) || isUpstreamBlockErrorText(err) || isTurnstileRequirementErrorText(err) || isRetryableBootstrapError(err) || isTemporaryUpstreamErrorText(err)
}
