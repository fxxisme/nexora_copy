package app

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync"
	"time"
)

var errImagePUTIdle = fmt.Errorf("reference image PUT stalled: %w", context.DeadlineExceeded)

// A PUT is replayable, but a slow, progressing upload must not be restarted.
// Observe the transport consuming the body, not just the time spent in Do.
type imagePUTBody struct {
	io.ReadCloser
	progress func()
}

func (b imagePUTBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.progress()
	}
	return n, err
}

// Trace hooks can run concurrently, including late dial callbacks after an
// idle connection wins the race. Record wall time in only one phase at a time.
type imagePUTTrace struct {
	mu       sync.Mutex
	metrics  *imageTimings
	phase    string
	since    time.Time
	progress time.Time
}

func (p *imagePUTTrace) advance(next string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.phase == "" || p.phase == "response" || p.phase == "write" && next != "response" {
		return
	}
	p.change(next)
}

func (p *imagePUTTrace) change(next string) {
	now := time.Now()
	p.metrics.add("upload_put_"+p.phase+"_ms", now.Sub(p.since).Milliseconds())
	p.phase, p.since, p.progress = next, now, now
}

func (p *imagePUTTrace) read() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.phase != "" && p.phase != "response" {
		p.progress = time.Now()
	}
}

func (p *imagePUTTrace) hooks() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		DNSStart:     func(httptrace.DNSStartInfo) { p.advance("dns") },
		DNSDone:      func(httptrace.DNSDoneInfo) { p.advance("acquire") },
		ConnectStart: func(_, _ string) { p.advance("tcp") },
		ConnectDone: func(_, _ string, err error) {
			if err == nil {
				p.advance("acquire")
			}
		},
		TLSHandshakeStart: func() { p.advance("tls") },
		TLSHandshakeDone:  func(tls.ConnectionState, error) { p.advance("acquire") },
		GotConn: func(info httptrace.GotConnInfo) {
			p.advance("write")
			if info.Reused {
				p.metrics.add("upload_put_conn_reused", 1)
			} else if conn, ok := info.Conn.(*tls.Conn); ok && conn.ConnectionState().DidResume {
				p.metrics.add("upload_put_tls_resumed", 1)
			}
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				p.advance("response")
			}
		},
	}
}

// Use one timer per attempt. Recheck the last progress when it fires instead
// of resetting a timer on every chunk. Never cancel a sibling or the parent.
func (p *imagePUTTrace) watch(ctx context.Context, idle time.Duration, cancel context.CancelCauseFunc) func() {
	var timer *time.Timer
	check := func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.phase == "" || ctx.Err() != nil {
			return
		}
		if remaining := idle - time.Since(p.progress); remaining > 0 {
			timer.Reset(remaining)
			return
		}
		p.metrics.add("upload_put_stalls", 1)
		p.metrics.add("upload_put_stall_"+p.phase, 1)
		cancel(errImagePUTIdle)
	}
	p.mu.Lock()
	timer = time.AfterFunc(idle, check)
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		timer.Stop()
		p.change("")
	}
}

// The caller owns retry policy. This function consumes and closes the
// response; a received status is authoritative even if draining is slow.
func sendImagePUT(base *http.Request, idle time.Duration) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(base.Context())
	defer cancel(nil)
	now := time.Now()
	trace := &imagePUTTrace{metrics: imageTimingFrom(ctx), phase: "acquire", since: now, progress: now}
	req := base.Clone(httptrace.WithClientTrace(ctx, trace.hooks()))
	req.GetBody = func() (io.ReadCloser, error) {
		body, err := base.GetBody()
		if err != nil {
			return nil, err
		}
		return imagePUTBody{body, trace.read}, nil
	}
	body, err := req.GetBody()
	if err != nil {
		return nil, err
	}
	req.Body = body
	stop := trace.watch(ctx, idle, cancel)
	resp, err := imagePUTClient.Do(req)
	stop()
	if err != nil {
		if context.Cause(ctx) == errImagePUTIdle {
			return nil, errImagePUTIdle
		}
		return nil, err
	}
	defer resp.Body.Close()
	if resp.Body != http.NoBody {
		stopDrain := time.AfterFunc(time.Second, func() { cancel(nil) })
		defer stopDrain.Stop()
		defer imageBreakdown(ctx, "upload_put_drain_ms")()
		io.Copy(io.Discard, io.LimitReader(resp.Body, 8192))
	}
	return resp, nil
}
