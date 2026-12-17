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

const imageGatewayTimeoutMessage = "网关超时，请稍后重试"

var errNoImageGenerated = errors.New("upstream returned no image")
var errImageToolNotInvoked = errors.New("上游未调用生图工具，请稍后重试")

// A definitive preflight rejection is safe to retry on another account.
// No image request has been submitted yet.
type imagePreflightError struct {
	reason    AccountStatusReason
	cause     error
	exhausted *Account
}

func (e *imagePreflightError) Error() string { return "生图账号预检失败：" + e.reason.label() }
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

type imageTextReplyError struct{ message string }

func (e *imageTextReplyError) Error() string {
	return "非常抱歉，生成的图片可能违反了关于与第三方内容相似性的防护限制。如果你认为此判断有误，请重试或修改提示语。"
}

func imageTextReplyFailure(message string) error {
	message = cleanImageMessage(message)
	if isImageQuotaMessage(message) {
		return errors.New(message)
	}
	return &imageTextReplyError{message: message}
}

func isImageTextReplyFailure(err error) bool {
	var textErr *imageTextReplyError
	return errors.Is(err, errImageToolNotInvoked) || errors.As(err, &textErr)
}

type imageGenerationAPIError struct {
	Status  int    `json:"-"`
	Timeout bool   `json:"-"`
	Message string `json:"message"`
	Type    string `json:"type"`
	Param   any    `json:"param"`
	Code    string `json:"code"`
}

func imageEditInputErrorDetails(err error) imageGenerationAPIError {
	detail := imageGenerationAPIError{
		Status:  http.StatusBadRequest,
		Message: err.Error(),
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
		var fetchErr *imageURLFetchError
		if errors.As(err, &fetchErr) {
			detail.Code = "image_url_fetch_failed"
			detail.Message = "参考图下载失败"
		}
	}
	return detail
}

func isImagePrepareRejection(err error) bool {
	var upstreamError *upstreamStatusError
	return errors.As(err, &upstreamError) &&
		upstreamError.Path == "/backend-api/f/conversation/prepare" &&
		(upstreamError.StatusCode == http.StatusBadRequest || upstreamError.StatusCode == http.StatusUnprocessableEntity)
}

func imageGenerationErrorDetails(err error) imageGenerationAPIError {
	detail := imageGenerationAPIError{
		Status:  http.StatusBadGateway,
		Message: "The image generation request failed. Please try again later.",
		Type:    "server_error",
		Code:    "upstream_error",
	}
	if err == nil {
		return detail
	}
	var timeout *imageTimeoutError
	if errors.As(err, &timeout) {
		detail.Code, detail.Message, detail.Timeout = timeout.code, imageGatewayTimeoutMessage, true
		return detail
	}
	detail.Message = err.Error()
	if errors.Is(err, errImageToolNotInvoked) {
		detail.Code = "image_tool_not_invoked"
		detail.Message = errImageToolNotInvoked.Error()
		return detail
	}
	if isImagePrepareRejection(err) {
		detail.Status = http.StatusUnprocessableEntity
		detail.Type = "invalid_request_error"
		detail.Code = "upstream_prepare_rejected"
		detail.Message = "The upstream rejected the conversation preparation request. Try again with fewer reference images, or retry later."
		return detail
	}
	message := strings.ToLower(err.Error())
	if isImageQuotaMessage(message) || strings.Contains(message, "图片额度") ||
		(strings.Contains(message, "no available") && strings.Contains(message, "image quota")) {
		detail.Status = http.StatusTooManyRequests
		detail.Type = "insufficient_quota"
		detail.Code = "insufficient_quota"
		detail.Message = "no available image quota"
		return detail
	}
	if isImageTextReplyFailure(err) || strings.Contains(message, "content policy") ||
		strings.Contains(message, "content_policy") || strings.Contains(message, "safety policy") {
		detail.Status = http.StatusBadRequest
		detail.Type = "invalid_request_error"
		detail.Code = "content_policy_violation"
	}
	var networkError net.Error
	var upstreamError *upstreamStatusError
	if detail.Code == "upstream_error" && (errors.Is(err, context.DeadlineExceeded) ||
		strings.Contains(message, "context deadline exceeded") || strings.Contains(message, "i/o timeout") ||
		strings.Contains(message, "timed out") ||
		(errors.As(err, &networkError) && networkError.Timeout()) ||
		(errors.As(err, &upstreamError) && upstreamError.StatusCode == http.StatusGatewayTimeout)) {
		detail.Message = imageGatewayTimeoutMessage
		detail.Timeout = true
		return detail
	}
	// Keep upstream routes and response bodies out of the public error message.
	// The original error remains available to the call log and retry logic.
	if strings.Contains(message, "backend-api/") || strings.Contains(message, "status=") ||
		strings.Contains(message, "body=") || strings.Contains(message, "chatgpt.com") ||
		strings.Contains(message, "upstreamhttperror") {
		detail.Message = "The image generation request failed. Please try again later."
	}
	return detail
}

func imageGenerationErrorStatus(err error) int {
	return imageGenerationErrorDetails(err).Status
}

func writeImageGenerationError(w http.ResponseWriter, err error) {
	detail := imageGenerationErrorDetails(err)
	body := map[string]any{"error": detail}
	if detail.Timeout {
		body["message"] = detail.Message
	}
	writeJSON(w, detail.Status, body)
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
