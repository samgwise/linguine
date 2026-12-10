package facade

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newTestFacade mounts a facade against a fake router and returns the
// facade's test server.
func newTestFacade(t *testing.T, upstreamURL string, origins ...string) *httptest.Server {
	t.Helper()
	s, err := New(Deps{
		Version:     "test",
		RouterURL:   upstreamURL,
		APIKey:      "sk-facade-test",
		CORSOrigins: origins,
	})
	if err != nil {
		t.Fatalf("create facade: %v", err)
	}
	f := httptest.NewServer(s)
	t.Cleanup(f.Close)
	return f
}

func TestFacadePassthroughInjectsFacadeKey(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The facade's key must arrive; the client's own Authorization must
		// never be forwarded (the same rule the worker applies to engines).
		if got := r.Header.Get("Authorization"); got != "Bearer sk-facade-test" {
			t.Errorf("upstream Authorization: got %q", got)
		}
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body) // echo
	}))
	defer upstream.Close()
	f := newTestFacade(t, upstream.URL)

	req, err := http.NewRequest(http.MethodPost, f.URL+"/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer client-key")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != `{"model":"m"}` {
		t.Errorf("body not forwarded intact: got %q", string(body))
	}
}

func TestFacadePassthroughStreamsSSEByteIdentical(t *testing.T) {
	frames := []string{
		"data: {\"choices\":[{\"delta\":{\"content\":\"Hel\"}}]}\n\n",
		"data: {\"choices\":[{\"delta\":{\"content\":\"lo\"}}]}\n\n",
		"data: [DONE]\n\n",
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for _, frame := range frames {
			_, _ = w.Write([]byte(frame))
			flusher.Flush()
		}
	}))
	defer upstream.Close()
	f := newTestFacade(t, upstream.URL)

	resp, err := http.Get(f.URL + "/v1/models")
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	want := strings.Join(frames, "")
	if string(body) != want {
		t.Errorf("SSE not byte-identical:\n got %q\nwant %q", string(body), want)
	}
}

func TestFacadePassthroughKeepsUpstreamStatus(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"no worker serving model \"m\""}}`))
	}))
	defer upstream.Close()
	f := newTestFacade(t, upstream.URL)

	resp, err := http.Post(f.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"m"}`))
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status: got %d want 503", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "no worker serving model") {
		t.Errorf("error body not passed through: got %q", string(body))
	}
}

func TestFacadeRouterUnreachableIs502(t *testing.T) {
	upstream := httptest.NewServer(http.NotFoundHandler())
	url := upstream.URL
	upstream.Close() // the facade now points at a dead address

	f := newTestFacade(t, url)
	resp, err := http.Get(f.URL + "/v1/models")
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("status: got %d want 502", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "router unreachable") {
		t.Errorf("expected a router-unreachable error, got %q", string(body))
	}
}

func TestFacadeVersionAnswersLocally(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("no upstream call expected, got %s %s", r.Method, r.URL.Path)
	}))
	defer upstream.Close()
	f := newTestFacade(t, upstream.URL)

	resp, err := http.Get(f.URL + "/api/version")
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"version":"test"`) {
		t.Errorf("version body: got %q", string(body))
	}
}

func TestFacadeUnsupportedOperationsAnswer501(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("no upstream call expected, got %s %s", r.Method, r.URL.Path)
	}))
	defer upstream.Close()
	f := newTestFacade(t, upstream.URL)

	for _, path := range []string{"/api/ps", "/api/pull", "/api/push", "/api/copy", "/api/delete", "/api/blobs/sha256:abc"} {
		resp, err := http.Post(f.URL+path, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatalf("%s: do: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotImplemented {
			t.Errorf("%s: status got %d want 501", path, resp.StatusCode)
		}
		if !strings.Contains(string(body), "not supported") {
			t.Errorf("%s: expected a not-supported error, got %q", path, string(body))
		}
	}
}

func TestFacadeUnknownAPIPathIs404(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("no upstream call expected, got %s %s", r.Method, r.URL.Path)
	}))
	defer upstream.Close()
	f := newTestFacade(t, upstream.URL)

	resp, err := http.Get(f.URL + "/api/frobnicate")
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status: got %d want 404", resp.StatusCode)
	}
}

func TestFacadeCORSOffByDefault(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer upstream.Close()
	f := newTestFacade(t, upstream.URL)

	req, err := http.NewRequest(http.MethodGet, f.URL+"/api/version", nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Origin", "https://evil.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	resp.Body.Close()
	// No inbound auth means no default CORS: a website in the user's
	// browser must not be able to read a key-holding endpoint's responses.
	if origin := resp.Header.Get("Access-Control-Allow-Origin"); origin != "" {
		t.Errorf("CORS should be off by default, got Access-Control-Allow-Origin %q", origin)
	}
}

func TestFacadeCORSListedOriginIsAllowed(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer upstream.Close()
	f := newTestFacade(t, upstream.URL, "http://web.example")

	req, err := http.NewRequest(http.MethodGet, f.URL+"/api/version", nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Origin", "http://web.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "http://web.example" {
		t.Errorf("Access-Control-Allow-Origin: got %q", got)
	}

	// Preflights are answered without reaching the handlers.
	preflight, err := http.NewRequest(http.MethodOptions, f.URL+"/api/chat", nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	preflight.Header.Set("Origin", "http://web.example")
	preflight.Header.Set("Access-Control-Request-Method", "POST")
	resp, err = http.DefaultClient.Do(preflight)
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("preflight status: got %d want 204", resp.StatusCode)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "http://web.example" {
		t.Errorf("preflight Access-Control-Allow-Origin: got %q", got)
	}

	// A disallowed origin gets no allow header.
	req.Header.Set("Origin", "https://evil.example")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("disallowed origin should get no CORS header, got %q", got)
	}
}
