package app

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestImageSyncReturnsBeforeRemoteAndRecovers(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			dsn := ""
			if backend == "postgres" {
				dsn = postgresTestSchema(t)
			}
			t.Setenv("PATH", t.TempDir())
			payload := testPNG(t)
			started, release := make(chan struct{}), make(chan struct{})
			var count atomic.Int32
			dav := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "MKCOL" {
					w.WriteHeader(201)
					return
				}
				if r.Method != "PUT" {
					t.Errorf("unexpected %s", r.Method)
					w.WriteHeader(405)
					return
				}
				b, _ := io.ReadAll(r.Body)
				if !bytes.Equal(b, payload) {
					t.Error("incorrect upload")
				}
				if count.Add(1) == 1 {
					close(started)
					<-release
					w.WriteHeader(503)
					return
				}
				w.WriteHeader(201)
			}))
			defer dav.Close()
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			s := testImageStorageServer(t, "both", dav.URL)
			_ = s.store.Close()
			reopen := func() {
				store, err := openStore(s.dataDir, backend, dsn)
				if err != nil {
					t.Fatal(err)
				}
				s.store = store
				s.initImageSync()
			}
			reopen()
			cfg := s.imageStorageSettings()
			cfg.PublicBaseURL = "https://cdn.example.test"
			s.cfg.Extra["image_storage"] = cfg
			s.initImageSync()
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); s.runImageSync(ctx) }()
			defer func() { unblock(); cancel(); <-done }()
			saved := make(chan storedImage, 1)
			go func() {
				item, err := s.storeImage(ctx, "https://app.test", payload)
				if err != nil {
					t.Errorf("store: %v", err)
				}
				saved <- item
			}()
			var item storedImage
			select {
			case item = <-saved:
			case <-time.After(3 * time.Second):
				t.Fatal("response blocked on PUT")
			}
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("upload worker never started")
			}
			if item.URL != "https://app.test/images/"+item.Rel || !bytes.Equal(item.Data, payload) {
				t.Fatal("premature CDN URL or incorrect inline image")
			}
			rec := httptest.NewRecorder()
			s.handleStoredImage(rec, httptest.NewRequest("GET", item.URL, nil))
			if rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), payload) {
				t.Fatal("local image unavailable during PUT")
			}
			path, _ := s.imagePath(item.Rel)
			old := time.Now().Add(-90 * 24 * time.Hour)
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
			if removed, err := s.cleanupOldImages(ctx, time.Now().AddDate(0, 0, -1)); err != nil || removed != 0 {
				t.Fatalf("retention during pending upload: removed=%d err=%v", removed, err)
			}
			unblock()
			deadline := time.Now().Add(3 * time.Second)
			for {
				var next int64
				if err := s.store.db.QueryRow("SELECT next_at FROM app_image_sync_jobs").Scan(&next); err != nil {
					t.Fatal(err)
				}
				if next < time.Now().Unix()+60 && next > time.Now().Unix() {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("failed upload was not rescheduled")
				}
				time.Sleep(time.Millisecond * 5)
			}
			cancel()
			<-done
			if s.imageIndex()[item.Rel].WebDAV {
				t.Fatal("failed upload marked as synced")
			}
			if err := s.store.Close(); err != nil {
				t.Fatal(err)
			}
			reopen()
			if _, err := s.store.db.Exec("UPDATE app_image_sync_jobs SET next_at=0"); err != nil {
				t.Fatal(err)
			}
			other := cfg
			other.RootPath = "other"
			if worked, err := s.syncNextImage(t.Context(), other, other.syncTarget()); worked || err != nil {
				t.Fatal("job redirected to a different destination")
			}
			if worked, err := s.syncNextImage(t.Context(), cfg, cfg.syncTarget()); !worked || err != nil {
				t.Fatalf("restart failed: %v", err)
			}
			if count.Load() != 2 || s.imageURL("https://app.test", item.Rel) != cfg.PublicBaseURL+"/"+item.Rel {
				t.Fatal("CDN URL unavailable after retry")
			}
			if pending, err := s.store.imageSyncPending(item.Rel); pending || err != nil {
				t.Fatalf("job retained: %v", err)
			}
		})
	}
}

func TestImageSyncR2DeleteAndFallback(t *testing.T) {
	r2, _ := testR2(t)
	s := testImageStorageServer(t, "local", "")
	cfg := imageStorageSettings{Enabled: true, Mode: "r2_both", R2Endpoint: r2.URL, R2Bucket: "test-bucket", R2AccessKeyID: "key", R2SecretKey: "secret", R2Prefix: "images", R2PublicURL: "https://cdn.example.test"}
	s.cfg.Extra["image_storage"] = cfg
	s.initImageSync()
	payload := testPNG(t)
	save := func() storedImage {
		item, err := s.storeImage(t.Context(), "https://app.test", payload)
		if err != nil {
			t.Fatal(err)
		}
		return item
	}
	first, second := save(), save()
	if first.Rel == second.Rel {
		t.Fatal("identical images shared a job")
	}
	if err := s.deleteStoredImage(t.Context(), first.Rel); err != nil {
		t.Fatal(err)
	}
	if worked, err := s.syncNextImage(t.Context(), cfg, cfg.syncTarget()); !worked || err != nil {
		t.Fatal(err)
	}
	if worked, err := s.syncNextImage(t.Context(), cfg, cfg.syncTarget()); worked || err != nil {
		t.Fatal("deleted job was retained")
	}
	if s.imageIndex()[first.Rel].Rel != "" || s.imageURL("", second.Rel) != cfg.R2PublicURL+"/images/"+second.Rel {
		t.Fatal("incorrect sync result")
	}
	path, _ := s.imagePath(second.Rel)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if data, err := s.readStoredImage(t.Context(), second.Rel); err != nil || !bytes.Equal(payload, data) {
		t.Fatalf("R2 fallback failed: %v", err)
	}
}
