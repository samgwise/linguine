package admin

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/samgw/linguine/internal/auth"
)

// mintAdminUser drives the create → single-use reveal flow for an admin
// user named name, returning the raw key. The caller owns the assertion
// burden for the reveal page's specifics.
func mintAdminUser(t *testing.T, srv *Server, cookie, name string) string {
	t.Helper()
	req := httptest.NewRequest("POST", "/admin/users", strings.NewReader("name="+name))
	req.Header.Set("Cookie", cookieName+"="+cookie)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := srv.App().Test(req)
	if err != nil {
		t.Fatalf("create admin user: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create admin user: got %d, want %d", resp.StatusCode, http.StatusSeeOther)
	}
	loc := resp.Header.Get("Location")
	if !strings.HasPrefix(loc, "/admin/users/created?name=") || !strings.Contains(loc, "nonce=") {
		t.Fatalf("create redirect: got %q", loc)
	}
	reveal := httptest.NewRequest("GET", loc, nil)
	reveal.Header.Set("Cookie", cookieName+"="+cookie)
	resp2, err := srv.App().Test(reveal)
	if err != nil {
		t.Fatalf("reveal: %v", err)
	}
	defer resp2.Body.Close()
	body, _ := io.ReadAll(resp2.Body)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("reveal: got %d, want %d", resp2.StatusCode, http.StatusOK)
	}
	raw := regexp.MustCompile(`sk-mesh-[A-Za-z0-9_-]+`).FindString(string(body))
	if raw == "" {
		t.Fatal("reveal page did not show the raw key")
	}
	return raw
}

