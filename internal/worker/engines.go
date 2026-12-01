package worker

import (
	"log"
	"slices"
	"sync"

	"github.com/samgw/linguine/internal/catalog"
	"github.com/samgw/linguine/internal/engine"
	"github.com/samgw/linguine/internal/protocol"
)

// RegisteredEngine is one configured provider endpoint: the proxy engine,
// the catalog probe watching it, and how it claims models. An engine with
// Serves set advertises exactly those model names (the operator's explicit
// claim, useful for backends whose /v1/models is unhelpful); a catch-all
// engine advertises whatever its probe reports.
type RegisteredEngine struct {
	Name   string
	Engine engine.Engine
	Probe  *catalog.Probe // may be nil; the engine then claims only Serves
	Serves []string       // exact model names; empty means catch-all via probe
}

// EngineRegistry is the worker's ordered set of engines. Order matters: the
// first engine is the default fallback, and the first engine claiming a
// model wins when several advertise the same name.
type EngineRegistry struct {
	engines []RegisteredEngine
	warned  sync.Map // "model reason" -> warned once
}

// NewEngineRegistry builds a registry from the given engines. An empty
// registry is allowed (it advertises nothing and fails dispatched jobs
// cleanly) but a normal worker configures at least one engine.
func NewEngineRegistry(engines ...RegisteredEngine) *EngineRegistry {
	return &EngineRegistry{engines: engines}
}

// Catalog merges every engine's claimed models into a deduplicated,
// order-stable list for the heartbeat, attributing each model to the engine
// (provider) that claims it. The first engine claiming a model name wins —
// mirroring Select's collision rule — so the advertised catalog matches what
// dispatch will actually do.
func (r *EngineRegistry) Catalog() []protocol.CatalogEntry {
	if r == nil {
		return nil
	}
	seen := make(map[string]bool)
	var out []protocol.CatalogEntry
	for _, e := range r.engines {
		claim := func(m string) {
			if m != "" && !seen[m] {
				seen[m] = true
				out = append(out, protocol.CatalogEntry{Name: m, Provider: e.Name})
			}
		}
		if len(e.Serves) > 0 {
			for _, m := range e.Serves {
				claim(m)
			}
			continue
		}
		if e.Probe == nil {
			continue
		}
		models, _ := e.Probe.Current()
		for _, m := range models {
			claim(m)
		}
	}
	return out
}

// Select picks the engine best placed to serve the request's model name: an
// exact Serves claim wins, then the first catch-all engine whose probe lists
// the model; anything else falls back to the first engine (the historical
// single-engine behaviour). Collisions and fallbacks are logged once per
// model so a misconfigured fleet is visible without flooding the log.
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
			if len(e.Serves) > 0 || e.Probe == nil {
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
	return &r.engines[0]
}

// warnOnce logs a model-selection oddity the first time it is seen.
func (r *EngineRegistry) warnOnce(model, msg string) {
	key := model + " " + msg
	if _, loaded := r.warned.LoadOrStore(key, true); !loaded {
		log.Printf("[worker] model %q %s", model, msg)
	}
}
