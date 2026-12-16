package resource

import (
	"context"
	"fmt"
	"log"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/jonboulle/clockwork"
)

// Defaults for lifecycle policies the operator has not configured, mirroring
// the config package's defaults so a programmatically built Manager (tests)
// behaves like a configured one.
const (
	defaultBackoffInitial = 10 * time.Second
	defaultBackoffMax     = 5 * time.Minute
)

// activationEwmaAlpha is how strongly one activation's duration pulls the
// running average (0.3 ≈ the last ~3 activations dominate). The average —
// not the most recent value — is the stable cold-start estimate the
// scheduler's swap-cost term wants: one activation off a cold page cache
// should not skew routing for hours.
const activationEwmaAlpha = 0.3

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
	// ShutdownTimeout bounds the drain-then-stop sequence on deactivation.
	ShutdownTimeout time.Duration
	// IdleEvictAfter evicts a ready resource once it has seen no requests
	// for this long. Zero disables eviction (the default).
	IdleEvictAfter time.Duration
	// MinResidency keeps a freshly activated resource resident for at least
	// this long before idle eviction may take it — anti-thrash policy.
	MinResidency time.Duration
	// Conflict policy: ConflictsWith names resources that must not be active
	// alongside this one; Exclusive conflicts with every other resource.
	ConflictsWith []string
	Exclusive     bool
	// Backoff policy for repeated activation failures: exponential from
	// BackoffInitial, capped at BackoffMax.
	BackoffInitial time.Duration
	BackoffMax     time.Duration
	// Warm marks the resource a keep-warm standby: the worker activates it
	// at start and whenever the worker is idle, it is never idle-evicted,
	// and a demand activation that conflicts with it preempts it. A no-op
	// for unmanaged resources (they are always ready).
	Warm bool
	// SwapPenaltyOverride is the operator's fixed estimate of this
	// resource's cold-start (swap) cost, for the scheduler's cost term.
	// When set it beats the measured activation average — an operator who
	// knows the workload (e.g. a model whose first activation is always
	// slow) can pin the cost the router plans around. Zero uses the
	// measurement.
	SwapPenaltyOverride time.Duration
	// VRAMMB is the resource's declared hardware requirement (advisory):
	// advertised in heartbeats so the router's VRAM-penalty term can prefer
	// nodes whose free VRAM fits the model. Never enforced against the host.
	VRAMMB uint64
}

// Entry is a snapshot of one resource's lifecycle state for heartbeat and
// display. The counters are cumulative since worker start.
type Entry struct {
	Name             string
	State            State
	Models           []string
	Detail           string
	Warm             bool
	Activations      int
	Evictions        int
	Preemptions      int
	Failures         int
	LastActivationMs int64
	// AvgActivationMs is the exponentially weighted average of recent
	// activation durations — the scheduler's estimate of this resource's
	// cold-start (swap) cost. Zero until the first activation completes.
	AvgActivationMs int64
	// SwapPenaltyOverrideMs mirrors the configured operator override (0 =
	// unset); carried to the scheduler alongside the measured average.
	SwapPenaltyOverrideMs int64
	// VRAMMB mirrors the resource's declared hardware requirement.
	VRAMMB uint64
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
	// inflight counts dispatched requests currently proxying through this
	// resource's engines. Deactivation drains it to zero before stopping.
	inflight int
	// lastUsed is the last time a request was acquired or released.
	lastUsed time.Time
	// readySince is when the resource most recently became ready.
	readySince time.Time
	// failures counts consecutive activation failures for backoff.
	failures int
	// backoffUntil is when a blocked resource may be tried again.
	backoffUntil time.Time
	// Lifecycle counters for observability, carried in heartbeats and the
	// dashboard: successful activations, evictions initiated by the idle
	// policy, preemptions of this warm standby by demand, failed
	// activations, the most recent activation duration, and its running
	// average (the scheduler's swap-cost estimate).
	activations       int
	evictions         int
	preemptions       int
	failedActivations int
	lastActivationMs  int64
	avgActivationMs   float64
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
	// clk drives every timing decision: tickers for the Run loop and the
	// drain poll, and the wall clock for idle/backoff/residency arithmetic.
	// Tests inject a fake clock and advance it, so lifecycle transitions are
	// deterministic instead of sleep-paced.
	clk clockwork.Clock
}

// NewManager returns an empty Manager on the real clock.
func NewManager() *Manager {
	return &Manager{res: make(map[string]*managed), clk: clockwork.NewRealClock()}
}

