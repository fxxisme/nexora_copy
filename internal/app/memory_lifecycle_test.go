package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestSSEConsumerStopsBeforeBufferedTail(t *testing.T) {
	// A producer left blocked on the second event would deadlock this bubble.
	synctest.Test(t, func(t *testing.T) {
		for event := range parseSSE(strings.NewReader("data: first\ndata: second\n\ndata: [DONE]\n\n")) {
			if event != "first\nsecond" {
				t.Fatalf("unexpected multiline event: %q", event)
			}
			break
		}
	})
	if events := slices.Collect(parseSSE(strings.NewReader("data: one\n\ndata: two"))); !slices.Equal(events, []string{"one", "two"}) {
		t.Fatalf("unterminated final event lost: %q", events)
	}
}

func TestServerShutdownReleasesBackgroundWorkers(t *testing.T) {
	t.Setenv("STORAGE_BACKEND", "sqlite")
	t.Setenv("DATABASE_URL", "")
	t.Setenv("CHATGPT2API_AUTH_KEY", "test-key")
	for range 3 {
		s, err := NewServer(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		err = s.Shutdown(ctx)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-s.backgroundDone:
		default:
			t.Fatal("background workers still active after shutdown")
		}
		if s.store.db.Ping() == nil || s.taskRunner().reserve() {
			t.Fatal("store or runner still open after shutdown")
		}
	}
}

func TestEarlyResponsesFinishCallTimersAndLogs(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	s := &Server{store: store, logSvc: &logService{store: store}, cfg: Config{AuthKey: "admin-key"}}
	if err := store.SaveAuthKeys([]UserKey{{ID: "limited", KeyHash: hashKey("limited-key"), Enabled: true, Role: "user"}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path, body string
		handle     http.HandlerFunc
		want       int
	}{
		{"/api/image-tasks/generations", `{"client_task_id":"no-quota","prompt":"p"}`, s.handleImageTaskGeneration, 200},
		{"/api/chat/stream", `{"messages":[{"role":"user","content":"hello"}]}`, s.handleChatStream, 402},
		{"/v1/chat/completions", `{"model":"auto","messages":[{"role":"user","content":"hello"}]}`, s.handleV1ChatCompletions, 429},
		{"/v1/messages", `{"model":"auto","messages":[{"role":"user","content":"hello"}]}`, s.handleV1Messages, 429},
		{"/v1/responses", `{"model":"auto","input":"hello"}`, s.handleV1Responses, 429},
		{"/v1/responses", `{"model":"auto","input":"hello","tools":[{"type":"image_generation"}]}`, s.handleV1Responses, 429},
	} {
		req := httptest.NewRequest("POST", tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer limited-key")
		rec := httptest.NewRecorder()
		tc.handle(rec, req)
		if rec.Code != tc.want || len(s.callStarts) != 0 {
			t.Fatalf("%s: status=%d timers=%d", tc.path, rec.Code, len(s.callStarts))
		}
	}
	callID := s.logCallStart(context.Background(), nil, "/interrupted", "", "中断", "")
	s.finishPendingCall(callID)
	var pending int
	if err := store.db.QueryRow("SELECT COUNT(*) FROM app_logs WHERE outcome='started'").Scan(&pending); err != nil || pending != 0 || len(s.callStarts) != 0 {
		t.Fatalf("pending logs=%d timers=%d err=%v", pending, len(s.callStarts), err)
	}
}

func TestJobCachePruningKeepsRunningAndRecent(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Hour)
	s := &Server{}
	s.codexAuthJobs.items = map[string]*codexAuthBatchProgress{
		"expired": {Done: true, updatedAt: old},
		"running": {updatedAt: old},
		"recent":  {Done: true, updatedAt: now},
	}
	for _, jobs := range []*accountRefreshJobs{&s.accountRefreshJobs, &s.accountRepairJobs} {
		jobs.items = map[string]*accountRefreshProgress{
			"expired": {Done: true, updatedAt: old},
			"running": {updatedAt: old},
			"recent":  {Done: true, updatedAt: now},
		}
	}
	s.pruneJobCaches(now)
	if items := s.codexAuthJobs.items; len(items) != 2 || items["running"] == nil || items["recent"] == nil {
		t.Fatal("unexpected auth batch eviction")
	}
	for _, jobs := range []*accountRefreshJobs{&s.accountRefreshJobs, &s.accountRepairJobs} {
		if len(jobs.items) != 2 || jobs.items["running"] == nil || jobs.items["recent"] == nil {
			t.Fatal("unexpected account progress eviction")
		}
	}
}

func TestBrowserCacheBoundAndIdleCleanup(t *testing.T) {
	CloseSentinelSolvers()
	defer CloseSentinelSolvers()
	var held []*browserSentinelSolver
	defer func() {
		for _, solver := range held {
			solver.release()
		}
	}()
	for i := range maxBrowserSolvers {
		solver, err := (&browserSentinelSolver{userAgent: fmt.Sprint(i)}).acquire()
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, solver)
	}
	extra := &browserSentinelSolver{userAgent: "extra"}
	if solver, err := extra.acquire(); err == nil {
		solver.release()
		t.Fatal("exceeded capacity while all entries were in use")
	}
	closed := 0
	held[0].cancelPage = func() { closed++ }
	held[0].release()
	held = held[1:]
	solver, err := extra.acquire()
	if err != nil {
		t.Fatal(err)
	}
	solver.cancelPage = func() { closed++ }
	solver.release()
	if closed != 1 {
		t.Fatal("capacity eviction did not release the idle entry")
	}
	pruneIdleBrowsers(time.Now().Add(browserSolverIdle))
	if closed != 2 || len(sentinelSolvers.items) != len(held) {
		t.Fatal("idle cleanup left a resource open or evicted an active entry")
	}
}
