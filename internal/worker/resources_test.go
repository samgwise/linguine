package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/samgw/linguine/internal/engine"
	"github.com/samgw/linguine/internal/mesh"
	"github.com/samgw/linguine/internal/protocol"
	"github.com/samgw/linguine/internal/resource"
)

// registerResource registers a resource backed by a fake driver on a fresh
// manager.
func registerResource(t *testing.T, name string, state resource.State) *resource.Manager {
	t.Helper()
	m := resource.NewManager()
	err := m.Register(context.Background(), resource.Config{
		Name:   name,
		Driver: &resourceFakeDriver{state: state},
		Models: []string{"claimed-while-cold"},
	})
	if err != nil {
		t.Fatalf("register resource %s: %v", name, err)
	}
	return m
}

// resourceFakeDriver reports a fixed state; it lives here (not in the
// resource package) so the resource tests keep their own fakes.
type resourceFakeDriver struct {
	state resource.State
}

func (f *resourceFakeDriver) Activate(ctx context.Context) error   { return nil }
func (f *resourceFakeDriver) Deactivate(ctx context.Context) error { return nil }
func (f *resourceFakeDriver) Inspect(ctx context.Context) (resource.State, error) {
	return f.state, nil
}

func TestRegistryHoldsBackEnginesOfColdResources(t *testing.T) {
	m := registerResource(t, "whisper", resource.StateCold)
	r := NewEngineRegistry(RegisteredEngine{
		Name:     "whisper",
		Engine:   deadEngine(),
		Serves:   []string{"whisper-large-v3-turbo"},
		Resource: "whisper",
	}).WithResources(m)

	// A cold resource's models are not hot catalog entries...
	if got := r.Catalog(); len(got) != 0 {
		t.Errorf("catalog: got %v want empty while the resource is cold", got)
	}
	// ...and Select only hands back the cold engine as a documented last
	// resort (request-driven activation makes this the useful answer later;
	// meanwhile the router never sees the model in its catalog).
	if got := r.Select("whisper-large-v3-turbo"); got == nil || got.Name != "whisper" {
		t.Errorf("select: got %+v want the cold engine as last resort", got)
	}
	// The heartbeat still advertises the resource and its claims.
	entries := r.ResourceEntries()
	if len(entries) != 1 {
		t.Fatalf("resource entries: got %d want 1", len(entries))
	}
	e := entries[0]
	if e.Name != "whisper" || e.State != "cold" || !slices.Equal(e.Models, []string{"claimed-while-cold"}) {
		t.Errorf("cold resource entry: got %+v", e)
	}
}

func TestRegistryAdvertisesReadyResourceEngines(t *testing.T) {
	m := registerResource(t, "whisper", resource.StateReady)
	r := NewEngineRegistry(RegisteredEngine{
		Name:     "whisper",
		Engine:   deadEngine(),
		Serves:   []string{"whisper-large-v3-turbo"},
		Resource: "whisper",
	}).WithResources(m)

	// A Serves engine advertises exactly its claims, as for plain engines.
	got := r.Catalog()
	want := []protocol.CatalogEntry{{Name: "whisper-large-v3-turbo", Provider: "whisper"}}
	if !slices.Equal(got, want) {
		t.Errorf("catalog: got %v want %v", got, want)
	}
	entries := r.ResourceEntries()
	if len(entries) != 1 {
		t.Fatalf("resource entries: got %d want 1", len(entries))
	}
	e := entries[0]
	if e.Provider != "whisper" || !slices.Equal(e.Models, []string{"claimed-while-cold", "whisper-large-v3-turbo"}) {
		t.Errorf("ready resource entry: got %+v", e)
	}
}

