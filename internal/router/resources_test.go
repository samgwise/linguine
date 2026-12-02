package router

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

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
		lastSeen:  time.Now(),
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
		lastSeen: time.Now(),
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
	now := time.Now()
	// Both nodes claim the model; only node-hot has it resident.
	r.upsert(&nodeEntry{
		id: "node-hot", pipe: 1, activeRequests: 5, lastSeen: now,
		catalog:   []protocol.CatalogEntry{{Name: "big-moe", Provider: "moe"}},
		resources: []protocol.ResourceEntry{{Name: "hot", State: "ready", Models: []string{"big-moe"}}},
	})
	r.upsert(&nodeEntry{
		id: "node-cold", pipe: 2, activeRequests: 0, lastSeen: now,
		resources: []protocol.ResourceEntry{{Name: "cold", State: "cold", Models: []string{"big-moe"}}},
	})
	got, ok := r.selectNodeForModel("big-moe")
	if !ok || got.id != "node-hot" {
		t.Errorf("selected: got %v/%v want node-hot (hot tier wins regardless of load)", got, ok)
	}
}

func TestSelectNodeForModelColdFallback(t *testing.T) {
	r := newTestRegistry(t, time.Minute)
	now := time.Now()
	r.upsert(&nodeEntry{
		id: "node-cold", pipe: 1, activeRequests: 0, lastSeen: now,
		resources: []protocol.ResourceEntry{
			{Name: "whisper", State: "cold", Models: []string{"whisper-large-v3"}},
		},
	})
	got, ok := r.selectNodeForModel("whisper-large-v3")
	if !ok || got.id != "node-cold" {
		t.Errorf("selected: got %v/%v want node-cold (cold tier)", got, ok)
	}
	// A starting resource is also activatable: joining an in-flight
	// activation beats re-routing elsewhere.
	r.upsert(&nodeEntry{
		id: "node-starting", pipe: 2, activeRequests: 3, lastSeen: now,
		resources: []protocol.ResourceEntry{
			{Name: "whisper", State: "starting", Models: []string{"whisper-large-v3"}},
		},
	})
	got, ok = r.selectNodeForModel("whisper-large-v3")
	if !ok || got.id != "node-starting" {
		t.Errorf("selected: got %v/%v want node-starting (starting joins the activation)", got, ok)
	}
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
	if _, ok := r.selectNodeForModel("whisper-large-v3"); ok {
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
	stub := catalogStreamStub(t, nodeID, nil)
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
