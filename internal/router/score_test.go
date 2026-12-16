package router

import (
	"testing"
	"time"

	"github.com/samgw/linguine/internal/protocol"
)

// TestModelDurationsDefaultAndEma covers the scorer's service-time memory:
// the configured assumption before any history, first-observation seeding,
// and the EWMA blend after.
func TestModelDurationsDefaultAndEma(t *testing.T) {
	m := newModelDurations(float64((30 * time.Second).Milliseconds()))
	if got := m.meanMs("llama"); got != 30000 {
		t.Errorf("no history: got %v want 30000 (configured assumption)", got)
	}
	// First observation seeds the average outright...
	m.observe("llama", 500)
	if got := m.meanMs("llama"); got != 500 {
		t.Errorf("first observation: got %v want 500", got)
	}
	// ...later ones blend: 500 + 0.3*(250-500) = 425.
	m.observe("llama", 250)
	if got := m.meanMs("llama"); got != 425 {
		t.Errorf("ewma blend: got %v want 425", got)
	}
	// Models stay independent: an unmeasured one still uses the assumption.
	if got := m.meanMs("gemma"); got != 30000 {
		t.Errorf("independent models: got %v want 30000", got)
	}
	// Non-positive durations and empty model names are ignored.
	m.observe("gemma", 0)
	m.observe("", 100)
	if got := m.meanMs("gemma"); got != 30000 {
		t.Errorf("zero-duration observation: got %v want 30000", got)
	}
}

func TestModelDurationsDefaultFallback(t *testing.T) {
	// A zero default (unset Deps field) applies the package constant rather
	// than pricing unmeasured models at zero.
	m := newModelDurations(0)
	if got := m.meanMs("llama"); got != float64(defaultMeanRequestDuration.Milliseconds()) {
		t.Errorf("zero default: got %v want %v", got, defaultMeanRequestDuration.Milliseconds())
	}
}

func TestSwapPenaltyMsOverrideBeatsEwma(t *testing.T) {
	penalty, ok := swapPenaltyMs([]protocol.ResourceEntry{
		{Name: "r", State: "cold", Models: []string{"m"}, AvgActivationMs: 5000, SwapPenaltyOverrideMs: 60000},
	}, "m")
	if !ok || penalty != 60000 {
		t.Errorf("override: got %v/%v want 60000 (operator override beats the measurement)", penalty, ok)
	}
	// The measured average applies when no override is configured.
	penalty, ok = swapPenaltyMs([]protocol.ResourceEntry{
		{Name: "r", State: "cold", Models: []string{"m"}, AvgActivationMs: 5000},
	}, "m")
	if !ok || penalty != 5000 {
		t.Errorf("measured: got %v/%v want 5000", penalty, ok)
	}
	// Neither: the conservative package default.
	penalty, ok = swapPenaltyMs([]protocol.ResourceEntry{
		{Name: "r", State: "cold", Models: []string{"m"}},
	}, "m")
	if !ok || penalty != defaultSwapPenaltyMs {
		t.Errorf("default: got %v/%v want %v", penalty, ok, defaultSwapPenaltyMs)
	}
}

func TestSwapPenaltyMsStartingScoresRemaining(t *testing.T) {
	// A starting resource is on average halfway through its activation: its
	// remaining cost is half the full swap, so joining beats a fresh start.
	penalty, ok := swapPenaltyMs([]protocol.ResourceEntry{
		{Name: "r", State: "starting", Models: []string{"m"}, AvgActivationMs: 10000},
	}, "m")
	if !ok || penalty != 5000 {
		t.Errorf("starting: got %v/%v want 5000 (half of the 10 s swap)", penalty, ok)
	}
}

func TestSwapPenaltyMsCheapestClaimWins(t *testing.T) {
	// Two resources on one node claim the model; the node is priced at the
	// cheaper activation.
	penalty, ok := swapPenaltyMs([]protocol.ResourceEntry{
		{Name: "slow", State: "cold", Models: []string{"m"}, SwapPenaltyOverrideMs: 60000},
		{Name: "fast", State: "cold", Models: []string{"m"}, AvgActivationMs: 20000},
	}, "m")
	if !ok || penalty != 20000 {
		t.Errorf("cheapest claim: got %v/%v want 20000", penalty, ok)
	}
}

func TestSwapPenaltyMsUnservableStatesExcluded(t *testing.T) {
	// Failed and blocked resources cannot serve on demand: no activatable
	// claim means the node is unpriced for the model.
	_, ok := swapPenaltyMs([]protocol.ResourceEntry{
		{Name: "dead", State: "failed", Models: []string{"m"}, AvgActivationMs: 1000},
		{Name: "waiting", State: "blocked", Models: []string{"m"}, AvgActivationMs: 1000},
	}, "m")
	if ok {
		t.Error("unservable states: expected no price (only cold/starting claims count)")
	}
}

func TestNodeCostMsResidentColdAndUnclaimed(t *testing.T) {
	const meanMs = 1000
	// Resident model: queue wait only, no swap.
	hot := &nodeEntry{
		activeRequests: 2,
		catalog:        []protocol.CatalogEntry{{Name: "m", Provider: "e"}},
	}
	cost, ok := nodeCostMs(hot, "m", meanMs)
	if !ok || cost != 2000 {
		t.Errorf("resident: got %v/%v want 2000 (2 active x 1 s, no swap)", cost, ok)
	}
	// Cold claimant, idle: swap only.
	cold := &nodeEntry{
		resources: []protocol.ResourceEntry{{Name: "r", State: "cold", Models: []string{"m"}, AvgActivationMs: 9000}},
	}
	cost, ok = nodeCostMs(cold, "m", meanMs)
	if !ok || cost != 9000 {
		t.Errorf("cold: got %v/%v want 9000", cost, ok)
	}
	// Serving neither: unpriced — the scorer's infinite cost.
	if _, ok := nodeCostMs(&nodeEntry{}, "m", meanMs); ok {
		t.Error("unclaimed model: expected no price (node cannot serve it)")
	}
}
