package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

func TestImageAccountPreflight401MarksAbnormalAndSwitchesAccounts(t *testing.T) {
	for _, tc := range []struct {
		code   string
		status AccountStatus
		reason AccountStatusReason
	}{
		{"token_invalidated", AccountAbnormal, reasonAuth},
		{"invalid_client", AccountAbnormal, reasonOAuthClient},
		{"identity_verification_required", AccountAbnormal, reasonIdentity},
		{"account_deactivated", AccountBanned, reasonDeactivated},
	} {
		t.Run(tc.code, func(t *testing.T) {
			testImagePreflightSwitch(t, http.StatusUnauthorized, `{"error":{"code":"`+tc.code+`"}}`, tc.status, tc.reason)
		})
	}
}

func TestImageAccountPreflightExhaustedSwitchesAccounts(t *testing.T) {
	testImagePreflightSwitch(t, http.StatusOK, `{"default_model_slug":"ignored","limits_progress":[{"feature_name":"image_gen","remaining":0,"reset_after":"2099-01-01T00:00:00Z"}]}`, AccountActive, "")
}

func testImagePreflightSwitch(t *testing.T, status int, body string, wantStatus AccountStatus, wantReason AccountStatusReason) {
	t.Helper()
	store := NewStore(t.TempDir())
	defer store.Close()
	if err := store.SaveAccounts([]Account{
		{AccessToken: "expired", SourceType: "codex", Type: "plus", Quota: 1, QuotaCheckedAt: "2026-01-01T00:00:00Z"},
		{AccessToken: "valid", SourceType: "codex", Type: "plus", Quota: 2},
	}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, cfg: Config{ImageAccountRetries: 2, ImageCandidateLimit: 2, AutoRemoveInvalidAccounts: true, AutoRemoveRateLimitedAccounts: true}}
	var mu sync.Mutex
	var calls []string
	req := timedImageRequest(httptest.NewRequest(http.MethodPost, "/v1/images/edits", nil))
	model := "plus-codex-gpt-image-2"
	items, err := s.withImageAccount(req.Context(), model, "", func(ctx context.Context, a *Account) ([]upstreamImageResult, error, bool) {
		client := &UpstreamClient{token: a.AccessToken, client: upstreamDoerFunc(func(req *fhttp.Request) (*fhttp.Response, error) {
			mu.Lock()
			calls = append(calls, a.AccessToken+" "+req.URL.Path)
			mu.Unlock()
			switch req.URL.Path {
			case "/backend-api/me", "/backend-api/accounts/check/v4-2023-04-27":
				return upstreamTestResponse(http.StatusOK, `{}`), nil
			case "/backend-api/conversation/init":
				if a.AccessToken == "expired" {
					return upstreamTestResponse(status, body), nil
				}
				return upstreamTestResponse(http.StatusOK, `{}`), nil
			case "/backend-api/codex/responses":
				return upstreamTestResponse(http.StatusOK, "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"image_generation_call\",\"result\":\"aW1hZ2U=\"}}\n\ndata: [DONE]\n\n"), nil
			default:
				return nil, errors.New("unexpected upstream request")
			}
		})}
		return s.runImageAttemptWithClient(ctx, client, *a, "test", model, "", "", nil)
	})
	if len(calls) != 7 || calls[6] != "valid /backend-api/codex/responses" || err != nil || len(items) != 1 {
		t.Fatalf("calls=%v items=%d err=%v", calls, len(items), err)
	}
	for i, token := range []string{"expired", "valid"} {
		group := calls[i*3 : i*3+3]
		slices.Sort(group)
		if !slices.Equal(group, []string{token + " /backend-api/accounts/check/v4-2023-04-27", token + " /backend-api/conversation/init", token + " /backend-api/me"}) {
			t.Fatalf("unexpected preflight requests: %v", group)
		}
	}
	rows := store.LoadAccounts()
	if len(rows) != 2 || rows[0].Status != wantStatus || rows[0].StatusReason != wantReason ||
		rows[0].ImageInflight != 0 || rows[1].ImageInflight != 0 || rows[1].Quota != 1 {
		t.Fatalf("expected a retained %s account (%s) and one settled generation", wantStatus, wantReason)
	}
	wantAuthFailures := int64(1)
	if status == http.StatusOK {
		wantAuthFailures = 0
		a := rows[0]
		if a.Quota != 0 || a.ImageQuotaUnknown || a.QuotaConfirmedAt == "" || a.QuotaCheckedAt != a.QuotaConfirmedAt ||
			ptrString(a.RateLimitResetAt) != "2099-01-01T00:00:00Z" || a.DefaultModelSlug != nil ||
			a.Fail != 0 || a.ConsecutiveFailures != 0 || pendingQuotaProbe(a) {
			t.Fatal("a known zero must persist the reset without charging an attempt or triggering another probe")
		}
	}
	detail := map[string]any{}
	imageTimingFrom(req.Context()).write(detail)
	timing := detail["image_timing"].(map[string]int64)
	if _, ok := timing["account_preflight_ms"]; !ok || timing["account_preflight_auth_failures"] != wantAuthFailures || timing["attempts"] != 1 ||
		timing["account_switches"] != 1 || timing["preflight_retries"] != 1 {
		t.Fatalf("unexpected timings: %v", timing)
	}
}

