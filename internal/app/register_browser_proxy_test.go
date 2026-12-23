package app

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
)

func TestRegisterBrowserProxyUsesRelayAfterStickyRotation(t *testing.T) {
	s, cfg, _ := stickyProxyFixture(t, func(int) string { return stickyProxyList(10001, 3) }, stickyExitForPort)
	route, err := s.resolveRegisterTaskProxy(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer route.release()
	session, err := s.newRegisterTaskSession(route.URL, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.close()
	session.proxyRoute = route
	first, err := session.registerBrowserProxyURL(t.Context(), "socks5://stale.invalid:8080")
	if err != nil || first != session.proxyRelay.URL || first == route.URL {
		t.Fatalf("browser bypassed system relay: %v", err)
	}
	oldRelay, _ := url.Parse(first)
	if err := s.accountNetworkRetryProxy(session)(t.Context()); err != nil {
		t.Fatal(err)
	}
	second, err := session.registerBrowserProxyURL(t.Context(), route.URL)
	if err != nil || second == first || second != session.proxyRelay.URL || second == session.proxyURL {
		t.Fatalf("browser retained old proxy after rotation: %v", err)
	}
	conn, err := net.DialTimeout("tcp", oldRelay.Host, time.Second)
	if err == nil {
		conn.Close()
		t.Fatal("proxy rotation left the old relay accepting connections")
	}
}

func TestPasswordBrowserSOCKSStartupFailureRotatesLease(t *testing.T) {
	s, cfg, _ := stickyProxyFixture(t, func(int) string { return stickyProxyList(10001, 3) }, stickyExitForPort)
	route, err := s.resolveRegisterTaskProxy(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer route.release()
	session, err := s.newRegisterTaskSession(route.URL, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.close()
	session.proxyRoute = route
	session.client.Transport = mfaRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/backend-api/accounts/add_password/eligibility" {
			t.Error("unexpected request before browser startup")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"eligible":true}`))}, nil
	})
	email, password := "fixture@example.com", "local-fixture-password"
	account := Account{Email: &email, Password: &password, AccessToken: "fixture-token"}
	var proxies []string
	s.passwordBrowserFactory = func(ctx context.Context, current *registerSession, _ Account, _ bool, _ func(context.Context, time.Time) (string, error)) (map[string]any, error) {
		proxyURL, err := current.registerBrowserProxyURL(ctx, route.URL)
		if err != nil {
			return nil, err
		}
		proxies = append(proxies, proxyURL)
		if len(proxies) == 1 {
			return nil, &passwordBrowserOpenError{operation: "打开添加密码浏览器", cause: errors.New("open Chrome page: page load error net::ERR_SOCKS_CONNECTION_FAILED")}
		}
		return map[string]any{"email": email, "access_token": "fixture-browser-token"}, nil
	}
	next, err := s.confirmRecoveredPasswordWithoutPersistence(t.Context(), session, account, nil)
	if err != nil || len(proxies) != 2 || proxies[0] == proxies[1] ||
		session.proxyRoute.lease != route.lease || next.PasswordStatus != "confirmed" {
		t.Fatalf("browser startup did not rotate safely: opens=%d err=%v", len(proxies), err)
	}
}

func TestPasswordBrowserSOCKSErrorOnlyRetriesBeforeSubmission(t *testing.T) {
	cause := errors.New("net::ERR_SOCKS_CONNECTION_FAILED")
	if !isPasswordBrowserOpenNetworkError(&passwordBrowserOpenError{operation: "打开添加密码浏览器", cause: cause}) {
		t.Fatal("SOCKS browser startup error was not retryable")
	}
	if isPasswordBrowserOpenNetworkError(cause) {
		t.Fatal("SOCKS failure after submission would replay browser flow")
	}
	if isPasswordBrowserOpenNetworkError(&passwordBrowserOpenError{operation: "打开添加密码浏览器", cause: errors.New("系统代理拒绝 CONNECT HTTP 403")}) {
		t.Fatal("explicit system proxy rejection was treated as a transient disconnect")
	}
}

func TestRegisterBrowserProxyStaticAndMissingRelay(t *testing.T) {
	for _, tc := range []struct {
		name, proxy, fallback, system string
		want                          string
		wantError                     bool
	}{
		{"direct", "", "", "", "", false},
		{"static", "http://127.0.0.1:18000", "", "", "http://127.0.0.1:18000", false},
		{"explicit fallback", "", "socks5://127.0.0.1:18001", "", "socks5://127.0.0.1:18001", false},
		{"missing relay", "socks5://192.0.2.1:18000", "", "http://127.0.0.1:7897", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, err := newRegisterSession(tc.proxy, 10, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.close()
			session.systemProxyURL = tc.system
			got, err := session.registerBrowserProxyURL(t.Context(), tc.fallback)
			if (err != nil) != tc.wantError || got != tc.want {
				t.Fatalf("browser proxy=%s err=%v", got, err)
			}
		})
	}
	session, _ := newRegisterSession("", 10, nil)
	defer session.close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := session.registerBrowserProxyURL(ctx, ""); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled browser startup retained a proxy")
	}
}

func browserOuterProxyFixture(t *testing.T, gateway string) (string, *atomic.Int32) {
	t.Helper()
	calls := &atomic.Int32{}
	expected, _ := url.Parse(gateway)
	outer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodConnect || req.Host != expected.Host {
			t.Error("browser did not connect through the expected residential gateway")
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		calls.Add(1)
		upstream, err := net.DialTimeout("tcp", req.Host, time.Second)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer upstream.Close()
		local, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer local.Close()
		rw.WriteString("HTTP/1.1 200 Connection established\r\n\r\n")
		rw.Flush()
		done := make(chan struct{})
		go func() { io.Copy(upstream, rw); upstream.Close(); close(done) }()
		io.Copy(local, upstream)
		local.Close()
		<-done
	}))
	t.Cleanup(outer.Close)
	return outer.URL, calls
}

func browserChainedProxyFixture(t *testing.T, destination string) (*registerSession, string, *atomic.Int32) {
	t.Helper()
	gateway, _ := registerSOCKSRetryFixture(t, destination, false)
	system, calls := browserOuterProxyFixture(t, gateway)
	session, err := newRegisterSession(gateway, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.close)
	session.systemProxyURL = system
	if err := session.switchRegisterProxy(gateway); err != nil {
		t.Fatal(err)
	}
	proxyURL, err := session.registerBrowserProxyURL(t.Context(), gateway)
	if err != nil {
		t.Fatal(err)
	}
	return session, proxyURL, calls
}

func TestRegisterBrowserProxyRoutesThroughSystemAndSOCKSGateway(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "browser.fixture.invalid" || r.URL.Path != "/probe" {
			t.Error("unexpected browser fixture target")
		}
		io.WriteString(w, "through-both-proxies")
	}))
	defer target.Close()
	endpoint, _ := url.Parse(target.URL)
	_, browserProxy, calls := browserChainedProxyFixture(t, endpoint.Host)
	transport, err := newProxyHTTPTransport(browserProxy)
	if err != nil {
		t.Fatal(err)
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	resp, err := client.Get("http://browser.fixture.invalid/probe")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || string(body) != "through-both-proxies" || calls.Load() != 1 {
		t.Fatalf("browser proxy bypassed a hop: calls=%d body=%s err=%v", calls.Load(), body, err)
	}
}

// A local-only Chrome smoke test. It creates no real account/session and sends
// no registration/password/OTP requests; all destinations terminate locally.
func TestRegisterBrowserChainedProxyChromeSmoke(t *testing.T) {
	if os.Getenv("CHATGPT2API_CHROME_PROXY_SMOKE") != "1" {
		t.Skip("set CHATGPT2API_CHROME_PROXY_SMOKE=1 for local headless Chrome proxy smoke")
	}
	chrome, err := findSentinelChrome()
	if err != nil {
		t.Fatal(err)
	}
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "<!doctype html><title>browser-chain-ok</title><p>local fixture</p>")
	}))
	defer target.Close()
	endpoint, _ := url.Parse(target.URL)
	_, browserProxy, calls := browserChainedProxyFixture(t, endpoint.Host)
	opts := append([]chromedp.ExecAllocatorOption{}, chromedp.DefaultExecAllocatorOptions[:]...)
	opts = append(opts, chromedp.ExecPath(chrome), remote.WebSocket,
		chromedp.ProxyServer(browserProxy), chromedp.UserDataDir(t.TempDir()),
		chromedp.Flag("disable-background-networking", true))
	if os.Geteuid() == 0 {
		opts = append(opts, chromedp.Flag("no-sandbox", true))
	}
	alloc, cancelAlloc := chromedp.NewExecAllocator(t.Context(), opts...)
	defer cancelAlloc()
	page, cancelPage := chromedp.NewContext(alloc)
	defer cancelPage()
	ctx, cancel := context.WithTimeout(page, 30*time.Second)
	defer cancel()
	if err := chromedp.Do(ctx, chromedp.Navigate("http://browser.fixture.invalid/probe")); err != nil {
		t.Fatal(err)
	}
	title, err := chromedp.Run(ctx, chromedp.Title())
	if err != nil || !strings.Contains(title, "browser-chain-ok") || calls.Load() == 0 {
		t.Fatalf("Chrome failed chained proxy smoke: title=%s hops=%d err=%v", title, calls.Load(), err)
	}
}
