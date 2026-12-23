package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRegisterProxyAPIResponseFormats(t *testing.T) {
	for _, tc := range []struct {
		name, body, protocol, want string
	}{
		{"address", "127.0.0.1:8000\r\n127.0.0.1:8001", "http", "http://127.0.0.1:8000"},
		{"SOCKS address", "127.0.0.1:8000", "socks5h", "socks5h://127.0.0.1:8000"},
		{"URL protocol wins", "socks5://user:pass@127.0.0.1:8000", "http", "socks5://user:pass@127.0.0.1:8000"},
		{"authority", "user:pass@127.0.0.1:8000", "http", "http://user:pass@127.0.0.1:8000"},
		{"legacy auth", "127.0.0.1:8000:user:pa:ss", "http", "http://user:pa%3Ass@127.0.0.1:8000"},
		{"array", `["127.0.0.1:8000"]`, "http", "http://127.0.0.1:8000"},
		{"nested list", `{"data":{"list":["127.0.0.1:8000"]}}`, "http", "http://127.0.0.1:8000"},
		{"BOM", "\ufeff127.0.0.1:8000\n", "http", "http://127.0.0.1:8000"},
		{"IPv6", "[::1]:8000", "http", "http://[::1]:8000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseRegisterProxyAPIResponse([]byte(tc.body), tc.protocol)
			if err != nil || got != tc.want {
				t.Fatalf("proxy=%q error=%v, want %q", got, err, tc.want)
			}
		})
	}
	for _, body := range []string{"", "[]", `{"error":"api-secret"}`, "<html>api-secret</html>", "not-a-proxy", "127.0.0.1:99999", `{"data":`} {
		if got, err := parseRegisterProxyAPIResponse([]byte(body), "http"); err == nil || got != "" || strings.Contains(err.Error(), "api-secret") {
			t.Fatalf("invalid response produced %q, %v", got, err)
		}
	}
}

func TestRegisterProxyAPIExtractionTransportIndependentCalls(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Query().Get("token") != "api-secret" {
			t.Error("unexpected extraction request")
		}
		fmt.Fprintf(w, "127.0.0.1:%d", 8000+calls.Add(1))
	}))
	defer api.Close()
	cfg := normalizeRegisterConfig(RegisterConfig{Proxy: "group:must-not-use", ProxyAPI: RegisterProxyAPIConfig{Enabled: true, URL: api.URL + "?token=api-secret"}})
	svc := &registerService{}
	var wg sync.WaitGroup
	results := make(chan proxyRoute, 10)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			route, err := svc.fetchRegisterProxyAPI(context.Background(), cfg.ProxyAPI)
			if err != nil {
				t.Error(err)
			}
			results <- route
		}()
	}
	wg.Wait()
	close(results)
	seen := map[string]bool{}
	for route := range results {
		if route.NodeID != "" || !strings.HasPrefix(route.URL, "http://127.0.0.1:") {
			t.Fatalf("unexpected route = %+v", route)
		}
		seen[route.URL] = true
	}
	if calls.Load() != 10 || len(seen) != 10 {
		t.Fatalf("extractions=%d distinct routes=%d", calls.Load(), len(seen))
	}
	cfg.ProxyAPI.Enabled = false
	cfg.Proxy = "http://127.0.0.1:9000"
	route, err := svc.resolveRegisterTaskProxy(context.Background(), cfg)
	if err != nil || route.URL != cfg.Proxy || calls.Load() != 10 {
		t.Fatalf("disabled API changed static mode: %+v, %v", route, err)
	}
}

