package resource

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
)

// waitForResourceState polls until the named resource reaches the wanted
// state (warm-ups run in goroutines).
func waitForResourceState(t *testing.T, m *Manager, name string, want State) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if state, _ := m.StateOf(name); state == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	state, _ := m.StateOf(name)
	t.Fatalf("resource %s never reached %s: stuck at %s", name, want, state)
}

func TestWarmStandbyActivatesWhenIdle(t *testing.T) {
	m := NewManager()
	if err := m.Register(context.Background(), Config{
		Name:   "standby",
		Driver: &fakeDriver{inspectState: StateCold},
		Warm:   true,
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	m.warmStandbys(context.Background(), true)
	waitForResourceState(t, m, "standby", StateReady)
}

func TestWarmStandbyDefersWhenBusy(t *testing.T) {
	m := NewManager()
	if err := m.Register(context.Background(), Config{
		Name:   "standby",
		Driver: &fakeDriver{inspectState: StateCold},
		Warm:   true,
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	m.warmStandbys(context.Background(), false)
	time.Sleep(30 * time.Millisecond)
	if state, _ := m.StateOf("standby"); state != StateCold {
		t.Errorf("warming must defer while the worker is busy: got %s want cold", state)
	}
}

func TestWarmStandbyIsNeverIdleEvicted(t *testing.T) {
	clk := clockwork.NewFakeClock()
	m := NewManagerWithClock(clk)
	if err := m.Register(context.Background(), Config{
		Name:           "standby",
		Driver:         &idleDriver{},
		Warm:           true,
		IdleEvictAfter: 10 * time.Millisecond, // would evict a plain resource
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := m.Activate(context.Background(), "standby"); err != nil {
		t.Fatalf("activate: %v", err)
	}
	// Idle far past the eviction threshold: warm standbys must survive it.
	clk.Advance(time.Minute)
	m.evictIdle(context.Background())
	if state, _ := m.StateOf("standby"); state != StateReady {
		t.Errorf("warm standby must not be idle-evicted: got %s want ready", state)
	}
}

func TestDemandActivationPreemptsWarmStandby(t *testing.T) {
	ctx := context.Background()
	m := NewManager()
	// a demands the host b keeps warm: mutually conflicting.
	if err := m.Register(ctx, Config{
		Name: "a", Driver: &blockingDriver{release: closedChan()}, ConflictsWith: []string{"b"},
	}); err != nil {
		t.Fatalf("register a: %v", err)
	}
	if err := m.Register(ctx, Config{
		Name: "b", Driver: &blockingDriver{release: closedChan()}, ConflictsWith: []string{"a"}, Warm: true,
	}); err != nil {
		t.Fatalf("register b: %v", err)
	}
	m.warmStandbys(ctx, true)
	waitForResourceState(t, m, "b", StateReady)

	// Demand for a preempts the idle standby instead of failing.
	if err := m.Activate(ctx, "a"); err != nil {
		t.Fatalf("demand activation over warm standby: %v", err)
	}
	if state, _ := m.StateOf("b"); state != StateCold {
		t.Errorf("preempted standby: got %s want cold", state)
	}
	if snap := m.Snapshot(); snap[1].Preemptions != 1 {
		t.Errorf("preemption counter: got %+v want b preempted once", snap)
	}

	// Once the demand subsides, the standby re-warms.
	if err := m.Deactivate(ctx, "a"); err != nil {
		t.Fatalf("deactivate a: %v", err)
	}
	m.warmStandbys(ctx, true)
	waitForResourceState(t, m, "b", StateReady)
}

func TestDemandActivationStillFailsOnActiveNonWarmConflict(t *testing.T) {
	ctx := context.Background()
	m := NewManager()
	if err := m.Register(ctx, Config{
		Name: "a", Driver: &blockingDriver{release: closedChan()}, ConflictsWith: []string{"b"},
	}); err != nil {
		t.Fatalf("register a: %v", err)
	}
	if err := m.Register(ctx, Config{
		Name: "b", Driver: &blockingDriver{release: closedChan()}, ConflictsWith: []string{"a"},
	}); err != nil {
		t.Fatalf("register b: %v", err)
	}
	if err := m.Activate(ctx, "b"); err != nil {
		t.Fatalf("activate b: %v", err)
	}
	if err := m.Activate(ctx, "a"); err == nil {
		t.Error("demand activation conflicting with a non-warm active resource must still fail fast")
	}
}

func TestWarmActivationFailureBacksOffThenRetries(t *testing.T) {
	ctx := context.Background()
	d := &fakeDriver{activateErr: errors.New("start exploded"), inspectState: StateCold}
	clk := clockwork.NewFakeClock()
	m := NewManagerWithClock(clk)
	if err := m.Register(ctx, Config{
		Name:           "standby",
		Driver:         d,
		Warm:           true,
		BackoffInitial: 20 * time.Millisecond,
		BackoffMax:     50 * time.Millisecond,
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	m.warmStandbys(ctx, true)
	waitForResourceState(t, m, "standby", StateBlocked)

	// While blocked inside the backoff window, later passes leave it alone
	// (no hammering) — walk the clock partway, not past, the window.
	m.warmStandbys(ctx, true)
	clk.Advance(10 * time.Millisecond)
	if state, _ := m.StateOf("standby"); state != StateBlocked {
		t.Errorf("blocked standby must stay blocked inside the backoff window: got %s", state)
	}

	// Backoff expiry demotes it to cold in the Run pass; the next warm-up
	// then succeeds once the underlying fault clears.
	d.activateErr = nil
	clk.Advance(time.Minute)
	m.mu.Lock()
	m.expireBackoff(m.res["standby"])
	m.mu.Unlock()
	m.warmStandbys(ctx, true)
	waitForResourceState(t, m, "standby", StateReady)
}

func TestConflictingWarmPairWarmsInRegistrationOrder(t *testing.T) {
	ctx := context.Background()
	m := NewManager()
	for _, name := range []string{"first", "second"} {
		if err := m.Register(ctx, Config{
			Name:      name,
			Driver:    &fakeDriver{inspectState: StateCold},
			Exclusive: true,
			Warm:      true,
		}); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
	}
	m.warmStandbys(ctx, true)
	waitForResourceState(t, m, "first", StateReady)
	time.Sleep(30 * time.Millisecond)
	if state, _ := m.StateOf("second"); state != StateCold {
		t.Errorf("the second conflicting standby must stay cold: got %s", state)
	}
}

func TestManagerIdleFallbackProbe(t *testing.T) {
	m := NewManager()
	if err := m.Register(context.Background(), Config{
		Name: "r", Driver: &blockingDriver{release: closedChan()},
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if !m.managerIdle() {
		t.Error("fresh manager should be idle")
	}
	if err := m.Activate(context.Background(), "r"); err != nil {
		t.Fatalf("activate: %v", err)
	}
	release, err := m.Acquire("r")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if m.managerIdle() {
		t.Error("manager with an in-flight request should not be idle")
	}
	release()
	if !m.managerIdle() {
		t.Error("manager after release should be idle")
	}
}
