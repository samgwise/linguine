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
