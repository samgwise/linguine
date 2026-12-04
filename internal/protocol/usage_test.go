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

func TestParseResponseUsage(t *testing.T) {
	withUsage := []byte(`{"id":"1","choices":[{"message":{"role":"assistant"}}],"usage":{"prompt_tokens":11,"completion_tokens":22}}`)
	u, ok := ParseResponseUsage(withUsage)
	if !ok || u.PromptTokens != 11 || u.CompletionTokens != 22 {
		t.Errorf("usage parse: got %v ok=%v", u, ok)
	}
	if _, ok := ParseResponseUsage([]byte(`{"id":"1","choices":[]}`)); ok {
		t.Error("body without usage should not parse")
	}
	if _, ok := ParseResponseUsage([]byte(`not json`)); ok {
		t.Error("invalid JSON should not parse")
	}
}

func TestHarvestSSEUsageDropsInjectedUsageEvent(t *testing.T) {
	payload := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":7}}\n\n" +
		"data: [DONE]\n\n"
	fwd, usage, found := HarvestSSEUsage([]byte(payload), true)
	if !found || usage.PromptTokens != 5 || usage.CompletionTokens != 7 {
		t.Fatalf("usage not harvested: got %v found=%v", usage, found)
	}
	forwarded := string(fwd)
	if strings.Contains(forwarded, "prompt_tokens") {
		t.Errorf("injected usage event should be withheld from the client:\n got %q", forwarded)
	}
	if !strings.Contains(forwarded, "content\":\"hi") || !strings.Contains(forwarded, "[DONE]") {
		t.Errorf("delta and [DONE] must survive the drop:\n got %q", forwarded)
	}
}

func TestHarvestSSEUsageForwardsWhenClientOptedIn(t *testing.T) {
	payload := "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":2}}\n\n"
	fwd, usage, found := HarvestSSEUsage([]byte(payload), false)
	if !found || usage.PromptTokens != 1 || usage.CompletionTokens != 2 {
		t.Fatalf("usage not harvested: got %v found=%v", usage, found)
	}
	if string(fwd) != payload {
		t.Errorf("opted-in usage event must pass through untouched:\n got %q want %q", fwd, payload)
	}
}

func TestHarvestSSEUsageWithoutUsageChunk(t *testing.T) {
	payload := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"
	fwd, _, found := HarvestSSEUsage([]byte(payload), true)
	if found {
		t.Error("no usage chunk should mean nothing harvested")
	}
	if string(fwd) != payload {
		t.Errorf("payload without usage should be forwarded byte-identical:\n got %q", fwd)
	}
}
