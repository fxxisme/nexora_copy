package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

const noImageToolEvent = `data: {"type":"server_ste_metadata","metadata":{"tool_invoked":false,"turn_use_case":"multimodal"}}` + "\n\n"

func TestWebImageToolRetryChangesIdentityAndSettlesOnce(t *testing.T) {
	image := string(testPNG(t))
	var uploads atomic.Int32
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uploads.Add(1)
		w.WriteHeader(201)
	}))
	defer storage.Close()
	for _, recovered := range []bool{true, false} {
		t.Run(fmt.Sprintf("recover=%t", recovered), func(t *testing.T) {
			uploads.Store(0)
			s := imageRetryTestServer(t, 5, 2, 2)
			preflight := false
			s.cfg.ImageAccountRemotePreflight = &preflight
			wantAttempts := 4
			if recovered {
				wantAttempts = 2
			}
			const prompt = "保留杯子的颜色和把手"
			var prepared int
			var submitted []string
			var trace string
			client := &UpstreamClient{token: "fixture", userAgent: "test", client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
				switch r.URL.Path {
				case "/":
					return upstreamTestResponse(200, "<html></html>"), nil
				case "/backend-api/sentinel/chat-requirements/prepare":
					return upstreamTestResponse(200, `{"prepare_token":"prepared"}`), nil
				case "/backend-api/sentinel/chat-requirements/finalize":
					return upstreamTestResponse(200, `{"token":"requirements"}`), nil
				case "/backend-api/files":
					return upstreamTestResponse(200, fmt.Sprintf(`{"file_id":"input","upload_url":%q}`, storage.URL)), nil
				case "/backend-api/files/input/uploaded":
					return upstreamTestResponse(200, `{}`), nil
				case "/backend-api/f/conversation/prepare", "/backend-api/f/conversation":
					type message struct{ Content struct{ Parts []any } }
					var body struct {
						Model    string
						Partial  json.RawMessage `json:"partial_query"`
						Messages []message
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model != "gpt-image-2" {
						t.Fatalf("model=%s err=%v", body.Model, err)
					}
					turnID := r.Header.Get("X-Oai-Turn-Trace-Id")
					if strings.HasSuffix(r.URL.Path, "/prepare") {
						if turnID == "" || turnID == trace {
							t.Fatal("missing or reused turn trace")
						}
						trace = turnID
						if body.Partial != nil || len(body.Messages) != 0 {
							t.Fatal("prepare sent the prompt before submission")
						}
						prepared++
						return upstreamTestResponse(200, `{"conduit_token":"conduit"}`), nil
					}
					parts := body.Messages[0].Content.Parts
					if turnID != trace || len(parts) != 2 || parts[0].(map[string]any)["asset_pointer"] != "file-service://input" {
						t.Fatalf("wrong turn or reference: %v", parts)
					}
					submitted = append(submitted, parts[1].(string))
					if len(submitted) > wantAttempts {
						t.Fatal("exceeded no-tool retry budget")
					}
					if recovered && len(submitted) == 2 {
						return upstreamTestResponse(200, `data: {"conversation_id":"second","message":{"author":{"role":"tool"},"metadata":{"async_task_type":"image_gen"},"content":{"content_type":"multimodal_text","parts":[{"asset_pointer":"sediment://final"}]}}}`+"\n\ndata: [DONE]\n\n"), nil
					}
					return upstreamTestResponse(200, "data: \"v1\"\n\n"+
						`data: {"conversation_id":"first","message":{"author":{"role":"assistant"},"content":{"parts":["{\"referenced_image_ids\":[\"input\"]}"]}}}`+"\n\n"+
						`data: {"o":"patch","v":[{"p":"/message/content/parts/0","o":"append","v":{"asset_pointer":"sediment://input"}}]}`+"\n\n"+
						noImageToolEvent+"data: [DONE]\n\n"), nil
				case "/backend-api/conversation/second/attachment/final/download":
					return upstreamTestResponse(200, `{"download_url":"https://example.test/output"}`), nil
				case "/output":
					return upstreamTestResponse(200, image), nil
				default:
					return nil, fmt.Errorf("unexpected request %s", r.URL.Path)
				}
			})}
			ctx := timedImageRequest(httptest.NewRequest("POST", "/v1/images/edits", nil)).Context()
			callID := s.logCallStart(ctx, nil, "/v1/images/edits", "gpt-image-2", "图生图", prompt)
			seen := map[int64]bool{}
			var lastID int64
			results, err := s.withImageAccount(ctx, "gpt-image-2", "", func(ctx context.Context, account *Account) ([]upstreamImageResult, error, bool) {
				if seen[account.ID] {
					t.Fatal("reused previous identity")
				}
				seen[account.ID], lastID = true, account.ID
				c := &UpstreamClient{token: account.AccessToken, userAgent: "test", client: client.client}
				return s.runImageAttemptWithClient(ctx, c, *account, prompt, "gpt-image-2", "1:1", "1k", [][]byte{testPNG(t)})
			})
			if int(uploads.Load()) != wantAttempts || prepared != wantAttempts || len(submitted) != wantAttempts || len(seen) != wantAttempts {
				t.Fatalf("uploads=%d prepared=%v submitted=%v err=%v", uploads.Load(), prepared, submitted, err)
			}
			for _, text := range submitted {
				if text != submitted[0] || strings.Count(text, prompt) != 1 || !strings.Contains(text, "image generation tool") || !strings.Contains(text, "1K") {
					t.Errorf("inconsistent or incomplete instructions: %q", text)
				}
			}
			wantSuccess := 0
			if recovered {
				if err != nil || len(results) != 1 || string(results[0].Bytes) != image || results[0].RevisedPrompt != prompt {
					t.Fatalf("results=%v err=%v", results, err)
				}
				s.logCallSuccess(callID, "/v1/images/edits", "gpt-image-2", "图生图", nil)
				wantSuccess = 1
			} else {
				detail := imageGenerationErrorDetails(err)
				if !errors.Is(err, errImageToolNotInvoked) || shouldRetryImageAccount(err) || detail.Status != 502 || detail.Code != "image_tool_not_invoked" {
					t.Fatalf("unexpected final error: %v %+v", err, detail)
				}
				s.logCallFailure(callID, "/v1/images/edits", "gpt-image-2", "图生图", err, nil)
			}
			for _, row := range s.store.LoadAccounts() {
				success, fail := 0, 0
				if seen[row.ID] {
					fail = 1
				}
				if recovered && row.ID == lastID {
					success, fail = 1, 0
				}
				if row.Success != success || row.Fail != fail || row.WindowFail != fail || row.Quota != 2-success || row.ImageInflight != 0 || row.Status != AccountActive {
					t.Fatalf("incorrect settlement: id=%d success=%d fail=%d remaining=%d inflight=%d", row.ID, row.Success, row.Fail, row.Quota, row.ImageInflight)
				}
			}
			log := s.logSvc.list("call", "", "", 1)[0]["detail"].(map[string]any)
			timing := log["image_timing"].(map[string]any)
			if log["request_text"] != prompt || timing["attempts"] != float64(wantAttempts) || timing["no_tool_retries"] != float64(wantAttempts-1) || timing["no_tool_turns"] != float64(wantAttempts-wantSuccess) || timing["poll_ms"] != nil || (!recovered && log["error_code"] != "image_tool_not_invoked") || log["image_no_output_account_ids"] == nil {
				t.Fatalf("unexpected log: %v", log)
			}
		})
	}
}

