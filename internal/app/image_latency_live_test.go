package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	http "github.com/bogdanfinn/fhttp"
	"github.com/joho/godotenv"
)

// Opt-in only: one real edit, with read-only observations of the same conversation.
// Bypass startup migrations, maintenance, registration and cross-account retries.
func TestLiveImageEditLatency(t *testing.T) {
	if os.Getenv("NEXORA_LIVE_EDIT_LATENCY") != "1" {
		t.Skip("set NEXORA_LIVE_EDIT_LATENCY=1 to spend one image generation")
	}
	t.Setenv("CHATGPT2API_TRACE", "0")
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	env, err := godotenv.Read(filepath.Join(root, ".env"))
	if err != nil {
		t.Fatal("cannot read project environment")
	}
	for k, v := range env {
		if _, ok := os.LookupEnv(k); !ok {
			t.Setenv(k, v)
		}
	}
	cfg, err := loadConfig(filepath.Join(root, "config.json"))
	if err != nil {
		t.Fatal("cannot read project config")
	}
	backend, dsn, err := resolveStoreConfig(os.Getenv("STORAGE_BACKEND"), os.Getenv("DATABASE_URL"))
	if err != nil || backend != "postgres" {
		t.Fatal("expected an existing PostgreSQL deployment")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal("cannot open deployment database")
	}
	defer db.Close()
	s := &Server{root: root, dataDir: filepath.Join(root, "data"), cfg: cfg,
		store: &Store{db: db, backend: backend, dsn: dsn, dir: filepath.Join(root, "data")}}
	defer CloseSentinelSolvers()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	const model = "gpt-image-2"
	ref := latencyReference(t)
	start := time.Now()
	account, err := s.waitImageAccount(ctx, model, "", nil)
	if err != nil {
		t.Fatalf("cannot reserve an image account: %T", err)
	}
	var success *Account
	defer func() {
		if err := s.store.finishImageAccount(account.imageLeaseID, success); err != nil {
			t.Errorf("release account slot: %T", err)
		}
	}()
	route, err := s.selectedProxyRouteForAccount(account)
	if err != nil {
		t.Fatalf("select route: %T", err)
	}
	route, release, err := s.acquireImageProxyRoute(ctx, route)
	if err != nil {
		t.Fatalf("reserve route: %T", err)
	}
	defer release()
	client, err := s.newUpstreamClientForRoute(account, route)
	if err != nil {
		t.Fatalf("initialize client: %T", err)
	}
	probe := &editLatencyProbe{t: t, start: start}
	client.client = probe.observe(ctx, client)
	defer probe.stop()
	const prompt = "Turn this simple reference into a realistic studio product photo of a single matte teal ceramic mug. Keep the handle on the right and the exact framing. Soft shadow on an ivory background. No text. One square image."
	opts := s.imageGenerationOptions()
	images, err := client.GenerateImage(ctx, prompt, model, "1024x1024", "", [][]byte{ref}, opts)
	returned := time.Now()
	probe.stop()
	if err != nil {
		var status *upstreamStatusError
		if errors.As(err, &status) {
			t.Fatalf("generation failed: HTTP %d; submitted=%t", status.StatusCode, !probe.sent.IsZero())
		}
		t.Fatalf("generation failed: %T; submitted=%t timeout=%t", err, !probe.sent.IsZero(), errors.Is(err, context.DeadlineExceeded))
	}
	if len(images) == 0 {
		t.Fatal("no final image")
	}
	success = &account
	probe.report(images[0].Bytes, returned)
}

func latencyReference(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 1024, 1024))
	ivory := color.RGBA{249, 246, 236, 255}
	teal := color.RGBA{24, 123, 126, 255}
	draw.Draw(img, img.Bounds(), image.NewUniform(ivory), image.Point{}, draw.Src)
	for y := 300; y < 755; y++ {
		for x := 220; x < 880; x++ {
			d := (x-690)*(x-690) + (y-500)*(y-500)
			if (d >= 107*107 && d <= 155*155) || (x >= 240 && x <= 695 && y < 730) {
				img.SetRGBA(x, y, teal)
			}
		}
	}
	var ref bytes.Buffer
	if err := png.Encode(&ref, img); err != nil {
		t.Fatal(err)
	}
	return ref.Bytes()
}

type editLatencyProbe struct {
	t                        *testing.T
	start, sent, ended       time.Time
	seen, fetched, lastEmpty time.Time
	hash                     [32]byte
	pipe                     *io.PipeWriter
	wg                       sync.WaitGroup
}

