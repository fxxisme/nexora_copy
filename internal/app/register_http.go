package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	stdhttp "net/http"
	"net/url"
	"sort"
	"strings"

	http "github.com/bogdanfinn/fhttp"
)

func (s *registerSession) diagnoseProxyError(err error) error {
	if err != nil && s.proxyRelay != nil {
		if cause := s.proxyRelay.connectionError(); cause != nil {
			return &proxyTransportError{
				message: "系统代理到住宅网关连接失败：" + cause.Error(),
				cause:   errors.Join(err, cause),
			}
		}
	}
	return diagnoseProxyTransportError(err, s.proxyURL)
}

func (s *registerSession) do(ctx context.Context, method, rawURL string, headers map[string]string, body any) (*stdhttp.Response, error) {
	var rdr io.Reader
	var bodyBytes []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		bodyBytes = b
		rdr = bytes.NewReader(bodyBytes)
	}
	return s.doBytes(ctx, method, rawURL, headers, bodyBytes, rdr)
}

func (s *registerSession) doBytes(ctx context.Context, method, rawURL string, headers map[string]string, bodyBytes []byte, stdBody io.Reader) (*stdhttp.Response, error) {
	return s.requestWithNetworkRetry(ctx, method, rawURL, stdBody == nil || len(bodyBytes) > 0, func() (*stdhttp.Response, error) {
		return s.requestWithProxyRotation(ctx, rawURL, func() (*stdhttp.Response, error) {
			rdr := stdBody
			if len(bodyBytes) > 0 {
				rdr = bytes.NewReader(bodyBytes)
			}
			return s.doBytesOnce(ctx, method, rawURL, headers, bodyBytes, rdr)
		})
	})
}

func (s *registerSession) doBytesOnce(ctx context.Context, method, rawURL string, headers map[string]string, bodyBytes []byte, stdBody io.Reader) (*stdhttp.Response, error) {
	if err := s.ensureRegisterProxyLease(ctx); err != nil {
		return nil, err
	}
	if s.curl != nil {
		resp, err := s.doCurl(ctx, method, rawURL, headers, bodyBytes)
		if err == nil {
			return resp, nil
		}
		err = s.diagnoseProxyError(err)
		var proxyErr *proxyTransportError
		if errors.As(err, &proxyErr) || ctx.Err() != nil {
			return nil, err
		}
		classified := registerCurlFailedBeforeWrite(err)
		var notSent *registerRequestNotSentError
		if errors.As(classified, &notSent) {
			return nil, classified
		}
		if shouldDisableRegisterCurlImpersonate(err) {
			s.curl = nil
			var startup *curlStartupError
			text := strings.ToLower(err.Error())
			if !errors.As(err, &startup) && !strings.Contains(text, "libidn2") && !strings.Contains(text, "error while loading shared libraries") {
				return nil, err
			}
		} else {
			return nil, err
		}
	}
	if stdBody == nil && len(bodyBytes) > 0 {
		stdBody = bytes.NewReader(bodyBytes)
	}
	requestCtx, written := registerRequestWriteTrace(ctx)
	req, err := stdhttp.NewRequestWithContext(requestCtx, method, rawURL, stdBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", s.userAgent)
	req.Header.Set("Accept-Language", s.registerAcceptLanguage())
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Pragma", "no-cache")
	req.Header.Set("Origin", registerAuthBase)
	req.Header.Set("Referer", registerAuthBase+"/")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Sec-Ch-Ua", s.secCHUA)
	req.Header.Set("Sec-Ch-Ua-Mobile", "?0")
	req.Header.Set("Sec-Ch-Ua-Platform", s.registerSecCHUAPlatform())
	for k, v := range headers {
		if strings.TrimSpace(k) != "" {
			req.Header.Set(k, v)
		}
	}
	if len(bodyBytes) > 0 && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	removeRegisterInternalHeaders(req.Header)
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, s.diagnoseProxyError(registerDialFailedBeforeWrite(err, written.Load()))
	}
	finalRequest := resp.Request
	if finalRequest == nil {
		finalRequest = req
	}
	out := &stdhttp.Response{
		Status:     resp.Status,
		StatusCode: resp.StatusCode,
		Header:     resp.Header,
		Body:       resp.Body,
		Request:    finalRequest,
	}
	return out, nil
}

func (s *registerSession) doNoRedirect(ctx context.Context, method, rawURL string, headers map[string]string, body any) (*stdhttp.Response, error) {
	return s.requestWithNetworkRetry(ctx, method, rawURL, true, func() (*stdhttp.Response, error) {
		return s.requestWithProxyRotation(ctx, rawURL, func() (*stdhttp.Response, error) {
			return s.doNoRedirectOnce(ctx, method, rawURL, headers, body)
		})
	})
}

