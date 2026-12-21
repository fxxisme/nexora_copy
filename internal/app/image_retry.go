package app

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
)

const (
	defaultImageCandidateLimit = 20
	maxImageCandidateLimit     = 100
	imageAuthStopThreshold     = 3

	imagePreflightFailed    = "image_preflight_failed"
	imageAccountUnavailable = "image_account_unavailable"
	imageRetryExhausted     = "image_retry_exhausted"
	imageAuthRepeated       = "image_preflight_auth_repeated"

	imageBeforeSubmit = "before_submit"
	imageNotInvoked   = "not_invoked"
	imageFailedTurn   = "failed_turn"
	imageSubmitted    = "submitted"
	imageDownloading  = "download"
)

// The boundary is the non-idempotent POST. A lost response is not evidence
// that it failed. Only a definitive negative outcome permits another submission.
type imagePhaseError struct {
	phase        string
	step         string
	cause        error
	accessKind   forbiddenKind
	accessReason string
}

func (e *imagePhaseError) Error() string {
	if e.accessReason != "" {
		return "HTTP 403 · " + e.accessReason
	}
	return e.cause.Error()
}
func (e *imagePhaseError) Unwrap() error { return e.cause }

func imageSetupDenial(err error) *imagePhaseError {
	var phase *imagePhaseError
	if errors.As(err, &phase) && phase.accessReason != "" {
		return phase
	}
	return nil
}

func imageAccessStopped(err error) bool {
	var home *bootstrapResponseError
	return errors.Is(err, errImageAccessCooldown) || imageSetupDenial(err) != nil ||
		(errors.As(err, &home) && (home.status == 401 || home.status == 403))
}

type imageRetryPolicyKey struct{}

// Snapshot the switch once, including edits that resolve reference URLs before
// reaching the account pool. All outputs in a batch use the same decision.
func (s *Server) withImageRetryPolicy(ctx context.Context) context.Context {
	if _, ok := ctx.Value(imageRetryPolicyKey{}).(bool); ok {
		return ctx
	}
	s.imageSettingsMu.RLock()
	enabled := s.cfg.ImageAccountRetries > 0
	s.imageSettingsMu.RUnlock()
	return context.WithValue(ctx, imageRetryPolicyKey{}, enabled)
}

func imageRetriesEnabled(ctx context.Context) bool {
	enabled, set := ctx.Value(imageRetryPolicyKey{}).(bool)
	return !set || enabled // Shared helpers also serve non-image requests.
}

func imagePhaseFailure(phase string, err error) error {
	return imageFailureAt(phase, "", err)
}

func imageFailureAt(phase, step string, err error) error {
	var existing *imagePhaseError
	if err == nil || errors.As(err, &existing) {
		return err
	}
	failure := &imagePhaseError{phase: phase, step: step, cause: err}
	if phase == imageBeforeSubmit {
		failure.accessKind, failure.accessReason = classifyImageSetupAccess(step, err)
	}
	return failure
}

func imageSubmitFailure(err error) error {
	var status *upstreamStatusError
	if errors.As(err, &status) && status.StatusCode >= 400 && status.StatusCode < 500 && status.StatusCode != 408 {
		return imageFailureAt(imageBeforeSubmit, "submit", err)
	}
	return imageFailureAt(imageSubmitted, "submit", err)
}

func imageMayHaveStarted(err error) bool {
	var phase *imagePhaseError
	if isImageDeliveryFailure(err) {
		return true
	}
	if imageReplyOf(err) == replyTechnical {
		// A matching phrase alone cannot authorize another submission.
		return !errors.As(err, &phase) || (phase.phase != imageNotInvoked && phase.phase != imageFailedTurn)
	}
	if !errors.As(err, &phase) || phase.phase == imageBeforeSubmit {
		return false
	}
	return phase.phase != imageNotInvoked || !errors.Is(err, errImageToolNotInvoked)
}

// Internal scheduling outcomes must not change the public error or obscure
// the original timeout, quota decision or upstream error.
type imagePoolError struct {
	code, stage string
	cause       error
}

func (e *imagePoolError) Error() string { return e.cause.Error() }
func (e *imagePoolError) Unwrap() error { return e.cause }

func poolFailure(ctx context.Context, code, stage string, cause error) error {
	imageTimingFrom(ctx).add(code, 1)
	traceLogf(ctx, "│  └─ image pool stopped code=%s stage=%s", code, stage)
	return &imagePoolError{code: code, stage: stage, cause: cause}
}

