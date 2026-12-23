package app

import (
	"bytes"
	"context"
	"errors"
	"image"
	"os"
	"os/exec"
	"time"
)

var pngUploadCompressionSlots = make(chan struct{}, 2)

var errGeneratedPNGCompression = errors.New("成图 PNG 压缩未得到更小的有效图片，已停止上传")

func generatedPNG(data []byte) bool {
	return bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n"))
}

// Speculative work is local only. Ownership passes to the selected result;
// a superseded candidate cancels and joins its own compressor.
type imagePNGPreparation struct {
	cancel                       context.CancelFunc
	done                         chan struct{}
	started, finished, streamEnd time.Time
	data                         []byte
}

func startPNGPreparation(ctx context.Context, data []byte) *imagePNGPreparation {
	state := imageRequestFrom(ctx)
	if state != nil {
		// The account lease ends at download, before the result is saved.
		ctx = state.encodingCtx
	}
	ctx, cancel := context.WithCancel(ctx)
	p := &imagePNGPreparation{cancel: cancel, done: make(chan struct{})}
	run := func() {
		defer close(p.done)
		defer cancel()
		p.started = time.Now()
		end := imageStage(ctx, "png_precompress_ms")
		p.data = quantizeGeneratedPNG(ctx, data, "png")
		p.finished = time.Now()
		end()
	}
	if state != nil {
		state.encoders.Go(run)
	} else {
		go run()
	}
	return p
}

func (p *imagePNGPreparation) wait(ctx context.Context) {
	select {
	case <-p.done:
	case <-ctx.Done():
		p.cancel()
		<-p.done
	}
}

func (cfg imageStorageSettings) prepareGeneratedImage(ctx context.Context, data []byte, prepared *imagePNGPreparation) ([]byte, error) {
	if !cfg.CompressGeneratedBeforeUpload || !generatedPNG(data) {
		return data, nil
	}
	var compressed []byte
	if prepared != nil {
		prepared.wait(ctx)
		m := imageTimingFrom(ctx)
		m.add("png_sse_overlap_ms", max(0, min(prepared.finished.Sub(prepared.started), prepared.streamEnd.Sub(prepared.started)).Milliseconds()))
		m.add("png_after_sse_ms", max(0, min(prepared.finished.Sub(prepared.started), prepared.finished.Sub(prepared.streamEnd)).Milliseconds()))
		compressed = prepared.data
	} else {
		compressed = compressPNGForUpload(ctx, data)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(compressed) >= len(data) && cfg.Mode != "local" {
		return nil, errGeneratedPNGCompression
	}
	return compressed, nil
}

// compressPNGForUpload prepares generated PNGs for local or remote storage, retaining
// the original when pngquant cannot produce a smaller PNG with the same size.
func compressPNGForUpload(ctx context.Context, data []byte) []byte {
	return quantizeGeneratedPNG(ctx, data, "store")
}

func quantizeGeneratedPNG(ctx context.Context, data []byte, stage string) []byte {
	original, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || format != "png" {
		return data
	}

	compressCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	endQueue := imageBreakdown(ctx, stage+"_compress_queue_ms")
	select {
	case pngUploadCompressionSlots <- struct{}{}:
		endQueue()
		defer func() { <-pngUploadCompressionSlots }()
	case <-compressCtx.Done():
		endQueue()
		traceLogf(ctx, "│  │  pngquant skipped: %v", compressCtx.Err())
		return data
	}
	defer imageBreakdown(ctx, stage+"_compress_ms")()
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
	if result.Width > 16384 || result.Height > 16384 || result.Width*result.Height > 4096*4096 {
		return data
	}
	if _, _, err := image.Decode(webReferenceReader{compressCtx, bytes.NewReader(compressed)}); err != nil {
		return data
	}
	traceLogf(ctx, "│  │  pngquant compressed bytes=%d -> %d", len(data), len(compressed))
	return compressed
}
