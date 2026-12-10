package facade

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// decodeJSONBody reads and decodes an upstream request's JSON body, so
// tests can assert on what the facade actually sent.
func decodeJSONBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("read upstream body: %v", err)
		return nil
	}
	var v map[string]any
	if err := json.Unmarshal(body, &v); err != nil {
		t.Errorf("decode upstream body %q: %v", string(body), err)
		return nil
	}
	return v
}

// ndjsonLines splits an NDJSON response body into its JSON lines.
func ndjsonLines(t *testing.T, body []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(string(body), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var v map[string]any
		if err := json.Unmarshal([]byte(line), &v); err != nil {
			t.Errorf("decode ndjson line %q: %v", line, err)
			continue
		}
		out = append(out, v)
	}
	return out
}

// postChat posts an Ollama chat body to the facade and returns the
// response with its (fully read) body.
func postChat(t *testing.T, url, body string) (*http.Response, []byte) {
	t.Helper()
	resp, err := http.Post(url+"/api/chat", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return resp, out
}

func TestFacadeChatBufferedTranslation(t *testing.T) {
	var upstreamModel any
	var upstreamMessages []any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer sk-facade-test" {
			t.Errorf("upstream Authorization: got %q", got)
		}
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("upstream path: got %q", r.URL.Path)
		}
		body := decodeJSONBody(t, r)
		upstreamModel, _ = body["model"].(string)
		upstreamMessages, _ = body["messages"].([]any)
		// stream:false is set explicitly, and no stream_options are needed
		// for a buffered request.
		if stream, ok := body["stream"].(bool); !ok || stream {
			t.Errorf("upstream stream: got %v want false", body["stream"])
		}
		if body["stream_options"] != nil {
			t.Errorf("upstream stream_options should be absent, got %v", body["stream_options"])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"served-model","choices":[{"message":{"role":"assistant","content":"hello there"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`))
	}))
	defer upstream.Close()
	f := newTestFacade(t, upstream.URL)

	resp, body := postChat(t, f.URL, `{"model":"m","system":"be brief","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200 (%s)", resp.StatusCode, string(body))
	}
	if upstreamModel != "m" {
		t.Errorf("upstream model: got %v want m", upstreamModel)
	}
	// The system prompt became the first OpenAI message.
	if len(upstreamMessages) != 2 {
		t.Fatalf("upstream messages: got %d want 2 (system + user)", len(upstreamMessages))
	}
	if first := upstreamMessages[0].(map[string]any); first["role"] != "system" || first["content"] != "be brief" {
		t.Errorf("system message: got %v", first)
	}

	var reply struct {
		Model           string         `json:"model"`
		Message         map[string]any `json:"message"`
		Done            bool           `json:"done"`
		DoneReason      string         `json:"done_reason"`
		PromptEvalCount int            `json:"prompt_eval_count"`
		EvalCount       int            `json:"eval_count"`
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		t.Fatalf("decode reply %s: %v", string(body), err)
	}
	if reply.Model != "served-model" {
		t.Errorf("reply model should echo the served model, got %q", reply.Model)
	}
	if !reply.Done || reply.DoneReason != "stop" {
		t.Errorf("done/done_reason: got %v/%q", reply.Done, reply.DoneReason)
	}
	if reply.Message["content"] != "hello there" || reply.Message["role"] != "assistant" {
		t.Errorf("reply message: got %v", reply.Message)
	}
	if reply.PromptEvalCount != 3 || reply.EvalCount != 2 {
		t.Errorf("token counts: prompt=%d eval=%d want 3/2", reply.PromptEvalCount, reply.EvalCount)
	}
}

func TestFacadeChatBufferedForwardsOptions(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := decodeJSONBody(t, r)
		for field, want := range map[string]any{
			"temperature": 0.5,
			"top_p":       0.9,
			"top_k":       float64(40),
			"seed":        float64(7),
			"max_tokens":  float64(64),
		} {
			if got := body[field]; got != want {
				t.Errorf("option %s: got %v want %v", field, got, want)
			}
		}
		if stop, ok := body["stop"].([]any); !ok || len(stop) != 1 || stop[0] != "END" {
			t.Errorf("stop: got %v want [END]", body["stop"])
		}
		_, _ = w.Write([]byte(`{"model":"m","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer upstream.Close()
	f := newTestFacade(t, upstream.URL)

	resp, _ := postChat(t, f.URL, `{"model":"m","stream":false,"options":{"temperature":0.5,"top_p":0.9,"top_k":40,"seed":7,"num_predict":64,"stop":"END","num_ctx":8192}}`)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d", resp.StatusCode)
	}
}

func TestFacadeChatStreamTranslation(t *testing.T) {
	var upstreamStream, upstreamIncludeUsage any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := decodeJSONBody(t, r)
		upstreamStream, _ = body["stream"].(bool)
		if so, ok := body["stream_options"].(map[string]any); ok {
			upstreamIncludeUsage, _ = so["include_usage"].(bool)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		frames := []string{
			`data: {"model":"served","choices":[{"delta":{"role":"assistant","content":""}}]}` + "\n\n",
			`data: {"model":"served","choices":[{"delta":{"content":"Hel"}}]}` + "\n\n",
			`data: {"model":"served","choices":[{"delta":{"content":"lo"}}]}` + "\n\n",
			`data: {"model":"served","choices":[{"delta":{"content":""},"finish_reason":"stop"}]}` + "\n\n",
			// The usage-only event the facade asked for itself: it must be
			// swallowed and folded into the final chunk's stats.
			`data: {"model":"served","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2}}` + "\n\n",
			"data: [DONE]\n\n",
		}
		for _, frame := range frames {
			_, _ = w.Write([]byte(frame))
			flusher.Flush()
		}
	}))
	defer upstream.Close()
	f := newTestFacade(t, upstream.URL)

	// Streaming is the Ollama default: stream omitted.
	resp, body := postChat(t, f.URL, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d (%s)", resp.StatusCode, string(body))
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/x-ndjson" {
		t.Errorf("content type: got %q", ct)
	}
	if upstreamStream != true || upstreamIncludeUsage != true {
		t.Errorf("upstream streaming request wrong: stream=%v include_usage=%v", upstreamStream, upstreamIncludeUsage)
	}

	lines := ndjsonLines(t, body)
	if len(lines) != 3 {
		t.Fatalf("ndjson lines: got %d want 3 (2 content + final):\n%s", len(lines), string(body))
	}
	if content := lines[0]["message"].(map[string]any)["content"]; content != "Hel" {
		t.Errorf("first content: got %v", content)
	}
	if done, _ := lines[0]["done"].(bool); done {
		t.Error("content lines must not be marked done")
	}
	final := lines[2]
	if done, _ := final["done"].(bool); !done {
		t.Error("final line must be done")
	}
	if final["done_reason"] != "stop" {
		t.Errorf("done_reason: got %v want stop", final["done_reason"])
	}
	if final["eval_count"] != float64(2) || final["prompt_eval_count"] != float64(5) {
		t.Errorf("final stats: got eval=%v prompt_eval=%v want 2/5", final["eval_count"], final["prompt_eval_count"])
	}
	if strings.Contains(string(body), "usage") {
		t.Errorf("the usage event must be swallowed, body:\n%s", string(body))
	}
	if msg := final["message"].(map[string]any); msg["role"] != "assistant" {
		t.Errorf("final message: got %v", msg)
	}
}

func TestFacadeChatStreamUpstreamErrorMapsStatus(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"no worker serving model \"m\""}}`))
	}))
	defer upstream.Close()
	f := newTestFacade(t, upstream.URL)

	resp, body := postChat(t, f.URL, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status: got %d want 503", resp.StatusCode)
	}
	var env struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil || env.Error == "" {
		t.Errorf("error envelope: got %q (err %v)", string(body), err)
	}
	if !strings.Contains(env.Error, "no worker serving model") {
		t.Errorf("error message: got %q", env.Error)
	}
}

func TestFacadeChatToolsRejected(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("no upstream call expected, got %s %s", r.Method, r.URL.Path)
	}))
	defer upstream.Close()
	f := newTestFacade(t, upstream.URL)

	resp, body := postChat(t, f.URL, `{"model":"m","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f"}}]}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400", resp.StatusCode)
	}
	if !strings.Contains(string(body), "not supported") {
		t.Errorf("body: got %q", string(body))
	}
}

