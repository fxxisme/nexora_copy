package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"net"
	stdhttp "net/http"
	"net/url"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	http "github.com/bogdanfinn/fhttp"
)

var errImageStoragePUT = errors.New("image upload failed")
var errImageUploadLimited = errors.New("image reference upload temporarily rate limited")

// A storage PUT can be throttled by the storage provider, independently of
// the account. Only an explicit files API limit affects upload eligibility.
func isImageUploadLimited(err error) bool {
	if imageSetupDenial(err) != nil {
		return false
	}
	if errors.Is(err, errImageUploadLimited) {
		return true
	}
	var status *upstreamStatusError
	if errors.Is(err, errImageStoragePUT) || !errors.As(err, &status) {
		return false
	}
	path, _, _ := strings.Cut(status.Path, "?")
	if path != "/backend-api/files" && !(strings.HasPrefix(path, "/backend-api/files/") && strings.HasSuffix(path, "/uploaded")) {
		return false
	}
	code, message := accountResponseFields(status.Body)
	if status.StatusCode == 429 {
		return limitReason(message) != reasonQuota
	}
	if status.StatusCode != 400 && status.StatusCode != 403 {
		return false
	}
	switch strings.ToLower(code) {
	case "file_upload_limit_reached", "file_upload_rate_limit_exceeded", "upload_limit_reached", "upload_rate_limited":
		return true
	}
	return strings.Contains(strings.ToLower(message), "file upload limit")
}

// approvedAt is published by closing approved. All files in one turn wait
// for the same decision and retain their independent upload time budgets.
type imageUploadGate struct {
	approved   chan struct{}
	approvedAt time.Time
}

func (gate *imageUploadGate) wait(ctx context.Context, started, allocated time.Time) error {
	var decision time.Time
	select {
	case <-ctx.Done():
		decision = time.Now()
	case <-gate.approved:
		decision = gate.approvedAt
	}
	metrics := imageTimingFrom(ctx)
	metrics.add("upload_allocate_overlap_ms", max(0, min(allocated.Sub(started), decision.Sub(started)).Milliseconds()))
	metrics.add("upload_plan_wait_ms", max(0, decision.Sub(allocated).Milliseconds()))
	return ctx.Err()
}

func (c *UpstreamClient) uploadImage(ctx context.Context, data []byte, name string, timeout time.Duration) (map[string]any, error) {
	return c.uploadImageWithGate(ctx, data, name, timeout, nil)
}

func (c *UpstreamClient) allocateImageUpload(ctx context.Context, meta map[string]any) (map[string]any, error) {
	defer imageBreakdown(ctx, "upload_allocate_ms")()
	resp, err := c.do(ctx, http.MethodPost, "/backend-api/files", map[string]string{"Content-Type": "application/json", "Accept": "application/json"}, meta, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var up map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&up); err != nil {
		return nil, fmt.Errorf("decode image upload metadata: %w", err)
	}
	if strAny(up["upload_url"], "") == "" || strAny(up["file_id"], "") == "" {
		return nil, errors.New("file upload metadata missing")
	}
	return up, nil
}

