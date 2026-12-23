package app

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"
)

func isAbnormalAccountStatus(status AccountStatus) bool {
	return status == AccountAbnormal || status == AccountBanned
}

func sameAccountSession(current, observed Account) bool {
	return current.AccessToken == observed.AccessToken &&
		(observed.ID == 0 || current.ID == observed.ID) &&
		(observed.Email == nil || accountEmailKey(current.Email) == accountEmailKey(observed.Email))
}

func isRateLimitErrorText(err error) bool {
	return accountErrorReason(err).status() == AccountLimited
}

func isInvalidTokenErrorText(err error) bool {
	return accountErrorReason(err) == reasonAuth
}

func isAccountDeactivatedError(err error) bool {
	return accountErrorReason(err) == reasonDeactivated
}

func isIdentityVerificationError(err error) bool {
	return accountErrorReason(err) == reasonIdentity
}

// A typed response takes precedence over text from an outer wrapper or a
// previous attempt. Only recognized, fixed descriptions may reach storage.
func accountErrorReason(err error) AccountStatusReason {
	if err == nil || errors.Is(err, errImageStoragePUT) || isImageDeliveryFailure(err) || errors.Is(err, context.Canceled) || imageSetupDenial(err) != nil {
		return ""
	}
	var preflight *imagePreflightError
	var homepage *bootstrapResponseError
	var upstream *upstreamStatusError
	var oauth *oauthRefreshError
	var mfa *registerMFAHTTPError
	var registration *registrationHTTPFailure
	var reply *imageTextReplyError
	switch {
	case errors.As(err, &preflight):
		return preflight.reason
	case errors.As(err, &reply):
		switch reply.kind {
		case replyQuota:
			return reasonQuota
		case replyRate:
			return reasonRate
		default:
			return ""
		}
	case errors.As(err, &homepage):
		// A homepage failure is not an account API's authentication decision.
		return ""
	case errors.As(err, &upstream):
		code, message := accountResponseFields(upstream.Body)
		return httpAccountReason(upstream.StatusCode, code, message)
	case errors.As(err, &oauth):
		if isOAuthClientRejection(err) {
			return reasonOAuthClient
		}
		if oauth.Terminal {
			return reasonAuth
		}
		return httpAccountReason(oauth.StatusCode, oauth.Code, "")
	case errors.As(err, &mfa):
		return httpAccountReason(mfa.Status, mfa.Code, "")
	case errors.As(err, &registration):
		return httpAccountReason(registration.status, registration.code, "")
	}
	return legacyAccountReason(err.Error())
}

func accountResponseFields(body string) (string, string) {
	var payload struct {
		Code    string          `json:"code"`
		Message string          `json:"message"`
		Error   json.RawMessage `json:"error"`
		Detail  json.RawMessage `json:"detail"`
	}
	if json.Unmarshal([]byte(body), &payload) != nil {
		return "", body
	}
	for _, raw := range []json.RawMessage{payload.Error, payload.Detail} {
		if len(raw) == 0 {
			continue
		}
		var nested struct{ Code, Message string }
		var text string
		if json.Unmarshal(raw, &nested) == nil {
			payload.Code = firstNonEmpty(nested.Code, payload.Code)
			payload.Message = firstNonEmpty(nested.Message, payload.Message)
		} else if json.Unmarshal(raw, &text) == nil {
			payload.Code = firstNonEmpty(payload.Code, text)
			payload.Message = firstNonEmpty(payload.Message, text)
		}
		if payload.Code != "" {
			break
		}
	}
	return payload.Code, payload.Message
}

func httpAccountReason(status int, code, message string) AccountStatusReason {
	switch {
	case status == 429:
		if strings.EqualFold(code, "insufficient_quota") && hasImageContext(strings.ToLower(message)) {
			return reasonQuota
		}
		return limitReason(message)
	case status == 408 || status >= 500:
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "account_deactivated":
		return reasonDeactivated
	case "identity_verification", "identity_verification_required", "verify_your_identity":
		return reasonIdentity
	case "invalid_client":
		if status == 400 || status == 401 {
			return reasonOAuthClient
		}
	case "token_invalidated", "token_revoked", "invalid_token", "token_expired", "invalid_grant", "invalid_refresh_token", "refresh_token_invalidated":
		return reasonAuth
	case "rate_limit_exceeded", "usage_limit_reached":
		return limitReason(message)
	}
	if status == 401 {
		return reasonAuth
	}
	if isImageQuotaMessage(message) {
		return limitReason(message)
	}
	return ""
}

