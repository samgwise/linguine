// Package alias manages the router's model aliases: operator-owned public
// names for advertised models. Engines like llama-server expose models by
// filesystem path; an alias gives clients a short name to call while the
// raw path stays internal to routing and the dashboard.
//
// The mapping is a database table plus an in-memory copy. The in-memory
// copy is what the /v1 hot path reads (no per-request SQLite query); it is
// loaded at startup and updated only through Create/Remove, which run
// in-process (the admin CLI opens its own store and process, and the
// dashboard handlers share the router's repo instance), so the cache can
// never drift from the table while the router is running. A worker has no
// way to mint an alias or influence what one means — the integrity of the
// mapping rests on operator authority.
package alias

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"sync"
	"time"
)

// aliasPattern is the charset a public alias may use. Paths contain "/" and
// operators' model ids may contain anything, so the alias is deliberately
// restricted: it can never look like a path, collide with one, or confuse
// request-body matching.
var aliasPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// Entry is one alias row, for listings on the CLI and dashboard.
type Entry struct {
	Alias     string
	Model     string
	CreatedAt time.Time
}

// Repo manages the model_aliases table and its in-memory resolver.
type Repo struct {
	db *sql.DB

	mu      sync.RWMutex
	byAlias map[string]string // alias -> target model
	byModel map[string]string // target model -> first-created alias (public name)
}

// NewRepo opens the alias repo, loading existing rows into memory.
func NewRepo(db *sql.DB) (*Repo, error) {
	r := &Repo{
		db:      db,
		byAlias: make(map[string]string),
		byModel: make(map[string]string),
	}
	if err := r.load(); err != nil {
		return nil, err
	}
	return r, nil
}

// load fills the in-memory maps from the table. Insertion order (rowid)
// decides which alias wins as a target's public name, deterministically.
func (r *Repo) load() error {
	rows, err := r.db.Query(`SELECT alias, model FROM model_aliases ORDER BY rowid`)
	if err != nil {
		return fmt.Errorf("alias: load: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var a, m string
		if err := rows.Scan(&a, &m); err != nil {
			return fmt.Errorf("alias: load: %w", err)
		}
		r.byAlias[a] = m
		if _, ok := r.byModel[m]; !ok {
			r.byModel[m] = a
		}
	}
	return rows.Err()
}

// validate reports whether a proposed alias is well-formed and non-empty.
func validate(alias, model string) error {
	if alias == "" {
		return fmt.Errorf("alias: alias is required")
	}
	if !aliasPattern.MatchString(alias) {
		return fmt.Errorf("alias: alias %q must use only letters, digits, dots, underscores and dashes", alias)
	}
	if model == "" {
		return fmt.Errorf("alias: model is required")
	}
	return nil
}

// Create inserts a new alias. A duplicate alias (or a redefinition of an
// existing mapping) is an error: the operator should remove and re-create
// deliberately rather than overwrite in passing.
func (r *Repo) Create(ctx context.Context, alias, model string) error {
	if err := validate(alias, model); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.byAlias[alias]; ok {
		return fmt.Errorf("alias: alias %q already exists (remove it first to redefine)", alias)
	}
	if _, err := r.db.ExecContext(ctx,
		`INSERT INTO model_aliases (alias, model) VALUES (?, ?)`, alias, model); err != nil {
		return fmt.Errorf("alias: insert: %w", err)
	}
	r.byAlias[alias] = model
	if _, ok := r.byModel[model]; !ok {
		r.byModel[model] = alias
	}
	return nil
}

// Remove deletes an alias. It errors when the alias does not exist, so a
// typo'd remove fails loudly instead of pretending to succeed.
func (r *Repo) Remove(ctx context.Context, alias string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	model, ok := r.byAlias[alias]
	if !ok {
		return fmt.Errorf("alias: no alias %q", alias)
	}
	res, err := r.db.ExecContext(ctx, `DELETE FROM model_aliases WHERE alias = ?`, alias)
	if err != nil {
		return fmt.Errorf("alias: remove: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return fmt.Errorf("alias: remove: no rows affected")
	}
	delete(r.byAlias, alias)
	if r.byModel[model] == alias {
		delete(r.byModel, model)
		// A target may hold other aliases; promote the next-created one.
		var next string
		rows, qerr := r.db.Query(`SELECT alias FROM model_aliases WHERE model = ? ORDER BY rowid LIMIT 1`, model)
		if qerr == nil {
			if rows.Next() {
				_ = rows.Scan(&next)
			}
			rows.Close()
		}
		if next != "" {
			r.byModel[model] = next
		}
	}
	return nil
}

// List returns every alias, oldest first (creation order is the public-name
// precedence order).
func (r *Repo) List(ctx context.Context) ([]Entry, error) {
	rows, err := r.db.Query(`SELECT alias, model, created_at FROM model_aliases ORDER BY rowid`)
	if err != nil {
		return nil, fmt.Errorf("alias: list: %w", err)
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.Alias, &e.Model, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("alias: scan: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Lookup resolves a requested model name. When the name is an alias it
// returns its target and true; otherwise ok is false and the caller keeps
// the name as-is. The hot path reads only from memory. A nil Repo (tests
// without alias wiring) resolves nothing.
func (r *Repo) Lookup(model string) (string, bool) {
	if r == nil || model == "" {
		return "", false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	target, ok := r.byAlias[model]
	return target, ok
}

// PublicName returns the public (alias) name a model should be listed under
// on /v1/models, and whether the model is aliased at all. Unaliased models
// list under their real names.
func (r *Repo) PublicName(model string) (string, bool) {
	if r == nil || model == "" {
		return "", false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.byModel[model]
	return a, ok
}

// IsReserved reports whether a name is an alias — a reserved public name.
// Raw worker claims of a reserved name are suppressed from the public
// listing: requests for the alias route only to nodes claiming its target,
// so a worker advertising the public name itself can never shadow the
// mapping or intercept alias traffic.
func (r *Repo) IsReserved(name string) bool {
	if r == nil || name == "" {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.byAlias[name]
	return ok
}
