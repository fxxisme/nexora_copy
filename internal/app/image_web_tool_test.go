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

func TestWebImageToolRetryReusesUploadAndSettlesOnce(t *testing.T) {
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
			store := NewStore(t.TempDir())
			defer store.Close()
			if err := store.SaveAccounts([]Account{{AccessToken: "fixture", Quota: 2}}); err != nil {
				t.Fatal(err)
			}
			s := &Server{store: store, cfg: Config{ImageAccountRetries: 2}, logSvc: &logService{store: store}}
			const prompt = "保留杯子的颜色和把手"
			var prepared, submitted []string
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
						Partial  message `json:"partial_query"`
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
						prepared = append(prepared, body.Partial.Content.Parts[0].(string))
						return upstreamTestResponse(200, `{"conduit_token":"conduit"}`), nil
					}
					parts := body.Messages[0].Content.Parts
					if turnID != trace || len(parts) != 2 || parts[0].(map[string]any)["asset_pointer"] != "file-service://input" {
						t.Fatalf("wrong turn or reference: %v", parts)
					}
					submitted = append(submitted, parts[1].(string))
					if len(submitted) > 2 {
						t.Fatal("submitted more than one retry")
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
			var accountID int64
			results, err := s.withImageAccount(ctx, "gpt-image-2", "", func(ctx context.Context, account *Account) ([]upstreamImageResult, error, bool) {
				accountID = account.ID
				items, err := client.GenerateImage(ctx, prompt, "gpt-image-2", "1:1", "1k", [][]byte{testPNG(t)}, imageGenerationOptions{Timeout: time.Second})
				return items, err, shouldRetryImageAccount(err)
			})
			if uploads.Load() != 1 || len(prepared) != 2 || len(submitted) != 2 || submitted[0] == submitted[1] {
				t.Fatalf("uploads=%d prepared=%v submitted=%v err=%v", uploads.Load(), prepared, submitted, err)
			}
			for i, text := range submitted {
				if prepared[i] != text || strings.Count(text, prompt) != 1 || !strings.Contains(text, "image generation tool") || !strings.Contains(text, "1K") {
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
			row, ok, err := store.AccountByID(accountID)
			if !ok || err != nil || row.Success != wantSuccess || row.Quota != 2-wantSuccess || row.ImageInflight != 0 {
				t.Fatalf("incorrect settlement: success=%d remaining=%d inflight=%d err=%v", row.Success, row.Quota, row.ImageInflight, err)
			}
			log := s.logSvc.list("call", "", "", 1)[0]["detail"].(map[string]any)
			timing := log["image_timing"].(map[string]any)
			if log["request_text"] != prompt || timing["attempts"] != 2.0 || timing["no_tool_retries"] != 1.0 || timing["no_tool_turns"] != float64(2-wantSuccess) || timing["poll_ms"] != nil || (!recovered && log["error_code"] != "image_tool_not_invoked") {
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
		{"refusal", "", "I can't assist with that request.", noImageToolEvent + done, "content_policy_violation"},
		{"error envelope", "", `{"size":"1024x1024","n":1,"error":"declined"}`, noImageToolEvent + done, "content_policy_violation"},
		{"refusal patch", `data: {"o":"patch","v":[{"p":"/message/refusal","o":"replace","v":"declined"}]}` + "\n\n", "", noImageToolEvent + done, "content_policy_violation"},
		{"quoted example", "", `Try this instead: {"size":"1024x1024","n":1}`, noImageToolEvent + done, "content_policy_violation"},
		{"moderation", `data: {"type":"moderation","moderation_response":{"blocked":true}}` + "\n\n", "", noImageToolEvent + done, "content_policy_violation"},
		{"quota", "", "You've hit the free plan limit for image generation", noImageToolEvent + done, "insufficient_quota"},
		{"missing done", "", "", noImageToolEvent, "poll"},
		{"missing metadata", "", "", done, "poll"},
		{"tool earlier", previousTool, "", noImageToolEvent + done, "poll"},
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
			} else if polls != 0 || imageGenerationErrorDetails(err).Code != tc.want {
				t.Fatalf("polls=%d err=%v, want %s", polls, err, tc.want)
			}
		})
	}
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
