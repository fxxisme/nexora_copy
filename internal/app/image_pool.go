package app

import (
	"context"
	"errors"
	"log"
	"net"
	"strings"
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

type imagePreflightKey struct{}
type imageRemotePreflightKey struct{}

type imagePreflightAttempt struct {
	accountID   int64
	number      int
	identity    string
	clientID    string
	count       *atomic.Int32
	commitQuota func(context.Context, Account) error
}

func (a imagePreflightAttempt) checkQuota(ctx context.Context, snapshot *Account) error {
	if a.commitQuota != nil {
		// Another probe may have reduced our balance while these checks ran.
		// Even an unknown result must pass the local admission check.
		info := Account{ImageQuotaUnknown: true}
		if snapshot != nil {
			info = *snapshot
		}
		if err := a.commitQuota(ctx, info); err != nil {
			if isImagePreflightFailure(err) {
				return err
			}
			return &imagePreflightError{cause: err, localDecision: true}
		}
	}
	if snapshot != nil && snapshot.Quota == 0 {
		// A stale zero still stops this attempt without replacing a newer balance.
		return &imagePreflightError{reason: reasonQuota, exhausted: snapshot, localDecision: a.commitQuota != nil}
	}
	return nil
}

func (c *Config) remoteImagePreflight() bool {
	return c.ImageAccountRemotePreflight == nil || *c.ImageAccountRemotePreflight
}

func (s *Server) imageConcurrency() int {
	s.imageSettingsMu.RLock()
	defer s.imageSettingsMu.RUnlock()
	return imageAccountConcurrency(s.cfg.ImageAccountConcurrency)
}

func (s *Server) imageGenerationOptions() imageGenerationOptions {
	s.imageSettingsMu.RLock()
	defer s.imageSettingsMu.RUnlock()
	storage := s.imageStorageSettings()
	return normalizeImageGenerationOptions(imageGenerationOptions{
		bootstrapCache:              &s.imageBootstrap,
		CheckAccount:                s.cfg.remoteImagePreflight(),
		Timeout:                     time.Duration(s.cfg.ImagePollTimeoutSecs) * time.Second,
		PollInterval:                time.Duration(s.cfg.ImagePollIntervalSecs) * time.Second,
		PollInitialWait:             time.Duration(s.cfg.ImagePollInitialWaitSecs) * time.Second,
		UploadTimeout:               time.Duration(s.cfg.ImageUploadTimeoutSecs) * time.Second,
		DisableReferenceCompression: !storage.CompressReferenceBeforeUpload,
		CompressRemotePNG:           storage.CompressGeneratedBeforeUpload && (storage.Mode == "r2" || storage.Mode == "webdav"),
	})
}

func (s *Server) generateImageWithPool(ctx context.Context, prompt, model, size, resolution string, refs [][]byte) ([]upstreamImageResult, error) {
	return s.generateImageWithLoader(ctx, prompt, model, size, resolution, len(refs) > 0, func() ([][]byte, error) { return refs, nil })
}

func (s *Server) generateImageWithInputLoader(ctx context.Context, prompt, model, size, resolution string, load func() ([][]byte, error)) ([]upstreamImageResult, error) {
	// Spooled inputs are only used for edits. Decide before reading them.
	return s.generateImageWithLoader(ctx, prompt, model, size, resolution, true, load)
}

type imageUploadRequiredKey struct{}

func (s *Server) generateImageWithLoader(ctx context.Context, prompt, model, size, resolution string, hasRefs bool, load func() ([][]byte, error)) ([]upstreamImageResult, error) {
	if hasRefs && !isCodexImageRequest(model, resolution) {
		ctx = context.WithValue(ctx, imageUploadRequiredKey{}, true)
	}
	ctx, finish := withImageRequestState(ctx)
	defer finish()
	items, err := s.withImageAccount(ctx, model, resolution, func(ctx context.Context, account *Account) ([]upstreamImageResult, error, bool) {
		return s.runImageAttempt(ctx, *account, prompt, model, size, resolution, load)
	})
	// Release the account and proxy before waiting for any remaining CPU work.
	for _, item := range items {
		if item.preparedPNG != nil {
			item.preparedPNG.wait(ctx)
		}
	}
	return items, err
}

func (s *Server) withImageAccount(ctx context.Context, model, resolution string, generate func(context.Context, *Account) ([]upstreamImageResult, error, bool)) (output []upstreamImageResult, resultErr error) {
	ctx = s.withImageRetryPolicy(ctx)
	s.imageSettingsMu.RLock()
	ctx, cancel := withImageBudget(ctx, s.cfg.ImageResultTimeoutSecs, s.cfg.ImageQueueTimeoutSecs)
	s.imageSettingsMu.RUnlock()
	defer cancel()
	defer func() {
		if resultErr != nil {
			resultErr = imageBudgetError(ctx, resultErr)
		}
	}()
	ctx, finish := withImageRequestState(ctx)
	defer finish()
	state := imageRequestFrom(ctx)
	imageTimingFrom(ctx).add("submission_attempts", 0)
	s.imageSettingsMu.RLock()
	budget := imageRetryBudget{candidates: imageCandidateLimit(s.cfg.ImageCandidateLimit), enabled: imageRetriesEnabled(ctx)}
	// Reservation and submission must agree even if settings change mid-flight.
	ctx = context.WithValue(ctx, imageRemotePreflightKey{}, s.cfg.remoteImagePreflight())
	s.imageSettingsMu.RUnlock()
	excluded := map[string]bool{}
	// Each requested output has its own retry budget, even when sharing timing data.
	var probes atomic.Int32
	var lastErr error
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := state.stopReason(); err != nil {
			return nil, err
		}
		traceLogf(ctx, "├─ image account attempt %d model=%s resolution=%s excluded=%d", attempt+1, model, resolution, len(excluded))
		setupCtx, finishSetup := state.startSetup(ctx)
		account, err := s.waitImageResources(setupCtx, model, resolution, excluded)
		if err != nil {
			finishSetup()
			if stopped := state.stopReason(); stopped != nil {
				return nil, stopped
			}
			if errors.Is(err, errNoImageAccount) || errors.Is(err, errNoCodexImageAccount) || errors.Is(err, errImageUploadLimited) {
				if lastErr != nil {
					err = lastErr
				}
				return nil, poolFailure(ctx, imageAccountUnavailable, "selection", err)
			}
			return nil, err
		}
		if attempt > 0 {
			imageTimingFrom(ctx).add("account_switches", 1)
			if isImagePreflightFailure(lastErr) {
				imageTimingFrom(ctx).add("preflight_switches", 1)
			} else {
				imageTimingFrom(ctx).add("generation_switches", 1)
				if errors.Is(lastErr, errImageToolNotInvoked) {
					imageTimingFrom(ctx).add("no_tool_retries", 1)
				}
			}
		}
		excluded[accountImageKey(account)] = true
		excluded["identity:"+imageIdentity(account)] = true
		imageTimingFrom(ctx).add("image_candidates_checked", 1)
		before := probes.Load()
		items, err, retry := func() ([]upstreamImageResult, error, bool) {
			defer finishSetup()
			defer account.imageEgress.release()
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
			if stopped := state.stopReason(); stopped != nil {
				return nil, stopped, false
			}
			leaseCtx, stop := s.store.keepImageLease(setupCtx, account, imageLeaseTTL)
			defer stop()
			observed := account
			leaseCtx = context.WithValue(leaseCtx, imagePreflightKey{}, imagePreflightAttempt{
				accountID: account.ID, number: attempt + 1,
				identity: imageIdentity(observed), clientID: ptrString(observed.ClientID), count: &probes,
				commitQuota: func(ctx context.Context, info Account) error {
					return s.store.syncImagePreflightQuota(ctx, observed, info)
				},
			})
			results, err, retry := generate(leaseCtx, &account)
			if err != nil {
				stopImageOnDenial(leaseCtx, err)
				if stopped := state.stopReason(); stopped != nil && setupCtx.Err() != nil {
					return nil, stopped, false
				}
				recordImageAttemptFailure(leaseCtx, err, "")
			}
			if (isImageTextReplyFailure(err) && !isImageBlockedReply(err)) || errors.Is(err, errNoImageGenerated) {
				imageTimingFrom(ctx).recordNoOutput(account.ID)
			}
			if err == nil && len(results) > 0 {
				s.imageSettingsMu.RLock()
				account.imageSuccessCooldown = time.Duration(s.cfg.ImageSuccessCooldownSecs) * time.Second
				s.imageSettingsMu.RUnlock()
				success = &account
				multiple = results[0].candidateCount > 1 || len(results) > 1
			}
			return results, err, retry
		}()
		if err == nil {
			return items, nil
		}
		if ctx.Err() != nil {
			if errors.Is(context.Cause(ctx), errImageResultDeadline) {
				return nil, imageBudgetError(ctx, err)
			}
			return nil, ctx.Err()
		}
		if isImagePreflightFailure(err) && probes.Load() == before {
			state.observeAuth(ctx, imageIdentity(account), ptrString(account.ClientID), err)
		}
		if stopped := state.stopReason(); stopped != nil && !imageMayHaveStarted(err) {
			return nil, stopped
		}
		if terminal := budget.next(ctx, err, retry); terminal != nil {
			return nil, terminal
		}
		lastErr = err
		traceLogf(ctx, "│  ├─ retry with another image account")
	}
}

