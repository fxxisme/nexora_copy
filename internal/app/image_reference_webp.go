package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"image"
	"io"
	"sync"
	"time"

	"github.com/kolesa-team/go-webp/v2/encoder"
)

const (
	webReferenceMaxOriginalEdge  = 2048
	webReferenceMaxOriginalBytes = 3 << 20
)

var webReferenceSlots = make(chan struct{}, 2)

// Across different requests only work in progress is shared. Completed
// results are retained only by the originating request's reference map.
var webReferenceFlights sync.Map // [sha256.Size]byte -> *webReferenceFlight

type webReferenceFlight struct {
	done    chan struct{}
	encoded []byte
	retry   bool
}

type webReferenceReader struct {
	ctx context.Context
	src *bytes.Reader
}

func (r webReferenceReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}

// Inspect chunk/segment headers, not arbitrary text or compressed pixels.
// Treat malformed lengths conservatively and leave the original intact.
func preserveWebReference(data []byte, format string) bool {
	switch format {
	case "png":
		for pos := 8; pos+12 <= len(data); {
			n := binary.BigEndian.Uint32(data[pos:])
			if uint64(n) > uint64(len(data)-pos-12) {
				return true
			}
			switch string(data[pos+4 : pos+8]) {
			case "acTL", "eXIf", "iCCP":
				return true
			case "IEND":
				return pos+12 != len(data)
			}
			pos += 12 + int(n)
		}
	case "jpeg":
		for pos := 2; pos+4 <= len(data) && data[pos] == 0xff; {
			marker := data[pos+1]
			if marker == 0xff { // marker padding
				pos++
				continue
			}
			if marker == 0xda { // start of scan
				return false
			}
			n := int(binary.BigEndian.Uint16(data[pos+2:]))
			if n < 2 || n > len(data)-pos-2 {
				return true
			}
			body := data[pos+4 : pos+2+n]
			if (marker == 0xe1 && bytes.HasPrefix(body, []byte("Exif\x00\x00"))) ||
				(marker == 0xe2 && bytes.HasPrefix(body, []byte("ICC_PROFILE\x00"))) {
				return true
			}
			pos += 2 + n
		}
	}
	return true
}

// Avoid retaining a second copy when WebP would not reduce the upload.
type webReferenceOutput struct {
	buf   bytes.Buffer
	limit int
}

func (out *webReferenceOutput) Write(p []byte) (int, error) {
	if len(p) >= out.limit-out.buf.Len() {
		return 0, io.ErrShortWrite
	}
	return out.buf.Write(p)
}

// Only the Web generation path prepares references. The caller's original
// bytes remain available for retries, usage accounting and other routes.
func prepareWebImageReference(ctx context.Context, data []byte) []byte {
	if ctx.Err() != nil || len(data) > maxImageReferenceBytes {
		return data
	}
	cfg, format, err := image.DecodeConfig(webReferenceReader{ctx, bytes.NewReader(data)})
	if err != nil || (format != "png" && format != "jpeg") {
		return data
	}
	// These are conversion triggers, not resize targets. Small references
	// bypass hashing, pixel decoding and the shared encoder queue entirely.
	if max(cfg.Width, cfg.Height) <= webReferenceMaxOriginalEdge && len(data) <= webReferenceMaxOriginalBytes {
		imageTimingFrom(ctx).add("webp_within_limits", 1)
		return data
	}
	// The static encoder does not carry over animation, EXIF orientation or
	// color profiles. Preserve these inputs instead of changing their appearance.
	if preserveWebReference(data, format) {
		traceLogf(ctx, "reference webp skipped: animation or image metadata")
		return data
	}
	// Bound decoded memory independently of the input's compressed size.
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 16383 || cfg.Height > 16383 || cfg.Width*cfg.Height > 16_000_000 {
		traceLogf(ctx, "reference webp skipped: dimensions=%dx%d", cfg.Width, cfg.Height)
		return data
	}

	defer imageStage(ctx, "webp_ms")()
	encodeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	key := sha256.Sum256(data)
	state := imageRequestFrom(ctx)
	if state == nil {
		return sharedWebImageReference(encodeCtx, data, cfg, format, key)
	}
	entry, loaded := state.references.LoadOrStore(key, &webReferenceFlight{done: make(chan struct{})})
	flight := entry.(*webReferenceFlight)
	if !loaded {
		state.encoders.Go(func() {
			defer close(flight.done)
			// A preflight rejection only stops its waiter, not other outputs
			// or the next attempt. The owning request cancels and joins us.
			owner, stop := context.WithTimeout(state.encodingCtx, 10*time.Second)
			defer stop()
			result := sharedWebImageReference(owner, data, cfg, format, key)
			if len(result) < len(data) {
				flight.encoded = result
			}
			// A nil result records "use the original" without pinning it.
		})
	} else {
		defer imageBreakdown(ctx, "webp_shared_wait_ms")()
	}
	select {
	case <-flight.done:
		if flight.encoded != nil && ctx.Err() == nil {
			if loaded {
				imageTimingFrom(ctx).add("webp_reused", 1)
			}
			return flight.encoded
		}
	case <-ctx.Done():
	}
	return data
}

