package app

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
)

var errNoImageGenerated = errors.New("upstream returned no image")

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
	return errors.As(err, &textErr)
}

type imageGenerationAPIError struct {
	Status  int    `json:"-"`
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
	detail.Message = err.Error()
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
		detail.Message = "上游图像结果获取超时，请稍后重试"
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
	writeJSON(w, detail.Status, map[string]any{"error": detail})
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
