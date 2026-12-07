package app

import (
	"bytes"
	"context"
	"image"
	"os/exec"
	"time"
)

var pngUploadCompressionSlots = make(chan struct{}, 2)

// compressPNGForUpload prepares generated PNGs for remote storage, retaining
// the original when pngquant cannot produce a smaller PNG with the same size.
func compressPNGForUpload(ctx context.Context, data []byte) []byte {
	original, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || format != "png" {
		return data
	}

	compressCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	select {
	case pngUploadCompressionSlots <- struct{}{}:
		defer func() { <-pngUploadCompressionSlots }()
	case <-compressCtx.Done():
		traceLogf(ctx, "│  │  pngquant skipped: %v", compressCtx.Err())
		return data
	}
	cmd := exec.CommandContext(compressCtx, "pngquant", "--quality=65-85", "--speed=6", "--skip-if-larger", "-")
	cmd.Stdin = bytes.NewReader(data)
	var output bytes.Buffer
	cmd.Stdout = &output
	if err := cmd.Run(); err != nil {
		traceLogf(ctx, "│  │  pngquant skipped: %v", err)
		return data
	}
	if output.Len() == 0 || output.Len() >= len(data) {
		return data
	}
	compressed := output.Bytes()
	result, format, err := image.DecodeConfig(bytes.NewReader(compressed))
	if err != nil || format != "png" || result.Width != original.Width || result.Height != original.Height {
		return data
	}
	traceLogf(ctx, "│  │  pngquant compressed bytes=%d -> %d", len(data), len(compressed))
	return compressed
}
