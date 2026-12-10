package facade

import (
	"encoding/json"
	"net/http"
	"net/http/httputil"
)

// handleV1 returns the OpenAI-compatible passthrough handler: every /v1
// path the router serves is forwarded as-is. Bodies and SSE streams pass
// through byte-identical; FlushInterval -1 makes the proxy flush each write
// immediately so streamed frames arrive as they are produced.
func (s *Server) handleV1() http.Handler {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(s.upstream)
			// The facade's key replaces whatever the client sent: inbound
			// Authorization is never forwarded, the same way the worker never
			// forwards a client's mesh key to an engine.
			if s.apiKey != "" {
				pr.Out.Header.Set("Authorization", "Bearer "+s.apiKey)
			}
		},
		FlushInterval: -1,
		Transport:     s.client.Transport,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			// The router is unreachable (down, DNS failure, TLS problem).
			// Mirror the router's own OpenAI error envelope.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			env, _ := json.Marshal(map[string]any{
				"error": map[string]string{
					"message": "facade: router unreachable: " + err.Error(),
				},
			})
			_, _ = w.Write(env)
		},
	}
}
