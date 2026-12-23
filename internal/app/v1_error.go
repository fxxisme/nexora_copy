package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
)

var (
	publicErrorURLPattern    = regexp.MustCompile(`(?i)\b(?:https?|socks5h?|wss?)://[^\s"'<>]+`)
	publicErrorSecretPattern = regexp.MustCompile(`(?i)\b(authorization|proxy-authorization|password|passwd|token|secret|api[_-]?key)\s*[:=]\s*[^\s,;]+`)
	publicErrorBearerPattern = regexp.MustCompile(`(?i)\bbearer\s+[a-z0-9._~+/=-]+`)
)

// Only public copy belongs here. Causes, URLs, account state and upstream
// response bodies stay in the call log, never in a compatibility field.
type v1ErrorDetail struct {
	Status  int    `json:"-"`
	Timeout bool   `json:"-"`
	Message string `json:"message"`
	Type    string `json:"type"`
	Param   any    `json:"param"`
	Code    string `json:"code"`
}

func (d v1ErrorDetail) payload() map[string]any {
	return map[string]any{"message": d.Message, "error": d}
}

func (d v1ErrorDetail) write(w http.ResponseWriter) {
	writeJSON(w, d.Status, d.payload())
}

const (
	publicContentRejected = "请求内容未通过审核，请修改后重试"
	publicInvalidInput    = "请求内容格式有误，请检查消息和附件"
	publicTextFailed      = "请求失败，请稍后重试"
)

var (
	v1InvalidJSON       = v1ErrorDetail{Status: 400, Type: "invalid_request_error", Code: "invalid_json", Message: "请求体不是有效的 JSON"}
	v1MissingPrompt     = v1ErrorDetail{Status: 400, Type: "invalid_request_error", Code: "missing_prompt", Param: "prompt", Message: "请提供提示词"}
	v1MissingInput      = v1ErrorDetail{Status: 400, Type: "invalid_request_error", Code: "missing_input", Param: "input", Message: "请提供输入文本"}
	v1InvalidInput      = v1ErrorDetail{Status: 400, Type: "invalid_request_error", Code: "invalid_input", Message: publicInvalidInput}
	v1ContentRejected   = v1ErrorDetail{Status: 400, Type: "invalid_request_error", Code: "content_policy_violation", Message: publicContentRejected}
	v1InvalidKey        = v1ErrorDetail{Status: 401, Type: "authentication_error", Code: "invalid_api_key", Message: "API 密钥无效或已失效"}
	v1ImageQuota        = v1ErrorDetail{Status: http.StatusTooManyRequests, Type: "insufficient_quota", Code: "insufficient_quota", Message: "画图额度不足"}
	v1ChatQuota         = v1ErrorDetail{Status: http.StatusTooManyRequests, Type: "insufficient_quota", Code: "insufficient_quota", Message: "对话额度不足"}
	v1NotFound          = v1ErrorDetail{Status: 404, Type: "not_found_error", Code: "not_found", Message: "请求的接口不存在"}
	v1InvalidToolChoice = v1ErrorDetail{Status: 422, Type: "invalid_tool_choice", Code: "invalid_tool_choice", Param: "tool_choice", Message: "未能按要求调用工具，请检查 tool_choice 或重试"}
	v1Unavailable       = v1ErrorDetail{Status: 503, Type: "server_error", Code: "service_unavailable", Message: "服务暂时不可用，请稍后重试"}
)

// Authentication and JSON decoding are shared with the management API.
func writeSharedRequestError(w http.ResponseWriter, r *http.Request, d v1ErrorDetail, managementMessage string) {
	if !strings.HasPrefix(r.URL.Path, "/v1/") {
		writeErr(w, d.Status, managementMessage)
		return
	}
	writeV1RequestError(w, r, d)
}

func writeV1RequestError(w http.ResponseWriter, r *http.Request, d v1ErrorDetail) {
	body := d.payload()
	// Older clients read detail.error for authentication and validation.
	body["detail"] = map[string]string{"error": d.Message}
	if r.URL.Path == "/v1/messages" {
		body["type"] = "error"
	}
	writeJSON(w, d.Status, body)
}

func textErrorDetails(err error) v1ErrorDetail {
	if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "context deadline exceeded") {
		return v1ErrorDetail{Status: 504, Type: "upstream_error", Code: "request_timeout", Message: "请求超时，请稍后重试", Timeout: true}
	}
	if strings.Contains(strings.ToLower(err.Error()), "no available text account") {
		return v1Unavailable
	}
	detail := v1ErrorDetail{Status: 502, Type: "upstream_error", Code: "upstream_error", Message: publicTextFailed}
	var upstream *upstreamStatusError
	if errors.As(err, &upstream) && upstream.StatusCode >= 500 {
		if upstream.StatusCode == http.StatusGatewayTimeout {
			detail.Status, detail.Code, detail.Timeout = http.StatusGatewayTimeout, "request_timeout", true
		}
		if message := publicUpstreamErrorMessage(upstream.Body); message != "" {
			detail.Message = message
		}
	}
	return detail
}

// Only a JSON message field is eligible for client display. Raw response
// bodies can contain HTML, URLs, credentials, or internal diagnostics.
func publicUpstreamErrorMessage(body string) string {
	var payload map[string]any
	if json.Unmarshal([]byte(body), &payload) != nil {
		return ""
	}
	_, message := accountResponseFields(body)
	return sanitizePublicMessage(message)
}

func sanitizePublicMessage(message string) string {
	message = strings.TrimSpace(message)
	if message == "" {
		return ""
	}
	message = strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\n' && r != '\t' || r == 0x7f {
			return ' '
		}
		return r
	}, message)
	message = publicErrorURLPattern.ReplaceAllString(message, "[地址已隐藏]")
	message = publicErrorBearerPattern.ReplaceAllString(message, "Bearer [凭据已隐藏]")
	message = publicErrorSecretPattern.ReplaceAllString(message, "$1=[凭据已隐藏]")
	return truncateText(strings.Join(strings.Fields(message), " "), 320)
}

func (d v1ErrorDetail) messagesPayload() map[string]any {
	body := d.payload()
	body["type"] = "error"
	return body
}