// NewManagerWithClock returns an empty Manager driven by the given clock —
// a clockwork.FakeClock in tests, advanced to walk tickers and deadlines
// without sleeping.
func NewManagerWithClock(clk clockwork.Clock) *Manager {
	return &Manager{res: make(map[string]*managed), clk: clk}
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

// InFlight returns the resource's current dispatched-request count, for
// observability and tests.
func (m *Manager) InFlight(name string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.res[name]
	if !ok {
		return 0
	}
	return r.inflight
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
			Name:                  name,
			State:                 r.state,
			Models:                models,
			Detail:                r.detail,
			Warm:                  r.cfg.Warm,
			Activations:           r.activations,
			Evictions:             r.evictions,
			Preemptions:           r.preemptions,
			Failures:              r.failedActivations,
			LastActivationMs:      r.lastActivationMs,
			AvgActivationMs:       int64(math.Round(r.avgActivationMs)),
			SwapPenaltyOverrideMs: r.cfg.SwapPenaltyOverride.Milliseconds(),
			VRAMMB:                r.cfg.VRAMMB,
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
// resource is already ready.
//
// The conflict policy is checked atomically under the manager lock: a
// resource that conflicts with one already active or activating fails fast
// with a meaningful error (a conflict reaching this point is a scheduling
// bug and is logged loudly). A failed activation backs off exponentially;
// while the backoff window lasts the resource is blocked and activation
// fast-fails.
func (m *Manager) Activate(ctx context.Context, name string) error {
	m.mu.Lock()
	r, ok := m.res[name]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("resource: activate: unknown resource %q", name)
	}
	m.expireBackoff(r)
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
		remaining := time.Until(r.backoffUntil).Round(time.Second)
		detail := r.detail
		m.mu.Unlock()
		return fmt.Errorf("resource: %s is blocked after a failure (retry in ~%s): %s", name, remaining, detail)
	}
	if clash := m.conflictingActive(r); clash != "" {
		// A warm standby yields to demand: an idle standby is preempted so
		// the demanded model can start. Demand always beats standby —
		// without this, a warm resource would make its conflicting models
		// unroutable. Other active resources keep the fail-fast rule.
		if !m.preemptibleWarm(clash) {
			m.mu.Unlock()
			log.Printf("[resource] %s: activation refused: conflicts with active resource %q (scheduling bug?)", name, clash)
			return fmt.Errorf("resource %q conflicts with active resource %q", name, clash)
		}
		m.mu.Unlock()
		log.Printf("[resource] %s: warm standby %q yields to demand activation", name, clash)
		m.mu.Lock()
		m.res[clash].preemptions++
		m.mu.Unlock()
		if err := m.Deactivate(ctx, clash); err != nil {
			return fmt.Errorf("resource %q needs the warm standby %q preempted, but it could not be stopped: %w", name, clash, err)
		}
		// Retry from the top: the standby is cold now, though another
		// conflicting resource may remain.
		return m.Activate(ctx, name)
	}
	// Cold or failed: start an activation flight.
	f := &flight{done: make(chan struct{})}
	r.flight = f
	m.setState(r, StateStarting, "")
	driver := r.cfg.Driver
	started := m.clk.Now()
	m.mu.Unlock()

	err := driver.Activate(ctx)

	m.mu.Lock()
	r.flight = nil
	if err != nil {
		r.failures++
		r.failedActivations++
		r.backoffUntil = m.backoffDeadline(r)
		m.setState(r, StateBlocked, fmt.Sprintf("backing off after activation failure: %v", err))
		f.err = fmt.Errorf("activate resource %q: %w", name, err)
	} else {
		r.failures = 0
		r.backoffUntil = time.Time{}
		now := m.clk.Now()
		r.readySince = now
		r.lastUsed = now
		r.activations++
		r.lastActivationMs = now.Sub(started).Milliseconds()
		r.avgActivationMs = activationEwma(r.avgActivationMs, r.lastActivationMs)
		m.setState(r, StateReady, "")
	}
	m.mu.Unlock()
	close(f.done)
	return f.err
}

// activationEwma blends one measured activation duration (ms) into the
// running average. The first activation seeds the average directly; after
// that each measurement pulls it by activationEwmaAlpha of the gap.
func activationEwma(prev float64, ms int64) float64 {
	if prev <= 0 {
		return float64(ms)
	}
	return prev + activationEwmaAlpha*(float64(ms)-prev)
}

// conflictingActive returns the name of a resource this one conflicts with
// that is currently active or activating. The Manager's mutex must be held.
func (m *Manager) conflictingActive(r *managed) string {
	for _, otherName := range m.order {
		if otherName == r.cfg.Name {
			continue
		}
		other := m.res[otherName]
		if !mutuallyExclusive(r, other) {
			continue
		}
		switch other.state {
		case StateReady, StateStarting, StateDraining:
			return otherName
		}
	}
	return ""
}