func (c *UpstreamClient) uploadImageWithGate(parent context.Context, data []byte, name string, timeout time.Duration, gate *imageUploadGate) (map[string]any, error) {
	if timeout <= 0 {
		timeout = defaultImageUploadSeconds * time.Second
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	mimeType := stdhttp.DetectContentType(data)
	ext := ".bin"
	switch mimeType {
	case "image/jpeg", "image/png", "image/webp", "image/gif":
		ext = imageFileExtension(data)
	case "image/bmp":
		ext = ".bmp"
	case "image/x-icon":
		ext = ".ico"
	}
	name = strings.TrimSuffix(name, filepath.Ext(name)) + ext
	traceLogf(ctx, "│  ├─ upload image begin name=%s bytes=%d", name, len(data))
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		cfg.Width = 1024
		cfg.Height = 1024
	}
	meta := map[string]any{"file_name": name, "file_size": len(data), "use_case": "multimodal", "width": cfg.Width, "height": cfg.Height}
	traceLogf(ctx, "│  │  image metadata width=%d height=%d mime=%s", cfg.Width, cfg.Height, mimeType)
	allocating := time.Now()
	up, err := c.allocateImageUpload(ctx, meta)
	if err != nil {
		return nil, imageFailureAt(imageBeforeSubmit, "upload_allocate", err)
	}
	if gate != nil {
		// Pause only the file budget while waiting for approval. Caller
		// cancellation and the preflight's own deadline remain authoritative.
		allocated := time.Now()
		remaining := timeout - allocated.Sub(started)
		cancel()
		if remaining <= 0 {
			return nil, context.DeadlineExceeded
		}
		if err := gate.wait(parent, allocating, allocated); err != nil {
			return nil, err
		}
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(parent, remaining)
		defer stop()
	}
	finish := imageBreakdown(ctx, "upload_put_ms")
	err = c.putImage(ctx, strAny(up["upload_url"], ""), data, mimeType, timeout)
	finish()
	if err != nil {
		return nil, imageFailureAt(imageBeforeSubmit, "upload_put", fmt.Errorf("%w: %w", errImageStoragePUT, err))
	}
	defer imageBreakdown(ctx, "upload_confirm_ms")()
	fileID := strAny(up["file_id"], "")
	done := fmt.Sprintf("/backend-api/files/%s/uploaded", fileID)
	headers := map[string]string{"Content-Type": "application/json", "Accept": "application/json"}
	var resp *http.Response
	if _, imageAttempt := ctx.Value(imagePreflightKey{}).(imagePreflightAttempt); imageAttempt {
		resp, err = c.postImageSetup(ctx, done, headers, map[string]any{})
	} else {
		resp, err = c.do(ctx, http.MethodPost, done, headers, map[string]any{}, false)
	}
	if err != nil {
		return nil, imageFailureAt(imageBeforeSubmit, "upload_confirm", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	traceLogf(ctx, "│  └─ upload image done file_id=%s", maskedValue(fileID))
	uploaded := map[string]any{"file_id": fileID, "file_name": name, "file_size": len(data), "mime_type": mimeType, "width": cfg.Width, "height": cfg.Height}
	if libraryID := strings.TrimSpace(strAny(up["library_file_id"], "")); libraryID != "" {
		uploaded["library_file_id"] = libraryID
	}
	return uploaded, nil
}

var imagePUTClient = newImagePUTClient()

func newImagePUTClient() *stdhttp.Client {
	t := stdhttp.DefaultTransport.(*stdhttp.Transport).Clone()
	t.MaxIdleConnsPerHost = 32
	t.MaxIdleConns = 128
	t.ResponseHeaderTimeout = 30 * time.Second
	// Signed object URLs can outlive idle sockets. Reuse TLS sessions for
	// subsequent connections to that storage host, never the signed URLs.
	if t.TLSClientConfig == nil {
		t.TLSClientConfig = &tls.Config{}
	}
	t.TLSClientConfig.ClientSessionCache = tls.NewLRUClientSessionCache(64)
	return &stdhttp.Client{Transport: t}
}

func (c *UpstreamClient) putImage(ctx context.Context, uploadURL string, data []byte, mimeType string, timeout time.Duration) (result error) {
	started := time.Now()
	defer func() {
		serviceMetrics.uploadMS.Add(time.Since(started).Milliseconds())
		if result != nil {
			serviceMetrics.failures.Add(1)
		}
		serviceMetrics.uploads.Add(1)
	}()
	if timeout <= 0 {
		timeout = defaultImageUploadSeconds * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	putReq, err := stdhttp.NewRequestWithContext(ctx, stdhttp.MethodPut, uploadURL, bytes.NewReader(data))
	if err != nil {
		return errors.New("invalid image upload URL")
	}
	putReq.ContentLength = int64(len(data))
	putReq.Header.Set("Content-Type", mimeType)
	putReq.Header.Set("x-ms-blob-type", "BlockBlob")
	putReq.Header.Set("x-ms-version", "2020-04-08")
	putReq.Header.Set("Origin", chatGPTBaseURL)
	putReq.Header.Set("Referer", chatGPTBaseURL+"/")
	putReq.Header.Set("User-Agent", c.userAgent)
	putReq.Header.Set("Accept", "application/json, text/plain, */*")
	putReq.Header.Set("Accept-Language", "en-US,en;q=0.8")
	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt > 1 {
			serviceMetrics.retries.Add(1)
			imageTimingFrom(ctx).add("upload_put_retries", 1)
		}
		start := time.Now()
		// Relax the idle threshold on slower links. All attempts still
		// share the caller's original per-file deadline.
		resp, err := sendImagePUT(putReq, (5*time.Second)<<(attempt-1))
		delay := time.Duration(attempt) * 300 * time.Millisecond
		retry := false
		if err == nil {
			status := resp.StatusCode
			if status >= 200 && status < 300 {
				traceLogf(ctx, "object storage PUT ok attempt=%d duration=%s", attempt, traceHTTPDuration(start))
				return nil
			}
			err = fmt.Errorf("status=%d", status)
			retry = status == 408 || status == 429 || status == 500 || status == 502 || status == 503 || status == 504
			delay = max(delay, retryAfterDuration(resp.Header.Get("Retry-After"), time.Now()))
		} else {
			var ue *url.Error
			if errors.As(err, &ue) {
				err = ue.Err
			}
			var ne net.Error
			retry = (errors.As(err, &ne) && (ne.Timeout() || ne.Temporary())) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ENETUNREACH)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		traceLogf(ctx, "object storage PUT failed attempt=%d duration=%s error=%v", attempt, traceHTTPDuration(start), err)
		deadline, _ := ctx.Deadline()
		if !retry || !imageRetriesEnabled(ctx) || attempt >= 3 || delay >= time.Until(deadline) {
			return err
		}
		if _, tracked := ctx.Value(imagePreflightKey{}).(imagePreflightAttempt); tracked {
			recordImageAttemptFailure(ctx, imageFailureAt(imageBeforeSubmit, "upload_put", fmt.Errorf("%w: %w", errImageStoragePUT, err)), "step")
		}
		endBackoff := imageBreakdown(ctx, "upload_put_backoff_ms")
		select {
		case <-ctx.Done():
			endBackoff()
			return ctx.Err()
		case <-time.After(delay):
			endBackoff()
		}
	}
}
