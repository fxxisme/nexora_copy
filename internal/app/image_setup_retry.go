package app

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"strings"
	"syscall"
	"time"

	http "github.com/bogdanfinn/fhttp"
)

// A local retry has already been considered. Do not multiply this budget by
// replaying all uploads and session preparation on a different account.
type imageSetupStop struct{ cause error }

func (e *imageSetupStop) Error() string { return e.cause.Error() }
func (e *imageSetupStop) Unwrap() error { return e.cause }

func imageSetupRetryStopped(err error) bool {
	var stopped *imageSetupStop
	return errors.As(err, &stopped)
}

func imageSetupTransient(err error) (time.Duration, bool) {
	var status *upstreamStatusError
	if errors.As(err, &status) {
		return status.RetryAfter, status.StatusCode == 502 || status.StatusCode == 503 || status.StatusCode == 504
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || isProxyConnectionFailure(err) {
		return 0, false
	}
	var network net.Error
	return 0, errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		(errors.As(err, &network) && network.Timeout())
}

// Only repeat a prepare with the same turn ID or a confirmation of the same
// file. Allocation and the billable conversation POST must never enter here.
func (c *UpstreamClient) postImageSetup(ctx context.Context, path string, headers map[string]string, payload any) (*http.Response, error) {
	var step string
	switch {
	case path == "/backend-api/f/conversation/prepare":
		step = "prepare"
	case strings.HasPrefix(path, "/backend-api/files/") && strings.HasSuffix(path, "/uploaded"):
		step = "upload_confirm"
	default:
		return nil, errors.New("unexpected image preparation endpoint")
	}
	for i := 0; ; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		resp, err := c.do(ctx, http.MethodPost, path, headers, payload, false)
		if err == nil {
			return resp, nil
		}
		after, transient := imageSetupTransient(err)
		if !transient || !imageRetriesEnabled(ctx) {
			return nil, err
		}
		// Large Retry-After values are not an invitation to retry sooner.
		delay := max(after, (250*time.Millisecond<<i)+rand.N(100*time.Millisecond))
		deadline, bounded := ctx.Deadline()
		if i >= 2 || delay > 3*time.Second || (bounded && time.Until(deadline) <= delay+100*time.Millisecond) {
			return nil, &imageSetupStop{cause: err}
		}
		recordImageAttemptFailure(ctx, imageFailureAt(imageBeforeSubmit, step, err), "step")
		end := imageBreakdown(ctx, "setup_backoff_ms")
		select {
		case <-ctx.Done():
			end()
			return nil, ctx.Err()
		case <-time.After(delay):
			end()
		}
		imageTimingFrom(ctx).add("setup_retries", 1)
	}
}
