package admin

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMetricsPageRendersAggregates(t *testing.T) {
	srv, db, adminKeyID := newTestServer(t)
	if _, err := db.Exec(
		`INSERT INTO request_audit_logs (node_id, model_requested, model_served, prompt_tokens, completion_tokens, ttft_ms, total_duration_ms, status_code)
		 VALUES ('node-1', 'm-a', 'm-a', 10, 20, 100, 500, 200)`); err != nil {
		t.Fatalf("seed row: %v", err)
	}
	cookie := srv.issueSessionCookie(adminKeyID)
	req := httptest.NewRequest("GET", "/admin/metrics", nil)
	req.Header.Set("Cookie", cookieName+"="+cookie)
	resp, err := srv.App().Test(req)
	if err != nil {
		t.Fatalf("app test: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}
	page := string(body)
	for _, want := range []string{"Usage metrics", "m-a", "By model (24h)", "By node (24h)", "Daily volume", "node-1"} {
		if !strings.Contains(page, want) {
			t.Errorf("metrics page should render %q", want)
		}
	}
	if !strings.Contains(page, `hx-trigger="every 30s"`) {
		t.Error("metrics page should include the 30s auto-refresh trigger")
	}
}

func TestMetricsFragmentOmitsChrome(t *testing.T) {
	srv, db, adminKeyID := newTestServer(t)
	if _, err := db.Exec(
		`INSERT INTO request_audit_logs (node_id, model_requested, model_served, prompt_tokens, completion_tokens, status_code)
		 VALUES ('node-1', 'm-a', 'm-a', 1, 2, 200)`); err != nil {
		t.Fatalf("seed row: %v", err)
	}

	cookie := srv.issueSessionCookie(adminKeyID)
	req := httptest.NewRequest("GET", "/admin/metrics", nil)
	req.Header.Set("Cookie", cookieName+"="+cookie)
	req.Header.Set("HX-Request", "true")
	resp, err := srv.App().Test(req)
	if err != nil {
		t.Fatalf("app test: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	fragment := string(body)
	if strings.Contains(fragment, "<header>") || strings.Contains(fragment, "<!DOCTYPE html>") {
		t.Error("fragment response must not carry page chrome")
	}
	if !strings.Contains(fragment, `id="metrics-panels"`) {
		t.Error("fragment should carry the pollable panels region")
	}
	if !strings.Contains(fragment, "m-a") {
		t.Error("fragment should render the aggregate rows")
	}
}
