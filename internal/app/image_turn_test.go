package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

func TestImageTurnWaitsForStreamAndRecordsTiming(t *testing.T) {
	image := string(testPNG(t))
	for _, tc := range []struct {
		name     string
		interval time.Duration
		turn     string
		probes   []int64
	}{
		{"stream gives ID", 4 * time.Second, "", nil},
		{"poll immediately after done", 4 * time.Second, `{"messages":[{"author":{"role":"tool"},"content":{"parts":[{"asset_pointer":"sediment://final"}]}}]}`, []int64{95000}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				reader, writer := io.Pipe()
				defer reader.Close()
				go func() {
					defer writer.Close()
					send := func(data string) { fmt.Fprintf(writer, "data: %s\n\n", data) }
					send(`"v1"`)
					time.Sleep(time.Second)
					send(`{"conversation_id":"turn"}`)
					time.Sleep(time.Second)
					send(`{"type":"server_ste_metadata","metadata":{"tool_invoked":true,"turn_use_case":"image gen"}}`)
					time.Sleep(time.Second)
					send(`{"o":"patch","v":[{"o":"append","p":"/message/content/parts/0","v":{"asset_pointer":"file-service://input"}}]}`)
					time.Sleep(50 * time.Second)
					fmt.Fprint(writer, ": keepalive\n\n")
					time.Sleep(40 * time.Second)
					if tc.turn == "" {
						send(`{"o":"patch","v":[{"o":"append","p":"/message/content/parts/1","v":{"asset_pointer":"sediment://final"}}]}`)
					} else {
						send(`{"message":{"author":{"role":"tool"},"status":"finished_successfully"}}`)
					}
					time.Sleep(2 * time.Second)
					send(`[DONE]`)
				}()
				var probes []int64
				client := &UpstreamClient{client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
					if time.Since(start) < 93*time.Second || tc.turn != "" && time.Since(start) < 95*time.Second {
						t.Errorf("premature request %s at %v", r.URL.Path, time.Since(start))
					}
					switch r.URL.Path {
					case "/backend-api/conversation/turn":
						probes = append(probes, time.Since(start).Milliseconds())
						if tc.turn == "" {
							return nil, fmt.Errorf("unexpected conversation GET")
						}
						time.Sleep(400 * time.Millisecond)
						return upstreamTestResponse(200, tc.turn), nil
					case "/backend-api/conversation/turn/attachment/final/download":
						if tc.turn == "" {
							time.Sleep(400 * time.Millisecond)
						}
						return upstreamTestResponse(200, `{"download_url":"https://store.test/result"}`), nil
					case "/result":
						if tc.turn == "" {
							time.Sleep(1200 * time.Millisecond)
						}
						return upstreamTestResponse(200, image), nil
					default:
						return nil, fmt.Errorf("unexpected path %s", r.URL.Path)
					}
				})}
				m := &imageTimings{started: start, values: map[string]int64{}}
				ctx := context.WithValue(t.Context(), imageTimingKey{}, m)
				result, err := client.readImageTurn(ctx, reader, "edit", []string{"input"}, imageGenerationOptions{PollInterval: tc.interval})
				synctest.Wait()
				if err != nil || len(result) != 1 || string(result[0].Bytes) != image || !slices.Equal(probes, tc.probes) {
					t.Fatalf("results=%d err=%v probes=%v want=%v", len(result), err, probes, tc.probes)
				}
				detail := map[string]any{}
				m.write(detail)
				got := detail["image_timing"].(map[string]int64)
				want := map[string]int64{
					"sse_first_event_ms": 1000, "sse_first_tool_ms": 2000,
					"sse_max_gap_ms": 90000, "sse_events": 4, "sse_ms": 95000,
					"sse_max_gap_start_ms": 3000, "sse_max_read_ms": 50000,
					"overlap_ms": 0, "other_ms": 0,
				}
				if got["probes"] != 0 {
					t.Errorf("probed during healthy stream: %v", got)
				}
				if tc.turn == "" {
					want["sse_first_image_ms"], want["sse_after_image_ms"], want["sse_direct_hits"] = 93000, 2000, 1
					want["sse_prefetch_starts"], want["sse_prefetch_hits"], want["sse_prefetch_wait_ms"] = 1, 1, 0
					want["overlap_ms"], want["sse_prefetch_overlap_ms"] = 1600, 1600
					want["sse_after_prefetch_ms"] = 400
					if time.Since(start) != 95*time.Second {
						t.Fatalf("expected download to overlap with SSE, elapsed=%v", time.Since(start))
					}
				} else {
					want["poll_ms"], want["poll_requests"] = 400, 1
				}
				for k, n := range want {
					if value, ok := got[k]; !ok || value != n {
						t.Errorf("want %s=%d, got %v", k, n, got)
					}
				}
			})
		})
	}
}

