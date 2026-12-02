package resource

import (
	"context"
	"fmt"
	"log"
	"slices"
	"sync"
	"time"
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
	// ReadyTimeout bounds how long one dispatched request waits for the
	// resource to become ready. Zero means no per-request bound beyond the
	// caller's context.
	ReadyTimeout time.Duration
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
	// flight, when non-nil, is the lifecycle transition currently running
	// for this resource. Concurrent callers join it instead of starting a
	// second one — activation deduplication for cold resources.
	flight *flight
}

// flight tracks one in-flight lifecycle transition. Waiters block on done
// and read err after it closes (the close happens after err is set, so the
// channel close is the happens-before edge).
type flight struct {
	done chan struct{}
	err  error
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

// ReadyTimeout returns the per-request readiness wait configured for the
// resource, and whether the resource exists.
func (m *Manager) ReadyTimeout(name string) (time.Duration, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.res[name]
	if !ok {
		return 0, false
	}
	return r.cfg.ReadyTimeout, true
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

// setState records a transition, logging it so lifecycle changes are
// visible in the worker log. The Manager's mutex must be held.
func (m *Manager) setState(r *managed, to State, detail string) {
	if r.state == to && r.detail == detail {
		return
	}
	from := r.state
	r.state = to
	r.detail = detail
	log.Printf("[resource] %s: %s -> %s%s", r.cfg.Name, from, to, detailSuffix(detail))
}

func detailSuffix(detail string) string {
	if detail == "" {
		return ""
	}
	return " (" + detail + ")"
}

// Activate brings the named resource to ready, sharing a single activation
// across concurrent callers: requests arriving while an activation is under
// way join it rather than starting a second one. It is a no-op when the
// resource is already ready. A failure marks the resource failed with the
// error as detail; recovery is a later successful activation or inspection.
func (m *Manager) Activate(ctx context.Context, name string) error {
	m.mu.Lock()
	r, ok := m.res[name]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("resource: activate: unknown resource %q", name)
	}
	if f := r.flight; f != nil {
		m.mu.Unlock()
		return m.join(ctx, name, f)
	}
	switch r.state {
	case StateReady:
		m.mu.Unlock()
		return nil
	case StateStarting, StateStopping, StateDraining:
		m.mu.Unlock()
		return fmt.Errorf("resource: %s is %s; activation unavailable", name, r.state)
	case StateBlocked:
		detail := r.detail
		m.mu.Unlock()
		return fmt.Errorf("resource: %s is blocked after a failure: %s", name, detail)
	}
	// Cold or failed: start an activation flight.
	f := &flight{done: make(chan struct{})}
	r.flight = f
	m.setState(r, StateStarting, "")
	driver := r.cfg.Driver
	m.mu.Unlock()

	err := driver.Activate(ctx)

	m.mu.Lock()
	r.flight = nil
	if err != nil {
		m.setState(r, StateFailed, err.Error())
		f.err = fmt.Errorf("activate resource %q: %w", name, err)
	} else {
		m.setState(r, StateReady, "")
	}
	m.mu.Unlock()
	close(f.done)
	return f.err
}

// join waits for an in-flight transition and returns its result.
func (m *Manager) join(ctx context.Context, name string, f *flight) error {
	select {
	case <-f.done:
		return f.err
	case <-ctx.Done():
		return fmt.Errorf("resource: %s: waiting for transition: %w", name, ctx.Err())
	}
}

// Deactivate stops the named resource. It is a no-op when the resource is
// already cold. Draining (waiting out in-flight requests) arrives with the
// eviction work; this path serves explicit shutdown.
func (m *Manager) Deactivate(ctx context.Context, name string) error {
	m.mu.Lock()
	r, ok := m.res[name]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("resource: deactivate: unknown resource %q", name)
	}
	if f := r.flight; f != nil {
		m.mu.Unlock()
		return m.join(ctx, name, f)
	}
	switch r.state {
	case StateCold:
		m.mu.Unlock()
		return nil
	case StateReady:
		// Fall through to the stop path below.
	default:
		m.mu.Unlock()
		return fmt.Errorf("resource: %s is %s; deactivation unavailable", name, r.state)
	}
	f := &flight{done: make(chan struct{})}
	r.flight = f
	m.setState(r, StateStopping, "")
	driver := r.cfg.Driver
	m.mu.Unlock()

	err := driver.Deactivate(ctx)

	m.mu.Lock()
	r.flight = nil
	if err != nil {
		m.setState(r, StateFailed, err.Error())
		f.err = fmt.Errorf("deactivate resource %q: %w", name, err)
	} else {
		m.setState(r, StateCold, "")
	}
	m.mu.Unlock()
	close(f.done)
	return f.err
}

// Reconcile adopts the resource's actual state as reported by its driver,
// unless a lifecycle transition is under way. It backs startup adoption
// (an already-running service becomes ready) and the periodic inspection
// loop that catches out-of-band changes.
func (m *Manager) Reconcile(ctx context.Context, name string) {
	m.mu.Lock()
	r, ok := m.res[name]
	if !ok || r.flight != nil {
		m.mu.Unlock()
		return
	}
	driver := r.cfg.Driver
	wasReady := r.state == StateReady
	m.mu.Unlock()

	state, err := driver.Inspect(ctx)

	m.mu.Lock()
	defer m.mu.Unlock()
	if r.flight != nil {
		return // a transition started while we inspected
	}
	if err != nil {
		// An inspection failure must not clobber a good state: log it and
		// leave the state alone.
		log.Printf("[resource] %s: inspection failed: %v", name, err)
		return
	}
	if wasReady && state == StateCold && !hasStatusCommand(driver) {
		// A probe-only "cold" reading can be transient (a flapping probe
		// against a busy service); only demote a ready resource when the
		// driver has a Status command, whose non-zero exit is a positive
		// not-running signal.
		return
	}
	m.setState(r, state, "")
}

// hasStatusCommand reports whether the driver checks running-ness via a
// status command (rather than a readiness probe alone).
func hasStatusCommand(driver Driver) bool {
	e, ok := driver.(*Exec)
	return ok && len(e.cfg.Status) > 0
}

// ReconcileAll inspects every resource once.
func (m *Manager) ReconcileAll(ctx context.Context) {
	m.mu.Lock()
	names := slices.Clone(m.order)
	m.mu.Unlock()
	for _, name := range names {
		m.Reconcile(ctx, name)
	}
}

// Run inspects every resource on a ticker until ctx is cancelled. It is
// non-blocking; the first inspection happens immediately.
func (m *Manager) Run(ctx context.Context, interval time.Duration) {
	m.ReconcileAll(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.ReconcileAll(ctx)
		}
	}
}
