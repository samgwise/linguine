package router

import (
	"fmt"
	"sync"
	"time"

	"github.com/samgw/linguine/internal/protocol"
)

// Scheduling defaults for knobs the config has not set — mirrors the config
// package's defaults so a programmatically built registry (tests) behaves
// like a configured one. Deliberately code constants beyond these two;
// exposing more happens with the tuning pass when the metrics evidence
// justifies operator knobs.
const (
	// defaultSwapPenalty estimates a cold resource's activation cost before
	// the node has measured one (no override, no EWMA yet). It sits between
	// the measured smalls (~5 s) and qwen4 (~15 s), leaning conservative: an
	// unknown cold start should look unattractive rather than free.
	defaultSwapPenalty = 15 * time.Second
	// startingSwapFraction prices a resource whose activation is already
	// under way: the router cannot see how far through it is, so it scores
	// the expected remaining cost — on average, half of the full swap.
	// Joining an in-flight activation therefore beats starting a second
	// one elsewhere, without letting a starting node absorb unbounded load.
	startingSwapFraction = 0.5
	// statsEwmaAlpha is how strongly one measured request pulls the running
	// averages (0.3 ≈ the last ~3 requests dominate), matching the other
	// EWMA-backed estimates in the scheduler.
	statsEwmaAlpha = 0.3
)

// nodeModel identifies one node+model pair in the measured-throughput table.
type nodeModel struct {
	node  string
	model string
}

// modelStats is the router's measured-generation-throughput memory: an
// exponentially weighted average of completion tokens per second, computed
// from audited completions (tokens over generation-active time). Keyed by
// node and model — throughput is what the WaitTime term divides queued work
// by, and node speed is exactly what distinguishes two GPUs serving the same
// model. Lookups fall back to the per-model average (a node without its own
// measurements is priced at its model's fleet rate), then the configured
// default. Safe for concurrent use.
type modelStats struct {
	mu         sync.Mutex
	nodeTps    map[nodeModel]float64
	modelTps   map[string]float64
	defaultTps float64
}

// newModelStats builds the stats with the assumed throughput for unmeasured
// pairs (from configuration; 0 applies the package default).
func newModelStats(defaultTps float64) *modelStats {
	if defaultTps <= 0 {
		defaultTps = 35.0
	}
	return &modelStats{
		nodeTps:    make(map[nodeModel]float64),
		modelTps:   make(map[string]float64),
		defaultTps: defaultTps,
	}
}

// observeTPS folds one completed request's measured generation rate into the
// node+model average (and the model's fleet-wide average). Non-positive
// rates and unlabelled requests are ignored.
func (m *modelStats) observeTPS(node, model string, tps float64) {
	if node == "" || model == "" || tps <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nodeTps[nodeModel{node: node, model: model}] = ema(m.nodeTps[nodeModel{node: node, model: model}], tps)
	m.modelTps[model] = ema(m.modelTps[model], tps)
}

// ema blends one observation into a previous average, seeding on first
// sight. The caller holds the lock.
func ema(prev, v float64) float64 {
	if prev == 0 {
		return v
	}
	return prev + statsEwmaAlpha*(v-prev)
}

// tpsFor returns the measured generation rate for the node+model pair: the
// node's own average when one exists, otherwise the model's fleet-wide
// average, otherwise the configured default.
func (m *modelStats) tpsFor(node, model string) float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.nodeTps[nodeModel{node: node, model: model}]; ok {
		return v
	}
	if v, ok := m.modelTps[model]; ok {
		return v
	}
	return m.defaultTps
}

// meanTPS returns the node's average measured rate across the models it has
// served — the dashboard's per-node throughput figure. Zero when nothing has
// been measured yet.
func (m *modelStats) meanTPS(node string) float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	var sum float64
	var n int
	for k, v := range m.nodeTps {
		if k.node == node {
			sum += v
			n++
		}
	}
	if n == 0 {
		return 0
	}
	return sum / float64(n)
}

