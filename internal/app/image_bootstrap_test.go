package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	stdhttp "net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	http "github.com/bogdanfinn/fhttp"
)

const testBootstrapHTML = `<html data-build="build-1"><script src="/app.js"></script></html>`

func TestImageBootstrapDiagnostics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache imageBootstrapCache
		page := fmt.Sprintf(`<!DOCTYPE html><html data-build="%s" data-seq="%s"><script src="/c/path/_/app.js"></script></html>`, defaultClientVersion, defaultClientBuild)
		headers := http.Header{"Cache-Control": {"max-age=60"}, "Age": {"10"}}
		client := &UpstreamClient{client: upstreamDoerFunc(func(*http.Request) (*http.Response, error) {
			return upstreamTestResponseWithHeader(200, page, headers), nil
		})}
		load := func() map[string]int64 {
			ctx := timedImageRequest(httptest.NewRequest("POST", "/", nil)).Context()
			if err := cache.load(ctx, client); err != nil {
				t.Fatal(err)
			}
			return imageTimingFrom(ctx).values
		}
		if m := load(); m["bootstrap_miss_absent"] != 1 || m["bootstrap_cache_stores"] != 1 || m["bootstrap_ttl_ms"] != 50000 || m["bootstrap_version_match"] != 1 {
			t.Fatalf("first response: %v", m)
		}
		time.Sleep(10 * time.Second)
		if m := load(); m["bootstrap_remaining_ms"] != 40000 || m["bootstrap_requests"] != 0 || m["bootstrap_version_match"] != 0 {
			t.Fatalf("hit: %v", m)
		}
		time.Sleep(40 * time.Second)
		page = testBootstrapHTML
		headers = http.Header{"Cache-Control": {"private"}}
		if m := load(); m["bootstrap_miss_expired"] != 1 || m["bootstrap_version_mismatch"] != 1 || m["bootstrap_skip_private"] != 1 || m["bootstrap_cache_stores"] != 0 {
			t.Fatalf("expired: %v", m)
		}
		page = `<html><script src="/app.js"></script></html>`
		headers = http.Header{"Vary": {"Authorization"}}
		if m := load(); m["bootstrap_skip_vary"] != 1 || m["bootstrap_version_unknown"] != 1 || m["bootstrap_cache_stores"] != 0 {
			t.Fatalf("private response: %v", m)
		}
	})
}

func TestImageBootstrapSharedRefreshAndExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var server Server
		cache := server.imageGenerationOptions().bootstrapCache
		var calls atomic.Int32
		ready := make(chan struct{})
		do := upstreamDoerFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != chatGPTBaseURL+"/" || req.Header.Get("Authorization") != "Bearer fixture" {
				t.Error("expected authenticated first-party homepage request")
			}
			n := calls.Add(1)
			<-ready
			return upstreamTestResponseWithHeader(200, strings.Replace(testBootstrapHTML, "build-1", fmt.Sprintf("build-%d", n), 1),
				http.Header{"Set-Cookie": {"session=private"}}), nil
		})
		const count = 10
		var clients [count]UpstreamClient
		var requests [count]context.Context
		var wg sync.WaitGroup
		for i := range clients {
			clients[i] = UpstreamClient{client: do, token: "fixture", sessionID: fmt.Sprint(i)}
			requests[i] = timedImageRequest(httptest.NewRequest("POST", "/", nil)).Context()
			wg.Go(func() {
				if err := cache.load(requests[i], &clients[i]); err != nil {
					t.Errorf("load: %v", err)
				}
			})
		}
		synctest.Wait()
		time.Sleep(250 * time.Millisecond)
		close(ready)
		wg.Wait()
		var hits, waits, gets int64
		for i, c := range clients {
			if c.sessionID != fmt.Sprint(i) || c.token != "fixture" || c.dataBuild != "build-1" ||
				len(c.scriptSources) != 1 || c.scriptSources[0] != "/app.js" {
				t.Fatalf("unexpected session or resources for client %d", i)
			}
			c.scriptSources[0] = "/modified.js"
			m := imageTimingFrom(requests[i]).values
			hits += m["bootstrap_cache_hits"]
			waits += m["bootstrap_shared_waits"]
			gets += m["bootstrap_requests"]
			if m["bootstrap_shared_wait_ms"] != 250*m["bootstrap_shared_waits"] {
				t.Fatalf("inconsistent shared wait: %v", m)
			}
		}
		if calls.Load() != 1 || gets != 1 || hits != count-1 || waits != count-1 {
			t.Fatalf("calls=%d gets=%d hits=%d waits=%d", calls.Load(), gets, hits, waits)
		}
		time.Sleep(10*time.Minute - time.Millisecond)
		client := &UpstreamClient{client: do, token: "fixture"}
		if err := cache.load(t.Context(), client); err != nil || client.scriptSources[0] != "/app.js" || calls.Load() != 1 {
			t.Fatalf("cache mutated or expired early: calls=%d err=%v", calls.Load(), err)
		}
		time.Sleep(time.Millisecond)
		if err := cache.load(t.Context(), client); err != nil || client.dataBuild != "build-2" || calls.Load() != 2 {
			t.Fatalf("expired result: build=%q calls=%d err=%v", client.dataBuild, calls.Load(), err)
		}
		other := &Server{}
		if err := other.imageGenerationOptions().bootstrapCache.load(t.Context(), client); err != nil || calls.Load() != 3 {
			t.Fatalf("separate server reused cache: calls=%d err=%v", calls.Load(), err)
		}
	})
}

