package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseJSONImageEditRequest(t *testing.T) {
	first := base64.StdEncoding.EncodeToString([]byte("first image"))
	second := base64.StdEncoding.EncodeToString([]byte("second image"))
	firstURL := "data:image/png;base64," + first
	body, _ := json.Marshal(map[string]any{
		"prompt": "edit both", "n": 2, "model": "gpt-image-2.5",
		"images": []any{firstURL, map[string]any{"b64_json": second, "mime_type": "image/png"}},
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/images/edits", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json; charset=utf-8")
	parsed, err := parseImageEditRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Prompt != "edit both" || parsed.N != 2 || parsed.Model != "gpt-image-2.5" || len(parsed.Inputs) != 2 || string(parsed.Inputs[0]) != "first image" || string(parsed.Inputs[1]) != "second image" {
		t.Fatalf("parsed JSON image edit: %+v", parsed)
	}
}

func TestParseJSONImageEditRequestRejectsInvalidInput(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte("image"))
	tests := []struct {
		name string
		body string
		want string
	}{
		{"invalid JSON", `{`, "invalid JSON body"},
		{"multiple JSON values", `{"prompt":"edit","image":"` + encoded + `"}{}`, "invalid JSON body"},
		{"missing image", `{"prompt":"edit"}`, "image file or image_url is required"},
		{"invalid base64", `{"prompt":"edit","image":"%%%"}`, "invalid base64 image data"},
		{"invalid MIME", `{"prompt":"edit","image":{"b64_json":"` + encoded + `","mime_type":"text/html"}}`, "must point to an image"},
		{"private URL", `{"prompt":"edit","image_url":"http://127.0.0.1/image.png"}`, "not publicly reachable"},
		{"nonimage data URL", `{"prompt":"edit","image":"data:text/html;base64,` + encoded + `"}`, "must point to an image"},
		{"too many", `{"prompt":"edit","images":[` + strings.TrimSuffix(strings.Repeat(`"`+encoded+`",`, maxImageInputs+1), ",") + `]}`, "at most 16"},
		{"fractional count", `{"prompt":"edit","n":1.5,"image":"` + encoded + `"}`, "n must be an integer"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/v1/images/edits", strings.NewReader(test.body))
			request.Header.Set("Content-Type", "application/json")
			_, err := parseImageEditRequest(request)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestParseMultipartImageEditRequest(t *testing.T) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	_ = writer.WriteField("prompt", "edit")
	_ = writer.WriteField("n", "2")
	file, err := writer.CreateFormFile("image[]", "input.png")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = file.Write([]byte("image data"))
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/images/edits", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	parsed, err := parseImageEditRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Prompt != "edit" || parsed.N != 2 || len(parsed.Inputs) != 1 || string(parsed.Inputs[0]) != "image data" {
		t.Fatalf("parsed multipart image edit: %+v", parsed)
	}
}

func TestImageURLValidationRejectsUnsafeDestinations(t *testing.T) {
	var reader imageSourceReader
	for _, raw := range []string{
		"http://localhost/image.png", "http://127.0.0.1/image.png",
		"http://169.254.169.254/latest/meta-data/", "http://100.64.0.1/image.png",
		"http://192.0.2.1/image.png", "http://[::1]/image.png",
		"http://user:pass@example.com/image.png", "file:///etc/passwd",
	} {
		if _, _, err := reader.resolvePublicImageURL(context.Background(), raw); err == nil {
			t.Errorf("accepted unsafe image URL %q", raw)
		}
	}
	if _, _, err := reader.resolvePublicImageURL(context.Background(), "https://1.1.1.1/image.png"); err != nil {
		t.Fatalf("rejected public image URL: %v", err)
	}
	if _, err := reader.fetchPublicImageURL(context.Background(), "http://127.0.0.1/image.png", new(atomic.Int64)); err == nil {
		t.Fatal("private destination reached fetch")
	}
}

type imageInputTransport func(*http.Request) (*http.Response, error)

func (fn imageInputTransport) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func stubImageDNS(t *testing.T, lookup func(context.Context, string) ([]net.IPAddr, error)) {
	t.Helper()
	original := imageDNSAttempts
	t.Cleanup(func() { imageDNSAttempts = original })
	for i := range imageDNSAttempts {
		imageDNSAttempts[i].lookup = lookup
	}
}

func TestImageEditRecoversFromDNSFailureAndPinsBothImages(t *testing.T) {
	lookups := 0
	var downloads atomic.Int32
	secondStarted := make(chan struct{})
	lookup := func(ctx context.Context, host string) ([]net.IPAddr, error) {
		lookups++
		if _, ok := ctx.Deadline(); !ok || host != "images.example.com" {
			t.Errorf("unexpected DNS lookup %q or missing deadline", host)
		}
		if lookups == 1 {
			return nil, &net.DNSError{IsTimeout: true}
		}
		return []net.IPAddr{{IP: net.ParseIP("1.1.1.1")}}, nil
	}
	stubImageDNS(t, lookup)
	original := publicImageClient
	t.Cleanup(func() { publicImageClient = original })
	publicImageClient = &http.Client{Transport: imageInputTransport(func(r *http.Request) (*http.Response, error) {
		downloads.Add(1)
		if r.URL.Path == "/first.png" {
			select {
			case <-secondStarted:
			case <-time.After(2 * time.Second):
				return nil, errors.New("downloads did not overlap")
			}
		} else {
			close(secondStarted)
		}
		ips, _ := r.Context().Value(imageAddressesKey{}).([]net.IP)
		if len(ips) != 1 || ips[0].String() != "1.1.1.1" || r.URL.RawQuery != "x-oss-process=image%2Fresize%2Cw_1536" {
			t.Error("validated addresses or original OSS parameters lost")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(r.URL.Path))}, nil
	})}
	edit, err := parseJSONImageEditBody(t.Context(), map[string]any{"prompt": "edit", "images": []any{
		"https://images.example.com/first.png?x-oss-process=image%2Fresize%2Cw_1536",
		"https://IMAGES.example.com/second.png?x-oss-process=image%2Fresize%2Cw_1536",
	}})
	data := edit.Inputs
	if err != nil || len(data) != 2 || string(data[0]) != "/first.png" || string(data[1]) != "/second.png" || lookups != 2 || downloads.Load() != 2 {
		t.Fatalf("images=%q lookups=%d downloads=%d error=%v", data, lookups, downloads.Load(), err)
	}
	var next imageSourceReader
	if _, err := next.publicAddresses(t.Context(), "images.example.com"); err != nil || lookups != 3 {
		t.Fatal("DNS result reused across edits")
	}
}

