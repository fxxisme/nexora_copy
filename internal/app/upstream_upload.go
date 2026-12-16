package app

import (
	"bytes"
	"context"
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

func (c *UpstreamClient) uploadImage(ctx context.Context, data []byte, name string, timeout time.Duration) (map[string]any, error) {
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
	path := "/backend-api/files"
	meta := map[string]any{"file_name": name, "file_size": len(data), "use_case": "multimodal", "width": cfg.Width, "height": cfg.Height}
	traceLogf(ctx, "│  │  image metadata width=%d height=%d mime=%s", cfg.Width, cfg.Height, mimeType)
	resp, err := c.do(ctx, http.MethodPost, path, map[string]string{"Content-Type": "application/json", "Accept": "application/json"}, meta, false)
	if err != nil {
		return nil, err
	}
	var up map[string]any
	err = json.NewDecoder(resp.Body).Decode(&up)
	resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("decode image upload metadata: %w", err)
	}
	uploadURL := strAny(up["upload_url"], "")
	fileID := strAny(up["file_id"], "")
	if uploadURL == "" || fileID == "" {
		return nil, errors.New("file upload metadata missing")
	}
	if err := c.putImage(ctx, uploadURL, data, mimeType, timeout); err != nil {
		return nil, fmt.Errorf("%w: %w", errImageStoragePUT, err)
	}
	done := fmt.Sprintf("/backend-api/files/%s/uploaded", fileID)
	resp, err = c.do(ctx, http.MethodPost, done, map[string]string{"Content-Type": "application/json", "Accept": "application/json"}, map[string]any{}, false)
	if err != nil {
		return nil, err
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

var imagePUTClient = func() *stdhttp.Client {
	t := stdhttp.DefaultTransport.(*stdhttp.Transport).Clone()
	t.MaxIdleConnsPerHost = 32
	t.MaxIdleConns = 128
	t.ResponseHeaderTimeout = 30 * time.Second
	return &stdhttp.Client{Transport: t}
}()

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
		timeout = 120 * time.Second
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
		req := putReq.Clone(ctx)
		if attempt > 1 {
			serviceMetrics.retries.Add(1)
		}
		req.Body, _ = putReq.GetBody()
		start := time.Now()
		resp, err := imagePUTClient.Do(req)
		delay := time.Duration(attempt) * 300 * time.Millisecond
		retry := false
		if err == nil {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 8192))
			resp.Body.Close()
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
		if !retry || attempt >= 3 || delay >= time.Until(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}
