package router

import (
	"testing"
	"time"

	"github.com/samgw/linguine/internal/protocol"
)

// TestModelStatsTpsFallbacks covers the measured-throughput lookups: the
// configured assumption before any history, per-model seeding, and the
// node+model average winning over the fleet-wide one.
func TestModelStatsTpsFallbacks(t *testing.T) {
	m := newModelStats(35)
	if got := m.tpsFor("node-a", "llama"); got != 35 {
		t.Errorf("no history: got %v want 35 (configured assumption)", got)
	}
	// First observation seeds both the node+model and the model averages.
	m.observeTPS("node-a", "llama", 150)
	if got := m.tpsFor("node-a", "llama"); got != 150 {
		t.Errorf("node+model: got %v want 150", got)
	}
	// A node without its own measurements is priced at the model's
	// fleet-wide rate; the blend into the fleet average is seeded there too.
	if got := m.tpsFor("node-b", "llama"); got != 150 {
		t.Errorf("model fallback: got %v want 150", got)
	}
	// A later node's measurement splits the averages per node.
	m.observeTPS("node-b", "llama", 250)
	if got := m.tpsFor("node-b", "llama"); got != 250 {
		t.Errorf("node-b: got %v want 250", got)
	}
	if got := m.tpsFor("node-a", "llama"); got != 150 {
		t.Errorf("node-a unchanged: got %v want 150", got)
	}
	// Models stay independent.
	if got := m.tpsFor("node-a", "gemma"); got != 35 {
		t.Errorf("independent models: got %v want 35", got)
	}
	// Non-positive rates and unlabelled requests are ignored.
	m.observeTPS("node-a", "llama", 0)
	m.observeTPS("", "llama", 100)
	m.observeTPS("node-a", "", 100)
	if got := m.tpsFor("node-a", "llama"); got != 150 {
		t.Errorf("ignored observations: got %v want 150", got)
	}
}

func TestModelStatsMeanTPS(t *testing.T) {
	m := newModelStats(35)
	if got := m.meanTPS("node-a"); got != 0 {
		t.Errorf("no measurements: got %v want 0", got)
	}
	m.observeTPS("node-a", "llama", 100)
	m.observeTPS("node-a", "gemma", 200)
	if got := m.meanTPS("node-a"); got != 150 {
		t.Errorf("mean: got %v want 150", got)
	}
	if got := m.meanTPS("node-b"); got != 0 {
		t.Errorf("other node: got %v want 0", got)
	}
}

func TestSwapPenaltyMsOverrideBeatsEwma(t *testing.T) {
	penalty, _, ok := swapPenaltyMs([]protocol.ResourceEntry{
		{Name: "r", State: "cold", Models: []string{"m"}, AvgActivationMs: 5000, SwapPenaltyOverrideMs: 60000},
	}, "m")
	if !ok || penalty != 60000 {
		t.Errorf("override: got %v/%v want 60000 (operator override beats the measurement)", penalty, ok)
	}
	// The measured average applies when no override is configured.
	penalty, _, ok = swapPenaltyMs([]protocol.ResourceEntry{
		{Name: "r", State: "cold", Models: []string{"m"}, AvgActivationMs: 5000},
	}, "m")
	if !ok || penalty != 5000 {
		t.Errorf("measured: got %v/%v want 5000", penalty, ok)
	}
	// Neither: the conservative package default.
	penalty, _, ok = swapPenaltyMs([]protocol.ResourceEntry{
		{Name: "r", State: "cold", Models: []string{"m"}},
	}, "m")
	if !ok || penalty != float64(defaultSwapPenalty.Milliseconds()) {
		t.Errorf("default: got %v/%v want %v", penalty, ok, defaultSwapPenalty)
	}
}

func TestSwapPenaltyMsStartingScoresRemaining(t *testing.T) {
	// A starting resource is on average halfway through its activation: its
	// remaining cost is half the full swap, so joining beats a fresh start.
	penalty, _, ok := swapPenaltyMs([]protocol.ResourceEntry{
		{Name: "r", State: "starting", Models: []string{"m"}, AvgActivationMs: 10000},
	}, "m")
	if !ok || penalty != 5000 {
		t.Errorf("starting: got %v/%v want 5000 (half of the 10 s swap)", penalty, ok)
	}
}

