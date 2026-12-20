package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

func webReferenceFixture(t *testing.T) []byte {
	t.Helper()
	// A 1x1 WebP produced by an independent encoder.
	data, err := base64.StdEncoding.DecodeString("UklGRiQAAABXRUJQVlA4IBgAAAAwAQCdASoBAAEAAQAcJaQAA3AA/v4G0AA=")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func referenceJPEGWithExif(t *testing.T) []byte {
	t.Helper()
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, image.NewRGBA(image.Rect(0, 0, 2049, 1)), nil); err != nil {
		t.Fatal(err)
	}
	// EXIF orientation=6. The original bytes must be retained for display.
	app1 := []byte("\xff\xe1\x00\x22Exif\x00\x00II\x2a\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00\x06\x00\x00\x00\x00\x00\x00\x00")
	return bytes.Join([][]byte{jpg.Bytes()[:2], app1, jpg.Bytes()[2:]}, nil)
}

func referencePNGChunk(data []byte, name, payload string) []byte {
	chunk := binary.BigEndian.AppendUint32(nil, uint32(len(payload)))
	chunk = append(chunk, name+payload...)
	chunk = binary.BigEndian.AppendUint32(chunk, crc32.ChecksumIEEE(chunk[4:]))
	// Insert immediately after the 8-byte signature and 25-byte IHDR.
	return bytes.Join([][]byte{data[:33], chunk, data[33:]}, nil)
}

// Keep conversion fixtures cheap while crossing the edge threshold. A comment
// ensures that even a one-row fixture benefits from conversion.
func webReferenceLongPNG(t *testing.T, fill color.NRGBA) []byte {
	t.Helper()
	return referencePNGChunk(markupTestPNG(t, 2049, 1, fill), "tEXt", "Comment\x00"+strings.Repeat("x", 512))
}

func TestWebReferenceCompressionThresholds(t *testing.T) {
	for _, tc := range []struct {
		name             string
		width, height, n int
		convert          bool
	}{
		{"small", 512, 256, 0, false},
		{"between two and three MiB", 1536, 1, 2560 << 10, false},
		{"both equal", 2048, 1, 3 << 20, false},
		{"bytes over", 512, 256, 3<<20 + 1, true},
		{"width over", 2049, 1, 0, true},
		{"height over", 1, 2049, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := markupTestPNG(t, tc.width, tc.height, color.NRGBA{A: 255})
			padding := 512
			if tc.n > 0 {
				padding = tc.n - len(src) - 12 - len("Comment\x00")
			}
			src = referencePNGChunk(src, "tEXt", "Comment\x00"+strings.Repeat("x", padding))
			ctx := timedImageRequest(httptest.NewRequest("POST", "/", nil)).Context()
			got := prepareWebImageReference(ctx, src)
			m := imageTimingFrom(ctx).values
			if tc.convert {
				if http.DetectContentType(got) != "image/webp" || len(got) >= len(src) || m["webp_encodes"] != 1 {
					t.Fatalf("expected smaller WebP: %d -> %d bytes, %v", len(src), len(got), m)
				}
			} else if !bytes.Equal(got, src) || m["webp_within_limits"] != 1 || len(m) != 1 {
				t.Fatalf("expected unmodified original without conversion work, got %v", m)
			}
		})
	}
}

func TestWebReferenceConversionFallbacks(t *testing.T) {
	source := webReferenceLongPNG(t, color.NRGBA{A: 255})
	for _, tc := range []struct {
		name  string
		input []byte
	}{
		{"invalid input", []byte("invalid image")},
		{"truncated PNG", source[:len(source)-12]},
		{"EXIF rotation", referenceJPEGWithExif(t)},
		{"animation", testAnimatedGIF(t)},
		{"animated PNG", referencePNGChunk(source, "acTL", "\x00\x00\x00\x02\x00\x00\x00\x00")},
		{"PNG color profile", referencePNGChunk(source, "iCCP", "profile\x00\x00data")},
		{"PNG EXIF", referencePNGChunk(source, "eXIf", "II\x2a\x00")},
		{"malformed PNG chunk", bytes.Join([][]byte{source[:33], []byte("\xff\xff\xff\xff"), source[37:]}, nil)},
		{"already WebP", webReferenceFixture(t)},
		{"oversized width", markupTestPNG(t, 16384, 1, color.NRGBA{})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := prepareWebImageReference(t.Context(), tc.input)
			if !bytes.Equal(got, tc.input) {
				t.Fatalf("original reference was replaced: %d -> %d", len(tc.input), len(got))
			}
		})
	}
}

