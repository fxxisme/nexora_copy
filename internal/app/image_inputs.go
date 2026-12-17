package app

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
)

const (
	maxImageReferenceBytes = 50 << 20
	maxImageInputBytes     = 100 << 20
	maxImageInputs         = 16
	maxImageRedirects      = 3
	maxImageJSONBytes      = 140 << 20
)

type imageEditRequest struct {
	Prompt         string
	Model          string
	N              int
	Size           string
	Resolution     string
	Quality        string
	ResponseFormat string
	Inputs         [][]byte
	Markup         []byte
}

var imageFetchSlots = make(chan struct{}, 8)

type imageURLInputError struct {
	index int // 1-based reference number; zero denotes markup
	err   error
}

func (e *imageURLInputError) Error() string {
	if e.index == 0 {
		return "markup: " + e.err.Error()
	}
	return fmt.Sprintf("reference image %d: %s", e.index, e.err)
}

func (e *imageURLInputError) Unwrap() error { return e.err }

// Keep remote failures distinct from local URL and size validation errors.
type imageURLFetchError struct {
	reason string
	dns    *imageDNSFailure
}

func (e *imageURLFetchError) Error() string { return "image_url fetch failed: " + e.reason }

func imageURLNetworkError(err error) error {
	// url.Error can contain a signed URL. Only expose a bounded reason.
	var netErr net.Error
	var certErr *tls.CertificateVerificationError
	switch {
	case errors.Is(err, context.Canceled):
		return &imageURLFetchError{reason: "request canceled"}
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return &imageURLFetchError{reason: "timeout"}
	case errors.As(err, &certErr):
		return &imageURLFetchError{reason: "TLS certificate verification failed"}
	default:
		return &imageURLFetchError{reason: "connection failed"}
	}
}

func parseImageEditRequest(r *http.Request) (imageEditRequest, error) {
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]))
	if contentType == "application/json" {
		return parseJSONImageEditRequest(r)
	}
	if contentType != "" && contentType != "multipart/form-data" {
		return imageEditRequest{}, errors.New("content-type must be multipart/form-data or application/json")
	}
	return parseMultipartImageEditRequest(r)
}

func parseJSONImageEditRequest(r *http.Request) (imageEditRequest, error) {
	decoder := json.NewDecoder(io.LimitReader(r.Body, maxImageJSONBytes+1))
	var body map[string]any
	if err := decoder.Decode(&body); err != nil {
		return imageEditRequest{}, errors.New("invalid JSON body")
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return imageEditRequest{}, errors.New("invalid JSON body")
	}
	return parseJSONImageEditBody(r.Context(), body)
}

func parseJSONImageEditBody(ctx context.Context, body map[string]any) (imageEditRequest, error) {
	if body == nil {
		return imageEditRequest{}, errors.New("JSON body must be an object")
	}
	prompt := strings.TrimSpace(strAny(body["prompt"], ""))
	if prompt == "" {
		return imageEditRequest{}, errors.New("prompt is required")
	}
	n, err := parseImageCount(body["n"])
	if err != nil {
		return imageEditRequest{}, err
	}
	request := imageEditRequest{
		Prompt:         prompt,
		Model:          firstNonEmpty(strings.TrimSpace(strAny(body["model"], "")), "gpt-image-2"),
		N:              n,
		Size:           strings.TrimSpace(strAny(body["size"], "")),
		Resolution:     strings.TrimSpace(strAny(body["resolution"], "")),
		Quality:        strings.TrimSpace(strAny(body["quality"], "")),
		ResponseFormat: strings.TrimSpace(strAny(body["response_format"], "")),
	}
	if _, hasMask := body["mask"]; hasMask {
		if _, hasMarkup := body["markup"]; hasMarkup {
			return imageEditRequest{}, errors.New("markup and mask cannot be combined")
		}
		return imageEditRequest{}, errors.New("mask is not supported by the ChatGPT Web image route")
	}
	var sources []any
	for _, key := range []string{"images", "image", "image_url"} {
		if value, ok := body[key]; ok {
			sources = append(sources, value)
		}
	}
	if len(sources) == 0 {
		return imageEditRequest{}, errors.New("image file or image_url is required")
	}
	var reader imageSourceReader
	request.Inputs, err = reader.readImageSources(ctx, sources, maxImageInputs)
	if err != nil {
		return imageEditRequest{Model: request.Model}, err
	}
	if err := validateImageInputSet(request.Inputs); err != nil {
		return imageEditRequest{}, err
	}
	if markup, ok := body["markup"]; ok {
		request.Markup, err = reader.readMarkupSource(ctx, markup)
		if err != nil {
			return imageEditRequest{Model: request.Model}, err
		}
	}
	return request, nil
}

