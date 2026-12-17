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
		{"non-generation", []string{`{"o":"replace","p":"/message/content/parts/0/generation","v":false}`, "[DONE]"}, final, true},
		{"contradictory metadata", []string{`{"type":"server_ste_metadata","metadata":{"tool_invoked":false,"turn_use_case":"text"}}`, "[DONE]"}, final, true},
		{"early EOF", nil, final, true},
		{"broken event", []string{`{"broken":`, "[DONE]"}, final, true},
		{"moderation", []string{`{"type":"moderation","moderation_response":{"blocked":true}}`, "[DONE]"}, nil, false},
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
					if got[0].candidateCount != 2 || m.values["sse_prefetch_hits"] != 1 {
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
		{"forbidden", 1, 1, true},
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
