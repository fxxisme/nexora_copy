package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

func stickyProxyFixture(t *testing.T, batch func(int) string, probe func(context.Context, string) (string, error), quantity ...int) (*registerService, RegisterConfig, *atomic.Int32) {
	t.Helper()
	count := 5
	if len(quantity) > 0 {
		count = quantity[0]
	}
	calls := &atomic.Int32{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("num") != strconv.Itoa(count) || r.URL.Query().Get("time") != "120" ||
			r.URL.Query().Get("region") != "US" || r.URL.Query().Get("key") != "private-api-key" {
			t.Error("batch extraction did not preserve num/credentials/region or enable Sticky mode")
		}
		io.WriteString(w, batch(int(calls.Add(1))))
	}))
	t.Cleanup(api.Close)
	cfg := RegisterConfig{Threads: 10, ProxyAPI: RegisterProxyAPIConfig{
		Enabled: true, URL: fmt.Sprintf("http://white.1024proxy.com/white/api?region=US&num=%d&key=private-api-key", count), Protocol: "http",
	}}
	service := &registerService{server: &Server{cfg: Config{Proxy: api.URL}}, cfg: cfg, proxyExitProbe: probe}
	return service, cfg, calls
}

func stickyProxyList(first, count int) string {
	var out strings.Builder
	for i := first; i < first+count; i++ {
		fmt.Fprintf(&out, "192.0.2.1:%d\n", i)
	}
	return out.String()
}

func stickyExitForPort(_ context.Context, raw string) (string, error) {
	u, _ := url.Parse(raw)
	n, _ := strconv.Atoi(u.Port())
	return fmt.Sprintf("198.51.%d.%d", n/256, n%256), nil
}

func TestStickyProxyConcurrentExclusiveBatchAndRelease(t *testing.T) {
	s, cfg, calls := stickyProxyFixture(t, func(int) string { return stickyProxyList(10000, 20000) }, stickyExitForPort, 20000)
	const workers = 30
	var wg sync.WaitGroup
	leases := make(chan *registerProxyLease, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			route, err := s.resolveRegisterTaskProxy(t.Context(), cfg)
			if err != nil {
				t.Error(err)
				return
			}
			leases <- route.lease
		}()
	}
	wg.Wait()
	close(leases)
	seen := map[string]bool{}
	for lease := range leases {
		if seen[lease.exit] {
			t.Fatal("concurrent workers shared an exit")
		}
		seen[lease.exit] = true
		lease.release()
		lease.release()
	}
	pool := s.registerProxyPool()
	if len(seen) != workers || calls.Load() != 1 || len(pool.exits) != 0 || len(pool.urls) != 0 ||
		len(pool.pending) != 20000-workers {
		t.Fatalf("batch/release mismatch: leases=%d calls=%d active=%d pending=%d", len(seen), calls.Load(), len(pool.exits), len(pool.pending))
	}
}

