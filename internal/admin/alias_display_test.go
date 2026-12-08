package admin

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/samgw/linguine/internal/alias"
	"github.com/samgw/linguine/internal/audit"
	"github.com/samgw/linguine/internal/auth"
	"github.com/samgw/linguine/internal/fleet"
	"github.com/samgw/linguine/internal/store"
)

// newAliasDisplayServer builds a dashboard wired to a real alias repo and a
// fixed node view advertising one aliased model (/models/qwen → qwen-flash)
// and one unaliased model, so tests can assert both renderings. Returns the
// server, the database handle and a signed session cookie.
func newAliasDisplayServer(t *testing.T) (*Server, *sql.DB, string) {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "alias-display.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	db := st.DB()
	repo, err := alias.NewRepo(db)
	if err != nil {
		t.Fatalf("alias repo: %v", err)
	}
	if err := repo.Create(context.Background(), "qwen-flash", "/models/qwen"); err != nil {
		t.Fatalf("seed alias: %v", err)
	}
	keys := auth.NewAPIKeyRepo(db)
	raw := auth.GenerateAPIKey()
	ak, err := keys.Create(context.Background(), "admin-key", raw, "admin")
	if err != nil {
		t.Fatalf("create admin key: %v", err)
	}
	auditRepo := audit.NewRepo(db, 64)
	t.Cleanup(func() { _ = auditRepo.Close() })

	srv := New(Deps{
		Keys:    keys,
		Audit:   auditRepo,
		Aliases: repo,
		Nodes: func() []fleet.NodeView {
			return []fleet.NodeView{{
				ID:          "node-1",
				Status:      "online",
				ActiveModel: "/models/qwen",
				Catalog: []fleet.CatalogEntry{
					{Name: "/models/qwen", Provider: "llama-server"},
					{Name: "mistral-7b", Provider: "llama-server"},
				},
				Resources: []fleet.ResourceView{{
					Name:   "llama-server",
					State:  "ready",
					Models: []string{"/models/qwen"},
				}},
				LastHeartbeat: time.Now(),
			}}
		},
		Listen:        "127.0.0.1:0",
		SessionSecret: []byte(testSecret),
	})
	return srv, db, srv.issueSessionCookie(ak.ID)
}

// getAdminPage fetches an authenticated admin page, returning its body.
func getAdminPage(t *testing.T, srv *Server, cookie, path string, htmx bool) string {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Cookie", cookieName+"="+cookie)
	if htmx {
		req.Header.Set("HX-Request", "true")
	}
	resp, err := srv.App().Test(req)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: got %d, want 200", path, resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

// TestAliasDisplayLabelsNodePages checks the public name renders with an
// alias chip (its tooltip naming the raw model) on the home, nodes and node
// detail pages, while unaliased names render unchanged without a chip.
func TestAliasDisplayLabelsNodePages(t *testing.T) {
	srv, _, cookie := newAliasDisplayServer(t)

	// Every page shows the active model, so every page labels the alias.
	bodies := make(map[string]string)
	for _, path := range []string{"/admin", "/admin/nodes", "/admin/nodes/node-1"} {
		bodies[path] = getAdminPage(t, srv, cookie, path, false)
		body := bodies[path]
		if !strings.Contains(body, "qwen-flash") {
			t.Errorf("%s should show the public alias name qwen-flash", path)
		}
		if !strings.Contains(body, `title="alias for /models/qwen"`) {
			t.Errorf("%s should carry an alias chip whose tooltip names the raw model", path)
		}
		if strings.Contains(body, `title="alias for mistral-7b"`) {
			t.Errorf("%s must not chip the unaliased model", path)
		}
	}
	// The home fleet table has no catalog column; only the node pages list
	// catalog entries, where the unaliased model must appear unchipped.
	for _, path := range []string{"/admin/nodes", "/admin/nodes/node-1"} {
		if !strings.Contains(bodies[path], "mistral-7b") {
			t.Errorf("%s should still render the unaliased model mistral-7b", path)
		}
	}

	// The htmx polling fragment renders the same labelling without chrome.
	frag := getAdminPage(t, srv, cookie, "/admin/nodes", true)
	if !strings.Contains(frag, "qwen-flash") || !strings.Contains(frag, `title="alias for /models/qwen"`) {
		t.Error("nodes fragment should label the aliased model with its public name and chip")
	}
}

// TestAliasDisplayMetricsAndAudit checks the metrics By-model table and the
// audit log's served column resolve to the public name, with the requested
// name left verbatim as the client sent it.
func TestAliasDisplayMetricsAndAudit(t *testing.T) {
	srv, db, cookie := newAliasDisplayServer(t)
	if _, err := db.Exec(
		`INSERT INTO request_audit_logs (model_requested, model_served, status_code) VALUES ('qwen-flash', '/models/qwen', 200)`,
	); err != nil {
		t.Fatalf("insert audit: %v", err)
	}

	metrics := getAdminPage(t, srv, cookie, "/admin/metrics", false)
	if !strings.Contains(metrics, "qwen-flash") {
		t.Error("metrics by-model table should show the public alias name")
	}
	if !strings.Contains(metrics, `title="alias for /models/qwen"`) {
		t.Error("metrics by-model row should carry the alias chip tooltip")
	}

	logBody := getAdminPage(t, srv, cookie, "/admin/audit", false)
	if !strings.Contains(logBody, "qwen-flash / qwen-flash") {
		t.Errorf("audit req/served should read the client name over the public served name, got %s", logBody)
	}
	if !strings.Contains(logBody, `title="alias for /models/qwen"`) {
		t.Error("audit served model should carry the alias chip tooltip")
	}
}
