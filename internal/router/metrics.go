package router

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// Prometheus text-format metrics, hand-rolled per the zero-dependency
// principle: a handful of labelled counters and one histogram — the
// tuning-evidence loop for the scheduler's constants (LB1–LB3) — plus
// per-node gauges rendered live from the registry at scrape time. Exposed
// on the admin listener (/metrics, localhost-only by design); no Prometheus
// client library is imported.

// metricCounter is a labelled counter: one series per label value. The
// single label keeps rendering and cardinality trivial (model names; node
// gauges are rendered live instead).
type metricCounter struct {
	mu     sync.Mutex
	series map[string]*atomic.Int64
}

func newMetricCounter() *metricCounter {
	return &metricCounter{series: make(map[string]*atomic.Int64)}
}

func (m *metricCounter) add(label string, n int64) {
	if n == 0 {
		return
	}
	m.mu.Lock()
	c, ok := m.series[label]
	if !ok {
		c = &atomic.Int64{}
		m.series[label] = c
	}
	m.mu.Unlock()
	c.Add(n)
}

// render emits the series in label order. An empty label renders as a
// bare metric (no braces).
func (m *metricCounter) render(name, help, label string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var b strings.Builder
	if help != "" {
		fmt.Fprintf(&b, "# HELP %s %s\n", name, help)
	}
	fmt.Fprintf(&b, "# TYPE %s counter\n", name)
	keys := make([]string, 0, len(m.series))
	for k := range m.series {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := m.series[k].Load()
		if label == "" {
			fmt.Fprintf(&b, "%s %d\n", name, v)
		} else {
			fmt.Fprintf(&b, "%s{%s=%q} %d\n", name, label, k, v)
		}
	}
	return b.String()
}

// ttftBuckets are the histogram's upper bounds in seconds — spread wide
// enough to separate a healthy local fleet (sub-second first tokens) from
// queue-behind-a-swap events.
var ttftBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}

// histogram is a fixed-bucket histogram for one unlabelled observation
// stream (the time-to-first-token, the queue-wait proxy §8 names). Safe for
// concurrent use.
type histogram struct {
	mu     sync.Mutex
	counts []int64 // per-bucket observation counts
	sum    float64
	total  int64
}

func newHistogram() *histogram {
	return &histogram{counts: make([]int64, len(ttftBuckets))}
}

func (h *histogram) observe(seconds float64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sum += seconds
	h.total++
	for i, ub := range ttftBuckets {
		if seconds <= ub {
			h.counts[i]++
		}
	}
}

// render emits the cumulative buckets (le includes the bound), _sum and
// _count in Prometheus text format.
func (h *histogram) render(name, help string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "# HELP %s %s\n", name, help)
	fmt.Fprintf(&b, "# TYPE %s histogram\n", name)
	running := int64(0)
	for i, ub := range ttftBuckets {
		running += h.counts[i]
		fmt.Fprintf(&b, "%s_bucket{le=%q} %d\n", name, formatBound(ub), running)
	}
	fmt.Fprintf(&b, "%s_bucket{le=\"+Inf\"} %d\n", name, h.total)
	fmt.Fprintf(&b, "%s_sum %f\n", name, h.sum)
	fmt.Fprintf(&b, "%s_count %d\n", name, h.total)
	return b.String()
}

func formatBound(ub float64) string {
	return fmt.Sprintf("%g", ub)
}

// balancerMetrics is the router's scrape state. Every completion funnels
// through recordAudit, which is the single instrumentation point. Construct
// with newBalancerMetrics (the counters' maps must not be nil).
type balancerMetrics struct {
	requests metricCounter // {model} — every completed request
	failures metricCounter // {model} — 4xx/5xx completions
	tokens   metricCounter // {model} — completion tokens generated
	swaps    metricCounter // {model} — dispatches that swapped the model
	ttft     histogram     // seconds to first token (queue-wait proxy)
}

func newBalancerMetrics() balancerMetrics {
	return balancerMetrics{
		requests: *newMetricCounter(),
		failures: *newMetricCounter(),
		tokens:   *newMetricCounter(),
		swaps:    *newMetricCounter(),
		ttft:     *newHistogram(),
	}
}

// MetricsText renders the Prometheus exposition: the counters and histogram
// above, plus per-node gauges read live from the registry — the balancer
// internals (active, queued, measured throughput) the tuning loop watches.
func (s *Server) MetricsText() string {
	var b strings.Builder
	b.WriteString(s.metrics.requests.render("linguine_requests_total", "Completed /v1 requests.", "model"))
	b.WriteString(s.metrics.failures.render("linguine_failed_generations_total", "Requests failed with 4xx/5xx.", "model"))
	b.WriteString(s.metrics.tokens.render("linguine_tokens_generated_total", "Completion tokens generated.", "model"))
	b.WriteString(s.metrics.swaps.render("linguine_model_swaps_total", "Dispatches that swapped (activated) the model on the chosen node.", "model"))
	b.WriteString(s.metrics.ttft.render("linguine_ttft_seconds", "Time to first token - the scheduler's queue-wait proxy."))

	nodes := s.nodes.snapshot()
	gauges := []struct {
		name, help string
		value      func(nodeEntry) string
	}{
		{"linguine_node_active_requests", "In-flight dispatches per node.", func(e nodeEntry) string { return fmt.Sprint(e.activeRequests) }},
		{"linguine_node_queued_tokens", "Outstanding generation work per node (worker report).", func(e nodeEntry) string { return fmt.Sprint(e.queuedTokens) }},
		{"linguine_node_measured_tps", "Measured generation rate per node (audit-derived EMA).", func(e nodeEntry) string { return fmt.Sprintf("%f", s.nodes.stats.meanTPS(e.id)) }},
	}
	for _, g := range gauges {
		fmt.Fprintf(&b, "# HELP %s %s\n", g.name, g.help)
		fmt.Fprintf(&b, "# TYPE %s gauge\n", g.name)
		for _, e := range nodes {
			fmt.Fprintf(&b, "%s{node=%q} %s\n", g.name, e.id, g.value(e))
		}
	}
	return b.String()
}
