package app

import (
	"context"
	"errors"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
)

type imageTaskJob struct {
	key       imageTaskKey
	run       func()
	onDiscard func(error)
}
type imageTaskRunner struct {
	mu                    sync.Mutex
	accepted, running     int
	maxRunning, maxQueued int
	queue                 []imageTaskJob
	started, closed       bool
	idle                  chan struct{}
}

var errImageTaskBusy = errors.New("后台图片任务已满或已关闭，请稍后重试")

func newImageTaskRunner() *imageTaskRunner {
	limit := func(name string, fallback, maximum int) int {
		n, err := strconv.Atoi(os.Getenv(name))
		if err != nil || n < 1 {
			return fallback
		}
		return min(n, maximum)
	}
	return &imageTaskRunner{
		maxRunning: limit("CHATGPT2API_IMAGE_TASK_MAX_RUNNING", 8, 256),
		maxQueued:  limit("CHATGPT2API_IMAGE_TASK_MAX_QUEUED", 256, 4096),
	}
}

func (r *imageTaskRunner) reserve() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.accepted >= r.maxRunning+r.maxQueued {
		return false
	}
	if r.accepted == 0 {
		r.idle = make(chan struct{})
	}
	r.accepted++
	return true
}
func (r *imageTaskRunner) release() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.releaseLocked()
}

func (r *imageTaskRunner) releaseLocked() {
	r.accepted--
	if r.accepted == 0 {
		close(r.idle)
	}
}
func (r *imageTaskRunner) submit(job imageTaskJob) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	r.started = true
	if r.running < r.maxRunning {
		r.running++
		go r.work(job)
	} else {
		r.queue = append(r.queue, job)
	}
	return true
}

func (r *imageTaskRunner) work(job imageTaskJob) {
	for {
		r.run(job)
		r.mu.Lock()
		r.releaseLocked()
		if len(r.queue) == 0 {
			r.running--
			r.mu.Unlock()
			return
		}
		job = r.queue[0]
		r.queue[0] = imageTaskJob{}
		r.queue = r.queue[1:]
		r.mu.Unlock()
	}
}

// Cancellation already settled the persisted charge. Remove the job and
// release its files immediately, without waiting behind a long generation.
func (r *imageTaskRunner) cancelQueued(key imageTaskKey) {
	r.mu.Lock()
	for i, job := range r.queue {
		if job.key == key {
			r.queue = slices.Delete(r.queue, i, i+1)
			r.mu.Unlock()
			r.discard(job)
			return
		}
	}
	r.mu.Unlock()
}

func (r *imageTaskRunner) discard(job imageTaskJob) {
	defer r.release()
	if job.onDiscard != nil {
		job.onDiscard(context.Canceled)
	}
}

func (r *imageTaskRunner) run(job imageTaskJob) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("image task panic: %v", recovered)
			if job.onDiscard != nil {
				job.onDiscard(errors.New("image task worker failed"))
			}
		}
	}()
	job.run()
}
func (r *imageTaskRunner) close() {
	r.mu.Lock()
	r.closed = true
	pending := r.queue
	r.queue = nil
	r.mu.Unlock()
	// Never start queued work during shutdown. Reservations keep wait aware of
	// the cleanup, while a slow settlement cannot block cancellation of workers.
	if len(pending) > 0 {
		go func() {
			for i, job := range pending {
				pending[i] = imageTaskJob{}
				r.discard(job)
			}
		}()
	}
}
func (r *imageTaskRunner) wait(ctx context.Context) error {
	r.mu.Lock()
	done := r.idle
	r.mu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (r *imageTaskRunner) status() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return map[string]any{"mode": "goroutine", "accepted": r.accepted, "started": r.started, "closed": r.closed,
		"running": r.running, "queued": len(r.queue), "max_running": r.maxRunning, "max_queued": r.maxQueued}
}
func (s *Server) taskRunner() *imageTaskRunner {
	s.taskRunnerOnce.Do(func() {
		if s.imageTasks == nil {
			s.imageTasks = newImageTaskRunner()
		}
	})
	return s.imageTasks
}
func (s *Server) imageTaskRunnerStatus() map[string]any {
	return s.taskRunner().status()
}
func (s *Server) ShutdownImageTasks(ctx context.Context) error {
	runner := s.taskRunner()
	runner.close()
	s.taskMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.taskCancels))
	for _, cancel := range s.taskCancels {
		cancels = append(cancels, cancel)
	}
	s.taskMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	return runner.wait(ctx)
}
func (s *Server) admitImageTask(task ImageTask) (ImageTask, bool, *imageTaskRunner, error) {
	runner := s.taskRunner()
	if !runner.reserve() {
		existing, ok, err := s.store.imageTask(task.OwnerID, task.ID)
		if err != nil || ok {
			return existing, false, nil, err
		}
		return ImageTask{}, false, nil, errImageTaskBusy
	}
	existing, created, err := s.store.insertImageTask(task)
	if err != nil || !created {
		runner.release()
		return existing, created, nil, err
	}
	return task, true, runner, nil
}

func writeImageTaskAdmissionError(w http.ResponseWriter, err error) {
	if errors.Is(err, errImageTaskBusy) {
		w.Header().Set("Retry-After", "3")
		writeErr(w, http.StatusServiceUnavailable, errImageTaskBusy.Error())
		return
	}
	writeErr(w, http.StatusInternalServerError, "创建图片任务失败")
}

func spoolImageTaskInputs(dir string, inputs []*multipart.FileHeader) (string, error) {
	spoolDir, err := os.MkdirTemp(dir, "image-task-spool-")
	if err != nil {
		return "", err
	}
	for index, file := range inputs {
		name := filepath.Join(spoolDir, strconv.Itoa(index))
		if err := copyImageTaskInput(name, file); err != nil {
			os.RemoveAll(spoolDir)
			return "", err
		}
	}
	return spoolDir, nil
}

func copyImageTaskInput(name string, file *multipart.FileHeader) error {
	src, err := file.Open()
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	n, err := io.Copy(dst, src)
	if err == nil && n != file.Size {
		err = io.ErrUnexpectedEOF
	}
	return errors.Join(err, dst.Close())
}

func loadImageTaskInputs(spoolDir string, count int) ([][]byte, error) {
	inputs := make([][]byte, 0, count)
	for index := range count {
		data, err := os.ReadFile(filepath.Join(spoolDir, strconv.Itoa(index)))
		if err != nil {
			return nil, err
		}
		inputs = append(inputs, data)
	}
	return inputs, nil
}
