package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
)

func TestConcurrentCallCompletionAndDeletion(t *testing.T) {
	l := newLogService(t.TempDir())
	l.store = NewStore(t.TempDir())
	defer l.store.Close()
	l.addWithID("test", "call", "start", map[string]any{"status": "started"})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			l.finishCall("test", "done", map[string]any{"status": "success"})
		})
	}
	wg.Wait()
	if rows := l.list("call", "", "", 10); len(rows) != 1 || rows[0]["summary"] != "done" {
		t.Fatalf("unexpected log rows: %v", rows)
	}
	l.delete([]string{"test"})
	l.finishCall("test", "late", map[string]any{"status": "failed"})
	if len(l.list("call", "", "", 10)) != 0 {
		t.Fatal("late completion recreated a deleted log")
	}
}

func TestCallLogUpdatesSingleRow(t *testing.T) {
	root := t.TempDir()
	store := NewStore(filepath.Join(root, "data"))
	defer store.Close()
	s := &Server{logSvc: newLogService(filepath.Join(root, "data")), callStarts: map[string]callStart{}}
	s.logSvc.store = store
	callID := s.logCallStart(context.Background(), nil, "/v1/images/edits", "image", "图生图", "original prompt")
	s.logCallSuccess(callID, "/v1/images/edits", "image", "图生图", map[string]any{"image_count": 1})
	items := s.logSvc.list("call", "", "", 10)
	if len(items) != 1 || items[0]["id"] != callID {
		t.Fatalf("success logs = %+v", items)
	}
	detail := items[0]["detail"].(map[string]any)
	if detail["status"] != "success" || detail["request_text"] != "original prompt" || detail["image_count"] != float64(1) || detail["duration_ms"] == nil {
		t.Fatalf("success detail = %+v", detail)
	}
	failedID := s.logCallStart(context.Background(), nil, "/v1/images/edits", "image", "图生图", "failed prompt")
	s.logCallFailure(failedID, "/v1/images/edits", "image", "图生图", errors.New("upload failed"), nil)
	items = s.logSvc.list("call", "", "", 10)
	if len(items) != 2 {
		t.Fatalf("failure added another row: %+v", items)
	}
	if got := s.logSvc.listFiltered("call", "", "", "failed", "", "", "upload failed", 10); len(got) != 1 {
		t.Fatalf("failure filter = %+v", got)
	}
}

func TestImageTextReplyCallLogKeepsDiagnosticMessage(t *testing.T) {
	const upstreamMessage = "抱歉，目前这个聊天中无法直接生成或修改图片。"
	store := NewStore(filepath.Join(t.TempDir(), "data"))
	defer store.Close()
	s := &Server{logSvc: &logService{store: store}}
	callID := s.logCallStart(context.Background(), nil, "/v1/images/generations", "gpt-image-2", "文生图", "a cat")
	err := fmt.Errorf("generate image: %w", imageTextReplyFailure(upstreamMessage))
	s.logCallFailure(callID, "/v1/images/generations", "gpt-image-2", "文生图", err, nil)
	items := s.logSvc.list("call", "", "", 10)
	if len(items) != 1 {
		t.Fatalf("call logs = %+v", items)
	}
	detail := items[0]["detail"].(map[string]any)
	if detail["status"] != "failed" || detail["upstream_message"] != upstreamMessage ||
		detail["error"] != "仅返回文本" || detail["message"] != publicImageFailed || detail["error_code"] != "upstream_image_task_error" {
		t.Fatalf("text reply diagnostic = %+v", detail)
	}
}