func TestRegisterProxyAPIUsesGlobalProxy(t *testing.T) {
	var supplierCalls, proxyCalls atomic.Int32
	supplier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		supplierCalls.Add(1)
		if r.URL.Path != "/extract" || r.URL.Query().Get("key") != "supplier-secret" {
			t.Error("unexpected supplier extraction request")
		}
		io.WriteString(w, "127.0.0.1:18000")
	}))
	defer supplier.Close()
	globalProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyCalls.Add(1)
		if r.URL.String() != supplier.URL+"/extract?key=supplier-secret" {
			t.Error("unexpected proxied extraction URL")
		}
		io.WriteString(w, "127.0.0.1:18000")
	}))
	defer globalProxy.Close()
	server := &Server{cfg: Config{Proxy: globalProxy.URL}}
	svc := &registerService{server: server}
	cfg := RegisterConfig{Proxy: "http://127.0.0.1:1", ProxyAPI: RegisterProxyAPIConfig{
		Enabled: true, URL: supplier.URL + "/extract?key=supplier-secret", Protocol: "socks5",
	}}
	route, err := svc.fetchRegisterProxyAPI(t.Context(), cfg.ProxyAPI)
	if err != nil || supplierCalls.Load() != 0 || proxyCalls.Load() != 1 || route.URL != "socks5://127.0.0.1:18000" {
		t.Fatalf("unexpected extraction route: supplier=%d proxy=%d error=%v", supplierCalls.Load(), proxyCalls.Load(), err)
	}
	if cfg.Proxy != "http://127.0.0.1:1" || server.cfg.Proxy != globalProxy.URL {
		t.Fatal("extraction changed global or registration proxy settings")
	}
}

func TestRegisterProxyAPIInvalidGlobalProxyBlocksDirectExtraction(t *testing.T) {
	var supplierCalls atomic.Int32
	supplier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		supplierCalls.Add(1)
		io.WriteString(w, "127.0.0.1:18000")
	}))
	defer supplier.Close()
	svc := &registerService{server: &Server{cfg: Config{Proxy: "invalid-global-proxy"}}}
	route, err := svc.fetchRegisterProxyAPI(t.Context(), RegisterProxyAPIConfig{
		Enabled: true, URL: supplier.URL + "?key=supplier-secret",
	})
	if err == nil || supplierCalls.Load() != 0 || route.URL != "" {
		t.Fatalf("invalid global proxy did not block extraction: supplier=%d error=%v", supplierCalls.Load(), err)
	}
}

func TestRegisterProxySessionModeDoesNotRequireGlobalEgress(t *testing.T) {
	svc := &registerService{server: &Server{cfg: Config{Proxy: "invalid-global-proxy"}}}
	route, err := svc.resolveRegisterTaskProxy(t.Context(), RegisterConfig{ProxyAPI: RegisterProxyAPIConfig{
		Enabled: true, Mode: "session", Template: "http://user-sid-{session}:password@127.0.0.1:18000",
	}})
	if err != nil || route.URL == "" || strings.Contains(route.URL, "{session}") {
		t.Fatalf("session generation unexpectedly depends on the extraction egress: %v", err)
	}
}

func TestRegisterProxyAPIWhitelistError(t *testing.T) {
	for _, body := range []string{
		"203.0.113.7 not added to whitelist",
		`{"message":"203.0.113.7 NOT ADDED TO WHITELIST","token":"api-secret"}`,
	} {
		got, err := parseRegisterProxyAPIResponse([]byte(body), "http")
		if got != "" || err == nil || !strings.Contains(err.Error(), "白名单") || !strings.Contains(err.Error(), "203.0.113.7") {
			t.Fatalf("whitelist refusal was not identified: proxy=%q error=%v", got, err)
		}
		if strings.Contains(err.Error(), "api-secret") {
			t.Fatalf("supplier response leaked: %v", err)
		}
	}
	_, err := parseRegisterProxyAPIResponse([]byte("[2001:db8::7] not added to whitelist"), "http")
	if err == nil || !strings.Contains(err.Error(), "2001:db8::7") {
		t.Fatalf("missing IPv6 whitelist address: %v", err)
	}
}

