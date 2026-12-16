package worker

import (
	"log"
	"slices"
	"sync"

	"github.com/samgw/linguine/internal/catalog"
	"github.com/samgw/linguine/internal/engine"
	"github.com/samgw/linguine/internal/protocol"
	"github.com/samgw/linguine/internal/resource"
)

// RegisteredEngine is one configured provider endpoint: the proxy engine,
// the catalog probe watching it, and how it claims models. An engine with
// Serves set advertises exactly those model names (the operator's explicit
// claim, useful for backends whose /v1/models is unhelpful); a catch-all
// engine advertises whatever its probe reports.
//
// Resource optionally names the managed resource that owns the engine: the
// engine's endpoint is only dialled and its models only advertised as hot
// while that resource is ready. An empty Resource means the engine is always
// available (the historical unmanaged behaviour).
type RegisteredEngine struct {
	Name     string
	Engine   engine.Engine
	Probe    *catalog.Probe // may be nil; the engine then claims only Serves
	Serves   []string       // exact model names; empty means catch-all via probe
	Resource string         // owning managed resource; empty = always available
}

// EngineRegistry is the worker's ordered set of engines. Order matters: the
// first engine is the default fallback, and the first engine claiming a
// model wins when several advertise the same name.
//
// resources, when wired, gates resource-bound engines by their resource's
// lifecycle state. It must be set during worker setup, before the registry
// is used — never concurrently with request handling.
type EngineRegistry struct {
	engines   []RegisteredEngine
	resources *resource.Manager
	warned    sync.Map // "model reason" -> warned once
}

// WithResources wires a resource manager for lifecycle gating and returns
// the registry for chaining. Call it once during setup, before Run.
func (r *EngineRegistry) WithResources(m *resource.Manager) *EngineRegistry {
	r.resources = m
	return r
}

// NewEngineRegistry builds a registry from the given engines. An empty
// registry is allowed (it advertises nothing and fails dispatched jobs
// cleanly) but a normal worker configures at least one engine.
func NewEngineRegistry(engines ...RegisteredEngine) *EngineRegistry {
	return &EngineRegistry{engines: engines}
}

// advertise reports whether an engine's models belong in the hot catalog
// and whether the engine may be dialled: engines bound to a managed resource
// participate only while that resource is ready. An engine bound to a
// resource with no wired manager is never advertised (fail-closed).
func (r *EngineRegistry) advertise(e *RegisteredEngine) bool {
	if e.Resource == "" {
		return true
	}
	if r.resources == nil {
		r.warnOnce(e.Resource, "owns engine "+e.Name+" but no resource manager is wired; engine held back")
		return false
	}
	return r.resources.Ready(e.Resource)
}

// claimsOf returns the model names an engine currently claims: its explicit
// Serves list when set, otherwise its probe's latest catalog.
func (r *EngineRegistry) claimsOf(e *RegisteredEngine) []string {
	if len(e.Serves) > 0 {
		return e.Serves
	}
	if e.Probe == nil {
		return nil
	}
	models, _ := e.Probe.Current()
	return models
}

// Catalog merges every engine's claimed models into a deduplicated,
// order-stable list for the heartbeat, attributing each model to the engine
// (provider) that claims it. The first engine claiming a model name wins —
// mirroring Select's collision rule — so the advertised catalog matches what
// dispatch will actually do. Engines whose owning resource is not ready are
// held back: the catalog stays exactly "what is reachable right now".
func (r *EngineRegistry) Catalog() []protocol.CatalogEntry {
	if r == nil {
		return nil
	}
	seen := make(map[string]bool)
	var out []protocol.CatalogEntry
	for i := range r.engines {
		e := &r.engines[i]
		if !r.advertise(e) {
			continue
		}
		claim := func(m string) {
			if m != "" && !seen[m] {
				seen[m] = true
				out = append(out, protocol.CatalogEntry{Name: m, Provider: e.Name})
			}
		}
		for _, m := range r.claimsOf(e) {
			claim(m)
		}
	}
	return out
}

// ResourceEntries converts the resource manager's state snapshot into
// heartbeat entries. Ready resources are enriched with their engines'
// current claims (probes can extend the static serves lists) and attributed
// to their first engine as provider.
func (r *EngineRegistry) ResourceEntries() []protocol.ResourceEntry {
	if r == nil || r.resources == nil {
		return nil
	}
	snap := r.resources.Snapshot()
	out := make([]protocol.ResourceEntry, 0, len(snap))
	for _, e := range snap {
		re := protocol.ResourceEntry{
			Name:                  e.Name,
			State:                 string(e.State),
			Models:                e.Models,
			Detail:                e.Detail,
			Warm:                  e.Warm,
			VRAMMB:                e.VRAMMB,
			Activations:           e.Activations,
			Evictions:             e.Evictions,
			Preemptions:           e.Preemptions,
			Failures:              e.Failures,
			LastActivationMs:      e.LastActivationMs,
			AvgActivationMs:       e.AvgActivationMs,
			SwapPenaltyOverrideMs: e.SwapPenaltyOverrideMs,
		}
		for i := range r.engines {
			eng := &r.engines[i]
			if eng.Resource != e.Name {
				continue
			}
			if re.Provider == "" {
				re.Provider = eng.Name
			}
			if e.State.Ready() {
				re.Models = mergeClaims(re.Models, r.claimsOf(eng))
			}
		}
		out = append(out, re)
	}
	return out
}

// mergeClaims appends new model names to claimed, preserving order and
// deduplicating.
func mergeClaims(claimed, add []string) []string {
	for _, m := range add {
		if m != "" && !slices.Contains(claimed, m) {
			claimed = append(claimed, m)
		}
	}
	return claimed
}

// Select picks the engine best placed to serve the request's model name: an
// exact Serves claim wins, then the first catch-all engine whose probe lists
// the model; anything else falls back to the first engine (the historical
// single-engine behaviour). Collisions and fallbacks are logged once per
// model so a misconfigured fleet is visible without flooding the log.
//
// A Serves claim wins even when its owning resource is cold: that is the
// demand-activation path — the dispatcher ensures the resource is ready
// before proxying. Catch-all claims come from probes, which only report
// running services, so those engines must be advertise()able.
func (r *EngineRegistry) Select(model string) *RegisteredEngine {
	if r == nil || len(r.engines) == 0 {
		return nil
	}
	if model != "" {
		for i := range r.engines {
			if slices.Contains(r.engines[i].Serves, model) {
				return &r.engines[i]
			}
		}
		var first *RegisteredEngine
		collided := false
		for i := range r.engines {
			e := &r.engines[i]
			if len(e.Serves) > 0 || e.Probe == nil || !r.advertise(e) {
				continue
			}
			models, _ := e.Probe.Current()
			if slices.Contains(models, model) {
				if first == nil {
					first = e
				} else {
					collided = true
				}
			}
		}
		if first != nil {
			if collided {
				r.warnOnce(model, "is served by multiple engines; using the first")
			}
			return first
		}
		r.warnOnce(model, "is not claimed by any engine; falling back to the first")
	}
	for i := range r.engines {
		if r.advertise(&r.engines[i]) {
			return &r.engines[i]
		}
	}
	// Every engine is held back by its resource; the first is still the
	// least-wrong answer so callers get the resource-aware error path.
	return &r.engines[0]
}

// warnOnce logs a model-selection oddity the first time it is seen.
func (r *EngineRegistry) warnOnce(model, msg string) {
	key := model + " " + msg
	if _, loaded := r.warned.LoadOrStore(key, true); !loaded {
		log.Printf("[worker] model %q %s", model, msg)
	}
}