func sharedWebImageReference(encodeCtx context.Context, data []byte, cfg image.Config, format string, key [sha256.Size]byte) []byte {
	for encodeCtx.Err() == nil {
		flight := &webReferenceFlight{done: make(chan struct{})}
		actual, loaded := webReferenceFlights.LoadOrStore(key, flight)
		if !loaded {
			defer close(flight.done)
			defer webReferenceFlights.Delete(key)
			result := encodeWebImageReference(encodeCtx, data, cfg, format)
			if len(result) < len(data) {
				flight.encoded = result
			} else if encodeCtx.Err() != nil {
				// Another caller may still have time left in its own budget.
				flight.retry = true
			}
			return result
		}
		other := actual.(*webReferenceFlight)
		end := imageBreakdown(encodeCtx, "webp_shared_wait_ms")
		select {
		case <-other.done:
			end()
			if other.retry {
				continue
			}
			if other.encoded != nil && encodeCtx.Err() == nil {
				imageTimingFrom(encodeCtx).add("webp_reused", 1)
				return other.encoded
			}
			return data
		case <-encodeCtx.Done():
			end()
			return data
		}
	}
	return data
}

func encodeWebImageReference(ctx context.Context, data []byte, cfg image.Config, format string) []byte {
	endQueue := imageBreakdown(ctx, "webp_queue_ms")
	select {
	case webReferenceSlots <- struct{}{}:
		endQueue()
		defer func() { <-webReferenceSlots }()
	case <-ctx.Done():
		endQueue()
		traceLogf(ctx, "reference webp skipped: %v", ctx.Err())
		return data
	}

	started := time.Now()
	endDecode := imageBreakdown(ctx, "webp_decode_ms")
	src, _, err := image.Decode(webReferenceReader{ctx, bytes.NewReader(data)})
	endDecode()
	if err != nil || ctx.Err() != nil {
		return data
	}
	defer imageBreakdown(ctx, "webp_encode_ms")()
	imageTimingFrom(ctx).add("webp_encodes", 1)
	opts, err := encoder.NewLossyEncoderOptions(encoder.PresetDefault, 85)
	if err != nil {
		traceLogf(ctx, "reference webp skipped: %v", err)
		return data
	}
	// Use the encoder's process-wide helper budget without admitting more
	// decoded images into memory or changing the quality/method.
	opts.ThreadLevel = true
	enc, err := encoder.NewEncoder(src, opts)
	if err != nil {
		traceLogf(ctx, "reference webp skipped: %v", err)
		return data
	}
	defer enc.Release()
	out := webReferenceOutput{limit: len(data)}
	if err := enc.EncodeContext(ctx, &out); err != nil {
		if err == io.ErrShortWrite {
			traceLogf(ctx, "reference webp skipped: not smaller")
			return data
		}
		traceLogf(ctx, "reference webp skipped: %v", err)
		return data
	}
	encoded := out.buf.Bytes()
	if len(encoded) < 12 || int(binary.LittleEndian.Uint32(encoded[4:8])) != len(encoded)-8 {
		traceLogf(ctx, "reference webp skipped: incomplete output")
		return data
	}
	result, resultFormat, err := image.DecodeConfig(bytes.NewReader(encoded))
	if err != nil || resultFormat != "webp" || result.Width != cfg.Width || result.Height != cfg.Height {
		traceLogf(ctx, "reference webp skipped: invalid output or changed dimensions")
		return data
	}
	traceLogf(ctx, "reference webp quality=85 source=%s dimensions=%dx%d bytes=%d -> %d duration=%s", format, cfg.Width, cfg.Height, len(data), len(encoded), traceHTTPDuration(started))
	return encoded
}
