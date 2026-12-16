package capability

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/samgw/linguine/internal/protocol"
	"github.com/samgw/linguine/internal/store"
)

func newTestRepo(t *testing.T) *Repo {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "capability-test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	r, err := NewRepo(st.DB())
	if err != nil {
		t.Fatalf("new repo: %v", err)
	}
	return r
}

func TestResolveNamedProfile(t *testing.T) {
	r := newTestRepo(t)
	if err := r.Create(context.Background(), Profile{
		Name:       "coding-small",
		Candidates: []string{"deepseek-coder-6.7b", "qwen-coder-7b"},
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	cands, profile, ok := r.Resolve(protocol.Requirements{Profile: "coding-small"})
	if !ok || profile != "coding-small" || !slices.Equal(cands, []string{"deepseek-coder-6.7b", "qwen-coder-7b"}) {
		t.Errorf("named resolve: got %v/%q/%v", cands, profile, ok)
	}
	// Candidate order is the operator's preference — it must survive.
	if cands[0] != "deepseek-coder-6.7b" {
		t.Errorf("candidate order: got %v", cands)
	}
	if _, _, ok := r.Resolve(protocol.Requirements{Profile: "ghost"}); ok {
		t.Error("unknown profile: expected no resolution")
	}
}

func TestResolveFlagMatch(t *testing.T) {
	r := newTestRepo(t)
	if err := r.Create(context.Background(), Profile{
		Name:         "coding",
		Candidates:   []string{"deepseek-coder-6.7b"},
		Capabilities: map[string]any{"coding": true, "vision": false},
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := r.Create(context.Background(), Profile{
		Name:         "vision",
		Candidates:   []string{"gemma-vision"},
		Capabilities: map[string]any{"vision": true},
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	// Flag-shaped requirements match the first profile (creation order)
	// whose capabilities agree with every requested key.
	cands, profile, ok := r.Resolve(protocol.Requirements{Flags: map[string]any{"coding": true}})
	if !ok || profile != "coding" || len(cands) != 1 {
		t.Errorf("flag match: got %v/%q/%v", cands, profile, ok)
	}
	// A key the profile does not declare never matches.
	if _, _, ok := r.Resolve(protocol.Requirements{Flags: map[string]any{"reasoning": "high"}}); ok {
		t.Error("undeclared key: expected no match")
	}
	// A disagreeing value never matches.
	if _, _, ok := r.Resolve(protocol.Requirements{Flags: map[string]any{"coding": false}}); ok {
		t.Error("disagreeing value: expected no match")
	}
	// Every requested key must agree.
	if _, _, ok := r.Resolve(protocol.Requirements{Flags: map[string]any{"coding": true, "vision": true}}); ok {
		t.Error("partially matching flags: expected no match")
	}
	// Empty requirements resolve nothing.
	if _, _, ok := r.Resolve(protocol.Requirements{}); ok {
		t.Error("empty requirements: expected no match")
	}
}

func TestCreateRejectsInvalidProfiles(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()
	if err := r.Create(ctx, Profile{Name: "", Candidates: []string{"m"}}); err == nil {
		t.Error("expected error for a missing profile name")
	}
	if err := r.Create(ctx, Profile{Name: "p", Candidates: nil}); err == nil {
		t.Error("expected error for missing candidates")
	}
	if err := r.Create(ctx, Profile{Name: "p", Candidates: []string{"m"}}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := r.Create(ctx, Profile{Name: "p", Candidates: []string{"m"}}); err == nil {
		t.Error("expected error for a duplicate profile")
	}
}

// TestMalformedRowsSkippedAndOrderPreserved: a hand-edited row must not take
// the registry down, and creation order governs flag matching.
func TestMalformedRowsSkippedAndOrderPreserved(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "capability-test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	// A malformed row (invalid candidates JSON) written behind the repo's back.
	if _, err := st.DB().Exec(
		`INSERT INTO capability_profiles (profile, candidates) VALUES ('broken', 'not json')`,
	); err != nil {
		t.Fatalf("insert malformed: %v", err)
	}
	r, err := NewRepo(st.DB())
	if err != nil {
		t.Fatalf("new repo: %v", err)
	}
	if err := r.Create(ctx, Profile{
		Name:         "good",
		Candidates:   []string{"m1", "m1", "m2"}, // duplicates deduplicate in order
		Capabilities: map[string]any{"coding": true},
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	cands, _, ok := r.Resolve(protocol.Requirements{Flags: map[string]any{"coding": true}})
	if !ok || !slices.Equal(cands, []string{"m1", "m2"}) {
		t.Errorf("resolve past a malformed row: got %v/%v", cands, ok)
	}
}

func TestRemoveAndList(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()
	if err := r.Create(ctx, Profile{Name: "a", Candidates: []string{"m1"}}); err != nil {
		t.Fatalf("create a: %v", err)
	}
	if err := r.Create(ctx, Profile{Name: "b", Candidates: []string{"m2"}}); err != nil {
		t.Fatalf("create b: %v", err)
	}
	profiles, err := r.List(ctx)
	if err != nil || len(profiles) != 2 || profiles[0].Name != "a" {
		t.Fatalf("list: got %v/%v", profiles, err)
	}
	if err := r.Remove(ctx, "a"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := r.Remove(ctx, "a"); err == nil {
		t.Error("expected an error removing a missing profile")
	}
	if profiles, err = r.List(ctx); err != nil || len(profiles) != 1 || profiles[0].Name != "b" {
		t.Errorf("list after remove: got %v/%v", profiles, err)
	}
}
