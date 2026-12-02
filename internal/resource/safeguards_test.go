package resource

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestManagerConflictPolicy(t *testing.T) {
	m := NewManager()
	if err := m.Register(context.Background(), Config{
		Name: "a", Driver: &blockingDriver{release: closedChan()}, ConflictsWith: []string{"b"},
	}); err != nil {
		t.Fatalf("register a: %v", err)
	}
	if err := m.Register(context.Background(), Config{
		Name: "b", Driver: &blockingDriver{release: closedChan()}, ConflictsWith: []string{"a"},
	}); err != nil {
		t.Fatalf("register b: %v", err)
	}
	if err := m.Activate(context.Background(), "a"); err != nil {
		t.Fatalf("activate a: %v", err)
	}
	// Conflicting activation is refused fast with a meaningful error.
	err := m.Activate(context.Background(), "b")
	if err == nil || !strings.Contains(err.Error(), "conflicts with active resource") {
		t.Errorf("conflicting activation: got %v, want a conflict error", err)
	}
	// Deactivating A frees B.
	if err := m.Deactivate(context.Background(), "a"); err != nil {
		t.Fatalf("deactivate a: %v", err)
	}
	if err := m.Activate(context.Background(), "b"); err != nil {
		t.Errorf("activate b after a stopped: %v", err)
	}
}

