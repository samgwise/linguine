package admin

import (
	"github.com/samgw/linguine/internal/audit"
	"github.com/samgw/linguine/internal/fleet"
)

// The dashboard renders every model name under its public (alias) name, so
// the UI agrees with what clients see on /v1/models. These view types carry
// the resolution result to the templates: Name is what is shown, Raw is the
// advertised name behind an alias (empty when the name is not aliased) and
// surfaces as the alias chip's tooltip. Resolution happens at render time
// against the in-memory alias repo — the router's node registry keeps raw
// names, since node selection must match what workers actually claim.

// modelLabel is a model name for display.
type modelLabel struct {
	Name string // public name (alias when aliased, else the raw name)
	Raw  string // advertised name behind the alias; empty when unaliased
}

// catalogLabel is one catalog entry for display: its public model name plus
// the provider (the worker's configured engine name) advertising it.
type catalogLabel struct {
	modelLabel
	Provider string
}

// displayResource is one managed resource for display, with its claimed
// model names resolved to public labels. Models shadows the embedded raw
// claim list.
type displayResource struct {
	fleet.ResourceView
	Models []modelLabel
}

// displayNode is a NodeView prepared for rendering: the active model,
// catalog and resource model names resolved to public labels. Active,
// Catalog and Resources shadow the embedded raw fields.
type displayNode struct {
	fleet.NodeView
	Active    modelLabel
	Catalog   []catalogLabel
	Resources []displayResource
}

// label resolves one model name for display. A nil repo (tests without
// alias wiring) and empty names pass through as advertised, unlabelled.
// A raw claim of an alias name itself stays raw: unlike /v1/models, which
// suppresses reserved names, the dashboard deliberately shows the operator
// that a node is claiming one.
func (s *Server) label(model string) modelLabel {
	if s.aliases != nil {
		if a, ok := s.aliases.PublicName(model); ok {
			return modelLabel{Name: a, Raw: model}
		}
	}
	return modelLabel{Name: model}
}

// displayFleet maps the fleet view through alias resolution — the single
// funnel every node-listing page renders from.
func (s *Server) displayFleet() []displayNode {
	nodes := s.fleetView()
	out := make([]displayNode, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, s.displayNodeView(n))
	}
	return out
}

// displayNodeView resolves one node's model names to public labels.
func (s *Server) displayNodeView(n fleet.NodeView) displayNode {
	d := displayNode{
		NodeView: n,
		Active:   s.label(n.ActiveModel),
	}
	for _, e := range n.Catalog {
		d.Catalog = append(d.Catalog, catalogLabel{modelLabel: s.label(e.Name), Provider: e.Provider})
	}
	for _, r := range n.Resources {
		dr := displayResource{ResourceView: r}
		for _, m := range r.Models {
			dr.Models = append(dr.Models, s.label(m))
		}
		d.Resources = append(d.Resources, dr)
	}
	return d
}

// modelRowDisplay is an audit aggregate row whose model name is resolved to
// its public label for the metrics By-model table.
type modelRowDisplay struct {
	audit.ModelRow
	Label modelLabel
}

// modelRows resolves ByModel aggregate rows for display.
func (s *Server) modelRows(rows []audit.ModelRow) []modelRowDisplay {
	out := make([]modelRowDisplay, 0, len(rows))
	for _, r := range rows {
		out = append(out, modelRowDisplay{ModelRow: r, Label: s.label(r.Model)})
	}
	return out
}

// auditEntryDisplay is one audit row for display: the served model resolved
// to its public label, while ModelRequested stays verbatim — it is the
// client's actual input, and already reads as the alias for alias calls.
type auditEntryDisplay struct {
	audit.Entry
	Served modelLabel
}

// auditEntries resolves audit rows for display.
func (s *Server) auditEntries(entries []audit.Entry) []auditEntryDisplay {
	out := make([]auditEntryDisplay, 0, len(entries))
	for _, e := range entries {
		out = append(out, auditEntryDisplay{Entry: e, Served: s.label(e.ModelServed)})
	}
	return out
}
