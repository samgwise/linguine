// Package capability manages the profile registry behind the ingress's
// requirements-based routing (vision.md §5): a named profile bundles an
// ordered candidate model list plus the capability flags flag-shaped
// requests match against. Resolution turns a request's `requirements` into
// an ordered candidate set; the cost-aware balancer then picks the cheapest
// node across the union of nodes claiming any candidate.
//
// Rows are operator-authored (admin CLI now, dashboard later) and mirrored
// in-memory at startup, so the /v1 hot path never touches SQLite — the same
// shape as the alias repo. Profiles persist across router restarts.
package capability

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"sync"

	"github.com/samgw/linguine/internal/protocol"
)

// Profile is one registry row.
type Profile struct {
	// Name identifies the profile for requirements.profile references.
	Name string
	// Candidates lists model names in preference order: when node scores
	// tie across candidates, the earlier candidate wins.
	Candidates []string
	// Capabilities are the flag values flag-shaped requirements match
	// against (e.g. {"coding": true, "vision": false, "reasoning": "high"}).
	Capabilities map[string]any
	// Constraints is the raw JSON object reserved for candidate-side
	// filtering (e.g. min_context) once the catalog carries model metadata.
	Constraints map[string]any
}

// Repo manages the capability_profiles table and its in-memory resolver.
type Repo struct {
	db *sql.DB

	mu     sync.RWMutex
	order  []string            // profile names in creation order
	byName map[string]*Profile // profile name -> row
}

// NewRepo opens the profile registry, loading existing rows into memory.
func NewRepo(db *sql.DB) (*Repo, error) {
	r := &Repo{db: db, byName: make(map[string]*Profile)}
	if err := r.load(); err != nil {
		return nil, err
	}
	return r, nil
}

