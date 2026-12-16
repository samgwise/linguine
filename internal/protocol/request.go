package protocol

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"strings"
)

// Ingress paths the router exposes. A dispatch envelope's Path tells the
// worker which one a job arrived on, so the worker can proxy to the matching
// upstream endpoint and pick the right provider engine.
const (
	IngressChatCompletions     = "/v1/chat/completions"
	IngressAudioTranscriptions = "/v1/audio/transcriptions"
	IngressEmbeddings          = "/v1/embeddings"
	// IngressModels is the OpenAI-standard model listing. The router answers
	// it from the fleet's advertised catalogs; it is never dispatched to
	// workers.
	IngressModels = "/v1/models"
	// IngressSystemOne serves decision models (Ollama's Jev-style API):
	// JSON bodies naming a model, answered as buffered JSON.
	IngressSystemOne = "/v1/systemone"
)

// ParseModel extracts the "model" field from an OpenAI-style JSON request
// body. It returns an empty string when the body has no parseable model
// field, so callers can treat unlabelled requests as untargeted.
func ParseModel(body []byte) string {
	var v struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return ""
	}
	return v.Model
}

// ParseFormModel extracts the "model" field from a multipart form body (the
// audio endpoints), given the request's Content-Type for the boundary. File
// parts are streamed and discarded, never buffered. It returns an empty
// string when the form has no parseable model field.
func ParseFormModel(body []byte, contentType string) string {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return ""
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	for {
		part, err := mr.NextRawPart()
		if err != nil {
			return ""
		}
		if part.FormName() == "model" {
			v, err := io.ReadAll(io.LimitReader(part, 4096))
			if err != nil {
				return ""
			}
			return strings.TrimSpace(string(v))
		}
		// Skip the rest of this part (e.g. the audio file) without
		// buffering it.
		_, _ = io.Copy(io.Discard, part)
	}
}

// RequestModel extracts the model a request targets: the JSON body field for
// the chat endpoints, the multipart form field for the audio endpoints.
func RequestModel(path, contentType string, body []byte) string {
	if path == IngressAudioTranscriptions {
		return ParseFormModel(body, contentType)
	}
	return ParseModel(body)
}

// Requirements is a request's parsed `requirements` object — the
// capability-based alternative to naming `model` exactly (vision.md §5): an
// optional named profile plus capability flags the resolver matches against
// the profile registry.
type Requirements struct {
	// Profile names a registry row directly when set.
	Profile string
	// Flags are the remaining requirements keys (e.g. {"coding": true,
	// "context": 128000}) — matched against profiles' capabilities.
	Flags map[string]any
}

// ParseRequirements extracts the request's `requirements` object. ok is
// false for bodies without one (or with an empty/null object) — those are
// exact-model requests.
func ParseRequirements(body []byte) (Requirements, bool) {
	var v struct {
		Requirements map[string]any `json:"requirements"`
	}
	if err := json.Unmarshal(body, &v); err != nil || len(v.Requirements) == 0 {
		return Requirements{}, false
	}
	reqs := Requirements{Flags: make(map[string]any, len(v.Requirements))}
	for k, val := range v.Requirements {
		if k == "profile" {
			reqs.Profile, _ = val.(string)
			continue
		}
		reqs.Flags[k] = val
	}
	return reqs, reqs.Profile != "" || len(reqs.Flags) > 0
}

// Usage carries the token counts an engine reports for one request.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

// ResponseMeta is the per-request metadata an engine echoes back with a
// response: token usage and the model that actually served it. The echoed
// model is the ground truth for attribution — a node's advertised active
// model is merely its heartbeat label, which goes stale and says nothing
// about multi-engine nodes serving several models at once.
type ResponseMeta struct {
	Usage    Usage
	Model    string
	HasUsage bool
}

