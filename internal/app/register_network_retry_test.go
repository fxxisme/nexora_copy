package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

func registerSOCKSRetryFixture(t *testing.T, destination string, drop bool, observe ...func(byte, []byte)) (string, *atomic.Int32) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	calls := &atomic.Int32{}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			calls.Add(1)
			go func() {
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(10 * time.Second))
				header := make([]byte, 2)
				if _, err := io.ReadFull(conn, header); err != nil {
					return
				}
				if _, err := io.CopyN(io.Discard, conn, int64(header[1])); err != nil {
					return
				}
				conn.Write([]byte{5, 0})
				request := make([]byte, 4)
				if _, err := io.ReadFull(conn, request); err != nil {
					return
				}
				length := 0
				switch request[3] {
				case 1:
					length = 4
				case 3:
					if _, err := io.ReadFull(conn, header[:1]); err != nil {
						return
					}
					length = int(header[0])
				case 4:
					length = 16
				default:
					return
				}
				address := make([]byte, length+2)
				if _, err := io.ReadFull(conn, address); err != nil || drop {
					return // Exactly the SOCKS CONNECT EOF seen in task logs.
				}
				for _, observer := range observe {
					observer(request[3], address[:length])
				}
				upstream, err := net.DialTimeout("tcp", destination, time.Second)
				if err != nil {
					return
				}
				defer upstream.Close()
				conn.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0})
				done := make(chan struct{})
				go func() { io.Copy(upstream, conn); close(done) }()
				io.Copy(conn, upstream)
				conn.Close()
				<-done
			}()
		}
	}()
	return "socks5://" + listener.Addr().String(), calls
}

func TestRegisterProxyHandshakeDisconnectRetryPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, method, protocol, message string
		retry                           bool
	}{
		{"CONNECT aborted read", http.MethodGet, "http", "curl: (56) Proxy CONNECT aborted", true},
		{"SOCKS closed read", http.MethodGet, "socks5", "curl: (97) connection to proxy closed", true},
		{"TLS peer disconnected read", http.MethodGet, "socks5", "curl: (35) BoringSSL SSL_connect: SSL_ERROR_SYSCALL in connection to auth.openai.com:443", true},
		{"TLS peer disconnected write", http.MethodPost, "socks5", "curl: (35) BoringSSL SSL_connect: SSL_ERROR_SYSCALL in connection to auth.openai.com:443", false},
		{"TLS wrong version", http.MethodGet, "socks5", "curl: (35) BoringSSL: error:100000f7:SSL routines:OPENSSL_internal:WRONG_VERSION_NUMBER", false},
		{"CONNECT aborted write", http.MethodPost, "http", "curl: (56) Proxy CONNECT aborted", false},
		{"SOCKS closed write", http.MethodPost, "socks5", "curl: (97) connection to proxy closed", false},
		{"CONNECT forbidden", http.MethodGet, "http", "curl: (56) CONNECT tunnel failed, response 403", false},
		{"CONNECT authentication", http.MethodGet, "http", "curl: (56) CONNECT tunnel failed, response 407", false},
		{"SOCKS version rejected", http.MethodGet, "socks5", "Received invalid version in initial SOCKS5 response.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := diagnoseProxyTransportError(errors.New(tc.message), tc.protocol+"://127.0.0.1:18000")
			if got := retryableRegisterRequestError(tc.method, err); got != tc.retry {
				t.Fatalf("retry=%t, want %t", got, tc.retry)
			}
		})
	}
}

