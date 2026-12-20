package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

func TestImageRecoverOriginalAfterStreamTimeoutAndExpiredURL(t *testing.T) {
	s := imageRetryTestServer(t, 3, 2, 2)
	reader, writer := io.Pipe()
	go func() {
		fmt.Fprint(writer, "data: {\"conversation_id\":\"original\"}\n\n")
		writer.CloseWithError(context.DeadlineExceeded)
	}()
	tries, resolves := 0, 0
	client := &UpstreamClient{client: upstreamDoerFunc(func(r *fhttp.Request) (*fhttp.Response, error) {
		if r.Method != "GET" {
			t.Fatalf("unexpected resubmission %s", r.Method)
		}
		switch r.URL.Path {
		case "/backend-api/conversation/original":
			return upstreamTestResponse(200, `{"messages":[{"author":{"role":"tool"},"status":"finished_successfully","content":{"parts":[{"asset_pointer":"file-service://result"}]}}]}`), nil
		case "/backend-api/files/result/download":
			resolves++
			return upstreamTestResponse(200, fmt.Sprintf(`{"download_url":"https://cdn.test/version-%d"}`, resolves)), nil
		case "/version-1":
			return upstreamTestResponse(403, "expired"), nil
		case "/version-2":
			return upstreamTestResponse(200, "original bytes"), nil
		}
		return nil, errors.New("unexpected asset")
	})}
	ctx := timedImageRequest(httptest.NewRequest("POST", "/", nil)).Context()
	out, err := s.withImageAccount(ctx, "gpt-image-2", "", func(ctx context.Context, _ *Account) ([]upstreamImageResult, error, bool) {
		tries++
		items, err := client.readImageTurn(ctx, reader, "edit", nil, imageGenerationOptions{Timeout: time.Second})
		return items, err, shouldRetryImageAccount(err)
	})
	if err != nil || tries != 1 || resolves != 2 || len(out) != 1 || string(out[0].Bytes) != "original bytes" {
		t.Fatalf("attempts=%d resolutions=%d results=%v err=%v", tries, resolves, out, err)
	}
	m := imageTimingFrom(ctx).values
	if m["sse_recoveries"] != 1 || m["download_url_refreshes"] != 1 {
		t.Fatal(m)
	}
}

func TestImageSubmittedWorkNeverReplayed(t *testing.T) {
	s := imageRetryTestServer(t, 3, 2, 2)
	for _, failure := range []error{
		imageSubmitFailure(&upstreamStatusError{StatusCode: 503}),
		imageSubmitFailure(io.ErrUnexpectedEOF),
		imagePhaseFailure(imageSubmitted, errNoImageGenerated),
		imagePhaseFailure(imageDownloading, &upstreamStatusError{StatusCode: 503}),
	} {
		calls := 0
		_, err := s.withImageAccount(t.Context(), "gpt-image-2", "", func(context.Context, *Account) ([]upstreamImageResult, error, bool) {
			calls++
			return nil, failure, true // Even a stale retry hint may not replay a POST.
		})
		if !errors.Is(err, failure) || calls != 1 || shouldRetryImageAccount(failure) {
			t.Fatalf("failure=%v calls=%d err=%v", failure, calls, err)
		}
	}
}

func TestImageIdentityRotationAndQueueIsolation(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		checkImageIdentityRotation(t, imageRetryTestServer(t, 0, 2, 2))
	})
	t.Run("postgres", func(t *testing.T) {
		store, err := openStore(t.TempDir(), "postgres", postgresTestSchema(t))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		checkImageIdentityRotation(t, &Server{store: store, cfg: Config{ImageAccountConcurrency: 1}})
	})
}

