package router

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/samgw/linguine/internal/audit"
	"github.com/samgw/linguine/internal/testutil"
)

// usageStreamStub streams a delta chunk (echoing the model the engine
// "served"), the usage-only chunk and [DONE], capturing the dispatched
// request body so tests can assert what the router sent upstream.
func usageStreamStub(t *testing.T, captured *string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*captured = string(b)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		io.WriteString(w, "data: {\"model\":\"served-model\",\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":34}}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// waitForAudit polls the async audit writer until the dispatched request's
// entry has flushed, then returns the newest dispatched entries. The wait is
// on the row's distinguishing mark — dispatched rows carry their node id —
// and not the row count: waitForWorker's registration retries write 503
// error rows (no node, no usage) ahead of the success, so counting rows can
// return an error row and fail the content assertions on a slow runner
// where the two batches flush apart.
func waitForAudit(t *testing.T, h *testHarness, want int) []audit.Entry {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		entries, err := h.server.AuditRepo().Recent(context.Background(), want+10, "")
		if err != nil {
			t.Fatalf("audit recent: %v", err)
		}
		dispatched := make([]audit.Entry, 0, want)
		for _, e := range entries {
			if e.NodeID != "" {
				dispatched = append(dispatched, e)
			}
		}
		if len(dispatched) >= want {
			return dispatched
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("audit never flushed %d dispatched entries", want)
	return nil
}

// TestStreamUsageCapturedAndWithheld proves the injected include_usage
// request reaches the engine, its usage chunk is harvested into the audit,
// and the client never sees the usage event it did not ask for.
func TestStreamUsageCapturedAndWithheld(t *testing.T) {
	h := setup(t, 0)
	var captured string
	stub := usageStreamStub(t, &captured)
	h.startDaemon(t, stub.URL)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()

	url := "http://" + ln.Addr().String() + "/v1/chat/completions"
	// Untargeted dispatch — the stub serves no /v1/models catalog, so a
	// named model would never be claimed and dispatch would 503.
	resp := waitForWorker(t, h, url, `{"stream":true}`)
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	s := string(body)
	if !strings.Contains(s, "hello") || !strings.Contains(s, "[DONE]") {
		t.Errorf("client stream should carry the delta and [DONE]:\n got %q", s)
	}
	if strings.Contains(s, "prompt_tokens") {
		t.Errorf("client stream must not see the injected usage chunk:\n got %q", s)
	}
	if !strings.Contains(captured, "include_usage") {
		t.Errorf("engine request should ask for usage:\n got %q", captured)
	}

	entries := waitForAudit(t, h, 1)
	e := entries[0]
	if e.PromptTokens != 12 || e.CompletionTokens != 34 {
		t.Errorf("audit tokens: got %d/%d want 12/34", e.PromptTokens, e.CompletionTokens)
	}
	if e.ModelServed != "served-model" {
		t.Errorf("audit model: got %q want the engine echo served-model", e.ModelServed)
	}
	if !e.WasStreamed {
		t.Error("audit should record the request as streamed")
	}
}

// TestStreamUsageClientOptInPassesThrough proves a client that asked for
// usage itself keeps the usage chunk in its stream, with the counts still
// audited and no double injection.
func TestStreamUsageClientOptInPassesThrough(t *testing.T) {
	h := setup(t, 0)
	var captured string
	stub := usageStreamStub(t, &captured)
	h.startDaemon(t, stub.URL)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()

	url := "http://" + ln.Addr().String() + "/v1/chat/completions"
	optIn := `{"stream":true,"stream_options":{"include_usage":true}}`
	resp := waitForWorker(t, h, url, optIn)
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if !strings.Contains(string(body), "prompt_tokens") {
		t.Errorf("client-opted usage chunk must pass through:\n got %q", body)
	}
	if !strings.Contains(captured, "include_usage") {
		t.Errorf("engine request should carry the client's include_usage:\n got %q", captured)
	}

	entries := waitForAudit(t, h, 1)
	e := entries[0]
	if e.PromptTokens != 12 || e.CompletionTokens != 34 {
		t.Errorf("audit tokens: got %d/%d want 12/34", e.PromptTokens, e.CompletionTokens)
	}
	if e.ModelServed != "served-model" {
		t.Errorf("audit model: got %q want the engine echo served-model", e.ModelServed)
	}
}

// TestBufferedUsageCaptured proves a buffered completion's usage object
// lands in the audit entry with the client body untouched.
func TestBufferedUsageCaptured(t *testing.T) {
	h := setup(t, 0)
	upstream := `{"id":"chat-1","model":"served-model","choices":[{"message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":3,"completion_tokens":9}}`
	stub := testutil.NewNonStreamingEngineStub(t, upstream)
	h.startDaemon(t, stub.URL)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()

	url := "http://" + ln.Addr().String() + "/v1/chat/completions"
	resp := waitForWorker(t, h, url, `{"stream":false}`)
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if string(got) != upstream {
		t.Errorf("buffered body must be untouched:\n got %q want %q", got, upstream)
	}

	entries := waitForAudit(t, h, 1)
	e := entries[0]
	if e.PromptTokens != 3 || e.CompletionTokens != 9 {
		t.Errorf("audit tokens: got %d/%d want 3/9", e.PromptTokens, e.CompletionTokens)
	}
	if e.ModelServed != "served-model" {
		t.Errorf("audit model: got %q want the engine echo served-model", e.ModelServed)
	}
	if e.WasStreamed {
		t.Error("audit should record the request as non-streamed")
	}
}

// TestTargetedAuditUsesDispatchTarget proves model stats attribute the
// dispatch target when the engine echoes nothing back: a request for a
// specifically claimed model must be audited under that model even though
// the node's advertised active model is a different catalog entry (the
// first-claim fallback a multi-model worker reports in its heartbeat).
func TestTargetedAuditUsesDispatchTarget(t *testing.T) {
	h := setup(t, 0)
	// The catalog lists aardvark first, so the worker's heartbeat advertises
	// aardvark as its active model; dispatch targets whisper-large-v3.
	h.startCatalogDaemon(t, "node-whisper", []string{"aardvark-model", "whisper-large-v3"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()

	url := "http://" + ln.Addr().String() + "/v1/chat/completions"
	resp := waitForWorker(t, h, url, `{"model":"whisper-large-v3","stream":true}`)
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if !strings.Contains(string(body), "node-whisper") {
		t.Errorf("stream should carry the serving node marker:\n got %q", body)
	}

	entries := waitForAudit(t, h, 1)
	e := entries[0]
	if e.ModelServed != "whisper-large-v3" {
		t.Errorf("audit model: got %q want the dispatch target whisper-large-v3", e.ModelServed)
	}
	if e.ModelRequested != "whisper-large-v3" {
		t.Errorf("audit requested model: got %q want whisper-large-v3", e.ModelRequested)
	}
}