func TestImagePreflightDeadlinesAndBreakdown(t *testing.T) {
	for _, tc := range []struct {
		name, slowPath  string
		parent, elapsed time.Duration
		retry, degraded bool
	}{
		{"optional timeout", accountCheckPath, time.Minute, 3 * time.Second, false, true},
		{"quota timeout", "/backend-api/conversation/init", time.Minute, 10 * time.Second, true, false},
		{"identity timeout", accountMePath, time.Minute, 10 * time.Second, true, false},
		{"caller timeout", accountMePath, 2 * time.Second, 2 * time.Second, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), tc.parent)
				defer cancel()
				m := &imageTimings{started: time.Now(), values: map[string]int64{}}
				ctx = context.WithValue(ctx, imageTimingKey{}, m)
				c := &UpstreamClient{client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
					if r.URL.Path == tc.slowPath {
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
					time.Sleep(time.Second)
					return upstreamTestResponse(200, `{}`), nil
				})}
				err := c.checkImageAccount(ctx)
				if (err == nil) != tc.degraded || shouldRetryImageAccount(err) != tc.retry ||
					(tc.retry && imageGenerationErrorDetails(err).Code != "image_account_preflight_timeout") {
					t.Fatalf("unexpected preflight error: %v", err)
				}
				detail := map[string]any{}
				total := m.write(detail)
				stats := detail["image_timing"].(map[string]int64)
				if stats["account_preflight_ms"] != tc.elapsed.Milliseconds() || total != stats["account_preflight_ms"] ||
					stats["other_ms"] != 0 || stats["overlap_ms"] != 0 || (stats["preflight_check_skipped"] == 1) != tc.degraded ||
					stats["preflight_me_ms"]+stats["preflight_init_ms"]+stats["preflight_check_ms"] != total+2000 {
					t.Fatalf("invalid timing breakdown %v", stats)
				}
			})
		})
	}
}

func TestImagePreflightOptionalCheckRespectsDenials(t *testing.T) {
	for _, status := range []int{401, 403, 429, 502} {
		c := &UpstreamClient{client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
			if r.URL.Path == accountCheckPath {
				return upstreamTestResponse(status, `{}`), nil
			}
			return upstreamTestResponse(200, `{}`), nil
		})}
		if err := c.checkImageAccount(t.Context()); (err == nil) != (status == 502) {
			t.Fatalf("status=%d error=%v", status, err)
		}
	}
}

func TestImageAccountPreflightZeroDoesNotOverwriteNewerQuota(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	if err := store.SaveAccounts([]Account{{AccessToken: "fixture", Quota: 2}}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	observed := store.LoadAccounts()[0]
	client := &UpstreamClient{token: observed.AccessToken, client: upstreamDoerFunc(func(req *fhttp.Request) (*fhttp.Response, error) {
		if req.URL.Path == accountMePath || req.URL.Path == accountCheckPath {
			return upstreamTestResponse(200, `{}`), nil
		}
		if req.URL.Path != "/backend-api/conversation/init" {
			return nil, errors.New("unexpected generation")
		}
		if err := s.applyAccountInfoRefresh(observed, Account{Status: AccountActive, Quota: 2, QuotaCheckedAt: nowISO()}); err != nil {
			return nil, err
		}
		return upstreamTestResponse(200, `{"limits_progress":[{"feature_name":"image_gen","remaining":0}]}`), nil
	})}
	_, err, retry := s.runImageAttemptWithClient(t.Context(), client, observed, "test", "gpt-image-2", "", "", nil)
	current := store.LoadAccounts()[0]
	if !retry || imageGenerationErrorStatus(err) != http.StatusTooManyRequests || current.Quota != 2 || current.Status != AccountActive {
		t.Fatalf("stale preflight changed the newer quota or submitted a generation: status=%s quota=%d retry=%t err=%v", current.Status, current.Quota, retry, err)
	}
}

func TestImageAccountPreflightParallelChecks(t *testing.T) {
	for _, tc := range []struct {
		name, rejectedPath string
	}{
		{"success", ""},
		{"profile refuses", "/backend-api/me"},
		{"account check refuses", "/backend-api/accounts/check/v4-2023-04-27"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			var mu sync.Mutex
			started := map[string]bool{}
			allStarted := make(chan struct{})
			client := &UpstreamClient{token: "fixture", client: upstreamDoerFunc(func(req *fhttp.Request) (*fhttp.Response, error) {
				mu.Lock()
				started[req.URL.Path] = true
				if len(started) == 3 {
					close(allStarted)
				}
				mu.Unlock()
				// No response can complete until all three requests are in flight.
				select {
				case <-allStarted:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				if tc.rejectedPath == "" {
					return upstreamTestResponse(200, `{}`), nil
				}
				if req.URL.Path == tc.rejectedPath {
					return upstreamTestResponse(401, `{"error":{"code":"invalid_client"}}`), nil
				}
				<-req.Context().Done()
				return nil, req.Context().Err()
			})}
			err := client.checkImageAccount(ctx)
			if ctx.Err() != nil || len(started) != 3 {
				t.Fatalf("expected concurrent probes and early cancellation, calls=%v err=%v", started, err)
			}
			if tc.rejectedPath == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if accountErrorReason(err) != reasonOAuthClient || !shouldRetryImageAccount(err) {
				t.Fatalf("lost rejection when canceling other checks: %v", err)
			}
		})
	}
}

func TestImageRefusalReturnsBadRequestWithGenericMessage(t *testing.T) {
	const message = "非常抱歉，生成的图片可能违反了关于裸露、色情或情色内容的防护限制。如果你认为此判断有误，请重试或修改提示语。"
	client := &UpstreamClient{}
	_, _, err := client.imageIDsAfterSSE(context.Background(), "", message, &upstreamConversationState{Blocked: true}, nil, nil, imageGenerationOptions{})
	if err == nil {
		t.Fatal("blocked image response must return an error")
	}
	response := httptest.NewRecorder()
	writeImageGenerationError(response, err)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status=%d, want 400", response.Code)
	}
	apiError := decodeImageErrorBody(t, response, "未能生成图片，请调整提示词或参考图后重试")
	if len(apiError) != 4 ||
		apiError["type"] != "invalid_request_error" || apiError["code"] != "content_policy_violation" || apiError["param"] != nil {
		t.Fatalf("error response lost its message or classification: %s", response.Body.String())
	}
}

