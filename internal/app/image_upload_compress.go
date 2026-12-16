package app

import (
	"bytes"
	"context"
	"image"
	"os"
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
	if err := compressCtx.Err(); err != nil {
		traceLogf(ctx, "│  │  pngquant skipped: %v", err)
		return data
	}
	// Spool subprocess output to disk so it cannot grow the Go heap unchecked.
	output, err := os.CreateTemp("", "nexora-pngquant-*.png")
	if err != nil {
		traceLogf(ctx, "│  │  pngquant skipped: create output: %v", err)
		return data
	}
	defer os.Remove(output.Name())
	defer output.Close()
	cmd := exec.CommandContext(compressCtx, "pngquant", "--quality=65-85", "--speed=6", "--skip-if-larger", "-")
	cmd.Stdin = bytes.NewReader(data)
	cmd.Stdout = output
	// Bound quantization threads for both OpenMP and Rayon builds.
	cmd.Env = append(cmd.Environ(), "OMP_NUM_THREADS=1", "OMP_THREAD_LIMIT=1", "RAYON_NUM_THREADS=1")
	if err := cmd.Run(); err != nil {
		traceLogf(ctx, "│  │  pngquant skipped: %v", err)
		return data
	}
	stat, err := output.Stat()
	if err != nil {
		traceLogf(ctx, "│  │  pngquant skipped: stat output: %v", err)
		return data
	}
	if stat.Size() == 0 || stat.Size() >= int64(len(data)) {
		return data
	}
	compressed, err := os.ReadFile(output.Name())
	if err != nil {
		traceLogf(ctx, "│  │  pngquant skipped: read output: %v", err)
		return data
	}
	result, format, err := image.DecodeConfig(bytes.NewReader(compressed))
	if err != nil || format != "png" || result.Width != original.Width || result.Height != original.Height {
		return data
	}
	traceLogf(ctx, "│  │  pngquant compressed bytes=%d -> %d", len(data), len(compressed))
	return compressed
}
