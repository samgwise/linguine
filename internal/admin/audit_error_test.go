package admin

import (
	"strings"
	"testing"
)

// TestAuditPageShowsKeyNameAndError checks the audit page renders the key's
// human-readable name (falling back to the short id for legacy rows) and the
// per-request error reason, with attacker-controlled error text escaped.
func TestAuditPageShowsKeyNameAndError(t *testing.T) {
	srv, db, adminKeyID := newTestServer(t)
	cookie := srv.issueSessionCookie(adminKeyID)

	// A key with no recorded name (pre-migration): the audit row for it must
	// fall back to the short id.
	if _, err := db.Exec(
		`INSERT INTO api_keys (id, name, token_hash, prefix, role, status) VALUES ('legacy-key-0123456789', 'legacy', 'hash-legacy', 'sk-mesh-', 'client', 'active')`); err != nil {
		t.Fatalf("insert legacy key: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO request_audit_logs (api_key_id, model_requested, model_served, status_code) VALUES ('legacy-key-0123456789', 'legacy-model', 'legacy-model', 200)`); err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}
	// Failure row: named key + an error message carrying an XSS payload —
	// engine error bodies can echo client content, so escaping is the boundary.
	if _, err := db.Exec(
		`INSERT INTO request_audit_logs (api_key_id, api_key_name, model_requested, model_served, error_message, status_code) VALUES (?, 'sciwand-key', 'qwen', 'qwen', '<script>alert(''xss'')</script> engine: upstream returned status 400', 502)`, adminKeyID); err != nil {
		t.Fatalf("insert error row: %v", err)
	}

	body := getAdminPage(t, srv, cookie, "/admin/audit", false)
	if !strings.Contains(body, "sciwand-key") {
		t.Error("audit page should show the API key's name")
	}
	if !strings.Contains(body, "legacy-k…") {
		t.Error("audit page should fall back to the short id when no key name is recorded")
	}
	if strings.Contains(body, "<script>alert") {
		t.Error("audit page leaked raw error script (XSS)")
	}
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Error("audit page should carry the escaped error text")
	}
	if !strings.Contains(body, "engine: upstream returned status 400") {
		t.Error("audit page should show the error message")
	}
}

// TestMetricsShowsTopErrors checks the metrics page's aggregated error view:
// the most common failure reasons with their counts.
func TestMetricsShowsTopErrors(t *testing.T) {
	srv, db, adminKeyID := newTestServer(t)
	cookie := srv.issueSessionCookie(adminKeyID)

	for i := 0; i < 2; i++ {
		if _, err := db.Exec(
			`INSERT INTO request_audit_logs (model_requested, model_served, error_message, status_code) VALUES ('glm', 'glm', 'engine: upstream returned status 400: bad template', 502)`); err != nil {
			t.Fatalf("insert error row: %v", err)
		}
	}
	if _, err := db.Exec(
		`INSERT INTO request_audit_logs (model_requested, model_served, error_message, status_code) VALUES ('glm', 'glm', 'dispatch failed', 502)`); err != nil {
		t.Fatalf("insert dispatch row: %v", err)
	}

	body := getAdminPage(t, srv, cookie, "/admin/metrics", false)
	if !strings.Contains(body, "Top errors (24h)") {
		t.Error("metrics page should have the top errors table")
	}
	if !strings.Contains(body, "bad template") {
		t.Error("metrics top errors should show the most common error message")
	}
	if !strings.Contains(body, "dispatch failed") {
		t.Error("metrics top errors should show the second error reason")
	}
}
