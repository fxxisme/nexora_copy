package app

import (
	"bytes"
	"context"
	"errors"
	"image"
	"strings"
	"time"
)

// Only one candidate is fetched per turn. The reader owns the selection;
// the download goroutine only publishes its result by closing done.
type sseImageDownload struct {
	cid      string
	pointer  imagePointer
	cancel   context.CancelFunc
	resolved chan struct{}
	done     chan struct{}

	streamEnd         time.Time // reader only
	discarded         bool      // reader only; a later repeat cannot undo a replacement
	used              bool      // reader only; only a successful join can transfer prepared bytes
	started, finished time.Time
	data              []byte
	err               error
	preparedPNG       *imagePNGPreparation
}

var errSSEImageTooLarge = errors.New("image exceeds speculative download limit")
var errSSEImageInvalid = errors.New("invalid or incomplete image download")

func firstStreamImage(files, attachments []string) (imagePointer, bool) {
	if len(files) > 0 {
		return imagePointer{id: files[0]}, true
	}
	if len(attachments) > 0 {
		return imagePointer{id: attachments[0], attachment: true}, true
	}
	return imagePointer{}, false
}

// The legacy parser also accepts IDs in text. Start network work only for
// a structured pointer in image tool output or an image content patch.
func streamImagePointer(ev map[string]any, want imagePointer) bool {
	match := func(v any) bool {
		asset, _ := v.(map[string]any)
		if excludedImageAsset(asset) {
			return false
		}
		ptr := strAny(asset["asset_pointer"], "")
		if raw, ok := v.(string); ok {
			ptr = raw
		}
		if want.attachment {
			return ptr == "sediment://"+want.id
		}
		return ptr == "file-service://"+want.id || ptr == want.id && bareStreamFileID(ptr)
	}
	for _, item := range []any{ev, ev["v"]} {
		m, _ := item.(map[string]any)
		msg, _ := m["message"].(map[string]any)
		if !imageGenerationOutput(msg) || excludedImageAsset(msg) {
			continue
		}
		content, _ := msg["content"].(map[string]any)
		if excludedImageAsset(content) {
			continue
		}
		parts, _ := content["parts"].([]any)
		for _, part := range parts {
			if asset, ok := part.(map[string]any); ok && match(asset) {
				return true
			}
		}
	}
	for _, item := range imagePatchOps(ev) {
		op, _ := item.(map[string]any)
		path := strAny(op["p"], "")
		if !strings.HasPrefix(path, "/message/content/parts/") || op["o"] == "remove" {
			continue
		}
		_, object := op["v"].(map[string]any)
		if (object || strings.HasSuffix(path, "/asset_pointer")) && match(op["v"]) {
			return true
		}
	}
	return false
}

func bareStreamFileID(id string) bool {
	return strings.HasPrefix(id, "file_") && imageResourcePattern.FindString(id) == id
}

func imagePatchOps(ev map[string]any) []any {
	if ev["o"] == "patch" {
		ops, _ := ev["v"].([]any)
		return ops
	}
	if ev["p"] != nil {
		return []any{ev}
	}
	return nil
}

// A snapshot of the same tool message supersedes its older pointers. Two
// different tool messages can contribute independent candidates to one turn.
func replacesStreamImage(ev map[string]any, cid, messageID string) bool {
	if next := upstreamTextMetaFromMap(ev).ConversationID; cid != "" && next != "" && next != cid {
		return true
	}
	for _, item := range []any{ev, ev["v"]} {
		m, _ := item.(map[string]any)
		msg, _ := m["message"].(map[string]any)
		if imageGenerationOutput(msg) && hasImageAssetPointer(msg["content"]) {
			id := strAny(msg["id"], "")
			return id == "" || messageID == "" || id == messageID
		}
	}
	for _, item := range imagePatchOps(ev) {
		op, _ := item.(map[string]any)
		path := strAny(op["p"], "")
		if !strings.HasPrefix(path, "/message/") {
			continue
		}
		if (strings.HasSuffix(path, "/is_preview") && op["v"] == true) || (strings.HasSuffix(path, "/generation") && op["v"] == false) {
			return true
		}
		if path == "/message/metadata" && op["o"] != "remove" {
			meta, _ := op["v"].(map[string]any)
			if excludedImageAsset(meta) {
				return true
			}
		}
		if !strings.HasPrefix(path, "/message/content/parts") {
			continue
		}
		if op["o"] == "remove" || op["o"] == "replace" && (hasImageAssetPointer(op["v"]) || strings.HasSuffix(path, "/asset_pointer")) {
			return true
		}
	}
	return false
}

