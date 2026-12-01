package resource

import "context"

// Unmanaged is the driver for resources that are always running and outside
// the worker's lifecycle control: lifecycle operations are no-ops and Inspect
// always reports ready. It reproduces today's plain-engine behaviour exactly,
// so existing configurations need no changes.
type Unmanaged struct{}

// Activate implements Driver: nothing to do.
func (Unmanaged) Activate(ctx context.Context) error { return nil }

// Deactivate implements Driver: nothing to do — an unmanaged resource is not
// ours to stop.
func (Unmanaged) Deactivate(ctx context.Context) error { return nil }

// Inspect implements Driver: an unmanaged resource is assumed ready whenever
// it is configured.
func (Unmanaged) Inspect(ctx context.Context) (State, error) { return StateReady, nil }
