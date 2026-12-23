package app

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bogdanfinn/fhttp/httptrace"
)

type imageTimingKey struct{}

// Durations are cumulative work per stage. Preparation and concurrent outputs can overlap.
type imageTimings struct {
	started          time.Time
	mu               sync.Mutex
	values           map[string]int64
	workMS           int64 // completed top-level stages only, excluding all breakdowns
	active           int
	busySince        time.Time
	covered          time.Duration
	noOutputAccounts []string
	proxyNodes       []string
	failures         []imageAttemptFailure
	lastPollState    string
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

func (m *imageTimings) pollState(reason string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.values[reason]++
	m.lastPollState = reason
	m.mu.Unlock()
}

// TTLs are gauges. Report the shortest observed lifetime across a batch.
func (m *imageTimings) minDuration(name string, d time.Duration) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if previous, ok := m.values[name]; !ok || d.Milliseconds() < previous {
		m.values[name] = d.Milliseconds()
	}
}

// Record only local IDs in the management log, including failed attempts
// recovered by another identity and parallel outputs of the same request.
func (m *imageTimings) recordNoOutput(accountID int64) {
	if m == nil || accountID <= 0 {
		return
	}
	m.mu.Lock()
	m.noOutputAccounts = append(m.noOutputAccounts, strconv.FormatInt(accountID, 10))
	m.mu.Unlock()
}

func (m *imageTimings) recordProxyNode(node string) {
	if m == nil || strings.TrimSpace(node) == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.proxyNodes {
		if existing == node {
			return
		}
	}
	m.proxyNodes = append(m.proxyNodes, node)
}

// Stream milestones are offsets from the response headers, not additional
// stages. Keep the longest silent interval across all turns of the request.
type imageSSEClock struct {
	start, last, tool, candidate time.Time
	longest, gapStart            time.Duration
	multiple                     bool
	events                       int64
	metrics                      *imageTimings
}

// The scanner ignores SSE comments and partial frames. Measure blocked body
// reads separately; a long gap between events need not be a stalled read.
// Only the scanner writes longest. Read it after scanImageSSE joins it.
type imageSSEBody struct {
	io.ReadCloser
	longest time.Duration
}

func (b *imageSSEBody) Read(buf []byte) (int, error) {
	start := time.Now()
	n, err := b.ReadCloser.Read(buf)
	b.longest = max(b.longest, time.Since(start))
	return n, err
}

func (c *imageSSEClock) advance(now time.Time) {
	if gap := now.Sub(c.last); gap > c.longest {
		c.longest, c.gapStart = gap, c.last.Sub(c.start)
	}
	c.last = now
}

// The caller has already excluded inputs and deduplicated each URI scheme.
func (c *imageSSEClock) observe(toolSeen bool, files, attachments []string) {
	if c.metrics == nil {
		return
	}
	now := time.Now()
	if c.events == 0 {
		c.metrics.add("sse_first_event_ms", now.Sub(c.start).Milliseconds())
	}
	c.events++
	c.advance(now)
	if toolSeen && c.tool.IsZero() {
		c.tool = now
		c.metrics.add("sse_first_tool_ms", now.Sub(c.start).Milliseconds())
	}
	if c.candidate.IsZero() && len(files)+len(attachments) > 0 {
		c.candidate = now
		c.metrics.add("sse_first_image_ms", now.Sub(c.start).Milliseconds())
	}
	// Two URI schemes can represent the same candidate.
	if !c.multiple && (len(files) > 1 || len(attachments) > 1 ||
		len(files) == 1 && len(attachments) == 1 && files[0] != attachments[0]) {
		c.multiple = true
		c.metrics.add("sse_second_image_delta_ms", now.Sub(c.candidate).Milliseconds())
	}
}

func (c *imageSSEClock) finish(longestRead time.Duration) {
	if c.metrics == nil {
		return
	}
	end := time.Now()
	if !c.candidate.IsZero() {
		c.metrics.add("sse_after_image_ms", end.Sub(c.candidate).Milliseconds())
	}
	c.advance(end)
	c.metrics.mu.Lock()
	values := c.metrics.values
	if gap, ok := values["sse_max_gap_ms"]; !ok || c.longest.Milliseconds() > gap {
		values["sse_max_gap_ms"] = c.longest.Milliseconds()
		values["sse_max_gap_start_ms"] = c.gapStart.Milliseconds()
	}
	values["sse_max_read_ms"] = max(values["sse_max_read_ms"], longestRead.Milliseconds())
	values["sse_events"] += c.events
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
	if len(m.noOutputAccounts) > 0 {
		detail["image_no_output_account_ids"] = strings.Join(m.noOutputAccounts, ", ")
	}
	if len(m.proxyNodes) > 0 {
		detail["image_proxy_nodes"] = slices.Clone(m.proxyNodes)
	}
	if len(m.failures) > 0 {
		detail["image_attempt_failures"] = slices.Clone(m.failures)
	}
	if m.lastPollState != "" {
		detail["image_poll_last_state"] = m.lastPollState
	}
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
