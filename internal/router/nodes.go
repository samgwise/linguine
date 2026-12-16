package router

import (
	"database/sql"
	"fmt"
	"log"
	"slices"
	"sync"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/samgw/linguine/internal/fleet"
	"github.com/samgw/linguine/internal/mesh"
	"github.com/samgw/linguine/internal/protocol"
)

// nodeEntry is a connected worker's last-known state. Volatile telemetry
// fields (VRAM, TPS, active_requests) live in-memory only; active_model and
// last_heartbeat persist to the nodes table so the dashboard has last-known
// state after a router restart.
type nodeEntry struct {
	id      string
	tokenID string
	pipe    mesh.PipeID
	// connectionState is the worker's self-reported state from its latest
	// heartbeat (connecting/registered/degraded; empty from older workers).
	connectionState string
	activeModel     string
	catalog         []protocol.CatalogEntry
	// resources is the worker's managed-resource advertisement from its
	// latest heartbeat: lifecycle state and claimed capabilities per
	// resource. Volatile telemetry — in-memory only.
	resources []protocol.ResourceEntry

	// Volatile telemetry — in-memory only.
	vramTotalMB    uint64
	vramFreeMB     uint64
	activeRequests int
	queuedTokens   int // the worker's outstanding generation-work estimate

	lastSeen      time.Time
	syncedCatalog []protocol.CatalogEntry // last catalog written to node_model_catalogs
}

// claimEntry is a rejected-but-persisting connection attempt: a worker whose
// heartbeats are being refused (bad token, revoked enrollment, router-side
// lookup failure). Claims are in-memory only — this is unauthenticated,
// worker-supplied data and must never reach SQLite — and expire shortly
// after the worker stops knocking so the dashboard doesn't fill with ghosts.
type claimEntry struct {
	nodeID      string
	pipe        mesh.PipeID
	reason      string
	detail      string
	lastAttempt time.Time
}

const (
	claimMaxEntries = 64 // cap against a flood of bogus claims
	claimExpiry     = 60 * time.Second
)

// nodeRegistry tracks online workers by node id and NNG pipe, plus a
// side-table of unauthenticated connection attempts (claims). Model-targeted
// selection is the §3 cost-aware scorer (minimum estimated cost: queue wait
// plus swap and VRAM penalties, tie-break by insertion order); untargeted
// requests fall back to plain least-connections.
type nodeRegistry struct {
	mu         sync.Mutex
	byID       map[string]*nodeEntry
	byPipe     map[mesh.PipeID]*nodeEntry
	order      []string
	claims     map[string]*claimEntry
	staleAfter time.Duration
	db         *sql.DB
	// stats is the measured per-node+model throughput feeding the scorer's
	// WaitTime term (successful completions, EMA-smoothed).
	stats *modelStats
	// sched carries the scorer's configured knobs (default throughput,
	// VRAM penalty, session replay costs).
	sched schedulingSettings
	// clk drives every staleness and expiry comparison: heartbeat freshness,
	// claim expiry, the offline sweeper, and model listing. Tests inject a
	// clockwork.FakeClock and advance it, so staleness transitions are
	// deterministic instead of sleep-paced.
	clk clockwork.Clock
}

// newNodeRegistryWithClock builds the registry on the given clock — the real
// clock in production, a clockwork.FakeClock in tests (advanced to walk
// staleness windows deterministically) — with the scorer's configured knobs
// (zero values apply the package defaults).
func newNodeRegistryWithClock(clk clockwork.Clock, staleAfter time.Duration, db *sql.DB, sched schedulingSettings) *nodeRegistry {
	return &nodeRegistry{
		byID:       make(map[string]*nodeEntry),
		byPipe:     make(map[mesh.PipeID]*nodeEntry),
		claims:     make(map[string]*claimEntry),
		staleAfter: staleAfter,
		db:         db,
		stats:      newModelStats(sched.defaultTps),
		sched:      sched,
		clk:        clk,
	}
}

