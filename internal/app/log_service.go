package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type logService struct {
	mu    sync.Mutex
	path  string
	store *Store
}

type logPage struct {
	FirstSeq int64            `json:"first_seq,string,omitempty"`
	LastSeq  int64            `json:"last_seq,string,omitempty"`
	Items    []map[string]any `json:"items"`
	Total    int              `json:"total"`
	Page     int              `json:"page"`
	PageSize int              `json:"page_size"`
}

func (l *logService) listPage(q logQuery, page, pageSize int) (logPage, error) {
	page = max(1, page)
	pageSize = min(200, max(1, pageSize))
	if l.store != nil {
		return l.store.queryLogPage(q, page, pageSize)
	}
	items := l.listFiltered(q.typ, q.startDate, q.endDate, q.status, q.endpoint, q.model, q.search, int(^uint(0)>>1))
	page = min(page, max(1, (len(items)+pageSize-1)/pageSize))
	start := (page - 1) * pageSize
	return logPage{Items: items[start:min(start+pageSize, len(items))], Total: len(items), Page: page, PageSize: pageSize}, nil
}

func (l *logService) listIDs(q logQuery) ([]string, error) {
	if l.store != nil {
		return l.store.queryLogIDs(q)
	}
	items := l.listFiltered(q.typ, q.startDate, q.endDate, q.status, q.endpoint, q.model, q.search, int(^uint(0)>>1))
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, strAny(item["id"], ""))
	}
	return ids, nil
}

func newLogService(dataDir string) *logService {
	path := filepath.Join(dataDir, "logs.jsonl")
	return &logService{path: path}
}

func (l *logService) add(typ, summary string, detail map[string]any) {
	l.addWithID(randID(8), typ, summary, detail)
}

