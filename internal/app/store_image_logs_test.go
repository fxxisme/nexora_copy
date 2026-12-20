package app

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestDatabaseDropsImageMetadataWithoutBackfill(t *testing.T) {
	databaseBackends(t, func(t *testing.T, backend, dsn string) {
		dir := t.TempDir()
		store := upgradedStore(t, dir, backend, dsn)
		if err := store.putImageIndex(store.db, imageStorageEntry{Rel: "old.png", R2: true, R2Key: "images/old.png"}); err != nil {
			t.Fatal(err)
		}
		tx, err := store.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := execStatements(tx,
			`DELETE FROM app_migrations WHERE name='drop_image_metadata_v1'`,
			`CREATE TABLE app_image_metadata (rel TEXT PRIMARY KEY, owner_id TEXT, prompt_data TEXT)`,
			`INSERT INTO app_image_metadata VALUES ('old.png','someone','old prompt')`,
			`DROP INDEX app_image_index_owner_idx`,
			`ALTER TABLE app_image_index DROP COLUMN owner_id`,
			`ALTER TABLE app_image_index DROP COLUMN is_edit`,
		); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			store = upgradedStore(t, dir, backend, dsn)
			query := `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='app_image_metadata'`
			if backend == "postgres" {
				query = `SELECT count(*) FROM information_schema.tables WHERE table_schema=current_schema() AND table_name='app_image_metadata'`
			}
			var count int
			if err := store.db.QueryRow(query).Scan(&count); err != nil || count != 0 {
				t.Fatalf("metadata table count=%d err=%v", count, err)
			}
			e, err := store.imageEntry("old.png")
			if err != nil || e.OwnerID != "" || e.R2Key != "images/old.png" {
				t.Fatalf("unexpected old index: %+v err=%v", e, err)
			}
		}
	})
}

