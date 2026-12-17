package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

func parseTimeAny(value string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return t, nil
	}
	if t, err := time.Parse("2006-01-02 15:04:05", value); err == nil {
		return t, nil
	}
	return time.Time{}, errors.New("invalid time")
}

func parseCSV(value string) []string {
	parts := strings.Split(value, ",")
	out := []string{}
	for _, part := range parts {
		if item := strings.TrimSpace(part); item != "" {
			out = append(out, item)
		}
	}
	return out
}

func (s *Server) handleImageTasks(w http.ResponseWriter, r *http.Request) {
	id, ok := s.requireIdentity(w, r)
	if !ok {
		return
	}
	wanted := parseCSV(r.URL.Query().Get("ids"))
	wantMap := map[string]bool{}
	for _, taskID := range wanted {
		wantMap[taskID] = true
	}
	items := []ImageTask{}
	seen := map[string]bool{}
	tasks, err := s.store.listImageTasks(id.ID, id.Role == "admin", wanted)
	if err != nil {
		writeErr(w, 500, "读取图片任务失败")
		return
	}
	for _, task := range tasks {
		if task.OwnerID != id.ID && id.Role != "admin" {
			continue
		}
		if len(wantMap) > 0 && !wantMap[task.ID] {
			continue
		}
		items = append(items, projectImageTask(task))
		seen[task.ID] = true
	}
	missing := []string{}
	for _, taskID := range wanted {
		if !seen[taskID] {
			missing = append(missing, taskID)
		}
	}
	writeJSON(w, 200, map[string]any{"items": items, "missing_ids": missing})
}

func projectImageTask(task ImageTask) ImageTask {
	requested := max(1, task.RequestedCount)
	if task.Mode == "edit" {
		requested = 1
	}
	task.RequestedCount = requested
	task.SucceededCount = min(requested, max(0, len(task.Data)))
	if isActiveImageTaskStatus(task.Status) {
		task.Terminal = false
		task.PendingCount = max(0, requested-task.SucceededCount)
		task.FailedCount = 0
	} else {
		task.Terminal = true
		task.PendingCount = 0
		task.FailedCount = max(0, requested-task.SucceededCount)
	}
	if !isActiveImageTaskStatus(task.Status) {
		task.StageCode, task.StageLabel = imageTaskStage(task.Status)
		if task.DurationMS > 0 {
			task.ElapsedMS = task.DurationMS
		}
	} else {
		if task.StageCode == "" || task.StageLabel == "" {
			task.StageCode, task.StageLabel = imageTaskStage(task.Status)
		}
		base := task.CreatedAt
		if task.Status == "running" && task.StartedAt != "" {
			base = task.StartedAt
		}
		task.ElapsedMS = maxInt64(0, time.Since(parseTaskCreatedAt(base)).Milliseconds())
	}
	return task
}

type imageTaskKey struct{ ownerID, id string }

func (s *Server) insertTask(t ImageTask) (ImageTask, bool, error) {
	return s.store.insertImageTask(t)
}

func (s *Server) setTaskCancel(ownerID, id string, cancel context.CancelFunc) {
	s.taskMu.Lock()
	defer s.taskMu.Unlock()
	s.taskCancels[imageTaskKey{ownerID, id}] = cancel
}
func (s *Server) popTaskCancel(ownerID, id string) context.CancelFunc {
	s.taskMu.Lock()
	defer s.taskMu.Unlock()
	key := imageTaskKey{ownerID, id}
	cancel := s.taskCancels[key]
	delete(s.taskCancels, key)
	return cancel
}

func (s *Server) taskIsActive(ownerID, id string) bool {
	task, ok, err := s.store.imageTask(ownerID, id)
	return err == nil && ok && isActiveImageTaskStatus(task.Status)
}
func (s *Server) recoverUnfinishedTasks() error {
	tasks, err := s.store.readImageTaskRows(s.store.db, "WHERE status IN ('running','queued','pending') ORDER BY ordinal,owner_id,id")
	if err != nil {
		return fmt.Errorf("读取未完成图片任务失败: %w", err)
	}
	changed := false
	for _, task := range tasks {
		reason, err := s.store.recoverImageTask(task.OwnerID, task.ID)
		if err != nil {
			return fmt.Errorf("恢复图片任务 %s 失败: %w", task.ID, err)
		}
		if reason == "" {
			continue
		}
		changed = true
	}
	// Settlement may have committed just before a crash interrupted logging.
	s.logSvc.reconcileImageTaskCalls()
	if changed {
		if s.logSvc != nil {
			s.logSvc.add("system", "恢复未完成图片任务", map[string]any{"status": "recovered"})
		}
	}
	return nil
}

func (s *Server) cleanupOldTasks() error {
	days := s.cfg.ImageRetentionDays
	if days <= 0 {
		return nil
	}
	cutoff := time.Now().AddDate(0, 0, -days)
	removed, err := s.store.deleteExpiredTasks(cutoff)
	if err != nil {
		return fmt.Errorf("清理过期图片任务失败: %w", err)
	}
	if removed > 0 {
		if s.logSvc != nil {
			s.logSvc.add("system", "清理旧图片任务", map[string]any{"removed": removed, "retention_days": days})
		}
	}
	return nil
}

func (s *Server) updateTaskStatus(ownerID, id, status, errText string, data []map[string]any) (bool, error) {
	return s.store.updateImageTask(ownerID, id, func(task *ImageTask) bool {
		if !isActiveImageTaskStatus(task.Status) {
			return false
		}
		task.Status, task.Error, task.Data = status, errText, data
		task.Terminal = !isActiveImageTaskStatus(status)
		task.StageCode, task.StageLabel = imageTaskStage(status)
		if status == "running" && task.StartedAt == "" {
			task.StartedAt = nowISO()
		}
		task.RequestedCount = max(1, task.RequestedCount)
		task.SucceededCount = min(task.RequestedCount, len(data))
		if task.Terminal {
			task.PendingCount = 0
			task.FailedCount = max(0, task.RequestedCount-task.SucceededCount)
			task.DurationMS = time.Since(parseTaskCreatedAt(task.CreatedAt)).Milliseconds()
			task.ElapsedMS = task.DurationMS
		} else {
			task.PendingCount = max(0, task.RequestedCount-task.SucceededCount)
			task.FailedCount = 0
		}
		task.UpdatedAt = nowISO()
		return true
	})
}