// ParseResponseMeta extracts the model and usage from a buffered
// OpenAI-style response body. HasUsage is false for bodies without a
// parseable usage object (plain-text transcription output, error
// envelopes) — callers record zeros for those.
func ParseResponseMeta(body []byte) ResponseMeta {
	var v struct {
		Model string `json:"model"`
		Usage *Usage `json:"usage"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return ResponseMeta{}
	}
	m := ResponseMeta{Model: v.Model}
	if v.Usage != nil {
		m.Usage, m.HasUsage = *v.Usage, true
	}
	return m
}

// InjectStreamUsage rewrites a streaming chat request body to request the
// engine's final usage chunk (stream_options.include_usage), so the router
// can audit token counts without parsing the token stream. It returns the
// possibly rewritten body and whether it changed anything: bodies that are
// not streaming JSON, or whose client already asked for usage, come back
// unchanged with false (in the latter case the engine's usage chunk must
// stay visible to the client, since they asked for it).
func InjectStreamUsage(body []byte) ([]byte, bool) {
	if len(body) == 0 || !json.Valid(body) {
		return body, false
	}
	var probe struct {
		Stream        bool `json:"stream"`
		StreamOptions *struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		return body, false
	}
	if !probe.Stream || (probe.StreamOptions != nil && probe.StreamOptions.IncludeUsage) {
		return body, false
	}
	var v map[string]any
	if err := json.Unmarshal(body, &v); err != nil {
		return body, false
	}
	v["stream_options"] = map[string]any{"include_usage": true}
	out, err := json.Marshal(v)
	if err != nil {
		return body, false
	}
	return out, true
}

// HarvestSSE scans one chunk-frame payload (one or more `data: {...}` SSE
// events) for the engine's per-request metadata: the usage-only event's
// token counts and the model echoed on the stream's chunks. When
// dropUsageEvent is set (the router injected the include_usage request the
// client never made), usage-only events are removed from the returned
// payload so the client sees no frame it did not ask for; otherwise the
// payload is forwarded intact. Either way the harvested metadata, if any,
// is returned.
func HarvestSSE(payload []byte, dropUsageEvent bool) (forwarded []byte, meta ResponseMeta, foundUsage bool) {
	if !bytes.Contains(payload, []byte("data:")) {
		return payload, meta, false
	}
	const sep = "\n\n"
	events := bytes.Split(payload, []byte(sep))
	kept := make([][]byte, 0, len(events))
	dropped := false
	for _, ev := range events {
		em, ok := parseSSEEvent(ev)
		if ok {
			if em.model != "" && meta.Model == "" {
				meta.Model = em.model
			}
			if em.usage != nil {
				meta.Usage, meta.HasUsage, foundUsage = *em.usage, true, true
				if dropUsageEvent && em.usageOnly {
					dropped = true
					continue
				}
			}
		}
		kept = append(kept, ev)
	}
	if !dropped {
		return payload, meta, foundUsage
	}
	out := bytes.Join(kept, []byte(sep))
	// Preserve the SSE event terminator the engine's framing carried.
	if len(out) > 0 && !bytes.HasSuffix(out, []byte(sep)) {
		out = append(out, []byte(sep)...)
	}
	return out, meta, foundUsage
}

// sseEventMeta is one SSE event's harvested fields.
type sseEventMeta struct {
	usage     *Usage
	model     string
	usageOnly bool // the empty-choices usage chunk
}

// parseSSEEvent parses one event's data line. ok is false for events with
// no parseable JSON payload ([DONE] markers, comment lines).
func parseSSEEvent(event []byte) (sseEventMeta, bool) {
	for _, line := range bytes.Split(event, []byte("\n")) {
		data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
		if !ok {
			continue
		}
		data = bytes.TrimSpace(data)
		var chunk struct {
			Choices []json.RawMessage `json:"choices"`
			Usage   *Usage            `json:"usage"`
			Model   string            `json:"model"`
		}
		if err := json.Unmarshal(data, &chunk); err != nil {
			continue // [DONE] markers and comment lines
		}
		return sseEventMeta{
			usage:     chunk.Usage,
			model:     chunk.Model,
			usageOnly: chunk.Usage != nil && len(chunk.Choices) == 0,
		}, true
	}
	return sseEventMeta{}, false
}

// RewriteModel replaces the "model" field of an OpenAI-style JSON request
// body, returning the rewritten body. Used by the router's alias resolution:
// the client names the alias, the engine sees the real model. Bodies that
// are not valid JSON (multipart audio forms) are returned byte-identical —
// they are routed by the resolved model but never reformatted. A failure to
// re-encode also returns the original body: an unrewritten body is better
// than a dropped request.
func RewriteModel(body []byte, model string) []byte {
	if model == "" || len(body) == 0 || !json.Valid(body) {
		return body
	}
	var v map[string]any
	if err := json.Unmarshal(body, &v); err != nil {
		return body
	}
	v["model"] = model
	out, err := json.Marshal(v)
	if err != nil {
		return body
	}
	return out
}