// mutuallyExclusive applies the conflict policy: explicit lists are
// symmetric, Exclusive conflicts with everything else.
func mutuallyExclusive(a, b *managed) bool {
	if a.cfg.Exclusive || b.cfg.Exclusive {
		return true
	}
	return slices.Contains(a.cfg.ConflictsWith, b.cfg.Name) || slices.Contains(b.cfg.ConflictsWith, a.cfg.Name)
}

// preemptibleWarm reports whether the named conflicting resource is an idle
// warm standby that demand may displace: warm-configured, ready, with no
// in-flight requests or running transition. The Manager's mutex must be held.
func (m *Manager) preemptibleWarm(name string) bool {
	other, ok := m.res[name]
	if !ok || !other.cfg.Warm {
		return false
	}
	return other.state == StateReady && other.inflight == 0 && other.flight == nil
}

// backoffDeadline computes the next retry time after a consecutive failure.
// The Manager's mutex must be held.
func (m *Manager) backoffDeadline(r *managed) time.Time {
	initial, max := r.cfg.BackoffInitial, r.cfg.BackoffMax
	if initial <= 0 {
		initial = defaultBackoffInitial
	}
	if max <= 0 {
		max = defaultBackoffMax
	}
	window := initial << uint(min(r.failures-1, 16))
	if window > max || window <= 0 {
		window = max
	}
	return m.clk.Now().Add(window)
}

// expireBackoff moves a blocked resource whose backoff window has elapsed
// back to cold so it can be tried (and advertised) again. The Manager's
// mutex must be held.
func (m *Manager) expireBackoff(r *managed) {
	if r.state != StateBlocked {
		return
	}
	if m.clk.Now().Before(r.backoffUntil) {
		return
	}
	m.setState(r, StateCold, "")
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

// Deactivate stops the named resource, draining first: it waits for the
// resource's in-flight requests to finish (bounded by the configured
// shutdown timeout) before running the stop path, so active inference is
// never interrupted mid-stream. A drain that cannot finish in time aborts
// the deactivation and leaves the resource ready. It is a no-op when the
// resource is already cold; a failed deactivation (stop command error) can
// be retried.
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
	case StateReady, StateFailed:
		// Fall through to the drain-then-stop path below. From failed, a
		// deactivation attempt is the recovery path (the service may still
		// be running after a previous stop failure).
	default:
		m.mu.Unlock()
		return fmt.Errorf("resource: %s is %s; deactivation unavailable", name, r.state)
	}
	f := &flight{done: make(chan struct{})}
	r.flight = f
	m.setState(r, StateDraining, fmt.Sprintf("%d in-flight", r.inflight))
	driver := r.cfg.Driver
	shutdownTimeout := r.cfg.ShutdownTimeout
	m.mu.Unlock()

	// Drain: wait for in-flight requests to finish, bounded by the shutdown
	// timeout. Timing out aborts the deactivation rather than killing
	// active inference.
	drainCtx := ctx
	if shutdownTimeout > 0 {
		var cancel context.CancelFunc
		drainCtx, cancel = context.WithTimeout(ctx, shutdownTimeout)
		defer cancel()
	}
	drainErr := m.awaitDrain(drainCtx, name)
	if drainErr == nil {
		m.mu.Lock()
		m.setState(r, StateStopping, "")
		m.mu.Unlock()
	}

	var stopErr error
	if drainErr == nil {
		stopErr = driver.Deactivate(ctx)
	}

	m.mu.Lock()
	r.flight = nil
	switch {
	case drainErr != nil:
		// Abort: leave the resource ready so traffic can resume.
		m.setState(r, StateReady, "")
		f.err = fmt.Errorf("drain resource %q: %w", name, drainErr)
	case stopErr != nil:
		m.setState(r, StateFailed, stopErr.Error())
		f.err = fmt.Errorf("deactivate resource %q: %w", name, stopErr)
	default:
		m.setState(r, StateCold, "")
	}
	m.mu.Unlock()
	close(f.done)
	return f.err
}

// awaitDrain blocks until the resource's in-flight count reaches zero or
// ctx is done.
func (m *Manager) awaitDrain(ctx context.Context, name string) error {
	ticker := m.clk.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		m.mu.Lock()
		r, ok := m.res[name]
		n := 0
		if ok {
			n = r.inflight
		}
		m.mu.Unlock()
		if !ok {
			return fmt.Errorf("resource vanished during drain")
		}
		if n == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%d request(s) still in-flight after shutdown timeout", n)
		case <-ticker.Chan():
		}
	}
}