func TestFacadeChatImagesBecomeDataURIs(t *testing.T) {
	pngB64 := base64.StdEncoding.EncodeToString(append([]byte("\x89PNG\r\n\x1a\n"), 0, 0, 0, 13))
	jpegB64 := base64.StdEncoding.EncodeToString([]byte("\xff\xd8\xff\xe0tail"))
	var gotParts []map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := decodeJSONBody(t, r)
		msgs, _ := body["messages"].([]any)
		if len(msgs) != 1 {
			t.Errorf("messages: got %d want 1", len(msgs))
			return
		}
		first := msgs[0].(map[string]any)
		parts, ok := first["content"].([]any)
		if !ok {
			t.Errorf("content should be parts, got %v", first["content"])
			return
		}
		for _, p := range parts {
			gotParts = append(gotParts, p.(map[string]any))
		}
		_, _ = w.Write([]byte(`{"model":"m","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer upstream.Close()
	f := newTestFacade(t, upstream.URL)

	resp, _ := postChat(t, f.URL, `{"model":"m","stream":false,"messages":[{"role":"user","content":"what is this?","images":["`+pngB64+`","`+jpegB64+`"]}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d", resp.StatusCode)
	}
	if len(gotParts) != 3 {
		t.Fatalf("parts: got %d want 3", len(gotParts))
	}
	if gotParts[0]["type"] != "text" || gotParts[0]["text"] != "what is this?" {
		t.Errorf("text part: got %v", gotParts[0])
	}
	if got, want := gotParts[1]["image_url"].(map[string]any)["url"], "data:image/png;base64,"+pngB64; got != want {
		t.Errorf("png part: got %q want %q", got, want)
	}
	if got, want := gotParts[2]["image_url"].(map[string]any)["url"], "data:image/jpeg;base64,"+jpegB64; got != want {
		t.Errorf("jpeg part: got %q want %q", got, want)
	}
}

func TestFacadeGenerateStreamTranslation(t *testing.T) {
	var upstreamMessages []any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := decodeJSONBody(t, r)
		upstreamMessages, _ = body["messages"].([]any)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for _, frame := range []string{
			`data: {"model":"served","choices":[{"delta":{"content":"Hel"}}]}` + "\n\n",
			`data: {"model":"served","choices":[{"delta":{"content":"lo"}}]}` + "\n\n",
			`data: {"model":"served","choices":[{"delta":{"content":""},"finish_reason":"stop"}]}` + "\n\n",
			`data: {"model":"served","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2}}` + "\n\n",
			"data: [DONE]\n\n",
		} {
			_, _ = w.Write([]byte(frame))
			flusher.Flush()
		}
	}))
	defer upstream.Close()
	f := newTestFacade(t, upstream.URL)

	resp, err := http.Post(f.URL+"/api/generate", "application/json", strings.NewReader(`{"model":"m","prompt":"say hi","system":"be nice"}`))
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	// system + prompt became OpenAI messages.
	if len(upstreamMessages) != 2 {
		t.Fatalf("upstream messages: got %d want 2", len(upstreamMessages))
	}
	first := upstreamMessages[0].(map[string]any)
	if first["role"] != "system" || first["content"] != "be nice" {
		t.Errorf("system message: got %v", first)
	}
	second := upstreamMessages[1].(map[string]any)
	if second["role"] != "user" || second["content"] != "say hi" {
		t.Errorf("user message: got %v", second)
	}

	lines := ndjsonLines(t, body)
	if len(lines) != 3 {
		t.Fatalf("ndjson lines: got %d want 3:\n%s", len(lines), string(body))
	}
	if lines[0]["response"] != "Hel" {
		t.Errorf("first response chunk: got %v", lines[0]["response"])
	}
	final := lines[2]
	if done, _ := final["done"].(bool); !done {
		t.Error("final line must be done")
	}
	if final["eval_count"] != float64(2) || final["prompt_eval_count"] != float64(1) {
		t.Errorf("final stats: got %v/%v want 2/1", final["eval_count"], final["prompt_eval_count"])
	}
}

