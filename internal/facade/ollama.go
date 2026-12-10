package facade

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/samgw/linguine/internal/protocol"
)

// The Ollama wire types (requests the facade accepts, responses it emits)
// and the OpenAI types it translates to. Field sets cover what Ollama
// clients commonly send and what the router's ingress answers; anything
// unmapped is ignored or rejected explicitly rather than silently
// mis-served.

// ollamaMessage is one message of Ollama's chat API: role, text content
// and optional inline base64 images. Images stays off the wire when empty,
// matching the lines real Ollama emits.
type ollamaMessage struct {
	Role    string   `json:"role"`
	Content string   `json:"content"`
	Images  []string `json:"images,omitempty"`
}

// ollamaOptions is the subset of Ollama's "options" object the facade maps
// onto OpenAI fields. Unmapped options are ignored.
type ollamaOptions struct {
	Temperature *float64 `json:"temperature"`
	TopP        *float64 `json:"top_p"`
	TopK        *int     `json:"top_k"`
	Seed        *int     `json:"seed"`
	NumPredict  *int     `json:"num_predict"`
	Stop        any      `json:"stop"` // string or []string
}

// stopList normalises Ollama's stop option (string or array) to the
// OpenAI array form.
func (o ollamaOptions) stopList() []string {
	switch v := o.Stop.(type) {
	case string:
		if v != "" {
			return []string{v}
		}
	case []any:
		var out []string
		for _, e := range v {
			if s, ok := e.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

type ollamaChatRequest struct {
	Model    string          `json:"model"`
	Messages []ollamaMessage `json:"messages"`
	Stream   *bool           `json:"stream"`
	System   string          `json:"system"`
	Options  ollamaOptions   `json:"options"`
	Format   json.RawMessage `json:"format"`
	Tools    json.RawMessage `json:"tools"`
}

// streaming reports whether the client wants a streamed response; Ollama
// streams by default.
func (r ollamaChatRequest) streaming() bool { return r.Stream == nil || *r.Stream }

type ollamaGenerateRequest struct {
	Model   string          `json:"model"`
	Prompt  string          `json:"prompt"`
	System  string          `json:"system"`
	Stream  *bool           `json:"stream"`
	Raw     bool            `json:"raw"`
	Images  []string        `json:"images"`
	Options ollamaOptions   `json:"options"`
	Format  json.RawMessage `json:"format"`
	Tools   json.RawMessage `json:"tools"`
}

func (r ollamaGenerateRequest) streaming() bool { return r.Stream == nil || *r.Stream }

// ollamaStats are the final-chunk statistics Ollama clients read. Token
// counts come from the engine's usage; durations are measured by the
// facade where the engine does not report them.
type ollamaStats struct {
	TotalDuration      int64 `json:"total_duration,omitempty"`
	LoadDuration       int64 `json:"load_duration,omitempty"`
	PromptEvalCount    int   `json:"prompt_eval_count,omitempty"`
	PromptEvalDuration int64 `json:"prompt_eval_duration,omitempty"`
	EvalCount          int   `json:"eval_count,omitempty"`
	EvalDuration       int64 `json:"eval_duration,omitempty"`
}

// ollamaChatResponse is the buffered Ollama chat reply.
type ollamaChatResponse struct {
	Model      string        `json:"model"`
	CreatedAt  string        `json:"created_at"`
	Message    ollamaMessage `json:"message"`
	Done       bool          `json:"done"`
	DoneReason string        `json:"done_reason,omitempty"`
	ollamaStats
}

// ollamaChatChunk is one NDJSON line of a streaming chat response.
type ollamaChatChunk struct {
	Model      string        `json:"model"`
	CreatedAt  string        `json:"created_at"`
	Message    ollamaMessage `json:"message"`
	Done       bool          `json:"done"`
	DoneReason string        `json:"done_reason,omitempty"`
	ollamaStats
}

// ollamaGenerateResponse is the buffered Ollama generate reply.
type ollamaGenerateResponse struct {
	Model      string `json:"model"`
	CreatedAt  string `json:"created_at"`
	Response   string `json:"response"`
	Done       bool   `json:"done"`
	DoneReason string `json:"done_reason,omitempty"`
	ollamaStats
}

// ollamaGenerateChunk is one NDJSON line of a streaming generate response.
type ollamaGenerateChunk struct {
	Model      string `json:"model"`
	CreatedAt  string `json:"created_at"`
	Response   string `json:"response"`
	Done       bool   `json:"done"`
	DoneReason string `json:"done_reason,omitempty"`
	ollamaStats
}

// OpenAI-side types for the requests the facade builds and the responses
// it parses.

// openAIMessage carries either plain text content or multimodal parts
// (when an Ollama message carried inline images).
type openAIMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type openAIImageURL struct {
	URL string `json:"url"`
}

type openAIContentPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	ImageURL *openAIImageURL `json:"image_url,omitempty"`
}

type openAIStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type openAIResponseFormat struct {
	Type string `json:"type"`
}

type openAIChatRequest struct {
	Model          string                `json:"model"`
	Messages       []openAIMessage       `json:"messages"`
	Stream         bool                  `json:"stream"`
	StreamOptions  *openAIStreamOptions  `json:"stream_options,omitempty"`
	Temperature    *float64              `json:"temperature,omitempty"`
	TopP           *float64              `json:"top_p,omitempty"`
	TopK           *int                  `json:"top_k,omitempty"`
	Seed           *int                  `json:"seed,omitempty"`
	MaxTokens      *int                  `json:"max_tokens,omitempty"`
	Stop           []string              `json:"stop,omitempty"`
	ResponseFormat *openAIResponseFormat `json:"response_format,omitempty"`
}

type openAIChatResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *protocol.Usage `json:"usage"`
}

type openAIStreamChunk struct {
	Model   string `json:"model"`
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *protocol.Usage `json:"usage"`
}

type openAIModelsResponse struct {
	Object string `json:"object"`
	Data   []struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
	} `json:"data"`
}