func TestSwapPenaltyMsCheapestClaimWins(t *testing.T) {
	// Two resources on one node claim the model; the node is priced at the
	// cheaper activation, and that claim's declared VRAM requirement is
	// returned with it.
	penalty, vram, ok := swapPenaltyMs([]protocol.ResourceEntry{
		{Name: "slow", State: "cold", Models: []string{"m"}, SwapPenaltyOverrideMs: 60000, VRAMMB: 9000},
		{Name: "fast", State: "cold", Models: []string{"m"}, AvgActivationMs: 20000, VRAMMB: 8000},
	}, "m")
	if !ok || penalty != 20000 || vram != 8000 {
		t.Errorf("cheapest claim: got %v/%v/%d want 20000/8000", penalty, ok, vram)
	}
}

func TestSwapPenaltyMsUnservableStatesExcluded(t *testing.T) {
	// Failed and blocked resources cannot serve on demand: no activatable
	// claim means the node is unpriced for the model.
	_, _, ok := swapPenaltyMs([]protocol.ResourceEntry{
		{Name: "dead", State: "failed", Models: []string{"m"}, AvgActivationMs: 1000},
		{Name: "waiting", State: "blocked", Models: []string{"m"}, AvgActivationMs: 1000},
	}, "m")
	if ok {
		t.Error("unservable states: expected no price (only cold/starting claims count)")
	}
}

func TestVramPenaltyMs(t *testing.T) {
	const weight = 2 * time.Second
	// Headroom: no penalty.
	if got := vramPenaltyMs(8000, 8000, weight); got != 0 {
		t.Errorf("exact fit: got %v want 0", got)
	}
	if got := vramPenaltyMs(8000, 16000, weight); got != 0 {
		t.Errorf("spare headroom: got %v want 0", got)
	}
	// Undeclared requirement: no penalty (the term cannot guess).
	if got := vramPenaltyMs(0, 0, weight); got != 0 {
		t.Errorf("undeclared: got %v want 0", got)
	}
	// Shortfall scales: half the VRAM missing costs half the weight.
	if got := vramPenaltyMs(8000, 4000, weight); got != 1000 {
		t.Errorf("half shortfall: got %v want 1000", got)
	}
	if got := vramPenaltyMs(8000, 0, weight); got != 2000 {
		t.Errorf("full shortfall: got %v want 2000", got)
	}
}

func TestNodeCostResidentColdAndUnclaimed(t *testing.T) {
	stats := newModelStats(100) // 100 tok/s assumed rate
	// Resident model: queue wait only, no swap.
	hot := &nodeEntry{
		id:           "hot",
		queuedTokens: 2000,
		catalog:      []protocol.CatalogEntry{{Name: "m", Provider: "e"}},
	}
	cost, breakdown, ok := nodeCost(hot, "m", stats, 2*time.Second)
	if !ok || cost != 20000 {
		t.Errorf("resident: got %v/%v want 20000 (2000 tok @ 100 tok/s, no swap)", cost, ok)
	}
	if breakdown == "" {
		t.Error("resident: expected a score breakdown")
	}
	// Cold claimant, idle: swap only.
	cold := &nodeEntry{
		id:        "cold",
		resources: []protocol.ResourceEntry{{Name: "r", State: "cold", Models: []string{"m"}, AvgActivationMs: 9000}},
	}
	cost, _, ok = nodeCost(cold, "m", stats, 2*time.Second)
	if !ok || cost != 9000 {
		t.Errorf("cold: got %v/%v want 9000", cost, ok)
	}
	// Cold claimant with a VRAM shortfall: swap plus the penalty.
	tight := &nodeEntry{
		id:         "tight",
		vramFreeMB: 2000,
		resources: []protocol.ResourceEntry{
			{Name: "r", State: "cold", Models: []string{"m"}, AvgActivationMs: 9000, VRAMMB: 8000},
		},
	}
	cost, breakdown, ok = nodeCost(tight, "m", stats, 2*time.Second)
	// Shortfall 0.75 x 2 s = 1500 ms on top of the 9 s swap.
	if !ok || cost != 10500 {
		t.Errorf("cold+vram: got %v/%v want 10500", cost, ok)
	}
	if breakdown == "" {
		t.Error("cold+vram: expected a score breakdown")
	}
	// Serving neither: unpriced — the scorer's infinite cost.
	if _, _, ok := nodeCost(&nodeEntry{id: "none"}, "m", stats, 2*time.Second); ok {
		t.Error("unclaimed model: expected no price (node cannot serve it)")
	}
}