// replayFor returns the model's session replay-cost estimate: the per-model
// override when configured, otherwise the default.
func (r *nodeRegistry) replayFor(model string) time.Duration {
	if c, ok := r.sched.replayCosts[model]; ok {
		return c
	}
	return r.sched.replayCost
}

// recordClaim notes a rejected heartbeat so operators can see a worker that
// is trying (and failing) to connect. Claims expire silently; a worker whose
// enrollment succeeds later simply disappears from the claims view when it
// registers as a node.
func (r *nodeRegistry) recordClaim(nodeID, reason, detail string, pipe mesh.PipeID) {
	if nodeID == "" {
		return // nothing identifiable to claim under
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Expire stale claims opportunistically, then evict the oldest if the
	// table is full (a flood of bogus node names must not grow it).
	now := r.clk.Now()
	for id, c := range r.claims {
		if now.Sub(c.lastAttempt) > claimExpiry {
			delete(r.claims, id)
		}
	}
	if _, exists := r.claims[nodeID]; !exists && len(r.claims) >= claimMaxEntries {
		oldestID := ""
		var oldest time.Time
		for id, c := range r.claims {
			if oldestID == "" || c.lastAttempt.Before(oldest) {
				oldestID, oldest = id, c.lastAttempt
			}
		}
		delete(r.claims, oldestID)
	}
	r.claims[nodeID] = &claimEntry{
		nodeID:      nodeID,
		pipe:        pipe,
		reason:      reason,
		detail:      detail,
		lastAttempt: now,
	}
}

// ClaimsSnapshot returns the current connection claims for the dashboard.
func (r *nodeRegistry) ClaimsSnapshot() []claimEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.clk.Now()
	out := make([]claimEntry, 0, len(r.claims))
	for _, c := range r.claims {
		if now.Sub(c.lastAttempt) <= claimExpiry {
			out = append(out, *c)
		}
	}
	return out
}

// upsert inserts or refreshes a node, keeping the id<->pipe mappings in sync,
// then persists active_model + last_heartbeat to the nodes table and syncs the
// model catalog. Heartbeat persist is synchronous: heartbeats are infrequent
// (every few seconds) and SQLite WAL handles the write rate easily for a
// small fleet; the /v1 hot path (audit logging) is what must stay async.
func (r *nodeRegistry) upsert(e *nodeEntry) {
	r.mu.Lock()
	// A successful registration retires any outstanding claim for this node.
	delete(r.claims, e.id)
	// If a pipe is now used by a different node id, retire the old id.
	if old, ok := r.byPipe[e.pipe]; ok && old.id != e.id {
		delete(r.byID, old.id)
		r.order = removeString(r.order, old.id)
	}
	if existing, exists := r.byID[e.id]; exists {
		// Preserve the last-synced catalog so we only rewrite the catalog
		// table when it actually changes, not on every heartbeat.
		e.syncedCatalog = existing.syncedCatalog
	} else {
		r.order = append(r.order, e.id)
	}
	r.byID[e.id] = e
	r.byPipe[e.pipe] = e
	r.mu.Unlock()

	if r.db != nil {
		r.persist(e)
	}
}

// persist writes the node row and syncs the catalog table. It runs outside the
// registry mutex so a slow write doesn't block selection.
func (r *nodeRegistry) persist(e *nodeEntry) {
	now := r.clk.Now().UTC()
	if _, err := r.db.Exec(
		`INSERT INTO nodes (id, token_id, status, active_model, last_heartbeat, updated_at)
		 VALUES (?, ?, 'online', ?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(id) DO UPDATE SET
		     status = 'online',
		     active_model = excluded.active_model,
		     last_heartbeat = excluded.last_heartbeat,
		     updated_at = CURRENT_TIMESTAMP`,
		e.id, e.tokenID, e.activeModel, now,
	); err != nil {
		// Persistence is best-effort for dashboard state; a failure logs but
		// doesn't break request routing, which relies on in-memory state.
		fmt.Printf("[router] persist node %s: %v\n", e.id, err)
		return
	}
	// syncedCatalog is written by this path and read by snapshot(); the
	// registry mutex guards it. The DB work above and below stays outside
	// the lock.
	r.mu.Lock()
	synced := e.syncedCatalog
	r.mu.Unlock()
	if catalogChanged(e.catalog, synced) {
		r.syncCatalog(e)
	}
}