func checkImageIdentityRotation(t *testing.T, s *Server) {
	t.Helper()
	id := "shared"
	if err := s.store.SaveAccounts([]Account{
		{AccessToken: "one", AccountID: &id, Quota: 10, SourceType: "codex", Type: "plus"},
		{AccessToken: "alias", AccountID: &id, Quota: 10},
		{AccessToken: "two", Quota: 10},
		{AccessToken: "three", Quota: 10},
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var order []string
	for i := range 6 {
		a, err := s.waitImageAccount(ctx, "gpt-image-2", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		order = append(order, imageIdentity(a))
		if i >= 3 && order[i] != order[i-3] {
			t.Fatal("identity ring did not wrap after three distinct identities")
		}
		if err := s.store.releaseImageAccount(a); err != nil {
			t.Fatal(err)
		}
	}
	if len(unique(order)) != 3 {
		t.Fatal("duplicate credentials received extra turns")
	}
	excluded := map[string]bool{}
	for range 3 {
		a, err := s.waitImageAccount(ctx, "gpt-image-2", "", excluded)
		if err != nil {
			t.Fatal(err)
		}
		excluded[accountImageKey(a)] = true
		excluded["identity:"+imageIdentity(a)] = true
		if err := s.store.releaseImageAccount(a); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.waitImageAccount(ctx, "gpt-image-2", "", excluded); !errors.Is(err, errNoImageAccount) {
		t.Fatalf("an excluded identity was selected again: %v", err)
	}
	held, err := s.waitImageAccount(ctx, "plus-codex-gpt-image-2", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.store.releaseImageAccount(held)
	job, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() {
		_, err := s.waitImageAccount(job, "plus-codex-gpt-image-2", "", nil)
		done <- err
	}()
	waitImageQueueSize(t, &s.store.imageQueue, 1)
	web, err := s.waitImageAccount(ctx, "gpt-image-2", "", nil)
	if err != nil || imageIdentity(web) == imageIdentity(held) {
		t.Fatalf("web blocked by busy Codex identity: %v", err)
	}
	defer s.store.releaseImageAccount(web)
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestImageWaitYieldsLeaseAndRevalidates(t *testing.T) {
	s := imageRetryTestServer(t, 1, 2, 2)
	group, err := s.store.SaveProxyGroup(proxyGroupInput{Name: "test", Nodes: []proxyNodeInput{{URL: "http://127.0.0.1:8081", ImageConcurrencyLimit: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.SaveProxyDefaults(proxyReference{Mode: "group", GroupID: group.ID}, nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	_, release, err := s.acquireImageProxyRoute(ctx, proxyRoute{NodeID: group.Nodes[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	done := make(chan error, 1)
	go func() {
		_, err := s.withImageAccount(ctx, "gpt-image-2", "", func(ctx context.Context, a *Account) ([]upstreamImageResult, error, bool) {
			if a.AccessToken != "updated" || a.imageEgress.route.NodeID != group.Nodes[0].ID {
				return nil, errors.New("stale account or unreserved route"), false
			}
			return []upstreamImageResult{{Bytes: []byte("ok")}}, nil, false
		})
		done <- err
	}()
	waitImageQueueSize(t, &s.imageEgressQueue, 1)
	for {
		row := s.store.LoadAccounts()[0]
		if row.ImageInflight == 0 {
			if err := s.store.UpdateAccountByID(row.ID, func(rows []Account) []Account {
				rows[0].AccessToken = "updated"
				return rows
			}); err != nil {
				t.Fatal(err)
			}
			break
		}
		if ctx.Err() != nil {
			t.Fatal("account lease was held while waiting for a proxy")
		}
		time.Sleep(time.Millisecond)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	row := s.store.LoadAccounts()[0]
	if row.ImageInflight != 0 || row.Success != 1 || row.Quota != 1 || len(s.imageEgressInflight) != 0 {
		t.Fatal("incorrect settlement after yielding the slot")
	}
}

func TestImageSharedResultAndQueueDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := withImageBudget(t.Context(), 300, 10)
		defer cancel()
		started := time.Now()
		first, end := imageWaitContext(ctx, "account_queue_ms")
		time.Sleep(6 * time.Second)
		if first.Err() != nil {
			t.Fatal(first.Err())
		}
		end()
		time.Sleep(120 * time.Second)
		second, end := imageWaitContext(ctx, "proxy_queue_ms")
		<-second.Done()
		end()
		if time.Since(started) != 130*time.Second || ctx.Err() != nil {
			t.Fatal("queue budget reset or counted processing time")
		}
		<-ctx.Done()
		d := imageGenerationErrorDetails(imageBudgetError(ctx, ctx.Err()))
		if time.Since(started) != 300*time.Second || d.Code != "image_result_timeout" || d.Message != imageGatewayTimeoutMessage {
			t.Fatalf("total elapsed=%s details=%+v", time.Since(started), d)
		}
	})
}

func TestImageSharedResultDeadlineAcrossAccountSwitch(t *testing.T) {
	s := imageRetryTestServer(t, 3, 2, 2)
	s.cfg.ImageResultTimeoutSecs = 1
	var first time.Time
	tries := 0
	_, err := s.withImageAccount(t.Context(), "gpt-image-2", "", func(ctx context.Context, _ *Account) ([]upstreamImageResult, error, bool) {
		tries++
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("missing shared deadline")
		}
		if tries == 1 {
			first = deadline
			failure := imagePhaseFailure(imageBeforeSubmit, imageDeadline(context.DeadlineExceeded, "image_init_timeout", "初始化生图会话"))
			return nil, failure, shouldRetryImageAccount(failure)
		}
		if !deadline.Equal(first) {
			t.Fatal("account switch reset the shared deadline")
		}
		<-ctx.Done()
		return nil, imagePhaseFailure(imageSubmitted, ctx.Err()), true
	})
	detail := imageGenerationErrorDetails(err)
	var stage *imagePhaseError
	if tries != 2 || !errors.As(err, &stage) || stage.phase != imageSubmitted ||
		detail.Code != "image_result_timeout" || detail.Message != imageGatewayTimeoutMessage {
		t.Fatalf("tries=%d err=%v detail=%+v", tries, err, detail)
	}
	for _, row := range s.store.LoadAccounts() {
		if row.ImageInflight != 0 || row.Quota != 2 {
			t.Fatal("shared deadline leaked a lease or charged a failed output")
		}
	}
}

func TestImageParallelBatchIndependentOfAccountLimit(t *testing.T) {
	s := imageRetryTestServer(t, 4, 2, 2)
	s.cfg.ImageBatchConcurrency = 2
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	var active, peak atomic.Int32
	both := make(chan struct{}, 2)
	start := make(chan struct{})
	go func() {
		for range 2 {
			select {
			case <-both:
			case <-ctx.Done():
				return
			}
		}
		close(start)
	}()
	items, err := collectImageTaskGenerations(ctx, 4, s.imageBatchConcurrency(), func(ctx context.Context) ([]upstreamImageResult, error) {
		return s.withImageAccount(ctx, "gpt-image-2", "", func(ctx context.Context, a *Account) ([]upstreamImageResult, error, bool) {
			n := active.Add(1)
			defer active.Add(-1)
			for prev := peak.Load(); n > prev && !peak.CompareAndSwap(prev, n); prev = peak.Load() {
			}
			both <- struct{}{}
			select {
			case <-ctx.Done():
				return nil, ctx.Err(), false
			case <-start:
				return []upstreamImageResult{{Bytes: []byte("ok")}}, nil, false
			}
		})
	})
	if err != nil || len(items) != 4 || peak.Load() != 2 || active.Load() != 0 {
		t.Fatalf("items=%d peak=%d err=%v", len(items), peak.Load(), err)
	}
}

func TestImageSelectionLimitAndSeparateRetryClasses(t *testing.T) {
	s := imageRetryTestServer(t, 23, 19, 2)
	tries := 0
	_, err := s.withImageAccount(t.Context(), "gpt-image-2", "", func(context.Context, *Account) ([]upstreamImageResult, error, bool) {
		tries++
		return nil, &imagePreflightError{reason: reasonQuota}, true
	})
	var pool *imagePoolError
	if !errors.As(err, &pool) || pool.stage != "preflight" || tries != 20 {
		t.Fatalf("candidates=%d err=%v", tries, err)
	}
	timeout := errors.New("dial tcp: i/o timeout")
	handshake := errors.New("net/http: TLS handshake timeout")
	unavailable := &upstreamStatusError{StatusCode: 503, Path: "/backend-api/files"}
	steps := []error{timeout, unavailable, handshake, unavailable, handshake, timeout}
	tries = 0
	_, err = s.withImageAccount(t.Context(), "gpt-image-2", "", func(context.Context, *Account) ([]upstreamImageResult, error, bool) {
		tries++
		if tries > len(steps) {
			t.Fatal("connection timeout counter reset")
		}
		e := imagePhaseFailure(imageBeforeSubmit, steps[tries-1])
		return nil, e, shouldRetryImageAccount(e)
	})
	if tries != len(steps) || !errors.Is(err, timeout) || !errors.As(err, &pool) || pool.code != imageRetryExhausted {
		t.Fatalf("attempts=%d err=%v", tries, err)
	}
}

func TestImageSchedulingRejectsOutOfRangeSettings(t *testing.T) {
	s := &Server{root: t.TempDir(), cfg: Config{AuthKey: "test", Extra: map[string]any{}}}
	for _, body := range []string{`{"image_candidate_limit":0}`, `{"image_candidate_limit":101}`, `{"image_queue_timeout_secs":-1}`, `{"image_result_timeout_secs":0}`, `{"image_batch_concurrency":1.5}`} {
		r := httptest.NewRequest("POST", "/api/settings", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer test")
		w := httptest.NewRecorder()
		s.handleSettings(w, r)
		if w.Code != 400 || len(s.cfg.Extra) != 0 {
			t.Fatalf("accepted invalid settings: %s", body)
		}
	}
}