func TestRegisterCurlTLSDisconnectRetriesCurrentRead(t *testing.T) {
	session, err := newRegisterSession("", 30, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.close()
	session.passwordConfirmed = true
	flowID := session.accessFlowID
	target := "https://auth.openai.com/fixture"
	targetURL, _ := url.Parse(target)
	session.client.Jar.SetCookies(targetURL, []*http.Cookie{{Name: "saved", Value: "fixture-cookie"}})
	calls := 0
	session.curl = upstreamDoerFunc(func(req *fhttp.Request) (*fhttp.Response, error) {
		calls++
		if req.Method != http.MethodGet || req.URL.String() != target || req.Header.Get("Cookie") != "saved=fixture-cookie" {
			t.Error("retry changed the request or lost session cookies")
		}
		if calls == 1 {
			return nil, errors.New("curl-impersonate failed: exit status 35: curl: (35) BoringSSL SSL_connect: SSL_ERROR_SYSCALL in connection to auth.openai.com:443")
		}
		return upstreamTestResponse(http.StatusOK, "fixture-ok"), nil
	})
	var progress []string
	ctx := context.WithValue(t.Context(), accountRepairProgressKey{}, func(message string) { progress = append(progress, message) })
	resp, err := session.do(ctx, http.MethodGet, target, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "fixture-ok" || calls != 2 || len(progress) != 1 {
		t.Fatalf("calls=%d progress=%d status=%d error=%v", calls, len(progress), resp.StatusCode, err)
	}
	if !session.passwordConfirmed || session.accessFlowID != flowID {
		t.Fatal("network retry reset authorization progress")
	}
}

func TestRegisterNetworkRetryRotatesAfterRepeatedSOCKSConnectEOF(t *testing.T) {
	for _, noRedirect := range []bool{false, true} {
		t.Run(fmt.Sprintf("noRedirect=%t", noRedirect), func(t *testing.T) {
			var writes, extractions atomic.Int32
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writes.Add(1)
				body, _ := io.ReadAll(r.Body)
				if r.Method != http.MethodPost || string(body) != `{"value":"preserved"}` ||
					r.Header.Get("Authorization") != "Bearer fixture-token" || r.Header.Get("Cookie") != "fixture=saved" {
					t.Error("request credentials/body/cookies changed on proxy replacement")
				}
				io.WriteString(w, `{"ok":true}`)
			}))
			defer upstream.Close()
			target, _ := url.Parse(upstream.URL)
			broken, brokenCalls := registerSOCKSRetryFixture(t, target.Host, true)
			working, workingCalls := registerSOCKSRetryFixture(t, target.Host, false)
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				extractions.Add(1)
				io.WriteString(w, working)
			}))
			defer api.Close()
			svc := &registerService{
				cfg:            RegisterConfig{ProxyAPI: RegisterProxyAPIConfig{Enabled: true, URL: "http://white.1024proxy.com/white/api"}},
				server:         &Server{cfg: Config{Proxy: api.URL}},
				proxyExitProbe: func(context.Context, string) (string, error) { return "198.51.100.10", nil },
			}
			session, err := newRegisterSession(broken, 30, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.close()
			session.proxyRoute = proxyRoute{URL: broken}
			svc.bindRegisterNetworkRetry(session)
			// The proxy routes the fixture hostname to this local TLS server.
			trustFixture := func() {
				session.client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
			}
			trustFixture()
			rotate := session.networkRetryProxy
			session.networkRetryProxy = func(ctx context.Context) error {
				if err := rotate(ctx); err != nil {
					return err
				}
				trustFixture()
				return nil
			}
			endpoint := "https://auth.openai.com/api/accounts/test"
			u, _ := url.Parse(endpoint)
			session.client.Jar.SetCookies(u, []*http.Cookie{{Name: "fixture", Value: "saved"}})
			session.passwordConfirmed = true
			device := session.accessFlowID
			var progress []string
			ctx := context.WithValue(t.Context(), accountRepairProgressKey{}, func(message string) { progress = append(progress, message) })
			var response *http.Response
			if noRedirect {
				response, err = session.doNoRedirect(ctx, http.MethodPost, endpoint, map[string]string{"Authorization": "Bearer fixture-token"}, map[string]string{"value": "preserved"})
			} else {
				response, err = session.do(ctx, http.MethodPost, endpoint, map[string]string{"Authorization": "Bearer fixture-token"}, map[string]string{"value": "preserved"})
			}
			if err != nil {
				t.Fatal(err)
			}
			io.Copy(io.Discard, response.Body)
			response.Body.Close()
			if brokenCalls.Load() != 2 || workingCalls.Load() != 1 || extractions.Load() != 1 || writes.Load() != 1 {
				t.Fatalf("old=%d new=%d extractions=%d upstream writes=%d", brokenCalls.Load(), workingCalls.Load(), extractions.Load(), writes.Load())
			}
			if !session.passwordConfirmed || session.accessFlowID != device || session.proxyRoute.URL != working ||
				session.networkProxyRotationsRemaining != 1 || !strings.Contains(strings.Join(progress, "\n"), "第 3/3 次") {
				t.Fatal("request retry lost task state, budget or progress")
			}
		})
	}
}

func TestRegisterNetworkRetryDoesNotReplayPossiblySubmittedWrites(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		writes bool
	}{
		{"ambiguous EOF", io.EOF, false},
		{"sent POST then redirect dial failed", &net.OpError{Op: "socks connect", Net: "tcp", Err: io.EOF}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, _ := newRegisterSession("", 30, nil)
			defer session.close()
			calls := 0
			session.client.Transport = mfaRoundTripper(func(r *http.Request) (*http.Response, error) {
				calls++
				if tc.writes {
					httptrace.ContextClientTrace(r.Context()).WroteHeaders()
				}
				return nil, tc.err
			})
			session.networkRetryProxy = func(context.Context) error {
				t.Fatal("possibly submitted POST rotated proxy")
				return nil
			}
			response, err := session.do(t.Context(), http.MethodPost, "https://auth.openai.com/api/accounts/test", nil, map[string]string{"value": "test"})
			if response != nil || err == nil || calls != 1 {
				t.Fatalf("ambiguous POST was replayed: calls=%d error=%v", calls, err)
			}
		})
	}
}