func TestDatabaseImagesShareCallLog(t *testing.T) {
	databaseBackends(t, func(t *testing.T, backend, dsn string) {
		store := upgradedStore(t, t.TempDir(), backend, dsn)
		s := &Server{store: store, imagesDir: t.TempDir(), cfg: Config{AuthKey: "admin"}, logSvc: &logService{store: store}}
		owner := &Identity{ID: "alice", Role: "user"}
		reqID := newImageRequestID(time.Now())
		ctx := withTraceID(t.Context(), reqID)
		prompt := strings.Repeat("完整提示词", 200) + "END"
		const endpoint = "/v1/images/edits"
		s.logCallStart(ctx, owner, endpoint, "image", "图生图", prompt)
		for _, n := range []int{3, 1} {
			if _, err := s.storeOwnedImageResult(ctx, "", upstreamImageResult{Bytes: testPNG(t), outputNumber: n}, owner, true); err != nil {
				t.Fatal(err)
			}
		}
		s.logCallSuccess(reqID, endpoint, "image", "图生图", map[string]any{"image_count": 2})
		for _, e := range []imageStorageEntry{{Rel: "other.png", R2: true, OwnerID: "bob", RequestID: reqID}, {Rel: "unowned.png", R2: true, RequestID: reqID}, {Rel: "noid.png", R2: true, OwnerID: "alice"}} {
			if err := store.putImageIndex(store.db, e); err != nil {
				t.Fatal(err)
			}
		}
		checkImages := func(owner string, want int, wantPrompt string) {
			t.Helper()
			page, err := s.imagePage(httptest.NewRequest("GET", "/api/images?request_id="+reqID, nil), owner)
			if err != nil || page["total"] != want {
				t.Fatalf("image count=%v err=%v", page["total"], err)
			}
			for _, item := range page["items"].([]map[string]any) {
				if item["prompt"] != wantPrompt || item["has_log"] != (wantPrompt != "") {
					t.Fatalf("wrong log association for %s", item["rel"])
				}
			}
		}
		checkImages("alice", 2, prompt)
		checkImages("bob", 1, "")
		checkImages("__unowned__", 1, "")
		checkLogs := func(numbers ...string) {
			t.Helper()
			req := httptest.NewRequest("GET", "/api/logs?type=call&request_id="+reqID, nil)
			req.Header.Set("Authorization", "Bearer admin")
			rec := httptest.NewRecorder()
			s.handleLogs(rec, req)
			var result struct {
				Total int
				Items []struct {
					Detail struct {
						URLs []string
						Text string `json:"request_text"`
					}
				}
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || rec.Code != 200 || result.Total != 1 || len(result.Items) != 1 {
				t.Fatalf("logs: status=%d err=%v body=%s", rec.Code, err, rec.Body.String())
			}
			detail := result.Items[0].Detail
			if len(detail.URLs) != len(numbers) || detail.Text != truncateText(prompt, 500) {
				t.Fatalf("unexpected log preview: %+v", detail)
			}
			for i, n := range numbers {
				if !strings.HasSuffix(detail.URLs[i], "/task_"+reqID+"-"+n+".png") {
					t.Fatalf("unexpected urls %v", detail.URLs)
				}
			}
		}
		checkLogs("1", "3")
		var payload string
		if err := store.db.QueryRow("SELECT payload FROM app_logs WHERE request_id="+store.bind(1), reqID).Scan(&payload); err != nil || strings.Contains(payload, `"urls"`) || !strings.Contains(payload, prompt) {
			t.Fatalf("unexpected persisted prompt or URLs: %v", err)
		}
		if err := s.deleteStoredImage(ctx, "task_"+reqID+"-1.png"); err != nil {
			t.Fatal(err)
		}
		checkLogs("3")
		if n := s.logSvc.delete([]string{reqID}); n != 1 {
			t.Fatalf("deleted logs=%d", n)
		}
		checkImages("alice", 1, "")
		e, err := store.imageEntry("task_" + reqID + "-3.png")
		if err != nil || !e.IsEdit || e.OwnerID != "alice" {
			t.Fatalf("lost edit ownership: %+v %v", e, err)
		}
	})
}

func TestImageTaskPublishesOwnershipOnlyOnSettlement(t *testing.T) {
	databaseBackends(t, func(t *testing.T, backend, dsn string) {
		store := upgradedStore(t, t.TempDir(), backend, dsn)
		for _, status := range []string{"success", "canceled", "partial_success"} {
			task := ImageTask{ID: status, OwnerID: "test", Mode: "edit", Status: "running", CreatedAt: nowISO()}
			if _, created, err := store.insertImageTask(task); err != nil || !created {
				t.Fatalf("insert: %v %v", created, err)
			}
			rel := status + ".png"
			if err := store.putImageIndex(store.db, imageStorageEntry{Rel: rel}); err != nil {
				t.Fatal(err)
			}
			data := []map[string]any{{"image_rel": rel}}
			outcome := status
			if status == "canceled" {
				outcome = "success"
				if ok, err := store.settleImageTaskWithQuota(task.OwnerID, task.ID, status, "", nil, 0); err != nil || !ok {
					t.Fatalf("cancel: %v %v", ok, err)
				}
			}
			if ok, err := store.settleImageTaskWithQuota(task.OwnerID, task.ID, outcome, "", data, 0); err != nil || ok != (status != "canceled") {
				t.Fatalf("settle: %v %v", ok, err)
			}
			if err := store.putImageIndex(store.db, imageStorageEntry{Rel: rel, WebDAV: true}); err != nil {
				t.Fatal(err)
			}
			e, err := store.imageEntry(rel)
			if err != nil || (e.OwnerID == task.OwnerID) != (status != "canceled") || e.IsEdit != (status != "canceled") {
				t.Fatalf("%s: %+v %v", status, e, err)
			}
		}
	})
}

func TestImageTimingOverlapAndUnmeasured(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := timedImageRequest(httptest.NewRequest("POST", "/v1/images/edits", nil)).Context()
		a := imageStage(ctx, "sse_ms")
		time.Sleep(4 * time.Second)
		b := imageStage(ctx, "download_ms")
		time.Sleep(2 * time.Second)
		a()
		time.Sleep(time.Second)
		b()
		time.Sleep(3 * time.Second)
		detail := map[string]any{}
		total := imageTimingFrom(ctx).write(detail)
		m := detail["image_timing"].(map[string]int64)
		if total != 10000 || m["other_ms"] != 3000 || m["overlap_ms"] != 2000 || m["sse_ms"]+m["download_ms"]+m["other_ms"]-m["overlap_ms"] != total {
			t.Fatalf("total=%d stages=%v", total, m)
		}
	})
}
