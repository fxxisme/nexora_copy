package app

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestProxyChainRelayKeepsTunnelAfterDialContextEnds(t *testing.T) {
	gateway, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer gateway.Close()
	gatewayDone := make(chan struct{})
	go func() {
		defer close(gatewayDone)
		conn, err := gateway.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		reader := bufio.NewReader(conn)
		req, err := http.ReadRequest(reader)
		if err != nil || req.Method != http.MethodConnect || req.Host != "fixture.invalid:443" {
			t.Error("residential gateway did not receive the inner CONNECT")
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
		_, _ = io.Copy(conn, reader)
	}()
	outer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodConnect || req.Host != gateway.Addr().String() {
			t.Error("system proxy did not receive the residential gateway address")
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		remote, err := net.DialTimeout("tcp", req.Host, time.Second)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer remote.Close()
		local, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer local.Close()
		_, _ = rw.WriteString("HTTP/1.1 200 Connection established\r\n\r\n")
		_ = rw.Flush()
		done := make(chan struct{})
		go func() { _, _ = io.Copy(remote, rw); _ = remote.Close(); close(done) }()
		_, _ = io.Copy(local, remote)
		_ = local.Close()
		<-done
	}))
	defer outer.Close()
	relay, err := newProxyChainRelay(outer.URL, "http://"+gateway.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer relay.close()
	parsed, _ := url.Parse(relay.URL)
	conn, err := net.DialTimeout("tcp", parsed.Host, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
	_, _ = io.WriteString(conn, "CONNECT fixture.invalid:443 HTTP/1.1\r\nHost: fixture.invalid:443\r\n\r\n")
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("inner CONNECT failed: %v", err)
	}
	// Dial cancellation has already happened. Application bytes must still flow.
	for _, message := range []string{"first-payload", "second-payload"} {
		if _, err := io.WriteString(conn, message); err != nil {
			t.Fatal(err)
		}
		reply := make([]byte, len(message))
		if _, err := io.ReadFull(reader, reply); err != nil || string(reply) != message {
			t.Fatalf("tunnel did not preserve application bytes: %v", err)
		}
	}
	relay.close()
	select {
	case <-gatewayDone:
	case <-time.After(2 * time.Second):
		t.Fatal("relay close did not close the residential connection")
	}
}

func TestProxyChainDialCanceledAndOuterRejection(t *testing.T) {
	outer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer outer.Close()
	u, _ := url.Parse(outer.URL)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	conn, err := dialProxyChain(ctx, u, "fixture.invalid:443")
	if conn != nil || err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("outer rejection was not preserved: %v", err)
	}
	canceled, stop := context.WithCancel(t.Context())
	stop()
	conn, err = dialProxyChain(canceled, u, "fixture.invalid:443")
	if err == nil {
		conn.Close()
		t.Error("canceled dial succeeded")
	}
}