func TestWebImageToolConservativeRetry(t *testing.T) {
	const start = "data: {\"conversation_id\":\"turn\"}\n\n"
	const done = "data: [DONE]\n\n"
	const previousTool = `data: {"type":"server_ste_metadata","metadata":{"tool_invoked":true}}` + "\n\n"
	const imageTask = `data: {"message":{"author":{"role":"tool"},"metadata":{"async_task_type":"image_gen"},"status":"in_progress"}}` + "\n\n"
	for _, tc := range []struct {
		name, events, message, ending, want string
	}{
		{"empty", "", "", noImageToolEvent + done, "image_tool_not_invoked"},
		{"no refusal", `data: {"p":"/message/refusal","o":"replace","v":false}` + "\n\n", "", noImageToolEvent + done, "image_tool_not_invoked"},
		{"size and count", "", "```json\n{\"n\":1,\"size\":\"1024x1024\"}\n```", noImageToolEvent + done, "image_tool_not_invoked"},
		{"unspecified refusal", "", "I can't assist with that request.", noImageToolEvent + done, "upstream_image_task_error"},
		{"capability EN", "", "I can’t generate or edit the image in this chat.", noImageToolEvent + done, "upstream_image_task_error"},
		{"capability CN", "", "抱歉，我目前无法在此对话中直接生成或编辑图片。", noImageToolEvent + done, "upstream_image_task_error"},
		{"capability CN alternate", "", "我目前无法在此聊天中直接生成或编辑图片。", noImageToolEvent + done, "upstream_image_task_error"},
		{"explicit policy", "", "这次请求违反了内容政策。", noImageToolEvent + done, "content_policy_violation"},
		{"error envelope", "", `{"size":"1024x1024","n":1,"error":"declined"}`, noImageToolEvent + done, "upstream_image_task_error"},
		{"refusal patch", `data: {"o":"patch","v":[{"p":"/message/refusal","o":"replace","v":"declined"}]}` + "\n\n", "", noImageToolEvent + done, "content_policy_violation"},
		{"quoted example", "", `Try this instead: {"size":"1024x1024","n":1}`, noImageToolEvent + done, "upstream_image_task_error"},
		{"moderation", `data: {"type":"moderation","moderation_response":{"blocked":true}}` + "\n\n", "", noImageToolEvent + done, "content_policy_violation"},
		{"quota", "", "You've hit the free plan limit for image generation", noImageToolEvent + done, "insufficient_quota"},
		{"missing done", "", "", noImageToolEvent, "poll"},
		{"missing metadata", "", "", done, "poll"},
		{"conflicting conversation", `data: {"conversation_id":"another"}` + "\n\n", "", noImageToolEvent + done, "poll"},
		{"metadata error", `data: {"message":{"author":{"role":"assistant"},"metadata":{"is_error":true}}}` + "\n\n", "", noImageToolEvent + done, "poll"},
		{"metadata task", "", "", `data: {"type":"server_ste_metadata","metadata":{"tool_invoked":false,"image_gen_async":true}}` + "\n\n" + done, "poll"},
		{"metadata refusal", "", "", `data: {"type":"server_ste_metadata","metadata":{"tool_invoked":false,"refusal":"refused"}}` + "\n\n" + done, "content_policy_violation"},
		{"tool earlier", previousTool, "", noImageToolEvent + done, "poll"},
		{"delayed task", `data: {"message":{"author":{"role":"assistant"},"metadata":{"image_gen_delayed":true}}}` + "\n\n", "", noImageToolEvent + done, "poll"},
		{"estimated duration", `data: {"p":"/message/metadata/image_gen_estimated_duration_ms","v":1000}` + "\n\n", "", noImageToolEvent + done, "poll"},
		{"task earlier", imageTask, "", noImageToolEvent + done, "poll"},
		{"task patch", `data: {"o":"patch","v":[{"p":"/message/metadata/async_task_type","o":"add","v":"image_gen"}]}` + "\n\n", "", noImageToolEvent + done, "poll"},
		{"image use case", "", "", `data: {"type":"server_ste_metadata","metadata":{"tool_invoked":false,"turn_use_case":"image gen"}}` + "\n\n" + done, "poll"},
		{"broken event", "data: {\"message\":\n\n", "", noImageToolEvent + done, "poll"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			polls := 0
			client := &UpstreamClient{client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
				polls++
				return upstreamTestResponse(400, `{}`), nil
			})}
			text := fmt.Sprintf("data: {\"message\":{\"author\":{\"role\":\"assistant\"},\"content\":{\"parts\":[%q]}}}\n\n", tc.message)
			_, err := client.readImageTurn(t.Context(), io.NopCloser(strings.NewReader(start+tc.events+text+tc.ending)), "test", nil, imageGenerationOptions{Timeout: time.Second})
			if tc.want == "poll" {
				if polls != 1 || errors.Is(err, errImageToolNotInvoked) {
					t.Fatalf("expected recovery of existing turn, polls=%d err=%v", polls, err)
				}
			} else if polls != 0 || classifyImageGenerationError(err).Code != tc.want || shouldRetryImageAccount(err) != (tc.want == "image_tool_not_invoked") {
				t.Fatalf("polls=%d err=%v, want %s", polls, err, tc.want)
			}
		})
	}
}

