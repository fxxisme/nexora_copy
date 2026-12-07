package app

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	stdhttp "net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	http "github.com/bogdanfinn/fhttp"
)

func TestUploadReferenceImagePreservesPNGMetadataAndPUT(t *testing.T) {
	sourceImage := image.NewRGBA(image.Rect(0, 0, 64, 64))
	optimizedImage := image.NewPaletted(sourceImage.Bounds(), color.Palette{color.Black, color.White})
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			sourceImage.SetRGBA(x, y, color.RGBA{R: uint8(x * 4), G: uint8(y * 4), B: uint8((x + y) * 2), A: 255})
			optimizedImage.SetColorIndex(x, y, uint8((x+y)%2))
		}
	}
	var source, optimized bytes.Buffer
	if err := png.Encode(&source, sourceImage); err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(&optimized, optimizedImage); err != nil {
		t.Fatal(err)
	}
	if optimized.Len() >= source.Len() {
		t.Fatalf("test images have unexpected sizes: original=%d optimized=%d", source.Len(), optimized.Len())
	}

	for _, tc := range []struct {
		name   string
		script string
		want   []byte
	}{
		{
			name: "compressor available",
			script: `#!/bin/sh
test "$1" = "--quality=65-85" &&
test "$2" = "--speed=6" &&
test "$3" = "--skip-if-larger" &&
test "$4" = "-" || exit 9
: > "$PNGQUANT_TEST_CALLED"
cat "$PNGQUANT_TEST_OUTPUT"
`,
			want: source.Bytes(),
		},
		{name: "pngquant failure", script: "#!/bin/sh\nexit 1\n", want: source.Bytes()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binDir := t.TempDir()
			outputFile := filepath.Join(binDir, "output.png")
			if err := os.WriteFile(outputFile, optimized.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(binDir, "pngquant"), []byte(tc.script), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PNGQUANT_TEST_OUTPUT", outputFile)
			calledFile := filepath.Join(binDir, "called")
			t.Setenv("PNGQUANT_TEST_CALLED", calledFile)
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			var putBytes []byte
			storage := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
				var err error
				putBytes, err = io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read PUT: %v", err)
				}
				if r.Method != stdhttp.MethodPut || r.Header.Get("Content-Type") != "image/png" {
					t.Errorf("PUT method/content type = %s/%s", r.Method, r.Header.Get("Content-Type"))
				}
				w.WriteHeader(stdhttp.StatusCreated)
			}))
			defer storage.Close()

			var metadata map[string]any
			client := &UpstreamClient{client: upstreamDoerFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/backend-api/files":
					if err := json.NewDecoder(req.Body).Decode(&metadata); err != nil {
						t.Errorf("decode metadata: %v", err)
					}
					body, _ := json.Marshal(map[string]any{"file_id": "file-test", "upload_url": storage.URL + "/upload"})
					return upstreamTestResponse(200, string(body)), nil
				case "/backend-api/files/file-test/uploaded":
					return upstreamTestResponse(200, `{}`), nil
				default:
					t.Errorf("unexpected upstream path: %s", req.URL.Path)
					return upstreamTestResponse(404, `{}`), nil
				}
			})}

			result, err := client.uploadImage(context.Background(), source.Bytes(), "reference.png", time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(putBytes, tc.want) {
				t.Errorf("PUT bytes = %d, want %d", len(putBytes), len(tc.want))
			}
			if metadata["file_size"] != float64(len(tc.want)) || result["file_size"] != len(tc.want) {
				t.Errorf("file sizes: metadata=%v result=%v want=%d", metadata["file_size"], result["file_size"], len(tc.want))
			}
			if _, err := os.Stat(calledFile); !os.IsNotExist(err) {
				t.Fatalf("reference upload invoked pngquant: %v", err)
			}
		})
	}
}

func TestCompressPNGForUploadSkipsNonPNG(t *testing.T) {
	data := []byte("not a PNG")
	if got := compressPNGForUpload(context.Background(), data); !bytes.Equal(got, data) {
		t.Fatal("non-PNG input changed")
	}
}
