// Package facade implements linguine's local client-side endpoint: one
// listener that speaks Ollama's native API and the OpenAI /v1 API, so tools
// hard-wired to either can point at localhost and reach the fleet through
// the router. The facade holds one client key and attaches it to every
// upstream request; it owns no state and knows nothing about the mesh or
// the control-plane database — only the router's public HTTP contract.
package facade

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// maxFacadeBody caps request bodies the facade decodes, matching the
// router's ingress default so oversized bodies fail here with a clear
// message instead of a mid-flight failure at the router.
const maxFacadeBody = 32 << 20

// maxUpstreamBody caps how much of an upstream (buffered) response is read
// into memory. Streaming responses bypass this entirely.
const maxUpstreamBody = 64 << 20

// Deps constructs a facade server.
type Deps struct {
	// Version is reported by /api/version and the start-up log line.
	Version string
	// RouterURL is the router's base URL, e.g. https://router.example.com.
	RouterURL string
	// APIKey is the client key presented to the router on every request.
	APIKey string
	// TLSCAFile optionally names a CA bundle for the router's certificate.
	TLSCAFile string
	// CORSOrigins lists browser origins allowed cross-origin access. Empty
	// sends no CORS headers at all: the facade has no inbound
	// authentication (it forwards a held key), so browser access stays
	// denied by the same-origin policy until operators list origins.
	CORSOrigins []string
}

// Server is the facade: a dialect adapter in front of the router.
type Server struct {
	version     string
	upstream    *url.URL
	client      *http.Client
	apiKey      string
	corsOrigins []string
	handler     http.Handler
}

// New builds the facade. An unusable router URL is a construction error;
// config validation normally catches it first.
func New(deps Deps) (*Server, error) {
	u, err := url.Parse(deps.RouterURL)
	if err != nil || u.Scheme == "" || u.Host == "" || u.Path != "" {
		return nil, fmt.Errorf("facade: router URL %q must be an http(s):// base URL without a path", deps.RouterURL)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if deps.TLSCAFile != "" {
		pem, err := os.ReadFile(deps.TLSCAFile)
		if err != nil {
			return nil, fmt.Errorf("facade: read router CA file %s: %w", deps.TLSCAFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("facade: no certificates found in router CA file %s", deps.TLSCAFile)
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool}
	}
	s := &Server{
		version:     deps.Version,
		upstream:    u,
		client:      &http.Client{Transport: transport},
		apiKey:      deps.APIKey,
		corsOrigins: deps.CORSOrigins,
	}
	s.handler = s.cors(s.mux())
	return s, nil
}

// ServeHTTP serves one request on the facade's listener.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

// mux assembles the route table. Both dialects share one listener: the
// path spaces never collide (/api/* vs /v1/*).
func (s *Server) mux() http.Handler {
	mux := http.NewServeMux()
	// OpenAI-compatible passthrough: every /v1 path the router serves is
	// forwarded as-is with the facade's key attached.
	mux.Handle("/v1/", s.handleV1())
	// Ollama-native API, translated to the router's OpenAI endpoints.
	mux.HandleFunc("GET /api/version", s.handleVersion)
	mux.HandleFunc("GET /api/tags", s.handleTags)
	mux.HandleFunc("POST /api/chat", s.handleChat)
	mux.HandleFunc("POST /api/generate", s.handleGenerate)
	mux.HandleFunc("POST /api/embed", s.handleEmbed)
	mux.HandleFunc("POST /api/embeddings", s.handleLegacyEmbeddings)
	mux.HandleFunc("POST /api/show", s.handleShow)
	// Known Ollama operations the facade deliberately does not implement;
	// anything else under /api is unknown and answered 404.
	for _, p := range []string{"/api/ps", "/api/pull", "/api/push", "/api/copy", "/api/delete"} {
		mux.HandleFunc(p, s.unsupported)
	}
	mux.HandleFunc("/api/blobs/", s.unsupported)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeOllamaError(w, http.StatusNotFound, fmt.Sprintf("facade: unknown ollama endpoint %q", r.URL.Path))
	})
	return mux
}

// cors wraps the handler with the facade's CORS policy. With no configured
// origins it sends no CORS headers: unlike the router's key-gated ingress,
// the facade has no inbound authentication, so a wildcard default would let
// any website in the user's browser read responses from a key-holding
// endpoint. Operators opt browser tools in by listing origins (or "*").
func (s *Server) cors(next http.Handler) http.Handler {
	wildcard := len(s.corsOrigins) == 1 && s.corsOrigins[0] == "*"
	allowed := make(map[string]bool, len(s.corsOrigins))
	for _, o := range s.corsOrigins {
		if o != "*" {
			allowed[o] = true
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" {
			permitted := wildcard || allowed[origin]
			if permitted {
				// Non-credentialed responses may use the wildcard; a listed
				// origin is echoed back so it composes with credentials later.
				if wildcard {
					w.Header().Set("Access-Control-Allow-Origin", "*")
				} else {
					w.Header().Set("Access-Control-Allow-Origin", origin)
				}
			}
			if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
				// Preflight: answered here without reaching the handlers. An
				// unpermitted origin gets no allow header and the browser
				// blocks the exchange.
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, HEAD, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "*")
				w.Header().Set("Access-Control-Max-Age", "300")
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// upstreamURL resolves one router path against the configured base URL.
func (s *Server) upstreamURL(path string) string {
	return s.upstream.JoinPath(path).String()
}

// authorize attaches the facade's client key to an upstream request.
func (s *Server) authorize(req *http.Request) {
	if s.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.apiKey)
	}
}

// unsupported answers the known Ollama operations the facade deliberately
// does not implement: model management belongs to the operator, and hot
// state would need mesh knowledge the facade does not have.
func (s *Server) unsupported(w http.ResponseWriter, r *http.Request) {
	writeOllamaError(w, http.StatusNotImplemented,
		"facade: this operation is not supported; the facade is a read-only proxy to the fleet")
}

// handleVersion answers locally: the facade identifies itself, not the fleet.
func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, struct {
		Version string `json:"version"`
	}{Version: s.version})
}

// writeJSON answers one JSON document.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// ollamaErrorEnvelope is Ollama's error shape: a bare string "error" field,
// unlike the router's OpenAI-style object envelope.
type ollamaErrorEnvelope struct {
	Error string `json:"error"`
}

// writeOllamaError answers with Ollama's error envelope.
func writeOllamaError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, ollamaErrorEnvelope{Error: message})
}

// openAIErrorMessage extracts an error message from a router error body:
// the OpenAI envelope's error.message when present, else the trimmed body.
func openAIErrorMessage(body []byte) string {
	var env struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err == nil && env.Error != nil && env.Error.Message != "" {
		return env.Error.Message
	}
	if msg := strings.TrimSpace(string(body)); msg != "" {
		return msg
	}
	return "upstream error"
}

// firstNonEmpty returns the first non-empty string, for preferring an
// upstream-echoed value over a requested one.
func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