type openAIEmbeddingItem struct {
	Object    string    `json:"object"`
	Index     int       `json:"index"`
	Embedding []float32 `json:"embedding"`
}

type openAIEmbedResponse struct {
	Object string                `json:"object"`
	Data   []openAIEmbeddingItem `json:"data"`
	Model  string                `json:"model"`
	Usage  *protocol.Usage       `json:"usage"`
}

// Ollama-side response shapes for the model listing endpoints.

type ollamaTagDetails struct {
	ParentModel       string   `json:"parent_model"`
	Format            string   `json:"format"`
	Family            string   `json:"family"`
	Families          []string `json:"families"`
	ParameterSize     string   `json:"parameter_size"`
	QuantizationLevel string   `json:"quantization_level"`
}

type ollamaTagModel struct {
	Name       string           `json:"name"`
	Model      string           `json:"model"`
	ModifiedAt string           `json:"modified_at"`
	Size       int64            `json:"size"`
	Digest     string           `json:"digest"`
	Details    ollamaTagDetails `json:"details"`
}

// translateMessages converts Ollama chat messages to OpenAI messages:
// plain text stays a string; messages carrying inline base64 images become
// multimodal content parts with data-URI image_url entries.
func translateMessages(messages []ollamaMessage, system string) []openAIMessage {
	out := make([]openAIMessage, 0, len(messages)+1)
	if system != "" {
		out = append(out, openAIMessage{Role: "system", Content: system})
	}
	for _, m := range messages {
		if len(m.Images) == 0 {
			out = append(out, openAIMessage{Role: m.Role, Content: m.Content})
			continue
		}
		parts := make([]openAIContentPart, 0, len(m.Images)+1)
		if m.Content != "" {
			parts = append(parts, openAIContentPart{Type: "text", Text: m.Content})
		}
		for _, img := range m.Images {
			parts = append(parts, openAIContentPart{
				Type:     "image_url",
				ImageURL: &openAIImageURL{URL: "data:" + imageMIME(img) + ";base64," + img},
			})
		}
		out = append(out, openAIMessage{Role: m.Role, Content: parts})
	}
	return out
}