// load fills the in-memory map from the table, creation order preserved.
func (r *Repo) load() error {
	rows, err := r.db.Query(`SELECT profile, candidates, capabilities, constraints FROM capability_profiles ORDER BY rowid`)
	if err != nil {
		return fmt.Errorf("capability: load: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, candidates, capabilities, constraints string
		if err := rows.Scan(&name, &candidates, &capabilities, &constraints); err != nil {
			return fmt.Errorf("capability: load: %w", err)
		}
		p, err := decodeProfile(name, candidates, capabilities, constraints)
		if err != nil {
			// A malformed row (hand-edited) is skipped loudly, not fatal:
			// one bad profile must not take the registry down.
			log.Printf("[capability] skipping malformed profile %q: %v", name, err)
			continue
		}
		r.order = append(r.order, name)
		r.byName[name] = p
	}
	return rows.Err()
}

func decodeProfile(name, candidates, capabilities, constraints string) (*Profile, error) {
	p := &Profile{Name: name}
	if err := json.Unmarshal([]byte(candidates), &p.Candidates); err != nil {
		return nil, fmt.Errorf("candidates: %w", err)
	}
	if err := json.Unmarshal([]byte(capabilities), &p.Capabilities); err != nil {
		return nil, fmt.Errorf("capabilities: %w", err)
	}
	if err := json.Unmarshal([]byte(constraints), &p.Constraints); err != nil {
		return nil, fmt.Errorf("constraints: %w", err)
	}
	if len(p.Candidates) == 0 {
		return nil, fmt.Errorf("candidates must list at least one model")
	}
	// Deduplicate preserving order — the order is the operator's preference
	// (the tie-break when node scores tie across candidates).
	seen := make(map[string]bool, len(p.Candidates))
	kept := make([]string, 0, len(p.Candidates))
	for _, c := range p.Candidates {
		if c != "" && !seen[c] {
			seen[c] = true
			kept = append(kept, c)
		}
	}
	p.Candidates = kept
	return p, nil
}

// Create inserts a new profile. A duplicate name is an error: redefine
// deliberately via Remove + Create.
func (r *Repo) Create(ctx context.Context, p Profile) error {
	if p.Name == "" {
		return fmt.Errorf("capability: profile name is required")
	}
	if len(p.Candidates) == 0 {
		return fmt.Errorf("capability: profile %q needs at least one candidate model", p.Name)
	}
	capJSON, err := json.Marshal(p.Capabilities)
	if err != nil {
		return fmt.Errorf("capability: capabilities: %w", err)
	}
	conJSON, err := json.Marshal(p.Constraints)
	if err != nil {
		return fmt.Errorf("capability: constraints: %w", err)
	}
	candJSON, err := json.Marshal(p.Candidates)
	if err != nil {
		return fmt.Errorf("capability: candidates: %w", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.byName[p.Name]; ok {
		return fmt.Errorf("capability: profile %q already exists (remove it first to redefine)", p.Name)
	}
	if _, err := r.db.ExecContext(ctx,
		`INSERT INTO capability_profiles (profile, candidates, capabilities, constraints) VALUES (?, ?, ?, ?)`,
		p.Name, candJSON, capJSON, conJSON,
	); err != nil {
		return fmt.Errorf("capability: insert: %w", err)
	}
	stored, _ := decodeProfile(p.Name, string(candJSON), string(capJSON), string(conJSON))
	r.order = append(r.order, p.Name)
	r.byName[p.Name] = stored
	return nil
}

// Remove deletes a profile, erroring when it does not exist.
func (r *Repo) Remove(ctx context.Context, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.byName[name]; !ok {
		return fmt.Errorf("capability: no profile %q", name)
	}
	res, err := r.db.ExecContext(ctx, `DELETE FROM capability_profiles WHERE profile = ?`, name)
	if err != nil {
		return fmt.Errorf("capability: remove: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return fmt.Errorf("capability: remove: no rows affected")
	}
	delete(r.byName, name)
	r.order = slices.DeleteFunc(r.order, func(s string) bool { return s == name })
	return nil
}

// List returns every profile, oldest first.
func (r *Repo) List(ctx context.Context) ([]Profile, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Profile, 0, len(r.order))
	for _, name := range r.order {
		out = append(out, *r.byName[name])
	}
	return out, nil
}

// Resolve turns a request's requirements into an ordered candidate model
// set. A requirements object naming `profile` resolves that row directly;
// flag-shaped requirements match the first profile (creation order) whose
// capabilities agree with every requested key. It returns the candidates,
// the profile that matched (for attribution), and ok=false when the
// requirements match no profile (or name a missing one).
func (r *Repo) Resolve(reqs protocol.Requirements) (candidates []string, profile string, ok bool) {
	if r == nil || len(reqs.Flags) == 0 && reqs.Profile == "" {
		return nil, "", false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if reqs.Profile != "" {
		p, found := r.byName[reqs.Profile]
		if !found {
			return nil, "", false
		}
		return slices.Clone(p.Candidates), p.Name, true
	}
	for _, name := range r.order {
		p := r.byName[name]
		if matches(p.Capabilities, reqs.Flags) {
			return slices.Clone(p.Candidates), p.Name, true
		}
	}
	return nil, "", false
}

// matches reports whether every requested flag agrees with the profile's
// capabilities: the key must exist and carry an equal value.
func matches(capabilities, flags map[string]any) bool {
	for k, want := range flags {
		have, ok := capabilities[k]
		if !ok || !deepEqual(have, want) {
			return false
		}
	}
	return true
}

// deepEqual compares two decoded JSON values (numbers are float64 on both
// sides, so plain comparison is type-exact).
func deepEqual(a, b any) bool {
	switch av := a.(type) {
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case float64:
		bv, ok := b.(float64)
		return ok && av == bv
	case []any:
		bv, ok := b.([]any)
		return ok && slices.EqualFunc(av, bv, deepEqual)
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, v := range av {
			w, ok := bv[k]
			if !ok || !deepEqual(v, w) {
				return false
			}
		}
		return true
	default:
		return false
	}
}