func catalogChanged(a, b []protocol.CatalogEntry) bool {
	if len(a) != len(b) {
		return true
	}
	for i := range a {
		if a[i] != b[i] {
			return true
		}
	}
	return false
}

// resourceClaim indexes one resource's advertisement for catalog tagging.
type resourceClaim struct {
	name     string
	state    string
	provider string
}

// resourceClaims maps each model a heartbeat's resources claim to its
// claiming resource. The first resource claiming a model wins, mirroring the
// catalog's collision rule.
func resourceClaims(resources []protocol.ResourceEntry) map[string]resourceClaim {
	out := make(map[string]resourceClaim)
	for _, r := range resources {
		for _, m := range r.Models {
			if _, ok := out[m]; !ok {
				out[m] = resourceClaim{name: r.Name, state: r.State, provider: r.Provider}
			}
		}
	}
	return out
}

// syncCatalog replaces the node's rows in node_model_catalogs and records the
// synced set so we only rewrite when the catalog actually changes. Rows carry
// the claiming resource and its lifecycle state where one exists: hot rows
// keep their engine provider attribution, and cold capabilities (claimed by a
// resource that is not ready) gain rows of their own so the dashboard can
// show demand-activatable models.
func (r *nodeRegistry) syncCatalog(e *nodeEntry) {
	tx, err := r.db.Begin()
	if err != nil {
		fmt.Printf("[router] sync catalog tx: %v\n", err)
		return
	}
	if _, err := tx.Exec(`DELETE FROM node_model_catalogs WHERE node_id = ?`, e.id); err != nil {
		_ = tx.Rollback()
		fmt.Printf("[router] sync catalog delete: %v\n", err)
		return
	}
	insert := func(provider, model string, claim resourceClaim) bool {
		var resource, state interface{}
		if claim.name != "" {
			resource = claim.name
		}
		if claim.state != "" {
			state = claim.state
		}
		if _, err := tx.Exec(
			`INSERT INTO node_model_catalogs (node_id, provider, model_name, resource, state) VALUES (?, ?, ?, ?, ?)`,
			e.id, provider, model, resource, state,
		); err != nil {
			fmt.Printf("[router] sync catalog insert: %v\n", err)
			return false
		}
		return true
	}
	claims := resourceClaims(e.resources)
	seen := make(map[string]bool, len(e.catalog))
	ok := true
	for _, m := range e.catalog {
		if !insert(m.Provider, m.Name, claims[m.Name]) {
			ok = false
			break
		}
		seen[m.Name] = true
	}
	if ok {
		// Cold capabilities that no hot row already covers, in a stable order
		// so repeated syncs write identical row sets.
		cold := make([]string, 0, len(claims))
		for model := range claims {
			if !seen[model] {
				cold = append(cold, model)
			}
		}
		slices.Sort(cold)
		for _, model := range cold {
			if !insert(claims[model].provider, model, claims[model]) {
				ok = false
				break
			}
		}
	}
	if !ok {
		_ = tx.Rollback()
		return
	}
	if err := tx.Commit(); err != nil {
		fmt.Printf("[router] sync catalog commit: %v\n", err)
		return
	}
	r.mu.Lock()
	e.syncedCatalog = append([]protocol.CatalogEntry(nil), e.catalog...)
	r.mu.Unlock()
}