func TestImageDNSFailurePolicy(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		err          error
		attempts     int
	}{
		{"temporary", "temporary_failure", &net.DNSError{IsTemporary: true, Err: "private", Name: "hidden.example"}, 2},
		{"timeout", "timeout", context.DeadlineExceeded, 2},
		{"not found", "not_found", &net.DNSError{IsNotFound: true, Err: "private"}, 1},
		{"empty", "empty_response", nil, 2},
		{"unclassified", "lookup_failed", errors.New("private"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			var reader imageSourceReader
			stubImageDNS(t, func(context.Context, string) ([]net.IPAddr, error) {
				calls++
				return nil, tc.err
			})
			_, _, err := reader.resolvePublicImageURL(t.Context(), "https://hidden.example/private?signature=private")
			var fetch *imageURLFetchError
			if calls != tc.attempts || !errors.As(err, &fetch) || fetch.dns == nil || fetch.dns.reason != tc.reason ||
				fetch.dns.attempts != tc.attempts || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "hidden.example") {
				t.Fatalf("unexpected DNS error: %v calls=%d", err, calls)
			}
		})
	}
}

func TestImageDNSRejectsMixedAddressesAfterRetry(t *testing.T) {
	calls := 0
	var reader imageSourceReader
	stubImageDNS(t, func(context.Context, string) ([]net.IPAddr, error) {
		calls++
		if calls == 1 {
			return nil, &net.DNSError{IsTemporary: true}
		}
		return []net.IPAddr{{IP: net.ParseIP("1.1.1.1")}, {IP: net.ParseIP("127.0.0.1")}}, nil
	})
	_, _, err := reader.resolvePublicImageURL(t.Context(), "https://images.example.com/1.png")
	if err == nil || !strings.Contains(err.Error(), "not publicly reachable") || calls != 2 || len(reader.hosts) != 0 {
		t.Fatalf("mixed DNS result was accepted or cached: %v", err)
	}
}

func TestImageDNSRespectsRequestDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	calls := 0
	var reader imageSourceReader
	stubImageDNS(t, func(ctx context.Context, _ string) ([]net.IPAddr, error) {
		calls++
		<-ctx.Done()
		return nil, ctx.Err()
	})
	_, err := reader.publicAddresses(ctx, "images.example.com")
	var fetch *imageURLFetchError
	if calls != 1 || !errors.As(err, &fetch) || fetch.dns == nil || fetch.dns.reason != "request_deadline" {
		t.Fatalf("request deadline mistaken for DNS timeout: %v, calls=%d", err, calls)
	}
}

func TestImageEditDNSTimeoutLogsOnlySafeDetails(t *testing.T) {
	t.Run("disabled", func(t *testing.T) { testImageEditDNSTimeout(t, 0, 1) })
	t.Run("enabled", func(t *testing.T) { testImageEditDNSTimeout(t, 2, 2) })
}

func testImageEditDNSTimeout(t *testing.T, retries, expected int) {
	store := NewStore(t.TempDir())
	defer store.Close()
	s := &Server{cfg: Config{AuthKey: "fixture", ImageAccountRetries: retries}, store: store, logSvc: &logService{store: store}, mux: http.NewServeMux()}
	s.mux.HandleFunc("/v1/images/edits", s.handleV1ImagesEdits)
	calls := 0
	var secondCanceled atomic.Bool
	started := make(chan struct{})
	stubImageDNS(t, func(ctx context.Context, host string) ([]net.IPAddr, error) {
		if host == "second.example.com" {
			close(started)
			<-ctx.Done()
			secondCanceled.Store(errors.Is(ctx.Err(), context.Canceled))
			return nil, ctx.Err()
		}
		select {
		case <-started:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		calls++
		return nil, &net.DNSError{IsTimeout: true, Name: host, Server: "private-resolver", Err: "private-detail"}
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/images/edits", strings.NewReader(
		`{"prompt":"edit","images":["https://first.example.com/first.png?signature=private-signature","https://second.example.com/second.png"]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer fixture")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	var body struct {
		Message string
		Error   v1ErrorDetail
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != 400 || body.Error.Code != "image_url_fetch_failed" ||
		body.Message != body.Error.Message || body.Error.Message != "参考图下载失败" || body.Error.Param != "image_url" || calls != expected || !secondCanceled.Load() {
		t.Fatalf("unexpected edit response: %d %s, lookups=%d", rec.Code, rec.Body, calls)
	}
	id := rec.Header().Get("X-Request-Id")
	page, err := s.logSvc.listPage(logQuery{typ: "call", requestID: id}, 1, 10)
	if err != nil || id == "" || page.Total != 1 || len(page.Items) != 1 {
		t.Fatalf("missing call log: %v", err)
	}
	assertCallLogRequestID(t, page.Items[0], id)
	detail, _ := page.Items[0]["detail"].(map[string]any)
	if detail["dns_reason"] != "timeout" || detail["dns_attempts"] != float64(expected) || detail["dns_duration_ms"] == nil ||
		!strings.Contains(strAny(detail["error"], ""), "reference image 1: image_url fetch failed: DNS timeout") {
		t.Fatalf("incorrect DNS diagnostics: %v", detail)
	}
	logged, _ := json.Marshal(page.Items)
	for _, secret := range []string{"private-", "example.com", "first.png"} {
		if bytes.Contains(logged, []byte(secret)) || strings.Contains(rec.Body.String(), secret) {
			t.Fatal("reference URL or raw DNS error leaked")
		}
	}
}

func TestImageEditURLFailuresReturn400BeforeGeneration(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	if err := store.SaveAuthKeys([]UserKey{{
		ID: "editor", Role: "user", Enabled: true, KeyHash: hashKey("edit-key"),
		ImageDailyQuota: 2, ImageMonthlyQuota: 2, ImageTotalQuota: 2,
	}}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, logSvc: &logService{store: store}, mux: http.NewServeMux()}
	s.mux.HandleFunc("/v1/images/edits", s.handleV1ImagesEdits)
	original := publicImageClient
	t.Cleanup(func() { publicImageClient = original })
	const signed = `"https://1.1.1.1/private.png?signature=do-not-expose"`
	const first = `"image_url":` + signed
	for _, tc := range []struct {
		name, fields string
		status       int
		networkErr   error
		param, code  string
		logMessage   string
	}{
		{"missing", first, 404, nil, "image_url", "image_url_fetch_failed", "reference image 1: image_url fetch failed: HTTP 404"},
		{"second", `"images":["YQ==",{"image_url":` + signed + `}]`, 403, nil, "image_url", "image_url_fetch_failed", "reference image 2: image_url fetch failed: HTTP 403"},
		{"markup", `"image":"YQ==","markup":` + signed, 500, nil, "markup", "image_url_fetch_failed", "markup: image_url fetch failed: HTTP 500"},
		{"timeout", first, 0, context.DeadlineExceeded, "image_url", "image_url_fetch_failed", "reference image 1: image_url fetch failed: timeout"},
		{"connection", first, 0, errors.New("do-not-expose"), "image_url", "image_url_fetch_failed", "reference image 1: image_url fetch failed: connection failed"},
		{"empty", first, 200, nil, "image_url", "image_url_fetch_failed", "reference image 1: image_url fetch failed: empty response"},
		{"private", `"image_url":"http://127.0.0.1/private.png"`, 0, nil, "image_url", "invalid_image_url", "reference image 1: image_url host is not publicly reachable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			publicImageClient = &http.Client{Transport: imageInputTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Hostname() != "1.1.1.1" {
					t.Fatalf("unexpected fetch: %s", req.URL.Hostname())
				}
				if tc.networkErr != nil {
					return nil, tc.networkErr
				}
				var responseBody io.ReadCloser = http.NoBody
				if tc.status >= 400 {
					responseBody = io.NopCloser(strings.NewReader("do-not-expose"))
				}
				return &http.Response{StatusCode: tc.status, Body: responseBody}, nil
			})}
			req := httptest.NewRequest(http.MethodPost, "/v1/images/edits", strings.NewReader(
				`{"prompt":"edit","model":"gpt-image-2.5",`+tc.fields+`}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer edit-key")
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			t.Logf("HTTP %d: %s", rec.Code, rec.Body)
			var body struct {
				Message string          `json:"message"`
				Error   v1ErrorDetail   `json:"error"`
				Detail  json.RawMessage `json:"detail"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			wantMessage := "图片链接无效，请提供可公开访问的图片链接"
			if tc.code == "image_url_fetch_failed" {
				wantMessage = "参考图下载失败"
			}
			if rec.Code != http.StatusBadRequest || body.Detail != nil || body.Error.Type != "invalid_request_error" ||
				body.Error.Param != tc.param || body.Error.Code != tc.code || body.Message != wantMessage || body.Error.Message != wantMessage {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
			}
			id := rec.Header().Get("X-Request-Id")
			page, err := s.logSvc.listPage(logQuery{typ: "call", search: id}, 1, 10)
			if err != nil || id == "" || page.Total != 1 || len(page.Items) != 1 {
				t.Fatalf("request %q logs: %+v err=%v", id, page, err)
			}
			detail, _ := page.Items[0]["detail"].(map[string]any)
			if detail["error"] != tc.logMessage || detail["status"] != "failed" || detail["subject_id"] != "editor" ||
				detail["model"] != "gpt-image-2.5" || detail["endpoint"] != req.URL.Path || detail["duration_ms"] == nil {
				t.Fatalf("wrong call log: %+v", detail)
			}
			logged, _ := json.Marshal(page.Items)
			for _, secret := range []string{"private.png", "do-not-expose"} {
				if bytes.Contains(logged, []byte(secret)) || strings.Contains(rec.Body.String(), secret) {
					t.Fatal("reference URL or transport details exposed")
				}
			}
		})
	}
	keys, err := store.LoadAuthKeysWithError()
	if err != nil || len(keys) != 1 || keys[0].ImageTotalUsed != 0 || keys[0].ImageDailyUsed != 0 || keys[0].ImageMonthlyUsed != 0 {
		t.Fatalf("invalid references should not consume image quota: %v", err)
	}
}
