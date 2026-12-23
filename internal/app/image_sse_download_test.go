package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/color"
	"io"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

const sseToolImage = `{"message":{"id":"tool","author":{"role":"tool"},"content":{"content_type":"multimodal_text","parts":[{"asset_pointer":"file-service://first"}]}}}`

func TestImageSSEEarlyReturnRequiresFinalAsset(t *testing.T) {
	const finish = `{"o":"patch","v":[{"p":"/message/status","o":"replace","v":"finished_successfully"},{"p":"/message/end_turn","o":"replace","v":true}]}`
	const next = "\n\ndata: "
	const marker = `{"type":"message_marker","message_id":"other","marker":"last_token"}`
	const setup = `{"message":{"id":"plan","author":{"role":"assistant"},"content":{"content_type":"text","parts":[""]}}}` + next +
		`{"o":"patch","v":[{"p":"/message/content","o":"replace","v":{"content_type":"text","parts":[""]}},{"p":"/message/metadata","o":"append","v":{"citations":[]}}]}` + next
	const bookkeeping = `{"o":"append","p":"/message/metadata","v":{"citations":[],"finish_details":{"type":"stop"}}}`
	const child = `{"v":{"message":{"id":"caption","author":{"role":"assistant"},"metadata":{"parent_id":"tool"},"content":{"content_type":"text","parts":[""]},"status":"finished_successfully","end_turn":true}}}`
	completed := strings.Replace(sseToolImage, `"id":"tool"`, `"id":"tool","status":"finished_successfully","end_turn":false`, 1)
	inProgress := strings.Replace(child, `"status":"finished_successfully","end_turn":true`, `"status":"in_progress","end_turn":false`, 1)
	snapshot := `{"v":` + strings.Replace(sseToolImage, `"id":"tool"`, `"id":"tool","status":"finished_successfully","end_turn":true`, 1) + `}`
	for _, tc := range []struct {
		name, initial, signal string
		download, want        time.Duration
	}{
		{"download first", sseToolImage, finish, time.Second, 2 * time.Second},
		{"signal first then silence", sseToolImage, finish, 3 * time.Second, 3 * time.Second},
		{"full snapshot", sseToolImage, snapshot, time.Second, 2 * time.Second},
		{"linked assistant", completed, marker + next + child, time.Second, 2 * time.Second},
		{"setup then linked assistant", setup + completed, marker + next + child, time.Second, 2 * time.Second},
		{"metadata then linked assistant", completed, bookkeeping + next + child, time.Second, 2 * time.Second},
		{"assistant metadata then terminal patch", completed, inProgress + next + bookkeeping + next + finish, time.Second, 2 * time.Second},
		{"metadata cannot finish", sseToolImage, bookkeeping, time.Second, 9 * time.Second},
		{"metadata replacement", completed, strings.Replace(bookkeeping, `"append"`, `"replace"`, 1) + next + child, time.Second, 9 * time.Second},
		{"metadata parent mutation", completed, inProgress + next + `{"o":"append","p":"/message/metadata","v":{"parent_id":"other"}}` + next + finish, time.Second, 9 * time.Second},
		{"asset parts modified", completed, `{"o":"append","p":"/message/content/parts","v":[""]}` + next + child, time.Second, 9 * time.Second},
		{"setup cannot hide foreign patch", setup + `{"message_id":"foreign","o":"append","p":"/message/metadata","v":{}}` + next + completed, child, time.Second, 9 * time.Second},
		{"linked assistant envelope", completed, strings.Replace(child, `{"v":`, `{"p":"","o":"add","message_id":"caption","current_node":"caption","v":`, 1), time.Second, 2 * time.Second},
		{"wrong envelope target", completed, strings.Replace(child, `{"v":`, `{"p":"","o":"add","message_id":"tool","v":`, 1), time.Second, 9 * time.Second},
		{"linked assistant patch", completed, inProgress + next + finish, 3 * time.Second, 3 * time.Second},
		{"marker only", completed, marker, time.Second, 9 * time.Second},
		{"unfinished tool", sseToolImage, child, time.Second, 9 * time.Second},
		{"wrong parent", completed, strings.Replace(child, `"parent_id":"tool"`, `"parent_id":"sibling"`, 1), time.Second, 9 * time.Second},
		{"missing parent", completed, strings.Replace(child, `"parent_id":"tool"`, "", 1), time.Second, 9 * time.Second},
		{"conflicting parents", completed, strings.Replace(child, `"id":"caption"`, `"id":"caption","parent_id":"other"`, 1), time.Second, 9 * time.Second},
		{"parent replaced", completed, inProgress + next + `{"p":"/message/metadata/parent_id","o":"replace","v":"other"}` + next + finish, time.Second, 9 * time.Second},
		{"foreign child patch", completed, inProgress + next + strings.Replace(finish, `"o":"patch"`, `"o":"patch","message_id":"tool"`, 1), time.Second, 9 * time.Second},
		{"foreign marker with patch", completed, strings.Replace(finish, `"o":"patch"`, `"type":"message_marker","message_id":"other","o":"patch"`, 1) + next + child, time.Second, 9 * time.Second},
		{"foreign input", completed, `{"type":"input_message","input_message":{"id":"other"}}` + next + child, time.Second, 9 * time.Second},
		{"unknown event", completed, `{"type":"unknown","message_id":"other"}` + next + child, time.Second, 9 * time.Second},
		{"child lacks status", completed, strings.Replace(child, `"finished_successfully"`, `"in_progress"`, 1), time.Second, 9 * time.Second},
		{"child calls tool", completed, strings.Replace(child, `"id":"caption"`, `"id":"caption","recipient":"image_gen"`, 1), time.Second, 9 * time.Second},
		{"only status", sseToolImage, `{"p":"/message/status","o":"replace","v":"finished_successfully"}`, time.Second, 9 * time.Second},
		{"other message", sseToolImage, strings.Replace(finish, `"o":"patch"`, `"message_id":"other","o":"patch"`, 1), time.Second, 9 * time.Second},
		{"other patch target", sseToolImage, strings.Replace(finish, `"p":"/message/end_turn"`, `"message_id":"other","p":"/message/end_turn"`, 1), time.Second, 9 * time.Second},
		{"no message ID", strings.Replace(sseToolImage, `"id":"tool",`, "", 1), finish, time.Second, 9 * time.Second},
		{"unrelated assistant", sseToolImage, `{"message":{"id":"caption","author":{"role":"assistant"},"status":"finished_successfully","end_turn":true}}`, time.Second, 9 * time.Second},
		{"separate assistant end", sseToolImage, `{"p":"/message/status","o":"replace","v":"finished_successfully"}` + "\n\ndata: " + `{"message":{"id":"caption","author":{"role":"assistant"},"end_turn":true}}`, time.Second, 9 * time.Second},
		{"multiple outputs", strings.Replace(sseToolImage, `://first"}`, `://first"},{"asset_pointer":"file-service://second"}`, 1), finish, time.Second, 9 * time.Second},
		{"different user turn", sseToolImage, `{"message":{"id":"other","author":{"role":"user"}}}` + "\n\ndata: " + snapshot, time.Second, 9 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				png := testPNG(t)
				metrics := &imageTimings{started: time.Now(), values: map[string]int64{}}
				ctx := context.WithValue(t.Context(), imageTimingKey{}, metrics)
				r, w := io.Pipe()
				stop := make(chan struct{})
				defer close(stop)
				go func() {
					defer w.Close()
					fmt.Fprintf(w, "data: %s\n\ndata: {\"conversation_id\":\"turn\",\"usage\":{\"total_tokens\":42}}\n\n", tc.initial)
					time.Sleep(2 * time.Second)
					fmt.Fprintf(w, "data: %s\n\n", tc.signal)
					select {
					case <-stop:
					case <-time.After(7 * time.Second):
						fmt.Fprint(w, "data: [DONE]\n\n")
					}
				}()
				client := &UpstreamClient{client: upstreamDoerFunc(func(req *fhttp.Request) (*fhttp.Response, error) {
					switch req.URL.Path {
					case "/backend-api/files/first/download":
						return upstreamTestResponse(200, `{"download_url":"https://storage.test/first"}`), nil
					case "/first":
						time.Sleep(tc.download)
						return upstreamTestResponse(200, string(png)), nil
					default:
						t.Errorf("unexpected request: %s", req.URL.Path)
						return nil, errors.New("unexpected request")
					}
				})}
				items, err := client.readImageTurn(ctx, r, "edit", nil, imageGenerationOptions{requestMessageID: "user"})
				if err != nil || len(items) != 1 || !bytes.Equal(items[0].Bytes, png) || intAny(items[0].Usage["total_tokens"], 0) != 42 {
					t.Fatalf("result count=%d err=%v", len(items), err)
				}
				early := tc.want < 9*time.Second
				if time.Since(metrics.started) != tc.want || (metrics.values["sse_early_returns"] == 1) != early ||
					(metrics.values["sse_final_signals"] == 1) != early || metrics.values["sse_after_prefetch_ms"] != (tc.want-tc.download).Milliseconds() {
					t.Fatalf("elapsed=%v metrics=%v", time.Since(metrics.started), metrics.values)
				}
				var skips int64
				for key, value := range metrics.values {
					if strings.HasPrefix(key, "sse_final_skip_") {
						skips += value
					}
				}
				if early && skips != 0 || !early && skips != 1 {
					t.Fatalf("expected one reason per missed early return: %v", metrics.values)
				}
				switch tc.name {
				case "setup then linked assistant":
					if metrics.values["sse_before_asset_edits"] != 1 || metrics.values["sse_assistant_parent_linked"] != 1 {
						t.Errorf("lost initial message edits or child relationship: %v", metrics.values)
					}
				case "metadata then linked assistant", "assistant metadata then terminal patch":
					if metrics.values["sse_metadata_merges"] != 1 || metrics.values["sse_linked_assistant_returns"] != 1 {
						t.Errorf("bookkeeping prevented linked completion: %v", metrics.values)
					}
				case "metadata replacement", "metadata parent mutation":
					if metrics.values["sse_structure_metadata"] != 1 || metrics.values["sse_assistant_parent_linked"] != 1 {
						t.Errorf("missing independent structure and relationship diagnostics: %v", metrics.values)
					}
				case "wrong parent", "conflicting parents":
					if metrics.values["sse_assistant_parent_conflict"] != 1 {
						t.Errorf("missing parent conflict: %v", metrics.values)
					}
				case "missing parent":
					if metrics.values["sse_assistant_parent_missing"] != 1 {
						t.Errorf("missing parent diagnostic: %v", metrics.values)
					}
				case "linked assistant", "linked assistant patch", "linked assistant envelope":
					if metrics.values["sse_linked_assistant_returns"] != 1 || metrics.values["sse_after_assistant_end_ms"] != (tc.want-2*time.Second).Milliseconds() {
						t.Errorf("missing linked completion: %v", metrics.values)
					}
					if tc.name == "linked assistant" && metrics.values["sse_sideband_other_id"] != 1 {
						t.Errorf("missing sideband marker: %v", metrics.values)
					}
				case "only status":
					if metrics.values["sse_final_skip_missing_end_turn"] != 1 || metrics.values["sse_asset_finished"] != 1 {
						t.Errorf("missing end_turn not distinguished from missing status: %v", metrics.values)
					}
				case "separate assistant end":
					if metrics.values["sse_final_skip_unlinked_assistant"] != 1 || metrics.values["sse_asset_finished"] != 1 ||
						metrics.values["sse_assistant_end_after_asset"] != 1 || metrics.values["sse_asset_end_turn"] != 0 ||
						metrics.values["sse_after_assistant_end_ms"] != 7000 {
						t.Errorf("assistant end attributed to image: %v", metrics.values)
					}
				case "other message", "other patch target":
					if metrics.values["sse_final_skip_target_mismatch"] != 1 || metrics.values["sse_asset_end_turn"] != 0 || metrics.values["sse_target_mismatch_patch"] != 1 {
						t.Errorf("foreign patch attributed to image: %v", metrics.values)
					}
				case "wrong envelope target":
					if metrics.values["sse_target_mismatch_snapshot"] != 1 {
						t.Errorf("foreign envelope not identified: %v", metrics.values)
					}
				case "multiple outputs":
					if delta, ok := metrics.values["sse_second_image_delta_ms"]; !ok || delta != 0 || metrics.values["sse_final_skip_multiple_pointers"] != 1 {
						t.Errorf("missing simultaneous candidates: %v", metrics.values)
					}
				}
			})
		})
	}
}

