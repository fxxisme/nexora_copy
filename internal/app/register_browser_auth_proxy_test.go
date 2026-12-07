package app

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
)

const browserFixtureProxyPassword = "fixture-proxy-password"

func browserFixturePipe(local net.Conn, source io.Reader, upstream net.Conn) {
	defer local.Close()
	defer upstream.Close()
	done := make(chan struct{})
	go func() { _, _ = io.Copy(upstream, source); _ = upstream.Close(); close(done) }()
	_, _ = io.Copy(local, upstream)
	_ = local.Close()
	<-done
}

// All addresses terminate locally, even if Chrome makes background requests.
// Only the declared hostname is accepted, so a direct/DNS fallback cannot pass.
func browserAuthenticatedGatewayFixture(t *testing.T, protocol, destination, hostname string) (string, *atomic.Int32) {
	t.Helper()
	calls := &atomic.Int32{}
	accept := func(user, password string) bool {
		return strings.HasPrefix(user, "fixture-region-US-sid-") && password == browserFixtureProxyPassword
	}
	withCredentials := func(raw string) string {
		u, _ := url.Parse(raw)
		u.User = url.UserPassword("fixture-region-US-sid-first-t-10", browserFixtureProxyPassword)
		return u.String()
	}
	if protocol == "http" {
		transport := &http.Transport{}
		t.Cleanup(transport.CloseIdleConnections)
		gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			encoded := strings.TrimPrefix(request.Header.Get("Proxy-Authorization"), "Basic ")
			decoded, _ := base64.StdEncoding.DecodeString(encoded)
			user, password, _ := strings.Cut(string(decoded), ":")
			if !accept(user, password) {
				w.WriteHeader(http.StatusProxyAuthRequired)
				return
			}
			if request.Host != hostname {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			calls.Add(1)
			if request.Method == http.MethodConnect {
				upstream, err := net.DialTimeout("tcp", destination, time.Second)
				if err != nil {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				local, rw, err := w.(http.Hijacker).Hijack()
				if err != nil {
					upstream.Close()
					return
				}
				rw.WriteString("HTTP/1.1 200 Connection established\r\n\r\n")
				rw.Flush()
				browserFixturePipe(local, rw, upstream)
				return
			}
			next := request.Clone(request.Context())
			next.URL.Scheme, next.URL.Host, next.RequestURI = "http", destination, ""
			next.Header.Del("Proxy-Authorization")
			response, err := transport.RoundTrip(next)
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			defer response.Body.Close()
			for name, values := range response.Header {
				w.Header()[name] = values
			}
			w.WriteHeader(response.StatusCode)
			io.Copy(w, response.Body)
		}))
		t.Cleanup(gateway.Close)
		return withCredentials(gateway.URL), calls
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			local, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer local.Close()
				local.SetDeadline(time.Now().Add(10 * time.Second))
				header := make([]byte, 2)
				if _, err := io.ReadFull(local, header); err != nil || header[0] != 5 {
					return
				}
				methods := make([]byte, int(header[1]))
				if _, err := io.ReadFull(local, methods); err != nil {
					return
				}
				if !strings.ContainsRune(string(methods), 2) {
					local.Write([]byte{5, 255})
					return
				}
				local.Write([]byte{5, 2})
				if _, err := io.ReadFull(local, header); err != nil || header[0] != 1 {
					return
				}
				user := make([]byte, int(header[1]))
				if _, err := io.ReadFull(local, user); err != nil {
					return
				}
				if _, err := io.ReadFull(local, header[:1]); err != nil {
					return
				}
				password := make([]byte, int(header[0]))
				if _, err := io.ReadFull(local, password); err != nil {
					return
				}
				if !accept(string(user), string(password)) {
					local.Write([]byte{1, 1})
					return
				}
				local.Write([]byte{1, 0})
				command := make([]byte, 5)
				if _, err := io.ReadFull(local, command); err != nil || command[0] != 5 || command[1] != 1 || command[3] != 3 {
					return
				}
				address := make([]byte, int(command[4])+2)
				if _, err := io.ReadFull(local, address); err != nil {
					return
				}
				port := int(binary.BigEndian.Uint16(address[len(address)-2:]))
				if net.JoinHostPort(string(address[:len(address)-2]), strconv.Itoa(port)) != hostname {
					local.Write([]byte{5, 2, 0, 1, 127, 0, 0, 1, 0, 0})
					return
				}
				upstream, err := net.DialTimeout("tcp", destination, time.Second)
				if err != nil {
					return
				}
				calls.Add(1)
				local.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0})
				browserFixturePipe(local, local, upstream)
			}()
		}
	}()
	return withCredentials("socks5://" + listener.Addr().String()), calls
}

