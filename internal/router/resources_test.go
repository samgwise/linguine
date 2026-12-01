package router

import (
	"context"
	"database/sql"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/samgw/linguine/internal/protocol"
)

// upsertWithResources inserts a node whose heartbeat advertised the given
// managed resources, plus a hot catalog and enrollment token for persistence.
func upsertWithResources(t *testing.T, r *nodeRegistry, id, tokenID string, catalog []protocol.CatalogEntry, resources []protocol.ResourceEntry) {
	t.Helper()
	if tokenID != "" {
		insertEnrollmentToken(t, r.db, tokenID, id)
	}
	r.upsert(&nodeEntry{
		id:        id,
		tokenID:   tokenID,
		pipe:      11,
		catalog:   catalog,
		resources: resources,
		lastSeen:  time.Now(),
	})
}

func TestUpsertStoresResourceAdvertisement(t *testing.T) {
	r := newTestRegistry(t, time.Minute)
	upsertWithResources(t, r, "node-r", "tok-r",
		[]protocol.CatalogEntry{{Name: "whisper-large-v3-turbo", Provider: "whisper"}},
		[]protocol.ResourceEntry{
			{Name: "whisper", State: "ready", Provider: "whisper", Models: []string{"whisper-large-v3-turbo"}},
			{Name: "big-moe", State: "cold", Models: []string{"mixtral-8x7b"}},
		},
	)

	snap := r.snapshot()
	if len(snap) != 1 || len(snap[0].resources) != 2 {
		t.Fatalf("snapshot resources: %+v", snap)
	}
	if snap[0].resources[0].Name != "whisper" || snap[0].resources[0].State != "ready" {
		t.Errorf("whisper entry: got %+v", snap[0].resources[0])
	}
	if snap[0].resources[1].Name != "big-moe" || snap[0].resources[1].State != "cold" {
		t.Errorf("big-moe entry: got %+v", snap[0].resources[1])
	}
}

// TestServerSnapshotCarriesResourceViews proves the dashboard's node view
// exposes a node's managed-resource advertisement.
func TestServerSnapshotCarriesResourceViews(t *testing.T) {
	h := setup(t, time.Minute)
	insertEnrollmentToken(t, h.server.nodes.db, "tok-v", "node-v")
	h.server.nodes.upsert(&nodeEntry{
		id:      "node-v",
		tokenID: "tok-v",
		pipe:    12,
		resources: []protocol.ResourceEntry{
			{Name: "whisper", State: "ready", Provider: "whisper", Models: []string{"whisper-large-v3-turbo"}},
			{Name: "big-moe", State: "failed", Detail: "start timed out"},
		},
		lastSeen: time.Now(),
	})
	views := h.server.NodesSnapshot()
	if len(views) != 1 || len(views[0].Resources) != 2 {
		t.Fatalf("node view resources: %+v", views)
	}
	if views[0].Resources[0].Name != "whisper" || views[0].Resources[0].State != "ready" {
		t.Errorf("view whisper: got %+v", views[0].Resources[0])
	}
	failed := views[0].Resources[1]
	if failed.Name != "big-moe" || failed.State != "failed" || failed.Detail != "start timed out" {
		t.Errorf("view big-moe: got %+v", failed)
	}
}

func TestSyncCatalogTagsResourceRows(t *testing.T) {
	r := newTestRegistry(t, time.Minute)
	upsertWithResources(t, r, "node-tag", "tok-tag",
		// Hot catalog: the ready resource's model and a plain engine model.
		[]protocol.CatalogEntry{
			{Name: "whisper-large-v3-turbo", Provider: "whisper"},
			{Name: "llama-3.1-8b", Provider: "ollama"},
		},
		[]protocol.ResourceEntry{
			{Name: "whisper", State: "ready", Provider: "whisper", Models: []string{"whisper-large-v3-turbo"}},
			{Name: "big-moe", State: "cold", Provider: "moe", Models: []string{"mixtral-8x7b"}},
		},
	)

	type row struct {
		provider string
		model    string
		resource sql.NullString
		state    sql.NullString
	}
	rows, err := r.db.Query(`SELECT provider, model_name, resource, state FROM node_model_catalogs WHERE node_id = 'node-tag' ORDER BY model_name`)
	if err != nil {
		t.Fatalf("query catalog: %v", err)
	}
	defer rows.Close()
	var got []row
	for rows.Next() {
		var v row
		if err := rows.Scan(&v.provider, &v.model, &v.resource, &v.state); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, v)
	}
	if len(got) != 3 {
		t.Fatalf("catalog rows: got %d (%+v) want 3", len(got), got)
	}
	// Rows come back ordered by model name: llama-3.1-8b, mixtral-8x7b,
	// whisper-large-v3-turbo.
	// A plain hot row stays untagged.
	if got[0].model != "llama-3.1-8b" || got[0].provider != "ollama" || got[0].resource.Valid {
		t.Errorf("plain hot row: got %+v, want untagged resource", got[0])
	}
	// Hot row claimed by a ready resource: tagged with resource and state.
	whisper := got[2]
	if whisper.model != "whisper-large-v3-turbo" || !whisper.resource.Valid || whisper.resource.String != "whisper" || !whisper.state.Valid || whisper.state.String != "ready" {
		t.Errorf("ready resource row: got %+v", whisper)
	}
	// Cold capability: its own row, tagged cold, provider from the resource.
	moe := got[1]
	if moe.model != "mixtral-8x7b" || moe.provider != "moe" || !moe.resource.Valid || moe.resource.String != "big-moe" || !moe.state.Valid || moe.state.String != "cold" {
		t.Errorf("cold capability row: got %+v", moe)
	}
}

func TestResourceClaimsFirstResourceWins(t *testing.T) {
	got := resourceClaims([]protocol.ResourceEntry{
		{Name: "a", State: "ready", Models: []string{"m1", "m2"}},
		{Name: "b", State: "cold", Models: []string{"m2"}},
	})
	if len(got) != 2 {
		t.Fatalf("claims: got %d want 2", len(got))
	}
	if got["m2"].name != "a" {
		t.Errorf("m2 claimant: got %q want a (first resource wins)", got["m2"].name)
	}
}

// TestE2EUnmanagedResourceRoutesAsBefore proves the behaviour-neutral
// guarantee: a worker configured entirely through [[resources]] with an
// unmanaged driver routes exactly like the plain [[engines]] shape.
func TestE2EUnmanagedResourceRoutesAsBefore(t *testing.T) {
	h := setup(t, 0)
	h.startCatalogDaemon(t, "node-llama", []string{"llama-3.1-8b"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()
	url := "http://" + ln.Addr().String() + "/v1/chat/completions"

	resp := waitForWorker(t, h, url, `{"model":"llama-3.1-8b","stream":true}`)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != 200 || !strings.Contains(string(body), "node-llama") {
		t.Errorf("unmanaged resource routing: got %d %q", resp.StatusCode, body)
	}
}