func limitReason(message string) AccountStatusReason {
	if hasImageContext(strings.ToLower(message)) && classifyImageReply(message) == replyQuota {
		return reasonQuota
	}
	return reasonRate
}

var (
	legacyStatusPattern = regexp.MustCompile(`\b(?:status(?:_code)?=|http\s+)(\d{3})\b`)
	legacyCodePattern   = regexp.MustCompile(`(?:\bcode=|"(?:code|error)"\s*:\s*")([a-z0-9_]+)\b`)
)

func legacyAccountReason(message string) AccountStatusReason {
	current, _, _ := strings.Cut(message, "；此前 Platform 接续失败:")
	text := strings.ToLower(strings.TrimSpace(current))
	var status int
	if m := legacyStatusPattern.FindStringSubmatch(text); m != nil {
		status, _ = strconv.Atoi(m[1])
	}
	code := ""
	if m := legacyCodePattern.FindStringSubmatch(text); m != nil {
		code = m[1]
	}
	if reason := httpAccountReason(status, code, ""); reason != "" || status >= 500 || status == 408 {
		if reason == reasonRate {
			return limitReason(text)
		}
		return reason
	}
	switch {
	case text == "account_deactivated" || strings.HasPrefix(text, "account_deactivated:"):
		return reasonDeactivated
	case strings.Contains(text, "/verify-your-identity") || strings.Contains(text, "identity_verification"):
		return reasonIdentity
	case strings.Contains(text, "token_invalidated"), strings.Contains(text, "token_revoked"),
		strings.Contains(text, "invalidated oauth token"), strings.Contains(text, "authentication token has been invalidated"):
		return reasonAuth
	case isImageQuotaMessage(text):
		return limitReason(text)
	case strings.Contains(text, "too many requests"), strings.Contains(text, "rate_limit_exceeded"), strings.Contains(text, "usage_limit_reached"):
		return reasonRate
	}
	return ""
}

func isAutoConversationModelNotFound(err error, model string) bool {
	if err == nil || normalizeTextModelOptions(model).Model != "auto" {
		return false
	}
	text := err.Error()
	if !strings.Contains(strings.ToLower(text), "post /backend-api/conversation failed: status=404 body=") {
		return false
	}
	_, body, ok := strings.Cut(text, " body=")
	if !ok {
		return false
	}
	var payload struct {
		Detail string `json:"detail"`
	}
	return json.Unmarshal([]byte(body), &payload) == nil && strings.EqualFold(strings.TrimSpace(payload.Detail), "Model not found")
}

func isUpstreamBlockErrorText(err error) bool {
	if err == nil {
		return false
	}
	if failure := imageSetupDenial(err); failure != nil {
		return failure.accessKind == forbiddenBlock
	}
	var homepage *bootstrapResponseError
	if errors.As(err, &homepage) {
		return homepage.status == 403 && classifyForbidden(homepage.body) != forbiddenOther
	}
	text := strings.ToLower(err.Error())
	return (strings.Contains(text, "status=403") || strings.Contains(text, "http 403")) &&
		(strings.Contains(text, "<html") || strings.Contains(text, "<body") || strings.Contains(text, "meta http-equiv") || strings.Contains(text, "something seems to have gone wrong"))
}

func isTurnstileRequirementErrorText(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "turnstile") && strings.Contains(text, "required")
}

