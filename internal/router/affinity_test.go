package router

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samgw/linguine/internal/config"
	"github.com/samgw/linguine/internal/engine"
	"github.com/samgw/linguine/internal/protocol"
	"github.com/samgw/linguine/internal/worker"
)

// TestSelectNodeForModelSessionHint proves the affinity arithmetic at the
// selection level: the replay-cost credit keeps a pinned node competitive
// past its raw score, and affinity breaks when its queue wait outgrows the
// credit.
func TestSelectNodeForModelSessionHint(t *testing.T) {
	r := newTestRegistry(t, time.Minute)
	now := r.clk.Now()
	// Both nodes are resident; node-a carries queued work (2 s of wait at
	// its measured 100 tok/s), node-b is idle — node-b wins without a hint.
	r.stats.observeTPS("node-a", "m", 100)
	r.upsert(&nodeEntry{
		id: "node-a", pipe: 1, queuedTokens: 200, lastSeen: now,
		catalog: []protocol.CatalogEntry{{Name: "m", Provider: "e"}},
	})
	r.upsert(&nodeEntry{
		id: "node-b", pipe: 2, queuedTokens: 0, lastSeen: now,
		catalog: []protocol.CatalogEntry{{Name: "m", Provider: "e"}},
	})
	got, ok := r.selectNodeForModel("m", nil)
	if !ok || got.node.id != "node-b" {
		t.Errorf("unpinned: got %v/%v want node-b (idle beats the queued node)", got, ok)
	}
	// Pinned with a 3 s replay credit: node-a's 2 s wait minus 3 s beats
	// node-b's 0 — the session stays put despite the queue.
	hint := &sessionHint{nodeID: "node-a", replayMs: 3000}
	got, ok = r.selectNodeForModel("m", hint)
	if !ok || got.node.id != "node-a" {
		t.Errorf("pinned: got %v/%v want node-a (replay credit keeps it ahead)", got, ok)
	}
	if got.needsSwap {
		t.Error("pinned resident node must not be a swap")
	}
	// But a queue wait past the credit breaks affinity: node-a at 50 s wait
	// minus 3 s of credit still loses to the idle node-b.
	r.upsert(&nodeEntry{
		id: "node-a", pipe: 1, queuedTokens: 5000, lastSeen: now,
		catalog: []protocol.CatalogEntry{{Name: "m", Provider: "e"}},
	})
	got, ok = r.selectNodeForModel("m", hint)
	if !ok || got.node.id != "node-b" {
		t.Errorf("broken: got %v/%v want node-b (50 s wait outgrows the 3 s credit)", got, ok)
	}
}

func TestRegistryReplayFor(t *testing.T) {
	r := newNodeRegistryWithClock(nil, time.Minute, nil, schedulingSettings{
		replayCost:  time.Second,
		replayCosts: map[string]time.Duration{"big-moe": 5 * time.Second},
	})
	if got := r.replayFor("small"); got != time.Second {
		t.Errorf("default replay: got %v want 1s", got)
	}
	if got := r.replayFor("big-moe"); got != 5*time.Second {
		t.Errorf("per-model replay: got %v want 5s", got)
	}
}

