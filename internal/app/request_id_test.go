package app

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

var expectedImageRequestID = regexp.MustCompile(`^[0-9]{14}[a-f0-9]{26}$`)

func assertCallLogRequestID(t *testing.T, item map[string]any, requestID string) {
	t.Helper()
	detail, _ := item["detail"].(map[string]any)
	_, hasCallID := detail["call_id"]
	if requestID == "" || item["id"] != requestID || detail["request_id"] != requestID || hasCallID {
		t.Fatalf("expected a single request ID %q; got log %+v", requestID, item)
	}
}

func TestImageRequestIDConnectsHeadersLogsAndR2(t *testing.T) {
	for _, mode := range []string{"r2", "r2_both"} {
		t.Run(mode, func(t *testing.T) {
			r2, objects := testR2(t)
			s := testImageStorageServer(t, "local", "")
			cfg := imageStorageSettings{Enabled: true, Mode: mode, R2Endpoint: r2.URL, R2Bucket: "test-bucket",
				R2AccessKeyID: "key", R2SecretKey: "secret", R2Prefix: "images", R2PublicURL: "https://cdn.example.test"}
			s.cfg.Extra["image_storage"] = cfg
			s.initImageSync()
			s.logSvc = &logService{store: s.store}
			s.mux = http.NewServeMux()
			payload := testPNG(t)
			path := "/v1/images/generations"
			if mode == "r2_both" {
				path = "/api/image-tasks/generations"
			}
			s.mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
				ctx := context.WithoutCancel(r.Context())
				call := s.logCallStart(ctx, nil, path, "gpt-image-2", "文生图", "test")
				results, err := collectImageTaskGenerations(ctx, 2, 2, func(context.Context) ([]upstreamImageResult, error) {
					return []upstreamImageResult{{Bytes: payload}}, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				_, rels, err := s.saveImageTaskResults(ctx, "https://app.test", "test", results)
				if err != nil {
					t.Fatal(err)
				}
				s.logCallSuccess(call, path, "gpt-image-2", "文生图", nil)
				writeJSON(w, http.StatusOK, rels)
			})
			req := httptest.NewRequest(http.MethodPost, path, nil)
			const clientID = "202612181423193357cd6f90e667c8f5cdd072ef"
			req.Header.Set("X-Request-Id", clientID)
			rec := httptest.NewRecorder()
			start := time.Now().Truncate(time.Second)
			s.Handler().ServeHTTP(rec, req)
			headers := rec.Result().Header
			id := headers.Get("X-Request-Id")
			if !expectedImageRequestID.MatchString(id) || id == clientID || headers.Get("X-Oneapi-Request-Id") != id {
				t.Fatalf("unexpected request headers: %v", headers)
			}
			stamp, err := time.ParseInLocation("20060102150405", id[:14], time.Local)
			if err != nil || stamp.Before(start) || stamp.After(time.Now()) {
				t.Fatalf("invalid request time in %q: %v", id, err)
			}
			logs, err := s.logSvc.listPage(logQuery{typ: "call", requestID: id}, 1, 10)
			if err != nil || logs.Total != 1 || len(logs.Items) != 1 {
				t.Fatalf("call log by request id: %+v err=%v", logs, err)
			}
			assertCallLogRequestID(t, logs.Items[0], id)
			if mode == "r2_both" {
				if len(objects) != 0 {
					t.Fatal("dual storage uploaded before sync")
				}
				for range 2 {
					if worked, err := s.syncNextImage(t.Context(), cfg, cfg.syncTarget()); !worked || err != nil {
						t.Fatalf("sync worked=%t err=%v", worked, err)
					}
				}
			}
			if len(objects) != 2 {
				t.Fatalf("stored %d objects, want 2", len(objects))
			}
			for n := 1; n <= 2; n++ {
				imageID := fmt.Sprintf("task_%s-%d", id, n)
				rel := imageID + ".png"
				key := "images/" + rel
				entry, err := s.store.imageEntry(rel)
				if err != nil || entry.RequestID != id || entry.ImageID != imageID || entry.R2Key != key ||
					!bytes.Equal(objects[key], payload) || !strings.Contains(rec.Body.String(), rel) ||
					s.imageURL("https://app.test", rel) != cfg.R2PublicURL+"/"+key {
					t.Fatalf("entry=%+v key=%s err=%v response=%s", entry, key, err, rec.Body.String())
				}
			}
			for filter, want := range map[string]int{id: 2, clientID: 0} {
				page, err := s.imagePage(httptest.NewRequest("GET", "/api/images?request_id="+filter, nil), "")
				if err != nil || page["total"] != want {
					t.Fatalf("page for %s: %+v err=%v", filter, page, err)
				}
			}
		})
	}
}