func isTemporaryUpstreamErrorText(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	if strings.Contains(text, "timed out") || strings.Contains(text, "timeout") || strings.Contains(text, "deadline exceeded") {
		return true
	}
	for _, marker := range []string{"status=500", "status=502", "status=503", "status=504", "http 500", "http 502", "http 503", "http 504"} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

var (
	quotaResetClock   = regexp.MustCompile(`(?i)(今天|今日|明天|明日|today|tomorrow)\s*(?:at\s+)?([0-9]{1,2})[:：]([0-9]{2})(?:\s*(am|pm))?\b`)
	quotaResetHours   = regexp.MustCompile(`(\d+)\s*(?:hours?|小时|小時)`)
	quotaResetMinutes = regexp.MustCompile(`(\d+)\s*(?:minutes?|分钟|分鐘)`)
)

func rateLimitRestoreDelay(err error) time.Duration {
	return rateLimitRestoreDelayAt(err, time.Now(), nil)
}

func rateLimitRestoreDelayAt(err error, now time.Time, location *time.Location) time.Duration {
	var upstream *upstreamStatusError
	if errors.As(err, &upstream) && upstream.RetryAfter > 0 {
		return upstream.RetryAfter
	}
	if err == nil {
		return 5 * time.Minute
	}
	text := strings.ToLower(normalizedImageReply(err.Error()))
	if upstream != nil {
		_, text = accountResponseFields(upstream.Body)
		text = strings.ToLower(text)
	}
	if m := quotaResetClock.FindStringSubmatch(text); m != nil {
		if location == nil {
			_, _, location = (&UpstreamClient{}).timezoneInfo()
		}
		date := now.In(location)
		if m[1] == "明天" || m[1] == "明日" || m[1] == "tomorrow" {
			date = date.AddDate(0, 0, 1)
		}
		hour, _ := strconv.Atoi(m[2])
		minute, _ := strconv.Atoi(m[3])
		if hour < 24 && minute < 60 && (m[4] == "" || hour >= 1 && hour <= 12) {
			if m[4] != "" {
				hour %= 12
				if m[4] == "pm" {
					hour += 12
				}
			}
			reset := time.Date(date.Year(), date.Month(), date.Day(), hour, minute, 0, 0, location)
			if reset.After(now) {
				return reset.Sub(now)
			}
		}
	}
	hours := 0
	minutes := 0
	if m := quotaResetHours.FindStringSubmatch(text); len(m) > 1 {
		hours, _ = strconv.Atoi(m[1])
	}
	if m := quotaResetMinutes.FindStringSubmatch(text); len(m) > 1 {
		minutes, _ = strconv.Atoi(m[1])
	}
	if hours > 0 || minutes > 0 {
		return time.Duration(hours)*time.Hour + time.Duration(minutes)*time.Minute
	}
	return 5 * time.Minute
}

func (s *Server) markAccountSuccessFor(account Account, image bool) {
	if account.AccessToken == "" {
		return
	}
	_ = s.updateAccountState(account, func(accounts []Account) []Account {
		for i := range accounts {
			applyAccountSuccess(&accounts[i], account, image)
		}
		return accounts
	})
}

func applyAccountSuccess(a *Account, account Account, image bool) {
	if !sameAccountSession(*a, account) || a.Status.protected() {
		return
	}
	now := nowISO()
	advanceAccountWindowStats(a, time.Now())
	a.Success++
	a.LastSuccessAt = now
	a.ConsecutiveFailures = 0
	a.WindowSuccess++
	a.LastUsedAt = &now
	if !image || !a.Status.available() || a.ImportPendingStatus != "" {
		return
	}
	if !a.ImageQuotaUnknown && a.Quota > 0 {
		a.Quota--
		if a.Quota == 0 {
			markImageQuotaExhausted(a, now)
		}
	}
	if a.Status == AccountLimited && account.Status == AccountLimited && ptrString(a.RateLimitedAt) == ptrString(account.RateLimitedAt) &&
		(a.ImageQuotaUnknown || a.Quota > 0) {
		a.Status, a.StatusReason = AccountActive, ""
		a.RestoreAt, a.RateLimitedAt, a.RateLimitResetAt = nil, nil, nil
	}
}

func markImageQuotaExhausted(a *Account, now string) {
	a.Status, a.StatusReason = AccountLimited, reasonQuota
	a.RateLimitedAt = &now
	if ptrString(a.RateLimitResetAt) == "" {
		a.RateLimitResetAt = a.RestoreAt
	}
}

// Persist only fixed descriptions: upstream errors can contain signed URLs and credentials.
func accountFailureReason(err error) string {
	if err == nil {
		return ""
	}
	if denial := imageSetupDenial(err); denial != nil {
		return denial.accessReason
	}
	var network net.Error
	var homepage *bootstrapResponseError
	switch {
	case errors.As(err, &homepage):
		return homepage.reason()
	case errors.Is(err, errImportIdentity):
		return errImportIdentity.Error()
	case errors.Is(err, errImportChanged):
		return errImportChanged.Error()
	case errors.Is(err, errImportNoEmail):
		return errImportNoEmail.Error()
	case errors.Is(err, errImageStoragePUT):
		return "图片上传失败"
	case isImageDeliveryFailure(err):
		return "图片下载失败"
	case isProxyConnectionFailure(err):
		return "代理连接失败"
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &network) && network.Timeout()):
		return "请求超时"
	case isImageBlockedReply(err):
		return "内容被拒绝"
	case errors.Is(err, errImageParametersOnly):
		return "仅返回生图参数"
	case errors.Is(err, errImageToolNotInvoked):
		return "未调用生图工具"
	case imageReplyOf(err) == replyToolFailed:
		return "生图工具执行失败"
	case imageReplyOf(err) == replyTechnical:
		return "上游生图服务技术故障"
	case isImageTextReplyFailure(err):
		return "仅返回文本"
	case errors.Is(err, errNoImageGenerated):
		return "未生成图片"
	case isImagePrepareRejection(err):
		return "图片请求预检失败"
	case network != nil:
		return "网络连接失败"
	}
	return firstNonEmpty(accountErrorReason(err).label(), "上游请求失败")
}