// imageMIME sniffs a base64 image's MIME type from its magic bytes, since
// Ollama sends bare image data without a type. Unknown data falls
// back to PNG, the most common default.
func imageMIME(b64 string) string {
	enc := b64
	if len(enc) > 16 {
		enc = enc[:16]
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return "image/png"
	}
	switch {
	case len(raw) >= 3 && raw[0] == 0xFF && raw[1] == 0xD8 && raw[2] == 0xFF:
		return "image/jpeg"
	case len(raw) >= 8 && bytes.Equal(raw[:8], []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case len(raw) >= 3 && bytes.Equal(raw[:3], []byte("GIF")):
		return "image/gif"
	case len(raw) >= 12 && bytes.Equal(raw[:4], []byte("RIFF")) && bytes.Equal(raw[8:12], []byte("WEBP")):
		return "image/webp"
	}
	return "image/png"
}

// buildOpenAIChatRequest assembles the upstream request for an Ollama chat
// or generate call. Streaming requests ask for the usage chunk explicitly:
// the facade is the requester, so the router's harvest-and-withhold logic
// leaves the usage event in the stream for the facade to fold into the
// final Ollama chunk's stats.
func buildOpenAIChatRequest(model string, messages []openAIMessage, streaming bool, opts ollamaOptions, format json.RawMessage) openAIChatRequest {
	out := openAIChatRequest{
		Model:    model,
		Messages: messages,
		Stream:   streaming,
	}
	out.Temperature = opts.Temperature
	out.TopP = opts.TopP
	out.TopK = opts.TopK
	out.Seed = opts.Seed
	out.MaxTokens = opts.NumPredict
	out.Stop = opts.stopList()
	if streaming {
		out.StreamOptions = &openAIStreamOptions{IncludeUsage: true}
	}
	if bytes.Equal(bytes.TrimSpace(format), []byte(`"json"`)) {
		out.ResponseFormat = &openAIResponseFormat{Type: "json_object"}
	}
	return out
}

// rejectTools answers 400 when an Ollama request carries tools: tool-call
// translation is not supported yet, and silently dropping them would
// degrade the conversation.
func rejectTools(w http.ResponseWriter, tools json.RawMessage) bool {
	if len(tools) == 0 || bytes.Equal(bytes.TrimSpace(tools), []byte("null")) {
		return false
	}
	writeOllamaError(w, http.StatusBadRequest,
		"facade: tools are not supported yet; the facade translates plain chat only")
	return true
}

// handleChat serves Ollama's /api/chat, translating to the router's
// /v1/chat/completions in both the streamed and buffered forms.
func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	var req ollamaChatRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxFacadeBody)).Decode(&req); err != nil {
		writeOllamaError(w, http.StatusBadRequest, "facade: decode chat request: "+err.Error())
		return
	}
	if rejectTools(w, req.Tools) {
		return
	}
	messages := translateMessages(req.Messages, req.System)
	start := time.Now()
	if req.streaming() {
		body, err := json.Marshal(buildOpenAIChatRequest(req.Model, messages, true, req.Options, req.Format))
		if err != nil {
			writeOllamaError(w, http.StatusInternalServerError, "facade: encode upstream request: "+err.Error())
			return
		}
		s.streamCompletion(w, r, body, req.Model, streamChat, start)
		return
	}
	body, err := json.Marshal(buildOpenAIChatRequest(req.Model, messages, false, req.Options, req.Format))
	if err != nil {
		writeOllamaError(w, http.StatusInternalServerError, "facade: encode upstream request: "+err.Error())
		return
	}
	content, model, finish, usage, ok := s.completeBuffered(w, r, body, req.Model, start)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, ollamaChatResponse{
		Model:      model,
		CreatedAt:  time.Now().UTC().Format(time.RFC3339Nano),
		Message:    ollamaMessage{Role: "assistant", Content: content},
		Done:       true,
		DoneReason: firstNonEmpty(finish, "stop"),
		ollamaStats: ollamaStats{
			TotalDuration:   time.Since(start).Nanoseconds(),
			PromptEvalCount: usageTokens(usage).PromptTokens,
			EvalCount:       usageTokens(usage).CompletionTokens,
		},
	})
}

// handleGenerate serves Ollama's /api/generate as a chat completion: the
// prompt (and optional system prompt) become messages. Raw mode is
// forwarded as a plain user message — the facade does not emulate Ollama's
// template handling.
func (s *Server) handleGenerate(w http.ResponseWriter, r *http.Request) {
	var req ollamaGenerateRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxFacadeBody)).Decode(&req); err != nil {
		writeOllamaError(w, http.StatusBadRequest, "facade: decode generate request: "+err.Error())
		return
	}
	if rejectTools(w, req.Tools) {
		return
	}
	messages := translateMessages([]ollamaMessage{{Role: "user", Content: req.Prompt, Images: req.Images}}, req.System)
	start := time.Now()
	if req.streaming() {
		body, err := json.Marshal(buildOpenAIChatRequest(req.Model, messages, true, req.Options, req.Format))
		if err != nil {
			writeOllamaError(w, http.StatusInternalServerError, "facade: encode upstream request: "+err.Error())
			return
		}
		s.streamCompletion(w, r, body, req.Model, streamGenerate, start)
		return
	}
	body, err := json.Marshal(buildOpenAIChatRequest(req.Model, messages, false, req.Options, req.Format))
	if err != nil {
		writeOllamaError(w, http.StatusInternalServerError, "facade: encode upstream request: "+err.Error())
		return
	}
	content, model, finish, usage, ok := s.completeBuffered(w, r, body, req.Model, start)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, ollamaGenerateResponse{
		Model:      model,
		CreatedAt:  time.Now().UTC().Format(time.RFC3339Nano),
		Response:   content,
		Done:       true,
		DoneReason: firstNonEmpty(finish, "stop"),
		ollamaStats: ollamaStats{
			TotalDuration:   time.Since(start).Nanoseconds(),
			PromptEvalCount: usageTokens(usage).PromptTokens,
			EvalCount:       usageTokens(usage).CompletionTokens,
		},
	})
}