func authenticatedBrowserFixtureSession(t *testing.T, gateway string, chained bool) (*registerSession, string) {
	t.Helper()
	session, err := newRegisterSession(gateway, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.close)
	if chained {
		session.systemProxyURL, _ = browserOuterProxyFixture(t, gateway)
		if err := session.switchRegisterProxy(gateway); err != nil {
			t.Fatal(err)
		}
	}
	selected, err := session.registerBrowserProxyURL(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(selected)
	if err != nil || u.User != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" {
		t.Fatal("Chrome did not receive a credential-free loopback HTTP proxy")
	}
	again, err := session.registerBrowserProxyURL(t.Context(), "")
	if err != nil || again != selected || session.proxyURL != gateway {
		t.Fatal("opening the browser changed the task's proxy/session")
	}
	return session, selected
}

func TestRegisterBrowserAuthenticatedProxyRoutesAndTLS(t *testing.T) {
	for _, protocol := range []string{"http", "socks5"} {
		for _, chained := range []bool{false, true} {
			for _, secure := range []bool{false, true} {
				name := protocol + "/chained=" + strconv.FormatBool(chained) + "/tls=" + strconv.FormatBool(secure)
				t.Run(name, func(t *testing.T) {
					originCalls := &atomic.Int32{}
					handler := http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
						originCalls.Add(1)
						if request.Header.Get("Proxy-Authorization") != "" || request.Header.Get("X-Forwarded-For") != "" {
							t.Error("local proxy authentication/metadata leaked to the origin")
						}
						io.Copy(w, request.Body)
					})
					var target *httptest.Server
					if secure {
						target = httptest.NewTLSServer(handler)
					} else {
						target = httptest.NewServer(handler)
					}
					defer target.Close()
					address, _ := url.Parse(target.URL)
					hostname := net.JoinHostPort("example.com", address.Port())
					gateway, calls := browserAuthenticatedGatewayFixture(t, protocol, address.Host, hostname)
					_, selected := authenticatedBrowserFixtureSession(t, gateway, chained)
					transport, _ := newProxyHTTPTransport(selected)
					defer transport.CloseIdleConnections()
					if secure {
						transport.TLSClientConfig = target.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
					}
					client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
					response, err := client.Post(address.Scheme+"://"+hostname+"/probe", "text/plain", strings.NewReader("through-authenticated-proxy"))
					if err != nil {
						t.Fatal(err)
					}
					body, err := io.ReadAll(response.Body)
					response.Body.Close()
					if err != nil || response.StatusCode != 200 || string(body) != "through-authenticated-proxy" || calls.Load() != 1 || originCalls.Load() != 1 {
						t.Fatalf("authenticated forwarding failed: status=%d proxy=%d origin=%d err=%v", response.StatusCode, calls.Load(), originCalls.Load(), err)
					}
				})
			}
		}
	}
}

func TestRegisterBrowserAuthenticatedProxyRotationAndClose(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "fixture")
	}))
	defer target.Close()
	address, _ := url.Parse(target.URL)
	gateway, _ := browserAuthenticatedGatewayFixture(t, "socks5", address.Host, "example.com:443")
	session, first := authenticatedBrowserFixtureSession(t, gateway, true)
	parsed, _ := url.Parse(gateway)
	parsed.User = url.UserPassword("fixture-region-US-sid-second-t-10", browserFixtureProxyPassword)
	if err := session.switchRegisterProxy(parsed.String()); err != nil {
		t.Fatal(err)
	}
	second, err := session.registerBrowserProxyURL(t.Context(), "")
	if err != nil || second == first || session.proxyURL != parsed.String() {
		t.Fatal("browser retained authentication for the previous sid")
	}
	firstURL, _ := url.Parse(first)
	if conn, err := net.DialTimeout("tcp", firstURL.Host, time.Second); err == nil {
		conn.Close()
		t.Fatal("old browser authentication proxy was not closed")
	}
	secondURL, _ := url.Parse(second)
	conn, err := net.DialTimeout("tcp", secondURL.Host, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	io.WriteString(conn, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
	// The fixture forwards a local HTTP server inside the CONNECT tunnel.
	reply := make([]byte, len("HTTP/1.1 200 Connection established\r\n\r\n"))
	if _, err := io.ReadFull(conn, reply); err != nil || !strings.Contains(string(reply), "200") {
		t.Fatalf("new authenticated tunnel did not connect: %v", err)
	}
	session.close()
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("session close left a hijacked browser tunnel open")
	} else if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatal("session close did not interrupt the active browser tunnel")
	}
}

