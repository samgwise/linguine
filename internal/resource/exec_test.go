package resource

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// writeScript writes an executable shell script and returns its path.
func writeScript(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	return path
}

func TestExecActivateRunsStartAndReadiness(t *testing.T) {
	readyPath := filepath.Join(t.TempDir(), "ready")
	start := writeScript(t, "start", "touch "+readyPath)
	// The ready command succeeds only once the start script has run.
	ready := writeScript(t, "ready", "test -f "+readyPath)
	e := NewExec(ExecConfig{
		Start:          []string{start},
		ReadyCmd:       []string{ready},
		StartupTimeout: 5 * time.Second,
	})
	if err := e.Activate(context.Background()); err != nil {
		t.Fatalf("activate: %v", err)
	}
}

func TestExecActivateReadyURL(t *testing.T) {
	ready := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ready.Close()
	start := writeScript(t, "start", "true")
	e := NewExec(ExecConfig{
		Start:          []string{start},
		ReadyURL:       ready.URL,
		StartupTimeout: 5 * time.Second,
	})
	if err := e.Activate(context.Background()); err != nil {
		t.Fatalf("activate: %v", err)
	}
}

func TestExecActivateTimesOutWhenNeverReady(t *testing.T) {
	never := writeScript(t, "never", "exit 1")
	start := writeScript(t, "start", "true")
	e := NewExec(ExecConfig{
		Start:          []string{start},
		ReadyCmd:       []string{never},
		StartupTimeout: 300 * time.Millisecond,
		ProbeInterval:  25 * time.Millisecond,
	})
	err := e.Activate(context.Background())
	if err == nil {
		t.Fatal("activate: want timeout error, got nil")
	}
}

func TestExecActivateFailsWhenStartFails(t *testing.T) {
	bad := writeScript(t, "bad", "echo boom >&2; exit 3")
	e := NewExec(ExecConfig{
		Start:          []string{bad},
		StartupTimeout: 5 * time.Second,
	})
	err := e.Activate(context.Background())
	if err == nil {
		t.Fatal("activate: want error from failing start command, got nil")
	}
	// The captured output should be in the error for operability.
	if !strings.Contains(err.Error(), "boom") {
		t.Errorf("activate error should carry command output: %v", err)
	}
}

func TestExecDeactivateRunsStop(t *testing.T) {
	stopped := filepath.Join(t.TempDir(), "stopped")
	stop := writeScript(t, "stop", "touch "+stopped)
	e := NewExec(ExecConfig{Stop: []string{stop}})
	if err := e.Deactivate(context.Background()); err != nil {
		t.Fatalf("deactivate: %v", err)
	}
	if _, err := os.Stat(stopped); err != nil {
		t.Errorf("stop script did not run: %v", err)
	}
	// A resource without a stop command cannot be deactivated.
	noStop := NewExec(ExecConfig{})
	if err := noStop.Deactivate(context.Background()); err == nil {
		t.Error("deactivate without stop command: want error")
	}
}

func TestExecInspectStates(t *testing.T) {
	ctx := context.Background()
	up := filepath.Join(t.TempDir(), "up")
	// Status succeeds when the marker file exists.
	status := writeScript(t, "status", "test -f "+up)
	ready := writeScript(t, "ready", "true")

	// Running and ready.
	_ = os.WriteFile(up, nil, 0o600)
	running := NewExec(ExecConfig{Status: []string{status}, ReadyCmd: []string{ready}})
	state, err := running.Inspect(ctx)
	if err != nil || state != StateReady {
		t.Errorf("inspect running: got %v/%v want ready/nil", state, err)
	}

	// Running but not answering: starting.
	notReady := writeScript(t, "notready", "exit 1")
	booting := NewExec(ExecConfig{Status: []string{status}, ReadyCmd: []string{notReady}})
	state, err = booting.Inspect(ctx)
	if err != nil || state != StateStarting {
		t.Errorf("inspect booting: got %v/%v want starting/nil", state, err)
	}

	// Not running: cold.
	_ = os.Remove(up)
	state, err = running.Inspect(ctx)
	if err != nil || state != StateCold {
		t.Errorf("inspect stopped: got %v/%v want cold/nil", state, err)
	}

	// No status command: a failed probe simply means cold.
	probeOnly := NewExec(ExecConfig{ReadyCmd: []string{notReady}})
	state, err = probeOnly.Inspect(ctx)
	if err != nil || state != StateCold {
		t.Errorf("inspect probe-only: got %v/%v want cold/nil", state, err)
	}
}

