package app

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type storedImage struct {
	Rel  string
	URL  string
	Data []byte
}

func (s *Server) saveImage(r *http.Request, data []byte) (string, string, error) {
	return s.saveImageWithBaseURL(r.Context(), s.baseURL(r), data)
}

func (s *Server) saveImageWithBaseURL(ctx context.Context, baseURL string, data []byte) (string, string, error) {
	stored, err := s.storeImage(ctx, baseURL, data)
	return stored.Rel, stored.URL, err
}

func writeStoredImageFile(ctx context.Context, path string, data []byte, staged bool) error {
	defer imageBreakdown(ctx, "store_write_ms")()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	if !staged {
		return os.WriteFile(path, data, 0644)
	}
	tmp := path + ".tmp"
	defer os.Remove(tmp)
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Inline results match the immediately available copy. Dual storage compresses
// only the remote copy, after the local file and its sync job are durable.
func (s *Server) storeImage(ctx context.Context, baseURL string, data []byte) (storedImage, error) {
	return s.storeImageResult(ctx, baseURL, upstreamImageResult{Bytes: data})
}

func newGeneratedImageEntry(ctx context.Context, result upstreamImageResult) imageStorageEntry {
	now := time.Now()
	requestID := traceIDFromContext(ctx)
	base := requestID
	// Text streams may unexpectedly return images after sending their headers.
	// Keep their original trace for lookup, but never use an arbitrary ID as a path.
	if !imageRequestIDPattern.MatchString(base) {
		base = newImageRequestID(now)
	}
	imageID := fmt.Sprintf("task_%s-%d", base, max(1, result.outputNumber))
	return imageStorageEntry{
		RequestID: firstNonEmpty(requestID, base), ImageID: imageID,
		Rel:  imageID + imageFileExtension(result.Bytes),
		Size: int64(len(result.Bytes)), CreatedAt: now.Format(time.RFC3339),
	}
}

func (s *Server) storeImageResult(ctx context.Context, baseURL string, result upstreamImageResult) (storedImage, error) {
	return s.storeOwnedImageResult(ctx, baseURL, result, nil, false)
}

func (s *Server) storeOwnedImageResult(ctx context.Context, baseURL string, result upstreamImageResult, id *Identity, isEdit bool) (storedImage, error) {
	defer imageStage(ctx, "store_ms")()
	data := result.Bytes
	entry := newGeneratedImageEntry(ctx, result)
	if id != nil {
		entry.OwnerID = id.ID
	}
	entry.IsEdit = isEdit
	rel := entry.Rel
	settings := s.imageStorageSettings()
	if s.imageSyncWake != nil && (settings.Mode == "both" || settings.Mode == "r2_both" ||
		settings.Mode == "local" && settings.CompressGeneratedBeforeUpload && generatedPNG(data)) {
		return s.queueStoredImage(ctx, settings, baseURL, entry, data)
	}
	data, err := settings.prepareGeneratedImage(ctx, data, result.preparedPNG)
	if err != nil {
		return storedImage{}, imageDeadline(err, "image_storage_timeout", "压缩生成图片")
	}
	webdav := settings.Mode == "webdav" || settings.Mode == "both"
	r2 := settings.Mode == "r2" || settings.Mode == "r2_both"
	if settings.Mode == "local" || settings.Mode == "both" || settings.Mode == "r2_both" {
		path := filepath.Join(s.imagesDir, rel)
		if err := writeStoredImageFile(ctx, path, data, false); err != nil {
			return storedImage{}, err
		}
	}
	if webdav || r2 {
		put := settings.put
		if r2 {
			put = settings.r2Put
		}
		endRemote := imageBreakdown(ctx, "store_remote_ms")
		err := put(ctx, rel, data)
		endRemote()
		if err != nil {
			return storedImage{}, imageDeadline(err, "image_storage_timeout", "保存生成图片")
		}
	}
	entry.Size, entry.WebDAV, entry.R2 = int64(len(data)), webdav, r2
	if r2 {
		entry.R2Key = settings.r2Key(rel)
	}
	endIndex := imageBreakdown(ctx, "store_index_ms")
	err = s.updateImageIndex(rel, &entry)
	endIndex()
	if err != nil {
		return storedImage{}, err
	}
	return storedImage{Rel: rel, URL: s.imageURLForEntry(baseURL, rel, entry), Data: data}, nil
}

func (s *Server) cleanupOldImages(ctx context.Context, cutoff time.Time) (int, error) {
	if s.imagesDir == "" {
		return 0, nil
	}
	pending, err := s.store.pendingImageSyncPaths(ctx)
	if err != nil {
		return 0, err
	}
	var dirs []string
	removed := 0
	var firstErr error
	err = filepath.WalkDir(s.imagesDir, func(path string, d os.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if !os.IsNotExist(err) && firstErr == nil {
				firstErr = err
			}
			return nil
		}
		if d.IsDir() {
			if path != s.imagesDir {
				dirs = append(dirs, path)
			}
			return nil
		}
		if !d.Type().IsRegular() || !isImageFile(path) {
			return nil
		}
		rel, err := filepath.Rel(s.imagesDir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if pending[rel] {
			return nil
		}
		st, err := d.Info()
		if err != nil {
			if !os.IsNotExist(err) && firstErr == nil {
				firstErr = err
			}
			return nil
		}
		if !st.ModTime().Before(cutoff) {
			return nil
		}
		unlock, err := s.imageSyncLocks.acquire(ctx, rel)
		if err != nil {
			return err
		}
		defer unlock()
		if err := os.Remove(path); err != nil {
			if !os.IsNotExist(err) && firstErr == nil {
				firstErr = err
			}
			return nil
		}
		removed++
		if err := s.store.forgetExpiredLocal(rel); err != nil && firstErr == nil {
			firstErr = err
		}
		return nil
	})
	if err != nil {
		return removed, err
	}
	// WalkDir visits parents first; reverse the list to remove empty directories.
	for i := len(dirs) - 1; i >= 0; i-- {
		if ctx.Err() != nil {
			return removed, ctx.Err()
		}
		_ = os.Remove(dirs[i])
	}
	return removed, firstErr
}

func relFromURL(u string) string {
	if i := strings.Index(u, "/images/"); i >= 0 {
		return relClean(u[i+8:])
	}
	return relClean(u)
}

func safeImageRel(value string) (string, error) {
	rel := relClean(value)
	if rel == "" {
		return "", fmt.Errorf("image path is required")
	}
	if filepath.IsAbs(rel) {
		return "", fmt.Errorf("invalid image path")
	}
	cleaned := filepath.ToSlash(filepath.Clean(filepath.FromSlash(rel)))
	if cleaned == "." || cleaned == "" || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("invalid image path")
	}
	return cleaned, nil
}