func TestImageTurnDownloadOnlyAsNeeded(t *testing.T) {
	for _, failFirst := range []bool{false, true} {
		var paths []string
		client := &UpstreamClient{client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
			paths = append(paths, r.URL.Path)
			switch r.URL.Path {
			case "/backend-api/conversation/turn/attachment/first/download":
				if failFirst {
					return upstreamTestResponse(403, `{}`), nil
				}
				return upstreamTestResponse(200, `{"download_url":"https://storage.example/first"}`), nil
			case "/backend-api/conversation/turn/attachment/second/download":
				return upstreamTestResponse(200, `{"download_url":"https://storage.example/second"}`), nil
			case "/first", "/second":
				return upstreamTestResponse(200, r.URL.Path), nil
			default:
				t.Fatalf("unexpected path %s", r.URL.Path)
				return nil, nil
			}
		})}
		data, err := client.downloadFirstImage(t.Context(), "turn", nil, []string{"first", "second"}, time.Now().Add(time.Minute), nil)
		if err != nil || (!failFirst && (len(paths) != 2 || string(data) != "/first")) || (failFirst && string(data) != "/second") {
			t.Fatalf("failFirst=%t requests=%v got=%s err=%v", failFirst, paths, data, err)
		}
	}
}

func TestImageTurnIndependentPollDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		defer reader.Close()
		go func() {
			defer writer.Close()
			fmt.Fprint(writer, "data: {\"conversation_id\":\"turn\"}\n\n")
			time.Sleep(200 * time.Second)
			fmt.Fprint(writer, "data: [DONE]\n\n")
		}()
		start := time.Now()
		client := &UpstreamClient{client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
			return upstreamTestResponse(200, `{"mapping":{}}`), nil
		})}
		_, err := client.readImageTurn(t.Context(), reader, "test", nil, imageGenerationOptions{Timeout: 10 * time.Second, PollInterval: 4 * time.Second})
		details := imageGenerationErrorDetails(err)
		if details.Code != "image_poll_timeout" || details.Message != imageGatewayTimeoutMessage || time.Since(start) != 210*time.Second {
			t.Fatalf("elapsed=%v err=%v details=%+v", time.Since(start), err, details)
		}
	})
}

func TestImageTurnStreamTimeout(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	writer.CloseWithError(context.DeadlineExceeded)
	_, err := (&UpstreamClient{}).readImageTurn(t.Context(), reader, "test", nil, imageGenerationOptions{})
	if d := imageGenerationErrorDetails(err); d.Code != "image_generation_timeout" || !d.Timeout || d.Message != imageGatewayTimeoutMessage {
		t.Fatal(d, err)
	}
}

func TestImageTurnCancelStalledStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		reader, writer := io.Pipe()
		defer writer.Close()
		go func() {
			io.WriteString(writer, "data: {\"conversation_id\":\"turn\"}\n\n")
			time.Sleep(time.Minute)
			cancel()
		}()
		client := &UpstreamClient{client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
			t.Fatalf("unexpected request during canceled stream: %s", r.URL.Path)
			return nil, nil
		})}
		_, err := client.readImageTurn(ctx, reader, "edit", []string{"input"}, imageGenerationOptions{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want cancellation, got %v", err)
		}
	})
}