func TestWebImageToolBudgetsRequireExplicitNonInvocation(t *testing.T) {
	ctx := t.Context()
	empty := noImageToolResult(ctx, "")
	params := noImageToolResult(ctx, `{"size":"1024x1024","n":1}`)
	budget := imageRetryBudget{enabled: true}
	for range 3 {
		for _, err := range []error{empty, params} {
			if stop := budget.next(ctx, err, shouldRetryImageAccount(err)); stop != nil {
				t.Fatalf("independent retry ended early: %v", stop)
			}
		}
	}
	for _, err := range []error{empty, params} {
		var stopped *imagePoolError
		if !errors.As(budget.next(ctx, err, true), &stopped) || stopped.code != imageRetryExhausted {
			t.Fatalf("missing retry cap for %v", err)
		}
		disabled := imageRetryBudget{}
		if disabled.next(ctx, err, true) == nil {
			t.Fatal("retry despite image_account_retries=0")
		}
	}
	for _, err := range []error{errImageToolNotInvoked, imagePhaseFailure(imageSubmitted, errImageParametersOnly), imagePhaseFailure(imageDownloading, errImageToolNotInvoked)} {
		if shouldRetryImageAccount(err) {
			t.Fatalf("missing explicit non-invocation evidence: %v", err)
		}
	}
}

