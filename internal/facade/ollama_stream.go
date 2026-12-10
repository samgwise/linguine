package facade

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/samgw/linguine/internal/protocol"
)

// streamKind picks the NDJSON line shape: Ollama's chat lines carry a
// message object; generate lines carry the text directly.
type streamKind int

const (
	streamChat streamKind = iota
	streamGenerate
)

// streamCompletion sends a streaming chat completion upstream and converts
// the SSE response to Ollama NDJSON.
func (s *Server) streamCompletion(w http.ResponseWriter, r *http.Request, body []byte, requestedModel string, kind streamKind, start time.Time) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, s.upstreamURL(protocol.IngressChatCompletions), bytes.NewReader(body))
	if err != nil {
		writeOllamaError(w, http.StatusInternalServerError, "facade: build request: "+err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	s.authorize(req)
	resp, err := s.client.Do(req)
	if err != nil {
		writeOllamaError(w, http.StatusBadGateway, "facade: router unreachable: "+err.Error())
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		replyUpstreamError(w, resp)
		return
	}
	s.streamNDJSON(w, resp, requestedModel, kind, start)
}

// replyUpstreamError answers a non-2xx upstream response with the Ollama
// error envelope, keeping the router's status.
func replyUpstreamError(w http.ResponseWriter, resp *http.Response) {
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxFacadeBody))
	writeOllamaError(w, resp.StatusCode, openAIErrorMessage(raw))
}

// streamNDJSON converts the upstream SSE stream to Ollama's newline-
// delimited JSON: each OpenAI delta becomes one Ollama line; the
// usage-only event the facade itself requested is swallowed and folded
// into the final line's token counts; the [DONE] terminator becomes the
// final done line (Ollama sends no terminator of its own).
func (s *Server) streamNDJSON(w http.ResponseWriter, resp *http.Response, requestedModel string, kind streamKind, start time.Time) {
	defer resp.Body.Close()
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	flush := func() {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}

	echoed := requestedModel
	var (
		doneReason string
		usage      *protocol.Usage
		terminated bool // saw the SSE [DONE] marker
	)
	emitChunk := func(content string) {
		if kind == streamChat {
			writeJSONLine(w, ollamaChatChunk{
				Model:     echoed,
				CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
				Message:   ollamaMessage{Role: "assistant", Content: content},
			})
		} else {
			writeJSONLine(w, ollamaGenerateChunk{
				Model:     echoed,
				CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
				Response:  content,
			})
		}
		flush()
	}

	// processEvent handles one SSE event's data payload, returning true
	// when the stream should stop.
	processEvent := func(data []byte) bool {
		data = bytes.TrimSpace(data)
		if bytes.Equal(data, []byte("[DONE]")) {
			terminated = true
			return true
		}
		var chunk openAIStreamChunk
		if err := json.Unmarshal(data, &chunk); err != nil {
			return false // comment or unparsable event: skip
		}
		if chunk.Model != "" {
			echoed = chunk.Model
		}
		if chunk.Usage != nil {
			usage = chunk.Usage
		}
		if len(chunk.Choices) == 0 {
			return false // the usage-only event, or an empty frame
		}
		if cr := chunk.Choices[0].FinishReason; cr != nil && *cr != "" {
			doneReason = *cr
		}
		if content := chunk.Choices[0].Delta.Content; content != "" {
			emitChunk(content)
		}
		return false
	}

	reader := bufio.NewReader(resp.Body)
	var pending []byte // the current event's data payload
	for {
		line, err := reader.ReadBytes('\n')
		trimmed := bytes.TrimRight(line, "\r\n")
		if bytes.HasPrefix(trimmed, []byte("data:")) {
			payload := bytes.TrimSpace(trimmed[len("data:"):])
			if len(pending) > 0 {
				pending = append(pending, '\n')
			}
			pending = append(pending, payload...)
		} else if len(trimmed) == 0 && len(pending) > 0 {
			// A blank line ends the event.
			if processEvent(pending) {
				break
			}
			pending = nil
		}
		if err != nil {
			// EOF after a trailing event without a blank line, or a read
			// error: process any pending event, then finish.
			if len(pending) > 0 {
				processEvent(pending)
			}
			if err != io.EOF {
				writeJSONLine(w, ollamaErrorEnvelope{Error: "facade: reading upstream stream: " + err.Error()})
				flush()
			}
			break
		}
	}

	stats := ollamaStats{TotalDuration: time.Since(start).Nanoseconds()}
	if usage != nil {
		stats.PromptEvalCount = usage.PromptTokens
		stats.EvalCount = usage.CompletionTokens
	}
	reason := firstNonEmpty(doneReason, "stop")
	if !terminated {
		// The stream ended without its terminator (router or engine died
		// mid-stream). Say so in an error line, and mark the final chunk
		// with a non-standard done_reason so clients stop cleanly.
		writeJSONLine(w, ollamaErrorEnvelope{Error: "facade: upstream stream ended without a terminator"})
		reason = "error"
	}
	flush()
	if kind == streamChat {
		writeJSONLine(w, ollamaChatChunk{
			Model:       echoed,
			CreatedAt:   time.Now().UTC().Format(time.RFC3339Nano),
			Message:     ollamaMessage{Role: "assistant", Content: ""},
			Done:        true,
			DoneReason:  reason,
			ollamaStats: stats,
		})
	} else {
		writeJSONLine(w, ollamaGenerateChunk{
			Model:       echoed,
			CreatedAt:   time.Now().UTC().Format(time.RFC3339Nano),
			Done:        true,
			DoneReason:  reason,
			ollamaStats: stats,
		})
	}
	flush()
}

// writeJSONLine writes one newline-terminated JSON document. Encoding a
// fixed-shape struct cannot fail, so the error is discarded.
func writeJSONLine(w io.Writer, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	_, _ = w.Write(append(b, '\n'))
}
