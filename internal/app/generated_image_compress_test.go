package app

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
: > "$PNGQUANT_GENERATED_CALLED"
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
	switch mode {
	case "webdav", "both":
		dav, objects := testWebDAV(t)
		return testImageStorageServer(t, mode, dav.URL), objects, "/images/"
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
		return s, objects, "images/"
	default:
		return testImageStorageServer(t, "local", ""), nil, ""
	}
}

func TestGeneratedPNGCompressionMatchesStoredAndInlineBytes(t *testing.T) {
	original, compressed := generatedPNGCompressionFixture(t)
	for _, mode := range []string{"local", "webdav", "both", "r2", "r2_both"} {
		t.Run(mode, func(t *testing.T) {
			calledFile := generatedPNGQuantFixture(t, compressed, false)
			s, remote, prefix := generatedPNGStorageFixture(t, mode)
			stored, err := s.storeImage(context.Background(), "http://app.test", original)
			if err != nil {
				t.Fatal(err)
			}
			want := compressed
			if mode == "local" {
				want = original
			}
			if !bytes.Equal(stored.Data, want) {
				t.Fatal("inline API bytes differ from stored bytes")
			}
			if entry := s.imageIndex()[stored.Rel]; entry.Size != int64(len(want)) {
				t.Fatalf("stored size=%d, want=%d", entry.Size, len(want))
			}
			if remote != nil && !bytes.Equal(remote[prefix+stored.Rel], want) {
				t.Fatal("remote upload did not use compressed bytes")
			}
			if mode == "local" || mode == "both" || mode == "r2_both" {
				data, err := os.ReadFile(filepath.Join(s.imagesDir, filepath.FromSlash(stored.Rel)))
				if err != nil || !bytes.Equal(data, want) {
					t.Fatalf("local bytes do not match API bytes: %v", err)
				}
			}
			_, err = os.Stat(calledFile)
			if mode == "local" && !os.IsNotExist(err) {
				t.Fatalf("local-only storage invoked pngquant: %v", err)
			}
			if mode != "local" && err != nil {
				t.Fatalf("remote storage did not invoke pngquant: %v", err)
			}
		})
	}
}

func TestGeneratedPNGCompressionFailureKeepsOriginal(t *testing.T) {
	original, _ := generatedPNGCompressionFixture(t)
	for _, mode := range []string{"webdav", "r2_both"} {
		t.Run(mode, func(t *testing.T) {
			generatedPNGQuantFixture(t, nil, true)
			s, remote, prefix := generatedPNGStorageFixture(t, mode)
			stored, err := s.storeImage(context.Background(), "http://app.test", original)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(stored.Data, original) || !bytes.Equal(remote[prefix+stored.Rel], original) {
				t.Fatal("compression failure did not preserve original")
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
			localSettings := remoteSettings
			localSettings.Mode = "local"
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
	original, _ := generatedPNGCompressionFixture(t)
	for _, tc := range []struct {
		name   string
		output []byte
	}{
		{name: "not smaller", output: original},
		{name: "invalid png", output: []byte("invalid")},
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