func (s *registerSession) doNoRedirectOnce(ctx context.Context, method, rawURL string, headers map[string]string, body any) (*stdhttp.Response, error) {
	if err := s.ensureRegisterProxyLease(ctx); err != nil {
		return nil, err
	}
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = bytes.NewReader(b)
	}
	requestCtx, written := registerRequestWriteTrace(ctx)
	req, err := stdhttp.NewRequestWithContext(requestCtx, method, rawURL, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", s.userAgent)
	req.Header.Set("Accept-Language", s.registerAcceptLanguage())
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Pragma", "no-cache")
	req.Header.Set("Origin", registerAuthBase)
	req.Header.Set("Referer", registerAuthBase+"/")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Sec-Ch-Ua", s.secCHUA)
	req.Header.Set("Sec-Ch-Ua-Mobile", "?0")
	req.Header.Set("Sec-Ch-Ua-Platform", s.registerSecCHUAPlatform())
	for k, v := range headers {
		if strings.TrimSpace(k) != "" {
			req.Header.Set(k, v)
		}
	}
	if body != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	client := *s.client
	client.CheckRedirect = func(req *stdhttp.Request, via []*stdhttp.Request) error {
		return stdhttp.ErrUseLastResponse
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, s.diagnoseProxyError(registerDialFailedBeforeWrite(err, written.Load()))
	}
	finalRequest := resp.Request
	if finalRequest == nil {
		finalRequest = req
	}
	return &stdhttp.Response{
		Status:     resp.Status,
		StatusCode: resp.StatusCode,
		Header:     resp.Header,
		Body:       resp.Body,
		Request:    finalRequest,
	}, nil
}

