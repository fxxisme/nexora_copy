package app

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// A CONNECT rejection belongs to the proxy, not the destination HTTP service.
type proxyTransportError struct {
	StatusCode int
	message    string
	cause      error
}

func (e *proxyTransportError) Error() string { return e.message }
func (e *proxyTransportError) Unwrap() error { return e.cause }

func proxyTunnelRejection(status int, cause error) error {
	message := fmt.Sprintf("代理服务器拒绝建立 CONNECT 隧道（HTTP %d）", status)
	switch status {
	case 403:
		message += "，请检查代理账号权限、IP 白名单和套餐限制"
	case 407:
		message = "代理认证失败（HTTP 407），请检查代理用户名和密码"
	}
	return &proxyTransportError{StatusCode: status, message: message, cause: cause}
}

var proxyConnectStatusPattern = regexp.MustCompile(`(?i)(?:CONNECT tunnel failed, response |Proxy responded with non 200 code: )([1-5][0-9]{2})\b`)

func diagnoseProxyTransportError(err error, proxyURL string) error {
	if err == nil {
		return nil
	}
	var classified *proxyTransportError
	if strings.TrimSpace(proxyURL) == "" || errors.As(err, &classified) {
		return redactProxyTransportError(err, proxyURL)
	}
	if match := proxyConnectStatusPattern.FindStringSubmatch(err.Error()); len(match) == 2 {
		status, _ := strconv.Atoi(match[1])
		return proxyTunnelRejection(status, err)
	}
	parsed, parseErr := url.Parse(proxyURL)
	if parseErr == nil && (parsed.Scheme == "socks" || parsed.Scheme == "socks5" || parsed.Scheme == "socks5h") {
		lower := strings.ToLower(err.Error())
		// 72 is ASCII 'H': an HTTP response was read as a SOCKS5 handshake.
		if strings.Contains(lower, "unexpected protocol version 72") {
			return &proxyTransportError{
				message: "代理协议不匹配：当前配置为 SOCKS5，但该端口返回 HTTP 响应；请核对供应商提供的协议和端口，HTTP 代理请使用 http://",
				cause:   err,
			}
		}
		if strings.Contains(lower, "invalid version in initial socks5 response") {
			return &proxyTransportError{
				message: "SOCKS5 代理握手失败：网关返回的版本无效，请核对该端口支持的协议和代理访问权限",
				cause:   err,
			}
		}
	}
	return redactProxyTransportError(err, proxyURL)
}