func (s *Server) imagePath(rel string) (string, error) {
	cleaned, err := safeImageRel(rel)
	if err != nil {
		return "", err
	}
	base := filepath.Clean(s.imagesDir)
	target := filepath.Clean(filepath.Join(base, filepath.FromSlash(cleaned)))
	if target != base && !strings.HasPrefix(target, base+string(os.PathSeparator)) {
		return "", fmt.Errorf("invalid image path")
	}
	return target, nil
}

func (s *Server) listImages(r *http.Request, owner string) map[string]any {
	result, err := s.imagePage(r, owner)
	if err != nil {
		log.Printf("list images: %v", err)
		return map[string]any{"items": []map[string]any{}}
	}
	return result
}
func (s *Server) writeImagePage(w http.ResponseWriter, r *http.Request, owner string) {
	f := imageFilter(r, owner)
	if _, _, err := s.store.imageFilterSQL(f); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if r.URL.Path == "/api/images" && r.URL.Query().Get("paths_only") == "true" {
		paths, err := s.store.imagePaths(r.Context(), f)
		if err != nil {
			writeErr(w, 500, "读取图片路径失败")
			return
		}
		writeJSON(w, 200, map[string]any{"paths": paths})
		return
	}
	result, err := s.imagePage(r, owner)
	if err != nil {
		log.Printf("list images: %v", err)
		writeErr(w, 500, "读取图片失败")
		return
	}
	writeJSON(w, 200, result)
}