func TestImageQueueDeadlineResponseAndLog(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	if err := store.SaveAccounts([]Account{{AccessToken: "test", Quota: 2}}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, cfg: Config{ImageAccountConcurrency: 1}, logSvc: &logService{store: store}}
	held, err := s.waitImageAccount(t.Context(), "gpt-image-2", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.releaseImageAccount(held)
	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, "POST", "/v1/images/edits", nil)
	rec := httptest.NewRecorder()
	s.imageResult(rec, req, &Identity{Role: "admin"}, "test", "gpt-image-2", "", "", "", "", 1, true, nil)
	var body struct {
		Message string
		Error   v1ErrorDetail
	}
	if json.Unmarshal(rec.Body.Bytes(), &body) != nil || rec.Code != http.StatusBadGateway ||
		body.Error.Code != "image_account_queue_timeout" || body.Message != body.Error.Message ||
		body.Message != "网关超时，请稍后重试" || strings.Contains(rec.Body.String(), "context deadline exceeded") {
		t.Fatalf("queue response = %d %s", rec.Code, rec.Body.String())
	}
	rows := s.logSvc.list("call", "", "", 10)
	if len(rows) != 1 {
		t.Fatalf("expected one call, got %d", len(rows))
	}
	d := rows[0]["detail"].(map[string]any)
	timing := d["image_timing"].(map[string]any)
	if timing["account_queue_ms"] == nil || timing["proxy_queue_ms"] != nil || d["message"] != body.Message || !strings.Contains(fmt.Sprint(d["error"]), "等待可用生图账号超时") || d["error_code"] != body.Error.Code || d["image_timing"].(map[string]any)["attempts"] != nil {
		t.Fatalf("queue log = %v", d)
	}
}

func TestImageDeadlineDistinguishesQueueFromUpstream(t *testing.T) {
	err := imageQueueDeadline(&proxyConnectionError{cause: context.DeadlineExceeded}, "image_proxy_queue_timeout", "等待可用生图代理出口", time.Now().Add(-180*time.Second))
	d := imageGenerationErrorDetails(err)
	if !errors.Is(err, context.DeadlineExceeded) || !isProxyConnectionFailure(err) ||
		d.Code != "image_proxy_queue_timeout" || d.Message != "网关超时，请稍后重试" || !strings.Contains(err.Error(), "代理出口超时（已等待 180 秒）") {
		t.Fatalf("proxy timeout = %+v", d)
	}
	if err := imageQueueDeadline(context.Canceled, "image_proxy_queue_timeout", "等待可用生图代理出口", time.Now()); err != context.Canceled {
		t.Fatalf("canceled request reported as timeout: %v", err)
	}
	wrapped := fmt.Errorf("upload https://private.example: %w", context.DeadlineExceeded)
	err = imageDeadline(imageDeadline(wrapped, "image_upload_timeout", "上传参考图"), "image_generation_timeout", "等待上游生图结果")
	d = imageGenerationErrorDetails(err)
	if d.Code != "image_upload_timeout" || d.Message != "网关超时，请稍后重试" || err.Error() != "上传参考图超时，请稍后重试" || shouldRetryImageAccount(err) {
		t.Fatalf("upload timeout = %+v", d)
	}
}