func imageTaskStage(status string) (string, string) {
	switch status {
	case "queued":
		return "queued", "排队中"
	case "running":
		return "running", "生成中"
	case "success":
		return "success", "成功"
	case "partial_success":
		return "partial_success", "部分成功"
	case "canceled":
		return "canceled", "已取消"
	case "error":
		return "error", "失败"
	default:
		return status, status
	}
}

func parseTaskCreatedAt(value string) time.Time {
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return parsed
	}
	return time.Now()
}

func (s *Server) updateTaskProgress(ownerID, id, code, label string) (bool, error) {
	return s.store.updateImageTask(ownerID, id, func(task *ImageTask) bool {
		if !isActiveImageTaskStatus(task.Status) {
			return false
		}
		task.StageCode, task.StageLabel, task.UpdatedAt = code, label, nowISO()
		return true
	})
}

func (s *Server) settleImageTask(task ImageTask, identity *Identity, charged int, status, errText string, data []map[string]any) (bool, error) {
	if identity != nil && identity.Role == "admin" {
		charged = 0
	}
	refund := 0
	if status != "success" {
		refund = charged
	}
	updated, err := s.store.settleImageTaskWithQuota(task.OwnerID, task.ID, status, errText, data, refund)
	if !updated && err == nil && identity != nil && identity.Role != "admin" && charged > 0 {
		err = s.store.refundLegacyTerminalTask(task.OwnerID, task.ID, charged)
	}
	return updated, err
}

func retryImageTaskSettlement(settle func() (bool, error)) (bool, error) {
	var updated bool
	var err error
	for attempt := range 3 {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt*attempt) * 100 * time.Millisecond)
		}
		updated, err = settle()
		if err == nil {
			return updated, nil
		}
	}
	return false, err
}

func (s *Server) imageTaskSettlementConfirmed(task ImageTask, status string, count int) bool {
	if status != "success" && status != "partial_success" {
		return false
	}
	current, ok, err := s.store.imageTask(task.OwnerID, task.ID)
	return err == nil && ok && current.Status == status && current.QuotaSettled && len(current.Data) == count
}

