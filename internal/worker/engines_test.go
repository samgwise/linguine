package worker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/samgw/linguine/internal/catalog"
	"github.com/samgw/linguine/internal/engine"
	"github.com/samgw/linguine/internal/protocol"
)

// primedProbe builds a probe pre-loaded with the given model list so tests
// are deterministic (no refresh races).
func primedProbe(t *testing.T, models []string) *catalog.Probe {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		b := []byte(`{"data":[`)
		for i, m := range models {
			if i > 0 {
				b = append(b, ',')
			}
			b = append(b, `{"id":"`...)
			b = append(b, m...)
			b = append(b, `"}`...)
		}
		b = append(b, `]}`...)
		w.Write(b)
	}))
	t.Cleanup(srv.Close)
	p := catalog.NewProbe(srv.URL, catalog.WithRefreshInterval(time.Hour))
	if err := p.Refresh(context.Background()); err != nil {
		t.Fatalf("prime probe: %v", err)
	}
	return p
}

// deadEngine is an engine that must never be dialled by registry tests.
func deadEngine() engine.Engine {
	return engine.NewProxyEngine("http://127.0.0.1:1/v1/chat/completions")
}

func TestRegistryCatalogMergesAndDeduplicates(t *testing.T) {
	r := NewEngineRegistry(
		RegisteredEngine{Name: "ollama", Probe: primedProbe(t, []string{"llama-3.1-8b", "qwen-2.5"})},
		RegisteredEngine{Name: "whisper", Probe: primedProbe(t, []string{"qwen-2.5", "whisper-large-v3"})},
	)
	got := r.Catalog()
	want := []protocol.CatalogEntry{
		{Name: "llama-3.1-8b", Provider: "ollama"},
		{Name: "qwen-2.5", Provider: "ollama"}, // first engine wins the collision
		{Name: "whisper-large-v3", Provider: "whisper"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("catalog: got %v want %v", got, want)
	}
}

func TestRegistryCatalogServesEngineAdvertisesExactlyItsClaims(t *testing.T) {
	r := NewEngineRegistry(RegisteredEngine{
		Name:   "whisper",
		Probe:  primedProbe(t, []string{"unhelpful-junk"}),
		Serves: []string{"whisper-large-v3-turbo"},
	})
	got := r.Catalog()
	want := []protocol.CatalogEntry{{Name: "whisper-large-v3-turbo", Provider: "whisper"}}
	if !slices.Equal(got, want) {
		t.Errorf("catalog: got %v want %v", got, want)
	}
}

func TestRegistrySelectPrefersServesClaimOverProbe(t *testing.T) {
	// Both engines can serve the model, but the serves claim is the
	// operator's explicit routing instruction and must win.
	servesEngine := RegisteredEngine{Name: "whisper", Engine: deadEngine(), Serves: []string{"whisper-large-v3"}}
	ollama := RegisteredEngine{Name: "ollama", Engine: deadEngine(), Probe: primedProbe(t, []string{"whisper-large-v3"})}
	r := NewEngineRegistry(ollama, servesEngine)
	if got := r.Select("whisper-large-v3"); got.Name != "whisper" {
		t.Errorf("select: got %q want whisper (serves claim must win)", got.Name)
	}
}

func TestRegistrySelectFirstCatchAllWinsCollision(t *testing.T) {
	a := RegisteredEngine{Name: "engine-1", Engine: deadEngine(), Probe: primedProbe(t, []string{"llama-3.1-8b"})}
	b := RegisteredEngine{Name: "engine-2", Engine: deadEngine(), Probe: primedProbe(t, []string{"llama-3.1-8b"})}
	r := NewEngineRegistry(a, b)
	if got := r.Select("llama-3.1-8b"); got.Name != "engine-1" {
		t.Errorf("select: got %q want engine-1 (first catch-all wins)", got.Name)
	}
}

func TestRegistrySelectUnknownModelFallsBackToFirst(t *testing.T) {
	a := RegisteredEngine{Name: "engine-1", Engine: deadEngine(), Probe: primedProbe(t, []string{"llama-3.1-8b"})}
	b := RegisteredEngine{Name: "engine-2", Engine: deadEngine(), Probe: primedProbe(t, []string{"mistral-7b"})}
	r := NewEngineRegistry(a, b)
	for _, model := range []string{"gpt-4o", ""} {
		if got := r.Select(model); got.Name != "engine-1" {
			t.Errorf("select(%q): got %q want engine-1 (first engine is the fallback)", model, got.Name)
		}
	}
}

func TestRegistryEmptyReturnsNil(t *testing.T) {
	if got := NewEngineRegistry().Select("llama"); got != nil {
		t.Errorf("empty registry select: got %+v want nil", got)
	}
	if got := NewEngineRegistry().Catalog(); got != nil {
		t.Errorf("empty registry catalog: got %v want nil", got)
	}
}
