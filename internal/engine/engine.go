package engine

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/samgw/linguine/internal/protocol"
)

// Engine abstracts the local inference backend a worker proxies to.
type Engine interface {
	// Proxy forwards the request body to the local OpenAI-compatible
	// endpoint at the given ingress path and returns the response body
	// reader. The caller owns the reader and must close it. The context
	// bounds the request lifetime. The client's content type travels with
	// the request: multipart audio forms lose their boundary — and their
	// file part — if it is replaced.
	Proxy(ctx context.Context, path string, contentType string, body []byte) (io.ReadCloser, error)
}

// ProxyEngine forwards to an already-running OpenAI-compatible endpoint. It
// does not manage any process lifecycle or model swapping — that arrives in a
// later phase as a ManagedEngine.
type ProxyEngine struct {
	// Endpoint is the engine's chat-completions URL. Other ingress paths
	// are mapped onto the same base URL.
	Endpoint string
	Client   *http.Client
	// APIKey, when set, authenticates the worker to the engine: every
	// proxied request carries Authorization: Bearer <APIKey>. The mesh
	// client's own key is never forwarded — the engine only ever sees the
	// worker's configured credential.
	APIKey string
}

// NewProxyEngine creates a ProxyEngine for the given endpoint URL. The HTTP
// client has no overall timeout so long streaming completions are not cut off
// (per-request deadlines are controlled by the caller's context).
func NewProxyEngine(endpoint string) *ProxyEngine {
	return &ProxyEngine{Endpoint: endpoint, Client: &http.Client{}}
}

// upstreamURL maps an ingress path onto the configured endpoint: the
// chat-completions path uses the endpoint verbatim; any other path is
// appended to the endpoint's base URL.
func (e *ProxyEngine) upstreamURL(path string) string {
	if path == "" || path == protocol.IngressChatCompletions {
		return e.Endpoint
	}
	base := strings.TrimSuffix(e.Endpoint, protocol.IngressChatCompletions)
	return base + path
}

// Proxy implements Engine.
func (e *ProxyEngine) Proxy(ctx context.Context, path string, contentType string, body []byte) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.upstreamURL(path), bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("engine: build request: %w", err)
	}
	// Pass the client's content type through (JSON bodies, multipart audio
	// forms); an empty type falls back to the JSON default.
	if contentType == "" {
		contentType = "application/json"
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "text/event-stream")
	if e.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+e.APIKey)
	}
	resp, err := e.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("engine: upstream request: %w", err)
	}
	if resp.StatusCode >= 400 {
		// Carry a snippet of the engine's error body back to the caller: a
		// 502 surfacing as "engine: upstream returned status 400" gives an
		// operator nothing, while the body (llama-server's template error,
		// validation message, ...) names the actual fault.
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		resp.Body.Close()
		return nil, fmt.Errorf("engine: upstream returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	return resp.Body, nil
}