func TestManagerExclusivePolicy(t *testing.T) {
	m := NewManager()
	for name := range map[string]bool{"a": true, "b": true, "c": true} {
		cfg := Config{Name: name, Driver: &blockingDriver{release: closedChan()}}
		if name == "a" {
			cfg.Exclusive = true
		}
		if err := m.Register(context.Background(), cfg); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
	}
	if err := m.Activate(context.Background(), "a"); err != nil {
		t.Fatalf("activate exclusive a: %v", err)
	}
	for _, other := range []string{"b", "c"} {
		if err := m.Activate(context.Background(), other); err == nil {
			t.Errorf("activate %s while exclusive a is ready: want conflict error", other)
		}
	}
	// Conflicts also block while the other activation is in flight.
	m2 := NewManager()
	inFlight := &blockingDriver{release: make(chan struct{})}
	plain := &blockingDriver{release: closedChan()}
	if err := m2.Register(context.Background(), Config{Name: "x", Driver: inFlight}); err != nil {
		t.Fatalf("register x: %v", err)
	}
	if err := m2.Register(context.Background(), Config{Name: "y", Driver: plain, ConflictsWith: []string{"x"}}); err != nil {
		t.Fatalf("register y: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- m2.Activate(context.Background(), "x") }()
	time.Sleep(20 * time.Millisecond) // x is now starting
	if err := m2.Activate(context.Background(), "y"); err == nil {
		t.Error("activate y while x is starting: want conflict error (reservation covers activation)")
	}
	close(inFlight.release)
	if err := <-done; err != nil {
		t.Fatalf("activate x: %v", err)
	}
}

func closedChan() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

func TestManagerDeactivateDrainsInFlightRequests(t *testing.T) {
	d := &blockingDriver{release: closedChan()}
	m := NewManager()
	if err := m.Register(context.Background(), Config{
		Name: "r", Driver: d, ShutdownTimeout: 5 * time.Second,
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := m.Activate(context.Background(), "r"); err != nil {
		t.Fatalf("activate: %v", err)
	}
	release, err := m.Acquire("r")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}

	// Deactivation must wait for the in-flight request.
	done := make(chan error, 1)
	go func() { done <- m.Deactivate(context.Background(), "r") }()
	time.Sleep(50 * time.Millisecond)
	if state, _ := m.StateOf("r"); state != StateDraining {
		t.Errorf("state while draining: got %v want draining", state)
	}
	// New dispatches are refused while draining.
	if _, err := m.Acquire("r"); err == nil {
		t.Error("acquire while draining: want error")
	}
	release() // request finishes
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("deactivate: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("deactivate did not complete after release")
	}
	if state, _ := m.StateOf("r"); state != StateCold {
		t.Errorf("state after drained deactivation: got %v want cold", state)
	}
}

func TestManagerDrainTimeoutAbortsDeactivation(t *testing.T) {
	d := &blockingDriver{release: closedChan()}
	m := NewManager()
	if err := m.Register(context.Background(), Config{
		Name: "r", Driver: d, ShutdownTimeout: 100 * time.Millisecond,
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := m.Activate(context.Background(), "r"); err != nil {
		t.Fatalf("activate: %v", err)
	}
	release, err := m.Acquire("r")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer release()
	// The in-flight request never finishes inside the shutdown window, so
	// the deactivation aborts instead of killing it.
	err = m.Deactivate(context.Background(), "r")
	if err == nil || !strings.Contains(err.Error(), "drain") {
		t.Errorf("deactivate with stuck request: got %v, want a drain timeout error", err)
	}
	if state, _ := m.StateOf("r"); state != StateReady {
		t.Errorf("state after aborted deactivation: got %v want ready (traffic resumes)", state)
	}
}

func TestManagerAcquireFailsWhenNotReady(t *testing.T) {
	m := NewManager()
	if err := m.Register(context.Background(), Config{Name: "r", Driver: &blockingDriver{release: closedChan()}}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := m.Acquire("r"); err == nil {
		t.Error("acquire on cold resource: want error")
	}
}

// idleDriver tracks deactivations so eviction tests can count them.
type idleDriver struct {
	mu            sync.Mutex
	ready         bool
	deactivations int
}

func (d *idleDriver) Activate(ctx context.Context) error {
	d.mu.Lock()
	d.ready = true
	d.mu.Unlock()
	return nil
}
func (d *idleDriver) Deactivate(ctx context.Context) error {
	d.mu.Lock()
	d.ready = false
	d.deactivations++
	d.mu.Unlock()
	return nil
}
func (d *idleDriver) Inspect(ctx context.Context) (State, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ready {
		return StateReady, nil
	}
	return StateCold, nil
}

func TestManagerIdleEviction(t *testing.T) {
	d := &idleDriver{}
	m := NewManager()
	if err := m.Register(context.Background(), Config{
		Name:           "r",
		Driver:         d,
		IdleEvictAfter: 30 * time.Millisecond,
		MinResidency:   0,
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := m.Activate(context.Background(), "r"); err != nil {
		t.Fatalf("activate: %v", err)
	}
	// Not yet idle: eviction must leave it alone.
	m.evictIdle(context.Background())
	time.Sleep(10 * time.Millisecond)
	if state, _ := m.StateOf("r"); state != StateReady {
		t.Fatalf("state after premature eviction pass: got %v want ready", state)
	}
	// Idle past the threshold: the eviction pass deactivates it.
	time.Sleep(40 * time.Millisecond)
	m.evictIdle(context.Background())
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if state, _ := m.StateOf("r"); state == StateCold {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if state, _ := m.StateOf("r"); state != StateCold {
		t.Errorf("state after idle eviction: got %v want cold", state)
	}
	if d.deactivationCount() != 1 {
		t.Errorf("deactivations: got %d want 1", d.deactivationCount())
	}
}

func (d *idleDriver) deactivationCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.deactivations
}

func TestManagerMinResidencyBlocksEviction(t *testing.T) {
	d := &idleDriver{}
	m := NewManager()
	if err := m.Register(context.Background(), Config{
		Name:           "r",
		Driver:         d,
		IdleEvictAfter: 10 * time.Millisecond,
		MinResidency:   time.Hour,
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := m.Activate(context.Background(), "r"); err != nil {
		t.Fatalf("activate: %v", err)
	}
	time.Sleep(30 * time.Millisecond) // idle long enough, resident too briefly
	m.evictIdle(context.Background())
	time.Sleep(50 * time.Millisecond)
	if state, _ := m.StateOf("r"); state != StateReady {
		t.Errorf("min_residency should block eviction: got %v want ready", state)
	}
}

func TestManagerDeactivateRetryAfterStopFailure(t *testing.T) {
	// A stop failure marks the resource failed; retrying deactivation is
	// the recovery path and succeeds once the stop command works.
	d := &toggleStopDriver{blockingDriver: blockingDriver{release: closedChan()}, fail: true}
	m := NewManager()
	if err := m.Register(context.Background(), Config{Name: "r", Driver: d}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := m.Activate(context.Background(), "r"); err != nil {
		t.Fatalf("activate: %v", err)
	}
	if err := m.Deactivate(context.Background(), "r"); err == nil {
		t.Fatal("deactivate with failing stop: want error")
	}
	if state, _ := m.StateOf("r"); state != StateFailed {
		t.Errorf("state after stop failure: got %v want failed", state)
	}
	d.setFail(false)
	if err := m.Deactivate(context.Background(), "r"); err != nil {
		t.Errorf("deactivate retry: %v", err)
	}
	if state, _ := m.StateOf("r"); state != StateCold {
		t.Errorf("state after retried deactivation: got %v want cold", state)
	}
}

// toggleStopDriver fails Deactivate on demand.
type toggleStopDriver struct {
	blockingDriver
	mu   sync.Mutex
	fail bool
}

func (d *toggleStopDriver) setFail(fail bool) {
	d.mu.Lock()
	d.fail = fail
	d.mu.Unlock()
}

func (d *toggleStopDriver) Deactivate(ctx context.Context) error {
	d.mu.Lock()
	fail := d.fail
	d.mu.Unlock()
	if fail {
		return errors.New("stop command exploded")
	}
	return nil
}
