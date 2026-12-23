package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

var galleryCodec = newStructSQLCodec[GalleryItem]()

func (s *Store) migrateGallery(tx *sql.Tx) error {
	if err := execStatements(tx, "CREATE TABLE IF NOT EXISTS app_gallery ("+strings.Join(galleryCodec.definitions(), ",")+",PRIMARY KEY(id))",
		`CREATE INDEX IF NOT EXISTS app_gallery_feed_idx ON app_gallery(created_at DESC,id DESC)`,
		`CREATE INDEX IF NOT EXISTS app_gallery_image_idx ON app_gallery(image_rel,publisher_id)`,
		`CREATE INDEX IF NOT EXISTS app_gallery_publisher_idx ON app_gallery(publisher_id,created_at DESC,id DESC)`); err != nil {
		return err
	}
	var items []GalleryItem
	if err := s.legacyDocumentTx(tx, "gallery.json", &items); err != nil {
		return err
	}
	for _, it := range items {
		if err := s.insertGallery(tx, it); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) insertGallery(db storeExecer, it GalleryItem) error {
	if it.ID == "" {
		return errors.New("missing gallery item ID")
	}
	values, err := galleryCodec.values(it)
	if err != nil {
		return err
	}
	_, err = db.Exec("INSERT INTO app_gallery ("+galleryCodec.columns()+") VALUES ("+s.placeholders(len(values), 1)+")", values...)
	return err
}

var errGalleryNotOwner = errors.New("只能发布自己的作品")

func (s *Store) publishGallery(ctx context.Context, viewer *Identity, it GalleryItem) (GalleryItem, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return GalleryItem{}, err
	}
	defer tx.Rollback()
	// Lock the indexed image, not the whole gallery. Historical duplicates
	// retain their IDs, and concurrent submissions reuse the newest one.
	query := `SELECT i.owner_id,i.is_edit FROM app_image_index i WHERE i.listed=TRUE AND i.rel=` + s.bind(1)
	if s.backend == "postgres" {
		query += " FOR UPDATE OF i"
	}
	var owner string
	var isEdit bool
	if err = tx.QueryRowContext(ctx, query, it.ImageRel).Scan(&owner, &isEdit); err != nil {
		return GalleryItem{}, err
	}
	if viewer.Role != "admin" && (owner == "" || owner != viewer.ID) {
		return GalleryItem{}, errGalleryNotOwner
	}
	it.PublisherID, it.PublisherName = viewer.ID, viewer.Name
	existing, err := galleryCodec.scan(tx.QueryRowContext(ctx, "SELECT "+galleryCodec.columns()+" FROM app_gallery WHERE image_rel="+s.bind(1)+" AND publisher_id="+s.bind(2)+" ORDER BY created_at DESC,id DESC LIMIT 1", it.ImageRel, viewer.ID))
	if err == nil {
		return existing, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return GalleryItem{}, err
	}
	if isEdit {
		it.IsEdit, it.Prompt = true, ""
	}
	if err = s.insertGallery(tx, it); err != nil {
		return GalleryItem{}, err
	}
	return it, tx.Commit()
}

