package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

func TestImageUnknownFailureStopsWithoutAccountSwitch(t *testing.T) {
	s := imageRetryTestServer(t, 4, 2, 10)
	for _, cause := range []error{
		errors.New("unknown private-detail"),
		&upstreamStatusError{StatusCode: 403, Path: "/backend-api/files", Body: "<html>private-detail</html>"},
	} {
		ctx := timedImageRequest(httptest.NewRequest("POST", "/", nil)).Context()
		failure := imageFailureAt(imageBeforeSubmit, "upload_allocate", cause)
		calls := 0
		_, err := s.withImageAccount(ctx, "gpt-image-2", "", func(context.Context, *Account) ([]upstreamImageResult, error, bool) {
			calls++
			return nil, failure, true // Defensive check even if an adapter requested a retry.
		})
		if err != failure || calls != 1 || shouldRetryImageAccount(err) {
			t.Fatalf("calls=%d stopped=%v", calls, err)
		}
		detail := map[string]any{}
		imageTimingFrom(ctx).write(detail)
		history := detail["image_attempt_failures"].([]imageAttemptFailure)
		raw, _ := json.Marshal(detail)
		if len(history) != 1 || history[0].Stage != "upload_allocate" || history[0].AccountID == 0 ||
			strings.Contains(string(raw), "private-detail") || strings.Contains(string(raw), "retry_exhausted") {
			t.Fatalf("unexpected failure history: %s", raw)
		}
	}
}

func TestImageHomepageDenialStopsBeforeUpload(t *testing.T) {
	s := imageRetryTestServer(t, 3, 2, 2)
	ctx := timedImageRequest(httptest.NewRequest("POST", "/v1/images/edits", nil)).Context()
	var homes, probes, unexpected atomic.Int32
	image := testPNG(t)
	_, err := s.withImageAccount(ctx, "gpt-image-2", "", func(ctx context.Context, a *Account) ([]upstreamImageResult, error, bool) {
		// Exercise a quota update already committed before the homepage fails.
		synced := make(chan struct{})
		attempt := ctx.Value(imagePreflightKey{}).(imagePreflightAttempt)
		commit := attempt.commitQuota
		attempt.commitQuota = func(ctx context.Context, info Account) error {
			defer close(synced)
			return commit(ctx, info)
		}
		ctx = context.WithValue(ctx, imagePreflightKey{}, attempt)
		c := &UpstreamClient{token: a.AccessToken, client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
			switch r.URL.Path {
			case "/":
				homes.Add(1)
				select {
				case <-synced:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				return upstreamTestResponse(403, "<html>private-detail</html>"), nil
			case accountMePath, accountCheckPath:
				probes.Add(1)
				return upstreamTestResponse(200, `{}`), nil
			case "/backend-api/conversation/init":
				probes.Add(1)
				return upstreamTestResponse(200, `{"limits_progress":[{"feature_name":"image_gen","remaining":3}]}`), nil
			default:
				unexpected.Add(1)
				return nil, errors.New("unexpected upload or submission")
			}
		})}
		return s.runImageAttemptWithClient(ctx, c, *a, "test", "gpt-image-2", "", "", [][]byte{image, image})
	})
	m := imageTimingFrom(ctx)
	if err == nil || isUpstreamBlockErrorText(err) || homes.Load() != 1 || probes.Load() != 3 || unexpected.Load() != 0 ||
		m.values["preflight_quota_synced"] != 1 || m.values["image_candidates_checked"] != 1 ||
		m.values["bootstrap_requests"] != 1 || m.values["bootstrap_retries"] != 0 || m.values["bootstrap_backoff_ms"] != 0 ||
		m.values["account_switches"] != 0 || m.values["submission_attempts"] != 0 || len(m.failures) != 1 ||
		m.failures[0].Phase != imageBeforeSubmit || m.failures[0].Stage != "bootstrap" || m.failures[0].HTTPStatus != 403 || m.failures[0].Retry != "" {
		t.Fatalf("homes=%d probes=%d other=%d timing=%v history=%+v err=%v", homes.Load(), probes.Load(), unexpected.Load(), m.values, m.failures, err)
	}
	for _, row := range s.store.LoadAccounts() {
		wantFailures, wantQuota, wantReason := 0, 2, ""
		if row.ID == m.failures[0].AccountID {
			wantFailures, wantQuota, wantReason = 1, 3, forbiddenHTML.label()
		}
		if row.ImageInflight != 0 || row.Status != AccountActive || row.Quota != wantQuota ||
			row.Fail != wantFailures || row.WindowFail != wantFailures || row.ConsecutiveFailures != 0 || row.LastError != wantReason {
			t.Fatalf("account=%d status=%s quota=%d inflight=%d failures=%d/%d consecutive=%d reason=%q",
				row.ID, row.Status, row.Quota, row.ImageInflight, row.Fail, row.WindowFail, row.ConsecutiveFailures, row.LastError)
		}
	}
}

