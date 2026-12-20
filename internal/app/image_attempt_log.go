package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"syscall"
)

// Management logs only. Never store a raw error, URL, account email, response
// body or token in the per-attempt history, even on a recovered request.
type imageAttemptFailure struct {
	Output     int    `json:"output"`
	Attempt    int    `json:"attempt"`
	AccountID  int64  `json:"account_id,omitempty"`
	Stage      string `json:"stage"`
	Phase      string `json:"phase"`
	Reason     string `json:"reason"`
	HTTPStatus int    `json:"http_status,omitempty"`
	Retry      string `json:"retry,omitempty"`
}

func recordImageAttemptFailure(ctx context.Context, err error, retry string) {
	m := imageTimingFrom(ctx)
	if m == nil || err == nil {
		return
	}
	attempt, _ := ctx.Value(imagePreflightKey{}).(imagePreflightAttempt)
	output, _ := ctx.Value(imageOutputNumberKey{}).(int)
	entry := imageAttemptFailure{
		Output: max(1, output), Attempt: max(1, attempt.number), AccountID: attempt.accountID,
		Stage: "generation", Phase: "unknown", Reason: imageAttemptReason(err), Retry: retry,
	}
	var status *upstreamStatusError
	var homepage *bootstrapResponseError
	if errors.As(err, &status) {
		entry.HTTPStatus = status.StatusCode
	} else if errors.As(err, &homepage) {
		entry.HTTPStatus = homepage.status
	} else if match := legacyStatusPattern.FindStringSubmatch(strings.ToLower(err.Error())); len(match) > 1 {
		entry.HTTPStatus, _ = strconv.Atoi(match[1])
	}
	var phase *imagePhaseError
	switch {
	case isImagePreflightFailure(err):
		entry.Stage, entry.Phase = "preflight", imageBeforeSubmit
		if status != nil {
			path, _, _ := strings.Cut(status.Path, "?")
			switch path {
			case accountMePath:
				entry.Stage = "preflight_me"
			case accountCheckPath:
				entry.Stage = "preflight_plan"
			case "/backend-api/conversation/init":
				entry.Stage = "preflight_quota"
			}
		}
	case isImageDeliveryFailure(err):
		entry.Stage, entry.Phase = "download", imageDownloading
	case errors.As(err, &phase):
		entry.Phase = phase.phase
		entry.Stage = firstNonEmpty(phase.step, phase.phase)
		if phase.step == "submit" {
			if phase.phase == imageBeforeSubmit {
				entry.Phase = "rejected"
			} else {
				entry.Phase = "unconfirmed"
			}
		}
	case isProxyConnectionFailure(err):
		entry.Stage, entry.Phase = "connection", imageBeforeSubmit
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// Bound large batches, preserving the last failure when the limit is hit.
	if len(m.failures) >= 128 {
		m.failures[len(m.failures)-1] = entry
		m.values["attempt_failures_omitted"]++
		return
	}
	m.failures = append(m.failures, entry)
}

func imageAttemptReason(err error) string {
	if denial := imageSetupDenial(err); denial != nil {
		return denial.accessReason
	}
	var status *upstreamStatusError
	var homepage *bootstrapResponseError
	var dns *net.DNSError
	var malformed *json.SyntaxError
	var timeout *imageTimeoutError
	switch {
	case errors.Is(err, context.Canceled):
		return "请求已取消"
	case errors.Is(err, errImageAccessCooldown):
		return errImageAccessCooldown.Error()
	case errors.As(err, &timeout):
		return timeout.message
	case isImageUploadLimited(err):
		return "参考图上传限流"
	case isImageDeliveryFailure(err), errors.Is(err, errImageStoragePUT), isProxyConnectionFailure(err):
		return accountFailureReason(err)
	case errors.As(err, &homepage):
		return homepage.reason()
	case errors.As(err, &status) && status.StatusCode == 403:
		if label := accountErrorReason(err).label(); label != "" {
			return label
		}
		return classifyForbidden(status.Body).label()
	case isUpstreamBlockErrorText(err):
		return "上游拒绝访问"
	case isTurnstileRequirementErrorText(err):
		return "上游要求额外验证"
	case errors.As(err, &dns):
		return "域名解析失败"
	case errors.As(err, &malformed):
		return "上游响应格式错误"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "上游连接提前关闭"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return "上游连接中断"
	case errors.As(err, &status) && status.StatusCode >= 500:
		return "上游服务暂不可用"
	case status == nil && imageTLSFailure(strings.ToLower(err.Error())):
		return "TLS 连接失败"
	}
	return accountFailureReason(err)
}