func TestRegisterNetworkRetryStopsForResponsesAndCancellation(t *testing.T) {
	for _, status := range []int{400, 401, 403, 407, 429, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			session, _ := newRegisterSession("", 30, nil)
			defer session.close()
			calls := 0
			session.client.Transport = mfaRoundTripper(func(r *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":"rejected"}`)), Request: r}, nil
			})
			response, err := session.do(t.Context(), http.MethodGet, "https://chatgpt.com/backend-api/me", nil, nil)
			if err != nil || calls != 1 || response.StatusCode != status {
				t.Fatalf("HTTP response retried: calls=%d error=%v", calls, err)
			}
			response.Body.Close()
		})
	}
	session, _ := newRegisterSession("", 30, nil)
	defer session.close()
	calls := 0
	session.client.Transport = mfaRoundTripper(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, &net.OpError{Op: "socks connect", Net: "tcp", Err: io.EOF}
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = context.WithValue(ctx, accountRepairProgressKey{}, func(string) { cancel() })
	_, err := session.do(ctx, http.MethodPost, "https://auth.openai.com/api/accounts/test", nil, map[string]string{"value": "test"})
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("canceled retry continued: calls=%d error=%v", calls, err)
	}
}

func TestRegisterCurlFailureDoesNotReplayOnStandardTransport(t *testing.T) {
	for _, exitCode := range []int{7, 56} {
		t.Run(fmt.Sprint(exitCode), func(t *testing.T) {
			session, _ := newRegisterSession("", 30, nil)
			defer session.close()
			curlCalls, standardCalls := 0, 0
			session.curl = upstreamDoerFunc(func(_ *fhttp.Request) (*fhttp.Response, error) {
				curlCalls++
				return nil, exec.Command("sh", "-c", fmt.Sprintf("exit %d", exitCode)).Run()
			})
			session.client.Transport = mfaRoundTripper(func(*http.Request) (*http.Response, error) {
				standardCalls++
				return nil, errors.New("unexpected standard transport")
			})
			// Inspect one attempt; the outer retry handles pre-connect exits.
			_, err := session.doBytesOnce(t.Context(), http.MethodPost, "https://auth.openai.com/api/accounts/test", nil, []byte(`{}`), nil)
			var notSent *registerRequestNotSentError
			if err == nil || curlCalls != 1 || standardCalls != 0 || errors.As(err, &notSent) != (exitCode == 7) {
				t.Fatalf("curl network failure replayed or misclassified: curl=%d standard=%d error=%v", curlCalls, standardCalls, err)
			}
		})
	}
}

func TestRegisterCurlStartupFailureUsesStandardTransportOnce(t *testing.T) {
	session, _ := newRegisterSession("", 30, nil)
	defer session.close()
	session.curl = &curlImpersonateClient{binGetter: func() (string, error) {
		return "", errors.New("fixture binary unavailable")
	}}
	calls := 0
	session.client.Transport = mfaRoundTripper(func(r *http.Request) (*http.Response, error) {
		calls++
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{"value":"preserved"}` {
			t.Fatal("curl startup failure lost the request body")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
	})
	response, err := session.do(t.Context(), http.MethodPost, "https://auth.openai.com/api/accounts/test", nil, map[string]string{"value": "preserved"})
	if err != nil || calls != 1 || session.curl != nil {
		t.Fatalf("startup fallback: calls=%d error=%v", calls, err)
	}
	response.Body.Close()
}

func TestRegisterNetworkRetryBoundCannotBeMultipliedByCaller(t *testing.T) {
	session, _ := newRegisterSession("", 30, nil)
	defer session.close()
	calls, rotations := 0, 0
	session.networkProxyRotationsRemaining = 0
	session.networkRetryProxy = func(context.Context) error { rotations++; return nil }
	session.client.Transport = mfaRoundTripper(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, &net.OpError{Op: "socks connect", Net: "tcp", Err: io.EOF}
	})
	err := runAccountNetworkRetry(t.Context(), "检查添加密码资格", func() error {
		_, err := session.do(t.Context(), http.MethodGet, "https://chatgpt.com/backend-api/accounts/add_password/eligibility", nil, nil)
		return err
	}, nil, nil)
	var exhausted *accountNetworkRetryExhaustedError
	if !errors.As(err, &exhausted) || calls != 3 || rotations != 0 {
		t.Fatalf("nested retries exceeded request/rotation budget: requests=%d rotations=%d error=%v", calls, rotations, err)
	}
}

func TestRegisterProxyAPIConnectionDiagnosticsRedactDetails(t *testing.T) {
	for _, tc := range []struct {
		err   error
		label string
	}{
		{fmt.Errorf("https://supplier.invalid/?secret=value: %w", io.EOF), "连接提前关闭"},
		{&net.DNSError{Name: "secret.supplier.invalid", Err: "no such host"}, "DNS 解析失败"},
		{fmt.Errorf("supplier password: %w", context.DeadlineExceeded), "请求超时"},
		{errors.New("https://user:secret@supplier.invalid: connection reset by peer"), "连接被重置"},
	} {
		if got := registerProxyAPIConnectionReason(tc.err); got != tc.label {
			t.Fatalf("unsafe/incorrect transport diagnosis: %q", got)
		}
	}
}