// Send a pointer, leave the stream open for two seconds, then send the
// definitive events. Call inside a synctest bubble.
func delayedImageStream(initial string, tail ...string) io.ReadCloser {
	r, w := io.Pipe()
	go func() {
		defer w.Close()
		fmt.Fprintf(w, "data: %s\n\ndata: {\"conversation_id\":\"turn\"}\n\n", initial)
		time.Sleep(2 * time.Second)
		for _, event := range tail {
			fmt.Fprintf(w, "data: %s\n\n", event)
		}
	}()
	return r
}

func TestImageSSEJoinKeepsFinalUsage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		png := testPNG(t)
		m := &imageTimings{started: time.Now(), values: map[string]int64{}}
		ctx := context.WithValue(t.Context(), imageTimingKey{}, m)
		stream := delayedImageStream(sseToolImage, sseToolImage, `{"usage":{"total_tokens":731}}`, "[DONE]")
		var resolves, downloads int
		client := &UpstreamClient{client: upstreamDoerFunc(func(req *fhttp.Request) (*fhttp.Response, error) {
			switch req.URL.Path {
			case "/backend-api/files/first/download":
				resolves++
				return upstreamTestResponse(200, `{"download_url":"https://storage.test/first"}`), nil
			case "/first":
				downloads++
				time.Sleep(3 * time.Second)
				return upstreamTestResponse(200, string(png)), nil
			default:
				return nil, fmt.Errorf("unexpected request: %s", req.URL.Path)
			}
		})}
		got, err := client.readImageTurn(ctx, stream, "edit", nil, imageGenerationOptions{})
		if err != nil || len(got) != 1 || !bytes.Equal(got[0].Bytes, png) || intAny(got[0].Usage["total_tokens"], 0) != 731 {
			t.Fatalf("results=%d err=%v", len(got), err)
		}
		if resolves != 1 || downloads != 1 || time.Since(m.started) != 3*time.Second ||
			m.values["sse_prefetch_hits"] != 1 || m.values["sse_prefetch_wait_ms"] != 1000 || m.values["sse_prefetch_overlap_ms"] != 2000 {
			t.Fatalf("resolve=%d download=%d timing=%v", resolves, downloads, m.values)
		}
	})
}

func TestImageSSEConcurrentTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const turns = 10
		m := &imageTimings{started: time.Now(), values: map[string]int64{}}
		ctx := context.WithValue(t.Context(), imageTimingKey{}, m)
		var wg sync.WaitGroup
		for i := range turns {
			png := markupTestPNG(t, 2, 2, color.NRGBA{R: uint8(i), A: 255})
			wg.Go(func() {
				path := fmt.Sprintf("/backend-api/conversation/turn%d/attachment/result%d/download", i, i)
				var resolves, downloads int
				client := &UpstreamClient{client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
					switch r.URL.Path {
					case path:
						resolves++
						return upstreamTestResponse(200, fmt.Sprintf(`{"download_url":"https://storage.test/result%d"}`, i)), nil
					case fmt.Sprintf("/result%d", i):
						downloads++
						time.Sleep(time.Duration(i+1) * 100 * time.Millisecond)
						return upstreamTestResponse(200, string(png)), nil
					default:
						t.Errorf("turn %d: unexpected path %s", i, r.URL.Path)
						return nil, errors.New("wrong conversation")
					}
				})}
				stream, writer := io.Pipe()
				go func() {
					defer writer.Close()
					fmt.Fprintf(writer, "data: {\"conversation_id\":\"turn%d\"}\n\n", i)
					fmt.Fprintf(writer, "data: %s\n\n", strings.Replace(sseToolImage, "file-service://first", fmt.Sprintf("sediment://result%d", i), 1))
					time.Sleep(550 * time.Millisecond)
					fmt.Fprintf(writer, "data: {\"usage\":{\"total_tokens\":%d}}\n\ndata: [DONE]\n\n", i+1)
				}()
				got, err := client.readImageTurn(ctx, stream, "edit", nil, imageGenerationOptions{})
				if err != nil || len(got) != 1 || !bytes.Equal(got[0].Bytes, png) || intAny(got[0].Usage["total_tokens"], 0) != i+1 ||
					resolves != 1 || downloads != 1 {
					t.Errorf("turn %d: results=%d resolves=%d downloads=%d err=%v", i, len(got), resolves, downloads, err)
				}
			})
		}
		wg.Wait()
		if time.Since(m.started) != time.Second || m.values["sse_prefetch_hits"] != turns || m.values["poll_requests"] != 0 {
			t.Fatalf("elapsed=%v timing=%v", time.Since(m.started), m.values)
		}
	})
}

