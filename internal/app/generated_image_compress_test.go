package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

func generatedPNGCompressionFixture(t *testing.T) (original, compressed []byte) {
	t.Helper()
	source := image.NewRGBA(image.Rect(0, 0, 64, 64))
	palette := image.NewPaletted(source.Bounds(), color.Palette{color.Black, color.White})
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			source.SetRGBA(x, y, color.RGBA{R: uint8(x * 4), G: uint8(y * 4), B: uint8((x + y) * 2), A: 255})
			palette.SetColorIndex(x, y, uint8((x+y)%2))
		}
	}
	var sourceBuffer, compressedBuffer bytes.Buffer
	if err := png.Encode(&sourceBuffer, source); err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(&compressedBuffer, palette); err != nil {
		t.Fatal(err)
	}
	if compressedBuffer.Len() >= sourceBuffer.Len() {
		t.Fatal("compression fixture must get smaller")
	}
	return sourceBuffer.Bytes(), compressedBuffer.Bytes()
}

func generatedPNGQuantFixture(t *testing.T, output []byte, fail bool) string {
	t.Helper()
	dir := t.TempDir()
	outputFile := filepath.Join(dir, "output.png")
	calledFile := filepath.Join(dir, "called")
	if err := os.WriteFile(outputFile, output, 0600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
test "$1" = "--quality=65-85" &&
test "$2" = "--speed=6" &&
test "$3" = "--skip-if-larger" &&
test "$4" = "-" || exit 9
test "$OMP_NUM_THREADS" = "1" &&
test "$OMP_THREAD_LIMIT" = "1" &&
test "$RAYON_NUM_THREADS" = "1" || exit 10
echo called >> "$PNGQUANT_GENERATED_CALLED"
`
	if fail {
		script += "exit 1\n"
	} else {
		script += "cat \"$PNGQUANT_GENERATED_OUTPUT\"\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "pngquant"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PNGQUANT_GENERATED_CALLED", calledFile)
	t.Setenv("PNGQUANT_GENERATED_OUTPUT", outputFile)
	return calledFile
}

func generatedPNGStorageFixture(t *testing.T, mode string) (*Server, map[string][]byte, string) {
	t.Helper()
	withCompression := func(s *Server) *Server {
		cfg := s.imageStorageSettings()
		cfg.CompressGeneratedBeforeUpload = true
		s.cfg.Extra["image_storage"] = cfg
		return s
	}
	switch mode {
	case "webdav", "both":
		dav, objects := testWebDAV(t)
		return withCompression(testImageStorageServer(t, mode, dav.URL)), objects, "/images/"
	case "r2", "r2_both":
		r2, objects := testR2(t)
		s := testImageStorageServer(t, "local", "")
		settings := s.imageStorageSettings()
		settings.Mode = mode
		settings.R2Endpoint = r2.URL
		settings.R2Bucket = "test-bucket"
		settings.R2AccessKeyID = "key"
		settings.R2SecretKey = "secret"
		settings.R2Prefix = "images"
		settings.R2PublicURL = "https://cdn.example.test"
		s.cfg.Extra["image_storage"] = settings
		return withCompression(s), objects, "images/"
	default:
		return withCompression(testImageStorageServer(t, "local", "")), nil, ""
	}
}

func TestUploadCompressionLegacyConfig(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		raw                  map[string]any
		reference, generated bool
	}{
		{"defaults", map[string]any{}, true, true},
		{"legacy off", map[string]any{"compress_before_upload": false}, false, false},
		{"legacy on", map[string]any{"compress_before_upload": true}, true, true},
		{"enable reference only", map[string]any{"compress_before_upload": false, "compress_reference_before_upload": true}, true, false},
		{"disable reference only", map[string]any{"compress_before_upload": true, "compress_reference_before_upload": false}, false, true},
		{"enable generated only", map[string]any{"compress_before_upload": false, "compress_generated_before_upload": true}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{cfg: Config{Extra: map[string]any{"image_storage": tc.raw}}}
			s.initImageSync()
			cfg := s.imageStorageSettings()
			reference := !s.imageGenerationOptions().DisableReferenceCompression
			if cfg.Mode != "local" || reference != tc.reference || cfg.CompressGeneratedBeforeUpload != tc.generated {
				t.Fatalf("mode=%s reference=%t generated=%t", cfg.Mode, reference, cfg.CompressGeneratedBeforeUpload)
			}
		})
	}
}

func TestUploadCompressionSwitch(t *testing.T) {
	original, compressed := generatedPNGCompressionFixture(t)
	for _, mode := range []string{"local", "webdav", "r2", "both", "r2_both"} {
		t.Run(mode, func(t *testing.T) {
			called := generatedPNGQuantFixture(t, compressed, false)
			s, remote, prefix := generatedPNGStorageFixture(t, mode)
			s.initImageSync()
			cfg := s.imageStorageSettings()
			if !cfg.CompressReferenceBeforeUpload || !cfg.CompressGeneratedBeforeUpload {
				t.Fatal("existing storage should default to compression")
			}
			cfg.CompressGeneratedBeforeUpload = false
			if mode == "local" {
				cfg.Enabled = false
			}
			body, err := json.Marshal(map[string]any{"image_storage": cfg})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/api/settings", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer admin-key")
			rec := httptest.NewRecorder()
			s.handleSettings(rec, req)
			if rec.Code != http.StatusOK || s.imageGenerationOptions().DisableReferenceCompression {
				t.Fatalf("switch did not take effect: HTTP %d", rec.Code)
			}
			saved := readJSONFile(filepath.Join(s.root, "config.json"), map[string]any{})
			storage, ok := saved["image_storage"].(map[string]any)
			if !ok || storage["compress_reference_before_upload"] != true || storage["compress_generated_before_upload"] != false || storage["compress_before_upload"] != nil {
				t.Fatal("independent compression settings did not persist")
			}
			stored, err := s.storeImage(t.Context(), "http://app.test", original)
			if err != nil {
				t.Fatal(err)
			}
			if target := cfg.syncTarget(); target != "" {
				if worked, err := s.syncNextImage(t.Context(), s.imageStorageSettings(), target); !worked || err != nil {
					t.Fatalf("background sync: worked=%v err=%v", worked, err)
				}
			}
			if !bytes.Equal(stored.Data, original) || (remote != nil && !bytes.Equal(remote[prefix+stored.Rel], original)) {
				t.Fatal("storage did not retain the original PNG")
			}
			if mode == "local" {
				data, err := os.ReadFile(filepath.Join(s.imagesDir, filepath.FromSlash(stored.Rel)))
				if err != nil || !bytes.Equal(data, original) {
					t.Fatalf("local file did not retain the original PNG: %v", err)
				}
			}
			if _, err := os.Stat(called); !os.IsNotExist(err) {
				t.Fatal("pngquant invoked with compression off")
			}
		})
	}
}

func TestGeneratedPNGCompressionMatchesStoredAndInlineBytes(t *testing.T) {
	original, compressed := generatedPNGCompressionFixture(t)
	for _, mode := range []string{"local", "webdav", "both", "r2", "r2_both"} {
		t.Run(mode, func(t *testing.T) {
			calledFile := generatedPNGQuantFixture(t, compressed, false)
			s, remote, prefix := generatedPNGStorageFixture(t, mode)
			s.initImageSync()
			ctx := timedImageRequest(httptest.NewRequest("POST", "/v1/images/edits", nil)).Context()
			stored, err := s.storeImage(ctx, "http://app.test", original)
			if err != nil {
				t.Fatal(err)
			}
			detail := map[string]any{}
			total := imageTimingFrom(ctx).write(detail)
			timing := detail["image_timing"].(map[string]int64)
			dual := mode == "both" || mode == "r2_both"
			for key, want := range map[string]bool{
				"store_index_ms": true, "store_write_ms": dual || mode == "local",
				"store_remote_ms": !dual && mode != "local", "store_compress_ms": !dual && mode != "local", "store_compress_queue_ms": !dual && mode != "local",
			} {
				if _, ok := timing[key]; ok != want {
					t.Errorf("expected %s present=%t in %v", key, want, timing)
				}
			}
			if timing["overlap_ms"] != 0 || timing["store_ms"]+timing["other_ms"] != total {
				t.Errorf("storage details counted twice: total=%d timing=%v", total, timing)
			}
			want := compressed
			if cfg := s.imageStorageSettings(); cfg.syncTarget() != "" {
				want = original
				if _, err := os.Stat(calledFile); !os.IsNotExist(err) {
					t.Fatal("compressed the local copy before background sync")
				}
				initial, err := s.readStoredImage(t.Context(), stored.Rel)
				if err != nil || !bytes.Equal(initial, original) {
					t.Fatal("original not immediately available")
				}
				if worked, err := s.syncNextImage(t.Context(), cfg, cfg.syncTarget()); !worked || err != nil {
					t.Fatalf("background sync: worked=%v err=%v", worked, err)
				}
			}
			if !bytes.Equal(stored.Data, want) {
				t.Fatal("inline API bytes differ from stored bytes")
			}
			if mode == "local" {
				want = compressed
				if entry := s.imageIndex()[stored.Rel]; entry.WebDAV || entry.R2 {
					t.Fatal("local background compression created a remote reference")
				}
			}
			if entry := s.imageIndex()[stored.Rel]; entry.Size != int64(len(want)) {
				t.Fatalf("stored size=%d, want=%d", entry.Size, len(want))
			}
			if remote != nil && !bytes.Equal(remote[prefix+stored.Rel], compressed) {
				t.Fatal("remote upload did not use compressed bytes")
			}
			if mode == "local" || mode == "both" || mode == "r2_both" {
				data, err := os.ReadFile(filepath.Join(s.imagesDir, filepath.FromSlash(stored.Rel)))
				if err != nil || !bytes.Equal(data, want) {
					t.Fatalf("local bytes do not match API bytes: %v", err)
				}
			}
			if _, err := os.Stat(calledFile); err != nil {
				t.Fatalf("storage did not invoke pngquant: %v", err)
			}
		})
	}
}

func TestRemotePNGPreparedDuringSSEAndPublishedOnceConfirmed(t *testing.T) {
	original, compressed := generatedPNGCompressionFixture(t)
	for _, tc := range []struct {
		mode     string
		replaced bool
	}{{"r2", false}, {"webdav", false}, {"webdav", true}} {
		t.Run(fmt.Sprintf("%s/replaced=%t", tc.mode, tc.replaced), func(t *testing.T) {
			called := generatedPNGQuantFixture(t, compressed, false)
			s, remote, prefix := generatedPNGStorageFixture(t, tc.mode)
			replacement := testPNG(t)
			cfg := s.imageStorageSettings()
			cfg.PublicBaseURL = "https://cdn.example.test/images"
			s.cfg.Extra["image_storage"] = cfg
			s.initImageSync()
			ctx, cancel := context.WithTimeout(timedImageRequest(httptest.NewRequest("POST", "/v1/images/edits", nil)).Context(), 5*time.Second)
			defer cancel()
			ctx, finish := withImageRequestState(ctx)
			defer finish()
			lease, release := context.WithCancel(ctx)
			defer release()
			metrics := imageTimingFrom(ctx)
			client := &UpstreamClient{client: upstreamDoerFunc(func(req *fhttp.Request) (*fhttp.Response, error) {
				switch req.URL.Path {
				case "/backend-api/files/first/download":
					return upstreamTestResponse(200, `{"download_url":"https://storage.test/first"}`), nil
				case "/first":
					return upstreamTestResponse(200, string(original)), nil
				case "/backend-api/files/next/download":
					return upstreamTestResponse(200, `{"download_url":"https://storage.test/next"}`), nil
				case "/next":
					return upstreamTestResponse(200, string(replacement)), nil
				}
				return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
			})}
			r, w := io.Pipe()
			defer w.Close()
			result := make(chan []upstreamImageResult, 1)
			go func() {
				items, err := client.readImageTurn(lease, r, "edit", nil, s.imageGenerationOptions())
				if err != nil {
					t.Errorf("SSE: %v", err)
				}
				result <- items
			}()
			fmt.Fprintf(w, "data: {\"conversation_id\":\"turn\"}\n\ndata: %s\n\n", sseToolImage)
			for {
				metrics.mu.Lock()
				_, ready := metrics.values["png_precompress_ms"]
				metrics.mu.Unlock()
				if ready {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal("PNG preparation did not finish while SSE was open")
				case <-time.After(5 * time.Millisecond):
				}
			}
			if len(remote) != 0 || len(s.imageIndex()) != 0 {
				t.Fatal("candidate was published before final confirmation")
			}
			if tc.replaced {
				fmt.Fprintf(w, "data: %s\n\n", strings.Replace(sseToolImage, "://first", "://next", 1))
			}
			fmt.Fprint(w, "data: [DONE]\n\n")
			items := <-result
			release()
			if tc.replaced {
				if len(items) != 1 || items[0].preparedPNG != nil || !bytes.Equal(items[0].Bytes, replacement) ||
					metrics.values["sse_prefetch_discarded"] != 1 || len(remote) != 0 {
					t.Fatal("reused or published the obsolete candidate")
				}
				return
			}
			if len(items) != 1 || !bytes.Equal(items[0].Bytes, original) {
				t.Fatal("downloaded bytes changed")
			}
			stored, err := s.storeImageResult(ctx, "https://app.test", items[0])
			if err != nil || stored.URL != "https://cdn.example.test/images/"+stored.Rel || !bytes.Equal(stored.Data, compressed) ||
				len(remote) != 1 || !bytes.Equal(remote[prefix+stored.Rel], compressed) {
				t.Fatalf("incorrect remote result: %s err=%v", stored.URL, err)
			}
			if calls, err := os.ReadFile(called); err != nil || string(calls) != "called\n" {
				t.Fatalf("pngquant calls: %q, err=%v", calls, err)
			}
			p := items[0].preparedPNG
			if _, ok := metrics.values["store_compress_ms"]; ok || metrics.values["png_after_sse_ms"] != 0 ||
				p == nil || metrics.values["png_sse_overlap_ms"] != p.finished.Sub(p.started).Milliseconds() {
				t.Fatalf("incorrect compression overlap: %v", metrics.values)
			}
		})
	}
}

func TestGeneratedPNGCompressionFailureKeepsOriginal(t *testing.T) {
	original, _ := generatedPNGCompressionFixture(t)
	for _, mode := range []string{"local", "webdav", "r2", "both", "r2_both"} {
		t.Run(mode, func(t *testing.T) {
			generatedPNGQuantFixture(t, nil, true)
			s, remote, _ := generatedPNGStorageFixture(t, mode)
			s.initImageSync()
			stored, err := s.storeImage(context.Background(), "http://app.test", original)
			if mode == "webdav" || mode == "r2" {
				if !errors.Is(err, errGeneratedPNGCompression) || len(remote) != 0 || stored.URL != "" || len(s.imageIndex()) != 0 {
					t.Fatalf("compression failure published original: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			cfg := s.imageStorageSettings()
			target := cfg.syncTarget()
			cfg.CompressGeneratedBeforeUpload = false
			if worked, err := s.syncNextImage(t.Context(), cfg, target); !worked || err != nil {
				t.Fatalf("background processing: worked=%v err=%v", worked, err)
			}
			if pending, err := s.store.imageSyncPending(stored.Rel); err != nil || pending != (mode != "local") || len(remote) != 0 {
				t.Fatalf("wrong retry state: pending=%v err=%v objects=%d", pending, err, len(remote))
			}
			data, err := s.readStoredImage(t.Context(), stored.Rel)
			if err != nil || !bytes.Equal(data, original) || !bytes.Equal(stored.Data, original) {
				t.Fatalf("local fallback did not preserve original: %v", err)
			}
			if s.imageIndex()[stored.Rel].Size != int64(len(original)) {
				t.Fatal("fallback image size does not match original")
			}
		})
	}
}

func TestGeneratedPNGCompressionOnHistoricalSync(t *testing.T) {
	original, compressed := generatedPNGCompressionFixture(t)
	for _, mode := range []string{"both", "r2_both"} {
		t.Run(mode, func(t *testing.T) {
			generatedPNGQuantFixture(t, compressed, false)
			s, remote, prefix := generatedPNGStorageFixture(t, mode)
			remoteSettings := s.imageStorageSettings()
			remoteSettings.CompressReferenceBeforeUpload = false
			localSettings := remoteSettings
			localSettings.Mode = "local"
			localSettings.CompressGeneratedBeforeUpload = false
			s.cfg.Extra["image_storage"] = localSettings
			rel, _, err := s.saveImageWithBaseURL(context.Background(), "http://app.test", original)
			if err != nil {
				t.Fatal(err)
			}
			s.cfg.Extra["image_storage"] = remoteSettings
			request := httptest.NewRequest(http.MethodPost, "/api/image-storage/sync", strings.NewReader("{}"))
			request.Header.Set("Authorization", "Bearer admin-key")
			response := httptest.NewRecorder()
			s.handleImageStorageSync(response, request)
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"uploaded":1`) {
				t.Fatalf("sync failed: %d %s", response.Code, response.Body.String())
			}
			if !bytes.Equal(remote[prefix+rel], compressed) || s.imageIndex()[rel].Size != int64(len(compressed)) {
				t.Fatal("historical sync did not compress remote image and update size")
			}
			data, err := os.ReadFile(filepath.Join(s.imagesDir, filepath.FromSlash(rel)))
			if err != nil || !bytes.Equal(data, original) {
				t.Fatalf("historical sync changed the local original: %v", err)
			}
		})
	}
}

