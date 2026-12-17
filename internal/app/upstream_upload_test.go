package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

func TestImageUploadApprovalBudget(t *testing.T) {
	for _, tc := range []struct {
		name    string
		elapsed time.Duration
		wantErr error
	}{
		{"approved", 2500 * time.Millisecond, nil},
		{"PUT times out", 2600 * time.Millisecond, context.DeadlineExceeded},
		{"canceled while waiting", 800 * time.Millisecond, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				gate := &imageUploadGate{approved: make(chan struct{})}
				if tc.wantErr == context.Canceled {
					time.AfterFunc(tc.elapsed, cancel)
				} else {
					time.AfterFunc(2*time.Second, func() {
						gate.approvedAt = time.Now()
						close(gate.approved)
					})
				}
				client := &UpstreamClient{client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
					switch r.URL.Path {
					case "/backend-api/files":
						time.Sleep(400 * time.Millisecond)
						return upstreamTestResponse(200, `{"upload_url":"https://store.test/input","file_id":"input"}`), nil
					case "/backend-api/files/input/uploaded":
						time.Sleep(100 * time.Millisecond)
						return upstreamTestResponse(200, `{}`), nil
					default:
						t.Errorf("unexpected path %s", r.URL.Path)
						return upstreamTestResponse(400, `{}`), nil
					}
				})}
				original := imagePUTClient
				defer func() { imagePUTClient = original }()
				imagePUTClient = &http.Client{Transport: imageInputTransport(func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					if time.Since(start) != 2*time.Second || tc.wantErr == context.Canceled {
						t.Errorf("unexpected PUT at %s", time.Since(start))
					}
					if tc.wantErr == context.DeadlineExceeded {
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
					time.Sleep(400 * time.Millisecond)
					return &http.Response{StatusCode: 201, Body: http.NoBody}, nil
				})}
				_, err := client.uploadImageWithGate(ctx, []byte("ref"), "input", time.Second, gate)
				if !errors.Is(err, tc.wantErr) || time.Since(start) != tc.elapsed {
					t.Fatalf("elapsed=%s error=%v", time.Since(start), err)
				}
			})
		})
	}
}

func TestImagePUTResumesTLSAfterSocketClose(t *testing.T) {
	var resumed atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if r.TLS.DidResume {
			resumed.Add(1)
		}
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()
	original := imagePUTClient
	defer func() { imagePUTClient = original }()
	imagePUTClient = newImagePUTClient()
	defer imagePUTClient.CloseIdleConnections()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	imagePUTClient.Transport.(*http.Transport).TLSClientConfig.RootCAs = roots
	ctx := timedImageRequest(httptest.NewRequest("POST", "/", nil)).Context()
	for _, path := range []string{"/first", "/second"} {
		if err := new(UpstreamClient).putImage(ctx, server.URL+path, []byte("ref"), "image/png", 3*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	detail := map[string]any{}
	imageTimingFrom(ctx).write(detail)
	m := detail["image_timing"].(map[string]int64)
	if resumed.Load() != 1 || m["upload_put_tls_resumed"] != 1 || m["upload_put_conn_reused"] != 0 {
		t.Fatalf("server resumed=%d timing=%v", resumed.Load(), m)
	}
}

func TestImagePUTDoesNotPenalizeAccount(t *testing.T) {
	for _, status := range []int{401, 429, 503} {
		err := fmt.Errorf("%w: status=%d", errImageStoragePUT, status)
		if shouldRetryImageAccount(err) || isRateLimitErrorText(err) || isInvalidTokenErrorText(err) {
			t.Fatalf("misclassified storage error: %v", err)
		}
	}
}

func TestImagePUTRetryAndReuse(t *testing.T) {
	var calls atomic.Int32
	var first string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) != "png" || r.Method != "PUT" {
			t.Error("body not replayed")
		}
		if calls.Add(1) == 1 {
			first = r.RemoteAddr
			w.WriteHeader(503)
			return
		}
		if first != r.RemoteAddr {
			t.Error("connection not reused")
		}
		w.WriteHeader(201)
	}))
	defer server.Close()
	ctx := timedImageRequest(httptest.NewRequest("POST", "/", nil)).Context()
	if err := new(UpstreamClient).putImage(ctx, server.URL, []byte("png"), "image/png", 3*time.Second); err != nil || calls.Load() != 2 {
		t.Fatalf("calls=%d err=%v", calls.Load(), err)
	}
	detail := map[string]any{}
	imageTimingFrom(ctx).write(detail)
	m := detail["image_timing"].(map[string]int64)
	if m["upload_put_conn_reused"] != 1 || m["upload_put_retries"] != 1 || m["upload_put_backoff_ms"] < 300 {
		t.Fatalf("connection reuse or retry not recorded: %v", m)
	}
}

