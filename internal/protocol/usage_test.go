package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestInjectStreamUsageAddsOption(t *testing.T) {
	body := []byte(`{"model":"m","stream":true}`)
	out, injected := InjectStreamUsage(body)
	if !injected {
		t.Fatal("expected the include_usage option to be injected")
	}
	var v struct {
		Stream        bool `json:"stream"`
		StreamOptions *struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		t.Fatalf("rewritten body is not JSON: %v", err)
	}
	if !v.Stream {
		t.Error("stream flag lost in rewrite")
	}
	if v.StreamOptions == nil || !v.StreamOptions.IncludeUsage {
		t.Error("stream_options.include_usage not set")
	}
}

func TestInjectStreamUsageLeavesClientOptInAlone(t *testing.T) {
	body := []byte(`{"model":"m","stream":true,"stream_options":{"include_usage":true}}`)
	out, injected := InjectStreamUsage(body)
	if injected {
		t.Error("a client that asked for usage must not be rewritten")
	}
	if string(out) != string(body) {
		t.Errorf("body changed: got %q want %q", out, body)
	}
}

func TestInjectStreamUsageSkipsNonStreaming(t *testing.T) {
	for _, body := range []string{
		`{"model":"m","stream":false}`,
		`not json`,
		``,
	} {
		if _, injected := InjectStreamUsage([]byte(body)); injected {
			t.Errorf("body %q should not be rewritten", body)
		}
	}
}

func TestParseResponseMeta(t *testing.T) {
	withBoth := []byte(`{"id":"1","model":"served-model","choices":[{"message":{"role":"assistant"}}],"usage":{"prompt_tokens":11,"completion_tokens":22}}`)
	m := ParseResponseMeta(withBoth)
	if !m.HasUsage || m.Usage.PromptTokens != 11 || m.Usage.CompletionTokens != 22 || m.Model != "served-model" {
		t.Errorf("meta parse: got %+v", m)
	}
	modelOnly := ParseResponseMeta([]byte(`{"id":"1","model":"m","choices":[]}`))
	if modelOnly.HasUsage || modelOnly.Model != "m" {
		t.Errorf("model-only parse: got %+v", modelOnly)
	}
	if (ParseResponseMeta([]byte(`{"id":"1","choices":[]}`))).HasUsage {
		t.Error("body without usage should not claim usage")
	}
	if (ParseResponseMeta([]byte(`not json`))).HasUsage {
		t.Error("invalid JSON should not claim usage")
	}
}

func TestHarvestSSEDropsInjectedUsageEvent(t *testing.T) {
	payload := "data: {\"model\":\"echo\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":7}}\n\n" +
		"data: [DONE]\n\n"
	fwd, meta, foundUsage := HarvestSSE([]byte(payload), true)
	if !foundUsage || meta.Usage.PromptTokens != 5 || meta.Usage.CompletionTokens != 7 {
		t.Fatalf("usage not harvested: got %+v foundUsage=%v", meta, foundUsage)
	}
	if meta.Model != "echo" {
		t.Errorf("echoed model not harvested: got %q", meta.Model)
	}
	forwarded := string(fwd)
	if strings.Contains(forwarded, "prompt_tokens") {
		t.Errorf("injected usage event should be withheld from the client:\n got %q", forwarded)
	}
	if !strings.Contains(forwarded, "content\":\"hi") || !strings.Contains(forwarded, "[DONE]") {
		t.Errorf("delta and [DONE] must survive the drop:\n got %q", forwarded)
	}
}

func TestHarvestSSEForwardsWhenClientOptedIn(t *testing.T) {
	payload := "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":2}}\n\n"
	fwd, meta, foundUsage := HarvestSSE([]byte(payload), false)
	if !foundUsage || meta.Usage.PromptTokens != 1 || meta.Usage.CompletionTokens != 2 {
		t.Fatalf("usage not harvested: got %+v foundUsage=%v", meta, foundUsage)
	}
	if string(fwd) != payload {
		t.Errorf("opted-in usage event must pass through untouched:\n got %q want %q", fwd, payload)
	}
}

func TestHarvestSSEWithoutUsageChunk(t *testing.T) {
	payload := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"
	fwd, meta, foundUsage := HarvestSSE([]byte(payload), true)
	if foundUsage {
		t.Error("no usage chunk should mean no usage harvested")
	}
	if meta.Model != "" {
		t.Errorf("no model echo should mean no model harvested: got %q", meta.Model)
	}
	if string(fwd) != payload {
		t.Errorf("payload without usage should be forwarded byte-identical:\n got %q", fwd)
	}
}
