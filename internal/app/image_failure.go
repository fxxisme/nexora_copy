package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	imageGatewayTimeoutMessage = "网关超时，请稍后重试"
	publicImageFailed          = "图片生成失败，请稍后重试"
	publicImageQuota           = "图片生成额度不足，请在额度恢复后重试"
	imageSimilarityMessage     = "非常抱歉，生成的图片可能违反了关于与第三方内容相似性的防护限制。如果你认为此判断有误，请重试或修改提示语。"
	publicImageRateLimit       = "生图请求过于频繁，请稍后重试"
	publicUploadRateLimit      = "参考图上传限流，请稍后重试"
	publicImageRejected        = "未能生成图片，请调整提示词或参考图后重试"
	publicImagePrepareRejected = "无法处理当前请求，请减少参考图数量或稍后重试"
)

var errNoImageGenerated = errors.New("upstream returned no image")
var errImageToolNotInvoked = errors.New("上游未调用生图工具，请稍后重试")
var errImageParametersOnly = fmt.Errorf("仅返回生图参数: %w", errImageToolNotInvoked)

// A definitive preflight rejection is safe to retry on another account.
// No image request has been submitted yet.
type imagePreflightError struct {
	reason        AccountStatusReason
	cause         error
	exhausted     *Account
	localDecision bool // A lease or quota check must not count as an upstream rejection.
}

func (e *imagePreflightError) Error() string {
	if e.reason == "" {
		return "生图账号预检失败"
	}
	return "生图账号预检失败：" + e.reason.label()
}
func (e *imagePreflightError) Unwrap() error { return e.cause }

// Keep the cause for cancellation, retry and account health checks. Only the
// stage description is safe to expose to clients and store in task errors.
type imageTimeoutError struct {
	code, message string
	cause         error
}

func (e *imageTimeoutError) Error() string { return e.message }
func (e *imageTimeoutError) Unwrap() error { return e.cause }

func imageDeadline(err error, code, stage string) error {
	var timeout *imageTimeoutError
	if !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) {
		return err
	}
	return &imageTimeoutError{code: code, message: stage + "超时，请稍后重试", cause: err}
}

func imageQueueDeadline(err error, code, stage string, started time.Time) error {
	if !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	// Report only the time spent waiting at this stage.
	elapsed := time.Since(started)
	wait := fmt.Sprintf("%d 毫秒", elapsed.Milliseconds())
	if elapsed >= time.Second {
		wait = fmt.Sprintf("%d 秒", int64(elapsed.Round(time.Second)/time.Second))
	}
	return &imageTimeoutError{code: code, message: stage + "超时（已等待 " + wait + "），请稍后重试", cause: err}
}

type imageTextReplyError struct {
	message string
	kind    imageReplyKind
}

func (e *imageTextReplyError) Error() string {
	switch e.kind {
	case replyPolicy:
		return publicImageRejected
	case replyQuota, replyRate:
		// The account cooldown parser needs the reset time in the reply.
		return cleanImageMessage(e.message)
	}
	return publicImageFailed
}

func imageBlockedReply(message string) error {
	return &imageTextReplyError{message: strings.TrimSpace(message), kind: replyPolicy}
}

func isImageBlockedReply(err error) bool {
	return imageReplyOf(err) == replyPolicy
}

func imageTextReplyFailure(message string) error {
	message = strings.TrimSpace(message)
	return &imageTextReplyError{message: message, kind: classifyImageReply(message)}
}

func isImageTextReplyFailure(err error) bool {
	kind := imageReplyOf(err)
	return errors.Is(err, errImageToolNotInvoked) || (kind != "" && !kind.limit())
}

