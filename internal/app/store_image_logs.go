package app

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
)

// Match the caller as well as the request. Never infer ownership from a log.
type imageLogKey struct{ request, owner string }

func (k imageLogKey) valid() bool { return k.request != "" && k.owner != "" }

// Batch the lookup after pagination: a multi-image request is still one log,
// and removing a log leaves the indexed files and their permissions intact.
func (s *Store) attachImagePrompts(ctx context.Context, items []map[string]any) error {
	byCall := make(map[imageLogKey][]map[string]any)
	var ids []any
	for _, item := range items {
		item["has_log"] = false
		key := imageLogKey{strAny(item["request_id"], ""), strAny(item["owner_id"], "")}
		if !key.valid() {
			continue
		}
		if len(byCall[key]) == 0 {
			ids = append(ids, key.request)
		}
		byCall[key] = append(byCall[key], item)
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT request_id,payload FROM app_logs
		WHERE request_id<>'' AND log_type='call' AND request_id IN (`+s.placeholders(len(ids), 1)+`) ORDER BY seq DESC`, ids...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var request string
		var raw []byte
		if err := rows.Scan(&request, &raw); err != nil {
			return err
		}
		var log struct {
			Detail struct {
				Owner  string `json:"subject_id"`
				Prompt string `json:"request_text"`
			} `json:"detail"`
		}
		if json.Unmarshal(raw, &log) != nil {
			continue
		}
		key := imageLogKey{request, log.Detail.Owner}
		for _, item := range byCall[key] {
			item["has_log"] = true
			item["prompt"] = log.Detail.Prompt
		}
		delete(byCall, key)
	}
	return rows.Err()
}

func (s *Server) writeLogPage(w http.ResponseWriter, r *http.Request, page logPage) {
	if s.store != nil {
		if err := s.attachLogImages(r, page.Items); err != nil {
			writeErr(w, http.StatusInternalServerError, "读取日志关联图片失败")
			return
		}
	}
	writeJSON(w, http.StatusOK, page.forDisplay())
}

// Resolve URLs from the current storage location, never from a saved URL.
func (s *Server) attachLogImages(r *http.Request, items []map[string]any) error {
	byCall := make(map[imageLogKey][]map[string]any)
	var ids []any
	for _, item := range items {
		if item["type"] != "call" {
			continue
		}
		detail, _ := item["detail"].(map[string]any)
		key := imageLogKey{strAny(detail["request_id"], ""), strAny(detail["subject_id"], "")}
		if !key.valid() {
			continue
		}
		delete(detail, "urls")
		if len(byCall[key]) == 0 {
			ids = append(ids, key.request)
		}
		byCall[key] = append(byCall[key], detail)
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := s.store.db.QueryContext(r.Context(), "SELECT "+imageIndexColumns+` FROM app_image_index
		WHERE listed=TRUE AND request_id<>'' AND request_id IN (`+s.store.placeholders(len(ids), 1)+`) ORDER BY request_id,length(image_id),image_id,rel`, ids...)
	if err != nil {
		return err
	}
	defer rows.Close()
	base := s.baseURL(r)
	for rows.Next() {
		entry, err := scanImageEntry(rows)
		if err != nil {
			return err
		}
		details := byCall[imageLogKey{entry.RequestID, entry.OwnerID}]
		if len(details) == 0 {
			continue
		}
		if !entry.R2 && !entry.WebDAV {
			path, err := s.imagePath(entry.Rel)
			if err != nil {
				continue
			}
			if _, err := os.Stat(path); err != nil {
				continue
			}
		}
		url := s.imageURLForEntry(base, entry.Rel, entry)
		for _, detail := range details {
			urls, _ := detail["urls"].([]string)
			detail["urls"] = append(urls, url)
		}
	}
	return rows.Err()
}