func TestRegisterProxyAPIRetriesDroppedConnectionsAndReportsProgress(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
			return
		}
		io.WriteString(w, "127.0.0.1:8000")
	}))
	defer api.Close()
	svc := newRegisterService(t.TempDir())
	ctx := context.WithValue(t.Context(), accountRepairProgressKey{}, func(stage string) {
		svc.appendLog("[任务6] "+stage, "yellow")
	})
	route, err := svc.fetchRegisterProxyAPI(ctx, RegisterProxyAPIConfig{Enabled: true, URL: api.URL + "?token=api-secret"})
	if err != nil || route.URL != "http://127.0.0.1:8000" || calls.Load() != 3 {
		t.Fatalf("transient extraction did not recover: calls=%d route=%q error=%v", calls.Load(), route.URL, err)
	}
	var progress []string
	for _, entry := range svc.snapshot().Logs {
		progress = append(progress, entry.Text)
	}
	text := strings.Join(progress, "\n")
	if len(progress) != 2 || !strings.Contains(text, "[任务6]") || !strings.Contains(text, "第 2/5 次") || !strings.Contains(text, "第 3/5 次") || strings.Contains(text, "api-secret") || strings.Contains(text, api.URL) {
		t.Fatalf("missing or unsafe retry progress: %s", text)
	}
}

func TestRegisterProxyAPIRetryLimitAndTerminalSupplierFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		calls  int32
	}{
		{"gateway unavailable", 502, "api-secret", 5},
		{"forbidden", 403, "api-secret", 1},
		{"rate limited", 429, "api-secret", 1},
		{"whitelist", 200, "203.0.113.7 not added to whitelist", 1},
		{"invalid format", 200, "api-secret invalid response", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer api.Close()
			route, err := (&registerService{}).fetchRegisterProxyAPI(t.Context(), RegisterProxyAPIConfig{Enabled: true, URL: api.URL + "?key=api-secret"})
			if err == nil || route.URL != "" || calls.Load() != tc.calls || strings.Contains(err.Error(), "api-secret") || strings.Contains(err.Error(), api.URL) {
				t.Fatalf("unexpected supplier retry: calls=%d route=%q error=%v", calls.Load(), route.URL, err)
			}
			if tc.calls == registerProxyAPIExtractionAttempts && !strings.Contains(err.Error(), "已尝试 5 次") {
				t.Fatalf("missing exhausted retry count: %v", err)
			}
		})
	}
}

func TestRegisterProxyAPICancellationStopsRetryBackoff(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer api.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = context.WithValue(ctx, accountRepairProgressKey{}, func(string) { cancel() })
	started := time.Now()
	_, err := (&registerService{}).fetchRegisterProxyAPI(ctx, RegisterProxyAPIConfig{Enabled: true, URL: api.URL})
	if !errors.Is(err, context.Canceled) || calls.Load() != 1 || time.Since(started) > time.Second {
		t.Fatalf("cancellation did not interrupt retry delay: calls=%d error=%v", calls.Load(), err)
	}
}

func TestRegisterProxyAPIFailureNeverFallsBackOrLeaksSecrets(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, "api-secret supplier-password")
	}))
	defer api.Close()
	cfg := RegisterConfig{Proxy: "http://user:proxy-password@127.0.0.1:8000", ProxyAPI: RegisterProxyAPIConfig{Enabled: true, URL: api.URL + "?key=api-secret"}}
	svc := &registerService{}
	route, err := svc.fetchRegisterProxyAPI(context.Background(), cfg.ProxyAPI)
	if err == nil || route.URL != "" || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("route=%+v error=%v", route, err)
	}
	for _, secret := range []string{"api-secret", "supplier-password", "proxy-password", api.URL} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("extraction error leaked sensitive input: %v", err)
		}
	}
	// A failed extraction must happen before any mailbox is claimed.
	svc = newRegisterService(t.TempDir())
	svc.server = &Server{cfg: Config{Proxy: api.URL}}
	cfg.ProxyAPI.URL = "http://white.1024proxy.com/white/api?token=api-secret"
	ok, err := svc.runRegisterTask(context.Background(), cfg, 1)
	if ok || err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("task proceeded past extraction failure: %t %v", ok, err)
	}
}

func TestRegisterProxyAPIHonorsCancellationAndRejectsRedirects(t *testing.T) {
	var targetCalls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCalls.Add(1)
		io.WriteString(w, "127.0.0.1:8000")
	}))
	defer target.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"?secret=do-not-forward", http.StatusFound)
	}))
	defer api.Close()
	cfg := RegisterProxyAPIConfig{Enabled: true, URL: api.URL}
	if _, err := (&registerService{}).fetchRegisterProxyAPI(context.Background(), cfg); err == nil || targetCalls.Load() != 0 {
		t.Fatalf("redirect followed or accepted: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (&registerService{}).fetchRegisterProxyAPI(ctx, cfg); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation was lost: %v", err)
	}
}

