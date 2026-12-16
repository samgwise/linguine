package router

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// sessionCount reports the number of live proxy sessions, so the watchdog
// tests can assert a timed-out request released its session.
func sessionCount(s *Server) int {
	n := 0
	s.sessions.Range(func(_, _ any) bool { n++; return true })
	return n
}

// hangingEngineStub answers POSTs by blocking until its request context is
// done — the worker-side shape of a stalled upstream engine. The body is
// consumed first: net/http only arms the server's client-disconnect
// background read once the body is at EOF, so a handler that blocks on the
// context without reading it would never notice the client going away.
func hangingEngineStub(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	return srv
}

// oneChunkThenHangStub writes a single SSE chunk, flushes, then blocks until
// its request context is done — a worker that dies mid-stream after the
// first token.
func oneChunkThenHangStub(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestBufferedIdleTimeoutFailsCleanly checks that a request whose worker goes
// silent gets a 504 instead of hanging the client and the handler forever.
func TestBufferedIdleTimeoutFailsCleanly(t *testing.T) {
	stub := hangingEngineStub(t)
	h := setupWithOptions(t, 0, func(d *Deps) { d.StreamIdleTimeout = 300 * time.Millisecond })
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
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("status: got %d, want %d", resp.StatusCode, http.StatusGatewayTimeout)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "upstream idle timeout") {
		t.Errorf("body should carry the idle-timeout error, got %q", string(body))
	}
	// The session must be gone, so late frames are dropped rather than
	// buffered into a leaked channel.
	if n := sessionCount(h.server); n != 0 {
		t.Errorf("sessions after timeout: got %d, want 0", n)
	}
}

// TestStreamingIdleTimeoutEmitsErrorEvent checks that a stream whose worker
// goes silent mid-response receives an SSE error event rather than hanging.
func TestStreamingIdleTimeoutEmitsErrorEvent(t *testing.T) {
	stub := oneChunkThenHangStub(t)
	h := setupWithOptions(t, 0, func(d *Deps) { d.StreamIdleTimeout = 300 * time.Millisecond })
	h.startDaemon(t, stub.URL)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()

	url := "http://" + ln.Addr().String() + "/v1/chat/completions"
	resp := waitForWorker(t, h, url, `{"stream":true}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d, want %d", resp.StatusCode, http.StatusOK)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if !strings.Contains(string(got), "upstream idle timeout") {
		t.Errorf("stream should carry the idle-timeout error event, got %q", string(got))
	}
	// §7's clean termination: the error event carries the node_lost code
	// and the stream ends with data: [DONE].
	if !strings.Contains(string(got), `"code":"node_lost"`) {
		t.Errorf("stream should carry the node_lost code, got %q", string(got))
	}
	if !strings.Contains(string(got), "data: [DONE]") {
		t.Errorf("stream should terminate with data: [DONE], got %q", string(got))
	}
	if n := sessionCount(h.server); n != 0 {
		t.Errorf("sessions after timeout: got %d, want 0", n)
	}
}

// TestBodyLimitRejectsOversizedRequests checks the configured ingress body
// cap: an oversized request is refused with 413 before any dispatch.
func TestBodyLimitRejectsOversizedRequests(t *testing.T) {
	h := setupWithOptions(t, 0, func(d *Deps) { d.BodyLimit = 64 })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()

	url := "http://" + ln.Addr().String() + "/v1/chat/completions"
	big := `{"model":"` + strings.Repeat("x", 200) + `"}`
	req, err := http.NewRequest("POST", url, strings.NewReader(big))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+h.key)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("status: got %d, want %d", resp.StatusCode, http.StatusRequestEntityTooLarge)
	}
}