func TestImageBootstrapSharesOnlyPublicResourcesAcrossAccounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache imageBootstrapCache
		var calls atomic.Int32
		release := make(chan struct{})
		load := func(id int64, token string) error {
			ctx := context.WithValue(t.Context(), imagePreflightKey{}, imagePreflightAttempt{accountID: id})
			workspace := fmt.Sprintf("workspace-%d", id)
			client := &UpstreamClient{token: token, accountID: workspace, sessionID: token + "-session", client: upstreamDoerFunc(func(req *http.Request) (*http.Response, error) {
				calls.Add(1)
				<-release
				return upstreamTestResponseWithHeader(200, testBootstrapHTML, http.Header{"Set-Cookie": {"session=private"}}), nil
			})}
			if err := cache.load(ctx, client); err != nil {
				return err
			}
			headers := client.headers(accountMePath, nil)
			if client.dataBuild != "build-1" || len(client.scriptSources) != 1 || client.scriptSources[0] != "/app.js" ||
				headers.Get("ChatGPT-Account-Id") != workspace || headers.Get("Authorization") != "Bearer "+token ||
				headers.Get("OAI-Session-Id") != token+"-session" || headers.Get("Cookie") != "" {
				return fmt.Errorf("incorrect resources or session for account %d", id)
			}
			return nil
		}
		done := make(chan error, 3)
		go func() { done <- load(1, "first") }()
		go func() { done <- load(2, "other") }()
		go func() { done <- load(1, "rotated") }()
		synctest.Wait()
		close(release)
		for range cap(done) {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		if err := load(3, "later"); err != nil || calls.Load() != 1 {
			t.Fatalf("shared homepage calls=%d err=%v", calls.Load(), err)
		}
	})
}

func TestImageBootstrapRespectsOriginFreshness(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers http.Header
		life    time.Duration
	}{
		{"shared cache", http.Header{"Cache-Control": {"public, max-age=300", `s-maxage="60"`}, "Age": {"20"}}, 40 * time.Second},
		{"local cap", http.Header{"Cache-Control": {"max-age=86400"}}, 10 * time.Minute},
		{"expires", http.Header{}, time.Minute},
		{"expired", http.Header{"Cache-Control": {"max-age=30"}, "Age": {"30"}}, 0},
		{"vary cookie", http.Header{"Vary": {"Accept-Encoding, Cookie"}}, 0},
		{"vary authorization", http.Header{"Vary": {"Authorization"}}, 0},
		{"vary device", http.Header{"Vary": {"OAI-Device-Id"}}, 0},
		{"vary session", http.Header{"Vary": {"Accept-Encoding, OAI-Session-Id"}}, 0},
		{"vary all", http.Header{"Vary": {"*"}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				if tc.name == "expires" {
					tc.headers.Set("Expires", time.Now().UTC().Add(time.Minute).Format(stdhttp.TimeFormat))
				}
				var cache imageBootstrapCache
				calls := 0
				do := upstreamDoerFunc(func(*http.Request) (*http.Response, error) {
					calls++
					return upstreamTestResponseWithHeader(200, testBootstrapHTML, tc.headers), nil
				})
				check := func(want int) {
					t.Helper()
					if err := cache.load(t.Context(), &UpstreamClient{client: do}); err != nil || calls != want {
						t.Fatalf("homepage calls=%d want=%d err=%v", calls, want, err)
					}
				}
				check(1)
				if tc.life > 0 {
					time.Sleep(tc.life - time.Millisecond)
					check(1)
					time.Sleep(time.Millisecond)
				}
				check(2)
			})
		})
	}
}

func TestImageBootstrapIndependentCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache imageBootstrapCache
		var calls atomic.Int32
		do := upstreamDoerFunc(func(r *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			time.Sleep(time.Second)
			return upstreamTestResponse(200, testBootstrapHTML), nil
		})
		start := func(ctx context.Context) <-chan error {
			done := make(chan error, 1)
			go func() { done <- cache.load(ctx, &UpstreamClient{client: do}) }()
			synctest.Wait()
			return done
		}
		owner, cancelOwner := context.WithCancel(t.Context())
		defer cancelOwner()
		waiter, cancelWaiter := context.WithCancel(t.Context())
		defer cancelWaiter()
		first, second, third, fourth := start(owner), start(waiter), start(t.Context()), start(t.Context())
		cancelWaiter()
		if err := <-second; !errors.Is(err, context.Canceled) || calls.Load() != 1 {
			t.Fatalf("waiter cancellation: calls=%d err=%v", calls.Load(), err)
		}
		cancelOwner()
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Fatalf("owner cancellation: %v", err)
		}
		if a, b := <-third, <-fourth; a != nil || b != nil || calls.Load() != 2 {
			t.Fatalf("remaining calls=%d results=%v, %v", calls.Load(), a, b)
		}
	})
}

func TestImageBootstrapDoesNotShareInvalidResponses(t *testing.T) {
	for _, tc := range []struct {
		name, body, policy string
		status             int
	}{
		{"empty", `<html></html>`, "", 200},
		{"partial", testBootstrapHTML, "", 206},
		{"oversized", testBootstrapHTML + strings.Repeat(" ", 2<<20), "", 200},
		{"signed", `<script src="/app.js?signature=private"></script>`, "", 200},
		{"other origin", `<script src="https://unknown.test/app.js"></script>`, "", 200},
		{"private", testBootstrapHTML, "private, max-age=60", 200},
		{"no store", testBootstrapHTML, "NO-STORE", 200},
		{"no cache", testBootstrapHTML, "public, no-cache", 200},
		{"revalidate", testBootstrapHTML, "max-age=0", 200},
		{"invalid lifetime", testBootstrapHTML, "max-age=bad", 200},
		{"interrupted", testBootstrapHTML, "", 200},
		{"denied", `{"error":"forbidden"}`, "", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var cache imageBootstrapCache
				calls := 0
				client := &UpstreamClient{client: upstreamDoerFunc(func(*http.Request) (*http.Response, error) {
					calls++
					resp := upstreamTestResponseWithHeader(tc.status, tc.body, http.Header{"Cache-Control": {tc.policy}})
					if tc.name == "interrupted" {
						resp.Body = io.NopCloser(io.MultiReader(resp.Body, iotest.ErrReader(io.ErrUnexpectedEOF)))
					}
					return resp, nil
				})}
				err := cache.load(t.Context(), client)
				if (err != nil) != (tc.name == "interrupted" || tc.status == 403) {
					t.Fatalf("unexpected first result: %v", err)
				}
				before := calls
				client.client = upstreamDoerFunc(func(*http.Request) (*http.Response, error) {
					calls++
					return upstreamTestResponse(200, testBootstrapHTML), nil
				})
				if err := cache.load(t.Context(), client); err != nil || calls != before+1 || client.dataBuild != "build-1" {
					t.Fatalf("unusable response cached: before=%d after=%d err=%v", before, calls, err)
				}
			})
		})
	}
}

func TestImageBootstrapRefusalClassification(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		reason string
		calls  int
	}{
		{403, `<html>private</html>`, "上游请求失败", 1},
		{403, `<!DOCTYPE html><title>Cloudflare</title>private`, "上游明确拦截访问", 1},
		{403, `ERR_ACCESS_DENIED private`, "上游明确拦截访问", 1},
		{403, `{"error":{"message":"<html>private Cloudflare"}}`, "上游拒绝访问", 1},
		{403, `{"error":{"code":"invalid_token","message":"private"}}`, "首页认证被拒绝", 1},
		{401, `private`, "首页认证被拒绝", 1},
	} {
		t.Run(tc.body, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				client := &UpstreamClient{client: upstreamDoerFunc(func(*http.Request) (*http.Response, error) {
					calls++
					return upstreamTestResponse(tc.status, tc.body), nil
				})}
				ctx := timedImageRequest(httptest.NewRequest("POST", "/", nil)).Context()
				err := imageFailureAt(imageBeforeSubmit, "bootstrap", client.bootstrapWithRetry(ctx, true))
				if err == nil || calls != tc.calls || shouldRetryImageAccount(err) || accountErrorReason(err) != "" ||
					imageAttemptReason(err) != tc.reason || strings.Contains(err.Error(), "private") || imageGenerationErrorDetails(err).Message != publicImageFailed {
					t.Fatalf("calls=%d reason=%q account=%q err=%v", calls, imageAttemptReason(err), accountErrorReason(err), err)
				}
			})
		})
	}
	auth := &upstreamStatusError{Path: accountMePath, StatusCode: 403, Body: `{"error":{"code":"invalid_token"}}`}
	if accountErrorReason(auth) != reasonAuth || imageAttemptReason(auth) != reasonAuth.label() {
		t.Fatal("authenticated endpoint lost its structured reason")
	}
}

func TestImageAccessSharedHomepageBlockExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache, other imageBootstrapCache
		route := proxyRoute{URL: "http://proxy.test:8080"}
		var calls atomic.Int32
		release := make(chan struct{})
		do := upstreamDoerFunc(func(r *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				<-release
				return upstreamTestResponse(403, "<html>Cloudflare</html>"), nil
			}
			return upstreamTestResponse(200, testBootstrapHTML), nil
		})
		load := func() error {
			return cache.load(t.Context(), &UpstreamClient{proxyRoute: route, client: do})
		}
		results := make(chan error, 10)
		for range cap(results) {
			go func() { results <- load() }()
		}
		synctest.Wait()
		close(release)
		blocked, cooled := 0, 0
		for range cap(results) {
			err := <-results
			if denial := imageSetupDenial(err); denial != nil && denial.accessKind == forbiddenBlock {
				blocked++
			} else if errors.Is(err, errImageAccessCooldown) {
				cooled++
			} else {
				t.Fatalf("unexpected shared result: %v", err)
			}
		}
		if blocked != 1 || cooled != 9 || calls.Load() != 1 || other.cooling(route) || cache.cooling(proxyRoute{}) {
			t.Fatalf("blocked=%d cooled=%d requests=%d", blocked, cooled, calls.Load())
		}
		time.Sleep(60*time.Second - time.Millisecond)
		if err := load(); !errors.Is(err, errImageAccessCooldown) || calls.Load() != 1 {
			t.Fatalf("early expiration: calls=%d err=%v", calls.Load(), err)
		}
		time.Sleep(time.Millisecond)
		if err := load(); err != nil || calls.Load() != 2 || cache.cooling(route) {
			t.Fatalf("cooldown was extended: calls=%d err=%v", calls.Load(), err)
		}
	})
}

func TestImageAccessHTMLRefusalDoesNotCoolSharedHomepage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache imageBootstrapCache
		route := proxyRoute{URL: "http://proxy.test:8080"}
		var calls atomic.Int32
		release := make(chan struct{})
		load := func() error {
			return cache.load(t.Context(), &UpstreamClient{proxyRoute: route, client: upstreamDoerFunc(func(*http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					<-release
					return upstreamTestResponse(403, "<html>access denied</html>"), nil
				}
				return upstreamTestResponse(200, testBootstrapHTML), nil
			})})
		}
		first, second := make(chan error, 1), make(chan error, 1)
		go func() { first <- load() }()
		synctest.Wait()
		go func() { second <- load() }()
		synctest.Wait()
		close(release)
		if d := imageSetupDenial(<-first); d == nil || d.accessKind != forbiddenHTML {
			t.Fatalf("unexpected initial denial: %v", d)
		}
		if err := <-second; err != nil || calls.Load() != 2 || cache.cooling(route) {
			t.Fatalf("independent request affected by prior 403: calls=%d err=%v", calls.Load(), err)
		}
	})
}

func TestImageAccessPrivateHomepageAndDirectConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache imageBootstrapCache
		route := proxyRoute{URL: "http://proxy.test:8080"}
		release := make(chan struct{})
		done := make(chan error, 2)
		load := func(r proxyRoute, body string) error {
			return cache.load(t.Context(), &UpstreamClient{proxyRoute: r, client: upstreamDoerFunc(func(*http.Request) (*http.Response, error) {
				<-release
				return upstreamTestResponse(403, body), nil
			})})
		}
		go func() {
			done <- load(route, `{"error":{"code":"invalid_token","message":"<html>access denied</html>"}}`)
		}()
		synctest.Wait()
		go func() { done <- load(route, "ERR_ACCESS_DENIED") }()
		synctest.Wait()
		close(release)
		kinds := map[forbiddenKind]int{}
		for range 2 {
			d := imageSetupDenial(<-done)
			if d == nil {
				t.Fatal("expected independent homepage refusals")
			}
			kinds[d.accessKind]++
		}
		if kinds[forbiddenOther] != 1 || kinds[forbiddenBlock] != 1 || !cache.cooling(route) {
			t.Fatalf("wrong private response handling: %v", kinds)
		}
		for range 2 {
			err := load(proxyRoute{}, "<html>Cloudflare</html>")
			if d := imageSetupDenial(err); d == nil || d.accessKind != forbiddenBlock {
				t.Fatalf("unexpected direct connection cooldown: %v", err)
			}
		}
	})
}