// TestAdminUsersCreateFlow checks the happy path end to end: the create
// redirects to a single-use reveal, the minted key is admin-role, an audit
// event is recorded, and replaying the reveal URL shows nothing.
func TestAdminUsersCreateFlow(t *testing.T) {
	srv, db, adminKeyID := newTestServer(t)
	cookie := srv.issueSessionCookie(adminKeyID)

	req := httptest.NewRequest("POST", "/admin/users", strings.NewReader("name=sam"))
	req.Header.Set("Cookie", cookieName+"="+cookie)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := srv.App().Test(req)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	loc := resp.Header.Get("Location")
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(loc, "/admin/users/created?name=sam&nonce=") {
		t.Fatalf("create: got %d (location %q), want 303 to the reveal page", resp.StatusCode, loc)
	}

	// First view: the raw key, exactly once, uncached.
	req2 := httptest.NewRequest("GET", loc, nil)
	req2.Header.Set("Cookie", cookieName+"="+cookie)
	resp2, err := srv.App().Test(req2)
	if err != nil {
		t.Fatalf("reveal: %v", err)
	}
	body, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("reveal: got %d, want %d", resp2.StatusCode, http.StatusOK)
	}
	if cc := resp2.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("reveal Cache-Control: got %q, want no-store", cc)
	}
	raw := regexp.MustCompile(`sk-mesh-[A-Za-z0-9_-]+`).FindString(string(body))
	if raw == "" || strings.Count(string(body), raw) != 1 {
		t.Errorf("reveal page should show the raw key exactly once (got %q)", raw)
	}

	// Replay: same URL reveals nothing.
	req3 := httptest.NewRequest("GET", loc, nil)
	req3.Header.Set("Cookie", cookieName+"="+cookie)
	resp3, err := srv.App().Test(req3)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusSeeOther || resp3.Header.Get("Location") != "/admin/users" {
		t.Errorf("replay: got %d (location %q), want 303 to /admin/users", resp3.StatusCode, resp3.Header.Get("Location"))
	}

	// The minted key is admin-role and an audit event names it.
	var role string
	var keyID string
	if err := db.QueryRow(`SELECT id, role FROM api_keys WHERE name = 'sam'`).Scan(&keyID, &role); err != nil {
		t.Fatalf("query created key: %v", err)
	}
	if role != "admin" {
		t.Errorf("created key role: got %q, want admin", role)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM admin_audit_logs WHERE event = 'admin_user_created' AND api_key_id = ?`, keyID).Scan(&n); err != nil || n != 1 {
		t.Errorf("admin_user_created audit rows: got %d, err %v; want 1", n, err)
	}
}

// TestAdminUserCreatedKeyCanLogIn proves the minted credential is a working
// operator account: it signs in and the session verifies.
func TestAdminUserCreatedKeyCanLogIn(t *testing.T) {
	srv, _, adminKeyID := newTestServer(t)
	cookie := srv.issueSessionCookie(adminKeyID)
	raw := mintAdminUser(t, srv, cookie, "sam")

	req := httptest.NewRequest("POST", "/admin/login", strings.NewReader("password="+raw))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := srv.App().Test(req)
	if err != nil {
		t.Fatalf("login with minted key: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login with minted key: got %d, want %d", resp.StatusCode, http.StatusSeeOther)
	}
	var session *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == cookieName {
			session = c
		}
	}
	if session == nil {
		t.Fatal("session cookie not set for the minted key")
	}
	if _, ok := srv.verifySessionCookie(session.Value); !ok {
		t.Error("session issued for the minted key failed verification")
	}
}

// TestAdminUsersListShowsAdminKeysOnly checks the page is a focused view:
// admin keys appear, client keys do not.
func TestAdminUsersListShowsAdminKeysOnly(t *testing.T) {
	srv, db, adminKeyID := newTestServer(t)
	if _, err := auth.NewAPIKeyRepo(db).Create(context.Background(), "an-app", auth.GenerateAPIKey(), "client"); err != nil {
		t.Fatalf("create client key: %v", err)
	}
	cookie := srv.issueSessionCookie(adminKeyID)
	req := httptest.NewRequest("GET", "/admin/users", nil)
	req.Header.Set("Cookie", cookieName+"="+cookie)
	resp, err := srv.App().Test(req)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list: got %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if !strings.Contains(string(body), "admin-key") {
		t.Error("admin users page should list the admin key")
	}
	if strings.Contains(string(body), "an-app") {
		t.Error("admin users page must not list client keys")
	}
}

// TestAdminUserRevokeKillsSession checks that revoking an admin user from
// the page ends their dashboard access on the next request.
func TestAdminUserRevokeKillsSession(t *testing.T) {
	srv, db, adminKeyID := newTestServer(t)
	cookie := srv.issueSessionCookie(adminKeyID)
	raw := mintAdminUser(t, srv, cookie, "sam")

	// The user logs in and holds a live session.
	login := httptest.NewRequest("POST", "/admin/login", strings.NewReader("password="+raw))
	login.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginResp, err := srv.App().Test(login)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	var userSession *http.Cookie
	for _, c := range loginResp.Cookies() {
		if c.Name == cookieName {
			userSession = c
		}
	}
	loginResp.Body.Close()
	if userSession == nil {
		t.Fatal("user session cookie not set")
	}
	before := httptest.NewRequest("GET", "/admin", nil)
	before.Header.Set("Cookie", cookieName+"="+userSession.Value)
	respBefore, err := srv.App().Test(before)
	if err != nil {
		t.Fatalf("pre-revoke request: %v", err)
	}
	respBefore.Body.Close()
	if respBefore.StatusCode != http.StatusOK {
		t.Fatalf("pre-revoke request: got %d, want %d", respBefore.StatusCode, http.StatusOK)
	}

	// The operator revokes the user (found via the audit event's key id).
	var keyID string
	if err := db.QueryRow(`SELECT api_key_id FROM admin_audit_logs WHERE event = 'admin_user_created' ORDER BY id DESC LIMIT 1`).Scan(&keyID); err != nil {
		t.Fatalf("query created key id: %v", err)
	}
	revoke := httptest.NewRequest("POST", "/admin/users/"+keyID+"/revoke", nil)
	revoke.Header.Set("Cookie", cookieName+"="+cookie)
	revokeResp, err := srv.App().Test(revoke)
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	revokeResp.Body.Close()
	if revokeResp.StatusCode != http.StatusSeeOther || revokeResp.Header.Get("Location") != "/admin/users" {
		t.Errorf("revoke: got %d (location %q), want 303 to /admin/users", revokeResp.StatusCode, revokeResp.Header.Get("Location"))
	}

	// The user's session is dead on the next request...
	after := httptest.NewRequest("GET", "/admin", nil)
	after.Header.Set("Cookie", cookieName+"="+userSession.Value)
	respAfter, err := srv.App().Test(after)
	if err != nil {
		t.Fatalf("post-revoke request: %v", err)
	}
	respAfter.Body.Close()
	if respAfter.StatusCode != http.StatusSeeOther || respAfter.Header.Get("Location") != "/admin/login" {
		t.Errorf("post-revoke request: got %d (location %q), want 303 to /admin/login", respAfter.StatusCode, respAfter.Header.Get("Location"))
	}
	// ...and the audit trail records it.
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM admin_audit_logs WHERE event = 'admin_user_revoked' AND api_key_id = ?`, keyID).Scan(&n); err != nil || n != 1 {
		t.Errorf("admin_user_revoked audit rows: got %d, err %v; want 1", n, err)
	}
}