func TestRegistryMergesProbedClaimsForReadyCatchAllEngines(t *testing.T) {
	m := registerResource(t, "ollama", resource.StateReady)
	r := NewEngineRegistry(RegisteredEngine{
		Name:     "ollama",
		Engine:   deadEngine(),
		Probe:    primedProbe(t, []string{"llama-3.1-8b", "qwen-2.5"}),
		Resource: "ollama",
	}).WithResources(m)
	// A catch-all engine advertises whatever its probe reports while its
	// resource is ready, and the resource entry merges those claims on top
	// of the static ones.
	got := r.Catalog()
	want := []protocol.CatalogEntry{
		{Name: "llama-3.1-8b", Provider: "ollama"},
		{Name: "qwen-2.5", Provider: "ollama"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("catalog: got %v want %v", got, want)
	}
	e := r.ResourceEntries()[0]
	if !slices.Equal(e.Models, []string{"claimed-while-cold", "llama-3.1-8b", "qwen-2.5"}) {
		t.Errorf("ready resource entry: got %+v", e)
	}
}

func TestRegistryResourceEntriesCarryWarmFlag(t *testing.T) {
	m := resource.NewManager()
	if err := m.Register(context.Background(), resource.Config{
		Name:   "standby",
		Driver: &resourceFakeDriver{state: resource.StateReady},
		Models: []string{"m"},
		Warm:   true,
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	r := NewEngineRegistry(RegisteredEngine{
		Name:     "standby",
		Engine:   deadEngine(),
		Serves:   []string{"m"},
		Resource: "standby",
	}).WithResources(m)
	entries := r.ResourceEntries()
	if len(entries) != 1 || !entries[0].Warm {
		t.Errorf("resource entries should carry the warm flag: %+v", entries)
	}
}

func TestRegistryEnginesWithoutResourcesUnaffected(t *testing.T) {
	// No manager wired: plain engines behave exactly as before.
	r := NewEngineRegistry(RegisteredEngine{
		Name:   "default",
		Engine: deadEngine(),
		Probe:  primedProbe(t, []string{"llama-3.1-8b"}),
	})
	if got := r.Catalog(); len(got) != 1 || got[0].Name != "llama-3.1-8b" {
		t.Errorf("catalog: got %v", got)
	}
	if got := r.ResourceEntries(); got != nil {
		t.Errorf("resource entries without a manager: got %v want nil", got)
	}
}

func TestRegistryEngineBoundToUnwiredResourceIsFailClosed(t *testing.T) {
	// An engine bound to a resource with no manager wired must never be
	// advertised or selected.
	r := NewEngineRegistry(RegisteredEngine{
		Name:     "whisper",
		Engine:   deadEngine(),
		Serves:   []string{"whisper-large-v3-turbo"},
		Resource: "whisper",
	})
	if got := r.Catalog(); len(got) != 0 {
		t.Errorf("catalog: got %v want empty (fail-closed)", got)
	}
	if got := r.Select(""); got == nil || got.Resource != "whisper" {
		t.Errorf("fallback select: got %+v, want the held-back engine only as last resort", got)
	}
}

func TestSelectFallsBackToReadyEngineWhenFirstIsCold(t *testing.T) {
	m := registerResource(t, "cold-one", resource.StateCold)
	r := NewEngineRegistry(
		RegisteredEngine{Name: "cold", Engine: deadEngine(), Resource: "cold-one"},
		RegisteredEngine{Name: "hot", Engine: deadEngine(), Probe: primedProbe(t, []string{"llama"})},
	).WithResources(m)
	if got := r.Select(""); got.Name != "hot" {
		t.Errorf("fallback select: got %q want hot (first engine's resource is cold)", got.Name)
	}
}

func TestDaemonHeartbeatCarriesResources(t *testing.T) {
	router, err := mesh.NewRouter()
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	defer router.Close()
	addr := uniqueWorkerAddr(t)
	if err := router.Listen(addr, nil); err != nil {
		t.Fatalf("listen: %v", err)
	}

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"whisper-large-v3-turbo"}]}`))
	}))
	defer stub.Close()

	probe := primedProbe(t, []string{"whisper-large-v3-turbo"})
	m := resource.NewManager()
	if err := m.Register(context.Background(), resource.Config{
		Name:   "whisper",
		Driver: resource.Unmanaged{},
		Models: []string{"whisper-large-v3-turbo"},
	}); err != nil {
		t.Fatalf("register: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d, err := NewDaemon(addr, "node-res", "tok",
		NewEngineRegistry(RegisteredEngine{
			Name:     "whisper",
			Engine:   engine.NewProxyEngine(stub.URL + "/v1/chat/completions"),
			Probe:    probe,
			Resource: "whisper",
		}),
		WithResourceManager(m),
		WithHeartbeatInterval(100*time.Millisecond))
	if err != nil {
		t.Fatalf("new daemon: %v", err)
	}
	defer d.Close()
	go func() { _ = d.Run(ctx) }()

	msg, err := router.Recv()
	if err != nil {
		t.Fatalf("recv heartbeat: %v", err)
	}
	env, err := protocol.DecodeEnvelope(msg.Body)
	msg.Free()
	if err != nil {
		t.Fatalf("decode env: %v", err)
	}
	if env.ReqID != protocol.HeartbeatReqID {
		t.Fatalf("reqID: got %q want %q", env.ReqID, protocol.HeartbeatReqID)
	}
	var hb protocol.Heartbeat
	if err := json.Unmarshal(env.Payload, &hb); err != nil {
		t.Fatalf("decode heartbeat: %v", err)
	}
	// A daemon with no dispatched jobs reports idle — the warm-standby
	// pass's idleness probe.
	if !d.Idle() {
		t.Error("a daemon with no in-flight jobs should report idle")
	}
	if len(hb.Resources) != 1 {
		t.Fatalf("heartbeat resources: got %+v", hb.Resources)
	}
	re := hb.Resources[0]
	if re.Name != "whisper" || re.State != "ready" || re.Provider != "whisper" {
		t.Errorf("resource entry: got %+v", re)
	}
	if !slices.Equal(re.Models, []string{"whisper-large-v3-turbo"}) {
		t.Errorf("resource models: got %v", re.Models)
	}
	// The unmanaged resource's engine is ready, so its models are also in
	// the hot catalog.
	if len(hb.Catalog) != 1 || hb.Catalog[0].Name != "whisper-large-v3-turbo" {
		t.Errorf("catalog: got %+v", hb.Catalog)
	}
}