func TestResponseRequestIDMatchesContextAcrossStatuses(t *testing.T) {
	s := &Server{mux: http.NewServeMux()}
	var contextID string
	s.mux.HandleFunc("/test", func(w http.ResponseWriter, r *http.Request) {
		contextID = traceIDFromContext(r.Context())
		switch r.URL.Query().Get("kind") {
		case "bad_request":
			v1MissingPrompt.write(w)
		case "upstream_failure":
			textErrorDetails(io.EOF).write(w)
		case "stream":
			w.Header().Set("Content-Type", "text/event-stream")
			sse(w, map[string]string{"id": "body-id"})
			sseDone(w)
		default:
			writeJSON(w, http.StatusOK, map[string]string{"id": "body-id"})
		}
	})
	seen := map[string]bool{}
	for _, tc := range []struct {
		kind   string
		status int
	}{
		{"success", http.StatusOK},
		{"bad_request", http.StatusBadRequest},
		{"upstream_failure", http.StatusBadGateway},
		{"stream", http.StatusOK},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/test?kind="+tc.kind, nil)
			req.Header.Set("X-Request-Id", "client-id")
			req.Header.Set("X-Trace-Id", "client-trace")
			req.Header.Set("X-Oneapi-Request-Id", "gateway-id")
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			response := rec.Result()
			defer response.Body.Close()
			id := response.Header.Get("X-Oneapi-Request-Id")
			if rec.Code != tc.status || id == "" || id != response.Header.Get("X-Request-Id") || id != contextID {
				t.Fatalf("status=%d id=%q context=%q headers=%v", rec.Code, id, contextID, response.Header)
			}
			if len(id) != 32 {
				t.Fatalf("request ID length=%d, want 32", len(id))
			}
			if _, err := hex.DecodeString(id); err != nil {
				t.Fatalf("request ID is not hex: %q", id)
			}
			if seen[id] || id == "client-id" || id == "client-trace" || id == "gateway-id" {
				t.Fatalf("request ID was reused or copied from caller: %q", id)
			}
			seen[id] = true
			if tc.kind == "stream" {
				if !strings.Contains(rec.Body.String(), "data: [DONE]") || response.Header.Get("Content-Type") != "text/event-stream" {
					t.Fatalf("stream response changed: %s", rec.Body.String())
				}
			}
		})
	}
}

func TestRequestIDAvailableOnPreflightAndNotFound(t *testing.T) {
	s := &Server{mux: http.NewServeMux()}
	for _, method := range []string{http.MethodOptions, http.MethodGet} {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(method, "/missing", nil))
		response := rec.Result()
		response.Body.Close()
		if response.Header.Get("X-Oneapi-Request-Id") == "" {
			t.Fatalf("%s response lacks request ID", method)
		}
		for _, key := range []string{"X-Request-Id", "X-Oneapi-Request-Id"} {
			if !strings.Contains(response.Header.Get("Access-Control-Expose-Headers"), key) ||
				!strings.Contains(response.Header.Get("Access-Control-Allow-Headers"), key) {
				t.Fatalf("CORS does not allow/expose %s: %v", key, response.Header)
			}
		}
		if method == http.MethodOptions && rec.Code != http.StatusNoContent {
			t.Fatalf("preflight status=%d", rec.Code)
		}
		if method == http.MethodGet && rec.Code != http.StatusNotFound {
			t.Fatalf("missing route status=%d", rec.Code)
		}
	}
}