func TestImagePollTerminalRequiresStableTurnAndNoTasks(t *testing.T) {
	const snapshot = `{"current_node":"a","mapping":{"u":{"message":{"id":"request","author":{"role":"user"}}},"a":{"parent":"u","children":[],"message":{"author":{"role":"assistant"},"status":"finished_successfully","channel":"final","recipient":"all","end_turn":true,"metadata":{"is_complete":true,"finish_details":{"type":"stop"}},"content":{"content_type":"text","parts":["reply"]}}}}}`
	const absent = `{"tasks":[{"conversation_id":"another"}]}`
	const output = `{"messages":[{"author":{"role":"tool"},"content":{"parts":[{"asset_pointer":"sediment://result"}]}}]}`
	for _, tc := range []struct {
		name, turn, taskResponse, code string
		wantPolls, wantChecks          int
	}{
		{"final text", snapshot, absent, "upstream_image_task_error", 3, 3},
		{"final text after invocation", strings.Replace(snapshot, `"is_complete"`, `"tool_invoked":true,"is_complete"`, 1), absent, "upstream_image_task_error", 3, 3},
		{"empty", strings.Replace(snapshot, `"reply"`, `""`, 1), absent, "no_image_generated", 4, 4},
		{"task still present", snapshot, `{"tasks":[{"original_conversation_id":"turn"}]}`, "", 5, 4},
		{"truncated", snapshot, `{"tasks":[],"has_more":true}`, "", 5, 4},
		{"malformed", snapshot, `{"tasks":[{}]}`, "", 5, 4},
		{"query failed", snapshot, `invalid`, "", 5, 4},
		{"different request", strings.Replace(snapshot, `"request"`, `"old"`, 1), absent, "", 5, 0},
		{"not final", strings.Replace(snapshot, `"final"`, `"analysis"`, 1), absent, "", 5, 0},
		{"pending image", strings.Replace(snapshot, `"is_complete"`, `"image_gen_async":true,"is_complete"`, 1), absent, "", 5, 0},
		{"tool parameters", strings.Replace(snapshot, `"reply"`, `"{\"size\":\"1024x1024\",\"n\":1}"`, 1), absent, "", 5, 0},
		{"task interrupts stability", snapshot, "temporary", "upstream_image_task_error", 5, 5},
		{"snapshot changes", snapshot, "changed", "upstream_image_task_error", 5, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				polls, checks := 0, 0
				client := &UpstreamClient{client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
					switch r.URL.Path {
					case "/backend-api/conversation/turn":
						polls++
						if polls == 5 && tc.code == "" {
							return upstreamTestResponse(200, output), nil
						}
						if polls == 2 && tc.taskResponse == "changed" {
							return upstreamTestResponse(200, strings.Replace(tc.turn, `"reply"`, `"new reply"`, 1)), nil
						}
						return upstreamTestResponse(200, tc.turn), nil
					case "/backend-api/tasks":
						checks++
						if tc.taskResponse == "temporary" && checks == 2 {
							return upstreamTestResponse(200, `{"tasks":[{"conversation_id":"turn"}]}`), nil
						}
						if tc.taskResponse == "temporary" || tc.taskResponse == "changed" {
							return upstreamTestResponse(200, absent), nil
						}
						return upstreamTestResponse(200, tc.taskResponse), nil
					default:
						return nil, fmt.Errorf("unexpected path %s", r.URL.Path)
					}
				})}
				_, ids, err := client.pollTurnImageIDs(t.Context(), "turn", imageGenerationOptions{Timeout: time.Minute, PollInterval: 5 * time.Second, requestMessageID: "request"}, nil, nil, nil)
				if polls != tc.wantPolls || checks != tc.wantChecks || shouldRetryImageAccount(err) {
					t.Fatalf("polls=%d checks=%d err=%v", polls, checks, err)
				}
				if tc.code == "" {
					if err != nil || len(ids) != 1 || ids[0] != "result" {
						t.Fatalf("lost late image: ids=%v err=%v", ids, err)
					}
				} else if err == nil || imageGenerationErrorDetails(err).Code != tc.code {
					t.Fatalf("wrong terminal error: %v", err)
				}
			})
		})
	}
}