func TestImageAccessBlockAndCooldownAccounting(t *testing.T) {
	t.Run("explicit block", func(t *testing.T) {
		testImageAccessAccounting(t, `<html>Cloudflare private-detail</html>`, imageAccessBlocked, forbiddenBlock)
	})
	t.Run("ordinary HTML", func(t *testing.T) {
		testImageAccessAccounting(t, `<html>private-detail</html>`, "upstream_error", forbiddenHTML)
	})
}

func testImageAccessAccounting(t *testing.T, body, code string, kind forbiddenKind) {
	t.Helper()
	const endpoint = "/v1/images/edits"
	const model = "gpt-image-2"
	s := imageRetryTestServer(t, 1, 3, 2)
	s.cfg.ImageAccountRemotePreflight = boolPtr(false)
	route := proxyRoute{URL: "http://proxy.test:8080"}
	var requests atomic.Int32
	do := upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
		requests.Add(1)
		switch r.URL.Path {
		case "/":
			return upstreamTestResponse(200, testBootstrapHTML), nil
		case "/backend-api/sentinel/chat-requirements/prepare":
			return upstreamTestResponse(403, body), nil
		default:
			return nil, fmt.Errorf("unexpected request to %s", r.URL.Path)
		}
	})
	type outcome struct {
		code, step string
		requests   int32
		failures   int
	}
	first := outcome{code, "requirements", 2, 1}
	second := outcome{imageAccessCooldown, "connection", 2, 1}
	if kind == forbiddenHTML {
		// A new call with the same credential may reuse the homepage and run its own session check.
		second = outcome{code, "requirements", 3, 2}
	}
	var firstErrorAt string
	for i, want := range []outcome{first, second} {
		ctx := timedImageRequest(httptest.NewRequest("POST", endpoint, nil)).Context()
		id := s.logCallStart(ctx, nil, endpoint, model, "图生图", "")
		_, err := s.withImageAccount(ctx, model, "", func(ctx context.Context, a *Account) ([]upstreamImageResult, error, bool) {
			c := &UpstreamClient{token: a.AccessToken, userAgent: "test", client: do, proxyRoute: route}
			return s.runImageAttemptWithClient(ctx, c, *a, "test", model, "", "", nil)
		})
		if err == nil || errors.Is(err, errImageAccessCooldown) != (want.code == imageAccessCooldown) || requests.Load() != want.requests || shouldRetryImageAccount(err) {
			t.Fatalf("call=%d HTTP requests=%d err=%v", i, requests.Load(), err)
		}
		s.logCallFailure(id, endpoint, model, "图生图", err, nil)
		logs := s.logSvc.list("call", "", "", 2)
		var detail map[string]any
		for _, item := range logs {
			d := item["detail"].(map[string]any)
			if d["request_id"] == id {
				detail = d
			}
		}
		if detail["error_code"] != want.code || detail["image_failure_step"] != want.step ||
			detail["image_failure_stage"] != imageBeforeSubmit || detail["message"] != publicImageFailed ||
			strings.Contains(fmt.Sprint(detail), "private-detail") || strings.Contains(fmt.Sprint(detail), "proxy.test") {
			t.Fatalf("call=%d log=%v", i, detail)
		}
		response := httptest.NewRecorder()
		writeImageGenerationError(response, err)
		if response.Code != http.StatusBadGateway || !strings.Contains(response.Body.String(), publicImageFailed) ||
			!strings.Contains(response.Body.String(), `"code":"upstream_error"`) || strings.Contains(response.Body.String(), "image_access_") || strings.Contains(response.Body.String(), "private-detail") ||
			strings.Contains(response.Body.String(), "403") || strings.Contains(response.Body.String(), "代理") {
			t.Fatalf("public response: %d %s", response.Code, response.Body)
		}
		m := imageTimingFrom(ctx)
		if len(m.failures) != 1 || m.failures[0].Stage != want.step || m.failures[0].Retry != "" ||
			m.values["account_switches"] != 0 || m.values["submission_attempts"] != 0 {
			t.Fatalf("unexpected attempts: %+v %v", m.failures, m.values)
		}
		row := s.store.LoadAccounts()[0]
		if i == 0 {
			firstErrorAt = row.LastErrorAt
		}
		if row.Fail != want.failures || row.WindowFail != want.failures || row.ConsecutiveFailures != 0 || row.Status != AccountActive ||
			row.ImageInflight != 0 || row.Quota != 2 || row.LastError != kind.label() ||
			row.LastErrorAt == "" || (want.code == imageAccessCooldown && row.LastErrorAt != firstErrorAt) {
			t.Fatalf("call=%d failures=%d/%d consecutive=%d status=%s quota=%d inflight=%d reason=%q",
				i, row.Fail, row.WindowFail, row.ConsecutiveFailures, row.Status, row.Quota, row.ImageInflight, row.LastError)
		}
	}
}

