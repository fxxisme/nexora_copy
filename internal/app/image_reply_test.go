package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

const imageTechnicalMessage = "抱歉，本次图片生成遇到技术错误，未能成功输出图片。请重新发送生成请求。"

func TestImageReplyDecisions(t *testing.T) {
	for _, tc := range []struct {
		text   string
		kind   imageReplyKind
		code   string
		status int
		reason AccountStatusReason
	}{
		{"I can’t generate images in this chat.", replyText, "upstream_image_task_error", 502, ""},
		{"Draw a sign that says “technical issue”.", replyText, "upstream_image_task_error", 502, ""},
		{"示例：“本次图片生成遇到技术错误。”", replyText, "upstream_image_task_error", 502, ""},
		{"We encountered a technical issue while generating your image.", replyTechnical, "upstream_image_technical_error", 502, ""},
		{imageTechnicalMessage, replyTechnical, "upstream_image_technical_error", 502, ""},
		{"生图服务暂时不可用，请稍后重试。", replyTechnical, "upstream_image_technical_error", 502, ""},
		{"遇到技术错误，但仍在生成图片，请稍候。", replyText, "upstream_image_task_error", 502, ""},
		{"触发内容安全策略，图片生成额度不足，遇到技术错误。", replyPolicy, "content_policy_violation", 400, ""},
		{"Image generation was blocked by our content policy. Too many requests.", replyPolicy, "content_policy_violation", 400, ""},
		{"You've run out of image generation credits.", replyQuota, "insufficient_quota", 429, reasonQuota},
		{"图片生成配额已耗尽，遇到技术错误。", replyQuota, "insufficient_quota", 429, reasonQuota},
		{"You've hit the rate limit for image generation.", replyRate, "rate_limit_exceeded", 429, reasonRate},
		{"图片生成服务触发了频率限制，需要等待约 **3 分钟**后才能继续。", replyRate, "rate_limit_exceeded", 429, reasonRate},
	} {
		t.Run(tc.text, func(t *testing.T) {
			err := noImageToolResult(t.Context(), tc.text)
			got := classifyImageGenerationError(err)
			if imageReplyOf(err) != tc.kind || got.Code != tc.code || got.Status != tc.status || accountErrorReason(err) != tc.reason {
				t.Fatalf("kind=%s detail=%+v reason=%s", imageReplyOf(err), got, accountErrorReason(err))
			}
			if tc.reason == "" && shouldRetryImageAccount(err) != (tc.kind == replyTechnical) {
				t.Fatalf("unexpected retry decision for %s", tc.kind)
			}
			if tc.reason != "" {
				account := Account{Status: AccountActive, Quota: 4}
				applyAccountFailureState(&account, err, nowISO())
				if account.StatusReason != tc.reason || (account.Quota == 0) != (tc.reason == reasonQuota) {
					t.Fatalf("limit reason=%s remaining=%d", account.StatusReason, account.Quota)
				}
			}
			rec := httptest.NewRecorder()
			writeImageGenerationError(rec, err)
			if rec.Code != tc.status || strings.Contains(rec.Body.String(), tc.text) || strings.Contains(rec.Body.String(), "technical_error") {
				t.Fatalf("public error: %s", rec.Body)
			}
		})
	}
}

func TestImageReplyStructuredLimitAndTechnicalSafety(t *testing.T) {
	for _, tc := range []struct {
		body   string
		reason AccountStatusReason
		code   string
	}{
		{`{"error":{"code":"rate_limit_exceeded","message":"Rate limit for image generation"}}`, reasonRate, "rate_limit_exceeded"},
		{`{"error":{"code":"insufficient_quota","message":"No image credits remaining"}}`, reasonQuota, "insufficient_quota"},
	} {
		err := &upstreamStatusError{StatusCode: 429, Path: "/backend-api/f/conversation", Body: tc.body}
		if accountErrorReason(err) != tc.reason || classifyImageGenerationError(err).Code != tc.code {
			t.Fatalf("wrong limit decision for %s", tc.body)
		}
	}
	technical := imageTextReplyFailure(imageTechnicalMessage)
	for _, err := range []error{technical, imagePhaseFailure(imageSubmitted, technical), imagePhaseFailure(imageDownloading, technical)} {
		budget := imageRetryBudget{enabled: true}
		if shouldRetryImageAccount(err) || budget.next(t.Context(), err, true) == nil {
			t.Fatalf("technical text without terminal proof triggered another submission: %v", err)
		}
	}
}

