package protocol

import (
	"encoding/json"
	"testing"
)

func TestRewriteModelReplacesFieldAndPreservesTheRest(t *testing.T) {
	body := []byte(`{"model":"/Users/mluser/models/Qwen3.8-Flash-Next-4bit","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	got := RewriteModel(body, "qwen-flash")

	var v struct {
		Model    string `json:"model"`
		Stream   bool   `json:"stream"`
		Messages []any  `json:"messages"`
	}
	if err := json.Unmarshal(got, &v); err != nil {
		t.Fatalf("rewritten body is not valid JSON: %v (%s)", err, string(got))
	}
	if v.Model != "qwen-flash" {
		t.Errorf("model: got %q, want qwen-flash", v.Model)
	}
	if !v.Stream {
		t.Error("stream flag must survive the rewrite")
	}
	if len(v.Messages) != 1 {
		t.Errorf("messages must survive the rewrite, got %d", len(v.Messages))
	}
}

func TestRewriteModelLeavesNonJSONAlone(t *testing.T) {
	multipart := []byte("--boundary123\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nqwen\r\n--boundary123--\r\n")
	got := RewriteModel(multipart, "something-else")
	if string(got) != string(multipart) {
		t.Errorf("multipart body must be returned byte-identical, got %q", string(got))
	}
}

func TestRewriteModelEdgeCases(t *testing.T) {
	body := []byte(`{"model":"a"}`)
	// An empty target changes nothing.
	if got := RewriteModel(body, ""); string(got) != string(body) {
		t.Errorf("empty model: got %q, want the original body", string(got))
	}
	// An empty body stays empty.
	if got := RewriteModel(nil, "x"); got != nil {
		t.Errorf("nil body: got %q, want nil", string(got))
	}
	// A body with no model field gains one — the caller resolved a model to
	// route by, so the engine should see it.
	got := RewriteModel([]byte(`{"messages":[]}`), "m1")
	var v struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(got, &v); err != nil || v.Model != "m1" {
		t.Errorf("model-less body: got %q (model %q, err %v), want model m1", string(got), v.Model, err)
	}
}