func (s *Store) galleryRows(ctx context.Context, suffix string, args ...any) ([]GalleryItem, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+galleryCodec.columns()+" FROM app_gallery "+suffix, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []GalleryItem{}
	for rows.Next() {
		it, err := galleryCodec.scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Server) galleryViewer(r *http.Request) *Identity {
	if s.bearer(r) == "" {
		return nil
	}
	token := s.bearer(r)
	if token == s.cfg.AuthKey {
		return &Identity{ID: "admin", Role: "admin"}
	}
	var id Identity
	if s.store.db.QueryRowContext(r.Context(), "SELECT key_id,role FROM app_auth_keys WHERE enabled=TRUE AND key_hash<>'' AND key_hash="+s.store.bind(1), hashKey(token)).Scan(&id.ID, &id.Role) != nil {
		return nil
	}
	return &id
}

func (s *Server) galleryViews(r *http.Request, items []GalleryItem, viewer *Identity) ([]map[string]any, error) {
	entries := map[string]imageStorageEntry{}
	if len(items) > 0 {
		args := make([]any, len(items))
		for i, it := range items {
			args[i] = it.ImageRel
		}
		rows, err := s.store.db.QueryContext(r.Context(), "SELECT "+imageIndexColumns+" FROM app_image_index WHERE rel IN ("+s.store.placeholders(len(args), 1)+")", args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			e, err := scanImageEntry(rows)
			if err != nil {
				return nil, err
			}
			entries[e.Rel] = e
		}
		if err = rows.Err(); err != nil {
			return nil, err
		}
	}
	out := make([]map[string]any, 0, len(items))
	base := s.baseURL(r)
	for _, it := range items {
		url := s.imageURLForEntry(base, it.ImageRel, entries[it.ImageRel])
		out = append(out, map[string]any{"id": it.ID, "image_rel": it.ImageRel, "image_url": url, "url": url, "publisher_name": it.PublisherName, "prompt": it.Prompt, "model": it.Model, "size": it.Size, "width": it.Width, "height": it.Height, "is_edit": it.IsEdit, "created_at": it.CreatedAt, "status": it.Status, "is_mine": viewer != nil && viewer.ID == it.PublisherID})
	}
	return out, nil
}

func (s *Server) handleGalleryFeed(w http.ResponseWriter, r *http.Request) {
	viewer := s.galleryViewer(r)
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit < 1 {
		limit = 20
	}
	limit = min(limit, 100)
	where := "WHERE status IN ('','visible')"
	if viewer != nil && viewer.Role == "admin" && q.Get("include_hidden") == "true" {
		where = "WHERE 1=1"
	}
	var total int
	if err := s.store.db.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM app_gallery "+where).Scan(&total); err != nil {
		writeErr(w, 500, "读取画廊失败")
		return
	}
	var args []any
	if cur := q.Get("cursor"); cur != "" {
		raw, id, ok := strings.Cut(cur, ":")
		ts, err := strconv.ParseInt(raw, 10, 64)
		if !ok || err != nil || id == "" {
			writeErr(w, 400, "无效画廊游标")
			return
		}
		where += " AND (created_at,id)<(" + s.store.placeholders(2, 1) + ")"
		args = append(args, ts, id)
	}
	items, err := s.store.galleryRows(r.Context(), where+" ORDER BY created_at DESC,id DESC LIMIT "+s.store.bind(len(args)+1), append(args, limit+1)...)
	if err != nil {
		writeErr(w, 500, "读取画廊失败")
		return
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		next = fmt.Sprintf("%d:%s", last.CreatedAt, last.ID)
	}
	views, err := s.galleryViews(r, items, viewer)
	if err != nil {
		writeErr(w, 500, "读取画廊图片失败")
		return
	}
	writeJSON(w, 200, map[string]any{"items": views, "total": total, "next_cursor": next})
}

func (s *Server) handleGalleryPublishedBatch(w http.ResponseWriter, r *http.Request) {
	viewer, ok := s.requireIdentity(w, r)
	if !ok {
		return
	}
	var body struct {
		Paths     []string `json:"paths"`
		ImageRels []string `json:"image_rels"`
	}
	if !readBody(w, r, &body) {
		return
	}
	rels := unique(append(body.Paths, body.ImageRels...))
	out := map[string]any{}
	for len(rels) > 0 {
		chunk := rels[:min(200, len(rels))]
		rels = rels[len(chunk):]
		var args []any
		for _, path := range chunk {
			if rel, err := safeImageRel(path); err == nil {
				args = append(args, rel)
				if body.ImageRels == nil {
					out[rel] = false
				}
			}
		}
		if len(args) == 0 {
			continue
		}
		where := "WHERE image_rel IN (" + s.store.placeholders(len(args), 1) + ")"
		if viewer.Role != "admin" {
			args = append(args, viewer.ID)
			where += " AND publisher_id=" + s.store.bind(len(args))
		}
		rows, err := s.store.db.QueryContext(r.Context(), "SELECT image_rel,id,status,publisher_name FROM app_gallery "+where+" ORDER BY created_at,id", args...)
		if err != nil {
			writeErr(w, 500, "读取发布状态失败")
			return
		}
		for rows.Next() {
			var rel, id, status, name string
			if err = rows.Scan(&rel, &id, &status, &name); err != nil {
				rows.Close()
				writeErr(w, 500, "读取发布状态失败")
				return
			}
			if body.ImageRels == nil {
				out[rel] = true
			} else {
				out[rel] = map[string]any{"published": true, "id": id, "status": status, "publisher_name": name}
			}
		}
		if rows.Err() != nil {
			rows.Close()
			writeErr(w, 500, "读取发布状态失败")
			return
		}
		rows.Close()
	}
	writeJSON(w, 200, map[string]any{"items": out})
}