// Preserve the original error for account state decisions. A later OAuth
// rejection must not erase which profile checks failed, or vice versa.
type accountCheckFailure struct {
	cause  error
	checks string
}

func (e *accountCheckFailure) Error() string { return e.cause.Error() }
func (e *accountCheckFailure) Unwrap() error { return e.cause }

func accountCheckDetail(err error) string {
	var checked *accountCheckFailure
	var api *upstreamStatusError
	var oauth *oauthRefreshError
	var stage, code string
	var status int
	switch {
	case errors.As(err, &checked):
		return checked.checks
	case errors.As(err, &api):
		path, _, _ := strings.Cut(api.Path, "?")
		switch path {
		case accountMePath:
			stage = "账号资料"
		case "/backend-api/conversation/init":
			stage = "图片额度"
		case accountCheckPath:
			stage = "套餐"
		default:
			return ""
		}
		status = api.StatusCode
		code, _ = accountResponseFields(api.Body)
	case errors.As(err, &oauth):
		stage, status, code = "令牌刷新", oauth.StatusCode, oauth.Code
	default:
		return ""
	}
	// Never persist upstream text, arbitrary codes, request URLs or query strings.
	detail := stage + " HTTP " + strconv.Itoa(status)
	switch code {
	case "invalid_client", "invalid_grant", "invalid_token", "invalid_refresh_token", "refresh_token_invalidated",
		"token_invalidated", "token_revoked", "token_expired", "account_deactivated", "identity_verification_required":
		detail += " " + code
	}
	return detail
}

func withAccountCheckDetails(cause error, checks ...error) error {
	var details []string
	for _, check := range checks {
		if detail := accountCheckDetail(check); detail != "" {
			details = append(details, detail)
		}
	}
	if len(details) == 0 {
		return cause
	}
	return &accountCheckFailure{cause: cause, checks: strings.Join(details, "；")}
}

func accountRefreshFailureReason(err error) string {
	reason := accountFailureReason(err)
	if detail := accountCheckDetail(err); detail != "" {
		return reason + "（" + detail + "）"
	}
	return reason
}

func (s *Server) markAccountFailureFor(account Account, err error, image bool, model string) {
	s.markAccountFailureInZone(account, err, image, model, nil)
}

