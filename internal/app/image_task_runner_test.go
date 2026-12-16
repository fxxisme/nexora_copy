package app

import (
	"bytes"
	"context"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestImageTaskRunnerBoundedFIFO(t *testing.T) {
	r := &imageTaskRunner{maxRunning: 1, maxQueued: 3}
	gate := make(chan struct{})
	var order []int
	for i := range 4 {
		if !r.reserve() || !r.submit(imageTaskJob{
			key: imageTaskKey{"user", fmt.Sprint(i)},
			run: func() { <-gate; order = append(order, i) },
		}) {
			t.Fatalf("unexpected rejection at %d", i)
		}
	}
	if r.reserve() {
		t.Fatal("queue exceeded configured capacity")
	}
	r.cancelQueued(imageTaskKey{"user", "2"})
	if got := r.status(); got["accepted"] != 3 || got["running"] != 1 || got["queued"] != 2 {
		t.Fatalf("after cancel: %v", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.wait(ctx); err != context.Canceled {
		t.Fatalf("wait on busy runner: %v", err)
	}
	close(gate)
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := r.wait(ctx); err != nil || !slices.Equal(order, []int{0, 1, 3}) {
		t.Fatalf("execution order=%v err=%v", order, err)
	}
}

func TestImageTaskRunnerShutdownDiscardsQueue(t *testing.T) {
	r := &imageTaskRunner{maxRunning: 1, maxQueued: 2}
	gate := make(chan struct{})
	if !r.reserve() || !r.submit(imageTaskJob{run: func() { <-gate }}) {
		t.Fatal("failed to occupy worker")
	}
	var ran, discarded atomic.Int32
	for range 2 {
		if !r.reserve() || !r.submit(imageTaskJob{
			run: func() { ran.Add(1) },
			onDiscard: func(err error) {
				if err == context.Canceled {
					discarded.Add(1)
				}
			},
		}) {
			t.Fatal("failed to queue task")
		}
	}
	r.close()
	r.close()
	close(gate)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := r.wait(ctx); err != nil || ran.Load() != 0 || discarded.Load() != 2 || r.status()["accepted"] != 0 {
		t.Fatalf("shutdown: ran=%d discarded=%d status=%v err=%v", ran.Load(), discarded.Load(), r.status(), err)
	}
}

func TestQueuedEditBusyRetryAndRefund(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	defer store.Close()
	if err := store.SaveAuthKeys([]UserKey{{ID: "owner", Role: "user", Enabled: true, KeyHash: hashKey("user-key"), ImageDailyQuota: 4, ImageMonthlyQuota: 4, ImageTotalQuota: 4}}); err != nil {
		t.Fatal(err)
	}
	r := &imageTaskRunner{maxRunning: 1, maxQueued: 1}
	s := &Server{store: store, dataDir: dir, imageTasks: r, cfg: Config{AuthKey: "admin-key"}, logSvc: &logService{store: store}, taskCancels: map[imageTaskKey]context.CancelFunc{}}
	gate := make(chan struct{})
	if !r.reserve() || !r.submit(imageTaskJob{run: func() { <-gate }}) {
		t.Fatal("cannot occupy worker")
	}
	defer func() {
		r.close()
		close(gate)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := r.wait(ctx); err != nil {
			t.Error(err)
		}
	}()
	edit := func(id string) *httptest.ResponseRecorder {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		if err := form.WriteField("client_task_id", id); err != nil {
			t.Fatal(err)
		}
		part, err := form.CreateFormFile("image", "image.png")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(make([]byte, (1<<20)+1)); err != nil {
			t.Fatal(err)
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", "/api/image-tasks/edits", &body)
		req.Header.Set("Authorization", "Bearer user-key")
		req.Header.Set("Content-Type", form.FormDataContentType())
		rec := httptest.NewRecorder()
		s.handleImageTaskEdit(rec, req)
		return rec
	}
	for range 2 {
		if rec := edit("queued"); rec.Code != 200 {
			t.Fatalf("idempotent edit: %d %s", rec.Code, rec.Body)
		}
	}
	if rec := edit("rejected"); rec.Code != 503 || rec.Header().Get("Retry-After") != "3" {
		t.Fatalf("unexpected overload response %d %v", rec.Code, rec.Header())
	}
	check := func(want int) {
		t.Helper()
		files, err := filepath.Glob(filepath.Join(dir, "image-task-spool-*"))
		if err != nil || len(files) != want || len(s.callStarts) != want || len(s.taskCancels) != want ||
			len(store.LoadTasks()) != 1 || store.LoadAuthKeys()[0].ImageTotalUsed != want || r.status()["queued"] != want {
			t.Fatalf("want %d live edits, files=%d timers=%d cancels=%d status=%v err=%v", want, len(files), len(s.callStarts), len(s.taskCancels), r.status(), err)
		}
	}
	check(1)
	req := httptest.NewRequest("POST", "/api/image-tasks/cancel", strings.NewReader(`{"id":"queued"}`))
	req.Header.Set("Authorization", "Bearer user-key")
	rec := httptest.NewRecorder()
	s.handleImageTaskCancel(rec, req)
	if rec.Code != 200 || store.LoadTasks()[0].Status != "canceled" {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
	}
	check(0)
}

func TestImageTaskRunnerStartsEachAdmittedTask(t *testing.T) {
	runner := newImageTaskRunner()
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	for range 2 {
		if !runner.reserve() || !runner.submit(imageTaskJob{run: func() { started <- struct{}{}; <-release }}) {
			t.Fatal("task rejected")
		}
	}
	for range 2 {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("task waited behind another task")
		}
	}
	runner.close()
	if runner.reserve() {
		t.Fatal("accepted task after shutdown")
	}
	close(release)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := runner.wait(ctx); err != nil {
		t.Fatal(err)
	}
	if runner.status()["accepted"] != 0 {
		t.Fatal("task reservation leaked")
	}
}
func TestImageTaskRunnerPanicDiscardsAndReleases(t *testing.T) {
	runner := newImageTaskRunner()
	var discarded atomic.Int32
	if !runner.reserve() || !runner.submit(imageTaskJob{run: func() { panic("test") }, onDiscard: func(error) { discarded.Add(1) }}) {
		t.Fatal("not admitted")
	}
	runner.close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := runner.wait(ctx); err != nil {
		t.Fatal(err)
	}
	if discarded.Load() != 1 || runner.status()["accepted"] != 0 {
		t.Fatal("panic cleanup failed")
	}
}

func TestImageTaskInputSpoolIsPrivateAndRoundTrips(t *testing.T) {
	dir := t.TempDir()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, text := range []string{"first", "second"} {
		part, err := writer.CreateFormFile("image", text+".png")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	form, err := multipart.NewReader(&body, writer.Boundary()).ReadForm(1)
	if err != nil {
		t.Fatal(err)
	}
	defer form.RemoveAll()
	spool, err := spoolImageTaskInputs(dir, form.File["image"])
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(spool)
	info, err := os.Stat(filepath.Join(spool, "0"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("spool permissions = %v, %v", info, err)
	}
	inputs, err := loadImageTaskInputs(spool, 2)
	if err != nil || string(inputs[0]) != "first" || string(inputs[1]) != "second" {
		t.Fatalf("spool round trip = %q, %v", inputs, err)
	}
}

func TestImageTaskSubmissionBeyondTenAndCancellationRefunds(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "data"))
	defer store.Close()
	if err := store.SaveAuthKeys([]UserKey{{ID: "owner", Role: "user", Enabled: true, KeyHash: hashKey("user-key"), ImageDailyQuota: 50, ImageMonthlyQuota: 50, ImageTotalQuota: 50}}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, cfg: Config{AuthKey: "admin-key", SensitiveWords: []string{"blocked"}}, logSvc: &logService{store: store}, taskCancels: map[imageTaskKey]context.CancelFunc{}}
	for _, owner := range []string{"owner", "admin"} {
		for i := range 25 {
			task := ImageTask{ID: fmt.Sprint(i), OwnerID: owner, Status: "queued", CreatedAt: nowISO()}
			if _, created, err := store.insertImageTask(task); err != nil || !created {
				t.Fatalf("admit %s/%d: %v", owner, i, err)
			}
			if owner == "owner" {
				if charged, err := store.chargeImageTask(owner, task.ID, 1, false); err != nil || !charged {
					t.Fatal(err)
				}
			}
		}
	}
	// Validation stops before any upstream request while exercising submission
	// with more than ten active tasks for both administrators and ordinary keys.
	for _, key := range []string{"user-key", "admin-key"} {
		request := httptest.NewRequest(http.MethodPost, "/api/image-tasks/generations", strings.NewReader(`{"client_task_id":"beyond-ten-generation","prompt":"blocked"}`))
		request.Header.Set("Authorization", "Bearer "+key)
		response := httptest.NewRecorder()
		s.handleImageTaskGeneration(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("generation beyond ten rejected for %s: %d %s", key, response.Code, response.Body.String())
		}
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		if err := form.WriteField("client_task_id", "beyond-ten-edit"); err != nil {
			t.Fatal(err)
		}
		if err := form.WriteField("prompt", "blocked"); err != nil {
			t.Fatal(err)
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		request = httptest.NewRequest(http.MethodPost, "/api/image-tasks/edits", &body)
		request.Header.Set("Authorization", "Bearer "+key)
		request.Header.Set("Content-Type", form.FormDataContentType())
		response = httptest.NewRecorder()
		s.handleImageTaskEdit(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("edit beyond ten rejected for %s: %d %s", key, response.Code, response.Body.String())
		}
	}
	if len(store.LoadTasks()) != 54 || store.LoadAuthKeys()[0].ImageTotalUsed != 25 {
		t.Fatal("new submissions were not persisted or validation altered charges")
	}
	request := httptest.NewRequest(http.MethodPost, "/api/image-tasks/cancel", strings.NewReader(`{"id":"0"}`))
	request.Header.Set("Authorization", "Bearer user-key")
	response := httptest.NewRecorder()
	s.handleImageTaskCancel(response, request)
	if response.Code != 200 || store.LoadAuthKeys()[0].ImageTotalUsed != 24 {
		t.Fatalf("cancel did not refund: %d %s", response.Code, response.Body.String())
	}
	if updated, err := store.settleImageTaskWithQuota("owner", "0", "success", "", nil, 1); err != nil || updated || store.LoadAuthKeys()[0].ImageTotalUsed != 24 {
		t.Fatal("late completion altered canceled charge")
	}
}