// affinityStub serves the model catalog on /v1/models and streams chat
// requests: the first finishes immediately, later ones block until release
// (or the client goes away) — an in-flight generation to weight one node
// while a session's later turns are scored.
func affinityStub(t *testing.T, marker string, release <-chan struct{}) *httptest.Server {
	t.Helper()
	var seen atomic.Int64
	catalogJSON := `{"data":[{"id":"llama-3.1-8b"}]}`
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

// turnBody builds a chat request body for the given conversation turn:
// turn 1 opens the session, turn 2 appends (the first message — the session
// anchor — is unchanged).
func turnBody(turn int, session string) string {
	body := `{"model":"llama-3.1-8b","stream":true,"messages":[{"role":"user","content":"` + session + `"}`
	if turn > 1 {
		body += `,{"role":"assistant","content":"earlier reply"},{"role":"user","content":"continue"}`
	}
	return body + `]}`
}

// startServesDaemon enrolls a worker whose engine claims the given models
// via its serves list — no catalog probe, so the first heartbeat advertises
// the model immediately and registration order is the only variable.
func (h *testHarness) startServesDaemon(t *testing.T, nodeID, engineURL string, serves []string) *worker.Daemon {
	t.Helper()
	_, token, err := h.enrollments.Create(context.Background(), nodeID, 0)
	if err != nil {
		t.Fatalf("create enrollment: %v", err)
	}
	d, err := worker.NewDaemon(h.nngAddr, nodeID, token,
		worker.NewEngineRegistry(worker.RegisteredEngine{
			Name:   "default",
			Engine: engine.NewProxyEngine(engineURL),
			Serves: serves,
		}),
		worker.WithHeartbeatInterval(100*time.Millisecond))
	if err != nil {
		t.Fatalf("new daemon: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = d.Run(ctx) }()
	t.Cleanup(func() { cancel(); _ = d.Close() })
	return d
}

// sessionFleet builds the two-node fleet the affinity e2e tests share:
// node-a registered first (wins the idle tie-break) with a fast-then-
// blocking upstream, node-b fast, under the given scheduling knobs. The
// returned channel releases node-a's blocked requests. Shutdown is
// registered after the daemons start so cleanup tears the HTTP server down
// while the workers are still connected — the reverse order loses a
// mid-drain stream's EOF and idles the whole run on the stream timeout.
func sessionFleet(t *testing.T, sched *config.SchedulingConfig) (*testHarness, chan struct{}, string) {
	t.Helper()
	h := setupWithOptions(t, 0, func(d *Deps) { d.Scheduling = sched })

	release := make(chan struct{})
	stubA := affinityStub(t, "node-a", release)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	url := "http://" + ln.Addr().String() + "/v1/chat/completions"

	h.startServesDaemon(t, "node-a", stubA.URL, []string{"llama-3.1-8b"})
	waitForNodes(t, h, "node-a")
	h.startCatalogDaemon(t, "node-b", []string{"llama-3.1-8b"})
	waitForNodes(t, h, "node-a", "node-b")
	// Registered last, so it runs first among the test's cleanups.
	t.Cleanup(func() { _ = h.server.Shutdown() })
	return h, release, url
}

// hangOneRequest sends one further-session request in the background (it
// blocks on node-a's stub) and waits until node-a reports queued tokens. The
// returned channel closes when the request's stream has drained — tests must
// wait on it after releasing, so cleanup never races a half-drained stream.
func hangOneRequest(t *testing.T, h *testHarness, url string) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, err := http.NewRequest("POST", url, strings.NewReader(turnBody(1, "other session")))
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
	busy := false
	deadline := time.Now().Add(5 * time.Second)
	for !busy && time.Now().Before(deadline) {
		for _, n := range h.server.NodesSnapshot() {
			if n.ID == "node-a" && n.QueuedTokens > 0 {
				busy = true
			}
		}
		if !busy {
			time.Sleep(25 * time.Millisecond)
		}
	}
	if !busy {
		t.Fatal("node-a never reported queued tokens")
	}
	return done
}

func postTurn(t *testing.T, h *testHarness, url, body string) (string, int) {
	t.Helper()
	resp := waitForWorker(t, h, url, body)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(b), resp.StatusCode
}

// streamTurn sends one turn in the background and reports the serving node
// as soon as the stream's first marker chunk crosses (dispatch decision
// visible), then closes the result channel when the stream has drained — a
// turn pinned to a blocking upstream only finishes once the test releases
// it, and the test must wait for that drain before returning.
func streamTurn(t *testing.T, h *testHarness, url, body string) (<-chan string, <-chan struct{}) {
	t.Helper()
	served := make(chan string, 1)
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		req, err := http.NewRequest("POST", url, strings.NewReader(body))
		if err != nil {
			served <- ""
			return
		}
		req.Header.Set("Authorization", "Bearer "+h.key)
		resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
		if err != nil {
			served <- ""
			return
		}
		defer resp.Body.Close()
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			if m, ok := strings.CutPrefix(scanner.Text(), "data: {\"marker\":\""); ok {
				served <- strings.TrimSuffix(m, "\"}")
			}
		}
	}()
	return served, drained
}

func TestE2ESessionPinsToNode(t *testing.T) {
	// A generous replay cost (60 s) means the pinned node stays competitive
	// while its queue wait (~29 s at the default estimate) is well under it.
	h, release, url := sessionFleet(t, &config.SchedulingConfig{ReplayCost: config.Duration(60 * time.Second)})

	// Turn 1 lands on node-a (tie on 0, first-inserted wins) and pins the
	// session there.
	body1, status := postTurn(t, h, url, turnBody(1, "pin me"))
	if status != http.StatusOK || !strings.Contains(body1, "node-a") {
		t.Fatalf("turn 1: got %d %q, want 200 from node-a", status, body1)
	}

	// Weight node-a with another session's in-flight request.
	hangDone := hangOneRequest(t, h, url)

	// Turn 2 must stay on node-a: its ~29 s queue wait minus the 60 s
	// replay credit beats node-b's idle 0. Without affinity node-b would
	// win outright. The turn blocks on node-a's stub, so the assertion is
	// on the serving marker; then release, drain every stream, and only
	// then return (cleanup must not race a half-drained stream).
	served, drained := streamTurn(t, h, url, turnBody(2, "pin me"))
	select {
	case node := <-served:
		if node != "node-a" {
			t.Errorf("turn 2 served by %q, want node-a (session pinned)", node)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("turn 2 never started streaming")
	}
	close(release)
	select {
	case <-drained:
	case <-time.After(10 * time.Second):
		t.Fatal("turn 2 stream never drained")
	}
	select {
	case <-hangDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the weighting request never drained")
	}
}

func TestE2EAffinityBreaksUnderLoad(t *testing.T) {
	// The default replay cost (1 s) is small: the pinned node's queue wait
	// (~29 s at the default estimate) outgrows it immediately, so the
	// session moves to the idle node rather than queueing behind a rebuild.
	h, release, url := sessionFleet(t, nil)

	body1, status := postTurn(t, h, url, turnBody(1, "break me"))
	if status != http.StatusOK || !strings.Contains(body1, "node-a") {
		t.Fatalf("turn 1: got %d %q, want 200 from node-a", status, body1)
	}

	hangDone := hangOneRequest(t, h, url)

	// Turn 2 breaks affinity: node-a's queue wait far exceeds the 1 s
	// replay credit, so the idle node-b serves it — and the session's
	// affinity row moves.
	served, drained := streamTurn(t, h, url, turnBody(2, "break me"))
	select {
	case node := <-served:
		if node != "node-b" {
			t.Errorf("turn 2 served by %q, want node-b (affinity broken under load)", node)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("turn 2 never started streaming")
	}
	close(release)
	select {
	case <-drained:
	case <-time.After(10 * time.Second):
		t.Fatal("turn 2 stream never drained")
	}
	select {
	case <-hangDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the weighting request never drained")
	}
}