func TestImageTurnDirectToolOutput(t *testing.T) {
	image := string(testPNG(t))
	const stream = `data: {"conversation_id":"turn","type":"server_ste_metadata","metadata":{"tool_invoked":true}}

data: {"message":{"author":{"role":"user"},"content":{"parts":[{"asset_pointer":"file-service://user"}]}}}

data: {"message":{"author":{"role":"tool"},"metadata":{"async_task_type":"web_search"},"content":{"content_type":"multimodal_text","parts":[{"asset_pointer":"file-service://other"}]}}}

data: {"o":"patch","v":[{"v":{"asset_pointer":"file-service://preview","metadata":{"is_preview":true}}},{"v":{"asset_pointer":"sediment://source","generation":false}}]}

data: {"v":{"message":{"author":{"role":"tool"},"content":{"content_type":"multimodal_text","parts":[{"asset_pointer":"file-service://input"},{"asset_pointer":"sediment://library"},{"asset_pointer":"sediment://file_upload"},{"asset_pointer":"file-service://skip","generation":false},{"asset_pointer":"sediment://result"}]}}}}

data: [DONE]

`
	for _, metadata := range []bool{true, false} {
		body := stream
		if !metadata {
			body = strings.Replace(body, `,"type":"server_ste_metadata","metadata":{"tool_invoked":true}`, "", 1)
		}
		var paths []string
		client := &UpstreamClient{client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
			paths = append(paths, r.URL.Path)
			switch r.URL.Path {
			case "/backend-api/conversation/turn/attachment/result/download":
				return upstreamTestResponse(200, `{"download_url":"https://storage.example/final"}`), nil
			case "/final":
				return upstreamTestResponse(200, image), nil
			default:
				t.Fatalf("unexpected query or asset: %s", r.URL.Path)
				return nil, nil
			}
		})}
		got, err := client.readImageTurn(t.Context(), io.NopCloser(strings.NewReader(body)), "edit", []string{"input", "library"}, imageGenerationOptions{Timeout: time.Second, PollInitialWait: time.Minute})
		if err != nil || len(got) != 1 || got[0].candidateCount != 1 || len(paths) != 2 {
			t.Fatalf("metadata=%t paths=%v got=%v err=%v", metadata, paths, got, err)
		}
	}
}

func TestImageTurnPollCadenceAndCurrentBranch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var polls []time.Duration
		client := &UpstreamClient{client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
			switch r.URL.Path {
			case "/backend-api/conversation/turn":
				polls = append(polls, time.Since(start))
				if len(polls) == 1 {
					return upstreamTestResponse(200, `{"messages":[{"author":{"role":"tool"},"status":"in_progress","content":{"parts":[{"asset_pointer":"sediment://unfinished"}]}}]}`), nil
				}
				return upstreamTestResponse(200, `{"current_node":"out","mapping":{
					"out":{"parent":"user","message":{"author":{"role":"tool"},"status":"finished_successfully","content":{"content_type":"multimodal_text","parts":[{"asset_pointer":"file-service://input"},{"asset_pointer":"file-service://preview","is_preview":true},{"asset_pointer":"sediment://final"}]}}},
					"sibling":{"parent":"user","message":{"author":{"role":"tool"},"content":{"parts":[{"asset_pointer":"file-service://sibling"}]}}},
					"user":{"parent":"older","message":{"author":{"role":"user"}}},
					"older":{"message":{"author":{"role":"tool"},"content":{"parts":[{"asset_pointer":"file-service://old"}]}}}}}`), nil
			case "/backend-api/conversation/turn/attachment/final/download":
				return upstreamTestResponse(200, `{"download_url":"https://storage.example/final"}`), nil
			case "/final":
				return upstreamTestResponse(200, "image"), nil
			default:
				t.Fatalf("unexpected path %s", r.URL.Path)
				return nil, nil
			}
		})}
		body := io.NopCloser(strings.NewReader("data: {\"conversation_id\":\"turn\"}\n\ndata: [DONE]\n\n"))
		opts := imageGenerationOptions{Timeout: 15 * time.Second, PollInitialWait: 3 * time.Second, PollInterval: 6 * time.Second}
		got, err := client.readImageTurn(t.Context(), body, "edit", []string{"input"}, opts)
		if err != nil || len(got) != 1 || got[0].candidateCount != 1 || !slices.Equal(polls, []time.Duration{3 * time.Second, 9 * time.Second}) {
			t.Fatalf("polls=%v got=%v err=%v", polls, got, err)
		}
	})
}