func (s *Server) chargeImageTask(identity *Identity, task ImageTask, n int) (bool, error) {
	if identity == nil {
		return false, errors.New("用户身份不存在")
	}
	return s.store.chargeImageTask(identity.ID, task.ID, n, identity.Role == "admin")
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func (s *Server) saveImageTaskResults(ctx context.Context, baseURL, prompt string, results []upstreamImageResult) ([]map[string]any, []string, error) {
	data := make([]map[string]any, 0, len(results))
	rels := make([]string, 0, len(results))
	for _, result := range results {
		if err := ctx.Err(); err != nil {
			return data, rels, err
		}
		rel, _, err := s.saveImageWithBaseURL(ctx, baseURL, result.Bytes)
		if err != nil {
			return data, rels, err
		}
		rels = append(rels, rel)
		data = append(data, map[string]any{
			"image_rel":      rel,
			"url":            "/images/" + rel,
			"revised_prompt": firstNonEmpty(result.RevisedPrompt, prompt),
		})
	}
	return data, rels, nil
}

// A task deadline is a failure. Keep the original stage when the pool
// already identified it, even if the parent deadline has also elapsed.
func imageTaskInterruption(ctx context.Context, cause error, saving bool) (string, error) {
	switch ctx.Err() {
	case context.Canceled:
		return "canceled", errors.New("canceled")
	case context.DeadlineExceeded:
		if !errors.Is(cause, context.DeadlineExceeded) {
			cause = ctx.Err()
		}
		if saving {
			return "error", imageDeadline(cause, "image_storage_timeout", "保存生成图片")
		}
		return "error", imageDeadline(cause, "image_generation_timeout", "生图任务执行")
	}
	return "", nil
}

func collectImageTaskGenerations(ctx context.Context, count int, generate func(context.Context) ([]upstreamImageResult, error)) ([]upstreamImageResult, error) {
	results := make([]upstreamImageResult, 0, count)
	var firstErr error
	for range count {
		if err := ctx.Err(); err != nil {
			return results, imageDeadline(err, "image_generation_timeout", "批量生图")
		}
		items, err := generate(ctx)
		if err == nil && len(items) == 0 {
			err = errNoImageGenerated
		}
		if err != nil {
			if ctx.Err() != nil {
				if errors.Is(err, ctx.Err()) {
					return results, imageDeadline(err, "image_generation_timeout", "批量生图")
				}
				return results, imageDeadline(ctx.Err(), "image_generation_timeout", "批量生图")
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		results = append(results, items[0])
	}
	return results, firstErr
}

func isActiveImageTaskStatus(status string) bool {
	return status == "running" || status == "queued" || status == "pending"
}
func (s *Server) handleImageTaskGeneration(w http.ResponseWriter, r *http.Request) {
	id, ok := s.requireIdentity(w, r)
	if !ok {
		return
	}
	var b struct {
		ClientTaskID string `json:"client_task_id"`
		Prompt       string `json:"prompt"`
		Model        string `json:"model"`
		N            int    `json:"n"`
		Size         string `json:"size"`
		Resolution   string `json:"resolution"`
		Quality      string `json:"quality"`
	}
	if !readBody(w, r, &b) {
		return
	}
	if b.N < 1 {
		b.N = 1
	}
	if b.N > 4 {
		b.N = 4
	}
	t := ImageTask{ID: firstNonEmpty(strings.TrimSpace(b.ClientTaskID), randID(8)), OwnerID: id.ID, Status: "queued", Terminal: false, Mode: "generate", Model: b.Model, Size: b.Size, Resolution: b.Resolution, Quality: b.Quality, RequestedCount: b.N, PendingCount: b.N, StageCode: "queued", StageLabel: "排队中", CreatedAt: nowISO(), UpdatedAt: nowISO()}
	existing, created, runner, err := s.admitImageTask(t)
	if err != nil {
		writeImageTaskAdmissionError(w, err)
		return
	}
	if !created {
		writeJSON(w, http.StatusOK, projectImageTask(existing))
		return
	}
	reserved := true
	defer func() {
		if reserved {
			runner.release()
		}
	}()
	r = timedImageRequest(r)
	callID := s.logCallStart(r.Context(), id, "/api/image-tasks/generations", b.Model, "文生图任务", b.Prompt, t.ID)
	defer func() {
		if reserved {
			s.finishPendingCall(callID)
		}
	}()
	if err := s.checkContent(b.Prompt); err != nil {
		t.Status = "error"
		t.Error = err.Error()
		s.logCallFailure(callID, "/api/image-tasks/generations", b.Model, "文生图任务", err, nil)
		if _, updateErr := s.updateTaskStatus(id.ID, t.ID, t.Status, t.Error, nil); updateErr != nil {
			writeErr(w, http.StatusInternalServerError, "更新图片任务失败")
			return
		}
		t = projectImageTask(t)
		writeJSON(w, 200, t)
		return
	}
	charged, chargeErr := s.chargeImageTask(id, t, b.N)
	if chargeErr != nil {
		t.Status, t.Error = "error", "扣除画图额度失败："+chargeErr.Error()
		s.logCallFailure(callID, "/api/image-tasks/generations", b.Model, "文生图任务", errors.New(t.Error), nil)
		if _, err := s.updateTaskStatus(id.ID, t.ID, t.Status, t.Error, nil); err != nil {
			writeErr(w, http.StatusInternalServerError, "更新图片任务失败")
			return
		}
		t = projectImageTask(t)
		writeJSON(w, http.StatusInternalServerError, t)
		return
	}
	if !charged {
		t.Status = "error"
		t.Error = "画图额度不足"
		s.logCallFailure(callID, "/api/image-tasks/generations", b.Model, "文生图任务", errors.New(t.Error), nil)
		if _, err := s.updateTaskStatus(id.ID, t.ID, t.Status, t.Error, nil); err != nil {
			writeErr(w, http.StatusInternalServerError, "更新图片任务失败")
			return
		}
		t = projectImageTask(t)
		writeJSON(w, 200, t)
		return
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	s.setTaskCancel(id.ID, t.ID, cancel)
	if !s.taskIsActive(id.ID, t.ID) {
		if stop := s.popTaskCancel(id.ID, t.ID); stop != nil {
			stop()
		}
		_, _ = s.settleImageTask(t, id, b.N, "canceled", "canceled", nil)
		s.logCallFailure(callID, "/api/image-tasks/generations", b.Model, "文生图任务", errors.New("canceled"), nil)
		t.Status, t.Error = "canceled", "canceled"
		t = projectImageTask(t)
		writeJSON(w, http.StatusOK, t)
		return
	}
	var settled atomic.Bool
	baseURL := s.baseURL(r)
	settle := func(status, errText string, data []map[string]any) (bool, error) {
		if !settled.CompareAndSwap(false, true) {
			return false, nil
		}
		charged := b.N
		if status == "partial_success" {
			charged = max(0, b.N-len(data))
		}
		updated, err := retryImageTaskSettlement(func() (bool, error) {
			return s.settleImageTask(t, id, charged, status, errText, data)
		})
		if err != nil {
			settled.Store(false)
		} else if !updated {
			updated = s.imageTaskSettlementConfirmed(t, status, len(data))
		}
		return updated, err
	}
	onDiscard := func(reason error) {
		cancel()
		s.popTaskCancel(t.OwnerID, t.ID)
		if settled.Load() {
			return
		}
		status := "error"
		if errors.Is(reason, context.Canceled) {
			status = "canceled"
		}
		if _, err := settle(status, reason.Error(), nil); err != nil {
			reason = errors.Join(reason, err)
		}
		s.logCallFailure(callID, "/api/image-tasks/generations", b.Model, "文生图任务", reason, map[string]any{"task_id": t.ID})
	}
	job := imageTaskJob{key: imageTaskKey{t.OwnerID, t.ID}, onDiscard: onDiscard, run: func() {
		task, identity := t, id
		defer s.finishPendingCall(callID)
		defer s.popTaskCancel(task.OwnerID, task.ID)
		defer cancel()
		if updated, err := s.updateTaskStatus(task.OwnerID, task.ID, "running", "", nil); err != nil || !updated {
			if err != nil {
				settle("error", err.Error(), nil)
			} else {
				err = errors.New("canceled")
				settle("canceled", "canceled", nil)
			}
			s.logCallFailure(callID, "/api/image-tasks/generations", b.Model, "文生图任务", err, nil)
			return
		}
		_, _ = s.updateTaskProgress(task.OwnerID, task.ID, "generating", "上游生成中")
		runCtx := ctx
		generated, generationErr := collectImageTaskGenerations(runCtx, b.N, func(ctx context.Context) ([]upstreamImageResult, error) {
			return s.generateImageWithPool(ctx, appendImageQualityPrompt(b.Prompt, b.Quality), b.Model, b.Size, b.Resolution, nil)
		})
		if status, err := imageTaskInterruption(runCtx, generationErr, false); err != nil {
			settle(status, err.Error(), nil)
			s.logCallFailure(callID, "/api/image-tasks/generations", b.Model, "文生图任务", err, map[string]any{"task_id": task.ID})
			return
		}
		if len(generated) == 0 {
			if generationErr == nil {
				generationErr = errNoImageGenerated
			}
			settle("error", generationErr.Error(), nil)
			s.logCallFailure(callID, "/api/image-tasks/generations", b.Model, "文生图任务", generationErr, map[string]any{"task_id": task.ID})
			return
		}
		_, _ = s.updateTaskProgress(task.OwnerID, task.ID, "saving", "保存图片")
		data, rels, saveErr := s.saveImageTaskResults(runCtx, baseURL, b.Prompt, generated)
		if status, err := imageTaskInterruption(runCtx, saveErr, true); err != nil {
			settle(status, err.Error(), nil)
			s.logCallFailure(callID, "/api/image-tasks/generations", b.Model, "文生图任务", err, map[string]any{"task_id": task.ID})
			return
		}
		resultErr := errors.Join(generationErr, saveErr)
		if len(data) == 0 {
			if resultErr == nil {
				resultErr = errNoImageGenerated
			}
			settle("error", resultErr.Error(), nil)
			s.logCallFailure(callID, "/api/image-tasks/generations", b.Model, "文生图任务", resultErr, map[string]any{"task_id": task.ID})
			return
		}
		status, errText := "success", ""
		logFields := map[string]any{"task_id": task.ID, "image_count": len(data), "n": b.N}
		if len(data) < b.N {
			status = "partial_success"
			logFields["status"] = status
			logFields["failed_count"] = b.N - len(data)
			if resultErr != nil {
				errText = resultErr.Error()
				logFields["error"] = errText
			}
		}
		if updated, err := settle(status, errText, data); err != nil {
			s.logCallFailure(callID, "/api/image-tasks/generations", b.Model, "文生图任务", err, map[string]any{"task_id": task.ID, "image_count": len(data)})
		} else if updated {
			for _, rel := range rels {
				s.recordOwner(identity, rel)
				s.recordPrompt(rel, b.Prompt, false)
			}
			s.logCallSuccess(callID, "/api/image-tasks/generations", b.Model, "文生图任务", logFields)
		} else {
			s.logCallFailure(callID, "/api/image-tasks/generations", b.Model, "文生图任务", errors.New("task result discarded after cancellation"), map[string]any{"task_id": task.ID})
		}
	}}
	if !runner.submit(job) {
		onDiscard(errors.New("image task runner is closed"))
		writeErr(w, http.StatusServiceUnavailable, "后台图片任务已关闭")
		return
	}
	reserved = false
	if !s.taskIsActive(t.OwnerID, t.ID) {
		cancel()
		runner.cancelQueued(job.key)
	}
	writeJSON(w, 200, t)
}
func (s *Server) handleImageTaskEdit(w http.ResponseWriter, r *http.Request) {
	id, ok := s.requireIdentity(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxImageInputBytes+(8<<20))
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeErr(w, http.StatusRequestEntityTooLarge, "图片编辑请求过大")
			return
		}
		writeErr(w, http.StatusBadRequest, "无效的图片编辑表单")
		return
	}
	defer r.MultipartForm.RemoveAll()
	prompt := r.FormValue("prompt")
	model := r.FormValue("model")
	quality := r.FormValue("quality")
	if model == "" {
		model = "gpt-image-2"
	}
	t := ImageTask{ID: firstNonEmpty(strings.TrimSpace(r.FormValue("client_task_id")), randID(8)), OwnerID: id.ID, Status: "queued", Terminal: false, Mode: "edit", Model: model, Size: r.FormValue("size"), Resolution: r.FormValue("resolution"), Quality: quality, RequestedCount: 1, PendingCount: 1, StageCode: "queued", StageLabel: "排队中", CreatedAt: nowISO(), UpdatedAt: nowISO()}
	existing, created, runner, err := s.admitImageTask(t)
	if err != nil {
		writeImageTaskAdmissionError(w, err)
		return
	}
	if !created {
		writeJSON(w, http.StatusOK, projectImageTask(existing))
		return
	}
	reserved := true
	defer func() {
		if reserved {
			runner.release()
		}
	}()
	r = timedImageRequest(r)
	callID := s.logCallStart(r.Context(), id, "/api/image-tasks/edits", model, "图生图任务", prompt, t.ID)
	defer func() {
		if reserved {
			s.finishPendingCall(callID)
		}
	}()
	if err := s.checkContent(prompt); err != nil {
		t.Status = "error"
		t.Error = err.Error()
		s.logCallFailure(callID, "/api/image-tasks/edits", model, "图生图任务", err, nil)
		if _, updateErr := s.updateTaskStatus(id.ID, t.ID, t.Status, t.Error, nil); updateErr != nil {
			writeErr(w, http.StatusInternalServerError, "更新图片任务失败")
			return
		}
		t = projectImageTask(t)
		writeJSON(w, 200, t)
		return
	}
	charged, chargeErr := s.chargeImageTask(id, t, 1)
	if chargeErr != nil {
		t.Status, t.Error = "error", "扣除画图额度失败："+chargeErr.Error()
		s.logCallFailure(callID, "/api/image-tasks/edits", model, "图生图任务", errors.New(t.Error), nil)
		if _, err := s.updateTaskStatus(id.ID, t.ID, t.Status, t.Error, nil); err != nil {
			writeErr(w, http.StatusInternalServerError, "更新图片任务失败")
			return
		}
		t = projectImageTask(t)
		writeJSON(w, http.StatusInternalServerError, t)
		return
	}
	if !charged {
		t.Status = "error"
		t.Error = "画图额度不足"
		s.logCallFailure(callID, "/api/image-tasks/edits", model, "图生图任务", errors.New(t.Error), nil)
		if _, err := s.updateTaskStatus(id.ID, t.ID, t.Status, t.Error, nil); err != nil {
			writeErr(w, http.StatusInternalServerError, "更新图片任务失败")
			return
		}
		t = projectImageTask(t)
		writeJSON(w, 200, t)
		return
	}
	var inputs []*multipart.FileHeader
	var totalSize int64
	for _, key := range []string{"image", "image[]"} {
		for _, fh := range r.MultipartForm.File[key] {
			if fh.Size > 0 {
				totalSize += fh.Size
				inputs = append(inputs, fh)
			}
		}
	}
	if len(inputs) == 0 || len(inputs) > maxImageInputs || totalSize > maxImageInputBytes {
		reason := "image file is required"
		if len(inputs) > 0 {
			reason = "最多 16 张参考图，总大小不超过 100 MiB"
		}
		s.logCallFailure(callID, "/api/image-tasks/edits", model, "图生图任务", errors.New(reason), nil)
		if _, err := s.settleImageTask(t, id, 1, "error", reason, nil); err != nil {
			writeErr(w, http.StatusInternalServerError, "更新图片任务失败")
			return
		}
		t.Status, t.Error = "error", reason
		t = projectImageTask(t)
		writeJSON(w, 200, t)
		return
	}
	spoolDir, err := spoolImageTaskInputs(s.dataDir, inputs)
	if err != nil {
		s.settleImageTask(t, id, 1, "error", "保存编辑图片失败", nil)
		s.logCallFailure(callID, "/api/image-tasks/edits", model, "图生图任务", errors.New("保存编辑图片失败"), nil)
		writeErr(w, http.StatusInternalServerError, "保存编辑图片失败")
		return
	}
	spoolOwned := true
	defer func() {
		if spoolOwned {
			os.RemoveAll(spoolDir)
		}
	}()
	inputCount := len(inputs)
	inputs = nil
	baseURL := s.baseURL(r)
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	s.setTaskCancel(id.ID, t.ID, cancel)
	if !s.taskIsActive(id.ID, t.ID) {
		if stop := s.popTaskCancel(id.ID, t.ID); stop != nil {
			stop()
		}
		_, _ = s.settleImageTask(t, id, 1, "canceled", "canceled", nil)
		s.logCallFailure(callID, "/api/image-tasks/edits", model, "图生图任务", errors.New("canceled"), nil)
		t.Status, t.Error = "canceled", "canceled"
		t = projectImageTask(t)
		writeJSON(w, http.StatusOK, t)
		return
	}
	var settled atomic.Bool
	settle := func(status, errText string, data []map[string]any) (bool, error) {
		if !settled.CompareAndSwap(false, true) {
			return false, nil
		}
		return s.settleImageTask(t, id, 1, status, errText, data)
	}
	onDiscard := func(reason error) {
		cancel()
		s.popTaskCancel(t.OwnerID, t.ID)
		os.RemoveAll(spoolDir)
		if settled.Load() {
			return
		}
		status := "error"
		if errors.Is(reason, context.Canceled) {
			status = "canceled"
		}
		if _, err := settle(status, reason.Error(), nil); err != nil {
			reason = errors.Join(reason, err)
		}
		s.logCallFailure(callID, "/api/image-tasks/edits", model, "图生图任务", reason, map[string]any{"task_id": t.ID})
	}
	job := imageTaskJob{key: imageTaskKey{t.OwnerID, t.ID}, onDiscard: onDiscard, run: func() {
		task, identity := t, id
		defer s.finishPendingCall(callID)
		defer s.popTaskCancel(task.OwnerID, task.ID)
		defer cancel()
		defer os.RemoveAll(spoolDir)
		if updated, err := s.updateTaskStatus(task.OwnerID, task.ID, "running", "", nil); err != nil || !updated {
			if err != nil {
				settle("error", err.Error(), nil)
			} else {
				err = errors.New("canceled")
				settle("canceled", "canceled", nil)
			}
			s.logCallFailure(callID, "/api/image-tasks/edits", model, "图生图任务", err, nil)
			return
		}
		_, _ = s.updateTaskProgress(task.OwnerID, task.ID, "generating", "上游生成中")
		runCtx := ctx
		generationStart := time.Now()
		items, err := s.generateImageWithInputLoader(runCtx, appendImageQualityPrompt(prompt, task.Quality), model, task.Size, task.Resolution, func() ([][]byte, error) {
			return loadImageTaskInputs(spoolDir, inputCount)
		})
		generationMS := time.Since(generationStart).Milliseconds()
		if status, interrupted := imageTaskInterruption(runCtx, err, false); interrupted != nil {
			settle(status, interrupted.Error(), nil)
			s.logCallFailure(callID, "/api/image-tasks/edits", model, "图生图任务", interrupted, map[string]any{"task_id": task.ID})
			return
		}
		if err == nil && len(items) == 0 {
			err = errors.New("image generation returned no images")
		}
		if err != nil {
			settle("error", err.Error(), nil)
			s.logCallFailure(callID, "/api/image-tasks/edits", model, "图生图任务", err, map[string]any{"task_id": task.ID})
			return
		}
		_, _ = s.updateTaskProgress(task.OwnerID, task.ID, "saving", "保存图片")
		res := items[0]
		saveStart := time.Now()
		rel, _, err := s.saveImageWithBaseURL(runCtx, baseURL, res.Bytes)
		saveMS := time.Since(saveStart).Milliseconds()
		if status, interrupted := imageTaskInterruption(runCtx, err, true); interrupted != nil {
			settle(status, interrupted.Error(), nil)
			s.logCallFailure(callID, "/api/image-tasks/edits", model, "图生图任务", interrupted, map[string]any{"task_id": task.ID})
			return
		}
		if err != nil {
			settle("error", err.Error(), nil)
			s.logCallFailure(callID, "/api/image-tasks/edits", model, "图生图任务", err, map[string]any{"task_id": task.ID})
			return
		}
		data := []map[string]any{{"image_rel": rel, "url": "/images/" + rel, "revised_prompt": firstNonEmpty(res.RevisedPrompt, prompt)}}
		if updated, err := settle("success", "", data); err != nil {
			s.logCallFailure(callID, "/api/image-tasks/edits", model, "图生图任务", err, map[string]any{"task_id": task.ID})
		} else if updated {
			s.recordOwner(identity, rel)
			s.recordPrompt(rel, prompt, true)
			s.logCallSuccess(callID, "/api/image-tasks/edits", model, "图生图任务", map[string]any{"task_id": task.ID, "image_count": len(data), "generation_ms": generationMS, "save_ms": saveMS})
		} else {
			s.logCallFailure(callID, "/api/image-tasks/edits", model, "图生图任务", errors.New("task result discarded after cancellation"), map[string]any{"task_id": task.ID})
		}
	}}
	if !runner.submit(job) {
		onDiscard(errors.New("image task runner is closed"))
		writeErr(w, http.StatusServiceUnavailable, "后台图片任务已关闭")
		return
	}
	reserved = false
	spoolOwned = false
	if !s.taskIsActive(t.OwnerID, t.ID) {
		cancel()
		runner.cancelQueued(job.key)
	}
	writeJSON(w, 200, t)
}
func (s *Server) handleImageTaskCancel(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.requireIdentity(w, r)
	if !ok {
		return
	}
	var b map[string]any
	_ = json.NewDecoder(r.Body).Decode(&b)
	ids := []string{}
	if arr, ok := b["ids"].([]any); ok {
		for _, item := range arr {
			if v := strings.TrimSpace(strAny(item, "")); v != "" {
				ids = append(ids, v)
			}
		}
	}
	if v := strings.TrimSpace(strAny(b["id"], "")); v != "" {
		ids = append(ids, v)
	}
	canceled, canceledKeys, skipped, missing, err := s.store.cancelImageTasks(*identity, ids)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "取消图片任务失败")
		return
	}
	for _, key := range canceledKeys {
		if cancel := s.popTaskCancel(key.ownerID, key.id); cancel != nil {
			cancel()
		}
		s.taskRunner().cancelQueued(key)
	}
	writeJSON(w, 200, map[string]any{"canceled": canceled, "skipped": skipped, "missing_ids": missing})
}