func TestImageAccessClassificationBoundaries(t *testing.T) {
	for _, step := range []string{"preflight_me", "preflight_quota", "preflight_plan", "requirements", "upload_allocate", "upload_confirm", "prepare", "submit"} {
		for _, tc := range []struct {
			body string
			want forbiddenKind
		}{
			{`<html>file upload limit; Cloudflare</html>`, forbiddenBlock},
			{`<html>access denied</html>`, forbiddenHTML},
			{`<body>ERR_ACCESS_DENIED</body>`, forbiddenBlock},
			{`{"error":{"code":"access_denied"}}`, forbiddenOther},
		} {
			cause := &upstreamStatusError{StatusCode: 403, Path: "/backend-api/files", Body: tc.body}
			err := imageFailureAt(imageBeforeSubmit, step, cause)
			d := imageSetupDenial(err)
			budget := imageRetryBudget{enabled: true, candidates: 3}
			if class, retries := imageRetryClass(err); tc.want == forbiddenHTML && (class != "other" || retries != 0) {
				t.Fatalf("%s: ordinary HTML 403 classified as %s, retries=%d", step, class, retries)
			}
			if d == nil || d.accessKind != tc.want || !errors.Is(err, cause) || isImageUploadLimited(err) ||
				shouldRetryImageAccount(err) || budget.next(t.Context(), err, true) != err || accountErrorReason(err) != "" {
				t.Fatalf("step=%s body=%q unexpected denial: %+v", step, tc.body, err)
			}
		}
	}
	files := func(body string) error {
		return imageFailureAt(imageBeforeSubmit, "upload_allocate", &upstreamStatusError{
			StatusCode: 403, Path: "/backend-api/files", Body: body,
		})
	}
	auth := files(`{"error":{"code":"invalid_token","message":"<html>Cloudflare</html>"}}`)
	limited := files(`{"error":{"code":"file_upload_limit_reached"}}`)
	if imageAccessStopped(auth) || accountErrorReason(auth) != reasonAuth || imageAccessStopped(limited) || !isImageUploadLimited(limited) {
		t.Fatal("structured authentication or upload limit was lost")
	}
	block := &upstreamStatusError{StatusCode: 403, Body: "<html>Cloudflare</html>"}
	for _, err := range []error{
		imageFailureAt(imageBeforeSubmit, "upload_put", fmt.Errorf("%w: %w", errImageStoragePUT, block)),
		imagePhaseFailure(imageSubmitted, block),
		imagePhaseFailure(imageDownloading, block), &imagePreflightError{cause: block},
	} {
		if imageAccessStopped(err) {
			t.Fatalf("misclassified a response outside Web setup: %v", err)
		}
	}
}

func TestImageAccessHTMLRefusalCancelsSlowPreflight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var s Server
		started := make(chan struct{})
		c := &UpstreamClient{token: "fixture", proxyRoute: proxyRoute{URL: "http://proxy.test:8080"},
			client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
				switch r.URL.Path {
				case "/":
					<-started
					return upstreamTestResponse(403, "<html>Access denied</html>"), nil
				case accountMePath:
					close(started)
					<-r.Context().Done()
					return nil, r.Context().Err()
				default:
					return upstreamTestResponse(200, `{}`), nil
				}
			})}
		start := time.Now()
		_, err := s.generateImageOnRoute(t.Context(), c, "test", "gpt-image-2", "", "", nil)
		d := imageSetupDenial(err)
		if d == nil || d.accessKind != forbiddenHTML || shouldRetryImageAccount(err) || s.imageBootstrap.cooling(c.proxyRoute) || time.Since(start) != 0 {
			t.Fatalf("expected immediate refusal without cooldown: elapsed=%s err=%v", time.Since(start), err)
		}
	})
}

func TestImageAccessBlockCancelsSlowPreflight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var s Server
		started := make(chan struct{})
		c := &UpstreamClient{token: "fixture", proxyRoute: proxyRoute{URL: "http://proxy.test:8080"},
			client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
				switch r.URL.Path {
				case "/":
					<-started
					return upstreamTestResponse(403, "<html>Cloudflare</html>"), nil
				case accountMePath:
					close(started)
					<-r.Context().Done()
					return nil, r.Context().Err()
				default:
					return upstreamTestResponse(200, `{}`), nil
				}
			})}
		start := time.Now()
		_, err := s.generateImageOnRoute(t.Context(), c, "test", "gpt-image-2", "", "", nil)
		d := imageSetupDenial(err)
		if d == nil || d.accessKind != forbiddenBlock || shouldRetryImageAccount(err) || !s.imageBootstrap.cooling(c.proxyRoute) || time.Since(start) != 0 {
			t.Fatalf("expected immediate block with cooldown: elapsed=%s err=%v", time.Since(start), err)
		}
	})
}

func TestImageHomepageRetryBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, body, after string
		status, calls     int
		wait              time.Duration
	}{
		{"html refusal", "<html>", "", 403, 1, 0},
		{"refusal with retry after", "<html>", "2", 403, 1, 0},
		{"cancel", "<html>", "", 503, 1, 200 * time.Millisecond},
		{"plain refusal", `{"error":"forbidden"}`, "", 403, 1, 0},
		{"authorization", "<html>", "", 401, 1, 0},
		{"text", "<html>", "", 403, 1, 0},
		{"mixed failure", "<html>", "", 503, 2, 300 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if tc.name == "cancel" {
					time.AfterFunc(200*time.Millisecond, cancel)
				}
				calls := 0
				c := &UpstreamClient{client: upstreamDoerFunc(func(*fhttp.Request) (*fhttp.Response, error) {
					calls++
					if tc.name == "mixed failure" && calls == 2 {
						return upstreamTestResponse(403, "<html>forbidden</html>"), nil
					}
					return upstreamTestResponseWithHeader(tc.status, tc.body, fhttp.Header{"Retry-After": {tc.after}}), nil
				})}
				start := time.Now()
				err := c.bootstrapWithRetry(ctx, tc.name != "text")
				if err == nil || calls != tc.calls || time.Since(start) != tc.wait ||
					(tc.name == "cancel") != errors.Is(err, context.Canceled) || (tc.name == "mixed failure" && shouldRetryImageAccount(err)) {
					t.Fatalf("calls=%d waited=%s err=%v", calls, time.Since(start), err)
				}
			})
		})
	}
}

func TestImageSetupRecoversWithoutReuploadOrResubmission(t *testing.T) {
	s := imageRetryTestServer(t, 3, 2, 2)
	s.cfg.ImageAccountRemotePreflight = boolPtr(false)
	var puts atomic.Int32
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		puts.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer storage.Close()
	ctx := timedImageRequest(httptest.NewRequest("POST", "/v1/images/edits", nil)).Context()
	callID := s.logCallStart(ctx, nil, "/v1/images/edits", "gpt-image-2", "图生图", "")
	var allocations, confirms, prepares, submits int
	var firstBody, trace string
	image := testPNG(t)
	client := &UpstreamClient{token: "fixture", userAgent: "test", client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
		switch r.URL.Path {
		case "/":
			return upstreamTestResponse(200, "<html></html>"), nil
		case "/backend-api/sentinel/chat-requirements/prepare":
			return upstreamTestResponse(200, `{"prepare_token":"ok"}`), nil
		case "/backend-api/sentinel/chat-requirements/finalize":
			return upstreamTestResponse(200, `{"token":"ok"}`), nil
		case "/backend-api/files":
			allocations++
			return upstreamTestResponse(200, fmt.Sprintf(`{"file_id":"input","upload_url":%q}`, storage.URL)), nil
		case "/backend-api/files/input/uploaded":
			confirms++
			if confirms == 1 {
				return nil, io.ErrUnexpectedEOF
			}
			return upstreamTestResponse(200, `{}`), nil
		case "/backend-api/f/conversation/prepare":
			prepares++
			data, _ := io.ReadAll(r.Body)
			if prepares == 1 {
				firstBody, trace = string(data), r.Header.Get("X-Oai-Turn-Trace-Id")
				return upstreamTestResponse(503, "private-detail"), nil
			}
			if firstBody != string(data) || trace == "" || trace != r.Header.Get("X-Oai-Turn-Trace-Id") {
				t.Error("prepare retry replaced the turn")
			}
			return upstreamTestResponse(200, `{"status":"ok"}`), nil
		case "/backend-api/f/conversation":
			submits++
			return upstreamTestResponse(200, `data: {"conversation_id":"turn","message":{"author":{"role":"tool"},"metadata":{"async_task_type":"image_gen"},"content":{"content_type":"multimodal_text","parts":[{"asset_pointer":"sediment://final"}]}}}`+"\n\ndata: [DONE]\n\n"), nil
		case "/backend-api/conversation/turn/attachment/final/download":
			return upstreamTestResponse(200, `{"download_url":"https://example.test/output"}`), nil
		case "/output":
			return upstreamTestResponse(200, string(image)), nil
		default:
			return nil, fmt.Errorf("unexpected path %s", r.URL.Path)
		}
	})}
	_, err := s.withImageAccount(ctx, "gpt-image-2", "", func(ctx context.Context, a *Account) ([]upstreamImageResult, error, bool) {
		return s.runImageAttemptWithClient(ctx, client, *a, "test", "gpt-image-2", "", "", [][]byte{image})
	})
	if err != nil || allocations != 1 || puts.Load() != 1 || confirms != 2 || prepares != 2 || submits != 1 {
		t.Fatalf("allocate=%d PUT=%d confirm=%d prepare=%d submit=%d err=%v", allocations, puts.Load(), confirms, prepares, submits, err)
	}
	s.logCallSuccess(callID, "/v1/images/edits", "gpt-image-2", "图生图", nil)
	detail := s.logSvc.list("call", "", "", 1)[0]["detail"].(map[string]any)
	events := detail["image_attempt_failures"].([]any)
	timing := detail["image_timing"].(map[string]any)
	if len(events) != 2 || events[0].(map[string]any)["stage"] != "upload_confirm" || events[1].(map[string]any)["http_status"] != float64(503) ||
		timing["account_switches"] != nil || timing["submission_attempts"] != float64(1) || timing["setup_retries"] != float64(2) ||
		strings.Contains(fmt.Sprint(events), "private-detail") {
		t.Fatalf("recovered call: %v", detail)
	}
}

func TestImageSetupRetryBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, after   string
		status, calls int
	}{
		{"unavailable", "", 503, 3}, {"retry after", "1", 502, 3}, {"long delay", "20", 504, 1},
		{"rejected", "", 422, 1}, {"throttled", "", 429, 1}, {"canceled", "", 503, 1}, {"short deadline", "", 503, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.name == "canceled" {
					time.AfterFunc(50*time.Millisecond, cancel)
				}
				if tc.name == "short deadline" {
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, 100*time.Millisecond)
					defer stop()
				}
				start, calls := time.Now(), 0
				client := &UpstreamClient{client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
					calls++
					resp := upstreamTestResponse(tc.status, `{}`)
					resp.Header.Set("Retry-After", tc.after)
					return resp, nil
				})}
				_, err := client.prepareImage(ctx, "gpt-image-2", chatRequirements{})
				if err == nil || calls != tc.calls || (tc.after == "1" && time.Since(start) < 2*time.Second) ||
					(tc.name == "canceled" && !errors.Is(err, context.Canceled)) ||
					(tc.status >= 500 && shouldRetryImageAccount(err)) {
					t.Fatalf("calls=%d elapsed=%s err=%v", calls, time.Since(start), err)
				}
			})
		})
	}
}

func imageRetryTestServer(t *testing.T, count, preflight, generation int) *Server {
	t.Helper()
	store := NewStore(t.TempDir())
	t.Cleanup(func() { store.Close() })
	accounts := make([]Account, count)
	for i := range accounts {
		accounts[i] = Account{AccessToken: fmt.Sprintf("fixture-%d", i), Quota: 2}
	}
	if err := store.SaveAccounts(accounts); err != nil {
		t.Fatal(err)
	}
	return &Server{store: store, logSvc: &logService{store: store}, cfg: Config{
		ImageCandidateLimit: preflight + 1, ImageAccountRetries: generation, ImageAccountConcurrency: 1,
	}}
}

func TestImageRetryDisabledStopsBeforeSubmit(t *testing.T) {
	s := imageRetryTestServer(t, 4, 3, 0)
	ref := testPNG(t)
	for _, step := range []string{"preflight", "bootstrap", "upload_put", "upload_confirm", "prepare"} {
		t.Run(step, func(t *testing.T) {
			s.cfg.ImageAccountRemotePreflight = boolPtr(step == "preflight")
			var failures, submits atomic.Int32
			original := imagePUTClient
			t.Cleanup(func() { imagePUTClient = original })
			imagePUTClient = &http.Client{Transport: imageInputTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				status := 201
				if step == "upload_put" {
					failures.Add(1)
					status = 503
				}
				return &http.Response{StatusCode: status, Body: http.NoBody}, nil
			})}
			do := upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
				switch r.URL.Path {
				case accountMePath:
					failures.Add(1)
					return upstreamTestResponse(401, `{"error":{"code":"invalid_token"}}`), nil
				case accountCheckPath, "/backend-api/conversation/init":
					return upstreamTestResponse(200, `{}`), nil
				case "/":
					if step != "bootstrap" {
						return upstreamTestResponse(200, `<html></html>`), nil
					}
				case "/backend-api/sentinel/chat-requirements/prepare":
					return upstreamTestResponse(200, `{"prepare_token":"ok"}`), nil
				case "/backend-api/sentinel/chat-requirements/finalize":
					return upstreamTestResponse(200, `{"token":"ok"}`), nil
				case "/backend-api/files":
					return upstreamTestResponse(200, `{"file_id":"input","upload_url":"https://storage.test/input"}`), nil
				case "/backend-api/files/input/uploaded":
					if step != "upload_confirm" {
						return upstreamTestResponse(200, `{}`), nil
					}
				case "/backend-api/f/conversation/prepare":
				default:
					submits.Add(1)
					return nil, fmt.Errorf("unexpected path %s", r.URL.Path)
				}
				failures.Add(1)
				return upstreamTestResponse(503, "busy"), nil
			})
			ctx := timedImageRequest(httptest.NewRequest("POST", "/", nil)).Context()
			_, err := s.withImageAccount(ctx, "gpt-image-2", "", func(ctx context.Context, a *Account) ([]upstreamImageResult, error, bool) {
				client := &UpstreamClient{token: a.AccessToken, userAgent: "test", client: do}
				return s.runImageAttemptWithClient(ctx, client, *a, "test", "gpt-image-2", "", "", [][]byte{ref})
			})
			m := imageTimingFrom(ctx)
			if err == nil || failures.Load() != 1 || submits.Load() != 0 || m.values["image_candidates_checked"] != 1 ||
				len(m.failures) != 1 || m.failures[0].Retry != "" || m.values["retry_exhausted"] != 0 {
				t.Fatalf("failures=%d submits=%d timing=%v history=%v err=%v", failures.Load(), submits.Load(), m.values, m.failures, err)
			}
		})
	}
}

