package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os/exec"
	"strings"
	"sync/atomic"
)

// A failed dial/handshake can be retried even for POST, provided no HTTP
// headers have been written, including on any preceding redirect.
type registerRequestNotSentError struct{ cause error }

func (e *registerRequestNotSentError) Error() string { return e.cause.Error() }
func (e *registerRequestNotSentError) Unwrap() error { return e.cause }

// Some callers retry a complete read, including its body, with a fresh
// per-attempt deadline. Do not multiply that caller's retry budget here.
type registerRequestRetryManagedKey struct{}

func registerRequestWriteTrace(ctx context.Context) (context.Context, *atomic.Bool) {
	written := &atomic.Bool{}
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteHeaders: func() { written.Store(true) },
		WroteRequest: func(httptrace.WroteRequestInfo) { written.Store(true) },
	}), written
}

func registerDialFailedBeforeWrite(err error, written bool) error {
	if err == nil || written {
		return err
	}
	var operation *net.OpError
	if errors.As(err, &operation) {
		switch operation.Op {
		case "dial", "socks connect", "proxyconnect":
			return &registerRequestNotSentError{cause: err}
		}
	}
	return err
}

// Curl exit codes 5/6/7 mean resolving or opening the connection failed.
// Other network exits can occur after a POST has reached the upstream.
func registerCurlFailedBeforeWrite(err error) error {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		switch exit.ExitCode() {
		case 5, 6, 7:
			return &registerRequestNotSentError{cause: err}
		}
	}
	return err
}

func retryableRegisterRequestError(method string, err error) bool {
	var proxyError *proxyTransportError
	var exhausted *accountNetworkRetryExhaustedError
	if err == nil || errors.Is(err, context.Canceled) || errors.As(err, &proxyError) || errors.As(err, &exhausted) {
		return false
	}
	var notSent *registerRequestNotSentError
	if errors.As(err, &notSent) {
		return true
	}
	if !isAccountTransportError(err) {
		return false
	}
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	default:
		return false
	}
}

func (s *registerService) bindRegisterNetworkRetry(session *registerSession, index ...int) {
	if s == nil || session == nil {
		return
	}
	if len(index) > 0 && index[0] > 0 {
		session.networkRetryProgress = func(message string) {
			s.appendLog(fmt.Sprintf("[任务%d] %s", index[0], message), "yellow")
		}
	}
	if session.networkRetryProxy != nil {
		return
	}
	session.networkProxyRotationsRemaining = 2
	// Route metadata may be assigned by the caller after session creation.
	var prepare func(context.Context) error
	session.networkRetryProxy = func(ctx context.Context) error {
		// Proxy-group repairs already fail over in their coordinator, which
		// also records node health. Do not hide a group switch from it.
		if !s.snapshot().ProxyAPI.Enabled && session.proxyRoute.lease == nil {
			return nil
		}
		if prepare == nil {
			prepare = s.accountNetworkRetryProxy(session)
		}
		return prepare(ctx)
	}
}

// Retry only this request. Keep the same account/session and never restart
// registration, mailbox claiming, OTP polling or a completed password step.
func (s *registerSession) requestWithNetworkRetry(ctx context.Context, method, rawURL string, replayable bool, request func() (*http.Response, error)) (*http.Response, error) {
	if managed, _ := ctx.Value(registerRequestRetryManagedKey{}).(bool); managed {
		return request()
	}
	u, _ := url.Parse(rawURL)
	if u == nil || !replayable || (u.Hostname() != "auth.openai.com" && u.Hostname() != "chatgpt.com" && u.Hostname() != "sentinel.openai.com") {
		return request()
	}
	if _, ok := ctx.Value(accountRepairProgressKey{}).(func(string)); !ok && s.networkRetryProgress != nil {
		ctx = context.WithValue(ctx, accountRepairProgressKey{}, s.networkRetryProgress)
	}
	var response *http.Response
	retries := 0
	err := runAccountNetworkRetry(ctx, method+" "+u.Hostname()+u.Path, func() error {
		var err error
		response, err = request()
		if err != nil && response != nil {
			if response.Body != nil {
				response.Body.Close()
			}
			response = nil
		}
		return err
	}, func(err error) bool {
		return retryableRegisterRequestError(method, err)
	}, func(ctx context.Context) error {
		retries++
		s.client.CloseIdleConnections()
		// Every eligible retry changes the residential exit. Static/group
		// sessions retain their existing first-reconnect behavior.
		dynamicLease := s.proxyRoute.lease != nil
		if (dynamicLease || retries >= 2) && s.networkRetryProxy != nil && s.networkProxyRotationsRemaining > 0 {
			s.networkProxyRotationsRemaining--
			return s.networkRetryProxy(ctx)
		}
		if dynamicLease {
			return errors.New("住宅代理重试换 IP 次数已耗尽，保留当前进度")
		}
		return nil
	})
	return response, err
}

// Keep supplier credentials/URLs out of transport diagnostics.
func registerProxyAPIConnectionReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "请求超时"
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return "DNS 解析失败"
	}
	var network net.Error
	if errors.As(err, &network) && network.Timeout() {
		return "连接超时"
	}
	text := strings.ToLower(err.Error())
	for _, item := range []struct{ marker, label string }{
		{"connection reset", "连接被重置"},
		{"connection refused", "连接被拒绝"},
		{"eof", "连接提前关闭"},
		{"certificate", "TLS 证书校验失败"},
		{"tls", "TLS 握手失败"},
	} {
		if strings.Contains(text, item.marker) {
			return item.label
		}
	}
	return "网络传输错误"
}