func logImagePoolFailure(detail map[string]any, err error) {
	var phase *imagePhaseError
	if errors.As(err, &phase) {
		detail["image_failure_stage"] = phase.phase
		if errors.Is(err, errImageAccessCooldown) {
			detail["error_code"], detail["message"] = imageAccessCooldown, publicImageFailed
			detail["image_failure_step"], detail["error"] = phase.step, errImageAccessCooldown.Error()
		}
		if phase.accessReason != "" {
			code := imageAccessDenied
			switch phase.accessKind {
			case forbiddenHTML:
				code = "upstream_error"
			case forbiddenBlock:
				code = imageAccessBlocked
			}
			detail["error_code"], detail["error"] = code, phase.Error()
			detail["image_failure_step"], detail["message"] = phase.step, publicImageFailed
		}
	}
	var pool *imagePoolError
	if !errors.As(err, &pool) {
		return
	}
	detail["image_pool_error"], detail["image_failure_stage"] = pool.code, pool.stage
	// Preserve specific codes already used by timeout monitoring.
	if _, ok := detail["error_code"]; !ok {
		detail["error_code"] = pool.code
	}
	var probe *imagePreflightError
	if errors.As(err, &probe) {
		if probe.reason != "" {
			detail["preflight_reason"] = string(probe.reason)
		}
		var status *upstreamStatusError
		if errors.As(err, &status) {
			detail["preflight_http_status"] = status.StatusCode
			path, _, _ := strings.Cut(status.Path, "?")
			switch path {
			case accountMePath, accountCheckPath, "/backend-api/conversation/init":
				detail["preflight_endpoint"] = path
			}
		}
	}
}

func isImagePreflightFailure(err error) bool {
	var probe *imagePreflightError
	var timeout *imageTimeoutError
	return errors.As(err, &probe) || (errors.As(err, &timeout) && timeout.code == "image_account_preflight_timeout")
}

func imageCandidateLimit(n int) int {
	if n < 1 {
		return defaultImageCandidateLimit
	}
	return min(n, maxImageCandidateLimit)
}

// The first candidate counts. A new selection starts only after a safe
// generation retry. Per-cause counters last for the entire output.
type imageRetryBudget struct {
	candidates, rejected int
	enabled              bool
	used                 map[string]int
}

func imageTLSFailure(text string) bool {
	return strings.Contains(text, "tls handshake") || strings.Contains(text, "tls:") ||
		strings.Contains(text, "ssl handshake")
}

func imageRetryClass(err error) (string, int) {
	if failure := imageSetupDenial(err); failure != nil && failure.accessKind == forbiddenHTML {
		return "other", 0
	}
	var status *upstreamStatusError
	var network net.Error
	text := strings.ToLower(err.Error())
	switch {
	case imageReplyOf(err) == replyTechnical:
		return "technical", 2
	case errors.Is(err, errImageParametersOnly):
		return "tool_parameters", 3
	case errors.Is(err, errImageToolNotInvoked):
		return "empty_turn", 3
	case isImageUploadLimited(err):
		return "upload_limit", 4
	case isInvalidTokenErrorText(err):
		return "authorization", 2
	case isRateLimitErrorText(err):
		return "rate_limit", 2
	case errors.As(err, &status) && status.Path == "/backend-api/f/conversation/prepare":
		return "prepare", 2
	case status == nil && imageTLSFailure(text):
		return "tls", 2
	case errors.As(err, &network) && network.Timeout(), status == nil && (strings.Contains(text, "timeout") || strings.Contains(text, "timed out")):
		return "connection_timeout", 1
	case isRetryableBootstrapError(err):
		return "bootstrap", 2
	case isTemporaryUpstreamErrorText(err), status != nil && status.StatusCode >= 500:
		return "unavailable", 2
	default:
		return "other", 0
	}
}

func (b *imageRetryBudget) next(ctx context.Context, err error, retry bool) error {
	if imageMayHaveStarted(err) || imageAccessStopped(err) {
		return err
	}
	if isImagePreflightFailure(err) {
		if !b.enabled || !retry {
			return poolFailure(ctx, imagePreflightFailed, "preflight", err)
		}
		b.rejected++
		if b.rejected >= b.candidates {
			return poolFailure(ctx, imageRetryExhausted, "preflight", err)
		}
		return nil
	}
	if !b.enabled || !retry {
		if !b.enabled && retry && imageReplyOf(err) == replyTechnical {
			imageTimingFrom(ctx).add("technical_retry_disabled", 1)
		}
		return err
	}
	class, limit := imageRetryClass(err)
	// An unclassified error is not evidence that another account will help.
	// Keep the original failure even if an adapter supplied a stale retry hint.
	if limit == 0 || imageSetupRetryStopped(err) {
		return err
	}
	if b.used[class] >= limit {
		imageTimingFrom(ctx).add("retry_exhausted_"+class, 1)
		return poolFailure(ctx, imageRetryExhausted, "generation", err)
	}
	if b.used == nil {
		b.used = make(map[string]int)
	}
	b.used[class]++
	b.rejected = 0
	imageTimingFrom(ctx).add("retry_"+class, 1)
	return nil
}

