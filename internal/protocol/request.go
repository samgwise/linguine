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

// Usage carries the token counts an engine reports for one request.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

// ParseResponseUsage extracts the usage object from a buffered OpenAI-style
// response body. ok is false for bodies without a parseable usage object
// (plain-text transcription output, error envelopes) — callers record zeros.
func ParseResponseUsage(body []byte) (Usage, bool) {
	var v struct {
		Usage *Usage `json:"usage"`
	}
	if err := json.Unmarshal(body, &v); err != nil || v.Usage == nil {
		return Usage{}, false
	}
	return *v.Usage, true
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

// HarvestSSEUsage scans one chunk-frame payload (one or more `data: {...}`
// SSE events) for a usage-only event — the empty-choices chunk engines emit
// at the end of a stream that requested usage. When dropUsageEvent is set
// (the router injected the include_usage request the client never made),
// matching events are removed from the returned payload so the client sees
// no frame it did not ask for; otherwise the payload is forwarded intact.
// Either way the harvested counts, if any, are returned.
func HarvestSSEUsage(payload []byte, dropUsageEvent bool) (forwarded []byte, usage Usage, found bool) {
	if !bytes.Contains(payload, []byte("data:")) {
		return payload, usage, false
	}
	const sep = "\n\n"
	events := bytes.Split(payload, []byte(sep))
	kept := make([][]byte, 0, len(events))
	dropped := false
	for _, ev := range events {
		if u, ok := parseUsageOnlyEvent(ev); ok {
			usage = u
			found = true
			if dropUsageEvent {
				dropped = true
				continue
			}
		}
		kept = append(kept, ev)
	}
	if !dropped {
		return payload, usage, found
	}
	out := bytes.Join(kept, []byte(sep))
	// Preserve the SSE event terminator the engine's framing carried.
	if len(out) > 0 && !bytes.HasSuffix(out, []byte(sep)) {
		out = append(out, []byte(sep)...)
	}
	return out, usage, found
}

// parseUsageOnlyEvent reports whether one SSE event's data line carries the
// empty-choices usage chunk, returning its token counts.
func parseUsageOnlyEvent(event []byte) (Usage, bool) {
	for _, line := range bytes.Split(event, []byte("\n")) {
		data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
		if !ok {
			continue
		}
		data = bytes.TrimSpace(data)
		var chunk struct {
			Choices []json.RawMessage `json:"choices"`
			Usage   *Usage            `json:"usage"`
		}
		if err := json.Unmarshal(data, &chunk); err != nil {
			continue // [DONE] markers and comment lines
		}
		if chunk.Usage != nil && len(chunk.Choices) == 0 {
			return *chunk.Usage, true
		}
	}
	return Usage{}, false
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
