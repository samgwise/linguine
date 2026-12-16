package router

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/samgw/linguine/internal/audit"
	"github.com/samgw/linguine/internal/catalog"
	"github.com/samgw/linguine/internal/engine"
	"github.com/samgw/linguine/internal/mesh"
	"github.com/samgw/linguine/internal/protocol"
	"github.com/samgw/linguine/internal/resource"
	"github.com/samgw/linguine/internal/worker"
)

// upsertWithResources inserts a node whose heartbeat advertised the given
// managed resources, plus a hot catalog and enrollment token for persistence.
func upsertWithResources(t *testing.T, r *nodeRegistry, id, tokenID string, catalog []protocol.CatalogEntry, resources []protocol.ResourceEntry) {
	t.Helper()
	if tokenID != "" {
		insertEnrollmentToken(t, r.db, tokenID, id)
	}
	r.upsert(&nodeEntry{
		id:        id,
		tokenID:   tokenID,
		pipe:      11,
		catalog:   catalog,
		resources: resources,
		lastSeen:  r.clk.Now(),
	})
}

func TestUpsertStoresResourceAdvertisement(t *testing.T) {
	r := newTestRegistry(t, time.Minute)
	upsertWithResources(t, r, "node-r", "tok-r",
		[]protocol.CatalogEntry{{Name: "whisper-large-v3-turbo", Provider: "whisper"}},
		[]protocol.ResourceEntry{
			{Name: "whisper", State: "ready", Provider: "whisper", Models: []string{"whisper-large-v3-turbo"}},
			{Name: "big-moe", State: "cold", Models: []string{"mixtral-8x7b"}},
		},
	)

	snap := r.snapshot()
	if len(snap) != 1 || len(snap[0].resources) != 2 {
		t.Fatalf("snapshot resources: %+v", snap)
	}
	if snap[0].resources[0].Name != "whisper" || snap[0].resources[0].State != "ready" {
		t.Errorf("whisper entry: got %+v", snap[0].resources[0])
	}
	if snap[0].resources[1].Name != "big-moe" || snap[0].resources[1].State != "cold" {
		t.Errorf("big-moe entry: got %+v", snap[0].resources[1])
	}
}

// TestServerSnapshotCarriesResourceViews proves the dashboard's node view
// exposes a node's managed-resource advertisement.
func TestServerSnapshotCarriesResourceViews(t *testing.T) {
	h := setup(t, time.Minute)
	insertEnrollmentToken(t, h.server.nodes.db, "tok-v", "node-v")
	h.server.nodes.upsert(&nodeEntry{
		id:      "node-v",
		tokenID: "tok-v",
		pipe:    12,
		resources: []protocol.ResourceEntry{
			{Name: "whisper", State: "ready", Provider: "whisper", Models: []string{"whisper-large-v3-turbo"}},
			{Name: "big-moe", State: "failed", Detail: "start timed out"},
		},
		lastSeen: h.server.nodes.clk.Now(),
	})
	views := h.server.NodesSnapshot()
	if len(views) != 1 || len(views[0].Resources) != 2 {
		t.Fatalf("node view resources: %+v", views)
	}
	if views[0].Resources[0].Name != "whisper" || views[0].Resources[0].State != "ready" {
		t.Errorf("view whisper: got %+v", views[0].Resources[0])
	}
	failed := views[0].Resources[1]
	if failed.Name != "big-moe" || failed.State != "failed" || failed.Detail != "start timed out" {
		t.Errorf("view big-moe: got %+v", failed)
	}
}