func (s *Server) runImageAttempt(ctx context.Context, account Account, prompt, model, size, resolution string, load func() ([][]byte, error)) ([]upstreamImageResult, error, bool) {
	// Spooled edit inputs must not occupy heap while waiting for an account.
	refs, err := load()
	if err != nil {
		return nil, imageFailureAt(imageBeforeSubmit, "input", err), false
	}
	client, err := s.newUpstreamClientForRoute(account, account.imageEgress.route)
	if err != nil {
		return nil, imageFailureAt(imageBeforeSubmit, "connection", err), false
	}
	return s.runImageAttemptWithClient(ctx, client, account, prompt, model, size, resolution, refs)
}

func (s *Server) runImageAttemptWithClient(ctx context.Context, client *UpstreamClient, actualAccount Account, prompt, model, size, resolution string, refs [][]byte) ([]upstreamImageResult, error, bool) {
	traceLogf(ctx, "│  ├─ selected image account %s", accountLabel(actualAccount))
	var items []upstreamImageResult
	var err error
	if slot := actualAccount.imageEgress; slot != nil && slot.route == client.proxyRoute {
		items, err = s.generateImageOnRoute(ctx, client, prompt, model, size, resolution, refs)
		slot.release()
	} else {
		items, client, err = s.generateImageWithReservedEgressExcluding(ctx, client, actualAccount, prompt, model, size, resolution, refs, nil)
	}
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
		recordImageAttemptFailure(ctx, err, "route")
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
			recordImageAttemptFailure(ctx, err, "route")
			items, client, err = s.generateImageWithReservedEgressExcluding(ctx, fallback, actualAccount, prompt, model, size, resolution, refs, nil)
		}
	}
	if cause := context.Cause(ctx); cause != nil {
		if errors.Is(cause, errImageResultDeadline) {
			// The shared deadline can arrive while queued or uploading. Only
			// an actual wait for a submitted result counts toward cooldown.
			var phase *imagePhaseError
			if errors.As(err, &phase) && phase.phase == imageSubmitted && isImageResultTimeout(err) {
				s.markAccountFailureInZone(actualAccount, err, true, "", nil)
				imageTimingFrom(ctx).add("image_timeout_cooldowns", 1)
			}
			return nil, imageBudgetError(ctx, err), false
		}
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
	if isImageUploadLimited(err) {
		imageTimingFrom(ctx).add("image_upload_limited", 1)
	} else if isImageResultTimeout(err) {
		imageTimingFrom(ctx).add("image_timeout_cooldowns", 1)
	}
	return nil, err, shouldRetryImageAccount(err)
}