func (s *Server) markAccountFailureInZone(account Account, err error, image bool, model string, location *time.Location) {
	if account.AccessToken == "" || err == nil || errors.Is(err, context.Canceled) || errors.Is(err, errImageAccessCooldown) {
		return
	}
	var timeout *imageTimeoutError
	var homepage *bootstrapResponseError
	accessDenied := image && imageSetupDenial(err) != nil
	diagnosticOnly := errors.As(err, &homepage) || errors.Is(err, errImageStoragePUT) || isProxyConnectionFailure(err) || isImageDeliveryFailure(err) || isImageTextReplyFailure(err) || errors.Is(err, errNoImageGenerated) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) || (image && isImagePrepareRejection(err))
	now := nowISO()
	reason := accountErrorReason(err)
	var preflight *imagePreflightError
	isPreflight := image && errors.As(err, &preflight)
	if isPreflight && preflight.localDecision {
		return
	}
	if isPreflight && preflight.exhausted != nil && account.ID > 0 {
		if syncErr := s.store.syncImagePreflightQuota(context.Background(), account, *preflight.exhausted); syncErr != nil && !isImagePreflightFailure(syncErr) {
			log.Printf("[image-pool] account_id=%d 保存预检额度失败: %v", account.ID, syncErr)
		}
		return
	}
	if image && (isImageUploadLimited(err) || isImageResultTimeout(err)) {
		if updateErr := s.store.recordImageCooldown(account, err, time.Now(), location); updateErr != nil {
			log.Printf("[image-pool] account_id=%d 保存冷却状态失败: %v", account.ID, updateErr)
		}
		return
	}
	if !image && isAutoConversationModelNotFound(err, model) {
		reason = reasonModel
	}
	var probeID int64
	updateErr := s.updateAccountState(account, func(accounts []Account) []Account {
		for i := range accounts {
			a := &accounts[i]
			if !sameAccountSession(*a, account) || a.Status.protected() || a.ImportPendingStatus != account.ImportPendingStatus {
				continue
			}
			if isPreflight && preflight.exhausted != nil {
				// This was a successful quota check, not a rejected generation.
				// A newer refresh or concurrent account change takes precedence.
				if a.Status.available() && a.Status == account.Status && a.StatusReason == account.StatusReason &&
					a.QuotaCheckedAt == account.QuotaCheckedAt && a.Quota == account.Quota &&
					a.ImageQuotaUnknown == account.ImageQuotaUnknown && ptrString(a.RateLimitedAt) == ptrString(account.RateLimitedAt) {
					mergeRefreshedAccount(a, *preflight.exhausted)
				}
				return accounts
			}
			// Count the failed call once, independently of account health.
			// No quota, consecutive-failure or status change for setup denials.
			if accessDenied || (image && isImageTextReplyFailure(err) && !isImageBlockedReply(err)) {
				applyAccountFailure(a, err, "", now, location)
				return accounts
			}
			if diagnosticOnly {
				a.LastError, a.LastErrorAt = accountFailureReason(err), now
				return accounts
			}
			a.ConsecutiveFailures++
			changed := applyAccountFailure(a, err, reason, now, location)
			if changed && ((a.Status == AccountLimited && s.cfg.AutoRemoveRateLimitedAccounts) ||
				(reason == reasonAuth && s.cfg.AutoRemoveInvalidAccounts && !isPreflight)) {
				return append(accounts[:i], accounts[i+1:]...)
			}
			if changed && reason == reasonQuota && a.ImportPendingStatus == "" {
				probeID = a.ID
			}
			return accounts
		}
		return accounts
	})
	if updateErr != nil {
		log.Printf("[account-pool] account_id=%d 保存账号状态失败: %v", account.ID, updateErr)
		return
	}
	if probeID > 0 {
		s.enqueueQuotaProbe(quotaProbe{id: probeID})
	}
}

func applyAccountFailureState(account *Account, err error, now string) {
	applyAccountFailure(account, err, accountErrorReason(err), now, nil)
}

// Both call outcomes and management actions use this transition. A temporary
// limit cannot clear an authorization hold, and only explicit deactivation
// supersedes a pending identity check.
func applyAccountFailure(account *Account, err error, reason AccountStatusReason, now string, location *time.Location) bool {
	if err == nil || errors.Is(err, context.Canceled) || account.Status.protected() {
		return false
	}
	statsAt, parseErr := parseAccountTime(now)
	if parseErr != nil {
		statsAt = time.Now()
	}
	advanceAccountWindowStats(account, statsAt)
	account.Fail++
	account.WindowFail++
	account.LastUsedAt = &now
	account.LastError, account.LastErrorAt = reason.label(), now
	if account.LastError == "" {
		account.LastError = accountFailureReason(err)
	}
	status := reason.status()
	if status == "" || (account.Status == AccountAbnormal && status == AccountLimited) ||
		(account.StatusReason == reasonIdentity && reason != reasonDeactivated) {
		return false
	}
	account.Status, account.StatusReason = status, reason
	switch reason {
	case reasonDeactivated, reasonAuth, reasonOAuthClient:
		account.Quota = 0
	case reasonRate, reasonQuota:
		if reason == reasonQuota {
			account.Quota, account.ImageQuotaUnknown = 0, false
		}
		reset := statsAt.UTC().Add(rateLimitRestoreDelayAt(err, statsAt, location)).Format(time.RFC3339)
		account.RestoreAt = &reset
		account.RateLimitResetAt = &reset
		account.RateLimitedAt = &now
	}
	return true
}

func (s *Server) updateAccountState(account Account, mutate func([]Account) []Account) error {
	return s.store.updateObservedAccount(account, mutate)
}
