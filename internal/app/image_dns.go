package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// Share in-flight lookups and validated results only within this edit.
type imageSourceReader struct {
	mu      sync.Mutex
	lookups singleflight.Group
	hosts   map[string][]net.IP
}

type imageDNSFailure struct {
	reason   string
	attempts int
	elapsed  time.Duration
}

// A simultaneous lookup on the default resolver can outlive our first
// deadline. Retrying on a separate resolver avoids rejoining that lookup.
var imageDNSAttempts = [...]struct {
	timeout time.Duration
	lookup  func(context.Context, string) ([]net.IPAddr, error)
}{
	{2 * time.Second, net.DefaultResolver.LookupIPAddr},
	{6 * time.Second, new(net.Resolver).LookupIPAddr},
}

func (reader *imageSourceReader) publicAddresses(ctx context.Context, host string) ([]net.IP, error) {
	result, err, _ := reader.lookups.Do(host, func() (any, error) {
		reader.mu.Lock()
		ips := reader.hosts[host]
		reader.mu.Unlock()
		if len(ips) > 0 {
			return ips, nil
		}
		return reader.lookupPublicAddresses(ctx, host)
	})
	if err != nil {
		return nil, err
	}
	return result.([]net.IP), nil
}

func (reader *imageSourceReader) lookupPublicAddresses(ctx context.Context, host string) ([]net.IP, error) {
	started := time.Now()
	attempts := 0
	failure := func(reason string) error {
		dns := &imageDNSFailure{reason: reason, attempts: attempts, elapsed: time.Since(started)}
		return &imageURLFetchError{
			reason: fmt.Sprintf("DNS %s (attempts=%d, elapsed_ms=%d)", reason, attempts, dns.elapsed.Milliseconds()),
			dns:    dns,
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, failure(imageDNSContextReason(err))
		}
		attempt := imageDNSAttempts[attempts]
		attempts++
		attemptCtx, cancel := context.WithTimeout(ctx, attempt.timeout)
		entries, err := attempt.lookup(attemptCtx, host)
		cancel()
		if ctx.Err() != nil {
			return nil, failure(imageDNSContextReason(ctx.Err()))
		}
		if err == nil && len(entries) > 0 {
			ips := make([]net.IP, 0, len(entries))
			for _, entry := range entries {
				if !isPublicImageIP(entry.IP) {
					return nil, errors.New("image_url host is not publicly reachable")
				}
				ips = append(ips, entry.IP)
			}
			reader.mu.Lock()
			if reader.hosts == nil {
				reader.hosts = make(map[string][]net.IP)
			}
			reader.hosts[host] = ips
			reader.mu.Unlock()
			return ips, nil
		}
		reason, retry := imageDNSReason(err)
		if !retry || !imageRetriesEnabled(ctx) || attempts >= len(imageDNSAttempts) {
			return nil, failure(reason)
		}
		traceLogf(ctx, "reference DNS retry reason=%s elapsed_ms=%d", reason, time.Since(started).Milliseconds())
		if !sleepContext(ctx, 200*time.Millisecond) {
			return nil, failure(imageDNSContextReason(ctx.Err()))
		}
	}
}

func imageDNSContextReason(err error) string {
	if errors.Is(err, context.Canceled) {
		return "request_canceled"
	}
	return "request_deadline"
}

// Resolver errors may contain user-controlled hostnames and local DNS details.
func imageDNSReason(err error) (string, bool) {
	var dns *net.DNSError
	var netErr net.Error
	switch {
	case err == nil:
		return "empty_response", true
	case errors.Is(err, context.Canceled):
		return "request_canceled", false
	case errors.As(err, &dns) && dns.IsNotFound:
		return "not_found", false
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "timeout", true
	case dns != nil && dns.IsTemporary:
		return "temporary_failure", true
	default:
		return "lookup_failed", false
	}
}