func (d *sseImageDownload) matches(cid string, files, attachments []string) bool {
	p, ok := firstStreamImage(files, attachments)
	return !d.discarded && ok && d.cid == cid && d.pointer == p
}

func (d *sseImageDownload) discard(metrics *imageTimings) {
	if d != nil && !d.discarded {
		d.discarded = true
		d.stop()
		metrics.add("sse_prefetch_discarded", 1)
	}
}

func (d *sseImageDownload) stop() {
	if d != nil {
		d.cancel()
		<-d.done
		if p := d.preparedPNG; p != nil {
			p.cancel()
			<-p.done
		}
	}
}

func (c *UpstreamClient) startSSEImageDownload(ctx context.Context, cid string, p imagePointer, precompress bool) *sseImageDownload {
	fetch, cancel := context.WithTimeout(ctx, 10*time.Second)
	d := &sseImageDownload{cid: cid, pointer: p, cancel: cancel, resolved: make(chan struct{}), done: make(chan struct{})}
	imageTimingFrom(ctx).add("sse_prefetch_starts", 1)
	go func() {
		defer close(d.done)
		defer cancel()
		d.started = time.Now()
		d.data, d.err = d.fetch(fetch, c)
		d.finished = time.Now()
		if precompress && d.err == nil && fetch.Err() == nil && generatedPNG(d.data) {
			d.preparedPNG = startPNGPreparation(ctx, d.data)
		}
	}()
	return d
}

func (d *sseImageDownload) fetch(ctx context.Context, c *UpstreamClient) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	urls, err := d.pointer.resolve(ctx, c, d.cid)
	close(d.resolved)
	if err != nil {
		return nil, err
	}
	if len(urls) == 0 {
		return nil, errImageURLNotReady
	}
	end := imageStage(ctx, "download_ms")
	data, err := c.downloadLimited(ctx, urls[0], 32<<20)
	end()
	if err != nil {
		return nil, imageDownloadFailure(urls[0], err)
	}
	if err := validateSSEImage(ctx, data); err != nil {
		return nil, err
	}
	return data, nil
}

func validateSSEImage(ctx context.Context, data []byte) error {
	defer imageStage(ctx, "validate_ms")()
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 {
		return errSSEImageInvalid
	}
	if cfg.Width > 16384 || cfg.Height > 16384 || cfg.Width*cfg.Height > 4096*4096 {
		return errSSEImageTooLarge
	}
	if _, _, err := image.Decode(webReferenceReader{ctx, bytes.NewReader(data)}); err != nil {
		return errSSEImageInvalid
	}
	return ctx.Err()
}

// The resolve budget starts at stream end. Once an address has been obtained
// the in-flight download keeps its own timeout, just like a normal download.
func (d *sseImageDownload) join(ctx, resolveCtx context.Context) ([]byte, error) {
	metrics := imageTimingFrom(ctx)
	select {
	case <-d.resolved:
	case <-d.done:
	case <-resolveCtx.Done():
		d.stop()
		return nil, imageDeadline(resolveCtx.Err(), "image_poll_timeout", "查询生图结果")
	}
	<-d.done
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	metrics.add("sse_prefetch_wait_ms", max(0, d.finished.Sub(d.streamEnd).Milliseconds()))
	if d.err == nil {
		d.used = true
		metrics.add("sse_prefetch_hits", 1)
		metrics.add("sse_prefetch_overlap_ms", max(0, min(d.finished.Sub(d.started), d.streamEnd.Sub(d.started)).Milliseconds()))
		metrics.add("sse_after_prefetch_ms", max(0, d.streamEnd.Sub(d.finished).Milliseconds()))
		return d.data, nil
	}
	metrics.add("sse_prefetch_errors", 1)
	return nil, d.err
}

// An early miss may already be stale when the stream ends. Permanent errors
// still take the normal candidate/error path, without restarting retries.
func (d *sseImageDownload) retryAfterStream() bool {
	if imageURLNotReady(d.err) {
		return d.finished.Before(d.streamEnd)
	}
	// Transport errors already exhausted the normal retry budget. Only the
	// speculative timeout and validation limits warrant a fresh attempt.
	return errors.Is(d.err, context.DeadlineExceeded) || errors.Is(d.err, errSSEImageTooLarge) || errors.Is(d.err, errSSEImageInvalid)
}