func TestImagePUTStallRecovery(t *testing.T) {
	for _, scenario := range []string{"connection", "write", "response", "progress", "slow success body", "exhausted", "canceled", "short deadline", "retry after"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				original := imagePUTClient
				defer func() { imagePUTClient = original }()
				ctx := timedImageRequest(httptest.NewRequest("POST", "/", nil)).Context()
				ctx, cancel := context.WithCancel(ctx)
				defer cancel()
				start := time.Now()
				calls := 0
				timeout := time.Minute
				if scenario == "short deadline" {
					timeout = 2 * time.Second
				}
				if scenario == "canceled" {
					time.AfterFunc(time.Second, cancel)
				}
				imagePUTClient = &http.Client{Transport: imageInputTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					defer r.Body.Close()
					trace := httptrace.ContextClientTrace(r.Context())
					stall := func() (*http.Response, error) {
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
					if calls == 1 && scenario == "connection" {
						trace.ConnectStart("tcp", "fixture")
						return stall()
					}
					trace.GotConn(httptrace.GotConnInfo{})
					if calls == 1 && scenario == "write" {
						io.CopyN(io.Discard, r.Body, 1)
						return stall()
					}
					if scenario == "progress" {
						for range 3 {
							time.Sleep(4 * time.Second)
							if _, err := io.CopyN(io.Discard, r.Body, 1); err != nil || r.Context().Err() != nil {
								t.Errorf("interrupted active body: %v, %v", err, r.Context().Err())
							}
						}
					} else if b, _ := io.ReadAll(r.Body); string(b) != "png" || r.ContentLength != 3 {
						t.Errorf("invalid replay: %q length=%d", b, r.ContentLength)
					}
					trace.WroteRequest(httptrace.WroteRequestInfo{})
					if scenario == "exhausted" || calls == 1 && (scenario == "response" || scenario == "canceled" || scenario == "short deadline") {
						return stall()
					}
					if calls == 1 && scenario == "retry after" {
						return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"7"}}, Body: http.NoBody}, nil
					}
					if scenario == "slow success body" {
						body, writer := io.Pipe()
						go func() {
							<-r.Context().Done()
							writer.CloseWithError(r.Context().Err())
						}()
						return &http.Response{StatusCode: 201, Body: body}, nil
					}
					return &http.Response{StatusCode: 201, Body: http.NoBody}, nil
				})}
				err := new(UpstreamClient).putImage(ctx, "https://storage.test/file?signature=private", []byte("png"), "image/png", timeout)
				info := map[string]any{}
				imageTimingFrom(ctx).write(info)
				m := info["image_timing"].(map[string]int64)
				wantCalls, wantIdle, wantElapsed := 2, int64(1), 5300*time.Millisecond
				var wantErr error
				switch scenario {
				case "progress":
					wantCalls, wantIdle, wantElapsed = 1, 0, 12*time.Second
				case "slow success body":
					wantCalls, wantIdle, wantElapsed = 1, 0, time.Second
					if m["upload_put_drain_ms"] != 1000 || ctx.Err() != nil {
						t.Fatalf("draining a successful response affected the parent: %v, %v", m, ctx.Err())
					}
				case "exhausted":
					wantCalls, wantIdle, wantElapsed, wantErr = 3, 3, 35900*time.Millisecond, context.DeadlineExceeded
				case "canceled":
					wantCalls, wantIdle, wantElapsed, wantErr = 1, 0, time.Second, context.Canceled
				case "short deadline":
					wantCalls, wantIdle, wantElapsed, wantErr = 1, 0, 2*time.Second, context.DeadlineExceeded
				case "retry after":
					wantIdle, wantElapsed = 0, 7*time.Second
				case "connection", "write", "response":
					phase := scenario
					if phase == "connection" {
						phase = "tcp"
					}
					if m["upload_put_stall_"+phase] != 1 || m["upload_put_"+phase+"_ms"] != 5000 {
						t.Errorf("wrong stall phase: %v", m)
					}
				}
				if !errors.Is(err, wantErr) || calls != wantCalls || time.Since(start) != wantElapsed ||
					m["upload_put_stalls"] != wantIdle || m["upload_put_retries"] != int64(wantCalls-1) ||
					err != nil && strings.Contains(err.Error(), "private") {
					t.Fatalf("calls=%d elapsed=%s err=%v stats=%v", calls, time.Since(start), err, m)
				}
			})
		})
	}
}

