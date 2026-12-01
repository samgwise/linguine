package protocol

import (
	"bytes"
	"mime/multipart"
	"testing"
)

// multipartBody builds a multipart form body with the given fields plus one
// file part, returning the body and its content type.
func multipartBody(t *testing.T, fields map[string]string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			t.Fatalf("write field: %v", err)
		}
	}
	fw, err := w.CreateFormFile("file", "audio.wav")
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := fw.Write(bytes.Repeat([]byte("audio"), 64)); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}
	return buf.Bytes(), w.FormDataContentType()
}

func TestParseFormModelExtractsModelField(t *testing.T) {
	body, ctype := multipartBody(t, map[string]string{"model": "whisper-large-v3-turbo"})
	if got := ParseFormModel(body, ctype); got != "whisper-large-v3-turbo" {
		t.Errorf("ParseFormModel: got %q want whisper-large-v3-turbo", got)
	}
}

func TestParseFormModelEmptyWhenAbsent(t *testing.T) {
	body, ctype := multipartBody(t, nil)
	if got := ParseFormModel(body, ctype); got != "" {
		t.Errorf("ParseFormModel without a model field: got %q want empty", got)
	}
	if got := ParseFormModel([]byte("junk"), "multipart/form-data; boundary=x"); got != "" {
		t.Errorf("ParseFormModel with a junk body: got %q want empty", got)
	}
	if got := ParseFormModel([]byte{}, "not a media type"); got != "" {
		t.Errorf("ParseFormModel with a bad content type: got %q want empty", got)
	}
}

func TestRequestModelByPath(t *testing.T) {
	jsonBody := []byte(`{"model":"llama-3.1-8b"}`)
	formBody, ctype := multipartBody(t, map[string]string{"model": "whisper-large-v3"})

	if got := RequestModel(IngressChatCompletions, "application/json", jsonBody); got != "llama-3.1-8b" {
		t.Errorf("chat model: got %q want llama-3.1-8b", got)
	}
	if got := RequestModel("", "application/json", jsonBody); got != "llama-3.1-8b" {
		t.Errorf("empty path falls back to JSON parsing: got %q want llama-3.1-8b", got)
	}
	if got := RequestModel(IngressAudioTranscriptions, ctype, formBody); got != "whisper-large-v3" {
		t.Errorf("transcription model: got %q want whisper-large-v3", got)
	}
	if got := RequestModel(IngressEmbeddings, "application/json", jsonBody); got != "llama-3.1-8b" {
		t.Errorf("embeddings model: got %q want llama-3.1-8b", got)
	}
	// A JSON body on the audio path must not be misparsed.
	if got := RequestModel(IngressAudioTranscriptions, "application/json", jsonBody); got != "" {
		t.Errorf("JSON body on the audio path: got %q want empty", got)
	}
}
