package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

type registerRequestDiagnosticError struct {
	cause   error
	message string
}

func (e *registerRequestDiagnosticError) Error() string { return e.message }
func (e *registerRequestDiagnosticError) Unwrap() error { return e.cause }

// Keep session parameters out of errors while preserving the transport cause.
func registerPageRequestError(err error, target, operation string) error {
	message := strings.ReplaceAll(err.Error(), target, safeURLForLog(target))
	var requestErr *url.Error
	if errors.As(err, &requestErr) && requestErr.URL != "" {
		message = strings.ReplaceAll(message, requestErr.URL, safeURLForLog(requestErr.URL))
	}
	return &registerRequestDiagnosticError{cause: err, message: operation + ": " + message}
}

type registrationHTTPFailure struct {
	status int
	code   string
	detail string
}

func (e *registrationHTTPFailure) Error() string { return e.detail }

func registerHTTPError(method, rawURL string, status int, body string) error {
	code, _ := accountResponseFields(body)
	return &registrationHTTPFailure{status, code, registerHTTPErrorDetail(method, rawURL, status, body).Error()}
}

func registerHTTPErrorDetail(method, rawURL string, status int, body string) error {
	body = strings.TrimSpace(body)
	lower := strings.ToLower(body)
	detail := body
	if len(detail) > 1200 {
		detail = detail[:1200]
	}
	if code, message, typ := registerOpenAIErrorFields(body); code != "" || message != "" {
		summary := []string{}
		if code != "" {
			summary = append(summary, "code="+code)
		}
		if typ != "" {
			summary = append(summary, "type="+typ)
		}
		if message != "" {
			summary = append(summary, "message="+message)
		}
		if code == "invalid_auth_step" {
			summary = append(summary, "hint=授权会话步骤与注册请求不匹配，请核对授权页最终路径和当前会话")
		}
		return fmt.Errorf("%s %s failed: status=%d %s body=%s", method, rawURL, status, strings.Join(summary, " "), detail)
	}
	switch {
	case status == 429:
		return fmt.Errorf("%s %s failed: status=%d", method, rawURL, status)
	case isRegisterCloudflareChallenge(status, lower):
		return fmt.Errorf("%s %s failed: 被 Cloudflare 拦截，请更换 IP/代理或配置 clearance 后重试: status=%d body=%s", method, rawURL, status, detail)
	case strings.Contains(body, "Failed to create account. Please try again."):
		return fmt.Errorf("%s %s failed: 创建账号失败，邮箱域名很可能因滥用被封禁，请更换邮箱域名: status=%d body=%s", method, rawURL, status, detail)
	default:
		return fmt.Errorf("%s %s failed: status=%d body=%s", method, rawURL, status, detail)
	}
}

func registerOpenAIErrorFields(body string) (string, string, string) {
	body = strings.TrimSpace(body)
	if body == "" || !json.Valid([]byte(body)) {
		return "", "", ""
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		return "", "", ""
	}
	errObj, _ := payload["error"].(map[string]any)
	if errObj == nil {
		return "", "", ""
	}
	return strings.TrimSpace(strAny(errObj["code"], "")),
		strings.TrimSpace(strAny(errObj["message"], "")),
		strings.TrimSpace(strAny(errObj["type"], ""))
}

func shouldDisableRegisterCurlImpersonate(err error) bool {
	if err == nil {
		return false
	}
	var startup *curlStartupError
	if errors.As(err, &startup) {
		return true
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "abort trap") ||
		strings.Contains(text, "libidn2") ||
		strings.Contains(text, "error while loading shared libraries") ||
		strings.Contains(text, "executable file not found") ||
		strings.Contains(text, "exec format error")
}

func isRegisterCloudflareChallenge(status int, lowerBody string) bool {
	if status != 403 && status != 503 {
		return false
	}
	return strings.Contains(lowerBody, "<title>just a moment") ||
		strings.Contains(lowerBody, "<title>attention required! | cloudflare") ||
		strings.Contains(lowerBody, "cf-chl-") ||
		strings.Contains(lowerBody, "__cf_chl_") ||
		strings.Contains(lowerBody, "cf-browser-verification")
}
