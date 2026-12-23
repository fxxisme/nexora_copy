package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newV1ErrorTestServer(t *testing.T) *Server {
	t.Helper()
	store := NewStore(t.TempDir())
	t.Cleanup(func() { store.Close() })
	s := &Server{cfg: Config{AuthKey: "fixture", SensitiveWords: []string{"private-marker"}}, store: store, logSvc: &logService{store: store}, mux: http.NewServeMux()}
	s.accountPool = newAccountPool(&s.cfg)
	s.routes()
	return s
}

func v1ErrorRequest(s *Server, path, key, input string) *httptest.ResponseRecorder {
	method := http.MethodPost
	if path == "/v1/models" || path == "/api/auth/me" {
		method = http.MethodGet
	}
	r := httptest.NewRequest(method, path, strings.NewReader(input))
	r.Header.Set("Content-Type", "application/json")
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	return rec
}

func TestV1ErrorsUsePublicMessages(t *testing.T) {
	s := newV1ErrorTestServer(t)
	if err := s.store.SaveAuthKeys([]UserKey{{ID: "limited", KeyHash: hashKey("limited"), Role: "user", Enabled: true}}); err != nil {
		t.Fatal(err)
	}
	check := func(path, key, input string, status int, code string, legacy bool) {
		t.Helper()
		rec := v1ErrorRequest(s, path, key, input)
		var body struct {
			Message, Type string
			Error         struct {
				Code, Message, Type string
				Param               json.RawMessage
			}
			Detail struct{ Error string }
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != status ||
			body.Message == "" || body.Message != body.Error.Message || body.Error.Code != code ||
			body.Error.Type == "" || body.Error.Param == nil || (path == "/v1/messages") != (body.Type == "error") ||
			legacy && body.Detail.Error != body.Message || !legacy && body.Detail.Error != "" ||
			strings.Contains(rec.Body.String(), "private-marker") || rec.Header().Get("X-Request-Id") == "" {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
	for _, path := range []string{"/v1/models", "/v1/images/generations", "/v1/images/edits", "/v1/chat/completions", "/v1/responses", "/v1/messages"} {
		check(path, "", "", 401, "invalid_api_key", true)
	}
	check("/v1/messages", "fixture", `{`, 400, "invalid_json", true)
	check("/v1/images/generations", "fixture", `{}`, 400, "missing_prompt", true)
	check("/v1/images/generations", "fixture", `{"prompt":"private-marker","stream":true}`, 400, "content_policy_violation", true)
	check("/v1/images/edits", "fixture", `{"prompt":"x","image":"!private-marker!"}`, 400, "invalid_image_input", false)
	check("/v1/chat/completions", "limited", `{"messages":[{"role":"user","content":"hi"}]}`, 429, "insufficient_quota", true)
	check("/v1/unknown", "", "", 404, "not_found", false)
	rec := v1ErrorRequest(s, "/api/auth/me", "", "")
	var management map[string]json.RawMessage
	if json.Unmarshal(rec.Body.Bytes(), &management) != nil || rec.Code != 401 || len(management) != 1 || management["detail"] == nil {
		t.Fatalf("management authentication response changed: %s", rec.Body)
	}
}

func TestV1ImageStreamUsesPublicErrorDetails(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		code    string
		typ     string
		message string
	}{
		{"quota", imageTextReplyFailure("你的套餐目前额度不足，明天 16:30 后会有更多额度可用。"), "insufficient_quota", "insufficient_quota", publicImageQuota},
		{"policy", imageTextReplyFailure("This request violates the content policy."), "content_policy_violation", "invalid_request_error", publicImageRejected},
		{"technical", imageTextReplyFailure(imageTechnicalMessage), "upstream_image_task_error", "server_error", publicImageFailed},
		{"empty pool", &imagePoolError{code: imageAccountUnavailable, cause: errNoImageAccount}, "service_unavailable", "server_error", v1Unavailable.Message},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			_, _ = streamImageSlots(rec, context.Background(), "gpt-image-2", 0, 1, 1, func(context.Context) ([]upstreamImageResult, error) {
				return nil, tc.err
			}, nil)
			line := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(rec.Body.String()), "data: "))
			var body struct {
				Message string        `json:"message"`
				Error   v1ErrorDetail `json:"error"`
			}
			if err := json.Unmarshal([]byte(line), &body); err != nil || body.Error.Code != tc.code || body.Error.Type != tc.typ ||
				body.Message != tc.message || body.Error.Message != tc.message || strings.Contains(line, "upstream_image_technical_error") {
				t.Fatalf("stream error=%s err=%v", line, err)
			}
		})
	}
}