func TestImageGenerationFailureStatusDistinguishesRefusalFromUpstreamErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{name: "wrapped refusal", err: fmt.Errorf("generate image: %w", imageBlockedReply("I cannot generate that image")), want: http.StatusBadRequest},
		{name: "connection closed", err: io.EOF, want: http.StatusBadGateway},
		{name: "upstream unavailable", err: &upstreamStatusError{StatusCode: http.StatusServiceUnavailable}, want: http.StatusBadGateway},
		{name: "upstream credential failure", err: &upstreamStatusError{StatusCode: http.StatusUnauthorized}, want: http.StatusBadGateway},
		{name: "request deadline", err: context.DeadlineExceeded, want: http.StatusGatewayTimeout},
		{name: "wrapped request deadline", err: fmt.Errorf("generate image: %w", context.DeadlineExceeded), want: http.StatusGatewayTimeout},
		{name: "network timeout", err: &net.DNSError{IsTimeout: true}, want: http.StatusGatewayTimeout},
		{name: "upstream gateway timeout", err: &upstreamStatusError{StatusCode: http.StatusGatewayTimeout}, want: http.StatusGatewayTimeout},
		{name: "request cancellation", err: context.Canceled, want: http.StatusBadGateway},
		{name: "missing image", err: errNoImageGenerated, want: http.StatusBadGateway},
		{name: "quota reply", err: imageTextReplyFailure("You've hit the free plan limit for image generation"), want: http.StatusTooManyRequests},
		{name: "Chinese quota reply", err: imageTextReplyFailure("你的套餐目前额度不足，暂时无法创建图像，不过明天 14:11 后会有更多额度可用。想试试其他内容吗？"), want: http.StatusTooManyRequests},
		{name: "empty account pool", err: &imagePoolError{code: imageAccountUnavailable, cause: errNoImageAccount}, want: http.StatusServiceUnavailable},
		{name: "prepare bad request", err: &upstreamStatusError{Path: "/backend-api/f/conversation/prepare", StatusCode: http.StatusBadRequest}, want: http.StatusUnprocessableEntity},
		{name: "prepare rejected", err: &upstreamStatusError{Path: "/backend-api/f/conversation/prepare", StatusCode: http.StatusUnprocessableEntity}, want: http.StatusUnprocessableEntity},
		{name: "conversation rejected", err: &upstreamStatusError{Path: "/backend-api/f/conversation", StatusCode: http.StatusUnprocessableEntity}, want: http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if status := imageGenerationErrorStatus(tc.err); status != tc.want {
				t.Fatalf("status=%d, want %d", status, tc.want)
			}
		})
	}
}

func decodeImageErrorBody(t *testing.T, response *httptest.ResponseRecorder, wantMessage string) map[string]any {
	t.Helper()
	var body map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var message string
	if err := json.Unmarshal(body["message"], &message); err != nil || message == "" || message != wantMessage {
		t.Fatalf("missing or incorrect top-level message: %s", response.Body.String())
	}
	var detail map[string]any
	if len(body) != 2 || json.Unmarshal(body["error"], &detail) != nil || detail["message"] != message {
		t.Fatalf("unexpected response: %s", response.Body.String())
	}
	return detail
}

func TestUpstreamErrorUsesReadableMessage(t *testing.T) {
	for _, tc := range []struct {
		name        string
		write       func(http.ResponseWriter)
		wantStatus  int
		wantMessage string
		imageError  bool
	}{
		{
			name: "image generation",
			write: func(w http.ResponseWriter) {
				writeImageGenerationError(w, errors.New("upstream connection closed"))
			},
			wantStatus:  http.StatusBadGateway,
			wantMessage: "图片生成失败，请稍后重试",
			imageError:  true,
		},
		{
			name: "compatible API",
			write: func(w http.ResponseWriter) {
				textErrorDetails(errors.New("upstream connection closed")).write(w)
			},
			wantStatus:  http.StatusBadGateway,
			wantMessage: "请求失败，请稍后重试",
		},
		{
			name: "image generation timeout",
			write: func(w http.ResponseWriter) {
				writeImageGenerationError(w, context.DeadlineExceeded)
			},
			wantStatus:  http.StatusGatewayTimeout,
			wantMessage: "网关超时，请稍后重试",
			imageError:  true,
		},
		{
			name: "compatible API timeout",
			write: func(w http.ResponseWriter) {
				textErrorDetails(context.DeadlineExceeded).write(w)
			},
			wantStatus:  http.StatusGatewayTimeout,
			wantMessage: "请求超时，请稍后重试",
		},
		{
			name: "wrapped timeout",
			write: func(w http.ResponseWriter) {
				writeImageGenerationError(w, fmt.Errorf("请求上游失败: %w", context.DeadlineExceeded))
			},
			wantStatus:  http.StatusGatewayTimeout,
			wantMessage: "网关超时，请稍后重试",
			imageError:  true,
		},
		{
			name: "upstream gateway timeout",
			write: func(w http.ResponseWriter) {
				writeImageGenerationError(w, &upstreamStatusError{StatusCode: http.StatusGatewayTimeout})
			},
			wantStatus:  http.StatusGatewayTimeout,
			wantMessage: "网关超时，请稍后重试",
			imageError:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			tc.write(response)
			if response.Code != tc.wantStatus {
				t.Fatalf("status=%d, want %d", response.Code, tc.wantStatus)
			}
			detail := decodeImageErrorBody(t, response, tc.wantMessage)
			wantFields := 4
			if tc.imageError {
				if detail["code"] != "upstream_error" || detail["type"] != "server_error" || detail["param"] != nil {
					t.Fatalf("upstream image error classification = %s", response.Body.String())
				}
			}
			if len(detail) != wantFields || detail["message"] != tc.wantMessage {
				t.Fatalf("upstream error response = %s", response.Body.String())
			}
		})
	}
}