func (s *Server) generateImageWithReservedEgress(ctx context.Context, client *UpstreamClient, account Account, prompt, model, size, resolution string, refs [][]byte) ([]upstreamImageResult, *UpstreamClient, error) {
	return s.generateImageWithReservedEgressExcluding(ctx, client, account, prompt, model, size, resolution, refs, nil)
}

func (s *Server) generateImageWithReservedEgressExcluding(ctx context.Context, client *UpstreamClient, account Account, prompt, model, size, resolution string, refs [][]byte, excluded map[string]bool) ([]upstreamImageResult, *UpstreamClient, error) {
	waitStarted := time.Now()
	waitCtx, endQueue := imageWaitContext(ctx, "proxy_queue_ms")
	route, release, err := s.acquireImageProxyRouteExcluding(waitCtx, client.proxyRoute, excluded)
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
	items, err := s.generateImageOnRoute(ctx, client, prompt, model, size, resolution, refs)
	return items, client, err
}

func (s *Server) generateImageOnRoute(ctx context.Context, client *UpstreamClient, prompt, model, size, resolution string, refs [][]byte) ([]upstreamImageResult, error) {
	recordImageProxyAttempt(ctx, s.formatProxyRouteLabel(client.proxyRoute))
	opts := s.imageGenerationOptions()
	if !isCodexImageRequest(model, resolution) && opts.bootstrapCache.cooling(client.proxyRoute) {
		return nil, imageFailureAt(imageBeforeSubmit, "connection", errImageAccessCooldown)
	}
	if enabled, ok := ctx.Value(imageRemotePreflightKey{}).(bool); ok {
		opts.CheckAccount = enabled
	}
	if !opts.CheckAccount {
		imageTimingFrom(ctx).add("preflight_disabled", 1)
	}
	items, err := client.GenerateImage(ctx, prompt, model, size, resolution, refs, opts)
	stopImageOnDenial(ctx, err)
	// Homepage blocks are processed before releasing shared waiters.
	if denial := imageSetupDenial(err); denial != nil && denial.step != "bootstrap" && denial.accessKind == forbiddenBlock {
		opts.bootstrapCache.pause(client.proxyRoute)
	}
	return items, imageDeadline(err, "image_generation_timeout", "等待上游生图结果")
}

