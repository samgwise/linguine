package alias

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/samgw/linguine/internal/store"
)

func newTestRepo(t *testing.T) *Repo {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "alias-test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repo, err := NewRepo(st.DB())
	if err != nil {
		t.Fatalf("new repo: %v", err)
	}
	return repo
}

func TestCreateAndLookup(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()
	if err := r.Create(ctx, "qwen-flash", "/Users/mluser/models/Qwen3.8-Flash-Next-4bit"); err != nil {
		t.Fatalf("create: %v", err)
	}
	target, ok := r.Lookup("qwen-flash")
	if !ok || target != "/Users/mluser/models/Qwen3.8-Flash-Next-4bit" {
		t.Errorf("lookup: got %q (ok=%v), want the target model", target, ok)
	}
	// A real (non-alias) model name resolves to nothing — the caller keeps it.
	if _, ok := r.Lookup("/Users/mluser/models/Qwen3.8-Flash-Next-4bit"); ok {
		t.Error("the target itself must not resolve as an alias")
	}
	// Aliases are not transitive.
	if _, ok := r.Lookup(""); ok {
		t.Error("empty name must not resolve")
	}
}

func TestCreateValidation(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()
	cases := []struct {
		name  string
		alias string
		model string
	}{
		{"path-like alias", "/etc/models/qwen", "x"},
		{"empty alias", "", "x"},
		{"empty model", "qwen", ""},
		{"spaces in alias", "qwen flash", "x"},
		{"slash in alias", "models/qwen", "x"},
	}
	for _, tc := range cases {
		if err := r.Create(ctx, tc.alias, tc.model); err == nil {
			t.Errorf("%s: expected error", tc.name)
		}
	}
}

func TestCreateDuplicateIsAnError(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()
	if err := r.Create(ctx, "qwen-flash", "/a"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := r.Create(ctx, "qwen-flash", "/b"); err == nil {
		t.Error("redefining an alias should error (remove first)")
	}
	if got, _ := r.Lookup("qwen-flash"); got != "/a" {
		t.Errorf("lookup after rejected redefinition: got %q, want /a", got)
	}
}

func TestRemoveAndPublicNamePrecedence(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()
	// Two aliases for one target: the first-created is the public name.
	if err := r.Create(ctx, "qwen-flash", "/models/qwen"); err != nil {
		t.Fatalf("create 1: %v", err)
	}
	if err := r.Create(ctx, "qwen", "/models/qwen"); err != nil {
		t.Fatalf("create 2: %v", err)
	}
	if pub, ok := r.PublicName("/models/qwen"); !ok || pub != "qwen-flash" {
		t.Errorf("public name: got %q (ok=%v), want qwen-flash (first created wins)", pub, ok)
	}

	// Remove the public one; the other alias is promoted.
	if err := r.Remove(ctx, "qwen-flash"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if pub, ok := r.PublicName("/models/qwen"); !ok || pub != "qwen" {
		t.Errorf("public name after removal: got %q (ok=%v), want qwen", pub, ok)
	}
	if _, ok := r.Lookup("qwen-flash"); ok {
		t.Error("removed alias must not resolve")
	}
	if !r.IsReserved("qwen") {
		t.Error("the surviving alias should still be reserved")
	}

	// Removing an unknown alias errors loudly.
	if err := r.Remove(ctx, "nope"); err == nil {
		t.Error("removing an unknown alias should error")
	}

	// After removing every alias for a target it is no longer aliased.
	if err := r.Remove(ctx, "qwen"); err != nil {
		t.Fatalf("remove 2: %v", err)
	}
	if _, ok := r.PublicName("/models/qwen"); ok {
		t.Error("unaliased target should have no public name")
	}
}

func TestIsReserved(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()
	if r.IsReserved("qwen-flash") {
		t.Error("unknown name should not be reserved")
	}
	if err := r.Create(ctx, "qwen-flash", "/models/qwen"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if !r.IsReserved("qwen-flash") {
		t.Error("an alias name should be reserved")
	}
	if r.IsReserved("/models/qwen") {
		t.Error("the target is not reserved — it is a real advertised name")
	}
}

func TestPersistenceAcrossRepos(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "alias-persist.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	r1, err := NewRepo(st.DB())
	if err != nil {
		t.Fatalf("repo 1: %v", err)
	}
	if err := r1.Create(ctx, "qwen-flash", "/models/qwen"); err != nil {
		t.Fatalf("create: %v", err)
	}
	// A fresh repo (router restart) loads the mapping from the table.
	r2, err := NewRepo(st.DB())
	if err != nil {
		t.Fatalf("repo 2: %v", err)
	}
	if target, ok := r2.Lookup("qwen-flash"); !ok || target != "/models/qwen" {
		t.Errorf("lookup after reload: got %q (ok=%v), want /models/qwen", target, ok)
	}
	if pub, ok := r2.PublicName("/models/qwen"); !ok || pub != "qwen-flash" {
		t.Errorf("public name after reload: got %q (ok=%v), want qwen-flash", pub, ok)
	}
}

func TestNilRepoResolvesNothing(t *testing.T) {
	var r *Repo
	if _, ok := r.Lookup("x"); ok {
		t.Error("nil repo must not resolve aliases")
	}
	if _, ok := r.PublicName("x"); ok {
		t.Error("nil repo must not resolve public names")
	}
	if r.IsReserved("x") {
		t.Error("nil repo must not reserve names")
	}
}