func TestFacadeEmbedTranslation(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			t.Errorf("upstream path: got %q", r.URL.Path)
		}
		body := decodeJSONBody(t, r)
		if body["input"] != "hello" {
			t.Errorf("upstream input: got %v want hello", body["input"])
		}
		_, _ = w.Write([]byte(`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"model":"e"}`))
	}))
	defer upstream.Close()
	f := newTestFacade(t, upstream.URL)

	resp, err := http.Post(f.URL+"/api/embed", "application/json", strings.NewReader(`{"model":"e","input":"hello"}`))
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var out struct {
		Model      string      `json:"model"`
		Embeddings [][]float32 `json:"embeddings"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Model != "e" || len(out.Embeddings) != 1 || len(out.Embeddings[0]) != 2 {
		t.Errorf("embed reply: got %s", string(body))
	}
}

func TestFacadeEmbedSortsByIndex(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Out-of-order data array: the reply must preserve input order.
		_, _ = w.Write([]byte(`{"object":"list","data":[{"object":"embedding","index":1,"embedding":[3,4]},{"object":"embedding","index":0,"embedding":[1,2]}],"model":"e"}`))
	}))
	defer upstream.Close()
	f := newTestFacade(t, upstream.URL)

	resp, err := http.Post(f.URL+"/api/embed", "application/json", strings.NewReader(`{"model":"e","input":["a","b"]}`))
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var out struct {
		Embeddings [][]float32 `json:"embeddings"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Embeddings) != 2 || out.Embeddings[0][0] != 1 || out.Embeddings[1][0] != 3 {
		t.Errorf("embeddings not ordered by index: got %s", string(body))
	}
}