func imageEditInputErrorDetails(err error) v1ErrorDetail {
	detail := v1ErrorDetail{
		Status:  http.StatusBadRequest,
		Message: "图片编辑参数有误，请检查提示词和参考图",
		Type:    "invalid_request_error",
		Code:    "invalid_image_input",
	}
	var inputErr *imageURLInputError
	if errors.As(err, &inputErr) {
		detail.Param = "image_url"
		if inputErr.index == 0 {
			detail.Param = "markup"
		}
		detail.Code = "invalid_image_url"
		detail.Message = "图片链接无效，请提供可公开访问的图片链接"
		var fetchErr *imageURLFetchError
		if errors.As(err, &fetchErr) {
			detail.Code = "image_url_fetch_failed"
			detail.Message = "参考图下载失败"
		}
		return detail
	}
	// Match known validation failures only; wrapped I/O errors may contain
	// temporary file paths or transport details.
	switch err.Error() {
	case "prompt is required":
		detail.Param, detail.Message = "prompt", v1MissingPrompt.Message
	case "image file or image_url is required", "image file is required":
		detail.Param, detail.Message = "image", "请提供参考图"
	case "n must be an integer", "n must be between 1 and 4":
		detail.Param, detail.Message = "n", "n 必须是 1 到 4 之间的整数"
	case "mask is not supported by the ChatGPT Web image route", "markup and mask cannot be combined":
		detail.Param, detail.Message = "mask", "暂不支持 mask，请使用 markup 标注参考图"
	case "content-type must be multipart/form-data or application/json":
		detail.Message = "请使用 multipart/form-data 或 application/json 提交图片"
	case "invalid JSON body", "JSON body must be an object":
		detail.Message = v1InvalidJSON.Message
	case "invalid base64 image data", "invalid data image URL":
		detail.Param, detail.Message = "image", "参考图编码无效，请检查图片数据"
	}
	return detail
}

func isImagePrepareRejection(err error) bool {
	var upstreamError *upstreamStatusError
	return errors.As(err, &upstreamError) &&
		upstreamError.Path == "/backend-api/f/conversation/prepare" &&
		(upstreamError.StatusCode == http.StatusBadRequest || upstreamError.StatusCode == http.StatusUnprocessableEntity)
}

func imageGenerationErrorDetails(err error) v1ErrorDetail {
	detail := classifyImageGenerationError(err)
	// Keep public error codes stable and leave upstream diagnoses in logs.
	switch detail.Code {
	case "upstream_image_technical_error", "upstream_image_tool_failed":
		detail.Code = "upstream_image_task_error"
	}
	return detail
}

func imageQuotaFailure() v1ErrorDetail {
	return v1ErrorDetail{
		Status: http.StatusTooManyRequests, Type: "insufficient_quota",
		Code: "insufficient_quota", Message: publicImageQuota,
	}
}

func imageRateFailure() v1ErrorDetail {
	return v1ErrorDetail{Status: http.StatusTooManyRequests, Type: "rate_limit_error", Code: "rate_limit_exceeded", Message: publicImageRateLimit}
}

func imagePolicyFailure() v1ErrorDetail {
	return v1ErrorDetail{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "content_policy_violation", Message: publicImageRejected}
}

