package engine

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/samgw/linguine/internal/protocol"
)

func TestProxyEngineStreamsBody(t *testing.T) {
	want := "data: {\"a\":1}\n\ndata: {\"a\":2}\n\ndata: [DONE]\n\n"
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for _, line := range []string{"data: {\"a\":1}\n\n", "data: {\"a\":2}\n\n", "data: [DONE]\n\n"} {
			io.WriteString(w, line)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	eng := NewProxyEngine(srv.URL + "/v1/chat/completions")
	body, err := eng.Proxy(context.Background(), protocol.IngressChatCompletions, "application/json", []byte(`{"stream":true}`))
	if err != nil {
		t.Fatalf("proxy: %v", err)
	}
	defer body.Close()
	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != want {
		t.Errorf("body:\n got %q\nwant %q", got, want)
	}
	if gotPath != "/v1/chat/completions" {
		t.Errorf("upstream path: got %q want /v1/chat/completions", gotPath)
	}
}

func TestProxyEngineUpstreamError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	eng := NewProxyEngine(srv.URL)
	if _, err := eng.Proxy(context.Background(), "", "application/json", []byte(`{}`)); err == nil {
		t.Error("expected error for upstream 500")
	}
}

// TestProxyEngineUpstreamErrorCarriesBody checks that an engine rejection's
// response body is carried into the error. The worker forwards just this text
// and the router turns it into the client's 502 message — without it, a
// refusal like llama-server's template or context errors is invisible to
// everyone downstream of the worker.
func TestProxyEngineUpstreamErrorCarriesBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `"the request exceeds the available context size"`, http.StatusBadRequest)
	}))
	defer srv.Close()

	eng := NewProxyEngine(srv.URL)
	_, err := eng.Proxy(context.Background(), "", "application/json", []byte(`{}`))
	if err == nil {
		t.Fatal("expected error for upstream 400")
	}
	if !strings.Contains(err.Error(), "status 400") {
		t.Errorf("error should carry the upstream status: %v", err)
	}
	if !strings.Contains(err.Error(), "the request exceeds the available context size") {
		t.Errorf("error should carry the engine's error body: %v", err)
	}
}

func TestProxyEngineMapsOtherIngressPathsOntoBase(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"text":"hi"}`))
	}))
	defer srv.Close()

	eng := NewProxyEngine(srv.URL + "/v1/chat/completions")
	body, err := eng.Proxy(context.Background(), protocol.IngressAudioTranscriptions, "multipart/form-data; boundary=test-boundary", []byte("multipart-body"))
	if err != nil {
		t.Fatalf("proxy: %v", err)
	}
	defer body.Close()
	if _, err := io.ReadAll(body); err != nil {
		t.Fatalf("read: %v", err)
	}
	if gotPath != "/v1/audio/transcriptions" {
		t.Errorf("upstream path: got %q want /v1/audio/transcriptions", gotPath)
	}
}

func TestProxyEngineSendsConfiguredAPIKey(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Write([]byte(`{"text":"hi"}`))
	}))
	defer srv.Close()

	eng := NewProxyEngine(srv.URL)
	eng.APIKey = "sk-engine-secret"
	body, err := eng.Proxy(context.Background(), "", "application/json", []byte(`{}`))
	if err != nil {
		t.Fatalf("proxy: %v", err)
	}
	defer body.Close()
	if _, err := io.ReadAll(body); err != nil {
		t.Fatalf("read: %v", err)
	}
	if gotAuth != "Bearer sk-engine-secret" {
		t.Errorf("upstream Authorization: got %q want %q", gotAuth, "Bearer sk-engine-secret")
	}
}

func TestProxyEngineWithoutAPIKeySendsNoAuthorization(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The mesh client's own key must never reach the engine: only an
		// explicitly configured upstream key may produce the header.
		if auth := r.Header.Get("Authorization"); auth != "" {
			t.Errorf("unexpected Authorization header: %q", auth)
		}
		w.Write([]byte(`{"text":"hi"}`))
	}))
	defer srv.Close()

	eng := NewProxyEngine(srv.URL)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer sk-mesh-client-key")
	_ = req // the mesh key exists only on the router side; the worker never forwards it
	body, err := eng.Proxy(context.Background(), "", "application/json", []byte(`{}`))
	if err != nil {
		t.Fatalf("proxy: %v", err)
	}
	defer body.Close()
	if _, err := io.ReadAll(body); err != nil {
		t.Fatalf("read: %v", err)
	}
}

func TestProxyEnginePreservesMultipartContentType(t *testing.T) {
	var gotContentType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotContentType = r.Header.Get("Content-Type")
		w.Write([]byte(`{"text":"hi"}`))
	}))
	defer srv.Close()

	const multipart = "multipart/form-data; boundary=boundary123"
	eng := NewProxyEngine(srv.URL)
	body, err := eng.Proxy(context.Background(), protocol.IngressAudioTranscriptions, multipart, []byte("--boundary123"))
	if err != nil {
		t.Fatalf("proxy: %v", err)
	}
	defer body.Close()
	if _, err := io.ReadAll(body); err != nil {
		t.Fatalf("read: %v", err)
	}
	if gotContentType != multipart {
		t.Errorf("upstream content type: got %q want %q (the multipart boundary must survive)", gotContentType, multipart)
	}
}
