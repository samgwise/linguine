// Package fleet defines the read-only view types shared between the router
// and the admin dashboard, so neither package needs to import the other.
package fleet

import "time"

// CatalogEntry is one model a node claims to serve right now, attributed to
// the provider (the worker's configured engine name) advertising it.
type CatalogEntry struct {
	Name     string
	Provider string
}

// ResourceView is one managed resource a node advertises: a service with a
// lifecycle that may or may not be running. State uses the worker's
// lifecycle vocabulary; Models lists the capabilities the resource claims
// regardless of state, so the dashboard can show demand-activatable models.
// Warm marks a keep-warm standby the worker keeps ready while idle.
// The counters are cumulative since the worker started.
type ResourceView struct {
	Name             string
	State            string
	Provider         string
	Models           []string
	Detail           string
	Warm             bool
	Activations      int
	Evictions        int
	Preemptions      int
	Failures         int
	LastActivationMs int64
	AvgActivationMs  int64
}

// NodeView is a public, read-only view of a connected worker for the admin
// dashboard. It carries the live telemetry the router's node registry holds
// in-memory.
type NodeView struct {
	ID string
	// Status is the router's rollup for display: online, stale, degraded, or
	// connecting (a rejected/unacknowledged connection attempt).
	Status string
	// ConnectionState is the worker's self-reported state (connecting/
	// registered/degraded); empty for claims and pre-ack workers.
	ConnectionState string
	// ClaimReason is set only for connection claims (rejected attempts):
	// auth_failed, inactive, or internal.
	ClaimReason    string
	ActiveModel    string
	Catalog        []CatalogEntry
	Resources      []ResourceView
	VRAMTotalMB    uint64
	VRAMFreeMB     uint64
	ActiveRequests int
	// QueuedTokens is the worker's outstanding generation-work estimate —
	// the raw material of the scheduler's WaitTime term.
	QueuedTokens int
	// MeasuredTPS is the node's average measured generation rate (tokens per
	// second across the models it has served), computed by the router from
	// the audit log. Zero until the first measured completion.
	MeasuredTPS   float64
	LastHeartbeat time.Time
}
