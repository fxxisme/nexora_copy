package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

func (s *Store) migrateImageCatalog(tx *sql.Tx) error {
	if err := execStatements(tx, `CREATE INDEX IF NOT EXISTS app_image_created_idx ON app_image_index(created_at DESC,rel DESC)`,
		`CREATE TABLE IF NOT EXISTS app_image_tags(rel TEXT NOT NULL,tag TEXT NOT NULL,position BIGINT NOT NULL,PRIMARY KEY(rel,tag))`,
		`CREATE INDEX IF NOT EXISTS app_image_tag_rel_idx ON app_image_tags(tag,rel)`); err != nil {
		return err
	}
	var tags map[string][]string
	if err := s.legacyDocumentTx(tx, "image_tags.json", &tags); err != nil {
		return err
	}
	for rel, list := range tags {
		if err := s.setImageTagsTx(tx, rel, list); err != nil {
			return err
		}
	}
	// Existing local-only installations may have files with no object-store
	// index. Discover them once, without overwriting any remote storage keys.
	// Keep missing entries and pending upload jobs intact. A later write or
	// successful upload can make them visible without losing their metadata.
	if _, err := tx.Exec(`UPDATE app_image_index SET listed=FALSE WHERE r2=FALSE AND webdav=FALSE`); err != nil {
		return err
	}
	dir := s.path("images")
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	stmt, err := tx.Prepare("INSERT INTO app_image_index (" + imageStorageColumns + ") VALUES (" + s.placeholders(7, 1) + ") ON CONFLICT(rel) DO UPDATE SET listed=TRUE WHERE app_image_index.listed=FALSE")
	if err != nil {
		return err
	}
	defer stmt.Close()
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() || !isImageFile(path) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		_, err = stmt.Exec(filepath.ToSlash(rel), info.Size(), info.ModTime().Format(time.RFC3339), false, false, "", "")
		return err
	})
}