func (s *Server) handleChatStream(w http.ResponseWriter, r *http.Request) {
	id, ok := s.requireIdentity(w, r)
	if !ok {
		return
	}
	var b map[string]any
	_ = json.NewDecoder(r.Body).Decode(&b)
	model := strAny(b["model"], "auto")
	requestText := extractPrompt(b)
	if isImageChatRequest(b) {
		r = timedImageRequest(r)
	}
	callID := s.logCallStart(r.Context(), id, "/api/chat/stream", model, "聊天", requestText)
	defer s.finishPendingCall(callID)
	if isImageChatRequest(b) {
		s.handleChatStreamImage(w, r, id, b, callID)
		return
	}
	if err := s.checkContent(requestText); err != nil {
		s.logCallFailure(callID, "/api/chat/stream", model, "聊天", err, nil)
		writeErr(w, 400, err.Error())
		return
	}
	if !s.consumeChat(id, 1) {
		s.logCallFailure(callID, "/api/chat/stream", model, "聊天", errors.New("对话额度不足"), nil)
		writeErr(w, 402, "对话额度不足")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	upstreamCID := ""
	messages, err := s.messagesFromBodyWithFiles(b)
	if err != nil {
		s.refundChat(id, 1)
		s.logCallFailure(callID, "/api/chat/stream", model, "聊天", err, nil)
		writeErr(w, 400, err.Error())
		return
	}
	events, errs := s.streamChatWithRetry(ctx, messages, model, "", "")
	w.Header().Set("Content-Type", "text/event-stream")
	text := ""
	cid := "conv_" + randID(8)
	upstreamMessageID := ""
	currentNode := ""
	var accountID int64
	fileIDs := []string{}
	sedimentIDs := []string{}
	toolInvoked := any(nil)
	turnUseCase := ""
	blocked := false
	for ev := range events {
		if ev.ConversationID != "" {
			upstreamCID = ev.ConversationID
		}
		if ev.MessageID != "" {
			upstreamMessageID = ev.MessageID
		}
		if ev.CurrentNode != "" {
			currentNode = ev.CurrentNode
		}
		if ev.PoolAccountID > 0 {
			accountID = ev.PoolAccountID
		}
		fileIDs = unique(append(fileIDs, ev.FileIDs...))
		sedimentIDs = unique(append(sedimentIDs, ev.SedimentIDs...))
		if ev.ToolInvoked != nil {
			toolInvoked = ev.ToolInvoked
		}
		if ev.TurnUseCase != "" {
			turnUseCase = ev.TurnUseCase
		}
		if ev.Blocked {
			blocked = true
		}
		if ev.Delta == "" {
			continue
		}
		text += ev.Delta
		sse(w, map[string]any{"type": "conversation.delta", "delta": ev.Delta, "text": text, "conversation_id": firstNonEmpty(upstreamCID, cid), "upstream_conversation_id": upstreamCID, "message_id": upstreamMessageID, "current_node": currentNode, "file_ids": fileIDs, "sediment_ids": sedimentIDs, "blocked": ev.Blocked, "tool_invoked": ev.ToolInvoked, "turn_use_case": ev.TurnUseCase, "done": false})
	}
	if err := <-errs; err != nil {
		s.refundChat(id, 1)
		s.logCallFailure(callID, "/api/chat/stream", model, "聊天", err, map[string]any{"stream": true})
		sse(w, map[string]any{"type": "conversation.error", "error": err.Error(), "done": true})
		sseDone(w)
		return
	}
	doneCID := firstNonEmpty(upstreamCID, cid)
	if doneCID != "" && accountID > 0 && (len(fileIDs) > 0 || len(sedimentIDs) > 0 || toolInvoked == true) {
		imageText, ok := s.resolveChatStreamImages(ctx, r, id, accountID, doneCID, fileIDs, sedimentIDs, text, len(extractChatImages(b)) > 0)
		if ok {
			text = imageText
			sse(w, map[string]any{"type": "conversation.delta", "delta": imageText, "text": imageText, "conversation_id": doneCID, "upstream_conversation_id": doneCID, "message_id": upstreamMessageID, "current_node": currentNode, "file_ids": fileIDs, "sediment_ids": sedimentIDs, "blocked": blocked, "tool_invoked": toolInvoked, "turn_use_case": turnUseCase, "done": false})
		}
	}
	s.upsertChatConversationFromStream(id, b, doneCID, upstreamMessageID, currentNode, "", text)
	s.logCallSuccess(callID, "/api/chat/stream", model, "聊天", map[string]any{"stream": true, "output_tokens": approxTokens(text), "file_ids": fileIDs, "sediment_ids": sedimentIDs})
	sse(w, map[string]any{"type": "conversation.done", "text": text, "conversation_id": doneCID, "upstream_conversation_id": doneCID, "message_id": upstreamMessageID, "current_node": currentNode, "file_ids": fileIDs, "sediment_ids": sedimentIDs, "blocked": blocked, "tool_invoked": toolInvoked, "turn_use_case": turnUseCase, "done": true})
	sseDone(w)
}
func (s *Server) resolveChatStreamImages(ctx context.Context, r *http.Request, id *Identity, accountID int64, conversationID string, fileIDs, sedimentIDs []string, fallbackText string, isEdit bool) (string, bool) {
	account, found, err := s.store.AccountByID(accountID)
	if err != nil || !found {
		return fallbackText, false
	}
	client, err := s.newUpstreamClientForAccount(account)
	if err != nil {
		return fallbackText, false
	}
	if len(fileIDs) == 0 && len(sedimentIDs) == 0 && conversationID != "" {
		opts := s.imageGenerationOptions()
		f, sed := client.pollImageIDs(ctx, conversationID, opts.Timeout, opts.PollInterval, opts.PollInitialWait)
		fileIDs = append(fileIDs, f...)
		sedimentIDs = append(sedimentIDs, sed...)
	}
	urls, err := client.resolveImageURLs(ctx, conversationID, fileIDs, sedimentIDs)
	if err != nil || len(urls) == 0 {
		return fallbackText, false
	}
	data := []map[string]any{}
	for _, u := range urls {
		bytes, err := client.download(ctx, u)
		if err != nil {
			continue
		}
		stored, err := s.storeImage(r.Context(), s.baseURL(r), bytes)
		if err != nil {
			continue
		}
		s.recordOwner(id, stored.Rel)
		s.recordPrompt(stored.Rel, fallbackText, isEdit)
		data = append(data, map[string]any{"url": stored.URL, "b64_json": base64.StdEncoding.EncodeToString(stored.Data), "revised_prompt": fallbackText})
	}
	if len(data) == 0 {
		return fallbackText, false
	}
	return buildChatImageMarkdown(data), true
}

func (s *Server) handleChatStreamImage(w http.ResponseWriter, r *http.Request, id *Identity, b map[string]any, callID string) {
	model := strAny(b["model"], "gpt-image-2")
	if !isSupportedImageModel(model) {
		model = "gpt-image-2"
	}
	prompt := extractChatPrompt(b)
	if prompt == "" {
		err := errors.New("prompt is required")
		s.logCallFailure(callID, "/api/chat/stream", model, "聊天", err, nil)
		writeErr(w, 400, err.Error())
		return
	}
	if err := s.checkContent(prompt); err != nil {
		s.logCallFailure(callID, "/api/chat/stream", model, "聊天", err, nil)
		writeErr(w, 400, err.Error())
		return
	}
	if !s.consumeImage(id, 1) {
		s.logCallFailure(callID, "/api/chat/stream", model, "聊天", errors.New("画图额度不足"), nil)
		writeErr(w, 402, "画图额度不足")
		return
	}
	ctx := r.Context()
	w.Header().Set("Content-Type", "text/event-stream")
	items, err := streamImageChatWithKeepalive(ctx, w, 15*time.Second, func() ([]upstreamImageResult, error) {
		return s.generateImageWithPool(ctx, prompt, model, strAny(b["size"], ""), strAny(b["resolution"], ""), extractChatImages(b))
	})
	cid := "conv_" + randID(8)
	if err != nil {
		s.refundImage(id, 1)
		s.logCallFailure(callID, "/api/chat/stream", model, "聊天", err, map[string]any{"image": true})
		sse(w, map[string]any{"type": "conversation.error", "error": err.Error(), "done": true})
		sseDone(w)
		return
	}
	data := []map[string]any{}
	for _, res := range items {
		stored, err := s.storeImage(r.Context(), s.baseURL(r), res.Bytes)
		if err != nil {
			s.refundImage(id, 1)
			sse(w, map[string]any{"type": "conversation.error", "error": err.Error(), "done": true})
			sseDone(w)
			return
		}
		s.recordOwner(id, stored.Rel)
		s.recordPrompt(stored.Rel, prompt, len(extractChatImages(b)) > 0)
		data = append(data, map[string]any{"url": stored.URL, "b64_json": base64.StdEncoding.EncodeToString(stored.Data), "revised_prompt": firstNonEmpty(res.RevisedPrompt, prompt)})
		break
	}
	text := buildChatImageMarkdown(data)
	s.logCallSuccess(callID, "/api/chat/stream", model, "聊天", map[string]any{"image": true, "image_count": len(data)})
	sse(w, map[string]any{"type": "conversation.delta", "delta": text, "text": text, "conversation_id": cid, "done": false})
	sse(w, map[string]any{"type": "conversation.done", "text": text, "conversation_id": cid, "done": true})
	sseDone(w)
}

func streamImageChatWithKeepalive(ctx context.Context, w http.ResponseWriter, interval time.Duration, generate func() ([]upstreamImageResult, error)) ([]upstreamImageResult, error) {
	type result struct {
		items []upstreamImageResult
		err   error
	}
	results := make(chan result, 1)
	fmt.Fprint(w, ": stream-open\n\n")
	flushSSE(w)
	go func() {
		items, err := generate()
		results <- result{items: items, err: err}
	}()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case completed := <-results:
			return completed.items, completed.err
		case <-ticker.C:
			fmt.Fprint(w, ": keep-alive\n\n")
			flushSSE(w)
		}
	}
}