func TestStickyProxyDeduplicatesRealExitAcrossPortsAndRefills(t *testing.T) {
	s, cfg, calls := stickyProxyFixture(t, func(n int) string {
		if n == 1 {
			return stickyProxyList(10001, 3)
		}
		return stickyProxyList(10004, 2)
	}, func(_ context.Context, raw string) (string, error) {
		if strings.HasSuffix(raw, ":10002") {
			return "", errors.New("probe failed")
		}
		if strings.HasSuffix(raw, ":10003") {
			return "198.51.100.1", nil // another port, same real exit
		}
		if strings.HasSuffix(raw, ":10001") {
			return "198.51.100.1", nil
		}
		return stickyExitForPort(t.Context(), raw)
	})
	first, err := s.resolveRegisterTaskProxy(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer first.release()
	second, err := s.resolveRegisterTaskProxy(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer second.release()
	if calls.Load() != 2 || second.URL != "http://192.0.2.1:10004" || first.lease.exit == second.lease.exit {
		t.Fatal("different ports were mistaken for different exits, or failed candidates reused")
	}
}

func TestStickyProxyRotationRetainsHandleAndExcludesPreviousExits(t *testing.T) {
	s, cfg, calls := stickyProxyFixture(t, func(int) string { return stickyProxyList(10001, 5) }, func(ctx context.Context, raw string) (string, error) {
		if strings.HasSuffix(raw, ":10003") {
			return "198.51.39.17", nil // same exit as 10001; must not rotate back
		}
		return stickyExitForPort(ctx, raw)
	})
	first, err := s.resolveRegisterTaskProxy(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer first.release()
	peer, err := s.resolveRegisterTaskProxy(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.release()
	session, _ := newRegisterSession(first.URL, 30, nil)
	defer session.close()
	session.proxyRoute = first
	endpoint, _ := url.Parse("https://auth.openai.com")
	session.client.Jar.SetCookies(endpoint, []*http.Cookie{{Name: "session", Value: "preserved"}})
	session.passwordConfirmed = true
	session.accessFlowID = "preserved-flow"
	if err := s.rotateRegisterProxyLease(t.Context(), session, cfg); err != nil {
		t.Fatal(err)
	}
	if session.proxyRoute.lease != first.lease || first.current().URL != "http://192.0.2.1:10004" ||
		session.proxyRoute.lease.exit == peer.lease.exit || calls.Load() != 1 ||
		!session.passwordConfirmed || session.accessFlowID != "preserved-flow" ||
		session.client.Jar.Cookies(endpoint)[0].Value != "preserved" {
		t.Fatal("rotation lost state, handle or peer exclusivity")
	}
	// A follow-up MFA session holding the original route picks up the change.
	next, _ := newRegisterSession(first.URL, 30, nil)
	defer next.close()
	next.proxyRoute = first
	if err := next.ensureRegisterProxyLease(t.Context()); err != nil || next.proxyURL != first.current().URL {
		t.Fatalf("next step reused old gateway: %v", err)
	}
}

func TestStickyProxyFailedRotationPreservesOldLeaseAndCancellation(t *testing.T) {
	s, cfg, _ := stickyProxyFixture(t, func(int) string { return stickyProxyList(10001, 20) },
		func(context.Context, string) (string, error) { return "198.51.100.1", nil })
	route, err := s.resolveRegisterTaskProxy(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer route.release()
	session, _ := newRegisterSession(route.URL, 30, nil)
	defer session.close()
	session.proxyRoute = route
	if err := s.rotateRegisterProxyLease(t.Context(), session, cfg); err == nil {
		t.Fatal("rotation accepted repeated exit")
	}
	if session.proxyRoute.lease != route.lease || session.proxyURL != route.URL ||
		route.lease.pool.exits[route.lease.exit] != route.lease {
		t.Fatal("failed allocation released or replaced active reservation")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.acquireRegisterProxyLease(ctx, cfg, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled allocation continued: %v", err)
	}
	route.releaseUnlessShared(context.WithValue(t.Context(), accountRepairProxyKey{}, accountRepairProxy{route: route}))
	if route.lease.released {
		t.Fatal("nested helper released task-owned lease")
	}
}

func TestStickyProxyExpiredCacheAndActiveLeaseRotate(t *testing.T) {
	s, cfg, calls := stickyProxyFixture(t, func(n int) string { return stickyProxyList(10000+n*10, 2) }, stickyExitForPort)
	route, err := s.resolveRegisterTaskProxy(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer route.release()
	pool := s.registerProxyPool()
	pool.mu.Lock()
	pool.pending[0].expiresAt = time.Now().Add(-time.Second)
	route.lease.candidate.expiresAt = time.Now().Add(10 * time.Second)
	pool.mu.Unlock()
	session, _ := newRegisterSession(route.URL, 30, nil)
	defer session.close()
	session.proxyRoute = route
	if err := session.ensureRegisterProxyLease(t.Context()); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || session.proxyURL != "http://192.0.2.1:10020" {
		t.Fatal("expired cache entry or lease reused")
	}
}

func TestStickyProxyProbeRequiresStablePublicIPOnFreshConnections(t *testing.T) {
	for _, tc := range []struct {
		name string
		body []string
		ok   bool
	}{
		{"sticky", []string{"198.51.100.10", "198.51.100.10"}, true},
		{"rotating", []string{"198.51.100.10", "198.51.100.11"}, false},
		{"private", []string{"127.0.0.1"}, false},
		{"invalid", []string{"<html>refused</html>"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			session, _ := newRegisterSession("", 30, nil)
			defer session.close()
			session.client.Transport = mfaRoundTripper(func(req *http.Request) (*http.Response, error) {
				body := tc.body[calls]
				calls++
				if req.URL.Hostname() != "ipinfo.io" || req.URL.Query().Get("check") == "" {
					t.Fatal("unexpected egress probe request")
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			exit, err := probeRegisterProxyExitWithSession(t.Context(), session)
			if (err == nil) != tc.ok || (tc.ok && (exit != tc.body[0] || calls != 2)) {
				t.Fatalf("exit=%s calls=%d err=%v", exit, calls, err)
			}
		})
	}
}

func TestStickyProxyBatchParserAndDuration(t *testing.T) {
	for _, body := range []string{
		"192.0.2.1:8000\n192.0.2.1:8001\n192.0.2.1:8000\n",
		`{"data":{"list":["192.0.2.1:8000", "192.0.2.1:8001"]}}`,
		`["192.0.2.1:8000\n192.0.2.1:8001"]`,
	} {
		routes, err := parseRegisterProxyAPIBatchResponse([]byte(body), "socks5")
		if err != nil || len(routes) != 2 || routes[1] != "socks5://192.0.2.1:8001" {
			t.Fatalf("batch lost entries: count=%d err=%v", len(routes), err)
		}
	}
	cfg := RegisterProxyAPIConfig{Enabled: true, URL: "https://white.1024proxy.com/white/api?time=10&num=1&key=private"}
	originalURL := cfg.URL
	api, lifetime, err := stickyRegisterProxyAPI(cfg)
	u, _ := url.Parse(api.URL)
	if err != nil || lifetime != 10*time.Minute || u.Query().Get("num") != "1" || cfg.URL != originalURL {
		t.Fatal("Sticky query normalization changed saved settings or duration")
	}
	for _, raw := range []string{
		"https://white.1024proxy.com/white/api?time=0",
		"https://white.1024proxy.com/white/api?time=121",
		"https://supplier.invalid/api",
	} {
		_, _, err := stickyRegisterProxyAPI(RegisterProxyAPIConfig{Enabled: true, URL: raw})
		if err == nil {
			t.Fatal("unsupported Sticky configuration accepted")
		}
	}
}

func TestStickyProxyUsesConfiguredQuantityAndRefills(t *testing.T) {
	for _, count := range []int{1, 3, 7} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			s, cfg, calls := stickyProxyFixture(t, func(batch int) string {
				return stickyProxyList(10000+batch*100, count)
			}, stickyExitForPort, count)
			var messages []string
			ctx := context.WithValue(t.Context(), accountRepairProgressKey{}, func(message string) {
				messages = append(messages, message)
			})
			for range count + 1 {
				route, err := s.resolveRegisterTaskProxy(ctx, cfg)
				if err != nil {
					t.Fatal(err)
				}
				route.release()
			}
			if calls.Load() != 2 || len(s.registerProxyPool().pending) != count-1 {
				t.Fatalf("configured batch not consumed before refill: calls=%d", calls.Load())
			}
			if !strings.Contains(strings.Join(messages, "\n"), fmt.Sprintf("按 API num=%d 提取", count)) {
				t.Fatal("progress did not reflect configured batch size")
			}
		})
	}
}

func TestStickyProxyQuantityValidationAndOmittedSupplierDefault(t *testing.T) {
	base := "https://white.1024proxy.com/white/api?key=private"
	for _, value := range []string{"1", "5", "20000", "20001"} {
		cfg, _, err := stickyRegisterProxyAPI(RegisterProxyAPIConfig{Enabled: true, URL: base + "&num=" + value})
		u, _ := url.Parse(cfg.URL)
		if err != nil || u.Query().Get("num") != value {
			t.Fatalf("configured quantity was changed: num=%s err=%v", value, err)
		}
	}
	cfg, _, err := stickyRegisterProxyAPI(RegisterProxyAPIConfig{Enabled: true, URL: base})
	u, _ := url.Parse(cfg.URL)
	if err != nil || u.Query().Has("num") {
		t.Fatal("missing quantity was replaced with a hardcoded default")
	}
	for _, value := range []string{"", "0", "-1", "abc", "1.5", "2&num=3"} {
		_, _, err := stickyRegisterProxyAPI(RegisterProxyAPIConfig{Enabled: true, URL: base + "&num=" + value})
		if err == nil || !strings.Contains(err.Error(), "num") || strings.Contains(err.Error(), "private") {
			t.Fatalf("invalid quantity not rejected safely: err=%v", err)
		}
	}
	// A supplier can return more than the formerly hardcoded 20k limit.
	routes, err := parseRegisterProxyAPIBatchResponse([]byte(stickyProxyList(10000, 20001)), "http")
	if err != nil || len(routes) != 20001 {
		t.Fatalf("parser still caps quantity at 20k: count=%d err=%v", len(routes), err)
	}
}

func TestStickyProxyEachSafeNetworkRetryChangesIPAndKeepsCookies(t *testing.T) {
	s, cfg, _ := stickyProxyFixture(t, func(int) string { return stickyProxyList(10001, 3) }, stickyExitForPort)
	route, err := s.resolveRegisterTaskProxy(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer route.release()
	jar, _ := cookiejar.New(nil)
	session := &registerSession{client: &http.Client{Jar: jar}, proxyRoute: route, proxyURL: route.URL}
	defer session.close()
	s.bindRegisterNetworkRetry(session)
	urls := []string{}
	resp, err := session.requestWithNetworkRetry(t.Context(), http.MethodGet, "https://auth.openai.com/test", true, func() (*http.Response, error) {
		urls = append(urls, session.proxyURL)
		if len(urls) < 3 {
			return nil, io.EOF
		}
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	})
	if err != nil || resp == nil || len(urls) != 3 || urls[0] == urls[1] || urls[1] == urls[2] ||
		session.client.Jar != jar || session.proxyRoute.lease != route.lease {
		t.Fatalf("retry failed to rotate and preserve state: routes=%v err=%v", urls, err)
	}
}

func TestStickyProxyTaskFailureReleasesAndRepairReadsCurrentHandle(t *testing.T) {
	s, cfg, _ := stickyProxyFixture(t, func(int) string { return stickyProxyList(10001, 5) }, stickyExitForPort)
	// Failure before a mailbox is created still releases the task allocation.
	if ok, err := s.runRegisterTask(t.Context(), cfg, 1); ok || err == nil {
		t.Fatal("fixture should fail without a configured mail provider")
	}
	pool := s.registerProxyPool()
	if len(pool.exits) != 0 || len(pool.urls) != 0 {
		t.Fatal("early task failure leaked its lease")
	}
	route, err := s.resolveRegisterTaskProxy(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer route.release()
	ctx := context.WithValue(t.Context(), accountRepairProxyKey{}, accountRepairProxy{route: route, ref: "dynamic"})
	session, _ := newRegisterSession(route.URL, 30, nil)
	defer session.close()
	session.proxyRoute = route
	if err := s.rotateRegisterProxyLease(ctx, session, cfg); err != nil {
		t.Fatal(err)
	}
	for _, getter := range []func(context.Context) (proxyRoute, error){
		s.accountRepairProxyRoute,
		func(ctx context.Context) (proxyRoute, error) { return s.server.accountLoginProxyRoute(ctx, Account{}) },
	} {
		current, err := getter(ctx)
		if err != nil || current.URL != session.proxyURL || current.lease != route.lease {
			t.Fatal("repair follow-up step reused a stale route")
		}
	}
}

func TestStickyProxyCanceledProbeAndWaitingAllocatorRelease(t *testing.T) {
	entered := make(chan struct{}, 1)
	s, cfg, _ := stickyProxyFixture(t, func(int) string { return stickyProxyList(10001, 3) },
		func(ctx context.Context, _ string) (string, error) {
			entered <- struct{}{}
			<-ctx.Done()
			return "", ctx.Err()
		})
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() {
		_, err := s.resolveRegisterTaskProxy(ctx, cfg)
		result <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("allocation never started its probe")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled probe lost its cause: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled probe did not stop")
	}
	pool := s.registerProxyPool()
	pool.mu.Lock()
	if len(pool.probing) != 0 || len(pool.urls) != 0 || len(pool.exits) != 0 {
		t.Error("canceled probe leaked reservations")
	}
	waiting := make(chan struct{})
	pool.pending = nil
	pool.filling = waiting
	pool.mu.Unlock()
	ctx, cancel = context.WithCancel(t.Context())
	go func() {
		_, err := s.acquireRegisterProxyLease(ctx, cfg, nil)
		result <- err
	}()
	select {
	case <-result:
		t.Fatal("waiter did not wait for the in-progress batch")
	case <-time.After(10 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatal("canceled waiter lost cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("canceled waiter stayed blocked on batch extraction")
	}
	pool.mu.Lock()
	pool.filling = nil
	close(waiting)
	pool.mu.Unlock()
}

func TestStickyProxyCloudflareRotationUsesSameExclusivePool(t *testing.T) {
	s, cfg, _ := stickyProxyFixture(t, func(int) string { return stickyProxyList(10001, 4) }, stickyExitForPort)
	route, err := s.resolveRegisterTaskProxy(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer route.release()
	peer, err := s.resolveRegisterTaskProxy(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.release()
	session, _ := newRegisterSession(route.URL, 30, nil)
	defer session.close()
	session.proxyRoute = route
	var seen []string
	resp, err := session.requestWithProxyRotation(t.Context(), "https://auth.openai.com/test", func() (*http.Response, error) {
		seen = append(seen, session.proxyURL)
		status, header := 200, http.Header{}
		if len(seen) < 3 {
			status, header = 403, http.Header{"Cf-Mitigated": {"challenge"}}
		}
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader("fixture"))}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(seen) != 3 || seen[0] == seen[1] || seen[1] == seen[2] ||
		seen[1] == peer.URL || seen[2] == peer.URL || session.proxyRotationsRemaining != 0 {
		t.Fatalf("Cloudflare switch bypassed allocation: routes=%v", seen)
	}
}

func TestStickyProxyTransportInstallFailureReleasesReplacementOnly(t *testing.T) {
	s, cfg, _ := stickyProxyFixture(t, func(int) string { return stickyProxyList(10001, 3) }, stickyExitForPort)
	route, err := s.resolveRegisterTaskProxy(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer route.release()
	session, _ := newRegisterSession(route.URL, 30, nil)
	defer session.close()
	session.proxyRoute = route
	session.curl = upstreamDoerFunc(func(*fhttp.Request) (*fhttp.Response, error) {
		return nil, errors.New("fixture transport cannot be replaced")
	})
	if err := s.rotateRegisterProxyLease(t.Context(), session, cfg); err == nil {
		t.Fatal("transport fixture should reject installation")
	}
	pool := s.registerProxyPool()
	if len(pool.urls) != 1 || len(pool.exits) != 1 || pool.urls[route.URL] != route.lease ||
		route.lease.released || session.proxyURL != route.URL || session.proxyRoute.lease != route.lease {
		t.Fatal("failed install released the original lease or leaked its replacement")
	}
}