// dropNode removes a node from the registry outright — the graceful-goodbye
// path: the node is immediately ineligible for selection instead of waiting
// out the staleness window. Unknown ids are a no-op.
func (r *nodeRegistry) dropNode(id string) {
	r.mu.Lock()
	e, ok := r.byID[id]
	if !ok {
		r.mu.Unlock()
		return
	}
	delete(r.byID, id)
	if r.byPipe[e.pipe] == e {
		delete(r.byPipe, e.pipe)
	}
	r.order = removeString(r.order, id)
	r.mu.Unlock()
}

// staleIDs returns the ids of nodes whose last heartbeat is older than the
// staleness window, for the offline sweeper's persisted-status pass.
func (r *nodeRegistry) staleIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.clk.Now()
	var out []string
	for _, id := range r.order {
		if now.Sub(r.byID[id].lastSeen) > r.staleAfter {
			out = append(out, id)
		}
	}
	return out
}

// selectLeastConnections returns the non-stale node with the smallest
// active_requests, tie-broken by insertion order. Returns false if no node is
// online. Serves untargeted requests; model-targeted dispatch uses the
// cost-aware scorer.
func (r *nodeRegistry) selectLeastConnections() (*nodeEntry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.clk.Now()
	var best *nodeEntry
	for _, id := range r.order {
		e := r.byID[id]
		if now.Sub(e.lastSeen) > r.staleAfter {
			continue
		}
		if best == nil || e.activeRequests < best.activeRequests {
			best = e
		}
	}
	return best, best != nil
}

// resourceStateActivatable reports whether a resource's lifecycle state
// allows demand activation right now: cold (start it) or starting (an
// activation is already under way — joining it beats re-routing).
func resourceStateActivatable(state string) bool {
	return state == "cold" || state == "starting"
}

// selectNodeForModel prices the request with the §3 cost-aware scorer:
// every online node that can serve the model — resident in its hot catalog,
// or claimed by a demand-activatable resource — is scored as queue wait
// (the worker's queued-token estimate over the node's measured throughput)
// plus swap penalty (the activation cost of the cheapest claiming resource;
// zero when resident) plus the VRAM-shortfall penalty, and the cheapest
// wins, tie-broken by insertion order. The throttling-avoidance rule falls
// out of the arithmetic: a busy hot node loses to an idle cold node once its
// queue wait exceeds the cold start. Swap decisions are logged with the
// winning breakdown so tuning is evidence-based. An empty model means the
// request is untargeted and falls back to plain least-connections selection.
// Returns false when no online node can serve the model.
func (r *nodeRegistry) selectNodeForModel(model string, hint *sessionHint) (dispatchDecision, bool) {
	if model == "" {
		e, ok := r.selectLeastConnections()
		return dispatchDecision{node: e}, ok
	}
	r.mu.Lock()
	now := r.clk.Now()
	var best dispatchDecision
	for _, id := range r.order {
		e := r.byID[id]
		if now.Sub(e.lastSeen) > r.staleAfter {
			continue
		}
		cost, breakdown, ok := nodeCost(e, model, r.stats, r.sched.vramPenalty)
		if !ok {
			continue
		}
		if hint != nil && e.id == hint.nodeID {
			// CacheAffinity: the session's pinned node probably still holds
			// the conversation's prompt cache, so its true cost is reduced
			// by the replay cost every other node would pay.
			cost -= hint.replayMs
			breakdown = fmt.Sprintf("%s − replay=%.0fms (cache affinity)", breakdown, hint.replayMs)
		}
		if best.node == nil || cost < best.scoreMs {
			best = dispatchDecision{node: e, needsSwap: !nodeServes(e.catalog, model), scoreMs: cost, breakdown: breakdown}
		}
	}
	r.mu.Unlock()
	if best.node != nil && best.needsSwap {
		log.Printf("[router] swap: model %q -> node %s (score %s)", model, best.node.id, best.breakdown)
	}
	return best, best.node != nil
}

