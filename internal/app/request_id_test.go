package app

import (
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestResponseRequestIDMatchesContextAcrossStatuses(t *testing.T) {
	s := &Server{mux: http.NewServeMux()}
	var contextID string
	s.mux.HandleFunc("/test", func(w http.ResponseWriter, r *http.Request) {
		contextID = traceIDFromContext(r.Context())
		switch r.URL.Query().Get("kind") {
		case "bad_request":
			writeOpenAIError(w, http.StatusBadRequest, "invalid prompt")
		case "upstream_failure":
			writeOpenAIError(w, http.StatusBadGateway, "upstream unavailable")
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
				if body.Error.Code != "insufficient_quota" || body.Error.Message != "no available image quota" {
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
			detail, _ := result.Items[0]["detail"].(map[string]any)
			if detail["request_id"] != id || detail["status"] != "failed" || detail["endpoint"] != tc.path {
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
		callID := s.logCallStart(r.Context(), nil, "/test", "auto", "测试", "prompt")
		s.logCallSuccess(callID, "/test", "auto", "测试", nil)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/test", nil))
	id := rec.Header().Get("X-Oneapi-Request-Id")
	items := s.logSvc.listFiltered("call", "", "", "success", "", "", id, 10)
	if len(items) != 1 {
		t.Fatalf("request ID not searchable after success: %+v", items)
	}
	encoded, err := json.Marshal(items[0])
	if err != nil || !strings.Contains(string(encoded), `"request_id":"`+id+`"`) {
		t.Fatalf("call log missing response ID: %s err=%v", encoded, err)
	}
}