func classifyImageGenerationError(err error) v1ErrorDetail {
	detail := v1ErrorDetail{
		Status:  http.StatusBadGateway,
		Message: publicImageFailed,
		Type:    "server_error",
		Code:    "upstream_error",
	}
	if err == nil {
		return detail
	}
	if isImageUploadLimited(err) {
		detail.Status, detail.Type, detail.Code = http.StatusTooManyRequests, "rate_limit_error", "image_upload_rate_limited"
		detail.Message = publicUploadRateLimit
		return detail
	}
	var timeout *imageTimeoutError
	if errors.As(err, &timeout) {
		detail.Status, detail.Code, detail.Message, detail.Timeout = http.StatusGatewayTimeout, timeout.code, imageGatewayTimeoutMessage, true
		if strings.Contains(timeout.code, "queue_timeout") {
			detail.Status = http.StatusBadGateway
		}
		if message := publicUpstreamErrorMessage(upstreamErrorBody(err)); message != "" {
			detail.Message = message
		}
		return detail
	}
	var pool *imagePoolError
	if errors.As(err, &pool) && pool.code == imageAccountUnavailable {
		return v1Unavailable
	}
	var preflight *imagePreflightError
	if errors.As(err, &preflight) {
		switch preflight.reason {
		case reasonQuota:
			return imageQuotaFailure()
		case reasonRate:
			return imageRateFailure()
		default:
			// Account authorization and identity details are internal pool
			// decisions. They must not be exposed when every retry is spent.
			return detail
		}
	}
	if errors.Is(err, errImageToolNotInvoked) {
		detail.Code = "image_tool_not_invoked"
		return detail
	}
	if errors.Is(err, errNoImageGenerated) {
		detail.Code = "no_image_generated"
		return detail
	}
	switch imageReplyOf(err) {
	case replyQuota:
		return imageQuotaFailure()
	case replyRate:
		return imageRateFailure()
	case replyPolicy:
		return imagePolicyFailure()
	case replyToolFailed:
		detail.Code = "upstream_image_tool_failed"
		return detail
	case replyTechnical:
		detail.Code = "upstream_image_technical_error"
		return detail
	case replyText:
		detail.Code = "upstream_image_task_error"
		return detail
	}
	if isImagePrepareRejection(err) {
		detail.Status = http.StatusUnprocessableEntity
		detail.Type = "invalid_request_error"
		detail.Code = "upstream_prepare_rejected"
		detail.Message = publicImagePrepareRejected
		return detail
	}
	var upstreamError *upstreamStatusError
	if errors.As(err, &upstreamError) && upstreamError.StatusCode == http.StatusTooManyRequests {
		code, text := accountResponseFields(upstreamError.Body)
		if code == "insufficient_quota" || classifyImageReply(text) == replyQuota {
			return imageQuotaFailure()
		}
		return imageRateFailure()
	}
	if errors.As(err, &upstreamError) && upstreamError.StatusCode >= 500 {
		if upstreamError.StatusCode == http.StatusGatewayTimeout {
			detail.Status, detail.Timeout = http.StatusGatewayTimeout, true
			detail.Message = imageGatewayTimeoutMessage
		} else {
			detail.Status = http.StatusBadGateway
		}
		if message := publicUpstreamErrorMessage(upstreamError.Body); message != "" {
			detail.Message = message
		}
		return detail
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "content policy") || strings.Contains(message, "content_policy") || strings.Contains(message, "safety policy") {
		return imagePolicyFailure()
	}
	if isImageQuotaMessage(message) || strings.Contains(message, "图片额度") ||
		(strings.Contains(message, "no available") && strings.Contains(message, "image quota")) {
		return imageQuotaFailure()
	}
	var networkError net.Error
	if errors.Is(err, context.DeadlineExceeded) ||
		strings.Contains(message, "context deadline exceeded") || strings.Contains(message, "i/o timeout") ||
		strings.Contains(message, "timed out") ||
		(errors.As(err, &networkError) && networkError.Timeout()) ||
		(errors.As(err, &upstreamError) && upstreamError.StatusCode == http.StatusGatewayTimeout) {
		detail.Status = http.StatusGatewayTimeout
		detail.Message = imageGatewayTimeoutMessage
		detail.Timeout = true
	}
	return detail
}

func upstreamErrorBody(err error) string {
	var upstream *upstreamStatusError
	if errors.As(err, &upstream) {
		return upstream.Body
	}
	return ""
}

func imageGenerationErrorStatus(err error) int {
	return imageGenerationErrorDetails(err).Status
}

func writeImageGenerationError(w http.ResponseWriter, err error) {
	imageGenerationErrorDetails(err).write(w)
}

type imageDeliveryError struct{ cause error }

func (e *imageDeliveryError) Error() string { return "image download failed" }
func (e *imageDeliveryError) Unwrap() error { return e.cause }

type imageDownloadTransportError struct{ cause error }

func (e *imageDownloadTransportError) Error() string { return "download failed: connection error" }
func (e *imageDownloadTransportError) Unwrap() error { return e.cause }

func imageDownloadFailure(rawURL string, err error) error {
	if err == nil {
		return nil
	}
	parsed, parseErr := url.Parse(rawURL)
	if parseErr != nil || !parsed.IsAbs() || strings.EqualFold(parsed.Hostname(), "chatgpt.com") {
		return err
	}
	return &imageDeliveryError{cause: err}
}

func isImageDeliveryFailure(err error) bool {
	var deliveryErr *imageDeliveryError
	return errors.As(err, &deliveryErr)
}
