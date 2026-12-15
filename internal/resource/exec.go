package resource

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"time"
)

// Probe defaults for exec-driven resources.
const (
	defaultProbeInterval = 250 * time.Millisecond
	defaultProbeTimeout  = 2 * time.Second
)

// maxCommandOutput caps captured command output in error messages so a
// chatty script cannot flood the worker log.
const maxCommandOutput = 512

// pipeCloseDelay bounds the wait for captured-output pipes to close after a
// lifecycle command has exited. On Windows a start command that launches a
// long-lived server (Start-Process, nohup-style) hands the pipe write ends
// down to the server process, which holds them for its whole life; without
// this bound the start command would never be seen to finish even though
// the script itself exited promptly.
const pipeCloseDelay = 5 * time.Second

// ExecConfig is the operator-configured lifecycle for an exec-driven
// resource. All commands are fixed argv arrays executed without a shell and
// never templated from request data: the mesh can only ever trigger the
// operations an operator has written down. Start (required) and Stop should
// return promptly — daemonising is the unit's or script's job; readiness is
// confirmed separately via ReadyURL (GET until 2xx) or ReadyCmd (exit 0).
type ExecConfig struct {
	Start  []string
	Stop   []string
	Status []string
	// Readiness: exactly one of ReadyURL / ReadyCmd in practice; empty means
	// a successful start is treated as ready.
	ReadyURL string
	ReadyCmd []string
	// StartupTimeout bounds the whole activation: the start command plus the
	// readiness wait.
	StartupTimeout time.Duration
	// ProbeInterval and ProbeTimeout tune the readiness poll; zero selects
	// the defaults.
	ProbeInterval time.Duration
	ProbeTimeout  time.Duration
}

// Exec drives a resource through operator-configured commands, covering
// systemd units, Docker containers, standalone processes and custom
// provisioning scripts without dedicated integrations. It implements Driver.
type Exec struct {
	cfg    ExecConfig
	client *http.Client
}

// NewExec builds an Exec driver.
func NewExec(cfg ExecConfig) *Exec {
	if cfg.ProbeInterval <= 0 {
		cfg.ProbeInterval = defaultProbeInterval
	}
	if cfg.ProbeTimeout <= 0 {
		cfg.ProbeTimeout = defaultProbeTimeout
	}
	return &Exec{
		cfg:    cfg,
		client: &http.Client{Timeout: cfg.ProbeTimeout},
	}
}

// Activate starts the resource and waits for readiness within the startup
// timeout. The start command must return once the service is launched.
func (e *Exec) Activate(ctx context.Context) error {
	if len(e.cfg.Start) == 0 {
		return fmt.Errorf("resource: exec: no start command configured")
	}
	// The startup budget covers the start command and the readiness wait;
	// a script that hangs fails activation rather than hanging the worker.
	startCtx, cancel := context.WithTimeout(ctx, e.cfg.StartupTimeout)
	defer cancel()
	if err := e.run(startCtx, e.cfg.Start, "start"); err != nil {
		return err
	}
	return e.awaitReady(startCtx)
}

// Deactivate stops the resource. A resource without a stop command cannot be
// deactivated (its config should set idle_evict_after = 0).
func (e *Exec) Deactivate(ctx context.Context) error {
	if len(e.cfg.Stop) == 0 {
		return fmt.Errorf("resource: exec: no stop command configured; resource cannot be deactivated")
	}
	return e.run(ctx, e.cfg.Stop, "stop")
}

// Inspect reports the resource's actual state without starting or stopping
// it. When a Status command is configured its exit code says whether the
// service is running at all; readiness is then confirmed with the probe. A
// service that is running but not yet answering is reported as starting so a
// caller can wait; without a Status command a failed probe simply means cold.
func (e *Exec) Inspect(ctx context.Context) (State, error) {
	statusKnown := len(e.cfg.Status) > 0
	if statusKnown {
		if err := e.run(ctx, e.cfg.Status, "status"); err != nil {
			// A non-zero status means the service is not running; the
			// command's output is not interesting here.
			return StateCold, nil
		}
	}
	if err := e.probeOnce(ctx); err == nil {
		return StateReady, nil
	}
	if statusKnown {
		return StateStarting, nil
	}
	return StateCold, nil
}

// awaitReady polls the readiness probe until it passes or ctx is done.
func (e *Exec) awaitReady(ctx context.Context) error {
	if len(e.cfg.ReadyCmd) == 0 && e.cfg.ReadyURL == "" {
		return nil // no probe configured: a successful start is readiness
	}
	ticker := time.NewTicker(e.cfg.ProbeInterval)
	defer ticker.Stop()
	for {
		if err := e.probeOnce(ctx); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("resource: exec: readiness not confirmed within startup timeout: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// probeOnce performs one readiness check: the ready command's exit status,
// or a GET against the ready URL.
func (e *Exec) probeOnce(ctx context.Context) error {
	if len(e.cfg.ReadyCmd) > 0 {
		return e.run(ctx, e.cfg.ReadyCmd, "ready")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.cfg.ReadyURL, nil)
	if err != nil {
		return fmt.Errorf("resource: exec: build readiness request: %w", err)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return fmt.Errorf("resource: exec: readiness probe: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("resource: exec: readiness probe returned status %d", resp.StatusCode)
	}
	return nil
}

// run executes one lifecycle command and wraps failures with its role and
// the captured output.
func (e *Exec) run(ctx context.Context, argv []string, role string) error {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	// A backgrounded server outliving the command inherits the output
	// pipes and never closes them; give up on the tail of the output once
	// the command itself has exited (see pipeCloseDelay).
	cmd.WaitDelay = pipeCloseDelay
	out, err := cmd.CombinedOutput()
	// WaitDelay firing after a clean exit is not a command failure: the
	// server deliberately outlives the script that launched it, and the
	// command's own exit status is the verdict.
	if err != nil && errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState.Success() {
		err = nil
	}
	if err != nil {
		return fmt.Errorf("resource: exec: %s command failed: %w (output: %s)", role, err, truncateOutput(out))
	}
	return nil
}

// truncateOutput trims captured command output for error messages.
func truncateOutput(out []byte) string {
	if len(out) > maxCommandOutput {
		return string(out[:maxCommandOutput]) + "…"
	}
	return string(out)
}