func TestImagePUTNetworkPhases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		original := imagePUTClient
		defer func() { imagePUTClient = original }()
		imagePUTClient = &http.Client{Transport: imageInputTransport(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			trace := httptrace.ContextClientTrace(r.Context())
			trace.DNSStart(httptrace.DNSStartInfo{})
			time.Sleep(100 * time.Millisecond)
			trace.DNSDone(httptrace.DNSDoneInfo{})
			trace.ConnectStart("tcp", "fixture")
			time.Sleep(200 * time.Millisecond)
			trace.ConnectDone("tcp", "fixture", nil)
			trace.TLSHandshakeStart()
			time.Sleep(300 * time.Millisecond)
			trace.TLSHandshakeDone(tls.ConnectionState{}, nil)
			trace.GotConn(httptrace.GotConnInfo{})
			io.Copy(io.Discard, r.Body)
			time.Sleep(400 * time.Millisecond)
			trace.WroteRequest(httptrace.WroteRequestInfo{})
			time.Sleep(500 * time.Millisecond)
			return &http.Response{StatusCode: 201, Body: http.NoBody}, nil
		})}
		ctx := timedImageRequest(httptest.NewRequest("POST", "/", nil)).Context()
		end := imageStage(ctx, "upload_ms")
		err := new(UpstreamClient).putImage(ctx, "https://store.test/input", []byte("png"), "image/png", time.Minute)
		end()
		detail := map[string]any{}
		elapsed := imageTimingFrom(ctx).write(detail)
		m := detail["image_timing"].(map[string]int64)
		if err != nil || elapsed != 1500 || m["overlap_ms"] != 0 || m["other_ms"] != 0 || m["upload_put_dns_ms"] != 100 ||
			m["upload_put_tcp_ms"] != 200 || m["upload_put_tls_ms"] != 300 || m["upload_put_write_ms"] != 400 || m["upload_put_response_ms"] != 500 {
			t.Fatalf("elapsed=%d err=%v stats=%v", elapsed, err, m)
		}
	})
}

func TestImagePUTPermanentErrorAndDeadline(t *testing.T) {
	for _, status := range []int{403, 503} {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			io.Copy(io.Discard, r.Body)
			if status == 503 {
				<-r.Context().Done()
				return
			}
			w.WriteHeader(status)
		}))
		ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
		err := new(UpstreamClient).putImage(ctx, server.URL+"?signature=private", []byte("png"), "image/png", time.Minute)
		cancel()
		server.Close()
		if calls.Load() != 1 || err == nil || strings.Contains(err.Error(), "private") || status == 503 && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%d calls=%d err=%v", status, calls.Load(), err)
		}
	}
}
