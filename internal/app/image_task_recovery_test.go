package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRecoverUnfinishedTasksRejectsUnreadableTaskData(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "data"))
	defer store.Close()
	if _, err := store.db.Exec("INSERT INTO app_image_tasks (owner_id,id,data,status) VALUES (?, ?, ?, 'running')", "admin", "broken", "not json"); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	if err := s.recoverUnfinishedTasks(); err == nil || !strings.Contains(err.Error(), "读取未完成图片任务失败") {
		t.Fatalf("corrupt tasks recovery error = %v", err)
	}
}

func TestNewServerSettlesOrphanedChargedTask(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(`{"auth-key":"test-key"}`), 0600); err != nil {
		t.Fatal(err)
	}
	store := NewStore(filepath.Join(root, "data"))
	if err := store.SaveTasks([]ImageTask{{ID: "pending", OwnerID: "missing-key", Status: "running", ChargedCount: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Shutdown(t.Context())
	tasks := server.store.LoadTasks()
	if len(tasks) != 1 || tasks[0].Status != "error" || !tasks[0].QuotaSettled || tasks[0].ChargedCount != 0 || !strings.Contains(tasks[0].Error, "skipped refund of 1") {
		t.Fatalf("orphan recovery: %+v", tasks)
	}
	if reason, err := server.store.recoverImageTask("missing-key", "pending"); err != nil || reason != "" {
		t.Fatalf("repeated recovery: %q %v", reason, err)
	}
}

func TestRecoverUnfinishedRefundOnce(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	if err := store.SaveAuthKeys([]UserKey{{ID: "owner", ImageTotalUsed: 3}}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveTasks([]ImageTask{{ID: "pending", OwnerID: "owner", Status: "running", ChargedCount: 1}}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	for range 2 {
		if err := s.recoverUnfinishedTasks(); err != nil {
			t.Fatal(err)
		}
	}
	if keys := store.LoadAuthKeys(); len(keys) != 1 || keys[0].ImageTotalUsed != 2 {
		t.Fatal("expected exactly one refund")
	}
}

func TestRecoverUnfinishedAdminTaskWithoutUserKey(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "data"))
	defer store.Close()
	if err := store.SaveTasks([]ImageTask{{ID: "pending", OwnerID: "admin", Status: "running", ChargedCount: 1}}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	if err := s.recoverUnfinishedTasks(); err != nil {
		t.Fatal(err)
	}
	tasks := store.LoadTasks()
	if len(tasks) != 1 || tasks[0].Status != "error" || tasks[0].ChargedCount != 0 || !tasks[0].QuotaSettled {
		t.Fatalf("admin task was not settled: %+v", tasks)
	}
}

func TestRecoverUnfinishedTaskFinishesCallLog(t *testing.T) {
	root := t.TempDir()
	store := NewStore(filepath.Join(root, "data"))
	defer store.Close()
	s := &Server{store: store, logSvc: newLogService(filepath.Join(root, "data")), callStarts: map[string]callStart{}}
	s.logSvc.store = store
	task := ImageTask{ID: "pending", OwnerID: "admin", Status: "running", Mode: "generate", Model: "gpt-image-2", ChargedCount: 1}
	if err := store.SaveTasks([]ImageTask{task}); err != nil {
		t.Fatal(err)
	}
	requestID := s.logCallStart(context.Background(), &Identity{ID: "admin", Role: "admin"}, "/api/image-tasks/generations", task.Model, "文生图任务", "prompt", task.ID)
	if err := s.recoverUnfinishedTasks(); err != nil {
		t.Fatal(err)
	}
	items := s.logSvc.listFiltered("call", "", "", "failed", "", "", "", 10)
	if len(items) != 1 || !expectedImageRequestID.MatchString(requestID) {
		t.Fatalf("recovered call logs = %+v", items)
	}
	assertCallLogRequestID(t, items[0], requestID)
	detail := items[0]["detail"].(map[string]any)
	if detail["task_id"] != task.ID || detail["status"] != "failed" || detail["error"] != "server restarted" || detail["request_text"] != "prompt" {
		t.Fatalf("recovered call detail = %+v", detail)
	}
}

func TestRecoverSettledTaskWithUnfinishedLog(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	s := &Server{store: store, logSvc: &logService{store: store}}
	if err := store.SaveTasks([]ImageTask{{ID: "done", OwnerID: "admin", Status: "success", SucceededCount: 1}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec("INSERT INTO app_image_tasks (owner_id,id,data,status) VALUES ('admin','old','not json','error')"); err != nil {
		t.Fatal(err)
	}
	s.logSvc.addWithID("legacy-row", "call", "图生图任务开始", map[string]any{
		"endpoint": "/api/image-tasks/edits", "status": "started", "task_id": "done", "subject_id": "admin",
		"call_id": "legacy-row", "request_id": "original-request",
	})
	s.logCallStart(t.Context(), &Identity{ID: "admin"}, "/api/image-tasks/edits", "image", "图生图任务", "prompt", "done")
	s.logCallStart(t.Context(), &Identity{ID: "other"}, "/api/image-tasks/edits", "image", "图生图任务", "prompt", "done")
	if err := s.recoverUnfinishedTasks(); err != nil {
		t.Fatal(err)
	}
	if got := s.logSvc.listFiltered("call", "", "", "success", "", "", "", 10); len(got) != 2 {
		t.Fatalf("expected two completed calls, got %v", got)
	}
	page, err := s.logSvc.listPage(logQuery{requestID: "original-request", status: "success"}, 1, 10)
	if err != nil || len(page.Items) != 1 || page.Items[0]["id"] != "legacy-row" {
		t.Fatalf("legacy log lost its request ID or row ID: %+v %v", page, err)
	}
	if got := s.logSvc.listFiltered("call", "", "", "started", "", "", "", 10); len(got) != 1 {
		t.Fatalf("unrelated owner changed: %v", got)
	}
}

func TestCleanupOldTasksReportsStorageFailure(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "data"))
	s := &Server{store: store, cfg: Config{LogRetentionDays: 1}}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.cleanupExpiredData(t.Context(), time.Now()); err == nil || !strings.Contains(err.Error(), "清理过期图片任务失败") {
		t.Fatalf("cleanup error = %v", err)
	}
}