func TestWebReferenceTextIsNotMetadata(t *testing.T) {
	source := webReferenceLongPNG(t, color.NRGBA{A: 255})
	pngWithText := referencePNGChunk(source, "tEXt", "Comment\x00acTL iCCP eXIf")
	if got := prepareWebImageReference(t.Context(), pngWithText); http.DetectContentType(got) != "image/webp" {
		t.Errorf("plain PNG text falsely detected as animation or metadata")
	}
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, image.NewRGBA(image.Rect(0, 0, 2049, 4)), nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		marker byte
		mime   string
	}{
		{0xe2, "image/jpeg"}, // APP2: preserve ICC
		{0xfe, "image/webp"}, // COM: ordinary comment
	} {
		segment := append([]byte{0xff, tc.marker, 0, 14}, "ICC_PROFILE\x00"...)
		data := bytes.Join([][]byte{jpg.Bytes()[:2], segment, jpg.Bytes()[2:]}, nil)
		if got := prepareWebImageReference(t.Context(), data); http.DetectContentType(got) != tc.mime {
			t.Errorf("JPEG marker %x: got %s, expected %s", tc.marker, http.DetectContentType(got), tc.mime)
		}
	}
}

func TestWebReferenceKeepsSmallerOriginal(t *testing.T) {
	// This two-color pattern compresses better as a paletted PNG than as lossy WebP.
	img := image.NewPaletted(image.Rect(0, 0, 2049, 64), color.Palette{color.Black, color.White})
	for y := range 64 {
		for x := range img.Bounds().Dx() {
			img.SetColorIndex(x, y, uint8((x+y)%2))
		}
	}
	var original bytes.Buffer
	if err := png.Encode(&original, img); err != nil {
		t.Fatal(err)
	}
	if got := prepareWebImageReference(t.Context(), original.Bytes()); !bytes.Equal(got, original.Bytes()) {
		t.Fatalf("replaced %d-byte PNG with %d-byte output", original.Len(), len(got))
	}
}

func TestWebReferenceRealEncoder(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	img := image.NewNRGBA(image.Rect(0, 0, 2049, 384))
	for y := 0; y < img.Bounds().Dy(); y++ {
		for x := 0; x < img.Bounds().Dx(); x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x / 4), G: uint8(y / 3), B: uint8(x*y/1024 + x/8), A: 255})
		}
	}
	for _, format := range []string{"jpeg", "png"} {
		var source bytes.Buffer
		if format == "jpeg" {
			if err := jpeg.Encode(&source, img, &jpeg.Options{Quality: 95}); err != nil {
				t.Fatal(err)
			}
		} else {
			img.SetNRGBA(0, 0, color.NRGBA{A: 120})
			if err := png.Encode(&source, img); err != nil {
				t.Fatal(err)
			}
		}
		got := prepareWebImageReference(t.Context(), source.Bytes())
		decoded, kind, err := image.Decode(bytes.NewReader(got))
		if err != nil || kind != "webp" || decoded.Bounds() != img.Bounds() || len(got) >= source.Len() {
			t.Fatalf("%s -> %s, bytes %d -> %d, err=%v", format, kind, source.Len(), len(got), err)
		}
		if _, _, _, a := decoded.At(0, 0).RGBA(); format == "png" && a != 120*257 {
			t.Fatalf("lost transparency: alpha=%d", a)
		}
		t.Logf("%s %v: %d -> %d bytes (%.1f%% smaller)", format, decoded.Bounds().Size(), source.Len(), len(got), 100*(1-float64(len(got))/float64(source.Len())))
	}
}