func (l *logService) addWithID(id, typ, summary string, detail map[string]any) {
	item := map[string]any{
		"id":      id,
		"time":    time.Now().Format("2006-01-02 15:04:05"),
		"type":    typ,
		"summary": summary,
		"detail":  detail,
	}
	if l.store != nil {
		data, err := json.Marshal(item)
		if err != nil {
			return
		}
		timeValue := strAny(item["time"], "")
		day := ""
		if len(timeValue) >= 10 {
			day = timeValue[:10]
		}
		outcome := strAny(detail["status"], "")
		endpoint := strAny(detail["endpoint"], "")
		model := strAny(detail["model"], "")
		search := callLogSearch(item)
		request, duration, code := logMetrics(detail)
		stmt := "INSERT INTO app_logs (id,payload,event_time,event_day,log_type,outcome,endpoint,model,search_text,request_id,duration_ms,error_code) VALUES (" + l.store.placeholders(12, 1) + ")"
		if _, err := l.store.db.Exec(stmt, item["id"], string(data), timeValue, day, typ, outcome, endpoint, model, search, request, duration, code); err != nil {
			log.Printf("storage append log: %v", err)
		}
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	data, _ := json.Marshal(item)
	f.Write(data)
	f.Write([]byte{'\n'})
}

type callStart struct {
	started time.Time
	image   *imageTimings
}

func (s *Server) logCallStart(ctx context.Context, id *Identity, endpoint, model, action, requestText string, taskID ...string) string {
	requestID, detail := callLogDetail(ctx, id, endpoint, model, action)
	s.logMu.Lock()
	if s.callStarts == nil {
		s.callStarts = make(map[string]callStart)
	}
	start := callStart{started: time.Now(), image: imageTimingFrom(ctx)}
	s.callStarts[requestID] = start
	s.logMu.Unlock()
	detail["status"] = "started"
	if len(taskID) > 0 && taskID[0] != "" {
		detail["task_id"] = taskID[0]
	}
	if strings.TrimSpace(requestText) != "" {
		if start.image == nil && !imageRequestIDPattern.MatchString(requestID) {
			requestText = truncateText(requestText, 500)
		}
		detail["request_text"] = requestText
	}
	s.logSvc.addWithID(requestID, "call", action+"开始", detail)
	return requestID
}

func callLogDetail(ctx context.Context, id *Identity, endpoint, model, action string) (string, map[string]any) {
	requestID := traceIDFromContext(ctx)
	if requestID == "" { // Direct calls outside the HTTP middleware.
		requestID = newRequestIDForPath(endpoint, time.Now())
	}
	detail := map[string]any{"request_id": requestID, "endpoint": endpoint, "model": model, "action": action}
	if id != nil {
		detail["subject_id"] = id.ID
		detail["role"] = id.Role
		detail["name"] = id.Name
	}
	return requestID, detail
}

func (l *logService) reconcileImageTaskCalls() {
	if l == nil || l.store == nil {
		return
	}
	rows, err := l.store.db.Query("SELECT id, payload FROM app_logs WHERE log_type = 'call' AND outcome = 'started' AND endpoint IN ('/api/image-tasks/generations', '/api/image-tasks/edits')")
	if err != nil {
		log.Printf("storage find image task call: %v", err)
		return
	}
	defer rows.Close()
	calls := make(map[imageTaskKey][]string)
	for rows.Next() {
		var id, payload string
		if err := rows.Scan(&id, &payload); err != nil {
			log.Printf("storage scan image task call: %v", err)
			return
		}
		var item struct {
			Detail struct {
				TaskID    string `json:"task_id"`
				SubjectID string `json:"subject_id"`
			} `json:"detail"`
		}
		if json.Unmarshal([]byte(payload), &item) == nil && item.Detail.TaskID != "" && item.Detail.SubjectID != "" {
			key := imageTaskKey{item.Detail.SubjectID, item.Detail.TaskID}
			calls[key] = append(calls[key], id)
		}
	}
	if err := rows.Err(); err != nil {
		log.Printf("storage read image task calls: %v", err)
	}
	for key, ids := range calls {
		var status, reason string
		var count int
		err := l.store.db.QueryRow("SELECT status,error,succeeded_count FROM app_image_tasks WHERE owner_id="+l.store.bind(1)+" AND id="+l.store.bind(2), key.ownerID, key.id).Scan(&status, &reason, &count)
		if err != nil {
			if err != sql.ErrNoRows {
				log.Printf("storage reconcile image task: %v", err)
			}
			continue
		}
		for _, id := range ids {
			detail := map[string]any{"task_id": key.id, "image_count": count}
			summary := "图片任务失败"
			switch status {
			case "success", "partial_success":
				summary = "图片任务完成"
				detail["status"] = "success"
			case "error", "canceled":
				if reason == "" {
					reason = status
				}
				detail["status"], detail["error"] = "failed", reason
			default:
				continue
			}
			l.finishCall(id, summary, detail)
		}
	}
}

func (s *Server) logCallSuccess(requestID, endpoint, model, action string, extra map[string]any) {
	detail := map[string]any{"request_id": requestID, "endpoint": endpoint, "model": model, "action": action, "status": "success"}
	if duration := s.callDurationMS(requestID, detail); duration >= 0 {
		detail["duration_ms"] = duration
	}
	for k, v := range extra {
		detail[k] = v
	}
	s.logSvc.finishCall(requestID, action+"完成", detail)
}

func (s *Server) logCallFailure(requestID, endpoint, model, action string, err error, extra map[string]any) {
	detail := map[string]any{"request_id": requestID, "endpoint": endpoint, "model": model, "action": action, "status": "failed"}
	if duration := s.callDurationMS(requestID, detail); duration >= 0 {
		detail["duration_ms"] = duration
	}
	if err != nil {
		detail["error"] = sanitizePublicMessage(err.Error())
		logImagePoolFailure(detail, err)
		var timeout *imageTimeoutError
		if errors.As(err, &timeout) {
			detail["error"], detail["message"], detail["error_code"] = timeout.message, imageGatewayTimeoutMessage, timeout.code
		} else if detail["image_timing"] != nil || strings.HasPrefix(endpoint, "/api/image-tasks/") || strings.HasPrefix(endpoint, "/v1/images/") {
			if apiErr := classifyImageGenerationError(err); isImageTextReplyFailure(err) || errors.Is(err, errNoImageGenerated) {
				detail["error"], detail["message"], detail["error_code"] = accountFailureReason(err), apiErr.Message, apiErr.Code
			} else if apiErr.Timeout || isImageUploadLimited(err) || apiErr.Code == "rate_limit_exceeded" || apiErr.Code == "content_policy_violation" {
				detail["error"], detail["message"], detail["error_code"] = apiErr.Message, apiErr.Message, apiErr.Code
			} else if apiErr.Code == "insufficient_quota" {
				// Keep the upstream explanation (including reset time) in error.
				addQuotaLogFields(detail, apiErr)
			}
		}
		var textReply *imageTextReplyError
		if errors.As(err, &textReply) && textReply.message != "" {
			detail["upstream_message"] = sanitizePublicMessage(textReply.message)
		}
	}
	for k, v := range extra {
		detail[k] = v
	}
	s.logSvc.finishCall(requestID, action+"失败", detail)
}

func addQuotaLogFields(detail map[string]any, apiErr v1ErrorDetail) {
	detail["message"] = apiErr.Message
	if strAny(detail["error_code"], "") == "" {
		detail["error_code"] = apiErr.Code
	}
}

// Present old call logs without rewriting their stored IDs or search indexes.
func (p logPage) forDisplay() logPage {
	for _, item := range p.Items {
		if item["type"] != "call" {
			continue
		}
		detail, _ := item["detail"].(map[string]any)
		delete(detail, "call_id")
		if text, ok := detail["request_text"].(string); ok {
			detail["request_text"] = truncateText(text, 500)
		}
		if detail["status"] != "failed" || strAny(detail["message"], "") != "" ||
			!strings.HasPrefix(strAny(detail["endpoint"], ""), "/v1/images/") {
			continue
		}
		if cause := strAny(detail["error"], ""); isImageQuotaMessage(cause) {
			addQuotaLogFields(detail, imageQuotaFailure())
		}
	}
	return p
}

// Recovery uses the original row ID for logs written before ID unification.
func (l *logService) finishCall(logID, summary string, detail map[string]any) {
	if l.store != nil {
		if err := l.store.finishCallLog(logID, summary, detail); err != nil {
			log.Printf("storage finish call: %v", err)
		}
		return
	}
	l.mu.Lock()
	updated := false
	if data, err := os.ReadFile(l.path); err == nil {
		lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
		for i := len(lines) - 1; i >= 0; i-- {
			var item map[string]any
			if json.Unmarshal([]byte(lines[i]), &item) != nil || strAny(item["id"], "") != logID {
				continue
			}
			mergeCallLog(item, summary, detail)
			if payload, err := json.Marshal(item); err == nil {
				lines[i] = string(payload)
				if err := os.WriteFile(l.path, []byte(strings.Join(lines, "\n")+"\n"), 0644); err == nil {
					updated = true
				}
			}
			break
		}
	}
	l.mu.Unlock()
	if !updated {
		l.addWithID(logID, "call", summary, detail)
	}
}

func mergeCallLog(item map[string]any, summary string, detail map[string]any) {
	previous, _ := item["detail"].(map[string]any)
	if previous == nil {
		previous = map[string]any{}
	}
	for key, value := range detail {
		previous[key] = value
	}
	item["detail"] = previous
	item["summary"] = summary
}

func callLogSearch(item map[string]any) string {
	detail, _ := item["detail"].(map[string]any)
	return strings.ToLower(strings.Join([]string{strAny(item["summary"], ""), truncateText(strAny(detail["request_text"], ""), 500), strAny(detail["error"], ""), strAny(detail["request_id"], "")}, " "))
}

func (s *Server) callDurationMS(requestID string, detail map[string]any) int64 {
	if requestID == "" {
		return -1
	}
	s.logMu.Lock()
	start, ok := s.callStarts[requestID]
	delete(s.callStarts, requestID)
	s.logMu.Unlock()
	if !ok {
		return -1
	}
	if start.image != nil {
		return start.image.write(detail)
	}
	return time.Since(start.started).Milliseconds()
}

// The owner of the call defers this guard. Normal completion already consumed
// the timer; an early return or panic must not leave a permanent started row.
func (s *Server) finishPendingCall(requestID string) {
	detail := map[string]any{"request_id": requestID, "status": "failed", "error": "请求未正常结束"}
	if ms := s.callDurationMS(requestID, detail); ms >= 0 {
		detail["duration_ms"] = ms
		s.logSvc.finishCall(requestID, "请求中断", detail)
	}
}

func truncateText(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "..."
}

func (l *logService) list(typ, startDate, endDate string, limit int) []map[string]any {
	return l.listFiltered(typ, startDate, endDate, "", "", "", "", limit)
}

func (l *logService) listFiltered(typ, startDate, endDate, status, endpoint, model, query string, limit int) []map[string]any {
	if limit <= 0 {
		limit = 200
	}
	if l.store != nil {
		items, err := l.store.queryLogs(logQuery{typ: typ, startDate: startDate, endDate: endDate, status: status, endpoint: endpoint, model: model, search: query}, limit)
		if err != nil {
			log.Printf("storage list logs: %v", err)
		}
		return items
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	b, err := os.ReadFile(l.path)
	if err != nil {
		return []map[string]any{}
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	// 从后往前读，取 limit 条
	items := []map[string]any{}
	for i := len(lines) - 1; i >= 0 && len(items) < limit; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		var item map[string]any
		if json.Unmarshal([]byte(line), &item) != nil {
			continue
		}
		t := strings.TrimSpace(strAny(item["time"], ""))
		day := ""
		if len(t) >= 10 {
			day = t[:10]
		}
		if typ != "" && strAny(item["type"], "") != typ {
			continue
		}
		detail, _ := item["detail"].(map[string]any)
		if status != "" && strAny(detail["status"], "") != status {
			continue
		}
		if endpoint != "" && strAny(detail["endpoint"], "") != endpoint {
			continue
		}
		if model != "" && strAny(detail["model"], "") != model {
			continue
		}
		if query != "" {
			blob := callLogSearch(item)
			if !strings.Contains(blob, strings.ToLower(query)) {
				continue
			}
		}
		if startDate != "" && day < startDate {
			continue
		}
		if endDate != "" && day > endDate {
			continue
		}
		if item["id"] == nil || strAny(item["id"], "") == "" {
			item["id"] = randID(8)
		}
		items = append(items, item)
	}
	// 反转恢复时间顺序
	sort.Slice(items, func(i, j int) bool {
		return strAny(items[i]["time"], "") > strAny(items[j]["time"], "")
	})
	return items
}

func (l *logService) delete(ids []string) int {
	if len(ids) == 0 {
		return 0
	}
	if l.store != nil {
		removed := 0
		for len(ids) > 0 {
			args := make([]any, min(500, len(ids)))
			for i := range args {
				args[i] = ids[i]
			}
			ids = ids[len(args):]
			result, err := l.store.db.Exec("DELETE FROM app_logs WHERE id IN ("+l.store.placeholders(len(args), 1)+")", args...)
			if err != nil {
				log.Printf("storage delete log: %v", err)
				continue
			}
			n, _ := result.RowsAffected()
			removed += int(n)
		}
		return removed
	}
	del := map[string]bool{}
	for _, id := range ids {
		del[id] = true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	b, err := os.ReadFile(l.path)
	if err != nil {
		return 0
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	var kept []string
	removed := 0
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var item map[string]any
		if json.Unmarshal([]byte(line), &item) != nil {
			kept = append(kept, line)
			continue
		}
		id := strAny(item["id"], "")
		if del[id] {
			removed++
			continue
		}
		kept = append(kept, line)
	}
	if err := os.WriteFile(l.path, []byte(strings.Join(kept, "\n")+"\n"), 0644); err != nil {
		return 0
	}
	return removed
}

func (s *Server) runMaintenance(ctx context.Context) {
	retentionTicker := time.NewTicker(time.Hour)
	importTicker := time.NewTicker(importStaleAfter / 2)
	defer retentionTicker.Stop()
	defer importTicker.Stop()
	cleanup := func() {
		if err := s.cleanupExpiredData(ctx, time.Now()); err != nil && ctx.Err() == nil {
			log.Printf("定时清理失败: %v", err)
		}
	}
	maintainImports := func(now time.Time) {
		if err := s.store.interruptStaleImports(ctx, now); err != nil && ctx.Err() == nil {
			log.Printf("更新中断导入任务失败: %v", err)
		}
	}
	if ctx.Err() != nil {
		return
	}
	maintainImports(time.Now())
	cleanup()
	for {
		select {
		case <-ctx.Done():
			return
		case <-retentionTicker.C:
			cleanup()
		case now := <-importTicker.C:
			s.pruneJobCaches(now)
			maintainImports(now)
			pruneIdleBrowsers(now)
		}
	}
}

// All three collections use the same local midnight, even across DST changes.
// Read the saved settings once and release the lock before scanning files.
func (s *Server) cleanupExpiredData(ctx context.Context, now time.Time) error {
	s.settingsMu.RLock()
	days := s.cfg.LogRetentionDays
	s.settingsMu.RUnlock()
	if days <= 0 || days > 36500 {
		return nil
	}
	cutoff := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).AddDate(0, 0, 1-days)
	var failures []error
	if err := s.cleanupExpiredLogs(ctx, cutoff); err != nil {
		failures = append(failures, fmt.Errorf("清理过期日志失败: %w", err))
	}
	tasks, err := s.store.deleteExpiredTasks(ctx, cutoff)
	if err != nil {
		failures = append(failures, fmt.Errorf("清理过期图片任务失败: %w", err))
	}
	images, err := s.cleanupOldImages(ctx, cutoff)
	if err != nil {
		failures = append(failures, fmt.Errorf("清理本地图片失败: %w", err))
	}
	if s.logSvc != nil && ctx.Err() == nil {
		if tasks > 0 {
			s.logSvc.add("system", "清理旧图片任务", map[string]any{"removed": tasks, "retention_days": days})
		}
		if images > 0 {
			s.logSvc.add("system", "清理旧图片", map[string]any{"removed": images, "retention_days": days})
		}
	}
	return errors.Join(failures...)
}

func (s *Server) cleanupExpiredLogs(ctx context.Context, cutoff time.Time) error {
	day := cutoff.Format(time.DateOnly)
	for {
		result, err := s.store.db.ExecContext(ctx, "DELETE FROM app_logs WHERE seq IN (SELECT seq FROM app_logs WHERE event_day <> '' AND event_day < "+s.store.bind(1)+" AND outcome <> 'started' ORDER BY event_day,seq LIMIT 500)", day)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n < 500 {
			return err
		}
	}
}
