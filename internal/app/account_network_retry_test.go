package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	stdhttp "net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	http "github.com/bogdanfinn/fhttp"
)

func TestAccountTransportErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"EOF", fmt.Errorf("GET me: %w", io.EOF), true},
		{"body truncated", io.ErrUnexpectedEOF, true},
		{"SOCKS EOF", &net.OpError{Op: "socks connect", Net: "tcp", Err: io.EOF}, true},
		{"request deadline", context.DeadlineExceeded, true},
		{"Chrome timeout", errors.New("net::ERR_TIMED_OUT"), true},
		{"Chrome SOCKS connect failed", errors.New("net::ERR_SOCKS_CONNECTION_FAILED"), true},
		{"reset", errors.New("read tcp: connection reset by peer"), true},
		{"TLS peer disconnected", errors.New("curl: (35) BoringSSL SSL_connect: SSL_ERROR_SYSCALL in connection to auth.openai.com:443"), true},
		{"TLS wrong version", errors.New("curl: (35) BoringSSL: error:100000f7:SSL routines:OPENSSL_internal:WRONG_VERSION_NUMBER"), false},
		{"TLS certificate failure", errors.New("curl: (60) SSL certificate problem: certificate has expired"), false},
		{"canceled", context.Canceled, false},
		{"HTTP auth error mentioning EOF", &upstreamStatusError{StatusCode: 401, Body: "unexpected EOF"}, false},
		{"HTTP body mentioning timeout", errors.New("GET failed: status=403 body=unexpected EOF"), false},
		{"browser HTTP error", errors.New("HTTP 429 code=rate_limit_exceeded"), false},
		{"invalid JSON", errors.New("invalid character '<' looking for beginning of value"), false},
		{"OTP missing", errors.New("等待邮箱验证码超时"), false},
		{"challenge", errors.New("chatgpt.com page did not clear the browser challenge"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isAccountTransportError(tc.err); got != tc.want {
				t.Fatalf("retry=%t, want %t", got, tc.want)
			}
		})
	}
}

func TestGetUserInfoRetriesOnlyFailedRead(t *testing.T) {
	calls := map[string]int{}
	client := &UpstreamClient{token: "account-token", client: upstreamDoerFunc(func(req *http.Request) (*http.Response, error) {
		calls[req.URL.Path]++
		if req.Header.Get("Authorization") != "Bearer account-token" {
			t.Fatal("account authorization changed")
		}
		switch req.URL.Path {
		case "/backend-api/me":
			if calls[req.URL.Path] == 1 {
				return nil, io.EOF
			}
			return upstreamTestResponse(200, `{"email":"user@example.com"}`), nil
		case "/backend-api/conversation/init":
			return upstreamTestResponse(200, `{"limits_progress":[{"feature_name":"image_gen","remaining":4}]}`), nil
		case "/backend-api/accounts/check/v4-2023-04-27":
			return upstreamTestResponse(200, `{"accounts":{"default":{"account":{"plan_type":"free"}}}}`), nil
		default:
			t.Fatalf("unexpected path %s", req.URL.Path)
			return nil, nil
		}
	})}
	info, err := client.GetUserInfo(t.Context())
	if err != nil || ptrString(info.Email) != "user@example.com" || info.Quota != 4 {
		t.Fatalf("account info after EOF: quota=%d error=%v", info.Quota, err)
	}
	if calls["/backend-api/me"] != 2 || calls["/backend-api/conversation/init"] != 1 || calls["/backend-api/accounts/check/v4-2023-04-27"] != 1 {
		t.Fatalf("unexpected request replay: %v", calls)
	}
}

func TestAccountReadNetworkRetryBoundAndTerminalFailures(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fail  func() (*http.Response, error)
		calls int
	}{
		{"persistent EOF", func() (*http.Response, error) { return nil, io.EOF }, 3},
		{"truncated response", func() (*http.Response, error) { return upstreamTestResponse(200, `{"email":`), nil }, 3},
		{"auth", func() (*http.Response, error) { return upstreamTestResponse(401, "expired"), nil }, 1},
		{"throttle", func() (*http.Response, error) { return upstreamTestResponse(429, "slow down"), nil }, 1},
		{"challenge", func() (*http.Response, error) { return upstreamTestResponse(403, "challenge"), nil }, 1},
		{"invalid JSON", func() (*http.Response, error) { return upstreamTestResponse(200, "<html>"), nil }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := &UpstreamClient{client: upstreamDoerFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return tc.fail()
			})}
			_, err := client.getAccountJSON(t.Context(), "/backend-api/me", nil)
			if err == nil || calls != tc.calls {
				t.Fatalf("calls=%d, want %d; error=%v", calls, tc.calls, err)
			}
			if tc.calls == accountNetworkMaxAttempts && !strings.Contains(err.Error(), "已尝试 3 次") {
				t.Fatalf("missing exhausted retry count: %v", err)
			}
		})
	}
}

func TestAccountNetworkRetryCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = context.WithValue(ctx, accountRepairProgressKey{}, func(string) { cancel() })
	calls := 0
	started := time.Now()
	err := runAccountNetworkRetry(ctx, "GET /backend-api/me", func() error {
		calls++
		return io.EOF
	}, nil, func(context.Context) error {
		t.Fatal("canceled retry changed proxy")
		return nil
	})
	if !errors.Is(err, context.Canceled) || calls != 1 || time.Since(started) > time.Second {
		t.Fatalf("cancel did not interrupt retry: calls=%d error=%v", calls, err)
	}
}

func TestAccountNetworkRetryDoesNotExtendParentDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	calls := 0
	err := runAccountNetworkRetry(ctx, "GET /backend-api/me", func() error {
		calls++
		return io.EOF
	}, nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) || calls != 1 {
		t.Fatalf("parent deadline was not respected: calls=%d error=%v", calls, err)
	}
}

func TestPasswordRecoveryRetriesEligibilityAndOnlyBrowserStartup(t *testing.T) {
	for _, afterSubmission := range []bool{false, true} {
		t.Run(fmt.Sprintf("afterSubmission=%t", afterSubmission), func(t *testing.T) {
			s := pendingRecoveryTestServer(t)
			email, password := "partial@icloud.com", "candidate-password"
			account := Account{Email: &email, Password: &password, AccessToken: "old-at", Status: "abnormal"}
			if err := s.store.SaveAccounts([]Account{account}); err != nil {
				t.Fatal(err)
			}
			reads, opens := 0, 0
			session := &registerSession{client: &stdhttp.Client{Transport: mfaRoundTripper(func(r *stdhttp.Request) (*stdhttp.Response, error) {
				reads++
				if reads == 1 {
					return nil, io.EOF
				}
				return &stdhttp.Response{StatusCode: 200, Header: make(stdhttp.Header), Body: io.NopCloser(strings.NewReader(`{"eligible":true}`)), Request: r}, nil
			})}}
			s.register.passwordBrowserFactory = func(_ context.Context, current *registerSession, _ Account, add bool, _ func(context.Context, time.Time) (string, error)) (map[string]any, error) {
				opens++
				if current != session || !add {
					t.Fatal("session or password branch changed")
				}
				if afterSubmission {
					if err := current.onPasswordAccepted(); err != nil {
						t.Fatal(err)
					}
					return nil, fmt.Errorf("password accepted but login failed: %w", io.EOF)
				}
				if opens == 1 {
					return nil, &passwordBrowserOpenError{operation: "打开添加密码浏览器", cause: context.DeadlineExceeded}
				}
				return map[string]any{"access_token": "new-at", "email": email}, nil
			}
			next, err := s.register.confirmRecoveredPassword(t.Context(), session, account, nil)
			if reads != 2 {
				t.Fatalf("eligibility reads=%d", reads)
			}
			if afterSubmission {
				if err == nil || opens != 1 || s.store.LoadAccounts()[0].PasswordStatus != "confirmed" {
					t.Fatal("post-submission failure replayed password writes or lost accepted password")
				}
			} else if err != nil || opens != 2 || next.AccessToken != "new-at" || next.PasswordStatus != "confirmed" {
				t.Fatalf("browser startup retry: opens=%d error=%v", opens, err)
			}
		})
	}
}

func TestAccountNetworkRetryProxyPreservesSession(t *testing.T) {
	var extractions int
	api := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		extractions++
		fmt.Fprintf(w, "127.0.0.1:%d", 18000+extractions)
	}))
	defer api.Close()
	s := &registerService{
		server: &Server{cfg: Config{Proxy: api.URL}},
		cfg:    RegisterConfig{ProxyAPI: RegisterProxyAPIConfig{Enabled: true, URL: "http://white.1024proxy.com/white/api", Protocol: "http"}},
		proxyExitProbe: func(_ context.Context, route string) (string, error) {
			return route, nil // deterministic unique identities for this transport-state fixture
		},
	}
	jar, _ := cookiejar.New(nil)
	endpoint, _ := url.Parse("https://chatgpt.com")
	jar.SetCookies(endpoint, []*stdhttp.Cookie{{Name: "session-test", Value: "preserved"}})
	accepted := false
	session := &registerSession{
		client: &stdhttp.Client{Jar: jar}, proxyRoute: proxyRoute{URL: "http://127.0.0.1:17999"},
		passwordConfirmed: true, onPasswordAccepted: func() error { accepted = true; return nil },
	}
	defer session.close()
	prepare := s.accountNetworkRetryProxy(session)
	for range 2 {
		if err := prepare(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if extractions != 2 || session.proxyRoute.URL != "http://127.0.0.1:18002" ||
		session.client.Jar != jar || len(jar.Cookies(endpoint)) != 1 || !session.passwordConfirmed {
		t.Fatal("proxy replacement lost task/session state")
	}
	if err := session.onPasswordAccepted(); err != nil || !accepted {
		t.Fatal("proxy replacement lost acceptance hook")
	}
}