// handleEmbed serves Ollama's /api/embed (the modern embeddings endpoint).
func (s *Server) handleEmbed(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model    string          `json:"model"`
		Input    json.RawMessage `json:"input"`
		Truncate *bool           `json:"truncate"` // accepted; the engine decides
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxFacadeBody)).Decode(&req); err != nil {
		writeOllamaError(w, http.StatusBadRequest, "facade: decode embed request: "+err.Error())
		return
	}
	if !validEmbedInput(req.Input) {
		writeOllamaError(w, http.StatusBadRequest, "facade: embed requires an input string or array of strings")
		return
	}
	upstream, _ := json.Marshal(struct {
		Model string          `json:"model"`
		Input json.RawMessage `json:"input"`
	}{Model: req.Model, Input: req.Input})
	raw, ok := s.postUpstreamJSON(w, r, protocol.IngressEmbeddings, upstream)
	if !ok {
		return
	}
	var out openAIEmbedResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		writeOllamaError(w, http.StatusBadGateway, "facade: decode embeddings response: "+err.Error())
		return
	}
	// Order by index so the embeddings match the input order even if the
	// engine shuffled the array.
	slices.SortStableFunc(out.Data, func(a, b openAIEmbeddingItem) int { return a.Index - b.Index })
	embs := make([][]float32, 0, len(out.Data))
	for _, d := range out.Data {
		embs = append(embs, d.Embedding)
	}
	writeJSON(w, http.StatusOK, struct {
		Model      string      `json:"model"`
		Embeddings [][]float32 `json:"embeddings"`
	}{Model: firstNonEmpty(out.Model, req.Model), Embeddings: embs})
}

// handleLegacyEmbeddings serves Ollama's legacy single-vector
// /api/embeddings endpoint.
func (s *Server) handleLegacyEmbeddings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model  string `json:"model"`
		Prompt string `json:"prompt"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxFacadeBody)).Decode(&req); err != nil {
		writeOllamaError(w, http.StatusBadRequest, "facade: decode embeddings request: "+err.Error())
		return
	}
	upstream, _ := json.Marshal(struct {
		Model string `json:"model"`
		Input string `json:"input"`
	}{Model: req.Model, Input: req.Prompt})
	raw, ok := s.postUpstreamJSON(w, r, protocol.IngressEmbeddings, upstream)
	if !ok {
		return
	}
	var out openAIEmbedResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		writeOllamaError(w, http.StatusBadGateway, "facade: decode embeddings response: "+err.Error())
		return
	}
	if len(out.Data) == 0 {
		writeOllamaError(w, http.StatusBadGateway, "facade: upstream returned no embeddings")
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Embedding []float32 `json:"embedding"`
	}{Embedding: out.Data[0].Embedding})
}

// validEmbedInput reports whether an embed input is a JSON string or an
// array of strings — the forms the facade forwards unchanged.
func validEmbedInput(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	var single string
	if json.Unmarshal(trimmed, &single) == nil {
		return true
	}
	var many []string
	return json.Unmarshal(trimmed, &many) == nil
}

// handleTags serves Ollama's /api/tags from the router's /v1/models
// catalog. Model sizes and digests are unknown through the OpenAI contract
// and reported as zero/empty; the OpenAI fields the facade knows (id,
// created, owner) are mapped, the rest left blank rather than invented.
func (s *Server) handleTags(w http.ResponseWriter, r *http.Request) {
	list, ok := s.getModels(w, r)
	if !ok {
		return
	}
	models := make([]ollamaTagModel, 0, len(list.Data))
	for _, m := range list.Data {
		models = append(models, ollamaTagModel{
			Name:       m.ID,
			Model:      m.ID,
			ModifiedAt: time.Unix(m.Created, 0).UTC().Format(time.RFC3339Nano),
			Details:    ollamaTagDetails{},
		})
	}
	writeJSON(w, http.StatusOK, struct {
		Models []ollamaTagModel `json:"models"`
	}{Models: models})
}

// handleShow serves Ollama's /api/show as a best-effort existence check:
// a known model gets a minimal record with no fabricated capabilities,
// metadata or template details; an unknown one gets Ollama's 404.
func (s *Server) handleShow(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model string `json:"model"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxFacadeBody)).Decode(&req); err != nil {
		writeOllamaError(w, http.StatusBadRequest, "facade: decode show request: "+err.Error())
		return
	}
	if req.Model == "" {
		writeOllamaError(w, http.StatusBadRequest, "facade: show requires a model")
		return
	}
	list, ok := s.getModels(w, r)
	if !ok {
		return
	}
	for _, m := range list.Data {
		if m.ID == req.Model {
			writeJSON(w, http.StatusOK, struct {
				License    string         `json:"license"`
				Modelfile  string         `json:"modelfile"`
				Parameters string         `json:"parameters"`
				Template   string         `json:"template"`
				ModelInfo  map[string]any `json:"model_info"`
			}{ModelInfo: map[string]any{}})
			return
		}
	}
	writeOllamaError(w, http.StatusNotFound, fmt.Sprintf("facade: model %q not found", req.Model))
}

