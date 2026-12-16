package router

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samgw/linguine/internal/capability"
)

// blockingCatalogStub serves the given models on /v1/models and streams chat
// requests; after the first, requests block until release (or the client
// goes away) — an in-flight generation weighting one candidate's node.
func blockingCatalogStub(t *testing.T, marker string, models []string, release <-chan struct{}) *httptest.Server {
	t.Helper()
	var seen atomic.Int64
	catalogJSON := `{"data":[`
	for i, m := range models {
		if i > 0 {
			catalogJSON += ","
		}
		catalogJSON += `{"id":"` + m + `"}`
	}
	catalogJSON += `]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(catalogJSON))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: {\"marker\":\""+marker+"\"}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		if seen.Add(1) > 1 {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// requirementsBody builds a requirements-driven chat request.
func requirementsBody(profile string) string {
	return `{"stream":true,"messages":[{"role":"user","content":"hello"}],"requirements":{"profile":"` + profile + `"}}`
}

// hangOneExactModel sends a blocking exact-model request in the background
// (it blocks on the node's stub after the first request) and waits until the
// node reports queued tokens. Returns the drain channel: tests must wait on
// it after releasing, so cleanup never races a half-drained stream.
func hangOneExactModel(t *testing.T, h *testHarness, url, model string) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, err := http.NewRequest("POST", url, strings.NewReader(`{"model":"`+model+`","stream":true}`))
		if err != nil {
			return
		}
		req.Header.Set("Authorization", "Bearer "+h.key)
		resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
		if err != nil {
			return
		}
		resp.Body.Close()
	}()
	// Which node received it? The one claiming the model with fewer queued
	// tokens — poll all nodes until any reports queued work.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, n := range h.server.NodesSnapshot() {
			if n.QueuedTokens > 0 {
				return done
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("no node ever reported queued tokens")
	return done
}

// TestE2ECapabilityUnionBalancing proves requirements routing: the request
// lands on whichever hot node satisfies the capability — the cheapest across
// the union of candidates — rather than being tied to one named model.
func TestE2ECapabilityUnionBalancing(t *testing.T) {
	h := setup(t, 0)
	release := make(chan struct{})
	stubCoder := blockingCatalogStub(t, "node-coder", []string{"deepseek-coder-6.7b"}, release)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	url := "http://" + ln.Addr().String() + "/v1/chat/completions"

	// The profile's candidate order prefers the coder model. The coder node
	// registers first (wins the idle tie-break) on the blocking stub via a
	// serves claim; the chat node registers second with a fast stub.
	if err := h.server.capabilities.Create(context.Background(), capability.Profile{
		Name:       "any-chat",
		Candidates: []string{"deepseek-coder-6.7b", "llama-3.1-8b"},
	}); err != nil {
		t.Fatalf("create profile: %v", err)
	}
	h.startServesDaemon(t, "node-coder", stubCoder.URL, []string{"deepseek-coder-6.7b"})
	waitForNodes(t, h, "node-coder")
	h.startCatalogDaemon(t, "node-chat", []string{"llama-3.1-8b"})
	waitForNodes(t, h, "node-coder", "node-chat")
	// Shutdown runs before the daemon cleanups (LIFO), so the server tears
	// down while the workers are still connected.
	t.Cleanup(func() { _ = h.server.Shutdown() })

	// Request 1: both nodes idle → both candidates score 0 → the candidate
	// order breaks the tie → the coder node serves.
	body1, status := postTurn(t, h, url, requirementsBody("any-chat"))
	if status != http.StatusOK || !strings.Contains(body1, "node-coder") {
		t.Fatalf("requirements request: got %d %q, want 200 from node-coder (candidate order)", status, body1)
	}

	// Weight the coder node with an exact-model request that blocks.
	done := hangOneExactModel(t, h, url, "deepseek-coder-6.7b")

	// Request 2: the union balancing at work — the coder node's queue wait
	// (~29 s) loses to the idle chat node (0), so the requirements request
	// lands on the OTHER candidate's node instead of queueing or failing.
	body2, status := postTurn(t, h, url, requirementsBody("any-chat"))
	if status != http.StatusOK || !strings.Contains(body2, "node-chat") {
		t.Errorf("requirements request: got %d %q, want 200 from node-chat (union balancing)", status, body2)
	}
	close(release)
	<-done
}

func TestE2ECapabilityUnknownProfile(t *testing.T) {
	h := setup(t, 0)
	h.startCatalogDaemon(t, "node-llama", []string{"llama-3.1-8b"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = h.server.Shutdown() })
	url := "http://" + ln.Addr().String() + "/v1/chat/completions"

	// The fleet is up; the requirements name a profile that does not exist.
	waitForNodes(t, h, "node-llama")
	req, err := http.NewRequest("POST", url, strings.NewReader(requirementsBody("ghost")))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+h.key)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(body), "no capability profile") {
		t.Errorf("unknown profile: got %d %q, want 503 with a specific message", resp.StatusCode, body)
	}
}
