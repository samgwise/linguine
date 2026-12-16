package router

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestE2EWorkerGoodbyeFailsStreamsCleanly proves the §7 failure path: a
// worker dying mid-stream (graceful shutdown) sends its node_lost goodbye;
// the router drops it from the fleet immediately and fails the in-flight
// stream with a node_lost error event plus data: [DONE] — no client hangs
// on the watchdog, and the dead node cannot win another dispatch.
func TestE2EWorkerGoodbyeFailsStreamsCleanly(t *testing.T) {
	h := setup(t, 0)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) }) // in case the test fails before the goodbye
	stub := affinityStub(t, "node-gone", release)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = h.server.Shutdown() })
	url := "http://" + ln.Addr().String() + "/v1/chat/completions"

	daemon := h.startServesDaemon(t, "node-gone", stub.URL, []string{"llama-3.1-8b"})
	waitForNodes(t, h, "node-gone")

	// The stub blocks from its second request on: warm it with a throwaway
	// completion so the next stream is the one that hangs mid-flight.
	warm := waitForWorker(t, h, url, `{"model":"llama-3.1-8b","stream":true}`)
	_, _ = io.ReadAll(warm.Body)
	warm.Body.Close()

	// Fire a streaming request and wait for its first chunk (headers).
	req, err := http.NewRequest("POST", url, strings.NewReader(`{"model":"llama-3.1-8b","stream":true}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+h.key)
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}

	// The worker dies mid-stream: goodbye frame, node dropped, stream failed.
	bodyDone := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(resp.Body)
		bodyDone <- string(b)
	}()
	_ = daemon.Close()

	select {
	case body := <-bodyDone:
		if !strings.Contains(body, `"code":"node_lost"`) {
			t.Errorf("stream should carry the node_lost error code, got %q", body)
		}
		if !strings.Contains(body, "data: [DONE]") {
			t.Errorf("stream should terminate with data: [DONE], got %q", body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the in-flight stream never terminated after the goodbye")
	}

	// The dead node is gone from the fleet immediately — the next request
	// for the model fails selection instead of routing to a ghost.
	if n := len(h.server.NodesSnapshot()); n != 0 {
		t.Errorf("nodes after goodbye: got %d, want 0", n)
	}
	req2, err := http.NewRequest("POST", url, strings.NewReader(`{"model":"llama-3.1-8b","stream":true}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req2.Header.Set("Authorization", "Bearer "+h.key)
	resp2, err := (&http.Client{Timeout: 5 * time.Second}).Do(req2)
	if err != nil {
		t.Fatalf("request after goodbye: %v", err)
	}
	defer resp2.Body.Close()
	b2, _ := io.ReadAll(resp2.Body)
	if resp2.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(b2), "no worker serving model") {
		t.Errorf("request after goodbye: got %d %q, want 503 no-worker", resp2.StatusCode, b2)
	}
}

// TestMetricsRenderScrape proves the balancer's Prometheus exposition: after
// real traffic the scrape carries the counters, the TTFT histogram and the
// per-node gauges.
func TestMetricsRenderScrape(t *testing.T) {
	h := setup(t, 0)
	h.startCatalogDaemon(t, "node-metrics", []string{"llama-3.1-8b"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = h.server.Shutdown() })
	url := "http://" + ln.Addr().String() + "/v1/chat/completions"

	waitForNodes(t, h, "node-metrics")
	resp := waitForWorker(t, h, url, `{"model":"llama-3.1-8b","stream":true}`)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	text := h.server.MetricsText()
	for _, want := range []string{
		"linguine_requests_total",
		`linguine_requests_total{model="llama-3.1-8b"} 1`,
		"linguine_tokens_generated_total",
		"linguine_ttft_seconds_bucket",
		"linguine_ttft_seconds_count 1",
		`linguine_node_active_requests{node="node-metrics"} 0`,
		`linguine_node_queued_tokens{node="node-metrics"}`,
		`linguine_node_measured_tps{node="node-metrics"}`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("metrics scrape missing %q:\n%s", want, text)
		}
	}
}