func TestImageDenialStopsUnsubmittedBatchOnly(t *testing.T) {
	s := imageRetryTestServer(t, 3, 2, 2)
	s.cfg.ImageAccountRemotePreflight = boolPtr(false)
	ctx, cancel := context.WithTimeout(timedImageRequest(httptest.NewRequest("POST", "/", nil)).Context(), 5*time.Second)
	defer cancel()
	submitted, preparing, canceled := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	image := testPNG(t)
	results, err := collectImageTaskGenerations(ctx, 4, 3, func(ctx context.Context) ([]upstreamImageResult, error) {
		calls.Add(1)
		index := ctx.Value(imageOutputNumberKey{}).(int)
		return s.withImageAccount(ctx, "gpt-image-2", "", func(ctx context.Context, a *Account) ([]upstreamImageResult, error, bool) {
			client := &UpstreamClient{token: a.AccessToken, userAgent: "test", client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
				switch r.URL.Path {
				case "/":
					return upstreamTestResponse(200, testBootstrapHTML), nil
				case "/backend-api/sentinel/chat-requirements/prepare":
					switch index {
					case 2:
						for _, ready := range []chan struct{}{submitted, preparing} {
							select {
							case <-ready:
							case <-ctx.Done():
								return nil, ctx.Err()
							}
						}
						return upstreamTestResponse(403, "<html>Cloudflare</html>"), nil
					case 3:
						close(preparing)
						<-r.Context().Done()
						close(canceled)
						return nil, r.Context().Err()
					}
					return upstreamTestResponse(200, `{"prepare_token":"ok"}`), nil
				case "/backend-api/sentinel/chat-requirements/finalize":
					return upstreamTestResponse(200, `{"token":"ok"}`), nil
				case "/backend-api/f/conversation/prepare":
					return upstreamTestResponse(200, `{"status":"ok"}`), nil
				case "/backend-api/f/conversation":
					if index != 1 {
						return nil, fmt.Errorf("extra submission for output %d", index)
					}
					close(submitted)
					select {
					case <-canceled:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					return upstreamTestResponse(200, `data: {"conversation_id":"turn","message":{"author":{"role":"tool"},"metadata":{"async_task_type":"image_gen"},"content":{"parts":[{"asset_pointer":"sediment://final"}]}}}`+"\n\ndata: [DONE]\n\n"), nil
				case "/backend-api/conversation/turn/attachment/final/download":
					return upstreamTestResponse(200, `{"download_url":"https://example.test/output"}`), nil
				case "/output":
					return upstreamTestResponse(200, string(image)), nil
				default:
					return nil, fmt.Errorf("unexpected path %s", r.URL.Path)
				}
			})}
			return s.runImageAttemptWithClient(ctx, client, *a, "test", "gpt-image-2", "", "", nil)
		})
	})
	m := imageTimingFrom(ctx)
	if imageSetupDenial(err) == nil || len(results) != 1 || results[0].outputNumber != 1 || calls.Load() != 3 ||
		m.values["submission_attempts"] != 1 || len(m.failures) != 1 || m.failures[0].Output != 2 {
		t.Fatalf("outputs=%d calls=%d err=%v timing=%v failures=%v", len(results), calls.Load(), err, m.values, m.failures)
	}
	var failures, success, quota int
	for _, a := range s.store.LoadAccounts() {
		if a.ImageInflight != 0 {
			t.Fatal("canceled output retained its lease")
		}
		failures += a.Fail
		success += a.Success
		quota += a.Quota
	}
	if failures != 1 || success != 1 || quota != 5 {
		t.Fatalf("failures=%d success=%d remaining=%d", failures, success, quota)
	}
}