func TestImageGenerationErrorCodesAndMessageRedaction(t *testing.T) {
	for _, tc := range []struct {
		name        string
		err         error
		wantStatus  int
		wantType    string
		wantCode    string
		wantMessage string
	}{
		{
			name:        "wrapped prepare rejection",
			err:         fmt.Errorf("prepare image: %w", &upstreamStatusError{Method: "POST", Path: "/backend-api/f/conversation/prepare", StatusCode: http.StatusUnprocessableEntity, Body: `{"detail":"private upstream body"}`}),
			wantStatus:  http.StatusUnprocessableEntity,
			wantType:    "invalid_request_error",
			wantCode:    "upstream_prepare_rejected",
			wantMessage: "无法处理当前请求，请减少参考图数量或稍后重试",
		},
		{
			name:        "empty account pool",
			err:         &imagePoolError{code: imageAccountUnavailable, cause: errNoImageAccount},
			wantStatus:  http.StatusServiceUnavailable,
			wantType:    "server_error",
			wantCode:    "service_unavailable",
			wantMessage: "服务暂时不可用，请稍后重试",
		},
		{
			name:        "preflight quota rejection hides upstream quota",
			err:         &imagePreflightError{reason: reasonQuota},
			wantStatus:  http.StatusTooManyRequests,
			wantType:    "insufficient_quota",
			wantCode:    "insufficient_quota",
			wantMessage: publicImageQuota,
		},
		{
			name:        "preflight authorization failure hides pool decision",
			err:         &imagePreflightError{reason: reasonAuth, cause: errors.New("private authorization detail")},
			wantStatus:  http.StatusBadGateway,
			wantType:    "server_error",
			wantCode:    "upstream_error",
			wantMessage: "图片生成失败，请稍后重试",
		},
		{
			name:        "preflight rate limit is public 429",
			err:         &imagePreflightError{reason: reasonRate, cause: errors.New("private rate detail")},
			wantStatus:  http.StatusTooManyRequests,
			wantType:    "rate_limit_error",
			wantCode:    "rate_limit_exceeded",
			wantMessage: "生图请求过于频繁，请稍后重试",
		},
		{
			name:        "account quota exhausted after retries",
			err:         imageTextReplyFailure("你的套餐目前额度不足，暂时无法创建图像，明天会有更多额度可用。"),
			wantStatus:  http.StatusTooManyRequests,
			wantType:    "insufficient_quota",
			wantCode:    "insufficient_quota",
			wantMessage: publicImageQuota,
		},
		{
			name:        "policy rejection",
			err:         imageTextReplyFailure("Please change the prompt to comply with the content policy."),
			wantStatus:  http.StatusBadRequest,
			wantType:    "invalid_request_error",
			wantCode:    "content_policy_violation",
			wantMessage: "未能生成图片，请调整提示词或参考图后重试",
		},
		{
			name:        "text reply with upstream details",
			err:         imageTextReplyFailure("Request failed at https://chatgpt.com/backend-api/f/conversation"),
			wantStatus:  http.StatusBadGateway,
			wantType:    "server_error",
			wantCode:    "upstream_image_task_error",
			wantMessage: publicImageFailed,
		},
		{
			name:        "upstream policy rejection hides response body",
			err:         &upstreamStatusError{Method: "POST", Path: "/backend-api/f/conversation", StatusCode: http.StatusBadRequest, Body: `{"error":{"code":"content_policy_violation","internal":"private upstream body"}}`},
			wantStatus:  http.StatusBadRequest,
			wantType:    "invalid_request_error",
			wantCode:    "content_policy_violation",
			wantMessage: "未能生成图片，请调整提示词或参考图后重试",
		},
		{
			name:        "other upstream rejection",
			err:         &upstreamStatusError{Method: "POST", Path: "/backend-api/f/conversation", StatusCode: http.StatusUnprocessableEntity, Body: "private upstream body"},
			wantStatus:  http.StatusBadGateway,
			wantType:    "server_error",
			wantCode:    "upstream_error",
			wantMessage: "图片生成失败，请稍后重试",
		},
		{
			name:        "upstream 5xx keeps sanitized message",
			err:         &upstreamStatusError{StatusCode: http.StatusInternalServerError, Body: `{"error":{"message":"upstream overloaded; token=private-secret; endpoint=https://proxy.example/path"}}`},
			wantStatus:  http.StatusBadGateway,
			wantType:    "server_error",
			wantCode:    "upstream_error",
			wantMessage: "upstream overloaded; token=[凭据已隐藏]; endpoint=[地址已隐藏]",
		},
		{
			name:        "upstream 504 keeps sanitized message",
			err:         &upstreamStatusError{StatusCode: http.StatusGatewayTimeout, Body: `{"error":{"message":"gateway timed out; password=private-secret"}}`},
			wantStatus:  http.StatusGatewayTimeout,
			wantType:    "server_error",
			wantCode:    "upstream_error",
			wantMessage: "gateway timed out; password=[凭据已隐藏]",
		},
		{
			name:        "legacy upstream error",
			err:         errors.New("POST https://chatgpt.com/backend-api/f/conversation failed: status=500 body=private upstream body"),
			wantStatus:  http.StatusBadGateway,
			wantType:    "server_error",
			wantCode:    "upstream_error",
			wantMessage: "图片生成失败，请稍后重试",
		},
		{
			name:        "deadline uses readable message",
			err:         fmt.Errorf("image result: %w", context.DeadlineExceeded),
			wantStatus:  http.StatusGatewayTimeout,
			wantType:    "server_error",
			wantCode:    "upstream_error",
			wantMessage: "网关超时，请稍后重试",
		},
		{
			name:        "serialized deadline uses readable message",
			err:         errors.New("image result: context deadline exceeded"),
			wantStatus:  http.StatusGatewayTimeout,
			wantType:    "server_error",
			wantCode:    "upstream_error",
			wantMessage: "网关超时，请稍后重试",
		},
		{
			name:        "network timeout uses readable message",
			err:         &net.DNSError{Name: "upstream.example", Err: "i/o timeout", IsTimeout: true},
			wantStatus:  http.StatusGatewayTimeout,
			wantType:    "server_error",
			wantCode:    "upstream_error",
			wantMessage: "网关超时，请稍后重试",
		},
		{
			name:        "SSE timeout uses readable message",
			err:         errors.New("image generation SSE timed out (120s)"),
			wantStatus:  http.StatusGatewayTimeout,
			wantType:    "server_error",
			wantCode:    "upstream_error",
			wantMessage: "网关超时，请稍后重试",
		},
		{
			name:        "text mentioning a deadline remains a text reply",
			err:         imageTextReplyFailure("Please draw a sign that says context deadline exceeded."),
			wantStatus:  http.StatusBadGateway,
			wantType:    "server_error",
			wantCode:    "upstream_image_task_error",
			wantMessage: publicImageFailed,
		},
		{
			name:        "connection closed hides transport error",
			err:         io.EOF,
			wantStatus:  http.StatusBadGateway,
			wantType:    "server_error",
			wantCode:    "upstream_error",
			wantMessage: "图片生成失败，请稍后重试",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			writeImageGenerationError(response, tc.err)
			detail := decodeImageErrorBody(t, response, tc.wantMessage)
			if response.Code != tc.wantStatus || len(detail) != 4 ||
				detail["type"] != tc.wantType || detail["code"] != tc.wantCode ||
				detail["message"] != tc.wantMessage || detail["param"] != nil {
				t.Fatalf("image error response = %d %s", response.Code, response.Body.String())
			}
			if strings.Contains(response.Body.String(), "private upstream body") {
				t.Fatalf("image error exposed upstream response: %s", response.Body.String())
			}

			stream := httptest.NewRecorder()
			succeeded, streamErr := streamImageSlots(stream, context.Background(), "gpt-image-2", 1, 1, 1,
				func(context.Context) ([]upstreamImageResult, error) { return nil, tc.err },
				func(upstreamImageResult) (map[string]any, error) {
					t.Fatal("failed generation must not save an image")
					return nil, nil
				})
			var event struct {
				Message string         `json:"message"`
				Error   map[string]any `json:"error"`
			}
			if err := json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(stream.Body.String(), "data: "))), &event); err != nil {
				t.Fatal(err)
			}
			if succeeded != 0 || !errors.Is(streamErr, tc.err) || event.Message != tc.wantMessage ||
				event.Error["message"] != tc.wantMessage || event.Error["code"] != tc.wantCode ||
				event.Error["type"] != tc.wantType || len(event.Error) != 4 || event.Error["param"] != nil {
				t.Fatalf("image stream error = %s, err=%v", stream.Body.String(), streamErr)
			}
		})
	}
}