// Acquire takes a dispatch slot on a ready resource, returning a release
// function the caller must defer. It fails fast when the resource is not
// accepting requests (draining, stopping, cold, blocked) so dispatches
// never proxy through a resource that is being wound down.
func (m *Manager) Acquire(name string) (func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.res[name]
	if !ok {
		return nil, fmt.Errorf("resource: acquire: unknown resource %q", name)
	}
	if r.state != StateReady {
		return nil, fmt.Errorf("resource %q is %s; not accepting requests", name, r.state)
	}
	r.inflight++
	r.lastUsed = m.clk.Now()
	release := func() {
		m.mu.Lock()
		r.inflight--
		r.lastUsed = m.clk.Now()
		m.mu.Unlock()
	}
	return release, nil
}

// evictIdle deactivates ready resources whose idle and residency policies
// allow it. Called from the inspection loop; each eviction runs in its own
// goroutine so one slow drain cannot stall the others. Warm standbys are
// never evicted: the operator's keep-warm intent outranks the idle policy.
func (m *Manager) evictIdle(ctx context.Context) {
	m.mu.Lock()
	now := m.clk.Now()
	type candidate struct {
		name      string
		idleAfter time.Duration
	}
	var due []candidate
	for _, name := range m.order {
		r := m.res[name]
		if r.state != StateReady || r.flight != nil || r.inflight > 0 {
			continue
		}
		if r.cfg.Warm || r.cfg.IdleEvictAfter <= 0 {
			continue
		}
		idle := now.Sub(r.lastUsed)
		if idle < r.cfg.IdleEvictAfter {
			continue
		}
		if now.Sub(r.readySince) < r.cfg.MinResidency {
			continue // anti-thrash: too freshly activated to evict
		}
		due = append(due, candidate{name: name, idleAfter: r.cfg.IdleEvictAfter})
	}
	m.mu.Unlock()
	for _, c := range due {
		log.Printf("[resource] %s: idle beyond %s, evicting", c.name, c.idleAfter)
		m.mu.Lock()
		m.res[c.name].evictions++
		m.mu.Unlock()
		go func(name string) {
			if err := m.Deactivate(ctx, name); err != nil {
				log.Printf("[resource] %s: eviction failed: %v", name, err)
			}
		}(c.name)
	}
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

// warmStandbys activates cold warm-configured resources when the worker is
// idle, so a standby is hot before the next request needs it. Called from
// the inspection loop after reconciliation and backoff expiry, so a blocked
// standby is retried only once its backoff window has elapsed. Conflicting
// resources are skipped quietly — the pass repeats next tick, and Activate
// still re-checks conflicts atomically. Each warm-up runs in its own
// goroutine; a warm-up that fails lands in the ordinary blocked/backoff
// flow. A standby waiting while a conflicting resource is active is not an
// error: that resource owns the host for now.
func (m *Manager) warmStandbys(ctx context.Context, workerIdle bool) {
	if !workerIdle {
		return
	}
	m.mu.Lock()
	var due []*managed
	for _, name := range m.order {
		r := m.res[name]
		if !r.cfg.Warm || r.state != StateCold || r.flight != nil {
			continue
		}
		if clash := m.conflictingActive(r); clash != "" {
			continue
		}
		// Reserve against earlier candidates of this pass so two
		// conflicting standbys warm in registration order rather than
		// racing each other's activations.
		reserved := false
		for _, d := range due {
			if mutuallyExclusive(r, d) {
				reserved = true
				break
			}
		}
		if reserved {
			continue
		}
		due = append(due, r)
	}
	m.mu.Unlock()
	for _, r := range due {
		name := r.cfg.Name
		go func() {
			if err := m.Activate(ctx, name); err != nil {
				log.Printf("[resource] %s: warm-up failed: %v", name, err)
			}
		}()
	}
}

// managerIdle is the fallback idleness probe when the worker supplies none:
// every resource is quiescent (no in-flight requests, no transitions).
// The Manager's mutex must not be held.
func (m *Manager) managerIdle() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, name := range m.order {
		r := m.res[name]
		if r.inflight > 0 || r.flight != nil {
			return false
		}
	}
	return true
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

// Run inspects every resource, expires elapsed backoffs, evicts idle
// resources and warms standbys on a ticker until ctx is cancelled. It is
// non-blocking; the first pass happens immediately.
//
// workerIdle, when non-nil, reports whether the whole worker is quiet —
// warming must not contend with a busy engine, and only the worker knows
// about traffic that bypasses these resources (a plain always-on engine).
// nil falls back to manager-internal idleness.
func (m *Manager) Run(ctx context.Context, interval time.Duration, workerIdle func() bool) {
	pass := func() {
		m.ReconcileAll(ctx)
		m.mu.Lock()
		for _, name := range m.order {
			m.expireBackoff(m.res[name])
		}
		m.mu.Unlock()
		m.evictIdle(ctx)
		idle := m.managerIdle()
		if workerIdle != nil {
			idle = workerIdle()
		}
		m.warmStandbys(ctx, idle)
	}
	pass()
	ticker := m.clk.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.Chan():
			pass()
		}
	}
}
