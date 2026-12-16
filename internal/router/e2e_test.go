package router

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/samgw/linguine/internal/catalog"
	"github.com/samgw/linguine/internal/engine"
	"github.com/samgw/linguine/internal/testutil"
	"github.com/samgw/linguine/internal/worker"
)

// markerStreamStub returns an httptest server that emits one SSE event
// carrying the worker's marker, then data: [DONE].
func markerStreamStub(t *testing.T, marker string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		io.WriteString(w, "data: {\"marker\":\""+marker+"\"}\n\n")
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

// startMarkerDaemon enrolls a worker named nodeID, points it at the stub URL,
// and runs it with a fast heartbeat so staleness can be exercised quickly.
func (h *testHarness) startMarkerDaemon(t *testing.T, nodeID, engineURL string) *worker.Daemon {
	t.Helper()
	_, token, err := h.enrollments.Create(context.Background(), nodeID, 0)
	if err != nil {
		t.Fatalf("create enrollment: %v", err)
	}
	d, err := worker.NewDaemon(h.nngAddr, nodeID, token, newTestEngineRegistry(t, engineURL),
		worker.WithHeartbeatInterval(100*time.Millisecond))
	if err != nil {
		t.Fatalf("new daemon: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = d.Run(ctx) }()
	t.Cleanup(func() { cancel(); _ = d.Close() })
	return d
}

// catalogStreamStub serves a /v1/models catalog advertising the given models
// and streams the marker on any other path, so one stub backs both the
// daemon's catalog probe and its dispatched jobs.
func catalogStreamStub(t *testing.T, marker string, models []string) *httptest.Server {
	t.Helper()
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
		if r.URL.Path == "/v1/audio/transcriptions" {
			// Transcriptions answer as buffered JSON, not SSE.
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"text":"`+marker+`"}`)
			return
		}
		if r.URL.Path == "/v1/embeddings" {
			// Embeddings answer as buffered JSON, not SSE.
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"embedding":[0.1,0.2],"index":0}],"model":"`+marker+`"}`)
			return
		}
		if r.URL.Path == "/v1/systemone" {
			// Decision models answer as buffered JSON, not SSE.
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"model":"`+marker+`","answers":{"verdict":{"type":"noul","noul":0.99}}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: {\"marker\":\""+marker+"\"}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// startCatalogDaemon enrolls a worker whose engine advertises the given
// models on /v1/models and streams its node name as the completion marker.
func (h *testHarness) startCatalogDaemon(t *testing.T, nodeID string, models []string) {
	t.Helper()
	stub := catalogStreamStub(t, nodeID, models)
	probe := catalog.NewProbe(stub.URL)
	// Prime the probe synchronously so the worker's first heartbeat already
	// carries the catalog (avoids a registration race in the assertions).
	ctx, cancel := context.WithCancel(context.Background())
	if err := probe.Refresh(ctx); err != nil {
		cancel()
		t.Fatalf("prime probe: %v", err)
	}
	_, token, err := h.enrollments.Create(context.Background(), nodeID, 0)
	if err != nil {
		cancel()
		t.Fatalf("create enrollment: %v", err)
	}
	d, err := worker.NewDaemon(h.nngAddr, nodeID, token,
		worker.NewEngineRegistry(worker.RegisteredEngine{
			Name:   nodeID,
			Engine: engine.NewProxyEngine(stub.URL + "/v1/chat/completions"),
			Probe:  probe,
		}),
		worker.WithHeartbeatInterval(100*time.Millisecond))
	if err != nil {
		cancel()
		t.Fatalf("new daemon: %v", err)
	}
	go func() { _ = d.Run(ctx) }()
	t.Cleanup(func() { cancel(); _ = d.Close() })
}

// TestE2EModelRouting proves model-aware dispatch: each model lands on the
// node whose catalog claims it, and an unclaimed model gets a specific 503
// rather than being dispatched to an arbitrary worker.
func TestE2EModelRouting(t *testing.T) {
	h := setup(t, 0)
	h.startCatalogDaemon(t, "node-llama", []string{"llama-3.1-8b"})
	h.startCatalogDaemon(t, "node-whisper", []string{"whisper-large-v3"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()
	url := "http://" + ln.Addr().String() + "/v1/chat/completions"

	// A whisper-model request must be served by the whisper node.
	resp := waitForWorker(t, h, url, `{"model":"whisper-large-v3","stream":true}`)
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "node-whisper") {
		t.Errorf("whisper request: got %d %q, want 200 served by node-whisper", resp.StatusCode, body)
	}

	// And the llama-model request must stay on the llama node.
	resp2 := waitForWorker(t, h, url, `{"model":"llama-3.1-8b","stream":true}`)
	body2, err := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp2.StatusCode != http.StatusOK || !strings.Contains(string(body2), "node-llama") {
		t.Errorf("llama request: got %d %q, want 200 served by node-llama", resp2.StatusCode, body2)
	}

	// An unclaimed model gets a specific 503 once the fleet is registered
	// (waitForWorker's retries would mask it, so request directly).
	req := func() *http.Request {
		t.Helper()
		r, err := http.NewRequest("POST", url, strings.NewReader(`{"model":"gpt-4o","stream":true}`))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		r.Header.Set("Authorization", "Bearer "+h.key)
		return r
	}
	unknown, err := (&http.Client{Timeout: 5 * time.Second}).Do(req())
	if err != nil {
		t.Fatalf("unknown model request: %v", err)
	}
	unknownBody, err := io.ReadAll(unknown.Body)
	unknown.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if unknown.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(unknownBody), "no worker serving model") {
		t.Errorf("unknown model: got %d %q, want 503 with a no-worker-serving message", unknown.StatusCode, unknownBody)
	}
}

// TestE2ETranscriptionRouting proves the audio ingress reaches the node
// claiming the transcribed model, with a buffered JSON reply.
func TestE2ETranscriptionRouting(t *testing.T) {
	h := setup(t, 0)
	h.startCatalogDaemon(t, "node-llama", []string{"llama-3.1-8b"})
	h.startCatalogDaemon(t, "node-whisper", []string{"whisper-large-v3"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()
	base := "http://" + ln.Addr().String()

	// Wait until the fleet is registered via a chat request for the whisper
	// model, so the direct transcription request below isn't racy.
	waitResp := waitForWorker(t, h, base+"/v1/chat/completions", `{"model":"whisper-large-v3","stream":true}`)
	waitResp.Body.Close()

	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if err := w.WriteField("model", "whisper-large-v3"); err != nil {
		t.Fatalf("write field: %v", err)
	}
	fw, err := w.CreateFormFile("file", "audio.wav")
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := fw.Write(bytes.Repeat([]byte("audio"), 64)); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}

	req, err := http.NewRequest("POST", base+"/v1/audio/transcriptions", &buf)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+h.key)
	req.Header.Set("Content-Type", w.FormDataContentType())
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("transcription request: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "node-whisper") {
		t.Errorf("transcription: got %d %q, want 200 served by node-whisper", resp.StatusCode, body)
	}
}

// TestE2EEmbeddingsRouting proves the embeddings ingress routes by the JSON
// model field and replies as buffered JSON.
func TestE2EEmbeddingsRouting(t *testing.T) {
	h := setup(t, 0)
	h.startCatalogDaemon(t, "node-llama", []string{"llama-3.1-8b"})
	h.startCatalogDaemon(t, "node-whisper", []string{"whisper-large-v3"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()
	base := "http://" + ln.Addr().String()

	// Wait until the fleet is registered via a chat request.
	waitResp := waitForWorker(t, h, base+"/v1/chat/completions", `{"model":"llama-3.1-8b","stream":true}`)
	waitResp.Body.Close()

	post := func(body string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest("POST", base+"/v1/embeddings", strings.NewReader(body))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+h.key)
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			t.Fatalf("embeddings request: %v", err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		return resp, string(b)
	}

	resp, body := post(`{"model":"llama-3.1-8b","input":"hi"}`)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "node-llama") {
		t.Errorf("embeddings: got %d %q, want 200 served by node-llama", resp.StatusCode, body)
	}

	// An unclaimed model is refused by the shared handler with the specific
	// 503 message.
	resp2, body2 := post(`{"model":"gpt-4o","input":"hi"}`)
	if resp2.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body2, "no worker serving model") {
		t.Errorf("unclaimed embeddings model: got %d %q, want 503 with a no-worker-serving message", resp2.StatusCode, body2)
	}
}

// TestE2ESystemOneRouting proves the decision-model ingress routes by the
// JSON model field and replies as buffered JSON.
func TestE2ESystemOneRouting(t *testing.T) {
	h := setup(t, 0)
	h.startCatalogDaemon(t, "node-llama", []string{"llama-3.1-8b"})
	h.startCatalogDaemon(t, "node-tev1", []string{"tev1:latest"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()
	base := "http://" + ln.Addr().String()

	// Wait until the fleet is registered via a chat request.
	waitResp := waitForWorker(t, h, base+"/v1/chat/completions", `{"model":"tev1:latest","stream":true}`)
	waitResp.Body.Close()

	body := `{"model":"tev1:latest","state":"I was charged twice.","questions":{"verdict":{"type":"noul","instructions":"Is a refund being requested?"}}}`
	req, err := http.NewRequest("POST", base+"/v1/systemone", strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+h.key)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("systemone request: %v", err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(got), "node-tev1") {
		t.Errorf("systemone: got %d %q, want 200 served by node-tev1", resp.StatusCode, got)
	}
}

// waitForNodes polls until all named nodes have registered with the
// router. Heartbeats land in arbitrary order on a loaded machine, so a test
// asserting first-inserted selection must not let whichever node happened
// to register first serve its opening request.
func waitForNodes(t *testing.T, h *testHarness, ids ...string) {
	t.Helper()
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got := 0
		for _, n := range h.server.NodesSnapshot() {
			if want[n.ID] {
				got++
			}
		}
		if got == len(want) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("nodes never all registered: want %v", ids)
}

func postStream(t *testing.T, h *testHarness, url string) (string, int) {
	t.Helper()
	resp := waitForWorker(t, h, url, `{"stream":true}`)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(body), resp.StatusCode
}

// TestE2ERetarget exercises two workers and proves the router serves via the
// first-registered worker, then retargets to the second once the first goes
// stale — the multi-machine robustness path.
func TestE2ERetarget(t *testing.T) {
	const stale = 400 * time.Millisecond
	h := setup(t, stale)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()
	url := "http://" + ln.Addr().String() + "/v1/chat/completions"

	// Register node-a, and only once it is registered start node-b: the
	// request-1 assertion below (first-inserted wins the least-connections
	// tie) is only deterministic when the insertion order is, and heartbeat
	// processing races otherwise.
	stubA := markerStreamStub(t, "A")
	dA := h.startMarkerDaemon(t, "node-a", stubA.URL)
	waitForNodes(t, h, "node-a")
	stubB := markerStreamStub(t, "B")
	h.startMarkerDaemon(t, "node-b", stubB.URL)
	waitForNodes(t, h, "node-a", "node-b")

	body, status := postStream(t, h, url)
	if status != http.StatusOK {
		t.Fatalf("request 1 status: got %d, want %d", status, http.StatusOK)
	}
	if !strings.Contains(body, "\"marker\":\"A\"") {
		t.Errorf("request 1 should be served by worker A:\n got %q", body)
	}
	if !strings.Contains(body, "data: [DONE]") {
		t.Errorf("request 1 should end with data: [DONE]:\n got %q", body)
	}

	// Stop worker A and advance the registry's clock past the staleness
	// window so the router retargets to B. A's lastSeen freezes at its last
	// heartbeat; B's keep arriving (stamped with the clock's current value),
	// so only A goes stale — and any dispatch racing B's next heartbeat
	// sees a 503 that waitForWorker retries.
	dA.Close()
	h.clk.Advance(stale + 250*time.Millisecond)

	body, status = postStream(t, h, url)
	if status != http.StatusOK {
		t.Fatalf("request 2 status: got %d, want %d", status, http.StatusOK)
	}
	if !strings.Contains(body, "\"marker\":\"B\"") {
		t.Errorf("request 2 should be served by worker B after A went stale:\n got %q", body)
	}
}

// TestE2ENonStream proves a buffered (stream=false) completion round-trips
// through a real worker.
func TestE2ENonStream(t *testing.T) {
	h := setup(t, 0)
	upstream := `{"id":"chat-1","object":"chat.completion","choices":[{"message":{"role":"assistant","content":"hi"}}]}`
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
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d, want %d", resp.StatusCode, http.StatusOK)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if string(got) != upstream {
		t.Errorf("buffered body mismatch:\n got %q\nwant %q", got, upstream)
	}
}

// TestE2EErrorFrame proves a worker whose engine is unreachable yields a
// clean termination (an SSE error event for stream, 502 JSON for non-stream),
// not a hang.
func TestE2EErrorFrame(t *testing.T) {
	h := setup(t, 0)
	// A non-listening engine URL makes the worker fail to proxy.
	h.startDaemon(t, "http://127.0.0.1:1/v1/chat/completions")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()

	url := "http://" + ln.Addr().String() + "/v1/chat/completions"

	// Streaming: expect a clean SSE error event, not a hang.
	resp := waitForWorker(t, h, url, `{"stream":true}`)
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if !strings.Contains(string(got), "error") {
		t.Errorf("stream error should contain an error event:\n got %q", got)
	}

	// Non-streaming: expect 502 JSON, not a hang.
	resp2 := waitForWorker(t, h, url, `{"stream":false}`)
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadGateway {
		t.Errorf("non-stream error status: got %d, want %d", resp2.StatusCode, http.StatusBadGateway)
	}
}
