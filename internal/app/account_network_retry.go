package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"syscall"
	"time"
)

const accountNetworkMaxAttempts = 3

type accountNetworkRetryExhaustedError struct{ cause error }

func (e *accountNetworkRetryExhaustedError) Error() string {
	return fmt.Sprintf("网络连接失败（已尝试 %d 次）: %v", accountNetworkMaxAttempts, e.cause)
}
func (e *accountNetworkRetryExhaustedError) Unwrap() error { return e.cause }

// Only transport failures are eligible here. HTTP responses, OTP waits and
// authorization errors must retain their own handling.
func isAccountTransportError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var status *upstreamStatusError
	var exhausted *accountNetworkRetryExhaustedError
	if errors.As(err, &status) || errors.As(err, &exhausted) {
		return false
	}
	text := strings.ToLower(err.Error())
	if strings.Contains(text, "failed: status=") || strings.Contains(text, "http 4") || strings.Contains(text, "http 5") {
		return false
	}
	for _, target := range []error{io.EOF, io.ErrUnexpectedEOF, syscall.ECONNRESET, syscall.ECONNREFUSED, syscall.EPIPE, context.DeadlineExceeded} {
		if errors.Is(err, target) {
			return true
		}
	}
	var networkError net.Error
	if errors.As(err, &networkError) && networkError.Timeout() {
		return true
	}
	// External curl/Chrome transports return text rather than net.Error.
	for _, marker := range []string{
		"connection reset by peer", "connection refused", "broken pipe",
		"unexpected eof", ": eof", "tls handshake timeout", "i/o timeout",
		"proxy connect aborted", "connection to proxy closed",
		"ssl_connect: ssl_error_syscall",
		"net::err_connection_reset", "net::err_connection_closed",
		"net::err_connection_timed_out", "net::err_proxy_connection_failed",
		"net::err_socks_connection_failed",
		"net::err_tunnel_connection_failed", "net::err_timed_out",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// Callers must limit action to a read or a browser startup before any writes.
// Never use this helper to replay an entire authorization/password/MFA flow.
func runAccountNetworkRetry(ctx context.Context, operation string, action func() error, retryable func(error) bool, prepare func(context.Context) error) error {
	if retryable == nil {
		retryable = isAccountTransportError
	}
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := action()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !retryable(err) {
			return err
		}
		if attempt >= accountNetworkMaxAttempts {
			return &accountNetworkRetryExhaustedError{cause: err}
		}
		delay := time.Duration(attempt) * time.Second
		message := fmt.Sprintf("%s连接中断，%d 秒后重试（第 %d/%d 次）", operation, attempt, attempt+1, accountNetworkMaxAttempts)
		reportAccountRepairProgress(ctx, message)
		traceLogf(ctx, "│  ├─ account network retry operation=%s attempt=%d/%d delay=%s", operation, attempt+1, accountNetworkMaxAttempts, delay)
		if !sleepContext(ctx, delay) {
			return ctx.Err()
		}
		if prepare != nil {
			if prepareErr := prepare(ctx); prepareErr != nil {
				return fmt.Errorf("%s重试准备失败: %w", operation, prepareErr)
			}
		}
	}
}

// Switch only the task's transport; preserve its cookies, password acceptance
// hook and saved account assignment. Ordinary refreshes retain their route.
func (s *registerService) accountNetworkRetryProxy(session *registerSession) func(context.Context) error {
	attempted := map[string]bool{session.proxyRoute.URL: true}
	return func(ctx context.Context) error {
		cfg := s.snapshot()
		if session.proxyRoute.lease != nil {
			cfg.ProxyAPI = session.proxyRoute.lease.config
		}
		var next proxyRoute
		var err error
		if cfg.ProxyAPI.Enabled {
			reportAccountRepairProgress(ctx, "网络连接失败，重新获取住宅代理")
			if normalizeRegisterProxyAPI(cfg.ProxyAPI).Mode == "api" {
				if err := s.rotateRegisterProxyLease(ctx, session, cfg); err != nil {
					return err
				}
				reportAccountRepairProgress(ctx, "已切换到不同的独占住宅出口，重试当前步骤")
				return nil
			}
			next, err = s.resolveRegisterTaskProxy(ctx, cfg)
		} else {
			ref := cfg.Proxy
			if selected, ok := ctx.Value(accountRepairProxyKey{}).(accountRepairProxy); ok {
				ref = selected.ref
			}
			next, err = s.nextRegisterMFAProxy(ref, session.proxyRoute, attempted)
		}
		if err != nil {
			return err
		}
		if next.URL == "" {
			session.client.CloseIdleConnections()
			return nil
		}
		if err := session.switchRegisterProxy(next.URL); err != nil {
			return err
		}
		session.proxyRoute = next
		attempted[next.URL] = true
		reportAccountRepairProgress(ctx, "已更新任务代理连接，重试当前步骤")
		return nil
	}
}