func parseMultipartImageEditRequest(r *http.Request) (imageEditRequest, error) {
	r.Body = http.MaxBytesReader(nil, r.Body, maxImageInputBytes+8<<20)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		return imageEditRequest{}, errors.New("invalid multipart form")
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	prompt := strings.TrimSpace(r.FormValue("prompt"))
	if prompt == "" {
		return imageEditRequest{}, errors.New("prompt is required")
	}
	n, err := parseImageCount(r.FormValue("n"))
	if err != nil {
		return imageEditRequest{}, err
	}
	request := imageEditRequest{
		Prompt:         prompt,
		Model:          firstNonEmpty(strings.TrimSpace(r.FormValue("model")), "gpt-image-2"),
		N:              n,
		Size:           strings.TrimSpace(r.FormValue("size")),
		Resolution:     strings.TrimSpace(r.FormValue("resolution")),
		Quality:        strings.TrimSpace(r.FormValue("quality")),
		ResponseFormat: strings.TrimSpace(r.FormValue("response_format")),
	}
	if r.MultipartForm == nil {
		return imageEditRequest{}, errors.New("image file is required")
	}
	if _, hasMaskFile := r.MultipartForm.File["mask"]; hasMaskFile {
		if _, hasMarkupFile := r.MultipartForm.File["markup"]; hasMarkupFile {
			return imageEditRequest{}, errors.New("markup and mask cannot be combined")
		}
		return imageEditRequest{}, errors.New("mask is not supported by the ChatGPT Web image route")
	}
	if _, hasMaskField := r.MultipartForm.Value["mask"]; hasMaskField {
		if _, hasMarkupFile := r.MultipartForm.File["markup"]; hasMarkupFile {
			return imageEditRequest{}, errors.New("markup and mask cannot be combined")
		}
		if _, hasMarkupField := r.MultipartForm.Value["markup"]; hasMarkupField {
			return imageEditRequest{}, errors.New("markup and mask cannot be combined")
		}
		return imageEditRequest{}, errors.New("mask is not supported by the ChatGPT Web image route")
	}
	for _, key := range []string{"image", "image[]"} {
		for _, header := range r.MultipartForm.File[key] {
			file, err := header.Open()
			if err != nil {
				return imageEditRequest{}, fmt.Errorf("open image file: %w", err)
			}
			data, readErr := readLimitedImage(file)
			closeErr := file.Close()
			if readErr != nil {
				return imageEditRequest{}, readErr
			}
			if closeErr != nil {
				return imageEditRequest{}, fmt.Errorf("close image file: %w", closeErr)
			}
			request.Inputs = append(request.Inputs, data)
		}
	}
	if err := validateImageInputSet(request.Inputs); err != nil {
		return imageEditRequest{}, err
	}
	if files := r.MultipartForm.File["markup"]; len(files) > 0 {
		if len(files) != 1 || len(r.MultipartForm.Value["markup"]) > 0 {
			return imageEditRequest{}, errors.New("exactly one markup image is allowed")
		}
		file, err := files[0].Open()
		if err != nil {
			return imageEditRequest{}, fmt.Errorf("open markup file: %w", err)
		}
		request.Markup, err = readLimitedImage(file)
		closeErr := file.Close()
		if err != nil {
			return imageEditRequest{}, err
		}
		if closeErr != nil {
			return imageEditRequest{}, fmt.Errorf("close markup file: %w", closeErr)
		}
	} else if values := r.MultipartForm.Value["markup"]; len(values) > 0 {
		if len(values) != 1 {
			return imageEditRequest{}, errors.New("exactly one markup image is allowed")
		}
		var reader imageSourceReader
		request.Markup, err = reader.readMarkupSource(r.Context(), values[0])
		if err != nil {
			return imageEditRequest{Model: request.Model}, err
		}
	}
	return request, nil
}

func (reader *imageSourceReader) readMarkupSource(ctx context.Context, source any) ([]byte, error) {
	images, err := reader.readImageSources(ctx, []any{source}, 1)
	if err != nil {
		var urlErr *imageURLInputError
		if errors.As(err, &urlErr) {
			return nil, &imageURLInputError{err: urlErr.err}
		}
		return nil, fmt.Errorf("markup: %w", err)
	}
	if len(images) != 1 {
		return nil, errors.New("markup must contain exactly one image")
	}
	return images[0], nil
}