func TestImageFailureRequestIDIsSearchableInCallLog(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	s := &Server{cfg: Config{AuthKey: "admin-key"}, store: store, logSvc: &logService{store: store}, mux: http.NewServeMux()}
	s.accountPool = newAccountPool(&s.cfg)
	s.mux.HandleFunc("/v1/images/generations", s.handleV1ImagesGenerations)
	s.mux.HandleFunc("/v1/chat/completions", s.handleV1ChatCompletions)
	s.mux.HandleFunc("/v1/responses", s.handleV1Responses)
	s.mux.HandleFunc("/api/chat/stream", s.handleChatStream)
	for _, tc := range []struct {
		name, key, path, body string
		status                int
		logged                bool
	}{
		{"unauthorized", "", "/v1/images/generations", `{"prompt":"test"}`, http.StatusUnauthorized, false},
		{"missing prompt", "admin-key", "/v1/images/generations", `{}`, http.StatusBadRequest, false},
		{"no accounts", "admin-key", "/v1/images/generations", `{"prompt":"test"}`, http.StatusTooManyRequests, true},
		{"content refusal", "admin-key", "/v1/images/generations", `{"prompt":"blocked"}`, http.StatusBadRequest, true},
		{"chat image unauthorized", "", "/v1/chat/completions", `{"model":"gpt-image-2.5-flare","messages":[{"role":"user","content":"hi"}]}`, http.StatusUnauthorized, false},
		{"chat image missing prompt", "admin-key", "/v1/chat/completions", `{"model":"gpt-image-2.5-flare"}`, http.StatusBadRequest, false},
		{"chat image no accounts", "admin-key", "/v1/chat/completions", `{"model":"gpt-image-2.5-flare","messages":[{"role":"user","content":"hi"}]}`, http.StatusTooManyRequests, true},
		{"chat image content refusal", "admin-key", "/v1/chat/completions", `{"model":"gpt-image-2.5-flare","messages":[{"role":"user","content":"blocked"}]}`, http.StatusBadRequest, true},
		{"responses image refusal", "admin-key", "/v1/responses", `{"tools":[{"type":"image_generation"}],"input":"blocked"}`, http.StatusBadRequest, true},
		{"web chat image refusal", "admin-key", "/api/chat/stream", `{"model":"gpt-image-2","prompt":"blocked"}`, http.StatusBadRequest, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.cfg.SensitiveWords = []string{"blocked"}
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			if tc.key != "" {
				req.Header.Set("Authorization", "Bearer "+tc.key)
			}
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			id := rec.Result().Header.Get("X-Oneapi-Request-Id")
			if rec.Code != tc.status || id == "" {
				t.Fatalf("status=%d body=%s id=%q", rec.Code, rec.Body.String(), id)
			}
			if (tc.key != "" || tc.path == "/v1/images/generations") && (!expectedImageRequestID.MatchString(id) || id != rec.Header().Get("X-Request-Id")) {
				t.Fatalf("unexpected image request ID: %q", id)
			}
			if tc.status == http.StatusTooManyRequests {
				var body struct {
					Error struct {
						Message string `json:"message"`
						Code    string `json:"code"`
					} `json:"error"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if body.Error.Code != "rate_limit_exceeded" || body.Error.Message != imageSimilarityMessage {
					t.Fatalf("quota error response = %s", rec.Body.String())
				}
			}
			result, err := s.logSvc.listPage(logQuery{typ: "call", search: id}, 1, 10)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.logged {
				if result.Total != 0 {
					t.Fatalf("unexpected call log before validation: %+v", result)
				}
				return
			}
			if result.Total != 1 || len(result.Items) != 1 {
				t.Fatalf("request ID did not find the call log: %+v", result)
			}
			assertCallLogRequestID(t, result.Items[0], id)
			detail, _ := result.Items[0]["detail"].(map[string]any)
			if detail["status"] != "failed" || detail["endpoint"] != tc.path {
				t.Fatalf("request ID did not survive log completion: %+v", detail)
			}
			if tc.name == "chat image no accounts" && detail["request_text"] != "hi" {
				t.Fatalf("chat test prompt was not recorded: %+v", detail)
			}
		})
	}
}

func TestStreamingRequestIDSentBeforeCompletion(t *testing.T) {
	s := &Server{mux: http.NewServeMux()}
	finish := make(chan struct{})
	s.mux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		sse(w, map[string]string{"id": "body-id"})
		<-finish
		sseDone(w)
	})
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	defer close(finish)
	resp, err := server.Client().Get(server.URL + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	id := resp.Header.Get("X-Oneapi-Request-Id")
	if id == "" || id != resp.Header.Get("X-Request-Id") {
		t.Fatalf("stream headers missing before completion: %v", resp.Header)
	}
	var event [64]byte
	n, err := resp.Body.Read(event[:])
	if err != nil && err != io.EOF {
		t.Fatal(err)
	}
	if !strings.Contains(string(event[:n]), `"id":"body-id"`) {
		t.Fatalf("body ID changed: %s", event[:n])
	}
}

func TestCallLogRequestIDPreservedOnSuccess(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	s := &Server{logSvc: &logService{store: store}, mux: http.NewServeMux()}
	s.mux.HandleFunc("/test", func(w http.ResponseWriter, r *http.Request) {
		requestID := s.logCallStart(r.Context(), nil, "/test", "auto", "测试", "prompt")
		if _, ok := s.callStarts[w.Header().Get("X-Request-Id")]; !ok {
			t.Fatal("timer not keyed by the HTTP request ID")
		}
		started := s.logSvc.list("call", "", "", 10)
		if len(started) != 1 {
			t.Fatalf("unexpected started rows: %+v", started)
		}
		assertCallLogRequestID(t, started[0], w.Header().Get("X-Request-Id"))
		s.logCallSuccess(requestID, "/test", "auto", "测试", nil)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/test", nil))
	id := rec.Header().Get("X-Oneapi-Request-Id")
	items := s.logSvc.listFiltered("call", "", "", "success", "", "", id, 10)
	if len(items) != 1 {
		t.Fatalf("request ID not searchable after success: %+v", items)
	}
	assertCallLogRequestID(t, items[0], id)
	if len(s.callStarts) != 0 {
		t.Fatal("completed request retained a timer")
	}
}
