package app

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"golang.org/x/net/proxy"
)

// Both Go and curl connect to this session-local relay, which reaches the
// residential gateway through the configured system proxy.
type proxyChainRelay struct {
	listener net.Listener
	cancel   context.CancelFunc
	URL      string
	mu       sync.Mutex
	dialErr  error
}

func newProxyChainRelay(systemProxy, residentialProxy string) (*proxyChainRelay, error) {
	system, err := normalizeProxyURL(systemProxy)
	if err != nil || system == "" {
		return nil, errors.New("连接住宅网关需要有效的系统代理")
	}
	normalized, err := normalizeProxyURL(residentialProxy)
	if err != nil || normalized == "" {
		return nil, errors.New("住宅网关地址无效")
	}
	outer, _ := url.Parse(system)
	gateway, _ := url.Parse(normalized)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, errors.New("无法建立系统代理到住宅网关的本地转发")
	}
	ctx, cancel := context.WithCancel(context.Background())
	local := *gateway
	local.Host = listener.Addr().String()
	// The relay itself establishes TLS to an HTTPS residential gateway.
	if local.Scheme == "https" {
		local.Scheme = "http"
	}
	relay := &proxyChainRelay{listener: listener, cancel: cancel, URL: local.String()}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go relay.forward(ctx, conn, outer, gateway)
		}
	}()
	return relay, nil
}

func (r *proxyChainRelay) close() {
	if r != nil {
		r.cancel()
		_ = r.listener.Close()
	}
}

func (r *proxyChainRelay) forward(ctx context.Context, local net.Conn, outer, gateway *url.URL) {
	defer local.Close()
	stopLocal := context.AfterFunc(ctx, func() { _ = local.Close() })
	defer stopLocal()
	dialCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	remote, err := dialProxyChain(dialCtx, outer, proxyChainAddress(gateway))
	if err == nil && gateway.Scheme == "https" {
		secure := tls.Client(remote, &tls.Config{ServerName: gateway.Hostname()})
		err = secure.HandshakeContext(dialCtx)
		if err != nil {
			_ = remote.Close()
		} else {
			remote = secure
		}
	}
	cancel()
	r.mu.Lock()
	r.dialErr = err
	r.mu.Unlock()
	if err != nil {
		// Return a proxy failure rather than silently attempting direct access.
		_ = local.SetWriteDeadline(time.Now().Add(time.Second))
		_, _ = io.WriteString(local, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	defer remote.Close()
	stopRemote := context.AfterFunc(ctx, func() { _ = remote.Close() })
	defer stopRemote()
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(remote, local)
		_ = remote.Close()
		close(done)
	}()
	_, _ = io.Copy(local, remote)
	_ = local.Close()
	<-done
}

func (r *proxyChainRelay) connectionError() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dialErr
}

func proxyChainAddress(u *url.URL) string {
	if u.Port() != "" {
		return u.Host
	}
	port := "80"
	if u.Scheme == "https" {
		port = "443"
	}
	return net.JoinHostPort(u.Hostname(), port)
}

func dialProxyChain(ctx context.Context, outer *url.URL, address string) (net.Conn, error) {
	dialer := &net.Dialer{}
	if outer.Scheme == "socks5" || outer.Scheme == "socks5h" {
		socks, err := proxy.FromURL(outer, dialer)
		if err != nil {
			return nil, errors.New("系统 SOCKS5 代理配置无效")
		}
		contextDialer, ok := socks.(proxy.ContextDialer)
		if !ok {
			return nil, errors.New("系统 SOCKS5 代理不支持取消连接")
		}
		return contextDialer.DialContext(ctx, "tcp", address)
	}
	conn, err := dialer.DialContext(ctx, "tcp", proxyChainAddress(outer))
	if err != nil {
		return nil, errors.New("无法连接系统代理")
	}
	rawConn := conn
	stop := context.AfterFunc(ctx, func() { _ = rawConn.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if outer.Scheme == "https" {
		secure := tls.Client(conn, &tls.Config{ServerName: outer.Hostname()})
		if err = secure.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, errors.New("系统 HTTPS 代理 TLS 连接失败")
		}
		conn = secure
	}
	request := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: address}, Host: address, Header: make(http.Header)}
	if outer.User != nil {
		password, _ := outer.User.Password()
		auth := base64.StdEncoding.EncodeToString([]byte(outer.User.Username() + ":" + password))
		request.Header.Set("Proxy-Authorization", "Basic "+auth)
	}
	if err = request.Write(conn); err != nil {
		_ = conn.Close()
		return nil, errors.New("向系统代理提交 CONNECT 失败")
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		_ = conn.Close()
		return nil, errors.New("读取系统代理 CONNECT 响应失败")
	}
	if response.StatusCode != http.StatusOK {
		_ = conn.Close()
		return nil, fmt.Errorf("系统代理拒绝连接住宅网关（HTTP %d）", response.StatusCode)
	}
	_ = conn.SetDeadline(time.Time{})
	return &proxyChainConn{Conn: conn, reader: reader}, nil
}

type proxyChainConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *proxyChainConn) Read(b []byte) (int, error) { return c.reader.Read(b) }
