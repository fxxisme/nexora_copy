package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	"github.com/bogdanfinn/fhttp/httptrace"
)

func TestImagePreparationPipeline(t *testing.T) {
	image := string(testPNG(t))
	for _, scenario := range []string{"success", "slow homepage", "homepage retry", "slow second reference", "plan denied", "plan throttled", "plan denied without reference", "identity denied", "zero quota", "session failed", "upload failed"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				elapsed := func() int64 { return time.Since(start).Milliseconds() }
				refs := [][]byte{[]byte("ref")}
				homeMS, prepareMS, overlapMS := int64(600), int64(3000), int64(2300)
				allocOverlapMS, planWaitMS := int64(500), int64(100)
				switch scenario {
				case "slow homepage", "homepage retry":
					homeMS, prepareMS, overlapMS = 1200, 3200, 2600
					allocOverlapMS, planWaitMS = 300, 0
				case "plan denied without reference":
					refs = nil
				case "slow second reference":
					refs = append(refs, webReferenceLongPNG(t, color.NRGBA{A: 255}))
					key := sha256.Sum256(refs[1])
					flight := &webReferenceFlight{done: make(chan struct{})}
					webReferenceFlights.Store(key, flight)
					defer webReferenceFlights.Delete(key)
					time.AfterFunc(1800*time.Millisecond, func() { close(flight.done) })
					// Local conversion overlaps the first upload. The second
					// allocation waits for the first confirmation at 3000ms.
					prepareMS, overlapMS = 5000, 4100
				case "upload failed":
					refs = append(refs, []byte("never upload this second reference"))
				}
				var boot, probes, files, checks, puts, canceled, prepares, turns atomic.Int32
				original := imagePUTClient
				defer func() { imagePUTClient = original }()
				imagePUTClient = &http.Client{Transport: imageInputTransport(func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					want := max(homeMS+500, 1500)
					if puts.Add(1) == 2 {
						want = 3500
					}
					if elapsed() != want {
						t.Errorf("PUT started at %dms, want %dms", elapsed(), want)
					}
					time.Sleep(time.Second)
					return &http.Response{StatusCode: 201, Body: io.NopCloser(strings.NewReader(""))}, nil
				})}
				waitCancel := func(ctx context.Context) (*fhttp.Response, error) {
					<-ctx.Done()
					canceled.Add(1)
					return nil, ctx.Err()
				}
				client := &UpstreamClient{token: "fixture", deviceID: "fixture-device", sessionID: "fixture-session", client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
					switch r.URL.Path {
					case accountMePath:
						probes.Add(1)
						time.Sleep(800 * time.Millisecond)
						if scenario == "identity denied" {
							return upstreamTestResponse(401, `{}`), nil
						}
					case "/backend-api/conversation/init":
						probes.Add(1)
						time.Sleep(900 * time.Millisecond)
						if scenario == "zero quota" {
							return upstreamTestResponse(200, `{"limits_progress":[{"feature_name":"image_gen","remaining":0}]}`), nil
						}
					case accountCheckPath:
						probes.Add(1)
						if scenario == "identity denied" || scenario == "zero quota" {
							return waitCancel(r.Context())
						}
						time.Sleep(1500 * time.Millisecond)
						if strings.HasPrefix(scenario, "plan denied") {
							return upstreamTestResponse(401, `{}`), nil
						}
						if scenario == "plan throttled" {
							return upstreamTestResponse(429, `{}`), nil
						}
					case "/":
						attempt := boot.Add(1)
						wantStart := int64(0)
						if scenario == "homepage retry" && attempt == 2 {
							wantStart = 300
						}
						if elapsed() != wantStart || r.Method != "GET" || r.URL.String() != chatGPTBaseURL+"/" ||
							r.Header.Get("Authorization") != "Bearer fixture" || r.Header.Get("OAI-Device-Id") != "fixture-device" ||
							r.Header.Get("OAI-Session-Id") != "fixture-session" || r.Header.Get("Sec-Fetch-Mode") != "navigate" {
							t.Errorf("expected current image session on homepage GET at %dms, got request at %dms", wantStart, elapsed())
						}
						if scenario == "homepage retry" && attempt == 1 {
							return upstreamTestResponse(503, "<html>private-detail</html>"), nil
						}
						if scenario == "plan throttled" {
							return waitCancel(r.Context())
						}
						time.Sleep(time.Duration(homeMS-wantStart) * time.Millisecond)
					case "/backend-api/sentinel/chat-requirements/prepare":
						checks.Add(1)
						if elapsed() != max(900, homeMS) {
							t.Errorf("session check at %dms, expected immediately after required checks and homepage", elapsed())
						}
						if scenario == "upload failed" || scenario == "plan denied" {
							return waitCancel(r.Context())
						}
						if scenario == "plan denied without reference" {
							return upstreamTestResponse(200, `{"prepare_token":"ready"}`), nil
						}
						time.Sleep(500 * time.Millisecond)
						if scenario == "session failed" {
							return upstreamTestResponse(403, `{}`), nil
						}
						return upstreamTestResponse(200, `{"prepare_token":"ready"}`), nil
					case "/backend-api/sentinel/chat-requirements/finalize":
						if scenario == "plan denied without reference" {
							return upstreamTestResponse(200, `{"token":"ok"}`), nil
						}
						time.Sleep(600 * time.Millisecond)
						return upstreamTestResponse(200, `{"token":"ok"}`), nil
					case "/backend-api/files":
						want := max(900, homeMS)
						if files.Add(1) == 2 {
							want = 3000
						}
						if elapsed() != want {
							t.Errorf("file allocation at %dms, want %dms", elapsed(), want)
						}
						if scenario == "session failed" {
							return waitCancel(r.Context())
						}
						time.Sleep(500 * time.Millisecond)
						if scenario == "upload failed" {
							return upstreamTestResponse(400, `{}`), nil
						}
						return upstreamTestResponse(200, `{"upload_url":"https://store.test/input","file_id":"input"}`), nil
					case "/backend-api/files/input/uploaded":
						time.Sleep(500 * time.Millisecond)
					case "/backend-api/f/conversation/prepare":
						prepares.Add(1)
						if elapsed() != prepareMS || r.Header.Get("OpenAI-Sentinel-Chat-Requirements-Token") != "ok" {
							t.Errorf("premature or delayed conversation prepare at %dms", elapsed())
						}
						return upstreamTestResponse(200, `{"status":"ok"}`), nil
					case "/backend-api/f/conversation":
						turns.Add(1)
						trace := httptrace.ContextClientTrace(r.Context())
						time.Sleep(25 * time.Millisecond)
						trace.GotConn(httptrace.GotConnInfo{Reused: true})
						time.Sleep(50 * time.Millisecond)
						trace.WroteRequest(httptrace.WroteRequestInfo{})
						time.Sleep(425 * time.Millisecond)
						return upstreamTestResponse(200, "data: {\"conversation_id\":\"turn\",\"message\":{\"author\":{\"role\":\"tool\"},\"metadata\":{\"async_task_type\":\"image_gen\"},\"content\":{\"content_type\":\"multimodal_text\",\"parts\":[{\"asset_pointer\":\"sediment://output\"}]}}}\n\ndata: [DONE]\n\n"), nil
					case "/backend-api/conversation/turn/attachment/output/download":
						return upstreamTestResponse(200, `{"download_url":"https://store.test/result"}`), nil
					case "/result":
						time.Sleep(200 * time.Millisecond)
						resp := upstreamTestResponse(200, "")
						reader, writer := io.Pipe()
						resp.Body, resp.ContentLength = reader, int64(len(image))
						time.AfterFunc(300*time.Millisecond, func() {
							io.WriteString(writer, image)
							writer.Close()
						})
						return resp, nil
					default:
						t.Errorf("unexpected path %s", r.URL.Path)
						return upstreamTestResponse(400, `{}`), nil
					}
					return upstreamTestResponse(200, `{}`), nil
				})}
				ctx := timedImageRequest(httptest.NewRequest("POST", "/v1/images/edits", nil)).Context()
				ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				s := &Server{}
				got, _, err := s.generateImageWithReservedEgress(ctx, client, Account{}, "edit", "gpt-image-2", "", "", refs)
				wantBoot := int32(1)
				if scenario == "homepage retry" {
					wantBoot = 2
					m := imageTimingFrom(ctx)
					if probes.Load() != 3 || files.Load() != 1 || m.values["bootstrap_retries"] != 1 || m.values["bootstrap_backoff_ms"] != 300 ||
						len(m.failures) != 1 || m.failures[0].Stage != "bootstrap" || m.failures[0].HTTPStatus != 503 || m.failures[0].Retry != "step" ||
						strings.Contains(m.failures[0].Reason, "private-detail") {
						t.Fatalf("probes=%d files=%d timing=%v history=%+v", probes.Load(), files.Load(), m.values, m.failures)
					}
				}
				if boot.Load() != wantBoot || ctx.Err() != nil {
					t.Fatalf("bootstrap=%d parent=%v error=%v", boot.Load(), ctx.Err(), err)
				}
				if scenario == "success" || scenario == "homepage retry" || strings.HasPrefix(scenario, "slow ") {
					detail := map[string]any{}
					total := imageTimingFrom(ctx).write(detail)
					timing := detail["image_timing"].(map[string]int64)
					n := int64(len(refs))
					if err != nil || len(got) != 1 || string(got[0].Bytes) != image || prepares.Load() != 1 || turns.Load() != 1 || int64(puts.Load()) != n ||
						total != prepareMS+1000 || timing["overlap_ms"] != overlapMS || timing["other_ms"] != 0 || timing["attempts"] != 1 ||
						timing["web_setup_ms"] != prepareMS || timing["preflight_plan_tail_ms"] != 600 ||
						timing["upload_allocate_overlap_ms"] != allocOverlapMS || timing["upload_plan_wait_ms"] != planWaitMS ||
						timing["upload_allocate_ms"] != 500*n || timing["upload_put_ms"] != 1000*n || timing["upload_confirm_ms"] != 500*n ||
						timing["submit_connect_ms"] != 25 || timing["submit_conn_reused"] != 1 || timing["submit_write_ms"] != 50 || timing["submit_response_ms"] != 425 ||
						timing["download_headers_ms"] != 200 || timing["download_body_ms"] != 300 {
						t.Fatalf("total=%d timing=%v turns=%d err=%v", total, timing, turns.Load(), err)
					}
					return
				}
				if err == nil || errors.Is(err, context.Canceled) || puts.Load() != 0 || prepares.Load() != 0 || turns.Load() != 0 {
					t.Fatalf("PUTs=%d prepares=%d turns=%d error=%v", puts.Load(), prepares.Load(), turns.Load(), err)
				}
				wantFiles, wantChecks, wantCanceled := int32(1), int32(1), int32(1)
				wantElapsed := int64(1500)
				var reason AccountStatusReason
				switch scenario {
				case "plan denied":
					reason = reasonAuth
				case "plan denied without reference":
					wantFiles, wantCanceled, reason = 0, 0, reasonAuth
				case "plan throttled":
					wantFiles, wantChecks, reason = 0, 0, reasonRate
				case "identity denied":
					wantFiles, wantChecks, wantElapsed, reason = 0, 0, 900, reasonAuth
				case "zero quota":
					wantFiles, wantChecks, wantElapsed, reason = 0, 0, 900, reasonQuota
				}
				if files.Load() != wantFiles || checks.Load() != wantChecks || canceled.Load() != wantCanceled || elapsed() != wantElapsed ||
					reason != "" && accountErrorReason(err) != reason {
					t.Fatalf("files=%d checks=%d canceled=%d elapsed=%d reason=%s err=%v", files.Load(), checks.Load(), canceled.Load(), elapsed(), accountErrorReason(err), err)
				}
			})
		})
	}
}
