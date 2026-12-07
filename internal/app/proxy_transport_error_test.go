package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

func TestProxyTransportDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, proxy, message, want string
		status                     int
		classified                 bool
	}{
		{"curl CONNECT forbidden", "http://user:secret@localhost:8000", "curl: (56) CONNECT tunnel failed, response 403", "IP 白名单", 403, true},
		{"TLS CONNECT authentication", "http://user:secret@localhost:8000", "Proxy responded with non 200 code: 407 Proxy Authentication Required", "代理认证失败", 407, true},
		{"SOCKS got HTTP", "socks5://user:secret@localhost:8000", "socks connect tcp: unexpected protocol version 72", "代理协议不匹配", 0, true},
		{"curl SOCKS version", "socks5h://user:secret@localhost:8000", "Received invalid version in initial SOCKS5 response.", "SOCKS5 代理握手失败", 0, true},
		{"origin forbidden", "http://user:secret@localhost:8000", "GET https://auth.openai.com failed: status=403 body=", "status=403", 0, false},
		{"direct request", "", "HTTP 403 Forbidden", "403", 0, false},
		{"unrelated HTTP failure", "http://user:secret@localhost:8000", "Get https://example.com: EOF via http://user:secret@localhost:8000", "EOF", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cause := errors.New(tc.message)
			err := diagnoseProxyTransportError(cause, tc.proxy)
			if !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "secret") || !errors.Is(err, cause) {
				t.Fatalf("diagnostic = %v", err)
			}
			var classified *proxyTransportError
			if got := errors.As(err, &classified); got != tc.classified {
				t.Fatalf("proxy classification = %t, want %t", got, tc.classified)
			}
			if classified != nil && classified.StatusCode != tc.status {
				t.Fatalf("proxy status = %d, want %d", classified.StatusCode, tc.status)
			}
		})
	}
	if diagnoseProxyTransportError(nil, "") != nil {
		t.Fatal("nil error changed")
	}
}

func TestRegisterHTTPProxyRejectsConnectBeforeAuthorization(t *testing.T) {
	for _, status := range []int{403, 407} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var connects atomic.Int32
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				connects.Add(1)
				if r.Method != http.MethodConnect {
					t.Errorf("method = %s", r.Method)
				}
				w.WriteHeader(status)
			}))
			defer proxy.Close()
			proxyURL, _ := url.Parse(proxy.URL)
			proxyURL.User = url.UserPassword("user", "secret")
			session, err := newRegisterSession(proxyURL.String(), 30, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, err = session.platformAuthorize(ctx, "device-id", "test@example.com")
			var tunnelErr *proxyTransportError
			if !errors.As(err, &tunnelErr) || tunnelErr.StatusCode != status || connects.Load() != 1 {
				t.Fatalf("CONNECT attempts=%d error=%v", connects.Load(), err)
			}
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "test@example.com") || strings.Contains(err.Error(), "body=") {
				t.Fatalf("misleading or unredacted authorization error: %v", err)
			}
		})
	}
}

func TestProxyTestReportsConnectRejection(t *testing.T) {
	t.Setenv("CHATGPT2API_UPSTREAM_TRANSPORT", "")
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()
	server := &Server{}
	result := server.testProxyURL(httptest.NewRequest(http.MethodPost, "/api/proxy/test", nil), proxy.URL)
	message, _ := result["error"].(string)
	if result["ok"] != false || !strings.Contains(message, "CONNECT") || !strings.Contains(message, "IP 白名单") {
		t.Fatalf("proxy test = %+v", result)
	}
}

func TestRegisterSOCKSProxyReportsHTTPProtocolMismatch(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		greeting := make([]byte, 3)
		_, _ = io.ReadFull(conn, greeting)
		_, _ = io.WriteString(conn, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n")
	}()
	session, err := newRegisterSession("socks5://"+listener.Addr().String(), 30, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	resp, err := session.do(ctx, http.MethodGet, "https://auth.openai.com/", nil, nil)
	var proxyErr *proxyTransportError
	if resp != nil || !errors.As(err, &proxyErr) || !strings.Contains(err.Error(), "代理协议不匹配") {
		t.Fatalf("response=%v error=%v", resp, err)
	}
	<-done
}

func TestRegisterProxyFailureDoesNotRepeatViaStandardTransport(t *testing.T) {
	session, err := newRegisterSession("http://user:secret@127.0.0.1:8000", 30, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.close()
	curlCalls, standardCalls := 0, 0
	session.curl = proxyRuntimeDoer(func(*fhttp.Request) (*fhttp.Response, error) {
		curlCalls++
		return nil, errors.New("curl: (56) CONNECT tunnel failed, response 403")
	})
	session.client.Transport = mfaRoundTripper(func(*http.Request) (*http.Response, error) {
		standardCalls++
		return nil, errors.New("unexpected repeated proxy connection")
	})
	_, err = session.do(context.Background(), http.MethodGet, "https://auth.openai.com/", nil, nil)
	var proxyErr *proxyTransportError
	if !errors.As(err, &proxyErr) || curlCalls != 1 || standardCalls != 0 || session.curl == nil {
		t.Fatalf("curl=%d standard=%d error=%v", curlCalls, standardCalls, err)
	}
}

func TestCurlConnectRejectionIsNotAnOriginResponse(t *testing.T) {
	script := filepath.Join(t.TempDir(), "curl")
	// Reproduce curl's dump-header behavior with and without suppression.
	source := `#!/bin/sh
for arg do
  if [ "$arg" = "--suppress-connect-headers" ]; then
    echo 'curl: (56) CONNECT tunnel failed, response 403' >&2
    exit 56
  fi
done
printf 'HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n'
exit 56
`
	if err := os.WriteFile(script, []byte(source), 0700); err != nil {
		t.Fatal(err)
	}
	client, _ := newCurlImpersonateClient("http://user:secret@127.0.0.1:8000", func() (string, error) { return script, nil })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := fhttp.NewRequestWithContext(ctx, http.MethodGet, "https://auth.openai.com/", nil)
	resp, err := client.Do(req)
	if resp != nil {
		resp.Body.Close()
		t.Fatalf("proxy rejection was returned as destination HTTP %d", resp.StatusCode)
	}
	var proxyErr *proxyTransportError
	if !errors.As(err, &proxyErr) || proxyErr.StatusCode != 403 {
		t.Fatalf("proxy error = %v", err)
	}
}

func TestCurlOriginForbiddenRemainsHTTPResponse(t *testing.T) {
	script := filepath.Join(t.TempDir(), "curl")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf 'HTTP/2 403\\r\\nContent-Length: 6\\r\\n\\r\\ndenied'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	client, _ := newCurlImpersonateClient("http://127.0.0.1:8000", func() (string, error) { return script, nil })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := fhttp.NewRequestWithContext(ctx, http.MethodGet, "https://auth.openai.com/", nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if resp.StatusCode != 403 || string(body) != "denied" || err != nil {
		t.Fatalf("status=%d body=%q error=%v", resp.StatusCode, body, err)
	}
}