func imageStorageMode(local bool, entry imageStorageEntry) string {
	if local && entry.R2 {
		return "r2_both"
	}
	if entry.R2 {
		return "r2"
	}
	if local && entry.WebDAV {
		return "both"
	}
	if entry.WebDAV {
		return "webdav"
	}
	return "local"
}
func (s *Server) handleImages(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	s.writeImagePage(w, r, r.URL.Query().Get("owner"))
}
func (s *Server) handleMyImages(w http.ResponseWriter, r *http.Request) {
	id, ok := s.requireIdentity(w, r)
	if !ok {
		return
	}
	owner := id.ID
	if id.Role == "admin" {
		owner = "admin"
	}
	s.writeImagePage(w, r, owner)
}
func (s *Server) handleImageOwners(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	rows, err := s.store.db.QueryContext(r.Context(), `SELECT owner_id,COUNT(*) FROM app_image_index WHERE listed=TRUE GROUP BY owner_id`)
	if err != nil {
		writeErr(w, 500, "读取图片归属失败")
		return
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var owner string
		var count int
		if err = rows.Scan(&owner, &count); err != nil {
			writeErr(w, 500, "读取图片归属失败")
			return
		}
		counts[owner] += count
	}
	if rows.Err() != nil {
		writeErr(w, 500, "读取图片归属失败")
		return
	}
	rows.Close()
	items := []map[string]any{{"id": "__admin__", "name": "管理员", "deleted": false, "count": counts["admin"]}, {"id": "__unowned__", "name": "未归属", "deleted": false, "count": counts[""]}}
	users, err := s.store.db.QueryContext(r.Context(), `SELECT key_id,name FROM app_auth_keys WHERE role='user' ORDER BY ordinal,key_id`)
	if err != nil {
		writeErr(w, 500, "读取用户失败")
		return
	}
	defer users.Close()
	for users.Next() {
		var id, name string
		if err = users.Scan(&id, &name); err != nil {
			writeErr(w, 500, "读取用户失败")
			return
		}
		items = append(items, map[string]any{"id": id, "name": name, "deleted": false, "count": counts[id]})
	}
	if users.Err() != nil {
		writeErr(w, 500, "读取用户失败")
		return
	}
	writeJSON(w, 200, map[string]any{"items": items})
}
func (s *Server) handleImageDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := s.requireIdentity(w, r)
	if !ok {
		return
	}
	var b struct {
		Paths []string `json:"paths"`
	}
	if !readBody(w, r, &b) {
		return
	}
	removed := 0
	for _, p := range b.Paths {
		rel, err := safeImageRel(p)
		if err != nil {
			continue
		}
		if id.Role != "admin" {
			var owned bool
			err := s.store.db.QueryRowContext(r.Context(), "SELECT EXISTS(SELECT 1 FROM app_image_index WHERE rel="+s.store.bind(1)+" AND owner_id="+s.store.bind(2)+")", rel, id.ID).Scan(&owned)
			if err != nil {
				writeErr(w, 500, "读取图片归属失败")
				return
			}
			if !owned {
				continue
			}
		}
		path, err := s.imagePath(rel)
		if err != nil {
			continue
		}
		_, localErr := os.Stat(path)
		entry, err := s.store.imageEntry(rel)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		if os.IsNotExist(localErr) && !entry.WebDAV && !entry.R2 {
			continue
		}
		if err := s.deleteStoredImage(r.Context(), rel); err == nil {
			removed++

		} else {
			writeErr(w, http.StatusBadGateway, err.Error())
			return
		}
	}
	writeJSON(w, 200, map[string]any{"removed": removed})
}
func (s *Server) handleImageDownload(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	var b struct {
		Paths []string `json:"paths"`
	}
	_ = json.NewDecoder(r.Body).Decode(&b)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, p := range b.Paths {
		rel, err := safeImageRel(p)
		if err != nil {
			continue
		}
		data, err := s.readStoredImage(r.Context(), rel)
		if err != nil {
			if !os.IsNotExist(err) {
				http.Error(w, "image storage unavailable", http.StatusBadGateway)
				return
			}
			continue
		}
		f, _ := zw.Create(filepath.Base(rel))
		_, _ = f.Write(data)
	}
	_ = zw.Close()
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename=images.zip")
	_, _ = w.Write(buf.Bytes())
}
func (s *Server) handleImageDownloadSingle(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	rel, err := safeImageRel(strings.TrimPrefix(r.URL.Path, "/api/images/download/"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	data, err := s.readStoredImage(r.Context(), rel)
	if err != nil {
		if os.IsNotExist(err) {
			http.NotFound(w, r)
		} else {
			http.Error(w, "image storage unavailable", http.StatusBadGateway)
		}
		return
	}
	w.Header().Set("Content-Disposition", "attachment; filename="+filepath.Base(rel))
	http.ServeContent(w, r, filepath.Base(rel), time.Time{}, bytes.NewReader(data))
}
func (s *Server) handleThumbnail(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, "/image-thumbnails/")
	s.serveStoredImage(w, r, rel)
}
func (s *Server) handleImageTags(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if r.Method == http.MethodGet {
		rows, err := s.store.db.QueryContext(r.Context(), "SELECT DISTINCT tag FROM app_image_tags ORDER BY tag")
		if err != nil {
			writeErr(w, 500, "读取标签失败")
			return
		}
		defer rows.Close()
		arr := []string{}
		for rows.Next() {
			var tag string
			if err := rows.Scan(&tag); err != nil {
				writeErr(w, 500, "读取标签失败")
				return
			}
			arr = append(arr, tag)
		}
		if rows.Err() != nil {
			writeErr(w, 500, "读取标签失败")
			return
		}
		writeJSON(w, 200, map[string]any{"tags": arr})
		return
	}
	if r.Method == http.MethodPost {
		var b struct {
			Path string   `json:"path"`
			Tags []string `json:"tags"`
		}
		if !readBody(w, r, &b) {
			return
		}
		rel, err := safeImageRel(b.Path)
		if err != nil {
			writeErr(w, 400, "无效图片路径")
			return
		}
		b.Tags = unique(b.Tags)
		if err = s.store.setImageTags(r.Context(), rel, b.Tags); err != nil {
			writeErr(w, 500, "保存标签失败")
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "tags": b.Tags})
		return
	}
	writeErr(w, 405, "method not allowed")
}
func (s *Server) handleImageTagDelete(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	tag, _ := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/api/images/tags/"))
	res, err := s.store.db.ExecContext(r.Context(), "DELETE FROM app_image_tags WHERE tag="+s.store.bind(1), tag)
	if err != nil {
		writeErr(w, 500, "删除标签失败")
		return
	}
	n, err := res.RowsAffected()
	if err != nil {
		writeErr(w, 500, "删除标签失败")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "removed_from": n})
}