func (s *Server) handleGalleryPublished(w http.ResponseWriter, r *http.Request) {
	viewer, ok := s.requireIdentity(w, r)
	if !ok {
		return
	}
	suffix := ""
	var args []any
	if viewer.Role != "admin" {
		suffix = "WHERE publisher_id=" + s.store.bind(1)
		args = append(args, viewer.ID)
	}
	if r.URL.Query().Has("image_rel") {
		rel, err := safeImageRel(r.URL.Query().Get("image_rel"))
		if err != nil {
			writeErr(w, 400, "无效图片路径")
			return
		}
		if suffix == "" {
			suffix = "WHERE 1=1"
		}
		args = append(args, rel)
		var id, status string
		err = s.store.db.QueryRowContext(r.Context(), "SELECT id,status FROM app_gallery "+suffix+" AND image_rel="+s.store.bind(len(args))+" ORDER BY created_at DESC,id DESC LIMIT 1", args...).Scan(&id, &status)
		if errors.Is(err, sql.ErrNoRows) {
			writeJSON(w, 200, map[string]any{"published": false, "item": nil})
		} else if err != nil {
			writeErr(w, 500, "读取发布状态失败")
		} else {
			writeJSON(w, 200, map[string]any{"published": true, "item": map[string]any{"id": id, "status": status}})
		}
		return
	}
	items, err := s.store.galleryRows(r.Context(), suffix+" ORDER BY created_at DESC,id DESC", args...)
	if err != nil {
		writeErr(w, 500, "读取画廊失败")
		return
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (s *Server) handleGalleryItem(w http.ResponseWriter, r *http.Request) {
	id, action, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/api/gallery/items/"), "/")
	it, err := galleryCodec.scan(s.store.db.QueryRowContext(r.Context(), "SELECT "+galleryCodec.columns()+" FROM app_gallery WHERE id="+s.store.bind(1), id))
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 404, "not found")
		return
	}
	if err != nil {
		writeErr(w, 500, "读取画廊失败")
		return
	}
	if r.Method == http.MethodGet {
		viewer := s.galleryViewer(r)
		if it.Status != "" && it.Status != "visible" && (viewer == nil || viewer.Role != "admin") {
			writeErr(w, 404, "not found")
			return
		}
		views, err := s.galleryViews(r, []GalleryItem{it}, viewer)
		if err != nil {
			writeErr(w, 500, "读取画廊图片失败")
			return
		}
		writeJSON(w, 200, map[string]any{"item": views[0]})
		return
	}
	viewer, ok := s.requireIdentity(w, r)
	if !ok {
		return
	}
	if viewer.Role != "admin" && it.PublisherID != viewer.ID {
		writeErr(w, 403, "只能修改自己发布的作品")
		return
	}
	if r.Method == http.MethodPost && viewer.Role != "admin" {
		writeErr(w, 403, "仅管理员可更改作品可见性")
		return
	}
	var stmt string
	switch {
	case r.Method == http.MethodDelete:
		stmt = "DELETE FROM app_gallery"
	case r.Method == http.MethodPost && action == "hide":
		stmt = "UPDATE app_gallery SET status='hidden'"
	case r.Method == http.MethodPost && action == "unhide":
		stmt = "UPDATE app_gallery SET status='visible'"
	default:
		writeErr(w, 405, "method not allowed")
		return
	}
	res, err := s.store.db.ExecContext(r.Context(), stmt+" WHERE id="+s.store.bind(1)+" AND publisher_id="+s.store.bind(2), id, it.PublisherID)
	if err != nil {
		writeErr(w, 500, "更新画廊失败")
		return
	}
	n, _ := res.RowsAffected()
	writeJSON(w, 200, map[string]any{"ok": n == 1})
}