func (s *Store) setImageTagsTx(tx *sql.Tx, rel string, tags []string) error {
	if s.backend == "postgres" {
		if _, err := tx.Exec("SELECT pg_advisory_xact_lock(hashtext($1))", "image-tags:"+rel); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("DELETE FROM app_image_tags WHERE rel="+s.bind(1), rel); err != nil {
		return err
	}
	for pos, tag := range tags {
		if _, err := tx.Exec("INSERT INTO app_image_tags(rel,tag,position) VALUES ("+s.placeholders(3, 1)+") ON CONFLICT(rel,tag) DO NOTHING", rel, tag, pos); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) setImageTags(ctx context.Context, rel string, tags []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.setImageTagsTx(tx, rel, tags); err != nil {
		return err
	}
	return tx.Commit()
}

type imageListFilter struct {
	Owner, Start, End string
	RequestID         string
	Tags              []string
}

func imageFilter(r *http.Request, owner string) imageListFilter {
	query := r.URL.Query()
	if owner == "__admin__" {
		owner = "admin"
	}
	return imageListFilter{Owner: owner, Start: query.Get("start_date"), End: query.Get("end_date"), RequestID: query.Get("request_id"), Tags: query["tag"]}
}

func (s *Store) imageFilterSQL(f imageListFilter) (string, []any, error) {
	query := ` FROM app_image_index i WHERE i.listed=TRUE`
	args := []any{}
	param := func(v any) string { args = append(args, v); return s.bind(len(args)) }
	if f.RequestID != "" {
		query += " AND i.request_id<>'' AND i.request_id=" + param(f.RequestID)
	}
	switch f.Owner {
	case "":
	case "__unowned__":
		query += " AND i.owner_id=''"
	default:
		query += " AND i.owner_id=" + param(f.Owner)
	}
	if f.Start != "" {
		if _, err := time.Parse(time.DateOnly, f.Start); err != nil {
			return "", nil, errors.New("开始日期无效")
		}
		query += " AND i.created_at>=" + param(f.Start)
	}
	if f.End != "" {
		end, err := time.Parse(time.DateOnly, f.End)
		if err != nil {
			return "", nil, errors.New("结束日期无效")
		}
		query += " AND i.created_at<" + param(end.AddDate(0, 0, 1).Format(time.DateOnly))
	}
	if len(f.Tags) > 64 {
		return "", nil, errors.New("筛选标签过多")
	}
	for _, tag := range f.Tags {
		query += " AND EXISTS (SELECT 1 FROM app_image_tags t WHERE t.rel=i.rel AND t.tag=" + param(tag) + ")"
	}
	return query, args, nil
}

func (s *Store) imagePaths(ctx context.Context, f imageListFilter) ([]string, error) {
	where, args, err := s.imageFilterSQL(f)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT i.rel"+where+" ORDER BY i.created_at DESC,i.rel DESC", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	paths := []string{}
	for rows.Next() {
		var rel string
		if err := rows.Scan(&rel); err != nil {
			return nil, err
		}
		paths = append(paths, rel)
	}
	return paths, rows.Err()
}

func (s *Store) pageTags(ctx context.Context, rels []any) (map[string][]string, error) {
	tags := map[string][]string{}
	if len(rels) == 0 {
		return tags, nil
	}
	rows, err := s.db.QueryContext(ctx, "SELECT rel,tag FROM app_image_tags WHERE rel IN ("+s.placeholders(len(rels), 1)+") ORDER BY rel,position", rels...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var rel, tag string
		if err = rows.Scan(&rel, &tag); err != nil {
			return nil, err
		}
		tags[rel] = append(tags[rel], tag)
	}
	return tags, rows.Err()
}

func (s *Server) imagePage(r *http.Request, owner string) (map[string]any, error) {
	defer s.store.monitorDB("images.page", time.Now())
	store := s.store
	where, args, err := store.imageFilterSQL(imageFilter(r, owner))
	if err != nil {
		return nil, err
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	size, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
	if size <= 0 {
		size = 30
	}
	size = min(size, 200)
	for {
		result, missing, err := s.readImagePage(r, where, args, page, size)
		if err != nil || len(missing) == 0 {
			return result, err
		}
		// A file may have disappeared outside the application. Refill the
		// page after excluding those rows, without deleting sync jobs or tags.
		_, err = store.db.ExecContext(r.Context(), `UPDATE app_image_index SET listed=FALSE
 WHERE listed=TRUE AND r2=FALSE AND webdav=FALSE AND rel IN (`+store.placeholders(len(missing), 1)+`)`, missing...)
		if err != nil {
			return nil, err
		}
	}
}

func (s *Server) readImagePage(r *http.Request, where string, args []any, page, size int) (map[string]any, []any, error) {
	ctx, store := r.Context(), s.store
	var total int
	if err := store.db.QueryRowContext(ctx, "SELECT count(*)"+where, args...).Scan(&total); err != nil {
		return nil, nil, err
	}
	page = max(1, min(page, (total+size-1)/size))
	query := "SELECT " + imageIndexColumns + where + " ORDER BY i.created_at DESC,i.rel DESC LIMIT " + store.bind(len(args)+1) + " OFFSET " + store.bind(len(args)+2)
	rows, err := store.db.QueryContext(ctx, query, append(args, size, (page-1)*size)...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	items := []map[string]any{}
	rels := []any{}
	var missing []any
	for rows.Next() {
		e, err := scanImageEntry(rows)
		if err != nil {
			return nil, nil, err
		}
		path, err := s.imagePath(e.Rel)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid indexed image path: %w", err)
		}
		_, statErr := os.Stat(path)
		local := statErr == nil
		if !local && !e.WebDAV && !e.R2 {
			if !errors.Is(statErr, os.ErrNotExist) {
				return nil, nil, statErr
			}
			missing = append(missing, e.Rel)
			continue
		}
		url := s.imageURLForEntry(s.baseURL(r), e.Rel, e)
		items = append(items, map[string]any{"rel": e.Rel, "path": e.Rel, "name": filepath.Base(e.Rel), "request_id": e.RequestID, "image_id": e.ImageID,
			"date": e.CreatedAt[:min(10, len(e.CreatedAt))], "size": e.Size, "url": url, "thumbnail_url": url, "created_at": e.CreatedAt, "owner_id": e.OwnerID, "prompt": "", "storage": imageStorageMode(local, e)})
		rels = append(rels, e.Rel)
	}
	if err = rows.Err(); err != nil {
		return nil, nil, err
	}
	rows.Close()
	if len(missing) > 0 {
		return nil, missing, nil
	}
	if err := store.attachImagePrompts(ctx, items); err != nil {
		return nil, nil, err
	}
	tags, err := store.pageTags(ctx, rels)
	if err != nil {
		return nil, nil, err
	}
	for i, rel := range rels {
		items[i]["tags"] = append([]string{}, tags[rel.(string)]...)
	}
	return map[string]any{"items": items, "page": page, "page_size": size, "total": total, "has_more": page*size < total}, nil, nil
}

func (s *Store) forgetExpiredLocal(rel string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM app_image_index WHERE webdav=FALSE AND r2=FALSE AND NOT EXISTS (SELECT 1 FROM app_image_sync_jobs j WHERE j.rel=app_image_index.rel) AND rel=`+s.bind(1), rel)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 0 {
		if err = s.removeImageReferences(tx, rel); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Tags and publications belong to the image, not to any individual copy.
func (s *Store) removeImageReferences(tx *sql.Tx, rel string) error {
	if _, err := tx.Exec("DELETE FROM app_image_tags WHERE rel="+s.bind(1), rel); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM app_gallery WHERE image_rel="+s.bind(1), rel)
	return err
}