func TestRegisterProxyAPIConfigPersists(t *testing.T) {
	root := t.TempDir()
	svc := newRegisterService(root)
	cfg := svc.update(map[string]any{"proxy_api": map[string]any{"enabled": true, "url": " http://127.0.0.1:8080/extract?token=test ", "protocol": "SOCKS5H"}})
	reloaded := newRegisterService(root).snapshot()
	if cfg.ProxyAPI != reloaded.ProxyAPI || !reloaded.ProxyAPI.Enabled || reloaded.ProxyAPI.Protocol != "socks5h" || strings.HasPrefix(reloaded.ProxyAPI.URL, " ") {
		t.Fatalf("proxy API settings did not persist: %+v", reloaded.ProxyAPI)
	}
}

func TestRegisterDynamicProxyChallengeRetriesSameRequestWithLimit(t *testing.T) {
	for _, noRedirect := range []bool{false, true} {
		t.Run(fmt.Sprintf("noRedirect=%t", noRedirect), func(t *testing.T) {
			session, err := newRegisterSession("", 30, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.close()
			calls, rotations := 0, 0
			session.rotateProxy = func(context.Context) error { rotations++; return nil }
			session.proxyRotationsRemaining = 2
			session.client.Transport = mfaRoundTripper(func(req *http.Request) (*http.Response, error) {
				calls++
				body, _ := io.ReadAll(req.Body)
				if string(body) != `{"test":"value"}` {
					t.Errorf("request body was lost on retry: %q", body)
				}
				return &http.Response{StatusCode: 403, Header: http.Header{"Cf-Mitigated": {"challenge"}}, Body: io.NopCloser(strings.NewReader("<title>Just a moment</title>"))}, nil
			})
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			var resp *http.Response
			if noRedirect {
				resp, err = session.doNoRedirect(ctx, http.MethodPost, "https://auth.openai.com/test", nil, map[string]string{"test": "value"})
			} else {
				resp, err = session.do(ctx, http.MethodPost, "https://auth.openai.com/test", nil, map[string]string{"test": "value"})
			}
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if calls != 3 || rotations != 2 || resp.StatusCode != 403 {
				t.Fatalf("requests=%d rotations=%d status=%d", calls, rotations, resp.StatusCode)
			}
			resp.Body.Close()
			resp, err = session.do(ctx, http.MethodPost, "https://auth.openai.com/next", nil, map[string]string{"test": "value"})
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if rotations != 2 || calls != 4 {
				t.Fatalf("rotation budget was reset by the next request: requests=%d rotations=%d", calls, rotations)
			}
		})
	}
}

func TestRegisterDynamicProxyDoesNotRotateOrdinaryDenialsOrOtherHosts(t *testing.T) {
	for _, tc := range []struct{ host, body, mitigation string }{
		{"auth.openai.com", `{"error":{"code":"account_deactivated"}}`, ""},
		{"auth.openai.com", strings.Repeat("x", 20000), ""},
		{"mail.example.com", "<title>Just a moment</title>", "challenge"},
	} {
		session, _ := newRegisterSession("", 30, nil)
		rotations := 0
		session.rotateProxy = func(context.Context) error { rotations++; return nil }
		session.proxyRotationsRemaining = 2
		session.client.Transport = mfaRoundTripper(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 403, Header: http.Header{"Cf-Mitigated": {tc.mitigation}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		})
		resp, err := session.do(context.Background(), http.MethodGet, "https://"+tc.host+"/test", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		session.close()
		if err != nil || string(body) != tc.body || rotations != 0 {
			t.Fatalf("response changed: length=%d error=%v rotations=%d", len(body), err, rotations)
		}
	}
}

func TestRegisterPasswordPageRefusalDoesNotRotateProxy(t *testing.T) {
	session, err := newRegisterSession("", 30, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.close()
	session.rotateProxy = func(context.Context) error {
		t.Fatal("password page refusal triggered a proxy change")
		return nil
	}
	session.proxyRotationsRemaining = 2
	session.client.Transport = mfaRoundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusForbidden,
			Header:     http.Header{"Cf-Mitigated": {"challenge"}},
			Body:       io.NopCloser(strings.NewReader("Access denied")),
		}, nil
	})
	err = session.visitAuthPage(t.Context(), registerAuthBase+"/create-account/password", "")
	var refused registerPasswordStepUnavailableError
	if !errors.As(err, &refused) {
		t.Fatalf("expected a password page refusal, got %v", err)
	}
}