func TestWebReferenceUploadAndConversation(t *testing.T) {
	t.Run("default", func(t *testing.T) { checkReferenceUpload(t, true) })
	t.Run("original", func(t *testing.T) { checkReferenceUpload(t, false) })
}

func checkReferenceUpload(t *testing.T, compress bool) {
	s := &Server{cfg: Config{Extra: map[string]any{}}}
	if !compress {
		s.cfg.Extra["image_storage"] = map[string]any{
			"enabled": false, "compress_reference_before_upload": false, "compress_generated_before_upload": true,
		}
	}
	s.initImageSync()
	source := webReferenceLongPNG(t, color.NRGBA{A: 255})
	webp := prepareWebImageReference(t.Context(), source)
	if http.DetectContentType(webp) != "image/webp" || len(webp) >= len(source) {
		t.Fatalf("expected a smaller WebP, got %s (%d bytes)", http.DetectContentType(webp), len(webp))
	}
	jpg := referenceJPEGWithExif(t)
	want := []struct {
		name, mime string
		width      int
		data       []byte
	}{
		{"image_1.webp", "image/webp", 2049, webp},
		{"image_2.jpg", "image/jpeg", 2049, jpg},
	}
	if !compress {
		want[0].name, want[0].mime, want[0].data = "image_1.png", "image/png", source
	}
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := map[string]int{"/file-1": 0, "/file-2": 1}[r.URL.Path]
		data, err := io.ReadAll(r.Body)
		if err != nil || r.Method != "PUT" || !bytes.Equal(data, want[i].data) || r.Header.Get("Content-Type") != want[i].mime || r.ContentLength != int64(len(data)) {
			t.Errorf("unexpected PUT %s: type=%s len=%d err=%v", r.URL.Path, r.Header.Get("Content-Type"), len(data), err)
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer storage.Close()
	var checks atomic.Int32
	var completed atomic.Int32
	var polls int
	secondUploaded := make(chan struct{})
	var sent bool
	client := &UpstreamClient{token: "test-token", userAgent: "test-browser", client: upstreamDoerFunc(func(req *fhttp.Request) (*fhttp.Response, error) {
		switch req.URL.Path {
		case accountMePath, accountCheckPath, "/backend-api/conversation/init":
			checks.Add(1)
			return upstreamTestResponse(200, `{}`), nil
		case "/":
			return upstreamTestResponse(200, "<html></html>"), nil
		case "/backend-api/sentinel/chat-requirements/prepare":
			return upstreamTestResponse(200, `{"prepare_token":"prepared"}`), nil
		case "/backend-api/sentinel/chat-requirements/finalize":
			return upstreamTestResponse(200, `{"token":"requirements"}`), nil
		case "/backend-api/files":
			var meta map[string]any
			if err := json.NewDecoder(req.Body).Decode(&meta); err != nil {
				return nil, err
			}
			i := slices.Index([]string{want[0].name, want[1].name}, strAny(meta["file_name"], ""))
			if i < 0 {
				return nil, fmt.Errorf("unexpected file name: %v", meta["file_name"])
			}
			if i == 0 {
				select {
				case <-secondUploaded:
				case <-time.After(2 * time.Second):
					return nil, fmt.Errorf("uploads did not overlap")
				}
			}
			expected := want[i]
			if meta["file_name"] != expected.name || meta["file_size"] != float64(len(expected.data)) || meta["width"] != float64(expected.width) || meta["height"] != 1.0 {
				return nil, fmt.Errorf("upload metadata=%v", meta)
			}
			id := fmt.Sprintf("file-%d", i+1)
			return upstreamTestResponse(200, fmt.Sprintf(`{"file_id":%q,"upload_url":%q,"library_file_id":%q}`, id, storage.URL+"/"+id, "lib-"+id)), nil
		case "/backend-api/files/file-1/uploaded", "/backend-api/files/file-2/uploaded":
			completed.Add(1)
			if req.URL.Path == "/backend-api/files/file-2/uploaded" {
				close(secondUploaded)
			}
			return upstreamTestResponse(200, `{}`), nil
		case "/backend-api/f/conversation/prepare":
			var body struct {
				MIME []string `json:"attachment_mime_types"`
				IDs  []string `json:"prepare_image_upload_ids"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil || !slices.Equal(body.MIME, []string{"image/jpeg", want[0].mime}) || !slices.Equal(body.IDs, []string{"file-1", "file-2"}) {
				t.Fatalf("prepare attachments=%+v err=%v", body, err)
			}
			return upstreamTestResponse(200, `{"status":"ok"}`), nil
		case "/backend-api/f/conversation":
			var body struct {
				Messages []struct {
					Content  struct{ Parts []any }
					Metadata struct{ Attachments []map[string]any }
				}
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			msg := body.Messages[0]
			if int(completed.Load()) != len(want) || len(msg.Metadata.Attachments) != len(want) || len(msg.Content.Parts) != len(want)+1 {
				t.Fatalf("incomplete uploads: %d, message=%v", completed.Load(), msg)
			}
			for i, expected := range want {
				id := fmt.Sprintf("file-%d", i+1)
				a := msg.Metadata.Attachments[i]
				p := msg.Content.Parts[i].(map[string]any)
				if a["id"] != id || a["name"] != expected.name || a["mime_type"] != expected.mime || a["size"] != float64(len(expected.data)) ||
					a["source"] != "local" || a["library_file_id"] != "lib-"+id ||
					a["width"] != float64(expected.width) || a["height"] != 1.0 || p["asset_pointer"] != "file-service://"+id ||
					p["size_bytes"] != a["size"] || p["width"] != a["width"] || p["height"] != a["height"] {
					t.Errorf("attachment=%v pointer=%v", a, p)
				}
			}
			sent = true
			// A patch can echo a reference without repeating the message author.
			return upstreamTestResponse(200, `data: {"conversation_id":"turn","o":"patch","v":[{"o":"append","p":"/message/content/parts/0","v":{"asset_pointer":"sediment://file-1"}}]}`+"\n\ndata: [DONE]\n\n"), nil
		case "/backend-api/conversation/turn":
			polls++
			parts := `{"asset_pointer":"file-service://file-2"},{"asset_pointer":"sediment://lib-file-1"}`
			if polls > 1 {
				parts += `,{"asset_pointer":"sediment://file-10"}`
			}
			return upstreamTestResponse(200, `{"mapping":{"image":{"message":{"author":{"role":"tool"},"metadata":{"async_task_type":"image_gen"},"content":{"content_type":"multimodal_text","parts":[`+parts+`]}}}}}`), nil
		case "/backend-api/conversation/turn/attachment/file-10/download":
			return upstreamTestResponse(200, `{"download_url":"https://storage.example/result"}`), nil
		case "/result":
			return upstreamTestResponse(200, "generated"), nil
		default:
			return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
		}
	})}
	opts := s.imageGenerationOptions()
	opts.Timeout, opts.PollInterval = time.Second, time.Millisecond
	results, err := client.GenerateImage(t.Context(), "edit", "gpt-image-2", "", "", [][]byte{source, jpg}, opts)
	if checks.Load() != 3 || !sent || polls != 2 || err != nil || len(results) != 1 || string(results[0].Bytes) != "generated" {
		t.Fatalf("checks=%d sent=%t polls=%d results=%d err=%v", checks.Load(), sent, polls, len(results), err)
	}
}

func TestWebReferencePrepareLimitsOnlyHints(t *testing.T) {
	for _, n := range []int{0, 1, 3} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			refs := make([]map[string]any, n)
			for i := range refs {
				refs[i] = map[string]any{"file_id": fmt.Sprintf("file-%d", i), "mime_type": "image/webp"}
			}
			client := &UpstreamClient{client: upstreamDoerFunc(func(req *fhttp.Request) (*fhttp.Response, error) {
				var body map[string]json.RawMessage
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				if req.URL.Path == "/backend-api/f/conversation/prepare" {
					types, ids := string(body["attachment_mime_types"]), string(body["prepare_image_upload_ids"])
					if (n == 0 && types != "") || (n > 0 && types != `["image/webp"]`) || (n == 1 && ids != `["file-0"]`) || (n != 1 && ids != "") {
						t.Errorf("%d uploads: types=%s ids=%s", n, types, ids)
					}
					return upstreamTestResponse(200, `{"status":"ok"}`), nil
				}
				var messages []struct {
					Content  struct{ Parts []any }
					Metadata struct{ Attachments []map[string]any }
				}
				if err := json.Unmarshal(body["messages"], &messages); err != nil || len(messages) != 1 || len(messages[0].Content.Parts) != n+1 || len(messages[0].Metadata.Attachments) != n {
					t.Fatalf("expected all %d references in conversation: %s", n, body["messages"])
				}
				return upstreamTestResponse(200, "data: [DONE]\n\n"), nil
			})}
			conduit, err := client.prepareImage(t.Context(), "edit", "gpt-image-2", chatRequirements{}, refs...)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.startImage(t.Context(), "edit", "gpt-image-2", chatRequirements{}, conduit, refs)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
		})
	}
}

func TestWebReferenceSedimentDoesNotAlsoMatchBareID(t *testing.T) {
	const result = "file_00000000aaaaaaaaaaaaaaaaaaaaaaaa"
	const bare = "file_00000000bbbbbbbbbbbbbbbbbbbbbbbb"
	files, sediments := imageIDsFromText("sediment://" + result + " " + bare)
	if len(files) != 1 || files[0] != bare || len(sediments) != 1 || sediments[0] != result {
		t.Fatalf("files=%v sediments=%v", files, sediments)
	}
}

func TestWebReferenceStopsOnCancellation(t *testing.T) {
	source := webReferenceLongPNG(t, color.NRGBA{A: 255})
	for range cap(webReferenceSlots) {
		webReferenceSlots <- struct{}{}
		defer func() { <-webReferenceSlots }()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	got := prepareWebImageReference(ctx, source)
	if ctx.Err() == nil || time.Since(start) > 3*time.Second || !bytes.Equal(got, source) {
		t.Fatalf("cancellation: ctx=%v elapsed=%s", ctx.Err(), time.Since(start))
	}
}

func TestWebReferenceRequestReusesAcrossAttemptsAndOutputs(t *testing.T) {
	first := webReferenceLongPNG(t, color.NRGBA{R: 200, A: 255})
	second := webReferenceLongPNG(t, color.NRGBA{G: 200, A: 255})
	s := imageRetryTestServer(t, 4, 2, 2)
	for range 2 {
		ctx, finish := withImageRequestState(timedImageRequest(httptest.NewRequest("POST", "/", nil)).Context())
		var original [2][]byte
		for range 2 {
			calls := 0
			_, err := s.withImageAccount(ctx, "gpt-image-2", "", func(attempt context.Context, _ *Account) ([]upstreamImageResult, error, bool) {
				calls++
				for i, src := range [][]byte{first, second} {
					got := prepareWebImageReference(attempt, bytes.Clone(src))
					if original[i] == nil {
						original[i] = got
					}
					if http.DetectContentType(got) != "image/webp" || !bytes.Equal(got, original[i]) {
						t.Fatal("reference changed on retry")
					}
				}
				if calls < 3 {
					return nil, &imagePreflightError{reason: reasonQuota}, true
				}
				return []upstreamImageResult{{Bytes: []byte("ok")}}, nil, false
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		finish()
		if m := imageTimingFrom(ctx).values; m["webp_encodes"] != 2 || m["webp_reused"] != 10 {
			t.Fatalf("wanted one encode per input per request: %v", m)
		}
	}
}

func TestWebReferenceSurvivesRejectedAttemptButStopsWithRequest(t *testing.T) {
	src := webReferenceLongPNG(t, color.NRGBA{A: 255})
	for _, stopRequest := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			old := webReferenceSlots
			webReferenceSlots = make(chan struct{}, 1)
			defer func() { webReferenceSlots = old }()
			webReferenceSlots <- struct{}{}
			ctx, finish := withImageRequestState(timedImageRequest(httptest.NewRequest("POST", "/", nil)).Context())
			attempt, reject := context.WithCancel(ctx)
			done := make(chan []byte, 1)
			go func() { done <- prepareWebImageReference(attempt, src) }()
			synctest.Wait()
			reject()
			if !bytes.Equal(<-done, src) {
				t.Fatal("canceled attempt should discard pending conversion")
			}
			if stopRequest {
				finish()
				if _, ok := webReferenceFlights.Load(sha256.Sum256(src)); ok {
					t.Fatal("encoder still alive after request")
				}
				return
			}
			<-webReferenceSlots
			got := prepareWebImageReference(ctx, src)
			finish()
			m := imageTimingFrom(ctx).values
			if http.DetectContentType(got) != "image/webp" || m["webp_encodes"] != 1 || m["webp_reused"] != 1 {
				t.Fatalf("failed to join existing conversion: %v", m)
			}
		})
	}
}

func TestWebReferenceConcurrentConversions(t *testing.T) {
	source := webReferenceLongPNG(t, color.NRGBA{A: 255})
	for _, scenario := range []string{"shared", "first canceled", "waiter canceled"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Hold the encoder until all ten requests overlap. Give the
				// leader and each follower independent cancellation and metrics.
				old := webReferenceSlots
				webReferenceSlots = make(chan struct{}, 1)
				defer func() { webReferenceSlots = old }()
				webReferenceSlots <- struct{}{}
				var metrics [10]*imageTimings
				var cancel [10]context.CancelFunc
				var out [10][]byte
				for i := range out {
					metrics[i] = &imageTimings{started: time.Now(), values: map[string]int64{}}
					ctx, stop := context.WithCancel(context.WithValue(t.Context(), imageTimingKey{}, metrics[i]))
					cancel[i] = stop
					defer stop()
					go func() {
						out[i] = prepareWebImageReference(ctx, bytes.Clone(source))
					}()
					synctest.Wait()
				}
				canceled := -1
				switch scenario {
				case "first canceled":
					canceled = 0
				case "waiter canceled":
					canceled = 3
				}
				if canceled >= 0 {
					cancel[canceled]()
					synctest.Wait()
					if !bytes.Equal(source, out[canceled]) {
						t.Fatal("canceled caller did not promptly retain its original")
					}
				}
				time.Sleep(100 * time.Millisecond)
				<-webReferenceSlots
				synctest.Wait()
				var encoded, reused int64
				for i, result := range out {
					if i == canceled {
						continue
					}
					if http.DetectContentType(result) != "image/webp" || !bytes.Equal(result, out[9]) {
						t.Fatalf("request %d: different or missing WebP", i)
					}
					detail := map[string]any{}
					metrics[i].write(detail)
					m := detail["image_timing"].(map[string]int64)
					if m["webp_ms"] != 100 || m["overlap_ms"] != 0 || m["webp_shared_wait_ms"]+m["webp_queue_ms"] != 100 {
						t.Fatalf("request %d: incorrect stage breakdown %v", i, m)
					}
					encoded += m["webp_encodes"]
					reused += m["webp_reused"]
				}
				wantReused := int64(9)
				if canceled >= 0 {
					wantReused--
				}
				if _, ok := webReferenceFlights.Load(sha256.Sum256(source)); ok || encoded != 1 || reused != wantReused {
					t.Fatalf("retained=%v encoded=%d reused=%d", ok, encoded, reused)
				}
			})
		})
	}
}