func TestImageSSEFinalSelection(t *testing.T) {
	first := testPNG(t)
	final := markupTestPNG(t, 3, 2, color.NRGBA{R: 255, A: 255})
	gif := testAnimatedGIF(t)
	conversation, _ := json.Marshal(gifConversationFixture())
	next := strings.Replace(sseToolImage, "://first", "://next", 1)
	for _, tc := range []struct {
		name   string
		tail   []string
		want   []byte
		lookup bool
	}{
		{"updated snapshot", []string{next, "[DONE]"}, final, false},
		{"independent second image", []string{strings.Replace(next, `"id":"tool"`, `"id":"tool2"`, 1), "[DONE]"}, first, false},
		{"replaced part", []string{`{"o":"patch","v":[{"o":"replace","p":"/message/content/parts/0/asset_pointer","v":"file-service://next"}]}`, "[DONE]"}, final, false},
		{"changed conversation", []string{`{"conversation_id":"other"}`, "[DONE]"}, final, true},
		{"late preview", []string{`{"o":"patch","v":[{"o":"add","p":"/message/content/parts/0/metadata/is_preview","v":true}]}`, "[DONE]"}, final, true},
		{"metadata marks preview", []string{`{"o":"append","p":"/message/metadata","v":{"is_preview":true}}`, "[DONE]"}, final, true},
		{"non-generation", []string{`{"o":"replace","p":"/message/content/parts/0/generation","v":false}`, "[DONE]"}, final, true},
		{"contradictory metadata", []string{`{"type":"server_ste_metadata","metadata":{"tool_invoked":false,"turn_use_case":"text"}}`, "[DONE]"}, final, true},
		{"early EOF", nil, final, true},
		{"broken event", []string{`{"broken":`, "[DONE]"}, final, true},
		{"moderation", []string{`{"type":"moderation","moderation_response":{"blocked":true}}`, "[DONE]"}, nil, false},
		{"metadata block", []string{`{"p":"/message/metadata","o":"append","v":{"is_blocked":true}}`, "[DONE]"}, nil, false},
		{"refusal", []string{`{"o":"replace","p":"/message/refusal","v":"declined"}`, "[DONE]"}, nil, false},
		{"GIF wins", []string{`{"message":{"author":{"role":"assistant"},"content":{"parts":["[GIF](sandbox:/mnt/data/red%20ball.gif)"]}}}`, "[DONE]"}, gif, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := &imageTimings{started: time.Now(), values: map[string]int64{}}
				ctx := context.WithValue(t.Context(), imageTimingKey{}, m)
				var queries int
				client := &UpstreamClient{client: upstreamDoerFunc(func(req *fhttp.Request) (*fhttp.Response, error) {
					switch req.URL.Path {
					case "/backend-api/files/first/download":
						return upstreamTestResponse(200, `{"download_url":"https://storage.test/first"}`), nil
					case "/first":
						return upstreamTestResponse(200, string(first)), nil
					case "/backend-api/conversation/turn", "/backend-api/conversation/other":
						queries++
						if time.Since(m.started) < 2*time.Second || (tc.name == "changed conversation") != strings.HasSuffix(req.URL.Path, "/other") {
							t.Errorf("wrong conversation query %s at %v", req.URL.Path, time.Since(m.started))
						}
						if tc.name == "GIF wins" {
							return upstreamTestResponse(200, string(conversation)), nil
						}
						return upstreamTestResponse(200, `{"messages":[{"author":{"role":"tool"},"content":{"parts":[{"asset_pointer":"file-service://next"}]}}]}`), nil
					case "/backend-api/files/next/download", "/backend-api/conversation/turn/interpreter/download":
						return upstreamTestResponse(200, `{"download_url":"https://storage.test/final"}`), nil
					case "/final":
						if tc.name == "GIF wins" {
							return upstreamTestResponse(200, string(gif)), nil
						}
						return upstreamTestResponse(200, string(final)), nil
					default:
						return nil, fmt.Errorf("unexpected request: %s", req.URL.Path)
					}
				})}
				got, err := client.readImageTurn(ctx, delayedImageStream(sseToolImage, tc.tail...), "edit", nil, imageGenerationOptions{Timeout: time.Second})
				if tc.want == nil {
					if !isImageTextReplyFailure(err) || len(got) != 0 {
						t.Fatalf("expected refusal, results=%d err=%v", len(got), err)
					}
				} else if err != nil || len(got) != 1 || !bytes.Equal(got[0].Bytes, tc.want) {
					t.Fatalf("wrong result: results=%d err=%v", len(got), err)
				}
				if tc.name == "independent second image" {
					if got[0].candidateCount != 2 || m.values["sse_prefetch_hits"] != 1 || m.values["sse_second_image_delta_ms"] != 2000 {
						t.Fatalf("candidates=%d timing=%v", got[0].candidateCount, m.values)
					}
				} else if m.values["sse_prefetch_discarded"] != 1 || m.values["sse_prefetch_hits"] != 0 {
					t.Fatalf("stale candidate: %v", m.values)
				}
				if (queries == 1) != tc.lookup || queries > 1 {
					t.Fatalf("conversation queries=%d", queries)
				}
			})
		})
	}
}

func TestImageSSECancelInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		stopped := make(chan struct{})
		client := &UpstreamClient{client: upstreamDoerFunc(func(req *fhttp.Request) (*fhttp.Response, error) {
			if req.URL.Path != "/backend-api/files/first/download" {
				return nil, fmt.Errorf("unexpected request: %s", req.URL.Path)
			}
			<-req.Context().Done()
			close(stopped)
			return nil, req.Context().Err()
		})}
		stream, writer := io.Pipe()
		defer writer.Close()
		go fmt.Fprintf(writer, "data: {\"conversation_id\":\"turn\"}\n\ndata: %s\n\n", sseToolImage)
		time.AfterFunc(time.Second, cancel)
		got, err := client.readImageTurn(ctx, stream, "edit", nil, imageGenerationOptions{})
		if len(got) != 0 || !errors.Is(err, context.Canceled) || time.Since(start) != time.Second {
			t.Fatalf("results=%d err=%v elapsed=%v", len(got), err, time.Since(start))
		}
		select {
		case <-stopped:
		default:
			t.Fatal("returned with an active request")
		}
	})
}

func TestImageSSEDownloadRecovery(t *testing.T) {
	png := testPNG(t)
	for _, tc := range []struct {
		name       string
		resolves   int
		downloads  int
		shouldFail bool
	}{
		{"unpublished", 3, 1, false},
		{"empty URL", 3, 1, false},
		{"CDN publishing", 2, 2, false},
		{"truncated once", 2, 2, false},
		{"truncated twice", 2, 2, true},
		{"large response", 2, 2, false},
		{"unauthorized", 1, 0, true},
		{"forbidden", 2, 2, true},
		{"rate limited", 1, 3, true},
		{"transport", 1, 3, true},
		{"server failure", 1, 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := &imageTimings{started: time.Now(), values: map[string]int64{}}
				ctx := context.WithValue(t.Context(), imageTimingKey{}, m)
				var resolves, downloads int
				client := &UpstreamClient{client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
					if r.Method != "GET" {
						t.Errorf("unexpected %s", r.Method)
					}
					switch r.URL.Path {
					case "/backend-api/files/first/download":
						resolves++
						if time.Since(m.started) < 2*time.Second {
							switch tc.name {
							case "unpublished":
								return upstreamTestResponse(404, `{}`), nil
							case "empty URL":
								return upstreamTestResponse(200, `{}`), nil
							case "unauthorized":
								return upstreamTestResponse(401, `{}`), nil
							}
						}
						return upstreamTestResponse(200, `{"download_url":"https://storage.test/first"}`), nil
					case "/first":
						downloads++
						switch tc.name {
						case "CDN publishing":
							if time.Since(m.started) < 2*time.Second {
								return upstreamTestResponse(404, ""), nil
							}
						case "truncated once", "truncated twice":
							if downloads == 1 || tc.name == "truncated twice" {
								return upstreamTestResponse(200, string(png[:len(png)-14])), nil
							}
						case "large response":
							if downloads == 1 {
								resp := upstreamTestResponse(200, "")
								resp.ContentLength = (32 << 20) + 1
								return resp, nil
							}
						case "forbidden":
							return upstreamTestResponse(403, ""), nil
						case "rate limited":
							return upstreamTestResponse(429, ""), nil
						case "transport":
							return nil, io.ErrUnexpectedEOF
						case "server failure":
							return upstreamTestResponse(503, ""), nil
						}
						return upstreamTestResponse(200, string(png)), nil
					default:
						t.Errorf("unexpected query: %s", r.URL.Path)
						return nil, errors.New("unexpected query")
					}
				})}
				got, err := client.readImageTurn(ctx, delayedImageStream(sseToolImage, "[DONE]"), "edit", nil, imageGenerationOptions{Timeout: time.Minute})
				if (err != nil) != tc.shouldFail || err == nil && (len(got) != 1 || !bytes.Equal(got[0].Bytes, png)) || err != nil && len(got) != 0 {
					t.Fatalf("unexpected results=%d err=%v", len(got), err)
				}
				if resolves != tc.resolves || downloads != tc.downloads || m.values["sse_prefetch_errors"] != 1 || m.values["sse_prefetch_hits"] != 0 {
					t.Fatalf("resolves=%d downloads=%d timing=%v err=%v", resolves, downloads, m.values, err)
				}
			})
		})
	}
}
