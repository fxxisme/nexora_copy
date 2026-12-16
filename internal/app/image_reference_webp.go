package app

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"io"
	"time"

	"github.com/kolesa-team/go-webp/v2/encoder"
)

var webReferenceSlots = make(chan struct{}, 2)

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
	encodeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cfg, format, err := image.DecodeConfig(webReferenceReader{encodeCtx, bytes.NewReader(data)})
	if err != nil || (format != "png" && format != "jpeg") {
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

	select {
	case webReferenceSlots <- struct{}{}:
		defer func() { <-webReferenceSlots }()
	case <-encodeCtx.Done():
		traceLogf(ctx, "reference webp skipped: %v", encodeCtx.Err())
		return data
	}

	started := time.Now()
	src, _, err := image.Decode(webReferenceReader{encodeCtx, bytes.NewReader(data)})
	if err != nil || encodeCtx.Err() != nil {
		return data
	}
	opts, err := encoder.NewLossyEncoderOptions(encoder.PresetDefault, 85)
	if err != nil {
		traceLogf(ctx, "reference webp skipped: %v", err)
		return data
	}
	enc, err := encoder.NewEncoder(src, opts)
	if err != nil {
		traceLogf(ctx, "reference webp skipped: %v", err)
		return data
	}
	defer enc.Release()
	out := webReferenceOutput{limit: len(data)}
	if err := enc.EncodeContext(encodeCtx, &out); err != nil {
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