func TestGeneratedPNGCompressionRejectsInvalidOutput(t *testing.T) {
	original, compressed := generatedPNGCompressionFixture(t)
	for _, tc := range []struct {
		name   string
		output []byte
	}{
		{name: "not smaller", output: original},
		{name: "invalid png", output: []byte("invalid")},
		{name: "truncated after header", output: compressed[:len(compressed)-12]},
		{name: "different dimensions", output: testPNG(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			generatedPNGQuantFixture(t, tc.output, false)
			if got := compressPNGForUpload(context.Background(), original); !bytes.Equal(got, original) {
				t.Fatal("invalid compression output replaced original")
			}
		})
	}
	t.Run("missing pngquant", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		if got := compressPNGForUpload(context.Background(), original); !bytes.Equal(got, original) {
			t.Fatal("missing pngquant did not preserve original")
		}
	})
}

func TestGeneratedPNGCompressionBoundsChildThreads(t *testing.T) {
	original, compressed := generatedPNGCompressionFixture(t)
	for _, key := range []string{"OMP_NUM_THREADS", "OMP_THREAD_LIMIT", "RAYON_NUM_THREADS"} {
		t.Setenv(key, "32")
	}
	calledFile := generatedPNGQuantFixture(t, compressed, false)
	if got := compressPNGForUpload(context.Background(), original); !bytes.Equal(got, compressed) {
		t.Fatal("child did not receive single-thread settings or inherited fixture environment")
	}
	if _, err := os.Stat(calledFile); err != nil {
		t.Fatalf("compressor was not invoked: %v", err)
	}
	for _, key := range []string{"OMP_NUM_THREADS", "OMP_THREAD_LIMIT", "RAYON_NUM_THREADS"} {
		if os.Getenv(key) != "32" {
			t.Fatalf("child thread setting changed parent environment: %s", key)
		}
	}
}

func TestGeneratedPNGCompressionCleansTemporaryOutput(t *testing.T) {
	original, compressed := generatedPNGCompressionFixture(t)
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "failure"}[fail], func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("TMPDIR", dir)
			generatedPNGQuantFixture(t, compressed, fail)
			got := compressPNGForUpload(context.Background(), original)
			want := compressed
			if fail {
				want = original
			}
			if !bytes.Equal(got, want) {
				t.Fatal("compression output or fallback changed")
			}
			files, err := filepath.Glob(filepath.Join(dir, "nexora-pngquant-*.png"))
			if err != nil || len(files) != 0 {
				t.Fatalf("compression leaked temporary files: %v, err=%v", files, err)
			}
		})
	}
}

func TestGeneratedPNGCompressionKeepsOriginalWhenTempDirUnavailable(t *testing.T) {
	original, compressed := generatedPNGCompressionFixture(t)
	calledFile := generatedPNGQuantFixture(t, compressed, false)
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	if got := compressPNGForUpload(context.Background(), original); !bytes.Equal(got, original) {
		t.Fatal("temporary output failure did not preserve original")
	}
	if _, err := os.Stat(calledFile); !os.IsNotExist(err) {
		t.Fatalf("compressor ran without an output file: %v", err)
	}
}