func TestImageIndependentRetryBudgets(t *testing.T) {
	unavailable := &upstreamStatusError{StatusCode: 503, Path: "/backend-api/files"}
	quota := &imagePreflightError{reason: reasonQuota}
	timeout := &imageTimeoutError{code: "image_account_preflight_timeout", cause: context.DeadlineExceeded}
	for _, tc := range []struct {
		name            string
		failures        []error
		wantStage       string
		wantProbes      int64
		wantGenerations int64
	}{
		{"mixed then success", []error{quota, unavailable, timeout, unavailable}, "", 2, 2},
		{"generation exhausted", []error{unavailable, quota, unavailable, timeout, unavailable}, "generation", 2, 2},
		{"preflight exhausted", []error{timeout, unavailable, quota, timeout, quota}, "preflight", 3, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := imageRetryTestServer(t, 6, 2, 2)
			ctx := timedImageRequest(httptest.NewRequest("POST", "/", nil)).Context()
			seen := map[int64]bool{}
			results, err := s.withImageAccount(ctx, "gpt-image-2", "", func(_ context.Context, a *Account) ([]upstreamImageResult, error, bool) {
				if seen[a.ID] {
					t.Fatal("repeated candidate")
				}
				i := len(seen)
				seen[a.ID] = true
				if i < len(tc.failures) {
					return nil, tc.failures[i], shouldRetryImageAccount(tc.failures[i])
				}
				return []upstreamImageResult{{Bytes: []byte("done")}}, nil, false
			})
			var failure *imagePoolError
			if tc.wantStage == "" {
				if err != nil || len(results) != 1 {
					t.Fatalf("mixed failures prevented success: %v", err)
				}
			} else if !errors.As(err, &failure) || failure.code != imageRetryExhausted || failure.stage != tc.wantStage || !errors.Is(err, tc.failures[len(tc.failures)-1]) {
				t.Fatalf("wrong stop or cause: %#v", failure)
			}
			m := imageTimingFrom(ctx).values
			if m["preflight_switches"] != tc.wantProbes || m["generation_switches"] != tc.wantGenerations || int64(len(seen)) != 1+tc.wantProbes+tc.wantGenerations {
				t.Fatalf("unexpected attempts=%d counters=%v", len(seen), m)
			}
			for _, a := range s.store.LoadAccounts() {
				if a.ImageInflight != 0 {
					t.Fatal("leaked slot")
				}
			}
		})
	}
}

func TestImagePreflightRepeatedAuthStopsOnlyThisRequest(t *testing.T) {
	s := imageRetryTestServer(t, 6, 5, 2)
	const endpoint = "/v1/images/edits"
	ctx, finish := withImageRequestState(timedImageRequest(httptest.NewRequest("POST", endpoint, nil)).Context())
	defer finish()
	callID := s.logCallStart(ctx, nil, endpoint, "gpt-image-2", "图生图", "")
	attempts := 0
	generate := func(ctx context.Context, a *Account) ([]upstreamImageResult, error, bool) {
		attempts++
		client := &UpstreamClient{token: a.AccessToken, client: upstreamDoerFunc(func(req *fhttp.Request) (*fhttp.Response, error) {
			switch req.URL.Path {
			case accountMePath:
				return upstreamTestResponse(401, `{"error":{"code":"invalid_client","message":"private-detail"}}`), nil
			case "/", accountCheckPath, "/backend-api/conversation/init":
				return upstreamTestResponse(200, `{}`), nil
			default:
				t.Errorf("unexpected image request: %s", req.URL.Path)
				return nil, errors.New("unexpected submission")
			}
		})}
		return s.runImageAttemptWithClient(ctx, client, *a, "test", "gpt-image-2", "", "", nil)
	}
	_, err := s.withImageAccount(ctx, "gpt-image-2", "", generate)
	s.logCallFailure(callID, endpoint, "gpt-image-2", "图生图", err, nil)
	_, later := s.withImageAccount(ctx, "gpt-image-2", "", generate)
	if err == nil || later != err || attempts != 3 {
		t.Fatalf("circuit did not stop remaining work: calls=%d err=%v later=%v", attempts, err, later)
	}
	rows := s.logSvc.list("call", "", "", 10)
	detail := rows[0]["detail"].(map[string]any)
	if detail["error_code"] != imageAuthRepeated || detail["preflight_reason"] != string(reasonOAuthClient) ||
		detail["preflight_endpoint"] != accountMePath || detail["preflight_http_status"] != float64(401) || strings.Contains(fmt.Sprint(detail), "private-detail") {
		t.Fatalf("incorrect diagnostics: %v", detail)
	}
	rec := httptest.NewRecorder()
	writeImageGenerationError(rec, err)
	if rec.Code != 502 || strings.Contains(rec.Body.String(), "invalid_client") || strings.Contains(rec.Body.String(), imageAuthRepeated) || strings.Contains(rec.Body.String(), "预检") {
		t.Fatalf("pool rejection leaked: %s", rec.Body.String())
	}
	_, err = s.withImageAccount(t.Context(), "gpt-image-2", "", func(context.Context, *Account) ([]upstreamImageResult, error, bool) {
		return []upstreamImageResult{{Bytes: []byte("ok")}}, nil, false
	})
	if err != nil {
		t.Fatalf("unrelated request stopped: %v", err)
	}
}

func TestImagePreflightDenialCancelsOtherChecks(t *testing.T) {
	for _, tc := range []struct{ path, step string }{
		{accountMePath, "preflight_me"},
		{"/backend-api/conversation/init", "preflight_quota"},
		{accountCheckPath, "preflight_plan"},
	} {
		t.Run(tc.step, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				c := &UpstreamClient{client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
					calls.Add(1)
					if r.URL.Path == tc.path {
						return upstreamTestResponse(403, `{"error":{"code":"access_denied"}}`), nil
					}
					<-r.Context().Done()
					return nil, r.Context().Err()
				})}
				start := time.Now()
				err := c.checkImageAccount(t.Context())
				d := imageSetupDenial(err)
				if d == nil || d.step != tc.step || shouldRetryImageAccount(err) || calls.Load() > 3 || time.Since(start) != 0 {
					t.Fatalf("calls=%d elapsed=%s err=%v", calls.Load(), time.Since(start), err)
				}
			})
		})
	}
}