type imageRequestKey struct{}

// The shared unit is the entire image request, including streaming slots and
// parallel outputs. References never outlive the request. A failed
// account can cancel its own preparation without canceling shared encoding.
type imageRequestState struct {
	encodingCtx context.Context
	encoders    sync.WaitGroup
	references  sync.Map // SHA-256 of the original -> *webReferenceFlight

	mu       sync.Mutex
	auth     imageAuthSignature
	accounts map[string]struct{}
	stopped  error
	pending  map[*imageSetupSlot]struct{}
}

func imageRequestFrom(ctx context.Context) *imageRequestState {
	state, _ := ctx.Value(imageRequestKey{}).(*imageRequestState)
	return state
}

func withImageRequestState(ctx context.Context) (context.Context, func()) {
	if imageRequestFrom(ctx) != nil {
		return ctx, func() {}
	}
	encodingCtx, cancel := context.WithCancel(ctx)
	state := &imageRequestState{encodingCtx: encodingCtx}
	return context.WithValue(ctx, imageRequestKey{}, state), func() {
		cancel()
		state.encoders.Wait()
	}
}

type imageAuthSignature struct {
	clientID string
	status   int
}

func (s *imageRequestState) stopReason() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

type imageSetupSlotKey struct{}
type imageSetupSlot struct{ cancel context.CancelFunc }

// Track only work that can still be stopped without losing a submitted result.
// A fresh attempt (including a retry after an empty turn) registers again.
func (s *imageRequestState) startSetup(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	slot := &imageSetupSlot{cancel: cancel}
	s.mu.Lock()
	if s.stopped != nil {
		cancel()
	} else {
		if s.pending == nil {
			s.pending = make(map[*imageSetupSlot]struct{})
		}
		s.pending[slot] = struct{}{}
	}
	s.mu.Unlock()
	return context.WithValue(ctx, imageSetupSlotKey{}, slot), func() {
		s.mu.Lock()
		delete(s.pending, slot)
		s.mu.Unlock()
		cancel()
	}
}

// Serialize the submission boundary with a refusal from a parallel output.
func beginImageSubmission(ctx context.Context) error {
	if slot, ok := ctx.Value(imageSetupSlotKey{}).(*imageSetupSlot); ok {
		s := imageRequestFrom(ctx)
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.pending, slot)
		if s.stopped != nil {
			return context.Canceled
		}
	}
	return ctx.Err()
}

// Keep the original refusal on the reporting slot. Other slots must release
// their reservations without attributing that 403 to another account.
func stopImageOnDenial(ctx context.Context, err error) {
	s := imageRequestFrom(ctx)
	if s == nil || !imageAccessStopped(err) || errors.Is(err, errImageAccessCooldown) {
		return
	}
	owner, _ := ctx.Value(imageSetupSlotKey{}).(*imageSetupSlot)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped != nil {
		return
	}
	s.stopped = err
	for slot := range s.pending {
		if slot != owner {
			slot.cancel()
		}
	}
}

// Several parallel endpoints may race to report the same rejection. Match
// the client and HTTP status for explicit invalid_client rejections, never
// the response body or the endpoint that happened to finish first.
func (s *imageRequestState) observeAuth(ctx context.Context, identity, clientID string, err error) {
	var signature imageAuthSignature
	var probe *imagePreflightError
	var status *upstreamStatusError
	// Revocation, expiry, verification and deactivation concern a particular
	// account. Only explicit rejection of the shared client is a common signal.
	if errors.As(err, &probe) && probe.reason == reasonOAuthClient &&
		errors.As(err, &status) && (status.StatusCode == 400 || status.StatusCode == 401) {
		code, _ := accountResponseFields(status.Body)
		if strings.EqualFold(strings.TrimSpace(code), "invalid_client") {
			signature = imageAuthSignature{strings.TrimSpace(clientID), status.StatusCode}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped != nil {
		return
	}
	if signature != s.auth {
		s.auth = signature
		s.accounts = nil
	}
	if signature.status == 0 {
		return
	}
	if s.accounts == nil {
		s.accounts = make(map[string]struct{})
	}
	s.accounts[identity] = struct{}{}
	if len(s.accounts) >= imageAuthStopThreshold {
		s.stopped = poolFailure(ctx, imageAuthRepeated, "preflight", err)
	}
}
