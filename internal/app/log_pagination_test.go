package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

func TestLogsPaginationCountsAllFilteredRecords(t *testing.T) {
	for _, backend := range []string{"sqlite", "jsonl"} {
		t.Run(backend, func(t *testing.T) {
			dir := t.TempDir()
			logs := newLogService(dir)
			if backend == "sqlite" {
				logs.store = NewStore(dir)
				defer logs.store.Close()
			}
			for i := 0; i < 237; i++ {
				logs.addWithID(fmt.Sprintf("call-%03d", i), "call", "图生图完成", map[string]any{"status": "success"})
			}
			for i := 0; i < 13; i++ {
				logs.addWithID(fmt.Sprintf("account-%03d", i), "account", "账号更新", nil)
			}
			s := &Server{cfg: Config{AuthKey: "admin-key"}, logSvc: logs}
			request := func(params string) *httptest.ResponseRecorder {
				t.Helper()
				req := httptest.NewRequest(http.MethodGet, "/api/logs?"+params, nil)
				req.Header.Set("Authorization", "Bearer admin-key")
				rec := httptest.NewRecorder()
				s.handleLogs(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
				}
				return rec
			}
			for _, tc := range []struct {
				page, size, total, count int
				params                   string
			}{
				{page: 1, size: 10, total: 237, count: 10, params: "type=call&page=1&page_size=10"},
				{page: 21, size: 10, total: 237, count: 10, params: "type=call&page=21&page_size=10"},
				{page: 24, size: 10, total: 237, count: 7, params: "type=call&page=999999999&page_size=10"},
				{page: 1, size: 200, total: 237, count: 200, params: "type=call"},
				{page: 1, size: 200, total: 237, count: 200, params: "type=call&page_size=9999"},
				{page: 1, size: 1, total: 237, count: 1, params: "type=call&page=-1&page_size=0"},
				{page: 2, size: 10, total: 13, count: 3, params: "type=account&page=2&page_size=10"},
				{page: 1, size: 10, total: 0, count: 0, params: "type=missing&page=3&page_size=10"},
			} {
				var result logPage
				rec := request(tc.params)
				if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				if result.Page != tc.page || result.PageSize != tc.size || result.Total != tc.total || len(result.Items) != tc.count || result.Items == nil {
					t.Fatalf("query=%s got page=%d size=%d total=%d count=%d body=%s", tc.params, result.Page, result.PageSize, result.Total, len(result.Items), rec.Body.String())
				}
				if backend == "sqlite" && tc.page == 21 && result.Items[0]["id"] != "call-036" {
					t.Fatalf("page beyond 200 returned wrong rows: %+v", result.Items)
				}
			}
			var selection struct {
				IDs []string `json:"ids"`
			}
			if err := json.Unmarshal(request("type=call&ids_only=true").Body.Bytes(), &selection); err != nil {
				t.Fatal(err)
			}
			if len(selection.IDs) != 237 {
				t.Fatalf("full selection got %d IDs, want 237", len(selection.IDs))
			}
			for _, id := range selection.IDs {
				if !strings.HasPrefix(id, "call-") {
					t.Fatalf("full selection included another log type: %q", id)
				}
			}
		})
	}
}

func TestLogPageAndFullSelectionShareAllFilters(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "data"))
	defer store.Close()
	logs := &logService{store: store}
	for _, tc := range []struct {
		id, typ, day, status, endpoint, model, text string
	}{
		{"wanted", "call", "2026-12-07", "failed", "/v1/images/generations", "gpt-image-2", "network timeout"},
		{"wrong-type", "account", "2026-12-07", "failed", "/v1/images/generations", "gpt-image-2", "network timeout"},
		{"wrong-day", "call", "2026-12-06", "failed", "/v1/images/generations", "gpt-image-2", "network timeout"},
		{"wrong-status", "call", "2026-12-07", "success", "/v1/images/generations", "gpt-image-2", "network timeout"},
		{"wrong-endpoint", "call", "2026-12-07", "failed", "/v1/images/edits", "gpt-image-2", "network timeout"},
		{"wrong-model", "call", "2026-12-07", "failed", "/v1/images/generations", "auto", "network timeout"},
		{"wrong-search", "call", "2026-12-07", "failed", "/v1/images/generations", "gpt-image-2", "quota limit"},
	} {
		logs.addWithID(tc.id, tc.typ, tc.text, map[string]any{"status": tc.status, "endpoint": tc.endpoint, "model": tc.model})
		if _, err := store.db.Exec("UPDATE app_logs SET event_day = ? WHERE id = ?", tc.day, tc.id); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{cfg: Config{AuthKey: "admin-key"}, logSvc: logs}
	filters := url.Values{
		"type": {"call"}, "start_date": {"2026-12-07"}, "end_date": {"2026-12-07"},
		"status": {"failed"}, "endpoint": {"/v1/images/generations"}, "model": {"gpt-image-2"}, "q": {"NETWORK"},
	}
	for _, idsOnly := range []bool{false, true} {
		if idsOnly {
			filters.Set("ids_only", "true")
		}
		req := httptest.NewRequest(http.MethodGet, "/api/logs?"+filters.Encode(), nil)
		req.Header.Set("Authorization", "Bearer admin-key")
		rec := httptest.NewRecorder()
		s.handleLogs(rec, req)
		var result struct {
			logPage
			IDs []string `json:"ids"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil {
			t.Fatalf("response status=%d body=%s", rec.Code, rec.Body.String())
		}
		if idsOnly {
			if len(result.IDs) != 1 || result.IDs[0] != "wanted" {
				t.Fatalf("filtered selection=%v", result.IDs)
			}
		} else if result.Total != 1 || len(result.Items) != 1 || result.Items[0]["id"] != "wanted" {
			t.Fatalf("filtered page=%+v", result.logPage)
		}
	}
}

func TestLogPaginationReturnsLastPageAfterDeletion(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	logs := &logService{store: store}
	for i := 0; i < 11; i++ {
		logs.addWithID(fmt.Sprintf("call-%d", i), "call", "完成", nil)
	}
	page, err := logs.listPage(logQuery{typ: "call"}, 2, 10)
	if err != nil || page.Total != 11 || len(page.Items) != 1 {
		t.Fatalf("last page=%+v err=%v", page, err)
	}
	if removed := logs.delete([]string{strAny(page.Items[0]["id"], "")}); removed != 1 {
		t.Fatalf("deleted %d logs, want 1", removed)
	}
	page, err = logs.listPage(logQuery{typ: "call"}, 2, 10)
	if err != nil || page.Total != 10 || page.Page != 1 || len(page.Items) != 10 {
		t.Fatalf("page after deletion=%+v err=%v", page, err)
	}
}

func TestLogPaginationRequiresAdminAndReportsStorageFailure(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	s := &Server{cfg: Config{AuthKey: "admin-key"}, store: store, logSvc: &logService{store: store}}
	for _, suffix := range []string{"?page=1&page_size=10", "?ids_only=true"} {
		req := httptest.NewRequest(http.MethodGet, "/api/logs"+suffix, nil)
		rec := httptest.NewRecorder()
		s.handleLogs(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("anonymous request returned %d", rec.Code)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer admin-key")
		rec = httptest.NewRecorder()
		s.handleLogs(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("storage failure returned %d body=%s", rec.Code, rec.Body.String())
		}
	}
}