func parseImageCount(raw any) (int, error) {
	if raw == nil || strings.TrimSpace(strAny(raw, "")) == "" {
		return 1, nil
	}
	var count int
	switch value := raw.(type) {
	case float64:
		if value != float64(int(value)) {
			return 0, errors.New("n must be an integer")
		}
		count = int(value)
	case json.Number:
		parsed, err := strconv.Atoi(string(value))
		if err != nil {
			return 0, errors.New("n must be an integer")
		}
		count = parsed
	case int:
		count = value
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil {
			return 0, errors.New("n must be an integer")
		}
		count = parsed
	default:
		return 0, errors.New("n must be an integer")
	}
	if count == 0 {
		return 1, nil
	}
	if count < 1 || count > 4 {
		return 0, errors.New("n must be between 1 and 4")
	}
	return count, nil
}

// Keep association and ordering independent of network completion order.
func parallelImageWork(ctx context.Context, n, limit int, work func(context.Context, int) error) error {
	if n == 1 {
		return work(ctx, 0)
	}
	g, groupCtx := errgroup.WithContext(ctx)
	g.SetLimit(limit)
	for i := range n {
		if groupCtx.Err() != nil {
			break
		}
		g.Go(func() error {
			if err := groupCtx.Err(); err != nil {
				return err
			}
			return work(groupCtx, i)
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	return ctx.Err()
}

func (reader *imageSourceReader) readImageSources(ctx context.Context, sources []any, limit int) ([][]byte, error) {
	var refs []string
	for _, src := range sources {
		if err := appendImageSource(&refs, src, limit); err != nil {
			return nil, err
		}
	}
	inputs := make([][]byte, len(refs))
	var total atomic.Int64
	err := parallelImageWork(ctx, len(refs), 3, func(ctx context.Context, i int) error {
		text := refs[i]
		var data []byte
		var err error
		prefix := strings.ToLower(text[:min(len(text), 8)])
		if strings.HasPrefix(prefix, "http://") || prefix == "https://" {
			data, err = reader.fetchPublicImageURL(ctx, text, &total)
			if errors.Is(err, errImageSetTooLarge) {
				return err
			}
			if err != nil {
				return &imageURLInputError{index: i + 1, err: err}
			}
		} else {
			data, err = decodeImageData(text)
			if err != nil {
				return err
			}
			if total.Add(int64(len(data))) > maxImageInputBytes {
				return errImageSetTooLarge
			}
		}
		inputs[i] = data
		return nil
	})
	return inputs, err
}

func appendImageSource(out *[]string, value any, limit int) error {
	if text, ok := value.(string); ok {
		text = strings.TrimSpace(text)
		if text == "" {
			return nil
		}
		if len(*out) >= limit {
			return fmt.Errorf("at most %d image inputs are supported", limit)
		}
		*out = append(*out, text)
		return nil
	}
	if list, ok := value.([]any); ok {
		if len(list) > limit-len(*out) {
			return fmt.Errorf("at most %d image inputs are supported", limit)
		}
		for _, item := range list {
			if err := appendImageSource(out, item, limit); err != nil {
				return err
			}
		}
		return nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return errors.New("invalid image reference")
	}
	if strings.TrimSpace(strAny(object["file_id"], "")) != "" {
		return errors.New("file_id image references are not supported; use image_url instead")
	}
	inline := firstNonEmpty(strings.TrimSpace(strAny(object["b64_json"], "")), strings.TrimSpace(strAny(object["base64"], "")))
	if inline != "" {
		mediaType := firstNonEmpty(strings.TrimSpace(strAny(object["mime_type"], "")), strings.TrimSpace(strAny(object["mimeType"], "")))
		if mediaType != "" && !strings.HasPrefix(strings.ToLower(mediaType), "image/") {
			return errors.New("image_url must point to an image")
		}
		return appendImageSource(out, inline, limit)
	}
	imageURL := object["image_url"]
	if imageURL == nil {
		imageURL = object["url"]
	}
	if nested, ok := imageURL.(map[string]any); ok {
		imageURL = nested["url"]
	}
	if imageURL == nil {
		return errors.New("image reference must include image_url")
	}
	return appendImageSource(out, imageURL, limit)
}

func decodeImageData(raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(strings.ToLower(raw), "data:") {
		return decodeImageDataURL(raw)
	}
	if len(raw) > ((maxImageReferenceBytes+2)/3)*4+4 {
		return nil, errors.New("image URL exceeds 50MB limit")
	}
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		data, err := encoding.DecodeString(raw)
		if err == nil {
			if len(data) == 0 {
				return nil, errors.New("image file is empty")
			}
			if len(data) > maxImageReferenceBytes {
				return nil, errors.New("image URL exceeds 50MB limit")
			}
			return data, nil
		}
	}
	return nil, errors.New("invalid base64 image data")
}

func decodeImageDataURL(raw string) ([]byte, error) {
	header, payload, ok := strings.Cut(raw, ",")
	if !ok {
		return nil, errors.New("invalid data image URL")
	}
	if len(payload) > maxImageReferenceBytes*2 {
		return nil, errors.New("image URL exceeds 50MB limit")
	}
	base64Payload := strings.HasSuffix(strings.ToLower(header), ";base64")
	mediaTypeHeader := strings.TrimPrefix(header, "data:")
	if base64Payload {
		mediaTypeHeader = mediaTypeHeader[:len(mediaTypeHeader)-len(";base64")]
	}
	mediaType := "image/png"
	var err error
	if mediaTypeHeader != "" {
		mediaType, _, err = mime.ParseMediaType(mediaTypeHeader)
		if err != nil {
			return nil, errors.New("invalid data image URL")
		}
	}
	if !strings.HasPrefix(strings.ToLower(mediaType), "image/") {
		return nil, errors.New("image_url must point to an image")
	}
	var data []byte
	if base64Payload {
		for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
			data, err = encoding.DecodeString(payload)
			if err == nil {
				break
			}
		}
	} else {
		var decoded string
		decoded, err = url.PathUnescape(payload)
		data = []byte(decoded)
	}
	if err != nil {
		return nil, errors.New("invalid data image URL")
	}
	if len(data) == 0 {
		return nil, errors.New("image URL is empty")
	}
	if len(data) > maxImageReferenceBytes {
		return nil, errors.New("image URL exceeds 50MB limit")
	}
	return data, nil
}

func validateImageInputSet(inputs [][]byte) error {
	if len(inputs) == 0 {
		return errors.New("image file or image_url is required")
	}
	if len(inputs) > maxImageInputs {
		return fmt.Errorf("at most %d image inputs are supported", maxImageInputs)
	}
	total := 0
	for _, data := range inputs {
		if len(data) == 0 {
			return errors.New("image file is empty")
		}
		if len(data) > maxImageReferenceBytes {
			return errors.New("image input exceeds 50MB limit")
		}
		total += len(data)
		if total > maxImageInputBytes {
			return errors.New("combined image inputs exceed 100MB limit")
		}
	}
	return nil
}

var errImageFileTooLarge = errors.New("image file exceeds 50MB limit")
var errEmptyImageFile = errors.New("image file is empty")

func readLimitedImage(reader io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, maxImageReferenceBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read image file: %w", err)
	}
	if len(data) == 0 {
		return nil, errEmptyImageFile
	}
	if len(data) > maxImageReferenceBytes {
		return nil, errImageFileTooLarge
	}
	return data, nil
}

