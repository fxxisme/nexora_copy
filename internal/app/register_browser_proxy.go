package app

import (
	"context"
	"errors"
	"net/url"
	"strings"
)

// Chrome must enter the same session-local relay as Go/curl. Passing the
// residential gateway directly bypasses the system proxy and its whitelist IP.
// Resolve again for each browser startup, after any task proxy rotation.
func (s *registerSession) registerBrowserProxyURL(ctx context.Context, fallback string) (string, error) {
	if s == nil {
		return "", errors.New("浏览器注册会话不存在")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := s.ensureRegisterProxyLease(ctx); err != nil {
		return "", err
	}
	selected := strings.TrimSpace(firstNonEmpty(s.proxyURL, s.proxyRoute.URL, fallback))
	if s.proxyRelay != nil {
		if s.proxyRelay.URL == "" {
			return "", errors.New("浏览器代理转发地址不可用")
		}
		selected = s.proxyRelay.URL
	} else if s.systemProxyURL != "" && selected != "" && selected != s.systemProxyURL {
		return "", errors.New("浏览器住宅代理缺少系统代理转发，未尝试直连")
	}
	parsed, err := url.Parse(selected)
	if err != nil {
		return "", errors.New("浏览器代理地址无效")
	}
	if parsed.User != nil {
		if s.browserAuthProxy == nil || s.browserAuthProxy.upstream != selected {
			next, err := newBrowserAuthProxyRelay(selected)
			if err != nil {
				return "", err
			}
			s.browserAuthProxy.close()
			s.browserAuthProxy = next
		}
		return s.browserAuthProxy.URL, nil
	}
	return selected, nil
}