func TestSyncCatalogTagsResourceRows(t *testing.T) {
	r := newTestRegistry(t, time.Minute)
	upsertWithResources(t, r, "node-tag", "tok-tag",
		// Hot catalog: the ready resource's model and a plain engine model.
		[]protocol.CatalogEntry{
			{Name: "whisper-large-v3-turbo", Provider: "whisper"},
			{Name: "llama-3.1-8b", Provider: "ollama"},
		},
		[]protocol.ResourceEntry{
			{Name: "whisper", State: "ready", Provider: "whisper", Models: []string{"whisper-large-v3-turbo"}},
			{Name: "big-moe", State: "cold", Provider: "moe", Models: []string{"mixtral-8x7b"}},
		},
	)

	type row struct {
		provider string
		model    string
		resource sql.NullString
		state    sql.NullString
	}
	rows, err := r.db.Query(`SELECT provider, model_name, resource, state FROM node_model_catalogs WHERE node_id = 'node-tag' ORDER BY model_name`)
	if err != nil {
		t.Fatalf("query catalog: %v", err)
	}
	defer rows.Close()
	var got []row
	for rows.Next() {
		var v row
		if err := rows.Scan(&v.provider, &v.model, &v.resource, &v.state); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, v)
	}
	if len(got) != 3 {
		t.Fatalf("catalog rows: got %d (%+v) want 3", len(got), got)
	}
	// Rows come back ordered by model name: llama-3.1-8b, mixtral-8x7b,
	// whisper-large-v3-turbo.
	// A plain hot row stays untagged.
	if got[0].model != "llama-3.1-8b" || got[0].provider != "ollama" || got[0].resource.Valid {
		t.Errorf("plain hot row: got %+v, want untagged resource", got[0])
	}
	// Hot row claimed by a ready resource: tagged with resource and state.
	whisper := got[2]
	if whisper.model != "whisper-large-v3-turbo" || !whisper.resource.Valid || whisper.resource.String != "whisper" || !whisper.state.Valid || whisper.state.String != "ready" {
		t.Errorf("ready resource row: got %+v", whisper)
	}
	// Cold capability: its own row, tagged cold, provider from the resource.
	moe := got[1]
	if moe.model != "mixtral-8x7b" || moe.provider != "moe" || !moe.resource.Valid || moe.resource.String != "big-moe" || !moe.state.Valid || moe.state.String != "cold" {
		t.Errorf("cold capability row: got %+v", moe)
	}
}

func TestResourceClaimsFirstResourceWins(t *testing.T) {
	got := resourceClaims([]protocol.ResourceEntry{
		{Name: "a", State: "ready", Models: []string{"m1", "m2"}},
		{Name: "b", State: "cold", Models: []string{"m2"}},
	})
	if len(got) != 2 {
		t.Fatalf("claims: got %d want 2", len(got))
	}
	if got["m2"].name != "a" {
		t.Errorf("m2 claimant: got %q want a (first resource wins)", got["m2"].name)
	}
}

func TestSelectNodeForModelPrefersHotOverCold(t *testing.T) {
	r := newTestRegistry(t, time.Minute)
	now := r.clk.Now()
	// Both nodes claim the model; only node-hot has it resident. With
	// equal load the resident node wins outright: no queue wait, no swap.
	r.upsert(&nodeEntry{
		id: "node-hot", pipe: 1, activeRequests: 0, lastSeen: now,
		catalog:   []protocol.CatalogEntry{{Name: "big-moe", Provider: "moe"}},
		resources: []protocol.ResourceEntry{{Name: "hot", State: "ready", Models: []string{"big-moe"}}},
	})
	r.upsert(&nodeEntry{
		id: "node-cold", pipe: 2, activeRequests: 0, lastSeen: now,
		resources: []protocol.ResourceEntry{{Name: "cold", State: "cold", Models: []string{"big-moe"}}},
	})
	got, ok := r.selectNodeForModel("big-moe", nil)
	if !ok || got.node.id != "node-hot" {
		t.Errorf("selected: got %v/%v want node-hot (idle resident beats idle cold)", got, ok)
	}
	// A lightly-loaded resident node still beats a cold start while its
	// queued work is cheap: 900 tokens of queue at the node's measured
	// 100 tok/s = 9 s of wait, under the cold node's 15 s default swap
	// estimate.
	r.stats.observeTPS("node-hot", "big-moe", 100)
	r.upsert(&nodeEntry{
		id: "node-hot", pipe: 1, activeRequests: 1, queuedTokens: 900, lastSeen: now,
		catalog:   []protocol.CatalogEntry{{Name: "big-moe", Provider: "moe"}},
		resources: []protocol.ResourceEntry{{Name: "hot", State: "ready", Models: []string{"big-moe"}}},
	})
	got, ok = r.selectNodeForModel("big-moe", nil)
	if !ok || got.node.id != "node-hot" {
		t.Errorf("selected: got %v/%v want node-hot (9 s wait beats the 15 s swap)", got, ok)
	}
}