type imageAddressesKey struct{}

var publicImageClient = &http.Client{
	Timeout:       60 * time.Second,
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	Transport: &http.Transport{
		MaxIdleConns: 64, MaxIdleConnsPerHost: 8, IdleConnTimeout: 60 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			// New connections must use the addresses checked for this redirect hop.
			ips, _ := ctx.Value(imageAddressesKey{}).([]net.IP)
			if len(ips) == 0 {
				return nil, errors.New("missing validated image addresses")
			}
			return pinnedImageDialer(ips)(ctx, network, address)
		},
	},
}

var errImageSetTooLarge = errors.New("combined image inputs exceed 100MB limit")

// Charge concurrent reads as the bytes arrive, before retaining full images.
type imageBudgetReader struct {
	io.Reader
	total *atomic.Int64
}

func (r imageBudgetReader) Read(buf []byte) (int, error) {
	n, err := r.Reader.Read(buf)
	if r.total.Add(int64(n)) > maxImageInputBytes {
		return n, errImageSetTooLarge
	}
	return n, err
}

func (reader *imageSourceReader) fetchPublicImageURL(ctx context.Context, raw string, total *atomic.Int64) ([]byte, error) {
	select {
	case imageFetchSlots <- struct{}{}:
		defer func() { <-imageFetchSlots }()
	case <-ctx.Done():
		return nil, imageURLNetworkError(ctx.Err())
	}
	current := strings.TrimSpace(raw)
	for redirect := 0; redirect <= maxImageRedirects; redirect++ {
		parsed, addresses, err := reader.resolvePublicImageURL(ctx, current)
		if err != nil {
			return nil, err
		}
		request, err := http.NewRequestWithContext(context.WithValue(ctx, imageAddressesKey{}, addresses), http.MethodGet, current, nil)
		if err != nil {
			return nil, errors.New("invalid image_url")
		}
		request.Header.Set("Accept", "image/*,*/*;q=0.8")
		request.Header.Set("User-Agent", "chatgpt2api image fetcher")
		response, err := publicImageClient.Do(request)
		if err != nil {
			return nil, imageURLNetworkError(err)
		}
		if response.StatusCode >= 300 && response.StatusCode < 400 {
			location := strings.TrimSpace(response.Header.Get("Location"))
			response.Body.Close()
			if location == "" {
				return nil, &imageURLFetchError{reason: "redirect is missing a location"}
			}
			if redirect == maxImageRedirects {
				return nil, &imageURLFetchError{reason: "too many redirects"}
			}
			resolved, err := parsed.Parse(location)
			if err != nil {
				return nil, &imageURLFetchError{reason: "invalid redirect"}
			}
			current = resolved.String()
			continue
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			response.Body.Close()
			return nil, &imageURLFetchError{reason: fmt.Sprintf("HTTP %d", response.StatusCode)}
		}
		if response.ContentLength > maxImageReferenceBytes {
			response.Body.Close()
			return nil, errors.New("image URL exceeds 50MB limit")
		}
		data, err := readLimitedImage(imageBudgetReader{response.Body, total})
		contentType := strings.ToLower(strings.TrimSpace(strings.Split(response.Header.Get("Content-Type"), ";")[0]))
		response.Body.Close()
		if err != nil {
			switch {
			case errors.Is(err, errImageSetTooLarge):
				return nil, errImageSetTooLarge
			case errors.Is(err, errImageFileTooLarge):
				return nil, err
			case errors.Is(err, errEmptyImageFile):
				return nil, &imageURLFetchError{reason: "empty response"}
			case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
				return nil, imageURLNetworkError(err)
			default:
				return nil, &imageURLFetchError{reason: "could not read response body"}
			}
		}
		if contentType != "" && contentType != "application/octet-stream" && contentType != "binary/octet-stream" && !strings.HasPrefix(contentType, "image/") {
			return nil, errors.New("image_url must point to an image")
		}
		if contentType == "" || contentType == "application/octet-stream" || contentType == "binary/octet-stream" {
			if guessed := mime.TypeByExtension(path.Ext(parsed.Path)); guessed == "" || !strings.HasPrefix(guessed, "image/") {
				return nil, errors.New("image_url must point to an image")
			}
		}
		return data, nil
	}
	return nil, &imageURLFetchError{reason: "too many redirects"}
}

