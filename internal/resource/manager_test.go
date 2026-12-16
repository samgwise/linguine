package resource

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
)

// fakeDriver is a configurable Driver for tests.
type fakeDriver struct {
	activateErr   error
	deactivateErr error
	inspectState  State
	inspectErr    error
	// onActivate, when set, runs inside Activate before returning — a hook
	// for test timing, e.g. advancing the manager's fake clock mid-activation
	// so the measured activation duration is deterministic.
	onActivate func()
}

func (f *fakeDriver) Activate(ctx context.Context) error {
	if f.onActivate != nil {
		f.onActivate()
	}
	return f.activateErr
}
func (f *fakeDriver) Deactivate(ctx context.Context) error { return f.deactivateErr }
func (f *fakeDriver) Inspect(ctx context.Context) (State, error) {
	return f.inspectState, f.inspectErr
}

func TestUnmanagedDriverIsAlwaysReady(t *testing.T) {
	ctx := context.Background()
	var d Unmanaged
	if err := d.Activate(ctx); err != nil {
		t.Errorf("activate: got %v want nil", err)
	}
	if err := d.Deactivate(ctx); err != nil {
		t.Errorf("deactivate: got %v want nil", err)
	}
	state, err := d.Inspect(ctx)
	if err != nil || state != StateReady {
		t.Errorf("inspect: got %v/%v want ready/nil", state, err)
	}
}

func TestManagerRegistersUnmanagedReady(t *testing.T) {
	m := NewManager()
	err := m.Register(context.Background(), Config{
		Name:   "always-on",
		Driver: Unmanaged{},
		Models: []string{"llama-3.1-8b"},
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if !m.Ready("always-on") {
		t.Errorf("unmanaged resource should be ready immediately")
	}
	state, ok := m.StateOf("always-on")
	if !ok || state != StateReady {
		t.Errorf("state: got %v/%v want ready/true", state, ok)
	}
}

func TestManagerReadyIsFailClosedForUnknownNames(t *testing.T) {
	m := NewManager()
	if m.Ready("nope") {
		t.Errorf("unknown resource must not report ready")
	}
}

func TestManagerRegisterAdoptsInspectedState(t *testing.T) {
	m := NewManager()
	if err := m.Register(context.Background(), Config{
		Name:   "running-service",
		Driver: &fakeDriver{inspectState: StateReady},
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if state, _ := m.StateOf("running-service"); state != StateReady {
		t.Errorf("adopted state: got %v want ready", state)
	}
	// A service that is not running registers cold, not failed.
	if err := m.Register(context.Background(), Config{
		Name:   "stopped-service",
		Driver: &fakeDriver{inspectState: StateCold},
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if state, _ := m.StateOf("stopped-service"); state != StateCold {
		t.Errorf("unrunning service: got %v want cold", state)
	}
}

func TestManagerRegisterInspectFailureMarksFailed(t *testing.T) {
	m := NewManager()
	if err := m.Register(context.Background(), Config{
		Name:   "broken",
		Driver: &fakeDriver{inspectErr: errors.New("status command exploded")},
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	state, ok := m.StateOf("broken")
	if !ok || state != StateFailed {
		t.Errorf("state: got %v/%v want failed/true", state, ok)
	}
	snap := m.Snapshot()
	if len(snap) != 1 || snap[0].Detail == "" {
		t.Errorf("snapshot should carry the failure detail: %+v", snap)
	}
	if m.Ready("broken") {
		t.Errorf("failed resource must not be ready")
	}
}

func TestManagerRegisterRejectsInvalidConfigs(t *testing.T) {
	m := NewManager()
	if err := m.Register(context.Background(), Config{Name: "", Driver: Unmanaged{}}); err == nil {
		t.Errorf("empty name: want error")
	}
	if err := m.Register(context.Background(), Config{Name: "x"}); err == nil {
		t.Errorf("nil driver: want error")
	}
	if err := m.Register(context.Background(), Config{Name: "x", Driver: Unmanaged{}}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := m.Register(context.Background(), Config{Name: "x", Driver: Unmanaged{}}); err == nil {
		t.Errorf("duplicate name: want error")
	}
}

func TestActivationEwmaTracksAverageDuration(t *testing.T) {
	ctx := context.Background()
	clk := clockwork.NewFakeClock()
	m := NewManagerWithClock(clk)
	var step time.Duration
	// The driver walks the manager's fake clock during activation, so the
	// measured duration is exactly the step.
	d := &fakeDriver{inspectState: StateCold, onActivate: func() { clk.Advance(step) }}
	if err := m.Register(ctx, Config{Name: "r", Driver: d}); err != nil {
		t.Fatalf("register: %v", err)
	}

	// The first activation seeds the average with its own duration.
	step = 500 * time.Millisecond
	if err := m.Activate(ctx, "r"); err != nil {
		t.Fatalf("activate: %v", err)
	}
	snap := m.Snapshot()
	if snap[0].LastActivationMs != 500 || snap[0].AvgActivationMs != 500 {
		t.Errorf("first activation: last/avg %d/%d, want 500/500", snap[0].LastActivationMs, snap[0].AvgActivationMs)
	}

	// A faster second activation blends into the average: 0.7*500 + 0.3*250.
	step = 250 * time.Millisecond
	if err := m.Deactivate(ctx, "r"); err != nil {
		t.Fatalf("deactivate: %v", err)
	}
	if err := m.Activate(ctx, "r"); err != nil {
		t.Fatalf("activate: %v", err)
	}
	snap = m.Snapshot()
	if snap[0].LastActivationMs != 250 || snap[0].AvgActivationMs != 425 {
		t.Errorf("blended average: last/avg %d/%d, want 250/425", snap[0].LastActivationMs, snap[0].AvgActivationMs)
	}
}

func TestManagerSnapshotPreservesOrderAndClonesModels(t *testing.T) {
	m := NewManager()
	models := []string{"a", "b"}
	if err := m.Register(context.Background(), Config{Name: "r1", Driver: Unmanaged{}, Models: models}); err != nil {
		t.Fatalf("register r1: %v", err)
	}
	if err := m.Register(context.Background(), Config{Name: "r2", Driver: Unmanaged{}}); err != nil {
		t.Fatalf("register r2: %v", err)
	}
	snap := m.Snapshot()
	if len(snap) != 2 || snap[0].Name != "r1" || snap[1].Name != "r2" {
		t.Fatalf("snapshot order: %+v", snap)
	}
	// Mutating the returned models must not corrupt the manager's copy.
	snap[0].Models[0] = "mutated"
	if got := m.Snapshot()[0].Models[0]; got != "a" {
		t.Errorf("models not cloned: got %q want a", got)
	}
}