func TestImageDenialCancelsQueuedAccounts(t *testing.T) {
	s := imageRetryTestServer(t, 1, 2, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	release := make(chan struct{})
	done := make(chan error, 1)
	var calls atomic.Int32
	go func() {
		_, err := collectImageTaskGenerations(ctx, 4, 3, func(ctx context.Context) ([]upstreamImageResult, error) {
			return s.withImageAccount(ctx, "gpt-image-2", "", func(ctx context.Context, a *Account) ([]upstreamImageResult, error, bool) {
				calls.Add(1)
				select {
				case <-release:
					return nil, imageFailureAt(imageBeforeSubmit, "bootstrap", &bootstrapResponseError{403, "<html>Denied</html>"}), true
				case <-ctx.Done():
					return nil, ctx.Err(), false
				}
			})
		})
		done <- err
	}()
	waitImageQueueSize(t, &s.store.imageQueue, 2)
	close(release)
	if err := <-done; imageSetupDenial(err) == nil || calls.Load() != 1 || s.store.imageQueue.count() != 0 {
		t.Fatalf("attempts=%d queued=%d err=%v", calls.Load(), s.store.imageQueue.count(), err)
	}
	_, err := s.withImageAccount(ctx, "gpt-image-2", "", func(context.Context, *Account) ([]upstreamImageResult, error, bool) {
		return []upstreamImageResult{{Bytes: []byte("ok")}}, nil, false
	})
	if err != nil {
		t.Fatalf("next independent request blocked: %v", err)
	}
}

func TestImagePoolFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		name     string
		accounts int
		failure  error
		retry    bool
		code     string
		status   int
	}{
		{"empty", 0, nil, false, imageAccountUnavailable, 503},
		{"no further candidates", 1, &imagePreflightError{reason: reasonAuth}, true, imageAccountUnavailable, 503},
		{"rejected probe", 2, &imagePreflightError{cause: errors.New("invalid response")}, false, imagePreflightFailed, 502},
		{"quota budget spent", 3, &imagePreflightError{reason: reasonQuota}, true, imageRetryExhausted, 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := imageRetryTestServer(t, tc.accounts, 1, 2)
			_, err := s.withImageAccount(t.Context(), "gpt-image-2", "", func(context.Context, *Account) ([]upstreamImageResult, error, bool) {
				return nil, tc.failure, tc.retry
			})
			var pool *imagePoolError
			if !errors.As(err, &pool) || pool.code != tc.code || imageGenerationErrorStatus(err) != tc.status ||
				(tc.failure != nil && !errors.Is(err, tc.failure)) {
				t.Fatalf("got %#v, public=%+v", pool, imageGenerationErrorDetails(err))
			}
		})
	}
}

func TestImageAuthGuardNeedsConsecutiveDistinctRejections(t *testing.T) {
	ctx, finish := withImageRequestState(t.Context())
	defer finish()
	state := imageRequestFrom(ctx)
	denied := func(code string) error {
		return &imagePreflightError{reason: reasonAuth, cause: &upstreamStatusError{
			StatusCode: 401, Body: fmt.Sprintf(`{"error":{"code":%q}}`, code),
		}}
	}
	expired, invalid := denied("token_expired"), denied("invalid_token")
	for i, result := range []error{expired, expired, nil, expired, expired, invalid, invalid} {
		state.observeAuth(ctx, fmt.Sprint(i+1), "shared-client", result)
	}
	state.observeAuth(ctx, "8", "shared-client", invalid)
	if state.stopReason() != nil {
		t.Fatal("three expired or invalid tokens are not a shared client failure")
	}
	client := &imagePreflightError{reason: reasonOAuthClient, cause: &upstreamStatusError{
		StatusCode: 401, Body: `{"error":{"code":"invalid_client"}}`,
	}}
	for i, id := range []string{"first", "first", "second"} {
		state.observeAuth(ctx, fmt.Sprint(i), id, client)
	}
	if state.stopReason() != nil {
		t.Fatal("distinct OAuth clients must not be combined into a shared failure")
	}
	for i, result := range []error{client, client, nil, client, client, invalid, client, client} {
		state.observeAuth(ctx, fmt.Sprint(i), "shared-client", result)
	}
	state.observeAuth(ctx, "7", "shared-client", client)
	if state.stopReason() != nil {
		t.Fatal("passing probes, individual errors or repeated identities must not trip the guard")
	}
	state.observeAuth(ctx, "8", "shared-client", client)
	if !errors.Is(state.stopReason(), client) {
		t.Fatal("third distinct rejection did not stop retries")
	}
}