// TestAdminUserRevokeSelfRejected guards against revoking the key of the
// current session from the users page.
func TestAdminUserRevokeSelfRejected(t *testing.T) {
	srv, db, adminKeyID := newTestServer(t)
	cookie := srv.issueSessionCookie(adminKeyID)
	req := httptest.NewRequest("POST", "/admin/users/"+adminKeyID+"/revoke", nil)
	req.Header.Set("Cookie", cookieName+"="+cookie)
	resp, err := srv.App().Test(req)
	if err != nil {
		t.Fatalf("self revoke: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("status: got %d, want %d", resp.StatusCode, http.StatusSeeOther)
	}
	if loc := resp.Header.Get("Location"); loc != "/admin/users?error=cannot+revoke+the+key+of+your+own+session" {
		t.Errorf("location: got %q", loc)
	}
	var status string
	if err := db.QueryRow(`SELECT status FROM api_keys WHERE id = ?`, adminKeyID).Scan(&status); err != nil || status != "active" {
		t.Errorf("own key status: got %q, err %v; want active", status, err)
	}
}

// TestAdminUserRevokeRejectsClientKey keeps the audit trail truthful: a
// client key cannot be revoked from the admin-users page (use the API keys
// page, whose events say key_revoked).
func TestAdminUserRevokeRejectsClientKey(t *testing.T) {
	srv, db, adminKeyID := newTestServer(t)
	keys := auth.NewAPIKeyRepo(db)
	raw := auth.GenerateAPIKey()
	clientKey, err := keys.Create(context.Background(), "an-app", raw, "client")
	if err != nil {
		t.Fatalf("create client key: %v", err)
	}
	cookie := srv.issueSessionCookie(adminKeyID)
	req := httptest.NewRequest("POST", "/admin/users/"+clientKey.ID+"/revoke", nil)
	req.Header.Set("Cookie", cookieName+"="+cookie)
	resp, err := srv.App().Test(req)
	if err != nil {
		t.Fatalf("revoke client key via users page: %v", err)
	}
	defer resp.Body.Close()
	if loc := resp.Header.Get("Location"); loc != "/admin/users?error=no+such+admin+user" {
		t.Errorf("location: got %q, want the no-such-admin-user flash", loc)
	}
	var status string
	if err := db.QueryRow(`SELECT status FROM api_keys WHERE id = ?`, clientKey.ID).Scan(&status); err != nil || status != "active" {
		t.Errorf("client key status: got %q, err %v; want untouched", status, err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM admin_audit_logs WHERE event = 'admin_user_revoked'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("admin_user_revoked audit rows: got %d, err %v; want 0", n, err)
	}
}

// TestAdminUsersCreateEmptyName redirects back with an error flash.
func TestAdminUsersCreateEmptyName(t *testing.T) {
	srv, _, adminKeyID := newTestServer(t)
	cookie := srv.issueSessionCookie(adminKeyID)
	req := httptest.NewRequest("POST", "/admin/users", strings.NewReader("name="))
	req.Header.Set("Cookie", cookieName+"="+cookie)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := srv.App().Test(req)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("status: got %d, want %d", resp.StatusCode, http.StatusSeeOther)
	}
	if loc := resp.Header.Get("Location"); loc != "/admin/users?error=name+is+required" {
		t.Errorf("location: got %q", loc)
	}
}