func (s *registerSession) doCurl(ctx context.Context, method, rawURL string, headers map[string]string, bodyBytes []byte) (*stdhttp.Response, error) {
	var rdr io.Reader
	if len(bodyBytes) > 0 {
		rdr = bytes.NewReader(bodyBytes)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", s.userAgent)
	req.Header.Set("Accept-Language", s.registerAcceptLanguage())
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Pragma", "no-cache")
	req.Header.Set("Origin", registerAuthBase)
	req.Header.Set("Referer", registerAuthBase+"/")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Sec-Ch-Ua", s.secCHUA)
	req.Header.Set("Sec-Ch-Ua-Mobile", "?0")
	req.Header.Set("Sec-Ch-Ua-Platform", s.registerSecCHUAPlatform())
	for k, v := range headers {
		if strings.TrimSpace(k) != "" {
			req.Header.Set(k, v)
		}
	}
	if len(bodyBytes) > 0 && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if s.client != nil && s.client.Jar != nil {
		if u, err := url.Parse(rawURL); err == nil {
			cookies := s.client.Jar.Cookies(u)
			if setter, ok := s.curl.(registerCurlCookieSetter); ok && len(cookies) > 0 {
				setter.SetCookies(rawURL, cookies)
			} else if len(cookies) > 0 && req.Header.Get("Cookie") == "" {
				parts := make([]string, 0, len(cookies))
				for _, cookie := range cookies {
					parts = append(parts, cookie.Name+"="+cookie.Value)
				}
				req.Header.Set("Cookie", strings.Join(parts, "; "))
			}
		}
	}
	resp, err := s.curl.Do(req)
	if err != nil {
		return nil, err
	}
	if s.client != nil && s.client.Jar != nil {
		if u, err := url.Parse(rawURL); err == nil {
			cookies := make([]*stdhttp.Cookie, 0, len(resp.Cookies()))
			for _, cookie := range resp.Cookies() {
				name := strings.TrimSpace(cookie.Name)
				value, ok := sanitizeCookieValue(cookie.Value)
				if name == "" || !ok {
					continue
				}
				cookies = append(cookies, &stdhttp.Cookie{Name: name, Value: value, Path: cookie.Path, Domain: cookie.Domain, Expires: cookie.Expires, MaxAge: cookie.MaxAge, Secure: cookie.Secure, HttpOnly: cookie.HttpOnly, SameSite: stdhttp.SameSite(cookie.SameSite)})
			}
			s.client.Jar.SetCookies(u, cookies)
		}
	}
	header := stdhttp.Header{}
	for key, values := range resp.Header {
		for _, value := range values {
			header.Add(key, value)
		}
	}
	return &stdhttp.Response{
		Status:     resp.Status,
		StatusCode: resp.StatusCode,
		Header:     header,
		Body:       resp.Body,
		Request:    &stdhttp.Request{Method: method, URL: req.URL},
	}, nil
}

func sanitizeCookieValue(value string) (string, bool) {
	if value == "" {
		return "", true
	}
	var b strings.Builder
	changed := false
	for _, r := range value {
		if r < 0x21 || r == '"' || r == ',' || r == ';' || r == '\\' || r == 0x7f {
			changed = true
			continue
		}
		b.WriteRune(r)
	}
	if !changed {
		return value, true
	}
	return b.String(), true
}

func isRegisterInternalHeader(key string) bool {
	return strings.EqualFold(strings.TrimSpace(key), "X-Curl-Follow-Redirect")
}

func removeRegisterInternalHeaders(headers stdhttp.Header) {
	for key := range headers {
		if isRegisterInternalHeader(key) {
			headers.Del(key)
		}
	}
}

func (s *registerSession) requestJSON(ctx context.Context, method, rawURL string, headers map[string]string, body any, out any, expected ...int) error {
	resp, err := s.do(ctx, method, rawURL, headers, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if len(expected) == 0 {
		expected = []int{200}
	}
	ok := false
	for _, code := range expected {
		if resp.StatusCode == code {
			ok = true
			break
		}
	}
	if !ok {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return registerHTTPError(method, rawURL, resp.StatusCode, string(b))
	}
	if out == nil {
		io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (s *registerSession) requestText(ctx context.Context, method, rawURL string, headers map[string]string, body any, expected ...int) (string, error) {
	text, _, err := s.requestTextResponse(ctx, method, rawURL, headers, body, expected...)
	return text, err
}

func (s *registerSession) requestTextResponse(ctx context.Context, method, rawURL string, headers map[string]string, body any, expected ...int) (string, *stdhttp.Response, error) {
	resp, err := s.do(ctx, method, rawURL, headers, body)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	if len(expected) == 0 {
		expected = []int{200}
	}
	ok := false
	for _, code := range expected {
		if resp.StatusCode == code {
			ok = true
			break
		}
	}
	if !ok {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", resp, registerHTTPError(method, rawURL, resp.StatusCode, string(b))
	}
	b, err := io.ReadAll(resp.Body)
	return string(b), resp, err
}

func (s *registerSession) requestTextStd(ctx context.Context, method, rawURL string, headers map[string]string, body any, expected ...int) (string, error) {
	text, _, err := s.requestTextStdResponse(ctx, method, rawURL, headers, body, expected...)
	return text, err
}

func (s *registerSession) requestTextStdResponse(ctx context.Context, method, rawURL string, headers map[string]string, body any, expected ...int) (string, *stdhttp.Response, error) {
	var saved upstreamHTTPDoer
	if s != nil {
		saved = s.curl
		s.curl = nil
		defer func() { s.curl = saved }()
	}
	resp, err := s.do(ctx, method, rawURL, headers, body)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	if len(expected) == 0 {
		expected = []int{200}
	}
	ok := false
	for _, code := range expected {
		if resp.StatusCode == code {
			ok = true
			break
		}
	}
	if !ok {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", resp, registerHTTPError(method, rawURL, resp.StatusCode, string(b))
	}
	b, err := io.ReadAll(resp.Body)
	return string(b), resp, err
}

func (s *registerSession) requestTextFollowRedirect(ctx context.Context, method, rawURL string, headers map[string]string, body any, maxRedirects int, expected ...int) (string, *stdhttp.Response, error) {
	if maxRedirects <= 0 {
		maxRedirects = 10
	}
	currentURL := rawURL
	currentMethod := method
	currentBody := body
	for redirects := 0; redirects <= maxRedirects; redirects++ {
		resp, err := s.do(ctx, currentMethod, currentURL, headers, currentBody)
		if err != nil {
			return "", nil, err
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 && resp.Header.Get("Location") != "" {
			location := strings.TrimSpace(resp.Header.Get("Location"))
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			nextURL, err := resolveRedirectURL(currentURL, location)
			if err != nil {
				return "", resp, err
			}
			currentURL = nextURL
			currentMethod = stdhttp.MethodGet
			currentBody = nil
			continue
		}
		defer resp.Body.Close()
		if len(expected) == 0 {
			expected = []int{200}
		}
		ok := false
		for _, code := range expected {
			if resp.StatusCode == code {
				ok = true
				break
			}
		}
		if !ok {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			return "", resp, registerHTTPError(method, rawURL, resp.StatusCode, string(b))
		}
		b, err := io.ReadAll(resp.Body)
		return string(b), resp, err
	}
	return "", nil, fmt.Errorf("%s %s failed: too many redirects", method, rawURL)
}

func resolveRedirectURL(baseURL, location string) (string, error) {
	loc, err := url.Parse(strings.TrimSpace(location))
	if err != nil {
		return "", err
	}
	if loc.IsAbs() {
		return loc.String(), nil
	}
	base, err := url.Parse(baseURL)
	if err != nil {
		return "", err
	}
	return base.ResolveReference(loc).String(), nil
}

func responseStatusCode(resp *stdhttp.Response) int {
	if resp == nil {
		return 0
	}
	return resp.StatusCode
}

func responseLocation(resp *stdhttp.Response) string {
	if resp == nil {
		return ""
	}
	return truncateText(resp.Header.Get("Location"), 240)
}

func responseHeaderNames(resp *stdhttp.Response) []string {
	if resp == nil {
		return nil
	}
	names := make([]string, 0, len(resp.Header))
	for name := range resp.Header {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

type registerCurlCookieSetter interface {
	SetCookies(rawURL string, cookies []*stdhttp.Cookie)
}