// nodeServes reports whether the node's advertised catalog claims the model.
func nodeServes(catalog []protocol.CatalogEntry, model string) bool {
	for _, m := range catalog {
		if m.Name == model {
			return true
		}
	}
	return false
}

// snapshot returns a slice copy of all current node entries for the dashboard.
func (r *nodeRegistry) snapshot() []nodeEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]nodeEntry, 0, len(r.order))
	for _, id := range r.order {
		out = append(out, *r.byID[id])
	}
	return out
}

// catalogView converts the wire catalog into the dashboard's view type.
func catalogView(entries []protocol.CatalogEntry) []fleet.CatalogEntry {
	out := make([]fleet.CatalogEntry, 0, len(entries))
	for _, m := range entries {
		out = append(out, fleet.CatalogEntry{Name: m.Name, Provider: m.Provider})
	}
	return out
}

// resourceViews converts a heartbeat's resource entries into the dashboard's
// view type.
func resourceViews(entries []protocol.ResourceEntry) []fleet.ResourceView {
	if len(entries) == 0 {
		return nil
	}
	out := make([]fleet.ResourceView, 0, len(entries))
	for _, r := range entries {
		out = append(out, fleet.ResourceView{
			Name:             r.Name,
			State:            r.State,
			Provider:         r.Provider,
			Models:           r.Models,
			Detail:           r.Detail,
			Warm:             r.Warm,
			Activations:      r.Activations,
			Evictions:        r.Evictions,
			Preemptions:      r.Preemptions,
			Failures:         r.Failures,
			LastActivationMs: r.LastActivationMs,
			AvgActivationMs:  r.AvgActivationMs,
		})
	}
	return out
}

// NodesSnapshot returns a public view of all current nodes for the admin
// dashboard. The slice is ordered by insertion.
func (s *Server) NodesSnapshot() []fleet.NodeView {
	entries := s.nodes.snapshot()
	out := make([]fleet.NodeView, 0, len(entries))
	for _, e := range entries {
		stale := time.Since(e.lastSeen) <= s.nodes.staleAfter
		status := "online"
		switch {
		case !stale:
			status = "stale"
		case e.connectionState == protocol.ConnStateDegraded:
			// The worker itself reports ack silence; surface it above a
			// plain online so operators see the degradation.
			status = "degraded"
		}
		out = append(out, fleet.NodeView{
			ID:              e.id,
			Status:          status,
			ConnectionState: e.connectionState,
			ActiveModel:     e.activeModel,
			Catalog:         catalogView(e.catalog),
			Resources:       resourceViews(e.resources),
			VRAMTotalMB:     e.vramTotalMB,
			VRAMFreeMB:      e.vramFreeMB,
			ActiveRequests:  e.activeRequests,
			QueuedTokens:    e.queuedTokens,
			MeasuredTPS:     s.nodes.stats.meanTPS(e.id),
			LastHeartbeat:   e.lastSeen,
		})
	}
	return out
}

// ClaimsSnapshot returns a public view of rejected connection attempts
// (workers knocking with invalid, revoked, or unverifiable enrollment). The
// router tracks these in memory only; they expire shortly after the worker
// stops trying.
func (s *Server) ClaimsSnapshot() []fleet.NodeView {
	claims := s.nodes.ClaimsSnapshot()
	out := make([]fleet.NodeView, 0, len(claims))
	for _, c := range claims {
		out = append(out, fleet.NodeView{
			ID:              c.nodeID,
			Status:          "connecting",
			ConnectionState: protocol.ConnStateConnecting,
			ClaimReason:     c.reason,
			LastHeartbeat:   c.lastAttempt,
		})
	}
	return out
}

func removeString(xs []string, x string) []string {
	for i, v := range xs {
		if v == x {
			return append(xs[:i], xs[i+1:]...)
		}
	}
	return xs
}
