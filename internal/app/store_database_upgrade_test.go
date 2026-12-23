package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func databaseBackends(t *testing.T, test func(*testing.T, string, string)) {
	t.Helper()
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			dsn := ""
			if backend == "postgres" {
				dsn = postgresTestSchema(t)
			}
			test(t, backend, dsn)
		})
	}
}
func upgradedStore(t *testing.T, dir, backend, dsn string) *Store {
	t.Helper()
	store, err := openStore(dir, backend, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestDatabaseDropsImportHistoryOnUpgrade(t *testing.T) {
	databaseBackends(t, func(t *testing.T, backend, dsn string) {
		dir := t.TempDir()
		store := upgradedStore(t, dir, backend, dsn)
		email := "imported@example.com"
		if err := store.SaveAccounts([]Account{{Email: &email, AccessToken: "fixture"}}); err != nil {
			t.Fatal(err)
		}
		tx, err := store.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := execStatements(tx,
			`DELETE FROM app_migrations WHERE name='drop_import_history_v1'`,
			`CREATE TABLE app_import_jobs (id TEXT PRIMARY KEY)`,
			`CREATE TABLE app_import_failures (job_id TEXT REFERENCES app_import_jobs(id) ON DELETE CASCADE)`,
			`INSERT INTO app_import_jobs VALUES ('old')`,
			`INSERT INTO app_import_failures VALUES ('old')`,
		); err != nil {
			t.Fatal(err)
		}
		if err := store.startImportProgress(tx, accountRefreshProgress{ID: "current", Total: 1}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		store = upgradedStore(t, dir, backend, dsn)
		query := `SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('app_import_jobs','app_import_failures')`
		if backend == "postgres" {
			query = `SELECT count(*) FROM information_schema.tables WHERE table_schema=current_schema() AND table_name IN ('app_import_jobs','app_import_failures')`
		}
		var remaining int
		if err := store.db.QueryRow(query).Scan(&remaining); err != nil || remaining != 0 {
			t.Fatalf("legacy import tables remaining: %d, error: %v", remaining, err)
		}
		if _, found, err := store.AccountByEmail(email); err != nil || !found {
			t.Fatal("imported account missing after upgrade", err)
		}
		if p, err := store.loadImportProgress(t.Context(), "current"); err != nil || p.Done || p.Total != 1 {
			t.Fatal("active progress missing after upgrade", err)
		}
	})
}

func TestDatabaseKeyIsolationAndRollover(t *testing.T) {
	databaseBackends(t, func(t *testing.T, backend, dsn string) {
		store := upgradedStore(t, t.TempDir(), backend, dsn)
		server := &Server{store: store}
		k := UserKey{ID: "a", KeyHash: hashKey("sample-a"), Enabled: true, ImageDailyQuota: 7, ImageMonthlyQuota: 7, ImageTotalQuota: 50, ImageDailyUsed: 8, ImageMonthlyUsed: 8, ImageTotalUsed: 8, ImageDailyResetAt: "2001-01-01", ImageMonthlyResetAt: "2001-01"}
		b := k
		b.ID = "b"
		b.KeyHash = hashKey("sample-b")
		if err := store.SaveAuthKeys([]UserKey{k, b}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.mutateAuthKey("b", func(v *UserKey) bool { v.KeyHash = k.KeyHash; return true }); !errors.Is(err, errDuplicateKey) {
			t.Fatalf("duplicate hash accepted: %v", err)
		}
		if backend == "postgres" {
			tx, err := store.db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err = tx.Exec(`SELECT key_id FROM app_auth_keys WHERE key_id='a' FOR UPDATE`); err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(`SELECT name FROM app_collection_locks WHERE name='auth_keys' FOR UPDATE`); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			if key, err := store.authenticateKey(ctx, b.KeyHash); err != nil || key.ID != "b" {
				t.Fatalf("other user blocked: %v", err)
			}
			done := make(chan bool, 1)
			go func() { done <- server.consumeQuota("b", 1, true) }()
			select {
			case ok := <-done:
				if !ok {
					t.Fatal("unrelated debit failed")
				}
			case <-ctx.Done():
				t.Fatal("unrelated debit blocked")
			}
			tx.Rollback()
			if stats := store.databaseDiagnostics(t.Context()); stats["db_lock_stats_available"] != true {
				t.Fatalf("lock monitoring unavailable: %v", stats)
			}
		}
		if _, _, err := store.insertImageTask(ImageTask{OwnerID: "a", ID: "rollover", Status: "running", CreatedAt: nowISO()}); err != nil {
			t.Fatal(err)
		}
		if ok, err := store.chargeImageTask("a", "rollover", 1, false); err != nil || !ok {
			t.Fatalf("rollover: %v", err)
		}
		var successes atomic.Int32
		var wg sync.WaitGroup
		for range 25 {
			wg.Go(func() {
				if server.consumeQuota("a", 1, true) {
					successes.Add(1)
				}
			})
		}
		wg.Wait()
		if successes.Load() != 6 {
			t.Fatalf("expected six remaining slots, got %d", successes.Load())
		}
		row, err := store.authKey(t.Context(), "a")
		if err != nil || row.ImageDailyUsed != 7 || row.ImageMonthlyUsed != 7 || row.ImageTotalUsed != 15 {
			t.Fatal("rollover or concurrent quota was incorrect")
		}
		if _, _, err := store.mutateAuthKey("a", func(k *UserKey) bool { k.Enabled = false; return true }); err != nil {
			t.Fatal(err)
		}
		if _, err = store.authenticateKey(t.Context(), k.KeyHash); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("disabled key authenticated")
		}
	})
}

func TestDatabaseDocumentsArchiveAndConversations(t *testing.T) {
	databaseBackends(t, func(t *testing.T, backend, dsn string) {
		dir := t.TempDir()
		docs := map[string]string{"chat_conversations.json": `[{"id":"abc","owner_id":"a","title":"original","messages":[{"text":"hello"}],"upstream_account_token":"obsolete","model":"test"}]`, "register.json": `{"keep":true}`, "auth_keys.json": `[{"id":"legacy","image_total_used":9}]`, "accounts.json": `[{"access_token":"fixture","quota":2}]`}
		for name, raw := range docs {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
		}
		store := upgradedStore(t, dir, backend, dsn)
		var archived int
		if err := store.db.QueryRow(`SELECT count(*) FROM app_legacy_archive`).Scan(&archived); err != nil || archived != 4 {
			t.Fatalf("archive rows=%d err=%v", archived, err)
		}
		if _, err := store.documentPayload("register.json"); err != nil {
			t.Fatal("active document archived")
		}
		if _, err := store.documentPayload("accounts.json"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("migrated source left live")
		}
		if got, err := store.authKey(t.Context(), "legacy"); err != nil || got.ImageTotalUsed != 9 {
			t.Fatal("lost imported quota")
		}
		a, b := &Identity{ID: "a", Role: "user"}, &Identity{ID: "b", Role: "user"}
		items, err := store.conversations(t.Context(), a, "abc", false)
		if err != nil || len(items) != 1 || items[0]["upstream_account_token"] != nil || items[0]["messages"] == nil {
			t.Fatal("conversation migration leaked or lost fields")
		}
		if items, err = store.conversations(t.Context(), b, "abc", false); err != nil || len(items) != 0 {
			t.Fatal("read another owner's conversation")
		}
		if ok, err := store.putConversation(t.Context(), store.db, map[string]any{"id": "abc", "owner_id": "b"}, 0, false); err != nil || ok {
			t.Fatalf("cross-owner upsert: %v", err)
		}
		if err := store.bindConversation(t.Context(), "a", "abc", "original-upstream", "original-model", 5); err != nil {
			t.Fatal(err)
		}
		if err := store.bindConversation(t.Context(), "b", "abc", "other-upstream", "other-model", 6); err != nil {
			t.Fatal(err)
		}
		edited := map[string]any{"id": "abc", "owner_id": "a", "upstream_conversation_id": "client-value", "created_at": "overwritten", "messages": []string{"edited"}}
		if saved, err := store.putConversation(t.Context(), store.db, edited, 0, false); err != nil || !saved {
			t.Fatalf("save bound conversation: %v", err)
		}
		if edited["upstream_conversation_id"] != "original-upstream" || edited["model"] != "original-model" || edited["created_at"] != "" {
			t.Fatalf("save response did not reflect persisted binding: %v", edited)
		}
		if err := store.bindConversation(t.Context(), "a", "deleted", "late-upstream", "model", 5); err != nil {
			t.Fatal(err)
		}
		if items, err = store.conversations(t.Context(), a, "deleted", false); err != nil || len(items) != 0 {
			t.Fatalf("late stream recreated deleted conversation: %v", err)
		}
		var wg sync.WaitGroup
		for n := range 12 {
			wg.Go(func() {
				ok, err := store.putConversation(t.Context(), store.db, map[string]any{"id": fmt.Sprint(n), "owner_id": "a", "messages": []string{"test"}}, 0, false)
				if !ok || err != nil {
					t.Errorf("save: %v", err)
				}
			})
		}
		wg.Wait()
		store.Close()
		store = upgradedStore(t, dir, backend, dsn)
		if items, err = store.conversations(t.Context(), a, "", true); err != nil || len(items) != 13 || items[0]["messages"] != nil {
			t.Fatalf("replay or lost conversation, count %d, err %v", len(items), err)
		}
		if err = store.SaveDocument("accounts.json", []string{"changed"}); err != nil {
			t.Fatal(err)
		}
		if _, err = store.db.Exec(`DELETE FROM app_migrations WHERE name='legacy_archive_v1'`); err != nil {
			t.Fatal(err)
		}
		if err = store.runMigrations(); err == nil || !strings.Contains(err.Error(), "archive mismatch") {
			t.Fatalf("archive mismatch ignored: %v", err)
		}
		if payload, err := store.documentPayload("accounts.json"); err != nil || payload != `["changed"]` {
			t.Fatal("archive conflict removed source")
		}
	})
}

func TestDatabaseTaskResultsAndLogMetrics(t *testing.T) {
	databaseBackends(t, func(t *testing.T, backend, dsn string) {
		dir := t.TempDir()
		store := upgradedStore(t, dir, backend, dsn)
		if _, err := store.db.Exec(`INSERT INTO app_image_tasks(owner_id,id,status,data) VALUES ('a','same','success','[{"url":"one"},{"url":"two"}]'),('b','same','success','[{"url":"other"}]')`); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`INSERT INTO app_logs(id,payload) VALUES ('legacy','{"detail":{"duration_ms":987,"error_code":"bad_image","request_id":"old"}}')`); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`DELETE FROM app_migrations WHERE name IN ('image_task_results_v1','log_metrics_v1')`); err != nil {
			t.Fatal(err)
		}
		store.Close()
		store = upgradedStore(t, dir, backend, dsn)
		a, ok, err := store.imageTask("a", "same")
		if err != nil || !ok || len(a.Data) != 2 || a.Data[1]["url"] != "two" {
			t.Fatalf("migration order: %v %v", a.Data, err)
		}
		if _, err := store.updateImageTask("a", "same", func(t *ImageTask) bool { t.Data = []map[string]any{{"url": "changed"}}; return true }); err != nil {
			t.Fatal(err)
		}
		if task, _, err := store.imageTask("a", "same"); err != nil || len(task.Data) != 1 || task.Data[0]["url"] != "changed" {
			t.Fatal("stale result after replacement")
		}
		if _, err := store.db.Exec(`DELETE FROM app_image_tasks WHERE owner_id='a'`); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := store.db.QueryRow(`SELECT count(*) FROM app_image_task_results`).Scan(&count); err != nil || count != 1 {
			t.Fatalf("cascade: %d %v", count, err)
		}
		if task, _, err := store.imageTask("b", "same"); err != nil || len(task.Data) != 1 || task.Data[0]["url"] != "other" {
			t.Fatal("cross-owner result deletion")
		}
		logs := &logService{store: store}
		logs.addWithID("sample", "call", "start", map[string]any{"status": "started", "request_id": "new"})
		if err := store.finishCallLog("sample", "failed", map[string]any{"status": "failed", "duration_ms": int64(1234), "error_code": "timeout"}); err != nil {
			t.Fatal(err)
		}
		for id, want := range map[string]int{"new": 1234, "old": 987} {
			var got int
			var code string
			if err := store.db.QueryRow("SELECT duration_ms,error_code FROM app_logs WHERE request_id="+store.bind(1), id).Scan(&got, &code); err != nil || want != got || code == "" {
				t.Fatalf("metrics %s got=%d err=%v", id, got, err)
			}
			result, err := store.queryLogPage(logQuery{requestID: id, errorCode: code}, 1, 5)
			if err != nil || result.Total != 1 {
				t.Fatalf("log search %s: %v", id, err)
			}
		}
	})
}

func TestDatabaseImagePagesAndGallery(t *testing.T) {
	databaseBackends(t, func(t *testing.T, backend, dsn string) {
		dir := t.TempDir()
		images := filepath.Join(dir, "images")
		if err := os.MkdirAll(images, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(images, "on-disk.png"), []byte("legacy"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "image_tags.json"), []byte(`{"on-disk.png":["legacy"]}`), 0600); err != nil {
			t.Fatal(err)
		}
		store := upgradedStore(t, dir, backend, dsn)
		server := &Server{store: store, imagesDir: images, cfg: Config{AuthKey: "admin"}}
		if paths, err := store.imagePaths(t.Context(), imageListFilter{Tags: []string{"legacy"}}); err != nil || !reflect.DeepEqual(paths, []string{"on-disk.png"}) {
			t.Fatalf("backfill %v %v", paths, err)
		}
		for i := range 7 {
			rel := fmt.Sprintf("img-%d.png", i)
			owner := "a"
			if i == 6 {
				owner = "b"
			}
			if err := store.putImageIndex(store.db, imageStorageEntry{Rel: rel, CreatedAt: "2026-12-16T10:00:00Z", R2: true, OwnerID: owner}); err != nil {
				t.Fatal(err)
			}
			tags := []string{"one", "two"}
			if i == 1 {
				tags = tags[:1]
			}
			if err := store.setImageTags(t.Context(), rel, tags); err != nil {
				t.Fatal(err)
			}
			if err := store.insertGallery(store.db, GalleryItem{ID: fmt.Sprint(i), ImageRel: rel, PublisherID: owner, Status: "visible", CreatedAt: 10}); err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest("GET", "/api/images?tag=one&tag=two&page=2&page_size=2&start_date=2026-12-16&end_date=2026-12-16", nil)
		result, err := server.imagePage(req, "a")
		if err != nil {
			t.Fatal(err)
		}
		items := result["items"].([]map[string]any)
		if result["total"] != 5 || len(items) != 2 || items[0]["rel"] != "img-3.png" || items[1]["rel"] != "img-2.png" {
			t.Fatalf("wrong filtered page: %v", result)
		}
		paths, err := store.imagePaths(t.Context(), imageFilter(req, "a"))
		if err != nil || len(paths) != 5 || paths[2] != items[0]["rel"] {
			t.Fatalf("matching path selection: %v %v", paths, err)
		}
		seen := map[string]bool{}
		cursor := ""
		for range 5 {
			rec := httptest.NewRecorder()
			server.handleGalleryFeed(rec, httptest.NewRequest("GET", "/api/gallery/feed?limit=2&cursor="+cursor, nil))
			var resp struct {
				Items  []GalleryItem `json:"items"`
				Cursor string        `json:"next_cursor"`
			}
			if err = json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || rec.Code != 200 {
				t.Fatalf("gallery: %d %v", rec.Code, err)
			}
			for _, it := range resp.Items {
				if seen[it.ID] {
					t.Fatal("duplicate cursor result")
				}
				seen[it.ID] = true
			}
			cursor = resp.Cursor
			if cursor == "" {
				break
			}
		}
		if len(seen) != 7 {
			t.Fatalf("missing gallery results: %d", len(seen))
		}
	})
}

func TestDatabaseImageCatalogAvailability(t *testing.T) {
	databaseBackends(t, func(t *testing.T, backend, dsn string) {
		dir := t.TempDir()
		images := filepath.Join(dir, "images")
		if err := os.MkdirAll(images, 0700); err != nil {
			t.Fatal(err)
		}
		store := upgradedStore(t, dir, backend, dsn)
		for _, entry := range []imageStorageEntry{
			{Rel: "r2.png", R2: true, R2Key: "bucket/r2.png"},
			{Rel: "dav.png", WebDAV: true},
			{Rel: "missing.png"},
			{Rel: "local.png", CreatedAt: "2026-01-01"},
		} {
			if err := store.putImageIndex(store.db, entry); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.enqueueImageSync(imageStorageEntry{Rel: "pending.png"}, "test"); err != nil {
			t.Fatal(err)
		}
		if err := store.setImageTags(t.Context(), "missing.png", []string{"restored"}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(images, "local.png"), []byte("test"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`DELETE FROM app_migrations WHERE name='image_catalog_v1'`); err != nil {
			t.Fatal(err)
		}
		store.Close()
		store = upgradedStore(t, dir, backend, dsn)
		if paths, err := store.imagePaths(t.Context(), imageListFilter{}); err != nil || !reflect.DeepEqual(paths, []string{"local.png", "r2.png", "dav.png"}) {
			t.Fatalf("available images after upgrade: %v %v", paths, err)
		}
		if pending, err := store.imageSyncPending("pending.png"); err != nil || !pending {
			t.Fatal("catalog migration dropped a pending sync")
		}
		if err := os.Remove(filepath.Join(images, "local.png")); err != nil {
			t.Fatal(err)
		}
		server := &Server{store: store, imagesDir: images}
		page, err := server.imagePage(httptest.NewRequest("GET", "/api/images?page_size=1", nil), "")
		if err != nil || page["total"] != 2 || len(page["items"].([]map[string]any)) != 1 || page["has_more"] != true {
			t.Fatalf("page after external removal: %v %v", page, err)
		}
		if err := store.completeImageSync("pending.png", imageStorageSettings{Mode: "both"}, 0, 0); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(images, "missing.png"), []byte("restored"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := store.putImageIndex(store.db, imageStorageEntry{Rel: "missing.png"}); err != nil {
			t.Fatal(err)
		}
		if paths, err := store.imagePaths(t.Context(), imageListFilter{Tags: []string{"restored"}}); err != nil || !reflect.DeepEqual(paths, []string{"missing.png"}) {
			t.Fatalf("restored tags: %v %v", paths, err)
		}
		if paths, err := store.imagePaths(t.Context(), imageListFilter{}); err != nil || !reflect.DeepEqual(paths, []string{"r2.png", "pending.png", "missing.png", "dav.png"}) {
			t.Fatalf("restored images: %v %v", paths, err)
		}
	})
}

func TestDatabaseGalleryPublication(t *testing.T) {
	databaseBackends(t, func(t *testing.T, backend, dsn string) {
		store := upgradedStore(t, t.TempDir(), backend, dsn)
		viewer := &Identity{ID: "owner", Role: "user", Name: "test"}
		if err := store.SaveAuthKeys([]UserKey{{ID: viewer.ID, Enabled: true, KeyHash: hashKey("owner-key")}}); err != nil {
			t.Fatal(err)
		}
		if err := store.putImageIndex(store.db, imageStorageEntry{Rel: "edit.png", R2: true, OwnerID: viewer.ID, IsEdit: true}); err != nil {
			t.Fatal(err)
		}
		item := GalleryItem{ImageRel: "edit.png", Prompt: "private edit instruction", Status: "visible"}
		if _, err := store.publishGallery(t.Context(), &Identity{ID: "another", Role: "user"}, item); !errors.Is(err, errGalleryNotOwner) {
			t.Fatalf("published another owner's image: %v", err)
		}
		var wg sync.WaitGroup
		for i := range 12 {
			wg.Go(func() {
				next := item
				next.ID = fmt.Sprintf("version-%d", i)
				published, err := store.publishGallery(t.Context(), viewer, next)
				if err != nil || !published.IsEdit || published.Prompt != "" {
					t.Errorf("publish edit: %v", err)
				}
			})
		}
		wg.Wait()
		items, err := store.galleryRows(t.Context(), "")
		if err != nil || len(items) != 1 {
			t.Fatalf("published rows=%d, err=%v", len(items), err)
		}
		server := &Server{store: store, cfg: Config{AuthKey: "admin-key"}}
		request := func(method, path, key string, handler func(http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
			req := httptest.NewRequest(method, path, nil)
			req.Header.Set("Authorization", "Bearer "+key)
			rec := httptest.NewRecorder()
			handler(rec, req)
			return rec
		}
		path := "/api/gallery/items/" + items[0].ID
		if request("POST", path+"/hide", "admin-key", server.handleGalleryItem).Code != 200 ||
			request("POST", path+"/unhide", "owner-key", server.handleGalleryItem).Code != 403 ||
			request("GET", path, "owner-key", server.handleGalleryItem).Code != 404 ||
			request("GET", path, "admin-key", server.handleGalleryItem).Code != 200 {
			t.Fatal("hidden gallery permission mismatch")
		}
		if got, err := store.publishGallery(t.Context(), viewer, item); err != nil || got.ID != items[0].ID || got.Status != "hidden" {
			t.Fatal("reposting changed a hidden publication")
		}
		resp := request("GET", "/api/gallery/published?image_rel=edit.png", "owner-key", server.handleGalleryPublished)
		if resp.Code != 200 || !strings.Contains(resp.Body.String(), `"published":true`) || !strings.Contains(resp.Body.String(), items[0].ID) {
			t.Fatalf("single publication status: %s", resp.Body.String())
		}
	})
}