func TestRegisterBrowserAuthenticatedProxyRejectsInvalidCredentials(t *testing.T) {
	for _, protocol := range []string{"http", "socks5"} {
		t.Run(protocol, func(t *testing.T) {
			originCalls := &atomic.Int32{}
			target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				originCalls.Add(1)
			}))
			defer target.Close()
			address, _ := url.Parse(target.URL)
			gateway, calls := browserAuthenticatedGatewayFixture(t, protocol, address.Host, "example.com:443")
			u, _ := url.Parse(gateway)
			u.User = url.UserPassword(u.User.Username(), "incorrect-password")
			_, selected := authenticatedBrowserFixtureSession(t, u.String(), true)
			transport, _ := newProxyHTTPTransport(selected)
			defer transport.CloseIdleConnections()
			client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
			response, err := client.Get("https://example.com:443/probe")
			if response != nil {
				response.Body.Close()
			}
			if err == nil || calls.Load() != 0 || originCalls.Load() != 0 {
				t.Fatal("rejected proxy credentials reached the origin or bypassed the proxy")
			}
			if strings.Contains(err.Error(), "incorrect-password") || strings.Contains(err.Error(), u.User.Username()) {
				t.Fatal("browser proxy error exposed upstream credentials")
			}
		})
	}
}

func TestRegisterBrowserAuthenticatedProxyPreservesTLSVerification(t *testing.T) {
	originCalls := &atomic.Int32{}
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		originCalls.Add(1)
	}))
	defer target.Close()
	address, _ := url.Parse(target.URL)
	hostname := "certificate-mismatch.invalid:" + address.Port()
	gateway, calls := browserAuthenticatedGatewayFixture(t, "socks5", address.Host, hostname)
	_, selected := authenticatedBrowserFixtureSession(t, gateway, true)
	transport, _ := newProxyHTTPTransport(selected)
	defer transport.CloseIdleConnections()
	transport.TLSClientConfig = target.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	response, err := client.Get("https://" + hostname + "/probe")
	if response != nil {
		response.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "certificate") || calls.Load() != 1 || originCalls.Load() != 0 {
		t.Fatalf("proxy bypassed target certificate verification: proxy=%d origin=%d err=%v", calls.Load(), originCalls.Load(), err)
	}
}

func TestRegisterBrowserAuthenticatedProxyChromeSmoke(t *testing.T) {
	if os.Getenv("CHATGPT2API_CHROME_PROXY_SMOKE") != "1" {
		t.Skip("set CHATGPT2API_CHROME_PROXY_SMOKE=1 for local Chrome proxy smoke")
	}
	chrome, err := findSentinelChrome()
	if err != nil {
		t.Fatal(err)
	}
	for _, protocol := range []string{"http", "socks5"} {
		t.Run(protocol, func(t *testing.T) {
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				io.WriteString(w, "<!doctype html><title>authenticated-proxy-ok</title>")
			}))
			defer target.Close()
			address, _ := url.Parse(target.URL)
			hostname := "browser.fixture.invalid:" + address.Port()
			gateway, calls := browserAuthenticatedGatewayFixture(t, protocol, address.Host, hostname)
			_, selected := authenticatedBrowserFixtureSession(t, gateway, true)
			opts := append([]chromedp.ExecAllocatorOption{}, chromedp.DefaultExecAllocatorOptions[:]...)
			opts = append(opts, chromedp.ExecPath(chrome), remote.WebSocket,
				chromedp.ProxyServer(selected), chromedp.UserDataDir(t.TempDir()),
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
			if err := chromedp.Do(ctx, chromedp.Navigate("http://"+hostname+"/probe")); err != nil {
				t.Fatal(err)
			}
			title, err := chromedp.Run(ctx, chromedp.Title())
			if err != nil || title != "authenticated-proxy-ok" || calls.Load() == 0 {
				t.Fatalf("Chrome authenticated proxy failed: calls=%d err=%v", calls.Load(), err)
			}
		})
	}
}