func (reader *imageSourceReader) resolvePublicImageURL(ctx context.Context, raw string) (*url.URL, []net.IP, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed == nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return nil, nil, errors.New("image_url must be an http or https URL")
	}
	if parsed.User != nil {
		return nil, nil, errors.New("image_url must not include credentials")
	}
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	if host == "localhost" || strings.HasSuffix(host, ".local") {
		return nil, nil, errors.New("image_url host is not publicly reachable")
	}
	port := parsed.Port()
	if port == "" {
		port = map[bool]string{true: "443", false: "80"}[parsed.Scheme == "https"]
	}
	if literal := net.ParseIP(host); literal != nil {
		if !isPublicImageIP(literal) {
			return nil, nil, errors.New("image_url host is not publicly reachable")
		}
		return parsed, []net.IP{literal}, nil
	}
	addresses, err := reader.publicAddresses(ctx, host)
	if err != nil {
		return nil, nil, err
	}
	parsed.Host = net.JoinHostPort(parsed.Hostname(), port)
	return parsed, addresses, nil
}

func isPublicImageIP(ip net.IP) bool {
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	address, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	address = address.Unmap()
	for _, network := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24",
		"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"2001:db8::/32", "2001::/32",
	} {
		if netip.MustParsePrefix(network).Contains(address) {
			return false
		}
	}
	return true
}

func pinnedImageDialer(addresses []net.IP) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		_, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		dialer := &net.Dialer{Timeout: 30 * time.Second}
		var lastErr error
		for _, ip := range addresses {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
}