func (c *UpstreamClient) checkImageAccount(ctx context.Context) error {
	return c.checkImageAccountReady(ctx, nil)
}

// requiredReady only permits preparation without image bytes or a prompt.
// The caller must still wait for the full result before transmitting either.
func (c *UpstreamClient) checkImageAccountReady(ctx context.Context, requiredReady chan<- struct{}) (result error) {
	defer imageStage(ctx, "account_preflight_ms")()
	metrics := imageTimingFrom(ctx)
	attempt, tracked := ctx.Value(imagePreflightKey{}).(imagePreflightAttempt)
	defer func() {
		if ctx.Err() != nil {
			return
		}
		if result != nil {
			metrics.add("preflight_failures", 1)
		}
		// Observe the order probes finish, not the order generations finish.
		// A successful probe can be followed by minutes of streaming.
		if tracked {
			imageRequestFrom(ctx).observeAuth(ctx, attempt.identity, attempt.clientID, result)
		}
	}()
	if tracked && attempt.count.Add(1) > 1 {
		metrics.add("preflight_retries", 1)
	}
	probeCtx, cancel := context.WithTimeout(ctx, imageAccountPreflightTimeout)
	defer cancel()
	// Use the same account and reserved route for all three calls. Unlike a
	// manual refresh, each endpoint gets one request within the shared budget.
	var snapshot *Account
	checks := [...]struct {
		metric   string
		step     string
		optional bool
		run      func() error
	}{
		{"preflight_me_ms", "preflight_me", false, func() error {
			_, err := c.getJSON(probeCtx, "GET", accountMePath, map[string]string{"Accept": "application/json"}, nil)
			return err
		}},
		{"preflight_init_ms", "preflight_quota", false, func() error {
			info, err := c.getQuotaSnapshot(probeCtx)
			if err == nil && !info.ImageQuotaUnknown {
				snapshot = &info
				if info.Quota == 0 {
					cancel()
				}
			}
			return err
		}},
		{"preflight_check_ms", "preflight_plan", true, func() error {
			planCtx, stop := context.WithTimeout(probeCtx, imagePlanCheckTimeout)
			defer stop()
			_, err := c.getJSON(planCtx, "GET", c.accountCheckURL(), accountCheckHeaders(), nil)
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
			metrics.add(check.metric, time.Since(start).Milliseconds())
			var status *upstreamStatusError
			if errors.As(errs[i], &status) && status.StatusCode == 403 {
				failure := imageFailureAt(imageBeforeSubmit, check.step, errs[i])
				if imageAccessStopped(failure) {
					errs[i] = failure
					stopImageOnDenial(ctx, failure)
					cancel()
					return
				}
			}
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
	for _, err := range errs {
		if imageAccessStopped(err) {
			return err
		}
	}
	for _, reason := range [...]AccountStatusReason{reasonDeactivated, reasonIdentity, reasonOAuthClient, reasonAuth} {
		for i, got := range reasons {
			if got == reason {
				metrics.add("account_preflight_auth_failures", 1)
				return &imagePreflightError{reason: reason, cause: errs[i]}
			}
		}
	}
	if snapshot != nil && snapshot.Quota == 0 {
		return attempt.checkQuota(ctx, snapshot)
	}
	for i, reason := range reasons {
		if reason == reasonRate || reason == reasonQuota {
			return &imagePreflightError{reason: reason, cause: errs[i]}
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
		return &imagePreflightError{cause: err}
	}
	return attempt.checkQuota(ctx, snapshot)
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
	return err != nil && ctx.Err() == nil && imageRetriesEnabled(ctx) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) && client != nil && client.proxyRoute.URL != "" &&
		!isCodexImageRequest(model, resolution) && !client.imageConversationStarted && !imageSetupRetryStopped(err) && !imageAccessStopped(err) && isProxyConnectionFailure(err)
}

func (s *Server) generateImagesWithPool(ctx context.Context, prompt, model, size, resolution string, refs [][]byte, n int) ([]upstreamImageResult, error) {
	ctx = s.withImageRetryPolicy(ctx)
	if n <= 1 {
		return s.generateImageWithPool(ctx, prompt, model, size, resolution, refs)
	}
	items, err := collectImageTaskGenerations(ctx, n, s.imageBatchConcurrency(), func(ctx context.Context) ([]upstreamImageResult, error) {
		return s.generateImageWithPool(ctx, prompt, model, size, resolution, refs)
	})
	if len(items) > 0 {
		return items, nil
	}
	return nil, err
}

func shouldRetryImageAccount(err error) bool {
	if err == nil || imageMayHaveStarted(err) || imageSetupRetryStopped(err) || imageAccessStopped(err) || errors.Is(err, errImageStoragePUT) || errors.Is(err, context.Canceled) {
		return false
	}
	var phase *imagePhaseError
	beforeSubmit := errors.As(err, &phase) && phase.phase == imageBeforeSubmit
	if errors.Is(err, errImageToolNotInvoked) || imageReplyOf(err) == replyTechnical {
		var stopped *imagePoolError
		return phase != nil && !beforeSubmit && !errors.As(err, &stopped)
	}
	var timeout *imageTimeoutError
	if errors.As(err, &timeout) {
		return timeout.code == "image_account_preflight_timeout" ||
			beforeSubmit && (timeout.code == "image_init_timeout" || timeout.code == "image_prepare_timeout")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var preflight *imagePreflightError
	if errors.As(err, &preflight) {
		if preflight.localDecision {
			return preflight.reason != "" || errors.Is(preflight.cause, errImportChanged)
		}
		return preflight.reason != "" || shouldRetryImageAccount(preflight.cause)
	}
	if isImageUploadLimited(err) {
		return true
	}
	if isImageTextReplyFailure(err) || isImagePrepareRejection(err) || isUpstreamBlockErrorText(err) || isTurnstileRequirementErrorText(err) {
		return false
	}
	if errors.Is(err, errNoImageGenerated) || strings.Contains(strings.ToLower(err.Error()), "image generation sse timed out") {
		return false
	}
	if beforeSubmit {
		var network net.Error
		var status *upstreamStatusError
		if !errors.As(err, &status) && (errors.As(err, &network) && network.Timeout() || imageTLSFailure(strings.ToLower(err.Error()))) {
			return true
		}
	}
	return isRateLimitErrorText(err) || isInvalidTokenErrorText(err) || isRetryableBootstrapError(err) || isTemporaryUpstreamErrorText(err)
}