// TestSelectNodeForModelBusyHotLosesToIdleCold is the §3
// throttling-avoidance rule at the selection level: once the busy node's
// queue wait is priced past the cold start, the cold node wins.
func TestSelectNodeForModelBusyHotLosesToIdleCold(t *testing.T) {
	r := newTestRegistry(t, time.Minute)
	now := r.clk.Now()
	r.upsert(&nodeEntry{
		id: "node-hot", pipe: 1, activeRequests: 5, queuedTokens: 3000, lastSeen: now,
		catalog:   []protocol.CatalogEntry{{Name: "big-moe", Provider: "moe"}},
		resources: []protocol.ResourceEntry{{Name: "hot", State: "ready", Models: []string{"big-moe"}}},
	})
	r.upsert(&nodeEntry{
		id: "node-cold", pipe: 2, activeRequests: 0, lastSeen: now,
		resources: []protocol.ResourceEntry{{Name: "cold", State: "cold", Models: []string{"big-moe"}}},
	})
	// 3000 queued tokens at the node's measured 100 tok/s = 30 s of wait,
	// well past the cold node's 15 s default swap estimate.
	r.stats.observeTPS("node-hot", "big-moe", 100)
	got, ok := r.selectNodeForModel("big-moe", nil)
	if !ok || got.node.id != "node-cold" {
		t.Errorf("selected: got %v/%v want node-cold (30 s queue wait exceeds the 15 s swap)", got, ok)
	}
}

func TestSelectNodeForModelColdFallback(t *testing.T) {
	r := newTestRegistry(t, time.Minute)
	now := r.clk.Now()
	r.upsert(&nodeEntry{
		id: "node-cold", pipe: 1, activeRequests: 0, lastSeen: now,
		resources: []protocol.ResourceEntry{
			{Name: "whisper", State: "cold", Models: []string{"whisper-large-v3"}},
		},
	})
	got, ok := r.selectNodeForModel("whisper-large-v3", nil)
	if !ok || got.node.id != "node-cold" {
		t.Errorf("selected: got %v/%v want node-cold (cold tier)", got, ok)
	}
	// An idle node whose activation is already under way joins that
	// activation: its expected remaining cost (half the 10 s swap) beats
	// the other node's full 15 s default swap estimate.
	r.upsert(&nodeEntry{
		id: "node-starting", pipe: 2, activeRequests: 0, lastSeen: now,
		resources: []protocol.ResourceEntry{
			{Name: "whisper", State: "starting", Models: []string{"whisper-large-v3"}, AvgActivationMs: 10000},
		},
	})
	got, ok = r.selectNodeForModel("whisper-large-v3", nil)
	if !ok || got.node.id != "node-starting" {
		t.Errorf("selected: got %v/%v want node-starting (5 s remaining beats the 15 s swap)", got, ok)
	}
	// But joining is only cheaper while the queue behind the activation is
	// short: 700 queued tokens at the default 35 tok/s ≈ 20 s of wait past
	// the remaining swap, and the fresh cold start (15 s) wins instead.
	r.upsert(&nodeEntry{
		id: "node-starting", pipe: 2, activeRequests: 1, queuedTokens: 700, lastSeen: now,
		resources: []protocol.ResourceEntry{
			{Name: "whisper", State: "starting", Models: []string{"whisper-large-v3"}, AvgActivationMs: 10000},
		},
	})
	got, ok = r.selectNodeForModel("whisper-large-v3", nil)
	if !ok || got.node.id != "node-cold" {
		t.Errorf("selected: got %v/%v want node-cold (~25 s to join exceeds the 15 s fresh swap)", got, ok)
	}
}