// postUpstreamJSON POSTs one JSON body to an ingress path and returns the
// response body when the router answers 2xx; otherwise it answers the
// Ollama client with the mapped error and returns false.
func (s *Server) postUpstreamJSON(w http.ResponseWriter, r *http.Request, path string, body []byte) ([]byte, bool) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, s.upstreamURL(path), bytes.NewReader(body))
	if err != nil {
		writeOllamaError(w, http.StatusInternalServerError, "facade: build request: "+err.Error())
		return nil, false
	}
	req.Header.Set("Content-Type", "application/json")
	s.authorize(req)
	resp, err := s.client.Do(req)
	if err != nil {
		writeOllamaError(w, http.StatusBadGateway, "facade: router unreachable: "+err.Error())
		return nil, false
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamBody))
	if err != nil {
		writeOllamaError(w, http.StatusBadGateway, "facade: read upstream response: "+err.Error())
		return nil, false
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		writeOllamaError(w, resp.StatusCode, openAIErrorMessage(raw))
		return nil, false
	}
	return raw, true
}

// completeBuffered runs one buffered chat completion upstream and returns
// the assistant content, echoed model, finish reason and usage.
func (s *Server) completeBuffered(w http.ResponseWriter, r *http.Request, body []byte, requestedModel string, start time.Time) (content, model, finish string, usage *protocol.Usage, ok bool) {
	raw, ok := s.postUpstreamJSON(w, r, protocol.IngressChatCompletions, body)
	if !ok {
		return "", "", "", nil, false
	}
	var upstream openAIChatResponse
	if err := json.Unmarshal(raw, &upstream); err != nil {
		writeOllamaError(w, http.StatusBadGateway, "facade: decode upstream response: "+err.Error())
		return "", "", "", nil, false
	}
	if len(upstream.Choices) == 0 {
		writeOllamaError(w, http.StatusBadGateway, "facade: upstream returned no choices")
		return "", "", "", nil, false
	}
	return upstream.Choices[0].Message.Content,
		firstNonEmpty(upstream.Model, requestedModel),
		upstream.Choices[0].FinishReason,
		upstream.Usage,
		true
}

// getModels fetches the router's /v1/models catalog, answering the Ollama
// client with an error when it fails.
func (s *Server) getModels(w http.ResponseWriter, r *http.Request) (*openAIModelsResponse, bool) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, s.upstreamURL(protocol.IngressModels), nil)
	if err != nil {
		writeOllamaError(w, http.StatusInternalServerError, "facade: build models request: "+err.Error())
		return nil, false
	}
	s.authorize(req)
	resp, err := s.client.Do(req)
	if err != nil {
		writeOllamaError(w, http.StatusBadGateway, "facade: router unreachable: "+err.Error())
		return nil, false
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamBody))
	if err != nil {
		writeOllamaError(w, http.StatusBadGateway, "facade: read models response: "+err.Error())
		return nil, false
	}
	if resp.StatusCode != http.StatusOK {
		writeOllamaError(w, resp.StatusCode, openAIErrorMessage(raw))
		return nil, false
	}
	var list openAIModelsResponse
	if err := json.Unmarshal(raw, &list); err != nil {
		writeOllamaError(w, http.StatusBadGateway, "facade: decode models response: "+err.Error())
		return nil, false
	}
	return &list, true
}

// usageTokens dereferences an optional usage, so zero counts stay zero
// instead of needing nil-branches at every call site.
func usageTokens(u *protocol.Usage) protocol.Usage {
	if u == nil {
		return protocol.Usage{}
	}
	return *u
}