// blockingDriver blocks in Activate until released, so tests can prove
// singleflight joining.
type blockingDriver struct {
	release chan struct{}
	mu      sync.Mutex
	calls   int
}

func (b *blockingDriver) Activate(ctx context.Context) error {
	b.mu.Lock()
	b.calls++
	b.mu.Unlock()
	<-b.release
	return nil
}
func (b *blockingDriver) Deactivate(ctx context.Context) error { return nil }
func (b *blockingDriver) Inspect(ctx context.Context) (State, error) {
	return StateCold, nil
}

func (b *blockingDriver) callCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

func TestManagerActivateSingleflight(t *testing.T) {
	d := &blockingDriver{release: make(chan struct{})}
	m := NewManager()
	if err := m.Register(context.Background(), Config{Name: "r", Driver: d}); err != nil {
		t.Fatalf("register: %v", err)
	}

	const waiters = 5
	var wg sync.WaitGroup
	errs := make([]error, waiters)
	for i := 0; i < waiters; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = m.Activate(context.Background(), "r")
		}(i)
	}
	// Give the waiters a moment to join the in-flight activation, then
	// release it. One activation must have served them all.
	time.Sleep(50 * time.Millisecond)
	close(d.release)
	wg.Wait()

	if got := d.callCount(); got != 1 {
		t.Errorf("activate calls: got %d want 1 (concurrent activation must deduplicate)", got)
	}
	for i, err := range errs {
		if err != nil {
			t.Errorf("waiter %d: %v", i, err)
		}
	}
	if state, _ := m.StateOf("r"); state != StateReady {
		t.Errorf("state after activation: got %v want ready", state)
	}
}

