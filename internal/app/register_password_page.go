package app

import (
	"context"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
)

func (s *registerSession) visitRegisterPasswordPage(ctx context.Context, target string) error {
	// A refusal on this navigation must stop the task, without replaying the
	// request or changing its proxy.
	ctx = context.WithValue(ctx, registerNoRedirectKey{}, true)
	headers := s.registerAuthPageHeaders(registerAuthBase + "/email-verification")
	resp, err := s.doBytesOnce(ctx, http.MethodGet, target, headers, nil, nil)
	if err != nil {
		// Transport errors may include the full URL and its session parameters.
		return &registerRequestDiagnosticError{cause: err, message: "无法读取密码注册页"}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return registerPasswordStepUnavailableError{message: fmt.Sprintf("密码注册页未通过检查（HTTP %d）", resp.StatusCode)}
	}
	if resp.Request == nil || resp.Request.URL == nil {
		return registerPasswordStepUnavailableError{message: "无法确认密码注册页的最终地址"}
	}
	page := resp.Request.URL
	if page.Scheme != "https" || page.Host != "auth.openai.com" || page.Path != "/create-account/password" {
		return registerPasswordStepUnavailableError{message: "页面未停留在预期的密码注册地址"}
	}
	if strings.EqualFold(resp.Header.Get("Cf-Mitigated"), "challenge") {
		return registerPasswordStepUnavailableError{message: "密码注册页返回访问验证"}
	}

	prefix, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil {
		return &registerRequestDiagnosticError{cause: err, message: "无法读取密码注册页"}
	}
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = http.DetectContentType(prefix)
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil || len(prefix) == 0 || (mediaType != "text/html" && mediaType != "application/xhtml+xml") {
		return registerPasswordStepUnavailableError{message: "密码注册地址未返回 HTML 页面"}
	}
	// Some access controls serve an HTML block document with status 200.
	document := strings.ToLower(string(prefix))
	if isRegisterCloudflareChallengeDocument(document) ||
		strings.Contains(document, "<title>access denied") ||
		strings.Contains(document, "<title>forbidden") {
		return registerPasswordStepUnavailableError{message: "密码注册页返回访问拒绝"}
	}
	// Browser scripts may render the form after loading the document. The
	// password submission response remains the confirmation of acceptance.
	return nil
}
