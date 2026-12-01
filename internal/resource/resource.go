// Package resource models worker-managed inference resources: named services
// with an explicit lifecycle (activate, deactivate, inspect) that own one or
// more engine endpoints. Separating resources from endpoints (the engine
// package) and capabilities (the model names engines claim) lets a worker
// advertise services that could run without keeping them resident, which the
// router then treats as demand-activatable capacity.
//
// The package lives on the worker side of the mesh: the router only ever
// sees lifecycle state summaries in heartbeats and never directs how a
// worker provisions its own resources.
package resource

// State is a managed resource's lifecycle state, as reported by its driver
// and tracked by the Manager. States form the transition graph:
//
//	cold -> starting -> ready -> draining -> stopping -> cold
//	starting/ready -> failed -> blocked -> cold (backoff elapsed)
type State string

const (
	// StateCold means the resource is configured but not running. It can be
	// activated on demand.
	StateCold State = "cold"
	// StateStarting means activation is under way (start command issued,
	// readiness not yet confirmed).
	StateStarting State = "starting"
	// StateReady means the resource is running and its readiness probe
	// passes; its engines are reachable and their models are hot.
	StateReady State = "ready"
	// StateDraining means the resource is being wound down: its engines
	// refuse new dispatches while in-flight requests finish.
	StateDraining State = "draining"
	// StateStopping means drain completed and the stop path is running.
	StateStopping State = "stopping"
	// StateBlocked means the resource failed recently and is in a backoff
	// window; activation attempts fast-fail until the window elapses.
	StateBlocked State = "blocked"
	// StateFailed means the last lifecycle operation failed. The detail
	// carried alongside the state explains why.
	StateFailed State = "failed"
)

// Ready reports whether the state means the resource's engines are currently
// reachable.
func (s State) Ready() bool { return s == StateReady }