func TestImagePollOrderedMessagesAndStaleTurn(t *testing.T) {
	const user = `{"id":"request","author":{"role":"user"}}`
	const text = `{"id":"reply","author":{"role":"assistant"},"status":"finished_successfully","channel":"final","recipient":"all","end_turn":true,"metadata":{"is_complete":true,"finish_details":{"type":"stop"}},"content":{"content_type":"text","parts":["no image"]}}`
	const output = `{"id":"img","author":{"role":"tool"},"status":"finished_successfully","content":{"parts":[{"asset_pointer":"sediment://new"}]}}`
	const complete = `{"messages":[` + user + `,` + text + `]}`
	for _, tc := range []struct{ name, first, reason string }{
		{"stable final", complete, "poll_final_text"},
		{"unanchored", `{"messages":[` + text + `]}`, "poll_no_anchor"},
		{"inconsistent parent", strings.Replace(complete, `"id":"reply"`, `"id":"reply","parent_id":"other"`, 1), "poll_no_anchor"},
		{"stale list", `{"messages":[{"id":"old","author":{"role":"user"}},` + strings.Replace(output, "://new", "://old", 1) + `]}`, "poll_wrong_turn"},
		{"stale tree", `{"current_node":"img","mapping":{"u":{"message":{"id":"old","author":{"role":"user"}}},"img":{"parent":"u","message":` + strings.Replace(output, "://new", "://old", 1) + `}}}`, "poll_wrong_turn"},
		{"active work", strings.Replace(complete, `"is_complete":true`, `"is_complete":true,"image_gen_async":true`, 1), "poll_async"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := timedImageRequest(httptest.NewRequest("POST", "/", nil)).Context()
				polls, tasks := 0, 0
				client := &UpstreamClient{client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
					switch r.URL.Path {
					case "/backend-api/conversation/turn":
						polls++
						if polls == 1 || tc.reason == "poll_final_text" {
							return upstreamTestResponse(200, tc.first), nil
						}
						return upstreamTestResponse(200, `{"messages":[`+user+`,`+output+`]}`), nil
					case "/backend-api/tasks":
						tasks++
						return upstreamTestResponse(200, `{"tasks":[]}`), nil
					default:
						t.Fatalf("unexpected call %s", r.URL.Path)
						return nil, nil
					}
				})}
				_, ids, err := client.pollTurnImageIDs(ctx, "turn", imageGenerationOptions{Timeout: time.Minute, PollInterval: 5 * time.Second, requestMessageID: "request"}, nil, nil, nil)
				m := imageTimingFrom(ctx)
				if m.values[tc.reason] != 1 || m.values["poll_messages"] == 0 {
					t.Fatalf("unexpected diagnosis: %v", m.values)
				}
				if tc.reason == "poll_final_text" {
					if polls != 3 || tasks != 3 || !isImageTextReplyFailure(err) || m.lastPollState != tc.reason {
						t.Fatalf("polls=%d tasks=%d err=%v last=%s", polls, tasks, err, m.lastPollState)
					}
				} else if err != nil || len(ids) != 1 || ids[0] != "new" || tasks != 0 || m.lastPollState != "poll_found" {
					t.Fatalf("ids=%v tasks=%d err=%v last=%s", ids, tasks, err, m.lastPollState)
				}
			})
		})
	}
}