func (s *Server) upsertChatConversationFromStream(id *Identity, b map[string]any, upstreamCID, messageID, currentNode, token, assistantText string) {
	convID := strings.TrimSpace(strAny(b["id"], strAny(b["conversation_local_id"], "")))
	if convID == "" {
		return
	}
	item := map[string]any{}
	for k, v := range b {
		item[k] = v
	}
	item["id"] = convID
	item["owner_id"] = id.ID
	item["upstream_conversation_id"] = upstreamCID
	item["upstream_message_id"] = messageID
	item["current_node"] = currentNode
	item["upstream_account_token"] = token
	item["updated_at"] = nowISO()
	if item["created_at"] == nil || strings.TrimSpace(strAny(item["created_at"], "")) == "" {
		item["created_at"] = nowISO()
	}
	if strings.TrimSpace(strAny(item["title"], "")) == "" {
		item["title"] = truncateText(extractPrompt(b), 40)
	}
	if assistantText != "" {
		item["last_text"] = truncateText(assistantText, 500)
	}
	_ = s.store.UpdateList("chat_conversations.json", func(items []map[string]any) []map[string]any {
		out := []map[string]any{item}
		for _, it := range items {
			if strAny(it["id"], "") != convID {
				out = append(out, it)
			}
		}
		return out
	})
}