func TestImageTechnicalRetryBudgetAndLogs(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		retries, successAt, attempts int
	}{
		{"disabled", 0, 0, 1},
		{"recovered", 2, 3, 3},
		{"exhausted", 2, 0, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := imageRetryTestServer(t, 4, 3, tc.retries)
			s.cfg.ImageAccountRemotePreflight = boolPtr(false)
			const path = "/v1/images/generations"
			ctx := timedImageRequest(httptest.NewRequest("POST", path, nil)).Context()
			id := s.logCallStart(ctx, nil, path, "gpt-image-2", "文生图", "test")
			var posts int
			image := string(testPNG(t))
			doer := upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
				switch r.URL.Path {
				case "/":
					return upstreamTestResponse(200, "<html></html>"), nil
				case "/backend-api/sentinel/chat-requirements/prepare":
					return upstreamTestResponse(200, `{"prepare_token":"prepared"}`), nil
				case "/backend-api/sentinel/chat-requirements/finalize":
					return upstreamTestResponse(200, `{"token":"requirements"}`), nil
				case "/backend-api/f/conversation/prepare":
					return upstreamTestResponse(200, `{"conduit_token":"conduit"}`), nil
				case "/backend-api/f/conversation":
					posts++
					if posts == tc.successAt {
						return upstreamTestResponse(200, `data: {"conversation_id":"turn","message":{"author":{"role":"tool"},"metadata":{"async_task_type":"image_gen"},"content":{"content_type":"multimodal_text","parts":[{"asset_pointer":"sediment://final"}]}}}`+"\n\ndata: [DONE]\n\n"), nil
					}
					return upstreamTestResponse(200, imageReplySSE(imageTechnicalMessage, noImageToolEvent, true)), nil
				case "/backend-api/conversation/turn/attachment/final/download":
					return upstreamTestResponse(200, `{"download_url":"https://example.test/output"}`), nil
				case "/output":
					return upstreamTestResponse(200, image), nil
				default:
					return nil, fmt.Errorf("unexpected request %s", r.URL.Path)
				}
			})
			items, err := s.withImageAccount(ctx, "gpt-image-2", "", func(ctx context.Context, a *Account) ([]upstreamImageResult, error, bool) {
				c := &UpstreamClient{token: a.AccessToken, userAgent: "test", client: doer}
				return s.runImageAttemptWithClient(ctx, c, *a, "test", "gpt-image-2", "", "", nil)
			})
			if posts != tc.attempts || (err == nil) != (tc.successAt > 0) {
				t.Fatalf("posts=%d err=%v", posts, err)
			}
			if err == nil {
				if len(items) != 1 || string(items[0].Bytes) != image {
					t.Fatal("missing recovered image")
				}
				s.logCallSuccess(id, path, "gpt-image-2", "文生图", nil)
			} else {
				s.logCallFailure(id, path, "gpt-image-2", "文生图", err, nil)
			}
			detail := s.logSvc.list("call", "", "", 1)[0]["detail"].(map[string]any)
			timing := detail["image_timing"].(map[string]any)
			if timing["submission_attempts"] != float64(tc.attempts) || intAny(timing["retry_technical"], 0) != tc.attempts-1 || timing["no_tool_retries"] != nil {
				t.Fatalf("wrong retry counters: %v", timing)
			}
			if err != nil && (detail["error_code"] != "upstream_image_technical_error" || detail["upstream_message"] != imageTechnicalMessage || detail["message"] != publicImageFailed) {
				t.Fatalf("wrong log: %v", detail)
			}
			if tc.name == "exhausted" && (detail["image_pool_error"] != imageRetryExhausted || timing["retry_exhausted_technical"] != float64(1) || shouldRetryImageAccount(err)) {
				t.Fatalf("missing stop reason: %v", detail)
			}
			if tc.retries == 0 && timing["technical_retry_disabled"] != float64(1) {
				t.Fatalf("missing disabled switch: %v", timing)
			}
			var successes, failures int
			for _, row := range s.store.LoadAccounts() {
				successes += row.Success
				failures += row.Fail
				if row.Quota != 2-row.Success || row.ImageInflight != 0 || row.Status != AccountActive || row.ConsecutiveFailures != 0 {
					t.Fatalf("incorrect settlement: id=%d remaining=%d inflight=%d", row.ID, row.Quota, row.ImageInflight)
				}
			}
			if successes != len(items) || failures != tc.attempts-len(items) {
				t.Fatalf("success=%d failures=%d", successes, failures)
			}
		})
	}
}

