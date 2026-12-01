package resource

import "context"

// Driver is the lifecycle backend for one resource: how it is activated,
// deactivated, and inspected. Implementations stay deliberately small so new
// inference backends slot in without touching the Manager or anything
// router-side. Drivers only ever run operator-configured operations — they
// never receive instructions from the mesh.
type Driver interface {
	// Activate starts the resource. It must return once the start operation
	// has been issued (not necessarily ready); the Manager owns readiness
	// probing and timeouts.
	Activate(ctx context.Context) error
	// Deactivate stops the resource gracefully. Implementations should not
	// kill in-flight work; the Manager drains first.
	Deactivate(ctx context.Context) error
	// Inspect reports the resource's actual current state, used at startup
	// (adopting already-running services) and periodically to catch
	// out-of-band changes (e.g. a supervisor restarting the service).
	Inspect(ctx context.Context) (State, error)
}