func (s *Server) handleChatAccountTypes(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireIdentity(w, r); !ok {
		return
	}
	types := map[string]bool{}
	rows, err := s.store.db.QueryContext(r.Context(), "SELECT DISTINCT type FROM app_account_records")
	if err != nil {
		writeErr(w, 500, "读取账号类型失败")
		return
	}
	defer rows.Close()
	for rows.Next() {
		var plan string
		if rows.Scan(&plan) != nil {
			writeErr(w, 500, "读取账号类型失败")
			return
		}
		types[plan] = true
	}
	arr := []map[string]any{}
	keys := make([]string, 0, len(types))
	for t := range types {
		if t != "" {
			keys = append(keys, t)
		}
	}
	sort.Strings(keys)
	for _, t := range keys {
		arr = append(arr, map[string]any{"type": t, "label": t})
	}
	if len(arr) == 0 {
		arr = []map[string]any{{"type": "free", "label": "free"}}
	}
	writeJSON(w, 200, map[string]any{"items": arr})
}
func (s *Server) handleChatConversations(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.requireIdentity(w, r)
	if !ok {
		return
	}
	if r.Method == http.MethodGet {
		items := []map[string]any{}
		for _, it := range s.store.LoadList("chat_conversations.json") {
			if strAny(it["owner_id"], identity.ID) == identity.ID || identity.Role == "admin" {
				items = append(items, it)
			}
		}
		writeJSON(w, 200, map[string]any{"items": items})
		return
	}
	if r.Method == http.MethodPost {
		var b map[string]any
		if !readBody(w, r, &b) {
			return
		}
		if strings.TrimSpace(strAny(b["id"], "")) == "" {
			b["id"] = "conv_" + randID(8)
		}
		b["owner_id"] = identity.ID
		b["updated_at"] = nowISO()
		if strings.TrimSpace(strAny(b["created_at"], "")) == "" {
			b["created_at"] = nowISO()
		}
		conflict := false
		_ = s.store.UpdateList("chat_conversations.json", func(items []map[string]any) []map[string]any {
			out := []map[string]any{b}
			for _, it := range items {
				if strAny(it["id"], "") == strAny(b["id"], "") {
					owner := strAny(it["owner_id"], "")
					if owner != "" && owner != identity.ID && identity.Role != "admin" {
						conflict = true
						return items
					}
					continue
				}
				out = append(out, it)
			}
			return out
		})
		if conflict {
			writeErr(w, 403, "不能覆盖其他用户的会话")
			return
		}
		writeJSON(w, 200, map[string]any{"item": b})
		return
	}
	writeErr(w, 405, "method not allowed")
}
func (s *Server) handleChatConversationID(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.requireIdentity(w, r)
	if !ok {
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/chat/conversations/")
	items := s.store.LoadList("chat_conversations.json")
	out := []map[string]any{}
	deleted := false
	for _, it := range items {
		owner := strAny(it["owner_id"], "")
		if strAny(it["id"], "") == id && (owner == "" || owner == identity.ID || identity.Role == "admin") {
			deleted = true
			upstreamCID := strings.TrimSpace(strAny(it["upstream_conversation_id"], ""))
			upstreamToken := strings.TrimSpace(strAny(it["upstream_account_token"], ""))
			if upstreamCID != "" && upstreamToken != "" {
				go func(cid, token string) {
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer cancel()
					if c, err := s.newUpstreamClientForAccount(Account{AccessToken: token}); err == nil {
						c.DeleteConversation(ctx, cid)
					}
				}(upstreamCID, upstreamToken)
			}
			continue
		}
		out = append(out, it)
	}
	_ = s.store.SaveList("chat_conversations.json", out)
	writeJSON(w, 200, map[string]any{"ok": deleted})
}

func (s *Server) publicGalleryItem(r *http.Request, it GalleryItem) map[string]any {
	return map[string]any{"id": it.ID, "image_rel": it.ImageRel, "image_url": s.imageURL(s.baseURL(r), it.ImageRel), "url": s.imageURL(s.baseURL(r), it.ImageRel), "publisher_name": it.PublisherName, "prompt": it.Prompt, "model": it.Model, "size": it.Size, "width": it.Width, "height": it.Height, "is_edit": it.IsEdit, "created_at": it.CreatedAt, "status": it.Status}
}
func (s *Server) handleGalleryFeed(w http.ResponseWriter, r *http.Request) {
	items := s.store.LoadGallery()
	out := []map[string]any{}
	for _, it := range items {
		if it.Status == "" || it.Status == "visible" {
			out = append(out, s.publicGalleryItem(r, it))
		}
	}
	writeJSON(w, 200, map[string]any{"items": out, "total": len(out)})
}
func (s *Server) handleGalleryPublish(w http.ResponseWriter, r *http.Request) {
	id, ok := s.requireIdentity(w, r)
	if !ok {
		return
	}
	var b map[string]any
	if !readBody(w, r, &b) {
		return
	}
	rel := relClean(strAny(b["image_rel"], strAny(b["path"], strAny(b["url"], ""))))
	if prefix := s.imageStorageSettings().PublicBaseURL; prefix != "" {
		rel = strings.TrimPrefix(rel, prefix+"/")
	}
	rel = relFromURL(rel)
	var err error
	rel, err = safeImageRel(rel)
	if err != nil {
		writeErr(w, 400, "invalid image_rel")
		return
	}
	it := GalleryItem{ID: randID(8), ImageRel: rel, PublisherID: id.ID, PublisherName: id.Name, Prompt: strAny(b["prompt"], ""), Model: strAny(b["model"], "gpt-image-2"), Size: strAny(b["size"], ""), CreatedAt: time.Now().Unix(), Status: "visible"}
	items := s.store.LoadGallery()
	items = append([]GalleryItem{it}, items...)
	_ = s.store.SaveGallery(items)
	writeJSON(w, 200, map[string]any{"item": s.publicGalleryItem(r, it)})
}
func (s *Server) handleGalleryPublishedBatch(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireIdentity(w, r); !ok {
		return
	}
	var b struct {
		Paths     []string `json:"paths"`
		ImageRels []string `json:"image_rels"`
	}
	_ = json.NewDecoder(r.Body).Decode(&b)
	set := map[string]bool{}
	for _, it := range s.store.LoadGallery() {
		set[it.ImageRel] = true
	}
	res := map[string]bool{}
	for _, p := range append(b.Paths, b.ImageRels...) {
		rel, err := safeImageRel(p)
		if err != nil {
			continue
		}
		res[rel] = set[rel]
	}
	writeJSON(w, 200, map[string]any{"items": res})
}
func (s *Server) handleGalleryPublished(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireIdentity(w, r); !ok {
		return
	}
	writeJSON(w, 200, map[string]any{"items": s.store.LoadGallery()})
}
func (s *Server) handleGalleryItem(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/gallery/items/")
	action := ""
	if strings.Contains(id, "/") {
		parts := strings.SplitN(id, "/", 2)
		id = parts[0]
		action = parts[1]
	}
	items := s.store.LoadGallery()
	idx := -1
	for i, it := range items {
		if it.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		writeErr(w, 404, "not found")
		return
	}
	if r.Method == http.MethodGet {
		writeJSON(w, 200, map[string]any{"item": s.publicGalleryItem(r, items[idx])})
		return
	}
	identity, ok := s.requireIdentity(w, r)
	if !ok {
		return
	}
	if identity.Role != "admin" && items[idx].PublisherID != identity.ID {
		writeErr(w, 403, "只能修改自己发布的 gallery item")
		return
	}
	if r.Method == http.MethodDelete {
		items = append(items[:idx], items[idx+1:]...)
		_ = s.store.SaveGallery(items)
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	if r.Method == http.MethodPost && action == "hide" {
		items[idx].Status = "hidden"
		_ = s.store.SaveGallery(items)
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	if r.Method == http.MethodPost && action == "unhide" {
		items[idx].Status = "visible"
		_ = s.store.SaveGallery(items)
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	writeErr(w, 405, "method not allowed")
}

func (s *Server) handleWeb(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		path := filepath.Join(s.webDist, filepath.Clean(r.URL.Path))
		if st, err := os.Stat(path); err == nil {
			if st.IsDir() {
				path = filepath.Join(path, "index.html")
				st, err = os.Stat(path)
			}
			if err == nil && !st.IsDir() {
				http.ServeFile(w, r, path)
				return
			}
		}
	}
	index := filepath.Join(s.webDist, "index.html")
	if _, err := os.Stat(index); err == nil {
		http.ServeFile(w, r, index)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "service": "chatgpt2api-go", "hint": "web_dist/index.html not found; build frontend to enable SPA"})
}