func TestV1TextFailureDoesNotExposePoolOrEmitSuccess(t *testing.T) {
	s := newV1ErrorTestServer(t) // Empty pool: all three adapters fail locally.
	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
		t.Run(path, func(t *testing.T) {
			input := `{"messages":[{"role":"user","content":"hi"}],"input":"hi","stream":false}`
			rec := v1ErrorRequest(s, path, "fixture", input)
			if rec.Code != 503 {
				t.Fatalf("unexpected status %d: %s", rec.Code, rec.Body)
			}
			stream := v1ErrorRequest(s, path, "fixture", strings.Replace(input, "false", "true", 1))
			output := stream.Body.String()
			if stream.Code != 200 || !strings.HasPrefix(stream.Header().Get("Content-Type"), "text/event-stream") ||
				strings.Contains(rec.Body.String()+output, "no available text account") ||
				strings.Contains(output, `"finish_reason"`) || strings.Contains(output, "response.completed") || strings.Contains(output, "message_stop") {
				t.Fatalf("invalid failure stream: %s", output)
			}
			check := func(raw string) string {
				t.Helper()
				// Anthropic's successful message_start uses an object in
				// "message"; only failure events have a message string.
				var event struct{ Type string }
				if err := json.Unmarshal([]byte(raw), &event); err != nil {
					t.Fatal(err)
				}
				switch event.Type {
				case "response.created", "response.in_progress", "message_start", "content_block_start":
					return ""
				}
				var body struct {
					Type, Message string
					Error         v1ErrorDetail
					Response      struct {
						Status string
						Error  v1ErrorDetail
					}
				}
				if err := json.Unmarshal([]byte(raw), &body); err != nil {
					t.Fatal(err)
				}
				if body.Message != v1Unavailable.Message || body.Error.Message != body.Message || body.Error.Code != "service_unavailable" ||
					(path == "/v1/messages" && body.Type != "error") {
					t.Fatalf("unexpected failure: %s", raw)
				}
				if strings.HasPrefix(body.Type, "response.") && (body.Response.Status != "failed" || body.Response.Error.Message != body.Message) {
					t.Fatalf("missing Responses failure: %s", raw)
				}
				return firstNonEmpty(body.Type, "error")
			}
			check(rec.Body.String())
			var events []string
			for line := range strings.SplitSeq(output, "\n") {
				if raw, ok := strings.CutPrefix(line, "data: "); ok && raw != "[DONE]" {
					if typ := check(raw); typ != "" {
						events = append(events, typ)
					}
				}
			}
			want := "error"
			if path == "/v1/responses" {
				want = "response.failed,response.done"
			}
			if strings.Join(events, ",") != want {
				t.Fatalf("unexpected failure events: %s", output)
			}
		})
	}
}

func TestImageTaskQuotaMessages(t *testing.T) {
	for stored, want := range map[string]string{
		"生图额度不足，请稍后重试":         "生图额度不足，请稍后重试",
		imageSimilarityMessage: imageSimilarityMessage,
		"画图额度不足":               "画图额度不足",
	} {
		task := projectImageTask(ImageTask{Status: "error", Error: stored})
		if task.Error != want {
			t.Fatalf("stored %q returned %q, want %q", stored, task.Error, want)
		}
	}
}

func TestPublicErrorsNeverEchoUnknownCauses(t *testing.T) {
	for _, raw := range []string{
		`pq: private-marker: relation "accounts" does not exist`,
		`open /srv/private-marker/2026.png: permission denied`,
		`Get "https://cdn.invalid/a.png?signature=private-marker": context deadline exceeded`,
		`proxyconnect tcp: private-marker@10.0.0.1:7890`,
		`content_policy_violation: private-marker`,
	} {
		err := errors.New(raw)
		for _, d := range []v1ErrorDetail{textErrorDetails(err), imageGenerationErrorDetails(err), imageEditInputErrorDetails(err)} {
			data, marshalErr := json.Marshal(d.payload())
			if marshalErr != nil || d.Message == "" || strings.Contains(string(data), "private-marker") {
				t.Fatalf("private error escaped: %s", data)
			}
		}
		if task := projectImageTask(ImageTask{Status: "error", Error: raw}); task.Error != "图片生成失败，请稍后重试" {
			t.Fatalf("raw task error escaped: %q", task.Error)
		}
	}
}