func TestSwitchRegisterProxyPreservesIdentityAndCookies(t *testing.T) {
	session, _ := newRegisterSession("http://127.0.0.1:8000", 30, nil)
	defer session.close()
	u, _ := url.Parse("https://auth.openai.com/")
	session.client.Jar.SetCookies(u, []*http.Cookie{{Name: "session", Value: "saved-cookie"}})
	jar, userAgent, flowID := session.client.Jar, session.userAgent, session.accessFlowID
	session.curl, _ = newCurlImpersonateClient(session.proxyURL, func() (string, error) { return "/unused", nil })
	if err := session.switchRegisterProxy("http://127.0.0.1:8001"); err != nil {
		t.Fatal(err)
	}
	if session.client.Jar != jar || session.userAgent != userAgent || session.accessFlowID != flowID || session.client.Jar.Cookies(u)[0].Value != "saved-cookie" {
		t.Fatal("proxy switch replaced account authorization state")
	}
	if session.proxyURL != "http://127.0.0.1:8001" || session.curl.(*curlImpersonateClient).proxyURL != session.proxyURL {
		t.Fatal("standard and curl transports did not switch together")
	}
}

func TestRegisterProxySessionWorkersGetIndependentStickySessions(t *testing.T) {
	const template = "http://test-region-US-sid-{session}-t-10:private-password@127.0.0.1:8000"
	cfg := normalizeRegisterConfig(RegisterConfig{Proxy: "http://must-not-use:9999", ProxyAPI: RegisterProxyAPIConfig{
		Enabled: true, Mode: "session", Template: template, URL: "http://must-not-call.invalid/extract",
	}})
	svc := &registerService{}
	const workers = 20
	var wg sync.WaitGroup
	results := make(chan proxyRoute, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			route, err := svc.resolveRegisterTaskProxy(context.Background(), cfg)
			if err != nil {
				t.Error(err)
			}
			results <- route
		}()
	}
	wg.Wait()
	close(results)
	seen := map[string]bool{}
	for route := range results {
		u, err := url.Parse(route.URL)
		if err != nil || u.User == nil || !strings.HasPrefix(u.User.Username(), "test-region-US-sid-") ||
			!strings.HasSuffix(u.User.Username(), "-t-10") || strings.Contains(route.URL, "{session}") {
			t.Fatal("worker did not receive a materialized proxy session")
		}
		seen[u.User.Username()] = true
		session, err := newRegisterSession(route.URL, 30, nil)
		if err != nil {
			t.Fatal(err)
		}
		session.client.Transport = mfaRoundTripper(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		})
		for i := 0; i < 2; i++ {
			resp, err := session.do(context.Background(), http.MethodGet, "https://auth.openai.com/test", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if session.proxyURL != route.URL {
				t.Fatal("normal request changed the task's session")
			}
		}
		session.close()
	}
	if len(seen) != workers {
		t.Fatalf("distinct worker sessions=%d, want %d", len(seen), workers)
	}
}

