package protocol

// Control reqIDs carried in the envelope header. HeartbeatReqID is used for
// worker→router heartbeat control messages, HeartbeatAckReqID for the
// router→worker reply, and AbortReqID for router→worker cancellation notices
// (payload: the reqID of the dispatch to abandon). None collides with a
// dispatch reqID because the router generates dispatch reqIDs as UUIDs.
const (
	HeartbeatReqID    = "hb"
	HeartbeatAckReqID = "hba"
	AbortReqID        = "abort"
)

// Connection states a worker self-reports in its heartbeat. Connecting means
// the worker is dialling/heartbeating but has not yet received a router ack;
// registered means an authenticated heartbeat has been acknowledged;
// degraded means acks used to arrive and have stopped (socket loss, router
// restart, or auth reversal) within the ack-timeout window.
const (
	ConnStateConnecting = "connecting"
	ConnStateRegistered = "registered"
	ConnStateDegraded   = "degraded"
)

// Ack rejection reasons carried in a HeartbeatAck.
const (
	AckReasonAuthFailed = "auth_failed" // token failed signature/claims verification
	AckReasonInactive   = "inactive"    // token valid but revoked or expired in the store
	AckReasonInternal   = "internal"    // router-side storage or enrolment lookup failure
)

// CatalogEntry is one model a worker claims to serve right now, attributed
// to the provider (the worker's configured engine name) advertising it.
type CatalogEntry struct {
	Name     string `json:"name"`
	Provider string `json:"provider"`
}

// ResourceEntry is one managed resource a worker advertises in its
// heartbeat: a service with a lifecycle that may or may not be running.
// State uses the worker's lifecycle vocabulary (cold, starting, ready,
// draining, stopping, blocked, failed); Models lists the capabilities the
// resource claims regardless of state, so the router can tell which models
// would become available by activating it; Detail carries a human-readable
// explanation (e.g. an activation failure reason). Warm marks a keep-warm
// standby the worker keeps ready while idle.
type ResourceEntry struct {
	Name     string   `json:"name"`
	State    string   `json:"state"`
	Provider string   `json:"provider,omitempty"`
	Models   []string `json:"models,omitempty"`
	Detail   string   `json:"detail,omitempty"`
	Warm     bool     `json:"warm,omitempty"`
	// VRAMMB is the resource's declared hardware requirement (vram_mb in
	// the worker config): the scheduler's VRAM-penalty term compares it
	// against the node's free VRAM. Advisory — never enforced.
	VRAMMB uint64 `json:"vram_mb,omitempty"`
	// Lifecycle counters since worker start, for the dashboard.
	Activations      int   `json:"activations,omitempty"`
	Evictions        int   `json:"evictions,omitempty"`
	Preemptions      int   `json:"preemptions,omitempty"`
	Failures         int   `json:"failures,omitempty"`
	LastActivationMs int64 `json:"last_activation_ms,omitempty"`
	// AvgActivationMs is the running average of recent activation durations
	// — the node's own estimate of its cold-start (swap) cost, for the
	// scheduler's cost term.
	AvgActivationMs int64 `json:"avg_activation_ms,omitempty"`
	// SwapPenaltyOverrideMs is the operator-configured swap cost for the
	// scheduler to prefer over the measured average when set (0 = unset).
	SwapPenaltyOverrideMs int64 `json:"swap_penalty_override_ms,omitempty"`
}

// Heartbeat is the control payload a worker sends to the router to announce
// itself, authenticate via its enrollment token, and refresh its liveness and
// load. The router verifies the EnrollmentToken (PASETO v4) and records the
// node along with the NNG pipe id it arrived on.
//
// Telemetry fields (Catalog, VRAM, ActiveRequests, QueuedTokens) are
// populated from Phase 1a/1b. The KV-cache fields (ActiveConversations,
// CachedTokens, PinnedSessions) are carried from Phase 1a but stay zero/nil
// until Phase 2 session affinity activates them.
type Heartbeat struct {
	NodeID          string          `json:"node_id"`
	EnrollmentToken string          `json:"enrollment_token"`
	ConnectionState string          `json:"connection_state,omitempty"`
	ActiveModel     string          `json:"active_model,omitempty"`
	Catalog         []CatalogEntry  `json:"catalog,omitempty"`
	Resources       []ResourceEntry `json:"resources,omitempty"`
	VRAMTotalMB     uint64          `json:"vram_total_mb,omitempty"`
	VRAMFreeMB      uint64          `json:"vram_free_mb,omitempty"`
	ActiveRequests  int             `json:"active_requests,omitempty"`
	// QueuedTokens is the worker's estimate of outstanding generation work:
	// the sum of in-flight dispatches' remaining-token estimates. The
	// scheduler's WaitTime term divides it by the node's measured throughput.
	QueuedTokens        int      `json:"queued_tokens,omitempty"`
	ActiveConversations int      `json:"active_conversations,omitempty"` // Phase 2: zero in 1a
	CachedTokens        int      `json:"cached_tokens,omitempty"`        // Phase 2: zero in 1a
	PinnedSessions      []string `json:"pinned_sessions,omitempty"`      // Phase 2: nil in 1a
}

// HeartbeatAck is the router's reply to a heartbeat, sent on the same pipe the
// heartbeat arrived on. OK true means the heartbeat authenticated and the node
// is registered (NodeID is the router-verified node name from the token's
// subject claim). OK false means the heartbeat was rejected: Reason is one of
// the AckReason* constants and Detail carries a human-readable explanation
// (never the token itself).
type HeartbeatAck struct {
	OK     bool   `json:"ok"`
	Reason string `json:"reason,omitempty"`
	Detail string `json:"detail,omitempty"`
	NodeID string `json:"node_id,omitempty"`
}
