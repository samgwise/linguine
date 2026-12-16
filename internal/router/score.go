package router

import (
	"sync"
	"time"

	"github.com/samgw/linguine/internal/protocol"
)

// Scheduling cost constants — deliberately code constants for now; exposing
// them as configuration happens with LB2's tuning pass, when the Prometheus
// evidence loop justifies operator knobs.
const (
	// defaultMeanRequestDuration is the assumed per-request service time
	// for a model with no measured history, when neither the config nor
	// Deps supplies one. It mirrors the config package's scheduling
	// default (30 s).
	defaultMeanRequestDuration = 30 * time.Second
	// requestDurationEwmaAlpha is how strongly one completed request pulls
	// the per-model duration average (0.3 ≈ the last ~3 requests dominate),
	// mirroring the worker-side activation EWMA.
	requestDurationEwmaAlpha = 0.3
	// startingSwapFraction prices a resource whose activation is already
	// under way: the router cannot see how far through it is, so it scores
	// the expected remaining cost — on average, half of the full swap.
	// Joining an in-flight activation therefore beats starting a second
	// one elsewhere, without letting a starting node absorb unbounded load.
	startingSwapFraction = 0.5
)

// defaultSwapPenaltyMs estimates a cold resource's activation cost before
// the node has measured one (no override, no EWMA yet). It sits between the
// measured smalls (~5 s) and qwen4 (~15 s), leaning conservative: an
// unknown cold start should look unattractive rather than free.
var defaultSwapPenaltyMs = float64((15 * time.Second).Milliseconds())

// modelDurations is the router's per-model request-duration memory: an
// exponentially weighted average of how long a served request takes, fed by
// successful completions as they are audited. It is the WaitTime term's
// service-time estimate — the LB2 tuning pass grows this into a general
// per-model stats table (measured TPS, queue depth), so it stays in one
// place. Safe for concurrent use.
type modelDurations struct {
	mu    sync.Mutex
	ewma  map[string]float64 // model -> average duration, ms
	units float64            // assumed duration (ms) when a model has no history
}

// newModelDurations builds the stats with the assumed service time for
// unmeasured models (from configuration; 0 applies the package default).
func newModelDurations(defaultMs float64) *modelDurations {
	if defaultMs <= 0 {
		defaultMs = float64(defaultMeanRequestDuration.Milliseconds())
	}
	return &modelDurations{ewma: make(map[string]float64), units: defaultMs}
}

// observe folds one successful request's duration into the model's average.
// The first observation seeds the average directly; later ones blend at
// requestDurationEwmaAlpha. Non-positive durations are ignored.
func (m *modelDurations) observe(model string, durationMs int) {
	if model == "" || durationMs <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	d := float64(durationMs)
	if prev, ok := m.ewma[model]; ok {
		m.ewma[model] = prev + requestDurationEwmaAlpha*(d-prev)
	} else {
		m.ewma[model] = d
	}
}

// meanMs returns the model's average request duration: the measured average
// when one exists, otherwise the configured assumption.
func (m *modelDurations) meanMs(model string) float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.ewma[model]; ok {
		return v
	}
	return m.units
}

// swapPenaltyMs prices activating the model on the node: the cheapest claim
// among its activatable resources (cold or starting), where each resource's
// cost is its operator override when set, its measured activation average
// when one exists, and the package default otherwise. A starting resource
// scores its expected remaining cost. ok is false when no activatable
// resource claims the model — the node cannot serve it on demand.
func swapPenaltyMs(resources []protocol.ResourceEntry, model string) (cost float64, ok bool) {
	best := -1.0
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
		penalty := defaultSwapPenaltyMs
		if r.SwapPenaltyOverrideMs > 0 {
			penalty = float64(r.SwapPenaltyOverrideMs)
		} else if r.AvgActivationMs > 0 {
			penalty = float64(r.AvgActivationMs)
		}
		if r.State == "starting" {
			penalty *= startingSwapFraction
		}
		if best < 0 || penalty < best {
			best = penalty
		}
	}
	return best, best >= 0
}

// nodeCostMs estimates the cost of sending one more request for model to the
// node: expected queue wait (active requests times the model's average
// service time) plus the swap penalty when the model is not resident. A
// resident model pays no swap. ok is false when the node cannot serve the
// model at all — not in its hot catalog and claimed by no activatable
// resource — which is the scorer's equivalent of an infinite cost.
func nodeCostMs(e *nodeEntry, model string, meanMs float64) (cost float64, ok bool) {
	wait := float64(e.activeRequests) * meanMs
	if nodeServes(e.catalog, model) {
		return wait, true
	}
	swap, claimable := swapPenaltyMs(e.resources, model)
	if !claimable {
		return 0, false
	}
	return wait + swap, true
}
