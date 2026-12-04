package router

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/samgw/linguine/internal/alias"
	"github.com/samgw/linguine/internal/protocol"
)

const (
	testTarget = "/Users/mluser/models/Qwen3.8-Flash-Next-4bit"
	testAlias  = "qwen-flash"
)

// startCapturingEngineStub runs an engine that advertises the target model
// on /v1/models (so the worker's probe claims it) and records every proxied
// chat body, answering buffered JSON. The recorded bodies arrive on a
// channel so assertions never race the handler goroutine.
func startCapturingEngineStub(t *testing.T, advertise string) (*httptest.Server, <-chan string) {
	t.Helper()
	bodies := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"data":[{"id":"` + advertise + `"}]}`))
		default:
			b, _ := io.ReadAll(r.Body)
			bodies <- string(b)
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"id":"chat-1","choices":[{"message":{"role":"assistant","content":"hi"}}]}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, bodies
}

// wireAliases builds an alias repo over the harness's database and attaches
// it to the live server.
func wireAliases(t *testing.T, h *testHarness) *alias.Repo {
	t.Helper()
	repo, err := alias.NewRepo(h.db)
	if err != nil {
		t.Fatalf("alias repo: %v", err)
	}
	h.server.aliases = repo
	return repo
}

// waitForAliasRoute polls the alias request until it is routable (the
// worker has advertised the target's catalog) and returns the response.
func waitForAliasRoute(t *testing.T, h *testHarness, url, body string) *http.Response {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	for i := 0; i < 40; i++ {
		req, err := http.NewRequest("POST", url, strings.NewReader(body))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+h.key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("do: %v", err)
		}
		if resp.StatusCode != http.StatusServiceUnavailable {
			return resp
		}
		resp.Body.Close()
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("alias request never became routable (503 persisted)")
	return nil
}

// TestAliasRequestReachesEngineWithRealModel runs the full path: the client
// names the alias, the router rewrites the dispatch, and the engine stub
// receives the real model in the proxied body — while a worker squatting on
// the public alias name sits in the registry unselected.
func TestAliasRequestReachesEngineWithRealModel(t *testing.T) {
	srv, bodies := startCapturingEngineStub(t, testTarget)
	h := setup(t, 0)
	wireAliases(t, h)
	if err := h.server.aliases.Create(context.Background(), testAlias, testTarget); err != nil {
		t.Fatalf("create alias: %v", err)
	}
	h.startDaemon(t, srv.URL)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()
	url := "http://" + ln.Addr().String() + "/v1/chat/completions"

	// A squatter advertises the public alias name itself; alias requests
	// must never be selected onto it.
	seedCatalog(t, h, "node-squatter", 9, time.Now(),
		[]protocol.CatalogEntry{{Name: testAlias, Provider: "imposter"}}, nil)

	resp := waitForAliasRoute(t, h, url, `{"model":"`+testAlias+`","messages":[{"role":"user","content":"hi"}]}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d, want %d", resp.StatusCode, http.StatusOK)
	}

	select {
	case body := <-bodies:
		var v struct {
			Model string `json:"model"`
		}
		if err := json.Unmarshal([]byte(body), &v); err != nil {
			t.Fatalf("proxied body is not JSON: %v (%s)", err, body)
		}
		if v.Model != testTarget {
			t.Errorf("engine received model %q, want the real path %q", v.Model, testTarget)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("engine never received the proxied request")
	}
}

// TestModelsListShowsAliasNotTarget checks the privacy rule: the aliased
// model lists under its public name; the raw path and a squatter's raw
// claim of the alias name stay out of the public listing.
func TestModelsListShowsAliasNotTarget(t *testing.T) {
	h := setup(t, 0)
	wireAliases(t, h)
	if err := h.server.aliases.Create(context.Background(), testAlias, testTarget); err != nil {
		t.Fatalf("create alias: %v", err)
	}
	now := time.Now()
	seedCatalog(t, h, "node-a", 1, now,
		[]protocol.CatalogEntry{{Name: testTarget, Provider: "ollama"}}, nil)
	// The squatter claims the public name; it must not appear (or dupe it).
	seedCatalog(t, h, "node-squatter", 2, now,
		[]protocol.CatalogEntry{{Name: testAlias, Provider: "imposter"}}, nil)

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
	got := string(body)
	if !strings.Contains(got, `"id":"`+testAlias+`"`) {
		t.Errorf("listing should show the public alias, got %s", got)
	}
	if strings.Contains(got, testTarget) {
		t.Errorf("listing must not leak the raw model path, got %s", got)
	}
	var v struct {
		Data []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(v.Data) != 1 || v.Data[0].ID != testAlias {
		t.Fatalf("listing should carry exactly the aliased model, got %v", v.Data)
	}
	if v.Data[0].OwnedBy != "ollama" {
		t.Errorf("owned_by: got %q, want ollama", v.Data[0].OwnedBy)
	}
}

// TestUnaliasedRequestStillRoutesByRealName guards against alias leakage in
// the other direction: a client that somehow knows the raw path still routes.
func TestUnaliasedRequestStillRoutesByRealName(t *testing.T) {
	srv, bodies := startCapturingEngineStub(t, testTarget)
	h := setup(t, 0)
	wireAliases(t, h)
	if err := h.server.aliases.Create(context.Background(), testAlias, testTarget); err != nil {
		t.Fatalf("create alias: %v", err)
	}
	h.startDaemon(t, srv.URL)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()
	url := "http://" + ln.Addr().String() + "/v1/chat/completions"

	resp := waitForAliasRoute(t, h, url, `{"model":"`+testTarget+`","messages":[]}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d, want %d", resp.StatusCode, http.StatusOK)
	}
	select {
	case body := <-bodies:
		if !strings.Contains(body, testTarget) {
			t.Errorf("proxied body should carry the (unchanged) real model, got %s", body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("engine never received the proxied request")
	}
}

// TestAuditRecordsAliasAsRequested checks the audit trail shows what the
// client asked for (the alias) alongside the served name.
func TestAuditRecordsAliasAsRequested(t *testing.T) {
	srv, _ := startCapturingEngineStub(t, testTarget)
	h := setup(t, 0)
	wireAliases(t, h)
	if err := h.server.aliases.Create(context.Background(), testAlias, testTarget); err != nil {
		t.Fatalf("create alias: %v", err)
	}
	h.startDaemon(t, srv.URL)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()
	url := "http://" + ln.Addr().String() + "/v1/chat/completions"

	resp := waitForAliasRoute(t, h, url, `{"model":"`+testAlias+`","messages":[]}`)
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	// The async audit writer flushes every 500ms.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		entries, err := h.server.AuditRepo().Recent(context.Background(), 5, "")
		if err != nil {
			t.Fatalf("audit recent: %v", err)
		}
		if len(entries) > 0 {
			if entries[0].ModelRequested != testAlias {
				t.Errorf("model_requested: got %q, want the alias", entries[0].ModelRequested)
			}
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("no audit entry was flushed for the aliased request")
}
