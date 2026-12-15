package router

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/samgw/linguine/internal/mesh"
	"github.com/samgw/linguine/internal/protocol"
)

// seedCatalog upserts a node into the live registry with the given catalog
// and resources, as a heartbeat would. The pipe id must be unique per node —
// upsert retires whatever node previously held the pipe, as it would for a
// worker that reconnected.
func seedCatalog(t *testing.T, h *testHarness, id string, pipe mesh.PipeID, lastSeen time.Time, catalog []protocol.CatalogEntry, resources []protocol.ResourceEntry) {
	t.Helper()
	h.server.nodes.upsert(&nodeEntry{
		id:          id,
		tokenID:     "seed",
		pipe:        pipe,
		catalog:     catalog,
		resources:   resources,
		activeModel: firstModel(catalog),
		lastSeen:    lastSeen,
	})
}

func firstModel(catalog []protocol.CatalogEntry) string {
	if len(catalog) > 0 {
		return catalog[0].Name
	}
	return ""
}

// TestModelsListRequiresAuth checks the listing sits behind the same client
// key check as the rest of the /v1 ingress.
func TestModelsListRequiresAuth(t *testing.T) {
	h := setup(t, 0)
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	resp, err := h.server.App().Test(req)
	if err != nil {
		t.Fatalf("app test: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status: got %d, want %d", resp.StatusCode, http.StatusUnauthorized)
	}
}

// TestModelsListUnion checks the federation rules: hot catalogs first in
// advertisement order, cold resource capabilities after, deduplicated by
// model name with the first claim winning, and stale nodes excluded.
func TestModelsListUnion(t *testing.T) {
	h := setup(t, 0)
	now := h.server.nodes.clk.Now()
	seedCatalog(t, h, "node-a", 1, now,
		[]protocol.CatalogEntry{
			{Name: "llama-3.1-8b", Provider: "ollama"},
			{Name: "mistral-7b", Provider: "ollama"},
		},
		[]protocol.ResourceEntry{
			{Name: "whisper", State: "cold", Provider: "whisper", Models: []string{"whisper-tiny.en"}},
		})
	seedCatalog(t, h, "node-b", 2, now,
		[]protocol.CatalogEntry{
			// A same-named hot model on a second node: the first claim wins.
			{Name: "llama-3.1-8b", Provider: "llama-server"},
		},
		nil)
	// A stale node's claims must not appear.
	seedCatalog(t, h, "node-stale", 3, now.Add(-time.Minute),
		[]protocol.CatalogEntry{{Name: "stale-model", Provider: "x"}}, nil)

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+h.key)
	resp, err := h.server.App().Test(req)
	if err != nil {
		t.Fatalf("app test: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d, want %d", resp.StatusCode, http.StatusOK)
	}
	var got struct {
		Object string `json:"object"`
		Data   []struct {
			ID      string `json:"id"`
			Object  string `json:"object"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Object != "list" {
		t.Errorf("object: got %q, want list", got.Object)
	}
	var ids []string
	for _, m := range got.Data {
		ids = append(ids, m.ID)
		if m.Object != "model" {
			t.Errorf("model %s: object %q, want \"model\"", m.ID, m.Object)
		}
	}
	want := []string{"llama-3.1-8b", "mistral-7b", "whisper-tiny.en"}
	if len(ids) != len(want) {
		t.Fatalf("models: got %v, want %v (stale node's models must be excluded)", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Errorf("models[%d]: got %q, want %q", i, ids[i], want[i])
		}
	}
	// Attribution: hot models carry the first claiming engine, cold
	// capabilities carry their resource's provider.
	if got.Data[0].OwnedBy != "ollama" {
		t.Errorf("llama-3.1-8b owned_by: got %q, want ollama (first claim wins)", got.Data[0].OwnedBy)
	}
	if got.Data[2].OwnedBy != "whisper" {
		t.Errorf("whisper-tiny.en owned_by: got %q, want whisper", got.Data[2].OwnedBy)
	}
}

// TestModelsListEmptyFleet checks an empty fleet answers 200 with an empty
// data array (not null), which is what client libraries expect to iterate.
func TestModelsListEmptyFleet(t *testing.T) {
	h := setup(t, 0)
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+h.key)
	resp, err := h.server.App().Test(req)
	if err != nil {
		t.Fatalf("app test: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if !strings.Contains(string(body), `"data":[]`) {
		t.Errorf("empty fleet should answer with an empty data array, got %s", string(body))
	}
}