func TestImagePrepareRejectionDoesNotPenalizeOrRetry(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "data"))
	defer store.Close()
	if err := store.SaveAccounts([]Account{{AccessToken: "token", Status: "active", Quota: 3}}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		client := &UpstreamClient{client: upstreamDoerFunc(func(req *fhttp.Request) (*fhttp.Response, error) {
			if req.URL.Path != "/backend-api/f/conversation/prepare" {
				t.Fatalf("unexpected request: %s", req.URL.Path)
			}
			return upstreamTestResponse(status, `{"detail":"Invalid conversation body"}`), nil
		})}
		_, err := client.prepareImage(context.Background(), "gpt-image-2", chatRequirements{})
		if err == nil || shouldRetryImageAccount(err) {
			t.Fatalf("prepare HTTP %d must not retry another account: %v", status, err)
		}
		s.markAccountFailureFor(s.store.LoadAccounts()[0], err, true, "")
		response := httptest.NewRecorder()
		writeImageGenerationError(response, err)
		if response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), `"code":"upstream_prepare_rejected"`) {
			t.Fatalf("prepare error response = %d %s", response.Code, response.Body.String())
		}
	}
	account := store.LoadAccounts()[0]
	if account.Fail != 0 || account.Status != "active" || account.Quota != 3 {
		t.Fatalf("prepare rejection changed account health: %+v", account)
	}
}

