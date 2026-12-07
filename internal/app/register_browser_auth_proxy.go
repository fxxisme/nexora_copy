package app

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"
)

// Chrome connects without credentials to this loopback HTTP proxy. Go performs
// authentication against the task's current proxy, including a chained relay.
// The proxy URL (and therefore its sid) is reused until the task changes route.
type browserAuthProxyRelay struct {
	URL       string
	upstream  string
	server    *http.Server
	transport *http.Transport
	cancel    context.CancelFunc
}

func newBrowserAuthProxyRelay(upstream string) (*browserAuthProxyRelay, error) {
	normalized, err := normalizeProxyURL(upstream)
	if err != nil || normalized == "" {
		return nil, errors.New("浏览器认证代理地址无效")
	}
	target, _ := url.Parse(normalized)
	transport, err := newProxyHTTPTransport(normalized)
	if err != nil {
		return nil, errors.New("无法建立浏览器认证代理传输")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		transport.CloseIdleConnections()
		return nil, errors.New("无法建立浏览器认证代理转发")
	}
	ctx, cancel := context.WithCancel(context.Background())
	relay := &browserAuthProxyRelay{
		URL: "http://" + listener.Addr().String(), upstream: normalized,
		transport: transport, cancel: cancel,
	}
	failure := func(w http.ResponseWriter, _ *http.Request, _ error) {
		http.Error(w, "浏览器认证代理连接失败", http.StatusBadGateway)
	}
	forward := &httputil.ReverseProxy{
		Rewrite: func(request *httputil.ProxyRequest) {
			request.Out.Header.Del("Proxy-Authorization")
		},
		Transport:    transport,
		ErrorLog:     log.New(io.Discard, "", 0),
		ErrorHandler: failure,
	}
	relay.server = &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       30 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
		BaseContext:       func(net.Listener) context.Context { return ctx },
		Handler: http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			if request.Method == http.MethodConnect {
				relay.tunnel(w, request, target)
				return
			}
			if request.URL.Scheme != "http" || request.URL.Host == "" {
				http.Error(w, "浏览器代理请求地址无效", http.StatusBadRequest)
				return
			}
			forward.ServeHTTP(w, request)
		}),
	}
	go func() { _ = relay.server.Serve(listener) }()
	return relay, nil
}

func (r *browserAuthProxyRelay) close() {
	if r != nil {
		r.cancel()
		_ = r.server.Close()
		r.transport.CloseIdleConnections()
	}
}

func (r *browserAuthProxyRelay) tunnel(w http.ResponseWriter, request *http.Request, target *url.URL) {
	if _, _, err := net.SplitHostPort(request.Host); err != nil {
		http.Error(w, "浏览器代理隧道地址无效", http.StatusBadRequest)
		return
	}
	dialCtx, cancel := context.WithTimeout(request.Context(), 12*time.Second)
	remote, err := dialProxyChain(dialCtx, target, request.Host)
	cancel()
	if err != nil {
		http.Error(w, "浏览器认证代理连接失败", http.StatusBadGateway)
		return
	}
	defer remote.Close()
	local, buffered, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	defer local.Close()
	// http.Server.Close does not close hijacked connections. Tie both tunnel
	// ends to the relay lifetime, including when a task rotates its sid.
	stop := context.AfterFunc(request.Context(), func() {
		_ = local.Close()
		_ = remote.Close()
	})
	defer stop()
	if _, err = buffered.WriteString("HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	if err = buffered.Flush(); err != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(remote, buffered)
		_ = remote.Close()
		close(done)
	}()
	_, _ = io.Copy(local, remote)
	_ = local.Close()
	<-done
}