func TestImagePollExplicitToolFailure(t *testing.T) {
	const failed = `{"current_node":"tool","mapping":{
		"u":{"message":{"id":"request","author":{"role":"user"}}},
		"call":{"parent":"u","message":{"author":{"role":"assistant"},"recipient":"image_gen","status":"finished_successfully","metadata":{"tool_invoked":true,"image_gen_estimated_duration_ms":30000}}},
		"tool":{"parent":"call","message":{"author":{"role":"tool"},"status":"finished_successfully","metadata":{"is_error":true},"content":{"content_type":"text","parts":["We experienced an error when generating images."]}}}}}`
	const final = `"final":{"parent":"tool","message":{"author":{"role":"assistant"},"status":"finished_successfully","channel":"final","recipient":"all","end_turn":true,"metadata":{"is_complete":true,"finish_details":{"type":"stop"}},"content":{"content_type":"text","parts":["generation failed"]}}},`
	const absent = `{"tasks":[]}`
	const output = `{"messages":[{"author":{"role":"tool"},"content":{"parts":[{"asset_pointer":"sediment://result"}]}}]}`
	withFinal := strings.Replace(failed, `"current_node":"tool","mapping":{`, `"current_node":"final","mapping":{`+final, 1)
	for _, tc := range []struct {
		name, turn, tasks, reason string
	}{
		{"failed tool leaf", failed, absent, "poll_tool_failed"},
		{"finished tagged tool", strings.Replace(failed, `"is_error"`, `"async_task_type":"image_gen","is_error"`, 1), absent, "poll_tool_failed"},
		{"final assistant after tool", withFinal, absent, "poll_tool_failed"},
		{"other request", strings.Replace(failed, `"request"`, `"old"`, 1), "", "poll_wrong_turn"},
		{"sibling failure", strings.Replace(withFinal, `"parent":"tool"`, `"parent":"call"`, 1), "", "poll_not_terminal"},
		{"broken branch", strings.Replace(failed, `"parent":"u"`, `"parent":"tool"`, 1), "", "poll_no_anchor"},
		{"quoted error", strings.Replace(failed, `"role":"tool"`, `"role":"assistant"`, 1), "", "poll_not_terminal"},
		{"not an error", strings.Replace(failed, `"is_error":true`, `"is_error":false`, 1), "", "poll_not_terminal"},
		{"unrelated error", strings.Replace(failed, "generating images", "reading files", 1), "", "poll_not_terminal"},
		{"unfinished tool", strings.ReplaceAll(failed, `"finished_successfully"`, `"in_progress"`), "", "poll_unfinished"},
		{"async work", strings.Replace(failed, `"is_error"`, `"image_gen_async":true,"is_error"`, 1), "", "poll_async"},
		{"preview", strings.Replace(failed, `"is_error"`, `"is_preview":true,"is_error"`, 1), "", "poll_pending_asset"},
		{"task running", failed, `{"tasks":[{"original_conversation_id":"turn"}]}`, "poll_task_present"},
		{"incomplete list", failed, `{"tasks":[],"next_cursor":"more"}`, "poll_tasks_incomplete"},
		{"task lookup error", failed, `not JSON`, "poll_task_errors"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := timedImageRequest(httptest.NewRequest("POST", "/v1/images/edits", nil)).Context()
				polls := 0
				client := &UpstreamClient{client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
					switch r.URL.Path {
					case "/backend-api/conversation/turn":
						polls++
						if polls == 1 {
							return upstreamTestResponse(200, tc.turn), nil
						}
						return upstreamTestResponse(200, output), nil
					case "/backend-api/tasks":
						if tc.tasks == "" {
							t.Fatal("unexpected task query")
						}
						time.Sleep(100 * time.Millisecond)
						return upstreamTestResponse(200, tc.tasks), nil
					default:
						t.Fatalf("unexpected request %s", r.URL.Path)
						return nil, nil
					}
				})}
				_, ids, err := client.pollTurnImageIDs(ctx, "turn", imageGenerationOptions{Timeout: 120 * time.Second, requestMessageID: "request"}, nil, nil, nil)
				metrics := imageTimingFrom(ctx).values
				if metrics[tc.reason] != 1 || (tc.tasks != "" && metrics["poll_tasks_ms"] != 100) {
					t.Fatalf("wrong diagnosis: %v", metrics)
				}
				if tc.reason == "poll_tool_failed" {
					detail := imageGenerationErrorDetails(err)
					if polls != 1 || shouldRetryImageAccount(err) || accountFailureReason(err) != "生图工具执行失败" || classifyImageGenerationError(err).Code != "upstream_image_tool_failed" ||
						detail.Status != 502 || detail.Code != "upstream_image_task_error" || detail.Message != publicImageFailed || detail.Timeout {
						t.Fatalf("polls=%d err=%v detail=%+v", polls, err, detail)
					}
				} else if err != nil || polls != 2 || len(ids) != 1 || ids[0] != "result" || metrics["poll_found"] != 1 {
					t.Fatalf("lost late image: ids=%v err=%v metrics=%v", ids, err, metrics)
				}
			})
		})
	}
}