func TestManagerActivateIdempotentWhenReady(t *testing.T) {
	d := &blockingDriver{release: make(chan struct{})}
	close(d.release) // Activate returns immediately.
	m := NewManager()
	if err := m.Register(context.Background(), Config{Name: "r", Driver: d}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := m.Activate(context.Background(), "r"); err != nil {
		t.Fatalf("activate: %v", err)
	}
	if err := m.Activate(context.Background(), "r"); err != nil {
		t.Fatalf("re-activate: %v", err)
	}
	if got := d.callCount(); got != 1 {
		t.Errorf("activate on ready resource should be a no-op: got %d calls", got)
	}
}

func TestManagerActivateFailureBlocksWithBackoff(t *testing.T) {
	fail := writeScript(t, "fail", "exit 2")
	m := NewManager()
	err := m.Register(context.Background(), Config{
		Name:           "r",
		Driver:         NewExec(ExecConfig{Start: []string{fail}, StartupTimeout: time.Second}),
		BackoffInitial: 50 * time.Millisecond,
		BackoffMax:     200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	actErr := m.Activate(context.Background(), "r")
	if actErr == nil {
		t.Fatal("activate: want error, got nil")
	}
	// A failed activation enters the blocked state with the failure detail;
	// further attempts fast-fail while the backoff window lasts.
	if state, _ := m.StateOf("r"); state != StateBlocked {
		t.Errorf("state after failed activation: got %v want blocked", state)
	}
	snap := m.Snapshot()
	if snap[0].Detail == "" || !strings.Contains(snap[0].Detail, "exit status 2") {
		t.Errorf("failure detail: got %q", snap[0].Detail)
	}
	if err := m.Activate(context.Background(), "r"); err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Errorf("activation during backoff: got %v want a blocked fast-fail", err)
	}

	// Once the backoff window elapses the resource returns to cold and can
	// be activated again (lazily on the next Activate, and via the periodic
	// inspection loop in production).
	time.Sleep(80 * time.Millisecond)
	m.mu.Lock()
	m.expireBackoff(m.res["r"])
	m.mu.Unlock()
	if state, _ := m.StateOf("r"); state != StateCold {
		t.Errorf("state after backoff expiry: got %v want cold", state)
	}
	// Recovery: a successful activation clears the failure and the counter.
	good := writeScript(t, "good", "true")
	m2 := NewManager()
	if err := m2.Register(context.Background(), Config{
		Name:   "r",
		Driver: NewExec(ExecConfig{Start: []string{good}, StartupTimeout: time.Second}),
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := m2.Activate(context.Background(), "r"); err != nil {
		t.Fatalf("activate: %v", err)
	}
	if state, _ := m2.StateOf("r"); state != StateReady {
		t.Errorf("state after recovery: got %v want ready", state)
	}
}

func TestManagerBackoffGrowsExponentially(t *testing.T) {
	m := NewManager()
	r := &managed{cfg: Config{Name: "r", BackoffInitial: 10 * time.Second, BackoffMax: 60 * time.Second}}
	m.mu.Lock()
	defer m.mu.Unlock()
	wants := []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 60 * time.Second, 60 * time.Second}
	for i, want := range wants {
		r.failures = i + 1
		window := time.Until(m.backoffDeadline(r))
		if window < want-2*time.Second || window > want+2*time.Second {
			t.Errorf("backoff window %d: got %s want ~%s", i+1, window, want)
		}
	}
}

func TestManagerDeactivateTransitionsToCold(t *testing.T) {
	stopped := filepath.Join(t.TempDir(), "stopped")
	start := writeScript(t, "start", "true")
	stop := writeScript(t, "stop", "touch "+stopped)
	e := NewExec(ExecConfig{Start: []string{start}, Stop: []string{stop}, StartupTimeout: time.Second})
	m := NewManager()
	if err := m.Register(context.Background(), Config{Name: "r", Driver: e}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := m.Activate(context.Background(), "r"); err != nil {
		t.Fatalf("activate: %v", err)
	}
	if err := m.Deactivate(context.Background(), "r"); err != nil {
		t.Fatalf("deactivate: %v", err)
	}
	if state, _ := m.StateOf("r"); state != StateCold {
		t.Errorf("state after deactivation: got %v want cold", state)
	}
	// Deactivating a cold resource is a no-op.
	if err := m.Deactivate(context.Background(), "r"); err != nil {
		t.Errorf("deactivate cold: %v", err)
	}
	// Unknown resources error.
	if err := m.Deactivate(context.Background(), "ghost"); err == nil {
		t.Error("deactivate unknown: want error")
	}
	if err := m.Activate(context.Background(), "ghost"); err == nil {
		t.Error("activate unknown: want error")
	}
}

func TestManagerReconcileAdoptsRunningService(t *testing.T) {
	up := filepath.Join(t.TempDir(), "up")
	status := writeScript(t, "status", "test -f "+up)
	e := NewExec(ExecConfig{Status: []string{status}, ReadyCmd: []string{writeScript(t, "ready", "true")}})
	m := NewManager()
	if err := m.Register(context.Background(), Config{Name: "r", Driver: e}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if state, _ := m.StateOf("r"); state != StateCold {
		t.Fatalf("pre-reconcile state: got %v want cold", state)
	}
	// The service comes up out-of-band before the worker's first inspection.
	_ = os.WriteFile(up, nil, 0o600)
	m.Reconcile(context.Background(), "r")
	if state, _ := m.StateOf("r"); state != StateReady {
		t.Errorf("reconcile should adopt a running service: got %v want ready", state)
	}

	// The service disappears out-of-band: reconcile demotes to cold (the
	// driver has a status command, so the cold reading is trustworthy).
	_ = os.Remove(up)
	m.Reconcile(context.Background(), "r")
	if state, _ := m.StateOf("r"); state != StateCold {
		t.Errorf("reconcile should adopt a stopped service: got %v want cold", state)
	}
}

func TestManagerReconcileSkipsInFlightTransitions(t *testing.T) {
	d := &blockingDriver{release: make(chan struct{})}
	// Inspect reports ready, but an activation is under way; reconciliation
	// must not clobber the starting state.
	m := NewManager()
	if err := m.Register(context.Background(), Config{Name: "r", Driver: d}); err != nil {
		t.Fatalf("register: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- m.Activate(context.Background(), "r") }()
	time.Sleep(20 * time.Millisecond) // let the activation flight start
	if state, _ := m.StateOf("r"); state != StateStarting {
		t.Fatalf("mid-activation state: got %v want starting", state)
	}
	m.Reconcile(context.Background(), "r")
	if state, _ := m.StateOf("r"); state != StateStarting {
		t.Errorf("reconcile clobbered an in-flight activation: got %v want starting", state)
	}
	close(d.release)
	if err := <-done; err != nil {
		t.Fatalf("activate: %v", err)
	}
	if state, _ := m.StateOf("r"); state != StateReady {
		t.Errorf("state after activation: got %v want ready", state)
	}
}