// TestResourceViewCarriesWarmFlag proves the warm-standby flag and
// preemption counter survive the heartbeat → dashboard view conversion.
func TestResourceViewCarriesWarmFlag(t *testing.T) {
	views := resourceViews([]protocol.ResourceEntry{
		{Name: "standby", State: "ready", Warm: true, Preemptions: 2},
		{Name: "plain", State: "cold"},
	})
	if len(views) != 2 {
		t.Fatalf("views: got %d want 2", len(views))
	}
	if !views[0].Warm || views[0].Preemptions != 2 {
		t.Errorf("warm view: got %+v", views[0])
	}
	if views[1].Warm || views[1].Preemptions != 0 {
		t.Errorf("plain view: got %+v", views[1])
	}
}

// TestE2EBusyHotLosesToIdleCold proves the throttling-avoidance rule end
// to end: with the hot node's queue wait priced past the cold start, the
// next request cold-starts the idle node instead of stacking on the busy
// one — the sketch's two-node scenario.
func TestE2EBusyHotLosesToIdleCold(t *testing.T) {
	h := setup(t, 0)
	// The hot node's upstream is deliberately slow: its first request hangs
	// mid-stream for 10 s, keeping the node busy while a second request is
	// routed.
	hotStub := slowStreamStub(t, "node-hot", 10*time.Second)
	hotDrv := &e2eDriver{}
	hotDrv.mu.Lock()
	hotDrv.ready = true // already running: adopted as ready (hot)
	hotDrv.mu.Unlock()
	h.startResourceDaemonStub(t, "node-hot", hotDrv, hotStub)
	// The cold node's upstream is fast; its default swap estimate (15 s)
	// is what the scorer plans against.
	coldDrv := &e2eDriver{}
	h.startResourceDaemon(t, "node-cold", coldDrv)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()
	url := "http://" + ln.Addr().String() + "/v1/chat/completions"

	waitForResourceState(t, h, "node-hot", "whisper", "ready")
	waitForResourceState(t, h, "node-cold", "whisper", "cold")

	// Request 1: the hot node is idle and resident (0 wait, 0 swap), so it
	// wins and hangs mid-stream.
	type reqResult struct {
		status int
		body   string
	}
	first := make(chan reqResult, 1)
	go func() {
		req, err := http.NewRequest("POST", url, strings.NewReader(`{"model":"whisper-large-v3-turbo","stream":true}`))
		if err != nil {
			first <- reqResult{status: -1}
			return
		}
		req.Header.Set("Authorization", "Bearer "+h.key)
		resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
		if err != nil {
			first <- reqResult{status: -1}
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		first <- reqResult{status: resp.StatusCode, body: string(b)}
	}()

	// Wait until the router sees node-hot busy (active_requests rides the
	// heartbeat), so request 2's selection is deterministic.
	busy := false
	deadline := time.Now().Add(5 * time.Second)
	for !busy && time.Now().Before(deadline) {
		for _, n := range h.server.NodesSnapshot() {
			if n.ID == "node-hot" && n.ActiveRequests > 0 {
				busy = true
			}
		}
		if !busy {
			time.Sleep(25 * time.Millisecond)
		}
	}
	if !busy {
		t.Fatal("node-hot never showed an active request")
	}

	// Request 2: node-hot's wait (1 x 30 s assumed service time) exceeds
	// node-cold's swap estimate, so the cold node is chosen and activated.
	resp2 := waitForWorker(t, h, url, `{"model":"whisper-large-v3-turbo","stream":true}`)
	body2, err := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp2.StatusCode != 200 || !strings.Contains(string(body2), "node-cold") {
		t.Errorf("second request: got %d %q, want 200 served by node-cold", resp2.StatusCode, body2)
	}
	if got := coldDrv.callCount(); got != 1 {
		t.Errorf("cold activation calls: got %d want 1", got)
	}

	// The first request completes via the hot node once its slow upstream
	// finishes.
	r1 := <-first
	if r1.status != 200 || !strings.Contains(r1.body, "node-hot") {
		t.Errorf("first request: got %d %q, want 200 served by node-hot", r1.status, r1.body)
	}

	// The audit records the swap decision: request 2 landed on a node that
	// needed to activate the model, request 1 did not.
	swapped := waitForAuditRow(t, h, "node-cold")
	resident := waitForAuditRow(t, h, "node-hot")
	if !swapped.WasModelSwapped {
		t.Error("cold-node request should be recorded as a model swap")
	}
	if resident.WasModelSwapped {
		t.Error("hot-node request should not be recorded as a model swap")
	}
}

// waitForAuditRow polls the async audit writer (it flushes every 500 ms)
// until a successful row for the node has flushed, returning it by value.
// One extraction point keeps the nil-handling here — the loop-assign/
// nil-check idiom reads as possible-nil to staticcheck's flow analysis
// (SA5011 misfired on it in CI's build).
func waitForAuditRow(t *testing.T, h *testHarness, nodeID string) audit.Entry {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		entries, err := h.server.AuditRepo().Recent(context.Background(), 10, "")
		if err != nil {
			t.Fatalf("audit recent: %v", err)
		}
		for i := range entries {
			if entries[i].NodeID == nodeID && entries[i].StatusCode == 200 {
				return entries[i]
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("audit row for %s never flushed", nodeID)
	return audit.Entry{}
}

func TestSelectNodeForModelSkipsUnservableResourceStates(t *testing.T) {
	r := newTestRegistry(t, time.Minute)
	now := time.Now()
	for i, state := range []string{"failed", "blocked", "draining", "stopping"} {
		r.upsert(&nodeEntry{
			id: "node-" + state, pipe: mesh.PipeID(i + 1), activeRequests: 0, lastSeen: now,
			resources: []protocol.ResourceEntry{
				{Name: "whisper", State: state, Models: []string{"whisper-large-v3"}},
			},
		})
	}
	if _, ok := r.selectNodeForModel("whisper-large-v3", nil); ok {
		t.Error("no node should be selected when the only claims are unservable resource states")
	}
}

// e2eDriver is a controllable resource.Driver for activation e2e tests.
type e2eDriver struct {
	mu      sync.Mutex
	ready   bool
	fail    bool
	calls   int
	release chan struct{} // when non-nil, Activate blocks until closed
}

func (d *e2eDriver) Activate(ctx context.Context) error {
	d.mu.Lock()
	d.calls++
	fail, release := d.fail, d.release
	d.mu.Unlock()
	if fail {
		return errors.New("activation exploded")
	}
	if release != nil {
		<-release
	}
	d.mu.Lock()
	d.ready = true
	d.mu.Unlock()
	return nil
}

func (d *e2eDriver) Deactivate(ctx context.Context) error {
	d.mu.Lock()
	d.ready = false
	d.mu.Unlock()
	return nil
}

func (d *e2eDriver) Inspect(ctx context.Context) (resource.State, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ready {
		return resource.StateReady, nil
	}
	return resource.StateCold, nil
}

func (d *e2eDriver) callCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

func (d *e2eDriver) setFail(fail bool) {
	d.mu.Lock()
	d.fail = fail
	d.mu.Unlock()
}

// startResourceDaemon enrolls a worker whose engine is bound to a managed
// resource named "whisper" (claiming whisper-large-v3-turbo), driven by the
// given fake driver.
func (h *testHarness) startResourceDaemon(t *testing.T, nodeID string, drv resource.Driver) (*resource.Manager, *e2eDriver) {
	t.Helper()
	return h.startResourceDaemonStub(t, nodeID, drv, catalogStreamStub(t, nodeID, nil))
}

// startResourceDaemonStub is startResourceDaemon with a caller-provided
// engine stub (e.g. a deliberately slow upstream).
func (h *testHarness) startResourceDaemonStub(t *testing.T, nodeID string, drv resource.Driver, stub *httptest.Server) (*resource.Manager, *e2eDriver) {
	t.Helper()
	probe := catalog.NewProbe(stub.URL)
	ctx, cancel := context.WithCancel(context.Background())
	_ = probe.Refresh(ctx)
	go probe.Run(ctx)
	manager := resource.NewManager()
	if err := manager.Register(ctx, resource.Config{
		Name:         "whisper",
		Driver:       drv,
		Models:       []string{"whisper-large-v3-turbo"},
		ReadyTimeout: 5 * time.Second,
		// A short backoff so the failure-recovery flow is exercisable in test
		// time; production defaults live in the config package.
		BackoffInitial: 25 * time.Millisecond,
		BackoffMax:     100 * time.Millisecond,
	}); err != nil {
		cancel()
		t.Fatalf("register resource: %v", err)
	}
	_, token, err := h.enrollments.Create(context.Background(), nodeID, 0)
	if err != nil {
		cancel()
		t.Fatalf("create enrollment: %v", err)
	}
	d, err := worker.NewDaemon(h.nngAddr, nodeID, token,
		worker.NewEngineRegistry(worker.RegisteredEngine{
			Name:     "whisper",
			Engine:   engine.NewProxyEngine(stub.URL + "/v1/chat/completions"),
			Probe:    probe,
			Serves:   []string{"whisper-large-v3-turbo"},
			Resource: "whisper",
		}),
		worker.WithResourceManager(manager),
		worker.WithHeartbeatInterval(100*time.Millisecond))
	if err != nil {
		cancel()
		t.Fatalf("new daemon: %v", err)
	}
	go func() { _ = d.Run(ctx) }()
	t.Cleanup(func() { cancel(); _ = d.Close() })
	var fake *e2eDriver
	if f, ok := drv.(*e2eDriver); ok {
		fake = f
	}
	return manager, fake
}

// waitForResourceState polls the router's node view until the named resource
// on nodeID is in the wanted state.
func waitForResourceState(t *testing.T, h *testHarness, nodeID, name, state string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, n := range h.server.NodesSnapshot() {
			if n.ID != nodeID {
				continue
			}
			for _, r := range n.Resources {
				if r.Name == name && r.State == state {
					return
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("resource %s on %s never reached state %q", name, nodeID, state)
}

// TestE2EColdActivationAndDedup proves the core managed-resource flow: a
// request for a cold resource's model triggers local activation, waits for
// readiness and completes; concurrent requests share the one activation.
func TestE2EColdActivationAndDedup(t *testing.T) {
	h := setup(t, 0)
	drv := &e2eDriver{}
	mgr, _ := h.startResourceDaemon(t, "node-whisper", drv)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()
	url := "http://" + ln.Addr().String() + "/v1/chat/completions"

	// Wait until the router knows the resource is cold but claimable.
	waitForResourceState(t, h, "node-whisper", "whisper", "cold")

	// First request: cold activation, readiness wait, successful stream.
	resp := waitForWorker(t, h, url, `{"model":"whisper-large-v3-turbo","stream":true}`)
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != 200 || !strings.Contains(string(body), "node-whisper") || !strings.Contains(string(body), "data: [DONE]") {
		t.Errorf("cold activation request: got %d %q", resp.StatusCode, body)
	}
	if got := drv.callCount(); got != 1 {
		t.Errorf("activation calls: got %d want 1", got)
	}
	waitForResourceState(t, h, "node-whisper", "whisper", "ready")
	// Lifecycle counters ride the snapshot (and thus the heartbeat and
	// dashboard): one activation, no evictions, no failures.
	if snap := mgr.Snapshot(); len(snap) != 1 || snap[0].Activations != 1 || snap[0].Evictions != 0 || snap[0].Failures != 0 {
		t.Errorf("lifecycle counters after activation: %+v", snap)
	}

	// Deactivate again, then hammer concurrently: all requests succeed and
	// exactly one activation runs.
	if err := mgr.Deactivate(context.Background(), "whisper"); err != nil {
		t.Fatalf("deactivate: %v", err)
	}
	waitForResourceState(t, h, "node-whisper", "whisper", "cold")

	const concurrent = 6
	var wg sync.WaitGroup
	post := func() bool {
		req, err := http.NewRequest("POST", url, strings.NewReader(`{"model":"whisper-large-v3-turbo","stream":true}`))
		if err != nil {
			return false
		}
		req.Header.Set("Authorization", "Bearer "+h.key)
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode == 200 && strings.Contains(string(b), "data: [DONE]")
	}
	results := make([]bool, concurrent)
	for i := 0; i < concurrent; i++ {
		wg.Add(1)
		go func(i int) { defer wg.Done(); results[i] = post() }(i)
	}
	wg.Wait()
	for i, ok := range results {
		if !ok {
			t.Errorf("concurrent request %d failed", i)
		}
	}
	if got := drv.callCount() - 1; got != 1 { // one cold activation happened before this round
		t.Errorf("concurrent activation calls: got %d want 1 (activation must deduplicate)", got)
	}
}

// TestE2EActivationFailureBoundedError proves a failed activation yields a
// bounded, meaningful error to the client and the worker recovers on the
// next attempt.
func TestE2EActivationFailureBoundedError(t *testing.T) {
	h := setup(t, 0)
	drv := &e2eDriver{fail: true}
	h.startResourceDaemon(t, "node-whisper", drv)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()
	url := "http://" + ln.Addr().String() + "/v1/chat/completions"

	waitForResourceState(t, h, "node-whisper", "whisper", "cold")

	req, err := http.NewRequest("POST", url, strings.NewReader(`{"model":"whisper-large-v3-turbo","stream":false}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+h.key)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(body), "not available") {
		t.Errorf("failed activation: got %d %q, want 502 with a meaningful error", resp.StatusCode, body)
	}

	// The worker stays registered and recoverable: the same request
	// succeeds once the resource activates cleanly.
	drv.setFail(false)
	resp2 := waitForWorker(t, h, url, `{"model":"whisper-large-v3-turbo","stream":false}`)
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != 200 || !strings.Contains(string(body2), "node-whisper") {
		t.Errorf("recovery request: got %d %q", resp2.StatusCode, body2)
	}
}

// slowStreamStub streams one SSE chunk immediately, pauses, then finishes
// with [DONE] — an active inference stream a drain must not interrupt.
func slowStreamStub(t *testing.T, marker string, pause time.Duration) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: {\"marker\":\""+marker+"\"}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(pause):
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestE2ERestartAdoptsRunningService proves reconciliation: a worker coming
// up beside an already-running service registers it as ready and serves
// requests without any activation.
func TestE2ERestartAdoptsRunningService(t *testing.T) {
	h := setup(t, 0)
	drv := &e2eDriver{}
	drv.mu.Lock()
	drv.ready = true // the service is already running before the worker starts
	drv.mu.Unlock()
	_, fake := h.startResourceDaemon(t, "node-whisper", drv)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()
	url := "http://" + ln.Addr().String() + "/v1/chat/completions"

	waitForResourceState(t, h, "node-whisper", "whisper", "ready")
	resp := waitForWorker(t, h, url, `{"model":"whisper-large-v3-turbo","stream":true}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "node-whisper") {
		t.Errorf("adopted-service request: got %d %q", resp.StatusCode, body)
	}
	if got := fake.callCount(); got != 0 {
		t.Errorf("activation calls: got %d want 0 (service was adopted, not activated)", got)
	}
}

// TestE2EDrainProtectsActiveStream proves deactivation drains: a resource
// with a request mid-stream stays draining until the stream completes, and
// the client receives the full response rather than a truncated one.
func TestE2EDrainProtectsActiveStream(t *testing.T) {
	h := setup(t, 0)

	// A slow upstream: one chunk now, [DONE] after a pause.
	stub := slowStreamStub(t, "node-whisper", 500*time.Millisecond)
	probe := catalog.NewProbe(stub.URL)
	manager := resource.NewManager()
	drv := &e2eDriver{}
	drv.mu.Lock()
	drv.ready = true // already running
	drv.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = probe.Refresh(ctx)
	go probe.Run(ctx)
	if err := manager.Register(ctx, resource.Config{
		Name:            "whisper",
		Driver:          drv,
		Models:          []string{"whisper-large-v3-turbo"},
		ReadyTimeout:    5 * time.Second,
		ShutdownTimeout: 10 * time.Second,
	}); err != nil {
		t.Fatalf("register resource: %v", err)
	}
	_, token, err := h.enrollments.Create(context.Background(), "node-whisper", 0)
	if err != nil {
		t.Fatalf("create enrollment: %v", err)
	}
	d, err := worker.NewDaemon(h.nngAddr, "node-whisper", token,
		worker.NewEngineRegistry(worker.RegisteredEngine{
			Name:     "whisper",
			Engine:   engine.NewProxyEngine(stub.URL + "/v1/chat/completions"),
			Probe:    probe,
			Serves:   []string{"whisper-large-v3-turbo"},
			Resource: "whisper",
		}),
		worker.WithResourceManager(manager),
		worker.WithHeartbeatInterval(100*time.Millisecond))
	if err != nil {
		t.Fatalf("new daemon: %v", err)
	}
	go func() { _ = d.Run(ctx) }()
	t.Cleanup(func() { cancel(); _ = d.Close() })

	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()
	url := "http://" + ln.Addr().String() + "/v1/chat/completions"
	waitForResourceState(t, h, "node-whisper", "whisper", "ready")

	// Fire the request; wait until the worker is mid-stream (in-flight).
	type result struct {
		status int
		body   string
	}
	streamDone := make(chan result, 1)
	go func() {
		req, _ := http.NewRequest("POST", url, strings.NewReader(`{"model":"whisper-large-v3-turbo","stream":true}`))
		req.Header.Set("Authorization", "Bearer "+h.key)
		resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
		if err != nil {
			streamDone <- result{status: -1}
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		streamDone <- result{status: resp.StatusCode, body: string(b)}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && manager.InFlight("whisper") == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if manager.InFlight("whisper") == 0 {
		t.Fatal("request never reached the resource")
	}

	// Deactivate mid-stream: it must block in draining until the stream
	// finishes, then stop cleanly.
	deactivated := make(chan error, 1)
	go func() { deactivated <- manager.Deactivate(context.Background(), "whisper") }()
	time.Sleep(100 * time.Millisecond)
	if state, _ := manager.StateOf("whisper"); state != resource.StateDraining {
		t.Errorf("state during mid-stream deactivation: got %v want draining", state)
	}

	r := <-streamDone
	if r.status != 200 || !strings.Contains(r.body, "node-whisper") || !strings.Contains(r.body, "data: [DONE]") {
		t.Errorf("mid-stream request interrupted by deactivation: got %d %q", r.status, r.body)
	}
	select {
	case err := <-deactivated:
		if err != nil {
			t.Errorf("deactivate after drain: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("deactivate did not complete after the stream finished")
	}
	if state, _ := manager.StateOf("whisper"); state != resource.StateCold {
		t.Errorf("state after drained deactivation: got %v want cold", state)
	}
}

// TestE2EUnmanagedResourceRoutesAsBefore proves the behaviour-neutral
// guarantee: a worker configured entirely through [[resources]] with an
// unmanaged driver routes exactly like the plain [[engines]] shape.
func TestE2EUnmanagedResourceRoutesAsBefore(t *testing.T) {
	h := setup(t, 0)
	h.startCatalogDaemon(t, "node-llama", []string{"llama-3.1-8b"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()
	url := "http://" + ln.Addr().String() + "/v1/chat/completions"

	resp := waitForWorker(t, h, url, `{"model":"llama-3.1-8b","stream":true}`)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != 200 || !strings.Contains(string(body), "node-llama") {
		t.Errorf("unmanaged resource routing: got %d %q", resp.StatusCode, body)
	}
}