func TestImageChatReplyReturnsGenericFailure(t *testing.T) {
	for _, message := range []string{
		"抱歉，目前这个聊天中无法直接生成或修改图片。",
		"Hi! How can I help you today?",
	} {
		t.Run(message, func(t *testing.T) {
			client := &UpstreamClient{}
			_, _, err := client.imageIDsAfterSSE(context.Background(), "", message, &upstreamConversationState{ToolInvoked: false, TurnUseCase: "text"}, nil, nil, imageGenerationOptions{})
			if !isImageTextReplyFailure(err) || err.Error() != publicImageFailed || shouldRetryImageAccount(err) {
				t.Fatalf("unexpected image chat failure: %v", err)
			}
			response := httptest.NewRecorder()
			writeImageGenerationError(response, err)
			detail := decodeImageErrorBody(t, response, "图片生成失败，请稍后重试")
			if response.Code != http.StatusBadGateway || len(detail) != 4 || detail["code"] != "upstream_image_task_error" || detail["type"] != "server_error" || detail["param"] != nil {
				t.Fatalf("image error response = %d %s", response.Code, response.Body.String())
			}
			if strings.Contains(response.Body.String(), message) {
				t.Fatalf("image error exposed upstream dialogue: %s", response.Body.String())
			}
			stream := httptest.NewRecorder()
			succeeded, streamErr := streamImageSlots(stream, context.Background(), "gpt-image-2", 1, 1, 1,
				func(context.Context) ([]upstreamImageResult, error) { return nil, err },
				func(upstreamImageResult) (map[string]any, error) {
					t.Fatal("failed image must not be saved")
					return nil, nil
				})
			if succeeded != 0 || !errors.Is(streamErr, err) || strings.Contains(stream.Body.String(), message) ||
				!strings.Contains(stream.Body.String(), `"message":"图片生成失败，请稍后重试"`) ||
				!strings.Contains(stream.Body.String(), `"code":"upstream_image_task_error"`) {
				t.Fatalf("image stream error = %s, err=%v", stream.Body.String(), streamErr)
			}
		})
	}
}

func TestSignedImageDownloadFailureDoesNotInvalidateAccount(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "data"))
	defer store.Close()
	if err := store.SaveAccounts([]Account{{AccessToken: "token", Status: "active", Quota: 3}}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	downloadErr := &imageDownloadStatusError{StatusCode: http.StatusUnauthorized, Body: "expired signed URL"}
	signedErr := imageDownloadFailure("https://asset.example.com/image.png?signature=secret", downloadErr)
	if !isImageDeliveryFailure(signedErr) || shouldRetryImageAccount(signedErr) {
		t.Fatalf("signed URL failure must not cause a second generation: %v", signedErr)
	}
	s.markAccountFailureFor(s.store.LoadAccounts()[0], signedErr, true, "")
	account := store.LoadAccounts()[0]
	if account.Fail != 0 || account.Status != "active" || account.Quota != 3 {
		t.Fatalf("signed URL failure changed account health: %+v", account)
	}
	if strings.Contains(signedErr.Error(), "secret") {
		t.Fatal("signed URL appeared in public error")
	}

	accountErr := imageDownloadFailure("https://chatgpt.com/backend-api/files/id/download", &upstreamStatusError{StatusCode: http.StatusUnauthorized})
	if isImageDeliveryFailure(accountErr) {
		t.Fatal("same-origin authorization failure classified as asset delivery failure")
	}
	s.markAccountFailureFor(s.store.LoadAccounts()[0], accountErr, true, "")
	account = store.LoadAccounts()[0]
	if account.Fail != 1 || account.Status != "abnormal" || account.Quota != 0 {
		t.Fatalf("same-origin 401 did not invalidate account: %+v", account)
	}
}

func TestCanceledImageRequestDoesNotPenalizeOrRetry(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "data"))
	defer store.Close()
	if err := store.SaveAccounts([]Account{{AccessToken: "token", Status: "active", Quota: 3}}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	for _, err := range []error{context.Canceled, context.DeadlineExceeded, imageDownloadFailure("https://asset.example.com/image.png", context.Canceled)} {
		s.markAccountFailureFor(s.store.LoadAccounts()[0], err, true, "")
		if shouldRetryImageAccount(err) {
			t.Fatalf("canceled request retried: %v", err)
		}
	}
	account := store.LoadAccounts()[0]
	if account.Fail != 0 || account.Status != "active" || account.Quota != 3 {
		t.Fatalf("canceled request changed account health: %+v", account)
	}
}

func TestNoImageGeneratedStopsWithoutAccountPenalty(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "data"))
	defer store.Close()
	if err := store.SaveAccounts([]Account{{AccessToken: "token", Status: "active", Quota: 3}}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	if shouldRetryImageAccount(errNoImageGenerated) {
		t.Fatal("empty image result does not prove that submission failed")
	}
	s.markAccountFailureFor(s.store.LoadAccounts()[0], errNoImageGenerated, true, "")
	account := store.LoadAccounts()[0]
	if account.Fail != 0 || account.Status != "active" || account.Quota != 3 {
		t.Fatalf("empty result changed account health: %+v", account)
	}
}