func imageReplySSE(text, meta string, done bool) string {
	stream := fmt.Sprintf("data: {\"conversation_id\":\"turn\",\"message\":{\"author\":{\"role\":\"assistant\"},\"content\":{\"parts\":[%q]}}}\n\n", text) + meta
	if done {
		stream += "data: [DONE]\n\n"
	}
	return stream
}

func TestImageReplyRecoveryRequiresConfirmedOutcome(t *testing.T) {
	const tool = `data: {"type":"server_ste_metadata","metadata":{"tool_invoked":true}}` + "\n\n"
	const snapshot = `{"current_node":"a","mapping":{"u":{"message":{"id":"request","author":{"role":"user"}}},"a":{"parent":"u","message":{"author":{"role":"assistant"},"status":"finished_successfully","channel":"final","recipient":"all","end_turn":true,"metadata":{"is_complete":true,"finish_details":{"type":"stop"}},"content":{"content_type":"text","parts":["` + imageTechnicalMessage + `"]}}}}}`
	const late = `{"messages":[{"author":{"role":"user"},"id":"request"},{"author":{"role":"tool"},"content":{"parts":[{"asset_pointer":"sediment://final"}]}}]}`
	for _, tc := range []struct {
		name, stream, tasks string
		late, retry         bool
	}{
		{"late image after progress", imageReplySSE("我正在为你生成图片，请稍候。", noImageToolEvent, true), `{"tasks":[{"conversation_id":"turn"}]}`, true, false},
		{"task still active", imageReplySSE(imageTechnicalMessage, tool, true), `{"tasks":[{"original_conversation_id":"turn"}]}`, true, false},
		{"partial task list", imageReplySSE(imageTechnicalMessage, tool, true), `{"tasks":[],"has_more":true}`, true, false},
		{"cannot check tasks", imageReplySSE(imageTechnicalMessage, tool, true), `invalid`, true, false},
		{"stable technical failure", imageReplySSE(imageTechnicalMessage, tool, true), `{"tasks":[]}`, false, true},
		{"interrupted stream", imageReplySSE(imageTechnicalMessage, tool, false), `{"tasks":[]}`, false, false},
		{"damaged stream", imageReplySSE(imageTechnicalMessage, "data: {broken\n\n"+noImageToolEvent, true), `{"tasks":[]}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var polls, checks int
				client := &UpstreamClient{client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
					switch r.URL.Path {
					case "/backend-api/conversation/turn":
						polls++
						if tc.late && polls == 4 {
							return upstreamTestResponse(200, late), nil
						}
						return upstreamTestResponse(200, snapshot), nil
					case "/backend-api/tasks":
						checks++
						return upstreamTestResponse(200, tc.tasks), nil
					case "/backend-api/conversation/turn/attachment/final/download":
						return upstreamTestResponse(200, `{"download_url":"https://example.test/output"}`), nil
					case "/output":
						return upstreamTestResponse(200, "recovered"), nil
					default:
						t.Fatalf("unexpected call: %s", r.URL.Path)
						return nil, nil
					}
				})}
				items, err := client.readImageTurn(t.Context(), io.NopCloser(strings.NewReader(tc.stream)), "edit", nil,
					imageGenerationOptions{requestMessageID: "request", PollInterval: 5 * time.Second, Timeout: 25 * time.Second})
				if checks != 3 || shouldRetryImageAccount(err) != tc.retry {
					t.Fatalf("polls=%d checks=%d retry=%t err=%v", polls, checks, shouldRetryImageAccount(err), err)
				}
				if tc.late {
					if err != nil || len(items) != 1 || string(items[0].Bytes) != "recovered" {
						t.Fatalf("lost late result: %v", err)
					}
				} else if imageReplyOf(err) != replyTechnical || errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("unconfirmed result: %v", err)
				}
			})
		})
	}
}
