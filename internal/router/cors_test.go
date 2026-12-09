package router

import (
	"net/http"
	"strings"
	"testing"
)

// preflight sends a CORS preflight for path as the given origin and returns
// the response.
func preflight(t *testing.T, path, origin string, h *testHarness) *http.Response {
	t.Helper()
	req, err := http.NewRequest("OPTIONS", path, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Origin", origin)
	req.Header.Set("Access-Control-Request-Method", "GET")
	req.Header.Set("Access-Control-Request-Headers", "authorization")
	resp, err := h.server.App().Test(req)
	if err != nil {
		t.Fatalf("app test: %v", err)
	}
	defer resp.Body.Close()
	return resp
}

// TestCORSPreflightWildcard checks the default configuration: a browser
// preflight is answered with 204 and the wildcard allow headers, without
// touching the route table (which would 405 an OPTIONS it does not know).
func TestCORSPreflightWildcard(t *testing.T) {
	h := setup(t, 0)
	resp := preflight(t, "/v1/models", "https://app.example", h)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status: got %d, want %d", resp.StatusCode, http.StatusNoContent)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("access-control-allow-origin: got %q, want *", got)
	}
	if got := resp.Header.Get("Access-Control-Allow-Methods"); !strings.Contains(got, "GET") || !strings.Contains(got, "POST") {
		t.Errorf("access-control-allow-methods: got %q, want GET and POST", got)
	}
	// Unconfigured allow-headers echo the client's requested headers, so
	// authorization and content-type pass without a hardcoded list.
	if got := resp.Header.Get("Access-Control-Allow-Headers"); !strings.Contains(strings.ToLower(got), "authorization") {
		t.Errorf("access-control-allow-headers should echo the requested headers, got %q", got)
	}
}

// TestCORSPreflightChatCompletions covers the POST ingress browser apps
// actually call: its preflight must be answered like any other /v1 path.
func TestCORSPreflightChatCompletions(t *testing.T) {
	h := setup(t, 0)
	req, err := http.NewRequest("OPTIONS", "/v1/chat/completions", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Origin", "https://app.example")
	req.Header.Set("Access-Control-Request-Method", "POST")
	resp, err := h.server.App().Test(req)
	if err != nil {
		t.Fatalf("app test: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status: got %d, want %d", resp.StatusCode, http.StatusNoContent)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("access-control-allow-origin: got %q, want *", got)
	}
}

// TestCORSAuthedRequestReadable checks that a cross-origin model listing —
// here unauthenticated, so 401 — still carries the allow header, letting the
// browser read the error exactly as it reads success responses.
func TestCORSAuthedRequestReadable(t *testing.T) {
	h := setup(t, 0)
	req, err := http.NewRequest("GET", "/v1/models", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Origin", "https://app.example")
	resp, err := h.server.App().Test(req)
	if err != nil {
		t.Fatalf("app test: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status: got %d, want %d", resp.StatusCode, http.StatusUnauthorized)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("access-control-allow-origin: got %q, want * (browser must be able to read the 401)", got)
	}
}

// TestCORSNoOriginUnaffected checks non-browser clients: without an Origin
// header the response is untouched — no CORS headers at all.
func TestCORSNoOriginUnaffected(t *testing.T) {
	h := setup(t, 0)
	req, err := http.NewRequest("GET", "/v1/models", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := h.server.App().Test(req)
	if err != nil {
		t.Fatalf("app test: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status: got %d, want %d", resp.StatusCode, http.StatusUnauthorized)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("no-origin request must carry no allow header, got %q", got)
	}
}

// TestCORSRestrictedOrigins checks configured origin scoping: allowed
// origins are echoed verbatim, disallowed origins get no allow header (plus
// Vary, so caches never hand one browser another origin's answer), and a
// disallowed preflight comes back without the allow header the browser
// needs to proceed.
func TestCORSRestrictedOrigins(t *testing.T) {
	h := setupWithOptions(t, 0, func(d *Deps) {
		d.CORSAllowedOrigins = []string{"https://app.example"}
	})

	req, err := http.NewRequest("GET", "/v1/models", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Origin", "https://app.example")
	allowed, err := h.server.App().Test(req)
	if err != nil {
		t.Fatalf("allowed app test: %v", err)
	}
	defer allowed.Body.Close()
	if got := allowed.Header.Get("Access-Control-Allow-Origin"); got != "https://app.example" {
		t.Errorf("allowed origin: access-control-allow-origin got %q, want the echoed origin", got)
	}

	deniedReq, err := http.NewRequest("GET", "/v1/models", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	deniedReq.Header.Set("Origin", "https://evil.example")
	denied, err := h.server.App().Test(deniedReq)
	if err != nil {
		t.Fatalf("denied app test: %v", err)
	}
	defer denied.Body.Close()
	if got := denied.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("disallowed origin must carry no allow header, got %q", got)
	}
	if vary := denied.Header.Get("Vary"); !strings.Contains(vary, "Origin") {
		t.Errorf("disallowed origin response should Vary on Origin, got %q", vary)
	}

	deniedPre := preflight(t, "/v1/models", "https://evil.example", h)
	if got := deniedPre.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("disallowed preflight must carry no allow header, got %q", got)
	}
}
