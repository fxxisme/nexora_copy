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
	"strings"
	"testing"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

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
	var body map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var apiError map[string]any
	if err := json.Unmarshal(body["error"], &apiError); err != nil {
		t.Fatal(err)
	}
	if len(body) != 1 || len(apiError) != 4 || apiError["message"] != "非常抱歉，生成的图片可能违反了关于与第三方内容相似性的防护限制。如果你认为此判断有误，请重试或修改提示语。" ||
		apiError["type"] != "invalid_request_error" || apiError["code"] != "content_policy_violation" || apiError["param"] != nil {
		t.Fatalf("error response lost its message or classification: %s", response.Body.String())
	}
}

func TestImageGenerationFailureStatusDistinguishesRefusalFromUpstreamErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{name: "wrapped refusal", err: fmt.Errorf("generate image: %w", imageTextReplyFailure("I cannot generate that image")), want: http.StatusBadRequest},
		{name: "connection closed", err: io.EOF, want: http.StatusBadGateway},
		{name: "upstream unavailable", err: &upstreamStatusError{StatusCode: http.StatusServiceUnavailable}, want: http.StatusBadGateway},
		{name: "upstream credential failure", err: &upstreamStatusError{StatusCode: http.StatusUnauthorized}, want: http.StatusBadGateway},
		{name: "request deadline", err: context.DeadlineExceeded, want: http.StatusBadGateway},
		{name: "wrapped request deadline", err: fmt.Errorf("generate image: %w", context.DeadlineExceeded), want: http.StatusBadGateway},
		{name: "network timeout", err: &net.DNSError{IsTimeout: true}, want: http.StatusBadGateway},
		{name: "upstream gateway timeout", err: &upstreamStatusError{StatusCode: http.StatusGatewayTimeout}, want: http.StatusBadGateway},
		{name: "request cancellation", err: context.Canceled, want: http.StatusBadGateway},
		{name: "missing image", err: errNoImageGenerated, want: http.StatusBadGateway},
		{name: "quota reply", err: imageTextReplyFailure("You've hit the free plan limit for image generation"), want: http.StatusTooManyRequests},
		{name: "Chinese quota reply", err: imageTextReplyFailure("你的套餐目前额度不足，暂时无法创建图像，不过明天 14:11 后会有更多额度可用。想试试其他内容吗？"), want: http.StatusTooManyRequests},
		{name: "empty account pool", err: errors.New("no available image quota"), want: http.StatusTooManyRequests},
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
			wantMessage: "upstream connection closed",
			imageError:  true,
		},
		{
			name: "compatible API",
			write: func(w http.ResponseWriter) {
				writeOpenAIError(w, http.StatusBadGateway, "upstream connection closed")
			},
			wantStatus:  http.StatusBadGateway,
			wantMessage: "upstream connection closed",
		},
		{
			name: "image generation timeout",
			write: func(w http.ResponseWriter) {
				writeImageGenerationError(w, context.DeadlineExceeded)
			},
			wantStatus:  http.StatusBadGateway,
			wantMessage: "上游图像结果获取超时，请稍后重试",
			imageError:  true,
		},
		{
			name: "compatible API timeout",
			write: func(w http.ResponseWriter) {
				writeOpenAIError(w, http.StatusBadGateway, context.DeadlineExceeded.Error())
			},
			wantStatus:  http.StatusGatewayTimeout,
			wantMessage: "请求超时，请稍后重试",
		},
		{
			name: "wrapped timeout",
			write: func(w http.ResponseWriter) {
				writeImageGenerationError(w, fmt.Errorf("请求上游失败: %w", context.DeadlineExceeded))
			},
			wantStatus:  http.StatusBadGateway,
			wantMessage: "上游图像结果获取超时，请稍后重试",
			imageError:  true,
		},
		{
			name: "upstream gateway timeout",
			write: func(w http.ResponseWriter) {
				writeImageGenerationError(w, &upstreamStatusError{StatusCode: http.StatusGatewayTimeout})
			},
			wantStatus:  http.StatusBadGateway,
			wantMessage: "上游图像结果获取超时，请稍后重试",
			imageError:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			tc.write(response)
			if response.Code != tc.wantStatus {
				t.Fatalf("status=%d, want %d", response.Code, tc.wantStatus)
			}
			var body map[string]map[string]any
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			wantFields := 1
			if tc.imageError {
				wantFields = 4
				if body["error"]["code"] != "upstream_error" || body["error"]["type"] != "server_error" || body["error"]["param"] != nil {
					t.Fatalf("upstream image error classification = %s", response.Body.String())
				}
			}
			if len(body) != 1 || len(body["error"]) != wantFields || body["error"]["message"] != tc.wantMessage {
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
			wantMessage: "The upstream rejected the conversation preparation request. Try again with fewer reference images, or retry later.",
		},
		{
			name:        "empty account pool",
			err:         errors.New("no available image quota"),
			wantStatus:  http.StatusTooManyRequests,
			wantType:    "insufficient_quota",
			wantCode:    "insufficient_quota",
			wantMessage: "no available image quota",
		},
		{
			name:        "account quota exhausted after retries",
			err:         imageTextReplyFailure("你的套餐目前额度不足，暂时无法创建图像，明天会有更多额度可用。"),
			wantStatus:  http.StatusTooManyRequests,
			wantType:    "insufficient_quota",
			wantCode:    "insufficient_quota",
			wantMessage: "no available image quota",
		},
		{
			name:        "policy rejection",
			err:         imageTextReplyFailure("Please change the prompt to comply with the content policy."),
			wantStatus:  http.StatusBadRequest,
			wantType:    "invalid_request_error",
			wantCode:    "content_policy_violation",
			wantMessage: "非常抱歉，生成的图片可能违反了关于与第三方内容相似性的防护限制。如果你认为此判断有误，请重试或修改提示语。",
		},
		{
			name:        "text reply with upstream details",
			err:         imageTextReplyFailure("Request failed at https://chatgpt.com/backend-api/f/conversation"),
			wantStatus:  http.StatusBadRequest,
			wantType:    "invalid_request_error",
			wantCode:    "content_policy_violation",
			wantMessage: "非常抱歉，生成的图片可能违反了关于与第三方内容相似性的防护限制。如果你认为此判断有误，请重试或修改提示语。",
		},
		{
			name:        "upstream policy rejection hides response body",
			err:         &upstreamStatusError{Method: "POST", Path: "/backend-api/f/conversation", StatusCode: http.StatusBadRequest, Body: `{"error":{"code":"content_policy_violation","internal":"private upstream body"}}`},
			wantStatus:  http.StatusBadRequest,
			wantType:    "invalid_request_error",
			wantCode:    "content_policy_violation",
			wantMessage: "The image generation request failed. Please try again later.",
		},
		{
			name:        "other upstream rejection",
			err:         &upstreamStatusError{Method: "POST", Path: "/backend-api/f/conversation", StatusCode: http.StatusUnprocessableEntity, Body: "private upstream body"},
			wantStatus:  http.StatusBadGateway,
			wantType:    "server_error",
			wantCode:    "upstream_error",
			wantMessage: "The image generation request failed. Please try again later.",
		},
		{
			name:        "legacy upstream error",
			err:         errors.New("POST https://chatgpt.com/backend-api/f/conversation failed: status=500 body=private upstream body"),
			wantStatus:  http.StatusBadGateway,
			wantType:    "server_error",
			wantCode:    "upstream_error",
			wantMessage: "The image generation request failed. Please try again later.",
		},
		{
			name:        "deadline uses readable message",
			err:         fmt.Errorf("image result: %w", context.DeadlineExceeded),
			wantStatus:  http.StatusBadGateway,
			wantType:    "server_error",
			wantCode:    "upstream_error",
			wantMessage: "上游图像结果获取超时，请稍后重试",
		},
		{
			name:        "serialized deadline uses readable message",
			err:         errors.New("image result: context deadline exceeded"),
			wantStatus:  http.StatusBadGateway,
			wantType:    "server_error",
			wantCode:    "upstream_error",
			wantMessage: "上游图像结果获取超时，请稍后重试",
		},
		{
			name:        "network timeout uses readable message",
			err:         &net.DNSError{Name: "upstream.example", Err: "i/o timeout", IsTimeout: true},
			wantStatus:  http.StatusBadGateway,
			wantType:    "server_error",
			wantCode:    "upstream_error",
			wantMessage: "上游图像结果获取超时，请稍后重试",
		},
		{
			name:        "SSE timeout uses readable message",
			err:         errors.New("image generation SSE timed out (120s)"),
			wantStatus:  http.StatusBadGateway,
			wantType:    "server_error",
			wantCode:    "upstream_error",
			wantMessage: "上游图像结果获取超时，请稍后重试",
		},
		{
			name:        "text mentioning a deadline remains a text reply",
			err:         imageTextReplyFailure("Please draw a sign that says context deadline exceeded."),
			wantStatus:  http.StatusBadRequest,
			wantType:    "invalid_request_error",
			wantCode:    "content_policy_violation",
			wantMessage: "非常抱歉，生成的图片可能违反了关于与第三方内容相似性的防护限制。如果你认为此判断有误，请重试或修改提示语。",
		},
		{
			name:        "connection closed preserves original message",
			err:         io.EOF,
			wantStatus:  http.StatusBadGateway,
			wantType:    "server_error",
			wantCode:    "upstream_error",
			wantMessage: "EOF",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			writeImageGenerationError(response, tc.err)
			var body map[string]map[string]any
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			detail := body["error"]
			if response.Code != tc.wantStatus || len(body) != 1 || len(detail) != 4 ||
				detail["type"] != tc.wantType || detail["code"] != tc.wantCode ||
				detail["message"] != tc.wantMessage || detail["param"] != nil {
				t.Fatalf("image error response = %d %s", response.Code, response.Body.String())
			}
			if strings.Contains(response.Body.String(), "private upstream body") {
				t.Fatalf("image error exposed upstream response: %s", response.Body.String())
			}

			stream := httptest.NewRecorder()
			succeeded, streamErr := streamImageSlots(stream, context.Background(), "gpt-image-2", 1, 1,
				func() ([]upstreamImageResult, error) { return nil, tc.err },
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
		_, err := client.prepareImage(context.Background(), "a cat", "gpt-image-2", chatRequirements{})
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
			if !isImageTextReplyFailure(err) || err.Error() != "非常抱歉，生成的图片可能违反了关于与第三方内容相似性的防护限制。如果你认为此判断有误，请重试或修改提示语。" || shouldRetryImageAccount(err) {
				t.Fatalf("unexpected image chat failure: %v", err)
			}
			response := httptest.NewRecorder()
			writeImageGenerationError(response, err)
			var body map[string]map[string]any
			if decodeErr := json.Unmarshal(response.Body.Bytes(), &body); decodeErr != nil {
				t.Fatal(decodeErr)
			}
			if response.Code != http.StatusBadRequest || len(body) != 1 || len(body["error"]) != 4 ||
				body["error"]["message"] != "非常抱歉，生成的图片可能违反了关于与第三方内容相似性的防护限制。如果你认为此判断有误，请重试或修改提示语。" || body["error"]["code"] != "content_policy_violation" || body["error"]["type"] != "invalid_request_error" || body["error"]["param"] != nil {
				t.Fatalf("image error response = %d %s", response.Code, response.Body.String())
			}
			if strings.Contains(response.Body.String(), message) {
				t.Fatalf("image error exposed upstream dialogue: %s", response.Body.String())
			}
			stream := httptest.NewRecorder()
			succeeded, streamErr := streamImageSlots(stream, context.Background(), "gpt-image-2", 1, 1,
				func() ([]upstreamImageResult, error) { return nil, err },
				func(upstreamImageResult) (map[string]any, error) {
					t.Fatal("failed image must not be saved")
					return nil, nil
				})
			if succeeded != 0 || !errors.Is(streamErr, err) || strings.Contains(stream.Body.String(), message) ||
				!strings.Contains(stream.Body.String(), `"message":"非常抱歉，生成的图片可能违反了关于与第三方内容相似性的防护限制。如果你认为此判断有误，请重试或修改提示语。"`) ||
				!strings.Contains(stream.Body.String(), `"code":"content_policy_violation"`) {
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
	if !isImageDeliveryFailure(signedErr) || !shouldRetryImageAccount(signedErr) {
		t.Fatalf("signed URL failure must allow another account without penalizing this one: %v", signedErr)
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

func TestNoImageGeneratedRetriesWithoutAccountPenalty(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "data"))
	defer store.Close()
	if err := store.SaveAccounts([]Account{{AccessToken: "token", Status: "active", Quota: 3}}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	if !shouldRetryImageAccount(errNoImageGenerated) {
		t.Fatal("empty image result should try another account")
	}
	s.markAccountFailureFor(s.store.LoadAccounts()[0], errNoImageGenerated, true, "")
	account := store.LoadAccounts()[0]
	if account.Fail != 0 || account.Status != "active" || account.Quota != 3 {
		t.Fatalf("empty result changed account health: %+v", account)
	}
}

func TestImageTextReplyDoesNotPenalizeAccountButQuotaReplyDoes(t *testing.T) {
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
	quotaErr := imageTextReplyFailure("You've hit the free plan limit for image generation")
	if isImageTextReplyFailure(quotaErr) || !isRateLimitErrorText(quotaErr) || !shouldRetryImageAccount(quotaErr) {
		t.Fatalf("quota reply classification = %v", quotaErr)
	}
	s.markAccountFailureFor(s.store.LoadAccounts()[0], quotaErr, true, "")
	account = store.LoadAccounts()[0]
	if account.Fail != 1 || account.Status != "limited" {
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