func TestImageTurnURLFallback(t *testing.T) {
	const stream = `data: {"conversation_id":"turn","message":{"author":{"role":"tool"},"metadata":{"async_task_type":"image_gen"},"content":{"content_type":"multimodal_text","parts":[{"asset_pointer":"file-service://original"}]}}}` + "\n\ndata: [DONE]\n\n"
	for _, tc := range []struct {
		name       string
		status     int
		wantPolls  int
		wantOutput string
	}{
		{"updated ID", 404, 1, "updated"},
		{"empty URL", 200, 1, "updated"},
		{"same ID becomes ready", 202, 1, "original"},
		{"lookup deadline", 404, 2, ""},
		{"unauthorized", 401, 0, ""},
		{"forbidden", 403, 0, ""},
		{"download 404", 200, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				polls := 0
				client := &UpstreamClient{client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
					if r.Method != "GET" {
						t.Fatalf("unexpected submission: %s", r.Method)
					}
					switch r.URL.Path {
					case "/backend-api/files/original/download":
						if tc.name == "download 404" || (polls > 0 && tc.wantOutput == "original") {
							return upstreamTestResponse(200, `{"download_url":"https://storage.example/original"}`), nil
						}
						return upstreamTestResponse(tc.status, `{}`), nil
					case "/backend-api/conversation/turn":
						polls++
						if tc.wantOutput != "updated" {
							return upstreamTestResponse(200, `{"mapping":{}}`), nil
						}
						return upstreamTestResponse(200, `{"messages":[{"author":{"role":"tool"},"content":{"parts":[{"asset_pointer":"file-service://updated"}]}}]}`), nil
					case "/backend-api/files/updated/download":
						return upstreamTestResponse(200, `{"download_url":"https://storage.example/updated"}`), nil
					case "/updated", "/original":
						if tc.name == "download 404" {
							return upstreamTestResponse(404, ""), nil
						}
						return upstreamTestResponse(200, r.URL.Path[1:]), nil
					default:
						t.Fatalf("unexpected request %s", r.URL.Path)
						return nil, nil
					}
				})}
				m := &imageTimings{started: start, values: map[string]int64{}}
				ctx := context.WithValue(t.Context(), imageTimingKey{}, m)
				opts := imageGenerationOptions{Timeout: 6 * time.Second, PollInterval: 4 * time.Second}
				got, err := client.readImageTurn(ctx, io.NopCloser(strings.NewReader(stream)), "edit", nil, opts)
				if polls != tc.wantPolls || m.values["poll_requests"] != int64(polls) || m.values["sse_resolve_fallbacks"] != int64(min(1, polls)) || m.values["sse_direct_hits"] != 0 {
					t.Fatalf("polls=%d timing=%v err=%v", polls, m.values, err)
				}
				if tc.wantOutput != "" {
					if err != nil || len(got) != 1 || string(got[0].Bytes) != tc.wantOutput {
						t.Fatalf("got=%v err=%v", got, err)
					}
				} else if err == nil || len(got) != 0 {
					t.Fatalf("expected failure, got=%v err=%v", got, err)
				}
				if tc.name == "lookup deadline" && (time.Since(start) != opts.Timeout || imageGenerationErrorDetails(err).Code != "image_poll_timeout") {
					t.Fatalf("elapsed=%s err=%v", time.Since(start), err)
				}
			})
		})
	}
}
