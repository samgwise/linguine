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

	"github.com/samgw/linguine/internal/alias"
	"github.com/samgw/linguine/internal/audit"
	"github.com/samgw/linguine/internal/auth"
	"github.com/samgw/linguine/internal/store"
)

// newAliasServer builds a dashboard wired to a real alias repo, key repo and
// audit repo over a fresh database, returning the db handle for assertions.
func newAliasServer(t *testing.T) (*Server, *alias.Repo, *sql.DB) {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "alias-dash.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repo, err := alias.NewRepo(st.DB())
	if err != nil {
		t.Fatalf("alias repo: %v", err)
	}
	srv := New(Deps{
		Keys:          auth.NewAPIKeyRepo(st.DB()),
		Audit:         audit.NewRepo(st.DB(), 64),
		Aliases:       repo,
		Listen:        "127.0.0.1:0",
		SessionSecret: []byte(testSecret),
	})
	return srv, repo, st.DB()
}

// loginOperator mints an admin key directly in the repo and signs in through
// the login flow, returning the session cookie value.
func loginOperator(t *testing.T, srv *Server, db *sql.DB) string {
	t.Helper()
	keys := auth.NewAPIKeyRepo(db)
	raw := auth.GenerateAPIKey()
	if _, err := keys.Create(context.Background(), "dash-admin", raw, "admin"); err != nil {
		t.Fatalf("create admin key: %v", err)
	}
	login := httptest.NewRequest("POST", "/admin/login", strings.NewReader("password="+raw))
	login.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := srv.App().Test(login)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer resp.Body.Close()
	var cookie string
	for _, c := range resp.Cookies() {
		if c.Name == cookieName {
			cookie = c.Value
		}
	}
	if cookie == "" {
		t.Fatal("session cookie not set")
	}
	return cookie
}

// TestAliasesCreateAndList checks the happy path: the create redirects back,
// the mapping is listed, and an audit event records it.
func TestAliasesCreateAndList(t *testing.T) {
	srv, repo, db := newAliasServer(t)
	if err := repo.Create(context.Background(), "seeded", "/models/seeded"); err != nil {
		t.Fatalf("seed alias: %v", err)
	}
	cookie := loginOperator(t, srv, db)

	req := httptest.NewRequest("POST", "/admin/aliases", strings.NewReader("alias=qwen-flash&model=/models/qwen"))
	req.Header.Set("Cookie", cookieName+"="+cookie)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := srv.App().Test(req)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/admin/aliases" {
		t.Fatalf("create: got %d (location %q), want 303 to /admin/aliases", resp.StatusCode, resp.Header.Get("Location"))
	}

	page := httptest.NewRequest("GET", "/admin/aliases", nil)
	page.Header.Set("Cookie", cookieName+"="+cookie)
	pageResp, err := srv.App().Test(page)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	defer pageResp.Body.Close()
	body, _ := io.ReadAll(pageResp.Body)
	for _, want := range []string{"qwen-flash", "/models/qwen", "seeded"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("aliases page should list %q, got %s", want, string(body))
		}
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM admin_audit_logs WHERE event = 'alias_created'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("alias_created audit rows: got %d, err %v; want 1", n, err)
	}
}

// TestAliasesCreateValidation checks the error flashes: missing fields,
// path-like aliases and duplicates never create a mapping.
func TestAliasesCreateValidation(t *testing.T) {
	srv, repo, db := newAliasServer(t)
	if err := repo.Create(context.Background(), "taken", "/models/taken"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	cookie := loginOperator(t, srv, db)

	cases := []struct {
		name   string
		form   string
		expect string
	}{
		{"missing model", "alias=qwen", "alias+and+model+are+required"},
		{"path-like alias", "alias=%2Fmodels%2Fqwen&model=x", "must+use+only+letters"},
		{"duplicate alias", "alias=taken&model=%2Fmodels%2Fother", "already+exists"},
	}
	for _, tc := range cases {
		req := httptest.NewRequest("POST", "/admin/aliases", strings.NewReader(tc.form))
		req.Header.Set("Cookie", cookieName+"="+cookie)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := srv.App().Test(req)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		resp.Body.Close()
		if loc := resp.Header.Get("Location"); !strings.Contains(loc, tc.expect) {
			t.Errorf("%s: location %q, want the %q flash", tc.name, loc, tc.expect)
		}
	}
	// None of the failed attempts created a mapping or an audit event.
	entries, err := repo.List(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(entries) != 1 || entries[0].Alias != "taken" {
		t.Errorf("failed attempts must not create mappings, got %v", entries)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM admin_audit_logs WHERE event = 'alias_created'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("alias_created audit rows after failures: got %d, err %v; want 0", n, err)
	}
}

// TestAliasesRemove checks removal from the page with its audit event, and
// that an unknown alias errors rather than pretending to succeed.
func TestAliasesRemove(t *testing.T) {
	srv, repo, db := newAliasServer(t)
	if err := repo.Create(context.Background(), "qwen-flash", "/models/qwen"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	cookie := loginOperator(t, srv, db)

	req := httptest.NewRequest("POST", "/admin/aliases/qwen-flash/remove", nil)
	req.Header.Set("Cookie", cookieName+"="+cookie)
	resp, err := srv.App().Test(req)
	if err != nil {
		t.Fatalf("remove: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/admin/aliases" {
		t.Fatalf("remove: got %d (location %q), want 303 to /admin/aliases", resp.StatusCode, resp.Header.Get("Location"))
	}
	if _, ok := repo.Lookup("qwen-flash"); ok {
		t.Error("alias should be gone after remove")
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM admin_audit_logs WHERE event = 'alias_removed'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("alias_removed audit rows: got %d, err %v; want 1", n, err)
	}

	req2 := httptest.NewRequest("POST", "/admin/aliases/nope/remove", nil)
	req2.Header.Set("Cookie", cookieName+"="+cookie)
	resp2, err := srv.App().Test(req2)
	if err != nil {
		t.Fatalf("remove unknown: %v", err)
	}
	resp2.Body.Close()
	if loc := resp2.Header.Get("Location"); !strings.Contains(loc, "no+such+alias") {
		t.Errorf("remove unknown: location %q, want the no-such-alias flash", loc)
	}
}