func (p *editLatencyProbe) observe(ctx context.Context, c *UpstreamClient) upstreamHTTPDoer {
	next := c.client
	return upstreamDoerFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != "POST" || req.URL.Path != "/backend-api/f/conversation" {
			return next.Do(req)
		}
		if !p.sent.IsZero() {
			return nil, errors.New("latency test permits one submission")
		}
		body, err := io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return nil, err
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		var request struct {
			Messages []struct {
				Metadata struct {
					Attachments []struct {
						ID      string `json:"id"`
						Library string `json:"library_file_id"`
					} `json:"attachments"`
				} `json:"metadata"`
			} `json:"messages"`
		}
		if json.Unmarshal(body, &request) != nil || len(request.Messages) != 1 || len(request.Messages[0].Metadata.Attachments) != 1 {
			return nil, errors.New("expected exactly one reference")
		}
		ref := request.Messages[0].Metadata.Attachments[0]
		observer := *c
		observer.client = next
		p.sent = time.Now()
		p.t.Logf("edit submitted after %dms of preparation", p.sent.Sub(p.start).Milliseconds())
		resp, err := next.Do(req)
		if err != nil || resp.StatusCode != 200 {
			return resp, err
		}
		p.t.Logf("SSE headers +%dms", time.Since(p.sent).Milliseconds())
		reader, writer := io.Pipe()
		p.pipe = writer
		resp.Body = &latencyBody{ReadCloser: resp.Body, writer: writer}
		p.wg.Go(func() {
			defer reader.Close()
			p.watch(ctx, &observer, reader, []string{ref.ID, ref.Library})
		})
		return resp, nil
	})
}

type latencyBody struct {
	io.ReadCloser
	writer *io.PipeWriter
}

func (b *latencyBody) Read(buf []byte) (int, error) {
	n, err := b.ReadCloser.Read(buf)
	if n > 0 {
		_, _ = b.writer.Write(buf[:n])
	}
	if err != nil {
		b.writer.Close()
	}
	return n, err
}

func (p *editLatencyProbe) stop() {
	if p.pipe != nil {
		p.pipe.Close()
		p.wg.Wait()
	}
}

func (p *editLatencyProbe) watch(ctx context.Context, client *UpstreamClient, stream io.Reader, inputs []string) {
	finished := make(chan struct{})
	var cid, text string
	var started bool
	for ev := range parseSSE(stream) {
		if ev == "[DONE]" {
			break
		}
		if !started {
			updateImageState(ev, &cid, &text)
			if cid != "" {
				started = true
				p.t.Logf("conversation ID +%dms", time.Since(p.sent).Milliseconds())
				p.wg.Go(func() { p.poll(ctx, client, cid, inputs, finished) })
			}
		}
	}
	p.ended = time.Now()
	close(finished)
	p.t.Logf("SSE end +%dms", p.ended.Sub(p.sent).Milliseconds())
}

func (p *editLatencyProbe) poll(ctx context.Context, c *UpstreamClient, cid string, inputs []string, finished <-chan struct{}) {
	for attempt := 0; attempt < 24; attempt++ {
		delay := 2 * time.Second
		if attempt == 0 {
			delay = max(0, time.Until(p.sent.Add(6*time.Second)))
		}
		select {
		case <-ctx.Done():
			return
		case <-finished:
			return
		case <-time.After(delay):
		}
		checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		conv, err := c.getConversation(checkCtx, cid)
		cancel()
		if err != nil {
			var status *upstreamStatusError
			if errors.As(err, &status) {
				p.t.Logf("probe +%dms HTTP %d", time.Since(p.sent).Milliseconds(), status.StatusCode)
				if status.StatusCode != 404 {
					return
				}
			} else {
				p.t.Logf("probe +%dms failed: %T", time.Since(p.sent).Milliseconds(), err)
			}
			continue
		}
		files, sediments := extractToolIDs(conv)
		files, sediments = excludeImageReferences(files, sediments, inputs)
		now := time.Now()
		p.t.Logf("probe +%dms files=%d attachments=%d", now.Sub(p.sent).Milliseconds(), len(files), len(sediments))
		if len(files)+len(sediments) == 0 {
			p.lastEmpty = now
			continue
		}
		if p.seen.IsZero() {
			p.seen = now
		}
		// Fetch the first candidate only; compare it to the actual normal result.
		if len(files) != 0 {
			files, sediments = files[:1], nil
		} else {
			sediments = sediments[:1]
		}
		fetchCtx, stop := context.WithTimeout(ctx, 10*time.Second)
		urls, err := c.resolveImageURLs(fetchCtx, cid, files, sediments)
		if err == nil && len(urls) > 0 {
			data, err := c.downloadOnce(fetchCtx, urls[0])
			if err == nil {
				p.fetched = time.Now()
				p.hash = sha256.Sum256(data)
				stop()
				return
			}
		}
		stop()
	}
}

func (p *editLatencyProbe) report(data []byte, returned time.Time) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		p.t.Fatal("normal path returned invalid image")
	}
	p.t.Logf("normal download +%dms, total=%dms, %s %dx%d bytes=%d",
		returned.Sub(p.sent).Milliseconds(), returned.Sub(p.start).Milliseconds(), format, cfg.Width, cfg.Height, len(data))
	if !p.lastEmpty.IsZero() {
		p.t.Logf("last empty observation %dms before stream end", p.ended.Sub(p.lastEmpty).Milliseconds())
	}
	if !p.fetched.IsZero() {
		p.t.Logf("first candidate +%dms, downloaded +%dms, same SHA256=%t, ahead of SSE end=%dms, ahead of normal download=%dms",
			p.seen.Sub(p.sent).Milliseconds(), p.fetched.Sub(p.sent).Milliseconds(), p.hash == sha256.Sum256(data),
			p.ended.Sub(p.fetched).Milliseconds(), returned.Sub(p.fetched).Milliseconds())
	} else {
		p.t.Logf("no early download; saw candidate=%t", !p.seen.IsZero())
	}
}
