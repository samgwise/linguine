package resource

import (
	"context"
	"fmt"
	"log"
	"slices"
	"sync"
)

// Config describes one managed resource at registration time.
type Config struct {
	// Name uniquely identifies the resource on this worker. It is the name
	// remote scheduling sees in heartbeats.
	Name string
	// Driver performs the lifecycle operations. A nil Driver is invalid.
	Driver Driver
	// Models lists the resource's static capability claims: model names its
	// engines serve once ready (the serves lists from configuration). Probed
	// claims are merged later by the caller that owns the probes.
	Models []string
}

// Entry is a snapshot of one resource's lifecycle state for heartbeat and
// display.
type Entry struct {
	Name   string
	State  State
	Models []string
	Detail string
}

// managed is the Manager's record for one registered resource.
type managed struct {
	cfg Config
	// state is guarded by Manager.mu.
	state State
	// detail explains the current state when it is failed or blocked.
	detail string
}

// Manager is the worker-side registry of configured resources. It owns each
// resource's lifecycle state and serialises transitions; the request-path
// activation machinery (singleflight, reservations, drain) grows on top of it
// in later milestones. A Manager is safe for concurrent use.
type Manager struct {
	mu    sync.Mutex
	res   map[string]*managed
	order []string
}

// NewManager returns an empty Manager.
func NewManager() *Manager {
	return &Manager{res: make(map[string]*managed)}
}

// Register adds a resource in its driver-inspected initial state: unmanaged
// resources register ready; for lifecycle drivers, Inspect adopts an
// already-running service (readiness is confirmed by the driver's own probe
// during Inspect) and otherwise leaves the resource cold.
func (m *Manager) Register(ctx context.Context, cfg Config) error {
	if cfg.Name == "" {
		return fmt.Errorf("resource: register: name is required")
	}
	if cfg.Driver == nil {
		return fmt.Errorf("resource: register %s: driver is required", cfg.Name)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.res[cfg.Name]; exists {
		return fmt.Errorf("resource: register: duplicate name %q", cfg.Name)
	}
	mgd := &managed{cfg: cfg, state: StateCold}
	// Inspect outside the lock would complicate duplicate suppression; the
	// call is in-process and fast (no probe loop here), so inspect under the
	// lock during setup.
	state, err := cfg.Driver.Inspect(ctx)
	if err != nil {
		// A failed initial inspection is not fatal: the resource starts cold
		// and the failure is noted for the dashboard.
		mgd.state = StateFailed
		mgd.detail = err.Error()
		log.Printf("[resource] %s: initial inspection failed: %v", cfg.Name, err)
	} else {
		mgd.state = state
	}
	m.res[cfg.Name] = mgd
	m.order = append(m.order, cfg.Name)
	return nil
}

// Ready reports whether the named resource's engines are currently reachable.
// An unknown name is never ready (fail-closed): engines linked to a resource
// the Manager does not know about must not be dialled.
func (m *Manager) Ready(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.res[name]
	return ok && r.state.Ready()
}

// StateOf returns the named resource's current state, and whether it exists.
func (m *Manager) StateOf(name string) (State, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.res[name]
	if !ok {
		return "", false
	}
	return r.state, true
}

// Snapshot returns every resource's current state in registration order, for
// heartbeats and the dashboard.
func (m *Manager) Snapshot() []Entry {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Entry, 0, len(m.order))
	for _, name := range m.order {
		r := m.res[name]
		models := slices.Clone(r.cfg.Models)
		out = append(out, Entry{
			Name:   name,
			State:  r.state,
			Models: models,
			Detail: r.detail,
		})
	}
	return out
}