func TestImageReplyStatisticsDistinguishTextAndRefusalFromQuota(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "data"))
	defer store.Close()
	if err := store.SaveAccounts([]Account{{AccessToken: "token", Status: "active", Quota: 3}}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	client := &UpstreamClient{}
	_, _, textErr := client.imageIDsAfterSSE(context.Background(), "", "I can help with a different image prompt", &upstreamConversationState{Blocked: true}, nil, nil, imageGenerationOptions{})
	if !isImageTextReplyFailure(textErr) || shouldRetryImageAccount(textErr) {
		t.Fatalf("text reply classification = %v", textErr)
	}
	s.markAccountFailureFor(s.store.LoadAccounts()[0], textErr, true, "")
	account := store.LoadAccounts()[0]
	if account.Fail != 0 || account.Status != "active" {
		t.Fatalf("text reply changed account health: %+v", account)
	}
	s.markAccountFailureFor(account, imageTextReplyFailure("我目前无法在此聊天中直接生成或编辑图片。"), true, "")
	account = store.LoadAccounts()[0]
	if account.Fail != 1 || account.WindowFail != 1 || account.ConsecutiveFailures != 0 ||
		account.Status != AccountActive || account.Quota != 3 || account.LastError != "仅返回文本" {
		t.Fatalf("incorrect text-only accounting: %+v", account)
	}
	quotaErr := imageTextReplyFailure("You've hit the free plan limit for image generation")
	if isImageTextReplyFailure(quotaErr) || !isRateLimitErrorText(quotaErr) || !shouldRetryImageAccount(quotaErr) {
		t.Fatalf("quota reply classification = %v", quotaErr)
	}
	s.markAccountFailureFor(s.store.LoadAccounts()[0], quotaErr, true, "")
	account = store.LoadAccounts()[0]
	if account.Fail != 2 || account.Status != "limited" {
		t.Fatalf("quota reply did not limit account: %+v", account)
	}
}

func TestImageQuotaReplyLimitsAccountAndSelectsAnother(t *testing.T) {
	for _, message := range []string{
		"你的套餐目前额度不足，暂时无法创建图像，不过 明天 14:11 后 会有更多额度可用。想试试其他内容吗？",
		"目前图片生成额度已用完，请稍后再试。",
		"你的方案目前額度不足，暫時無法建立圖像，明天會有更多額度可用。",
		"你已达到 Free 套餐的图片生成请求上限。",
		"You've hit the free plan limit for image generation",
		"You have reached your usage limit for images.",
	} {
		t.Run(message, func(t *testing.T) {
			store := NewStore(filepath.Join(t.TempDir(), "data"))
			defer store.Close()
			if err := store.SaveAccounts([]Account{
				{AccessToken: "limited", Status: "active", Quota: 3},
				{AccessToken: "available", Status: "active", Quota: 3},
			}); err != nil {
				t.Fatal(err)
			}
			s := &Server{store: store}
			s.accountPool = newAccountPool(&s.cfg)
			client := &UpstreamClient{client: upstreamDoerFunc(func(req *fhttp.Request) (*fhttp.Response, error) {
				t.Errorf("quota reply unexpectedly polled upstream: %s", req.URL.Path)
				return upstreamTestResponse(http.StatusBadRequest, "unexpected poll"), nil
			})}
			state := &upstreamConversationState{ToolInvoked: true, TurnUseCase: "image gen"}
			_, _, err := client.imageIDsAfterSSE(context.Background(), "conversation", message, state, nil, nil, imageGenerationOptions{Timeout: time.Second})
			if err == nil || isImageTextReplyFailure(err) || !isRateLimitErrorText(err) || !shouldRetryImageAccount(err) {
				t.Fatalf("quota reply must limit the account and allow retry: %v", err)
			}
			if imageGenerationErrorStatus(err) != http.StatusTooManyRequests {
				t.Fatalf("exhausted image quota must return 429: %v", err)
			}
			s.markAccountFailureFor(s.store.LoadAccounts()[0], err, true, "")
			accounts := store.LoadAccounts()
			if accounts[0].Status != "limited" || accounts[0].Fail != 1 || ptrString(accounts[0].RateLimitResetAt) == "" {
				t.Fatalf("quota reply did not limit account: %+v", accounts[0])
			}
			if accounts[1].Status != "active" || accounts[1].Fail != 0 || accounts[1].Quota != 3 {
				t.Fatalf("quota reply changed another account: %+v", accounts[1])
			}
			account, err := s.pickAccountExcluding("gpt-image-2", "", nil)
			if err != nil || account.AccessToken != "available" {
				t.Fatalf("next account=%q err=%v, want available", account.AccessToken, err)
			}
			_ = s.store.releaseImageAccount(account)
		})
	}
}

func TestImageDownloadTransportErrorRedactsSignedURL(t *testing.T) {
	const signedURL = "https://asset.example.com/image.png?signature=secret-value"
	client := &UpstreamClient{client: upstreamDoerFunc(func(*fhttp.Request) (*fhttp.Response, error) {
		return nil, &url.Error{Op: "Get", URL: signedURL, Err: errors.New("connection reset")}
	})}
	_, err := client.downloadOnce(context.Background(), signedURL)
	if err == nil || strings.Contains(err.Error(), "secret-value") || !strings.Contains(err.Error(), "connection error") {
		t.Fatalf("transport error = %v", err)
	}
}