func TestImagePollTimeoutBreakdownAfterShortSSE(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := timedImageRequest(httptest.NewRequest("POST", "/v1/images/edits", nil)).Context()
		reader, writer := io.Pipe()
		defer reader.Close()
		go func() {
			defer writer.Close()
			fmt.Fprint(writer, "data: {\"conversation_id\":\"turn\"}\n\n")
			time.Sleep(531 * time.Millisecond)
			fmt.Fprint(writer, `data: {"type":"server_ste_metadata","metadata":{"tool_invoked":true}}`+"\n\n")
			time.Sleep(4100 * time.Millisecond)
			fmt.Fprint(writer, "data: [DONE]\n\n")
		}()
		client := &UpstreamClient{client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
			if r.Method != "GET" || r.URL.Path != "/backend-api/conversation/turn" {
				t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
			}
			time.Sleep(300 * time.Millisecond)
			return upstreamTestResponse(200, `{"async_status":"in_progress"}`), nil
		})}
		_, err := client.readImageTurn(ctx, reader, "edit", nil, imageGenerationOptions{
			Timeout: 120 * time.Second, PollInterval: 4 * time.Second, requestMessageID: "request",
		})
		if !errors.Is(err, context.DeadlineExceeded) || imageGenerationErrorDetails(err).Code != "image_poll_timeout" ||
			!imageMayHaveStarted(err) || shouldRetryImageAccount(err) {
			t.Fatalf("unsafe recovery: %v", err)
		}
		detail := map[string]any{}
		elapsed := imageTimingFrom(ctx).write(detail)
		m := detail["image_timing"].(map[string]int64)
		if elapsed != 124631 || m["sse_ms"] != 4631 || m["sse_first_tool_ms"] != 531 || m["poll_ms"] != 120000 ||
			m["poll_requests"] != 28 || m["poll_async"] != 28 || m["poll_task_checks"] != 0 || m["poll_errors"] != 0 ||
			m["poll_conversation_ms"] != 8400 || m["poll_wait_ms"] != 111600 || m["overlap_ms"] != 0 || m["other_ms"] != 0 {
			t.Fatalf("elapsed=%d metrics=%v", elapsed, m)
		}
	})
}

func TestWebImageToolProgressPreventsResubmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		defer reader.Close()
		var polls atomic.Int32
		client := &UpstreamClient{client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
			switch r.URL.Path {
			case "/backend-api/conversation/turn":
				if polls.Add(1) == 1 {
					return upstreamTestResponse(200, `{"messages":[{"author":{"role":"tool"},"status":"in_progress","metadata":{"async_task_type":"image_gen"}}]}`), nil
				}
				return upstreamTestResponse(200, `{"messages":[{"author":{"role":"tool"},"metadata":{"async_task_type":"image_gen"},"content":{"content_type":"multimodal_text","parts":[{"asset_pointer":"sediment://output"}]}}]}`), nil
			case "/backend-api/conversation/turn/attachment/output/download":
				return upstreamTestResponse(200, `{"download_url":"https://example.test/output"}`), nil
			case "/output":
				return upstreamTestResponse(200, "finished"), nil
			default:
				return nil, fmt.Errorf("unexpected request %s", r.URL.Path)
			}
		})}
		go func() {
			defer writer.Close()
			io.WriteString(writer, "data: {\"conversation_id\":\"turn\"}\n\n")
			io.WriteString(writer, `data: {"message":{"author":{"role":"tool"},"status":"in_progress","metadata":{"async_task_type":"image_gen"}}}`+"\n\n")
			time.Sleep(30 * time.Second)
			io.WriteString(writer, noImageToolEvent+"data: [DONE]\n\n")
		}()
		got, err := client.readImageTurn(t.Context(), reader, "edit", []string{"input"}, imageGenerationOptions{Timeout: time.Minute})
		if err != nil || len(got) != 1 || string(got[0].Bytes) != "finished" || polls.Load() != 2 {
			t.Fatalf("got=%v polls=%d err=%v", got, polls.Load(), err)
		}
	})
}
