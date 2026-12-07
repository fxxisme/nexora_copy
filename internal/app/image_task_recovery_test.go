package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRecoverUnfinishedTasksRejectsUnreadableTaskData(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "data"))
	defer store.Close()
	if _, err := store.db.Exec("INSERT INTO app_documents (name, payload) VALUES (?, ?)", "image_tasks.json", "not json"); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	if err := s.recoverUnfinishedTasks(); err == nil || !strings.Contains(err.Error(), "读取未完成图片任务失败") {
		t.Fatalf("corrupt tasks recovery error = %v", err)
	}
}

func TestNewServerFailsWhenChargedTaskCannotRecover(t *testing.T) {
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
	if err == nil || server != nil || !strings.Contains(err.Error(), "user key not found") {
		t.Fatalf("startup recovery: server=%v err=%v", server, err)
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
	s := &Server{store: store, logSvc: newLogService(filepath.Join(root, "data")), callStarts: map[string]time.Time{}}
	s.logSvc.store = store
	task := ImageTask{ID: "pending", OwnerID: "admin", Status: "running", Mode: "generate", Model: "gpt-image-2", ChargedCount: 1}
	if err := store.SaveTasks([]ImageTask{task}); err != nil {
		t.Fatal(err)
	}
	callID := s.logCallStart(&Identity{ID: "admin", Role: "admin"}, "/api/image-tasks/generations", task.Model, "文生图任务", "prompt", task.ID)
	if err := s.recoverUnfinishedTasks(); err != nil {
		t.Fatal(err)
	}
	items := s.logSvc.listFiltered("call", "", "", "failed", "", "", "", 10)
	if len(items) != 1 || items[0]["id"] != callID {
		t.Fatalf("recovered call logs = %+v", items)
	}
	detail := items[0]["detail"].(map[string]any)
	if detail["task_id"] != task.ID || detail["status"] != "failed" || detail["error"] != "server restarted" || detail["request_text"] != "prompt" {
		t.Fatalf("recovered call detail = %+v", detail)
	}
}

func TestCleanupOldTasksReportsStorageFailure(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "data"))
	s := &Server{store: store, cfg: Config{ImageRetentionDays: 1}}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.cleanupOldTasks(); err == nil || !strings.Contains(err.Error(), "清理过期图片任务失败") {
		t.Fatalf("cleanup error = %v", err)
	}
}