func TestFacadeLegacyEmbeddingsTranslation(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := decodeJSONBody(t, r)
		if body["input"] != "hello" {
			t.Errorf("legacy prompt should become input, got %v", body["input"])
		}
		_, _ = w.Write([]byte(`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.5]}],"model":"e"}`))
	}))
	defer upstream.Close()
	f := newTestFacade(t, upstream.URL)

	resp, err := http.Post(f.URL+"/api/embeddings", "application/json", strings.NewReader(`{"model":"e","prompt":"hello"}`))
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"embedding"`) || strings.Contains(string(body), `"embeddings"`) {
		t.Errorf("legacy reply shape: got %q", string(body))
	}
}

func TestFacadeTagsTranslatesModels(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Method != http.MethodGet {
			t.Errorf("upstream call: got %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-facade-test" {
			t.Errorf("upstream Authorization: got %q", got)
		}
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"qwen-flash","object":"model","created":1700000000,"owned_by":"ollama"}]}`))
	}))
	defer upstream.Close()
	f := newTestFacade(t, upstream.URL)

	resp, err := http.Get(f.URL + "/api/tags")
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var out struct {
		Models []struct {
			Name       string         `json:"name"`
			Model      string         `json:"model"`
			ModifiedAt string         `json:"modified_at"`
			Details    map[string]any `json:"details"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Models) != 1 {
		t.Fatalf("models: got %d want 1 (%s)", len(out.Models), string(body))
	}
	if out.Models[0].Name != "qwen-flash" || out.Models[0].Model != "qwen-flash" {
		t.Errorf("model names: got %+v", out.Models[0])
	}
	if !strings.HasPrefix(out.Models[0].ModifiedAt, "2023-11-14T22:13:20") {
		t.Errorf("modified_at from created: got %q", out.Models[0].ModifiedAt)
	}
	if out.Models[0].Details == nil {
		t.Error("details object should be present (even when blank)")
	}
}

func TestFacadeShowKnownAndUnknown(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"qwen-flash","object":"model","created":1700000000,"owned_by":"ollama"}]}`))
	}))
	defer upstream.Close()
	f := newTestFacade(t, upstream.URL)

	// Known model: a minimal, non-fabricated record.
	showResp, err := http.Post(f.URL+"/api/show", "application/json", strings.NewReader(`{"model":"qwen-flash"}`))
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	knownBody, _ := io.ReadAll(showResp.Body)
	showResp.Body.Close()
	if showResp.StatusCode != http.StatusOK {
		t.Fatalf("known model: status got %d (%s)", showResp.StatusCode, string(knownBody))
	}
	var shown map[string]any
	if err := json.Unmarshal(knownBody, &shown); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, field := range []string{"license", "modelfile", "parameters", "template", "model_info"} {
		if _, ok := shown[field]; !ok {
			t.Errorf("show reply missing field %q: got %v", field, shown)
		}
	}

	// Unknown model: Ollama's 404.
	missing, err := http.Post(f.URL+"/api/show", "application/json", strings.NewReader(`{"model":"nope"}`))
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer missing.Body.Close()
	if missing.StatusCode != http.StatusNotFound {
		t.Errorf("unknown model: status got %d want 404", missing.StatusCode)
	}
}

func TestFacadeShowWithoutModelError(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("no upstream call expected, got %s %s", r.Method, r.URL.Path)
	}))
	defer upstream.Close()
	f := newTestFacade(t, upstream.URL)

	resp, err := http.Post(f.URL+"/api/show", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400", resp.StatusCode)
	}
}