func TestImageQuotaLogMatchesPublicResponseAndKeepsUpstreamReason(t *testing.T) {
	const endpoint = "/v1/images/edits"
	const reason = "你的套餐目前额度不足，暂时无法创建图像，不过 明天 16:30 后 会有更多额度可用。"
	store := NewStore(t.TempDir())
	defer store.Close()
	s := &Server{cfg: Config{AuthKey: "admin-key"}, logSvc: &logService{store: store}}
	s.logSvc.addWithID("legacy", "call", "图生图失败", map[string]any{
		"call_id": "legacy", "request_id": "original-request",
		"endpoint": endpoint, "status": "failed", "error": reason, "image_failure_stage": "submitted",
	})
	id := s.logCallStart(t.Context(), nil, endpoint, "gpt-image-2", "图生图", "")
	err := imagePhaseFailure(imageSubmitted, imageTextReplyFailure(reason))
	s.logCallFailure(id, endpoint, "gpt-image-2", "图生图", err, nil)
	response := httptest.NewRecorder()
	writeImageGenerationError(response, err)
	public := decodeImageErrorBody(t, response, imageSimilarityMessage)
	if response.Code != 429 || public["code"] != "rate_limit_exceeded" || public["type"] != "rate_limit_error" {
		t.Fatalf("unexpected public response: %d %s", response.Code, response.Body)
	}
	page, err := s.logSvc.listPage(logQuery{errorCode: "insufficient_quota"}, 1, 10)
	if err != nil || len(page.Items) != 1 || page.Items[0]["id"] != id {
		t.Fatalf("new quota failure not indexed: %+v, %v", page, err)
	}
	check := func(item map[string]any) {
		t.Helper()
		detail := item["detail"].(map[string]any)
		if detail["error"] != reason || detail["image_failure_stage"] != "submitted" ||
			detail["message"] != public["message"] || detail["error_code"] != "insufficient_quota" {
			t.Fatalf("quota log mismatch: %+v", detail)
		}
	}
	check(page.Items[0])
	for _, query := range []string{"page=1", fmt.Sprintf("cursor=%d", page.FirstSeq)} {
		req := httptest.NewRequest("GET", "/api/logs?type=call&"+query, nil)
		req.Header.Set("Authorization", "Bearer admin-key")
		rec := httptest.NewRecorder()
		s.handleLogs(rec, req)
		var result logPage
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || len(result.Items) == 0 || result.Items[len(result.Items)-1]["id"] != "legacy" {
			t.Fatalf("legacy log missing: %s (%v)", rec.Body, err)
		}
		old := result.Items[len(result.Items)-1]
		check(old)
		detail := old["detail"].(map[string]any)
		if _, ok := detail["call_id"]; ok || detail["request_id"] != "original-request" {
			t.Fatalf("legacy request identity not preserved: %v", detail)
		}
	}
}

func TestMergeLegacyCallLogs(t *testing.T) {
	root := t.TempDir()
	store := NewStore(filepath.Join(root, "data"))
	defer store.Close()
	logs := newLogService(filepath.Join(root, "data"))
	logs.store = store
	logs.add("call", "图生图开始", map[string]any{"call_id": "legacy-call", "status": "started", "request_text": "prompt", "endpoint": "/v1/images/edits"})
	logs.add("call", "图生图完成", map[string]any{"call_id": "legacy-call", "status": "success", "duration_ms": 1234, "endpoint": "/v1/images/edits"})
	if _, err := store.db.Exec("DELETE FROM app_migrations WHERE name = 'call_logs_v1'"); err != nil {
		t.Fatal(err)
	}
	if err := store.mergeLegacyCallLogs(); err != nil {
		t.Fatal(err)
	}
	items := logs.list("call", "", "", 10)
	if len(items) != 1 {
		t.Fatalf("legacy logs = %+v", items)
	}
	detail := items[0]["detail"].(map[string]any)
	if detail["status"] != "success" || detail["request_text"] != "prompt" || detail["duration_ms"] != float64(1234) {
		t.Fatalf("legacy detail = %+v", detail)
	}
}

func TestImageTimingSavedForFailedCall(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	s := &Server{logSvc: &logService{store: store}}
	ctx := timedImageRequest(httptest.NewRequest("POST", "/v1/images/edits", nil)).Context()
	imageTimingFrom(ctx).add("input_ms", 12)
	id := s.logCallStart(ctx, nil, "/v1/images/edits", "image", "图生图", "")
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { imageTimingFrom(ctx).add("upload_ms", 10) })
	}
	wg.Wait()
	s.logCallFailure(id, "/v1/images/edits", "image", "图生图", errors.New("timeout"), nil)
	s.finishPendingCall(id)
	rows := s.logSvc.list("call", "", "", 10)
	timing := rows[0]["detail"].(map[string]any)["image_timing"].(map[string]any)
	if timing["input_ms"] != float64(12) || timing["upload_ms"] != float64(40) || len(s.callStarts) != 0 {
		t.Fatalf("timing=%v pending=%d", timing, len(s.callStarts))
	}
}