func TestRegisterProxySessionTemplateValidationAndCancellation(t *testing.T) {
	for _, template := range []string{
		"http://user:private-password@127.0.0.1:8000",
		"http://user:{session}@127.0.0.1:8000",
		"http://user-{session}:private-password@{session}.example.com:8000",
		"http://user-{session}:private-password@127.0.0.1:8000/path",
		"http://user-{session}@127.0.0.1:8000",
		"http://user-{session}:private-password@127.0.0.1",
		"ftp://user-{session}:private-password@127.0.0.1:8000",
	} {
		cfg := RegisterProxyAPIConfig{Enabled: true, Mode: "session", Template: template}
		if err := validateRegisterProxyAPI(cfg); err == nil || strings.Contains(err.Error(), "private-password") {
			t.Fatalf("invalid template accepted or leaked: %v", err)
		}
	}
	cfg := RegisterProxyAPIConfig{Enabled: true, Mode: "session", Template: "http://user-{session}:private-password@127.0.0.1:8000"}
	if err := validateRegisterProxyAPI(cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if route, err := (&registerService{}).fetchRegisterProxyAPI(ctx, cfg); !errors.Is(err, context.Canceled) || route.URL != "" {
		t.Fatal("canceled worker generated a new session")
	}
	root := t.TempDir()
	svc := newRegisterService(root)
	svc.update(map[string]any{"proxy_api": map[string]any{
		"enabled": true, "mode": "session", "template": cfg.Template,
	}})
	reloaded := newRegisterService(root).snapshot().ProxyAPI
	if !reloaded.Enabled || reloaded.Mode != "session" || reloaded.Template != cfg.Template {
		t.Fatal("session template did not persist")
	}
	legacy := normalizeRegisterProxyAPI(RegisterProxyAPIConfig{Enabled: true, URL: "http://localhost:8000/extract"})
	if legacy.Mode != "api" {
		t.Fatal("legacy API configuration changed mode")
	}
}

func TestRegisterProxyRotatingKeepsSupplierCredentialsAndSkipsExtraction(t *testing.T) {
	var extractions atomic.Int32
	supplier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		extractions.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer supplier.Close()
	const gateway = "socks5://fixture-region-US:private-password@us.1024proxy.io:3000"
	root := t.TempDir()
	svc := newRegisterService(root)
	svc.update(map[string]any{"proxy_api": map[string]any{
		"enabled": true, "mode": "rotating", "template": gateway, "url": supplier.URL,
	}})
	cfg := newRegisterService(root).snapshot()
	if cfg.ProxyAPI.Mode != "rotating" || cfg.ProxyAPI.Template != gateway {
		t.Fatal("rotating configuration did not persist")
	}
	for i := 0; i < 3; i++ {
		route, err := svc.resolveRegisterTaskProxy(t.Context(), cfg)
		if err != nil || route.URL != gateway || route.lease != nil {
			t.Fatal("rotating mode changed supplier credentials or acquired a sticky lease")
		}
	}
	if extractions.Load() != 0 {
		t.Fatal("rotating credentials unexpectedly called the extraction API")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if route, err := svc.resolveRegisterTaskProxy(ctx, cfg); !errors.Is(err, context.Canceled) || route.URL != "" {
		t.Fatal("rotating allocation ignored cancellation")
	}
}

func TestRegisterProxyRotatingValidationRedactsCredentials(t *testing.T) {
	for _, raw := range []string{
		"", "not-a-proxy", "socks5://us.1024proxy.io:3000",
		"socks5://user@us.1024proxy.io:3000",
		"socks5://user:private-password@us.1024proxy.io",
		"socks5://user:private-password@us.1024proxy.io:3000/path",
		"socks5://user-sid-{session}:private-password@us.1024proxy.io:3000",
		"socks5://user-sid-fixed-t-10:private-password@us.1024proxy.io:3000",
		"ftp://user:private-password@us.1024proxy.io:3000",
	} {
		err := validateRegisterProxyAPI(RegisterProxyAPIConfig{Enabled: true, Mode: "rotating", Template: raw})
		if err == nil || strings.Contains(err.Error(), "private-password") {
			t.Fatal("invalid rotating URL was accepted or credentials were exposed")
		}
	}
	for _, protocol := range []string{"http", "https", "socks5", "socks5h"} {
		raw := protocol + "://fixture-region-US:private-password@us.1024proxy.io:3000"
		if err := validateRegisterProxyAPI(RegisterProxyAPIConfig{Enabled: true, Mode: "rotating", Template: raw}); err != nil {
			t.Fatal(err)
		}
	}
}