// swapPenaltyMs prices activating the model on the node: the cheapest claim
// among its activatable resources (cold or starting), where each resource's
// cost is its operator override when set, its measured activation average
// when one exists, and the package default otherwise. A starting resource
// scores its expected remaining cost. Also returns the claiming resource's
// declared VRAM requirement for the penalty term. ok is false when no
// activatable resource claims the model — the node cannot serve it on
// demand.
func swapPenaltyMs(resources []protocol.ResourceEntry, model string) (cost float64, vramMB uint64, ok bool) {
	best := -1.0
	var bestVRAM uint64
	for _, r := range resources {
		if !resourceStateActivatable(r.State) {
			continue
		}
		claims := false
		for _, m := range r.Models {
			if m == model {
				claims = true
				break
			}
		}
		if !claims {
			continue
		}
		penalty := float64(defaultSwapPenalty.Milliseconds())
		if r.SwapPenaltyOverrideMs > 0 {
			penalty = float64(r.SwapPenaltyOverrideMs)
		} else if r.AvgActivationMs > 0 {
			penalty = float64(r.AvgActivationMs)
		}
		if r.State == "starting" {
			penalty *= startingSwapFraction
		}
		if best < 0 || penalty < best {
			best, bestVRAM = penalty, r.VRAMMB
		}
	}
	return best, bestVRAM, best >= 0
}

// vramPenaltyMs prices the node's VRAM headroom against the model's declared
// requirement: zero when the node fits the model (or the model declares
// nothing), otherwise the configured weight scaled by the shortfall ratio —
// the term only separates otherwise-close candidates.
func vramPenaltyMs(declaredVRAMMB, freeVRAMMB uint64, weight time.Duration) float64 {
	if declaredVRAMMB == 0 || freeVRAMMB >= declaredVRAMMB {
		return 0
	}
	shortfall := float64(declaredVRAMMB-freeVRAMMB) / float64(declaredVRAMMB)
	return float64(weight.Milliseconds()) * shortfall
}

// schedulingSettings bundles the scorer's configured knobs. Zero values
// apply the package defaults, so a programmatically built registry (tests)
// behaves like a configured one.
type schedulingSettings struct {
	defaultTps  float64
	vramPenalty time.Duration
	// replayCost is the CacheAffinity credit a session's pinned node earns;
	// replayCosts override it per model.
	replayCost  time.Duration
	replayCosts map[string]time.Duration
	// sessionTTL is how long a conversation's affinity holds after its
	// last request.
	sessionTTL time.Duration
}

// sessionHint carries a session's affinity into selection: the node the
// conversation last landed on, and the replay-cost credit its prompt cache
// earns there. The credit makes the pinned node competitive while its queue
// wait is cheaper than re-prefilling the conversation elsewhere — affinity
// breaks under load exactly when that stops holding.
type sessionHint struct {
	nodeID   string
	replayMs float64
}

// dispatchDecision is the scorer's outcome: the chosen node, whether the
// model needs activating there (a swap), and the winning score breakdown
// for observability.
type dispatchDecision struct {
	node      *nodeEntry
	needsSwap bool
	scoreMs   float64
	breakdown string
}

// nodeCost prices sending one more request for model to the node: expected
// queue wait (the worker's queued-token estimate over the node's measured
// throughput) plus the swap penalty when the model is not resident, plus
// the VRAM-shortfall penalty. ok is false when the node cannot serve the
// model at all — not in its hot catalog and claimed by no activatable
// resource — which is the scorer's equivalent of an infinite cost.
func nodeCost(e *nodeEntry, model string, stats *modelStats, vramWeight time.Duration) (cost float64, breakdown string, ok bool) {
	tps := stats.tpsFor(e.id, model)
	waitMs := float64(e.queuedTokens) / tps * 1000
	waitPart := fmt.Sprintf("wait=%.0fms (%d queued tok @ %.0f tok/s)", waitMs, e.queuedTokens, tps)
	if nodeServes(e.catalog, model) {
		return waitMs, waitPart + " + swap=0 (resident)", true
	}
	swapMs, vramMB, claimable := swapPenaltyMs(e.resources, model)
	if !claimable {
		return 0, "", false
	}
	vramMs := vramPenaltyMs(vramMB, e.vramFreeMB, vramWeight)
	total := waitMs + swapMs + vramMs
	return total, fmt.Sprintf("%s + swap=%.0fms + vram=%.0fms", waitPart, swapMs, vramMs), true
}
