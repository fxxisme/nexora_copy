package app

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/bogdanfinn/fhttp/httptrace"
)

type imageTimingKey struct{}

// Durations are cumulative work per stage. Parallel uploads and concurrent slots can overlap.
type imageTimings struct {
	started   time.Time
	mu        sync.Mutex
	values    map[string]int64
	workMS    int64 // completed top-level stages only, excluding all breakdowns
	active    int
	busySince time.Time
	covered   time.Duration
}

func timedImageRequest(r *http.Request) *http.Request {
	if imageTimingFrom(r.Context()) != nil {
		return r
	}
	m := &imageTimings{started: time.Now(), values: make(map[string]int64)}
	return r.WithContext(context.WithValue(r.Context(), imageTimingKey{}, m))
}

func imageTimingFrom(ctx context.Context) *imageTimings {
	m, _ := ctx.Value(imageTimingKey{}).(*imageTimings)
	return m
}

func (m *imageTimings) add(name string, n int64) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.values[name] += n
	m.mu.Unlock()
}

// Stream milestones are offsets from the response headers, not additional
// stages. Keep the longest silent interval across all turns of the request.
type imageSSEClock struct {
	start, last, tool, candidate time.Time
	longest                      time.Duration
	events                       int64
	metrics                      *imageTimings
}

func (c *imageSSEClock) observe(toolSeen bool, files, attachments, inputs []string) {
	if c.metrics == nil {
		return
	}
	now := time.Now()
	if c.events == 0 {
		c.metrics.add("sse_first_event_ms", now.Sub(c.start).Milliseconds())
	}
	c.events++
	c.longest = max(c.longest, now.Sub(c.last))
	c.last = now
	if toolSeen && c.tool.IsZero() {
		c.tool = now
		c.metrics.add("sse_first_tool_ms", now.Sub(c.start).Milliseconds())
	}
	if c.candidate.IsZero() {
		output := func(id string) bool { return id != "" && id != "file_upload" && !slices.Contains(inputs, id) }
		if slices.ContainsFunc(files, output) || slices.ContainsFunc(attachments, output) {
			c.candidate = now
			c.metrics.add("sse_first_image_ms", now.Sub(c.start).Milliseconds())
		}
	}
}

func (c *imageSSEClock) finish() {
	if c.metrics == nil {
		return
	}
	end := time.Now()
	if !c.candidate.IsZero() {
		c.metrics.add("sse_after_image_ms", end.Sub(c.candidate).Milliseconds())
	}
	gap := max(c.longest, end.Sub(c.last)).Milliseconds()
	c.metrics.mu.Lock()
	c.metrics.values["sse_max_gap_ms"] = max(c.metrics.values["sse_max_gap_ms"], gap)
	c.metrics.values["sse_events"] += c.events
	c.metrics.mu.Unlock()
}

// A breakdown belongs to a parent stage, so it must not extend the covered
// interval or contribute to the sum of independent stages.
func imageBreakdown(ctx context.Context, name string) func() {
	m := imageTimingFrom(ctx)
	if m == nil {
		return func() {}
	}
	start := time.Now()
	return func() { m.add(name, time.Since(start).Milliseconds()) }
}

// Use the same trace package as the Web transport. Some transports (e.g.
// subprocesses) do not emit these events; leave their breakdown absent.
func traceImageSubmit(ctx context.Context) (context.Context, func()) {
	m := imageTimingFrom(ctx)
	if m == nil {
		return ctx, func() {}
	}
	start := time.Now()
	var mu sync.Mutex
	var connected, written time.Time
	var reused bool
	trace := &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			mu.Lock()
			connected, written, reused = time.Now(), time.Time{}, info.Reused
			mu.Unlock()
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				mu.Lock()
				written = time.Now()
				mu.Unlock()
			}
		},
	}
	return httptrace.WithClientTrace(ctx, trace), func() {
		mu.Lock()
		defer mu.Unlock()
		if connected.IsZero() {
			return
		}
		end := time.Now()
		m.add("submit_connect_ms", connected.Sub(start).Milliseconds())
		if reused {
			m.add("submit_conn_reused", 1)
		}
		if !written.Before(connected) {
			m.add("submit_write_ms", written.Sub(connected).Milliseconds())
			m.add("submit_response_ms", end.Sub(written).Milliseconds())
		}
	}
}

func imageStage(ctx context.Context, name string) func() {
	m := imageTimingFrom(ctx)
	if m == nil {
		return func() {}
	}
	m.mu.Lock()
	start := time.Now()
	if m.active == 0 {
		m.busySince = start
	}
	m.active++
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		end := time.Now()
		elapsed := end.Sub(start).Milliseconds()
		m.values[name] += elapsed
		m.workMS += elapsed
		m.active--
		if m.active == 0 {
			m.covered += end.Sub(m.busySince)
		}
	}
}

// Measure the union of stage intervals. Summing stage times alone overcounts
// concurrent slots and preparation work that runs in parallel.
func (m *imageTimings) write(detail map[string]any) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	total := now.Sub(m.started).Milliseconds()
	if len(m.values) == 0 {
		return total
	}
	values := make(map[string]int64, len(m.values)+2)
	for k, v := range m.values {
		values[k] = v
	}
	// Preserve the historical total for log consumers without counting it twice.
	if _, ok := values["account_queue_ms"]; ok || values["proxy_queue_ms"] != 0 {
		values["queue_ms"] = values["account_queue_ms"] + values["proxy_queue_ms"]
	}
	covered := m.covered
	if m.active > 0 {
		covered += now.Sub(m.busySince)
	}
	// Stage values are rounded down independently to whole milliseconds.
	measured := min(covered.Milliseconds(), m.workMS)
	values["overlap_ms"] = m.workMS - measured
	values["other_ms"] = total - measured
	detail["image_timing"] = values
	return total
}
