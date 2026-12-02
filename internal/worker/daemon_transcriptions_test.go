package worker

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/samgw/linguine/internal/engine"
	"github.com/samgw/linguine/internal/mesh"
	"github.com/samgw/linguine/internal/protocol"
)

// textStub is a transcription-style engine: any POST is answered with a fixed
// JSON body identifying which stub served the request.
func textStub(t *testing.T, marker string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"text":"` + marker + `"}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// transcriptionBody builds a multipart audio form with the given fields.
func transcriptionBody(t *testing.T, fields map[string]string) ([]byte, string) {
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

func TestDaemonRoutesTranscriptionsByFormModel(t *testing.T) {
	whisper := textStub(t, "whisper-ok")
	ollama := textStub(t, "ollama-ok")

	router, err := mesh.NewRouter()
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	defer router.Close()
	addr := uniqueWorkerAddr(t)
	if err := router.Listen(addr, nil); err != nil {
		t.Fatalf("listen: %v", err)
	}

	// The first engine is the fallback; the whisper engine claims its model
	// explicitly, as an operator would pin it in config.
	d, err := NewDaemon(addr, "node-audio", "tok",
		NewEngineRegistry(
			RegisteredEngine{Name: "ollama", Engine: engine.NewProxyEngine(ollama.URL + "/v1/chat/completions")},
			RegisteredEngine{Name: "whisper", Engine: engine.NewProxyEngine(whisper.URL + "/v1/chat/completions"), Serves: []string{"whisper-large-v3"}},
		),
		WithHeartbeatInterval(time.Second))
	if err != nil {
		t.Fatalf("new daemon: %v", err)
	}
	defer d.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = d.Run(ctx) }()

	pipe := waitForHeartbeat(t, router)

	collectReply := func(reqID string) string {
		t.Helper()
		for i := 0; i < 10; i++ {
			msg, err := router.Recv()
			if err != nil {
				t.Fatalf("recv reply: %v", err)
			}
			env, derr := protocol.DecodeEnvelope(msg.Body)
			msg.Free()
			if derr != nil {
				continue
			}
			if env.ReqID != reqID {
				continue // heartbeats and other control traffic
			}
			f, ferr := protocol.DecodeFrame(env.Payload)
			if ferr != nil {
				t.Fatalf("decode frame: %v", ferr)
			}
			switch f.Type {
			case protocol.FrameTypeChunk:
				return string(f.Payload)
			case protocol.FrameTypeError:
				t.Fatalf("error frame: %s", f.Payload)
			default:
				t.Fatalf("unexpected frame type %d", f.Type)
			}
		}
		t.Fatal("no reply received")
		return ""
	}

	// A transcription naming the whisper model must land on the whisper
	// engine, not on the first (fallback) engine.
	body, ctype := transcriptionBody(t, map[string]string{"model": "whisper-large-v3"})
	jobEnv := &protocol.Envelope{ReqID: "job-audio", Path: protocol.IngressAudioTranscriptions, ContentType: ctype, Payload: body}
	if err := router.SendTo(pipe, jobEnv.Encode()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if got := collectReply("job-audio"); got != `{"text":"whisper-ok"}` {
		t.Errorf("whisper transcription: got %q want the whisper engine's reply", got)
	}

	// A transcription without a model field falls back to the first engine.
	body2, ctype2 := transcriptionBody(t, nil)
	jobEnv2 := &protocol.Envelope{ReqID: "job-audio-2", Path: protocol.IngressAudioTranscriptions, ContentType: ctype2, Payload: body2}
	if err := router.SendTo(pipe, jobEnv2.Encode()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if got := collectReply("job-audio-2"); got != `{"text":"ollama-ok"}` {
		t.Errorf("unmodelled transcription: got %q want the first engine's reply", got)
	}
}

// TestDaemonPathReachesUpstream proves the ingress path survives the mesh and
// the worker proxies to the matching upstream endpoint.
func TestDaemonPathReachesUpstream(t *testing.T) {
	// gotPath is written by the stub's handler goroutine and polled by this
	// one; guard it or the race detector (rightly) fails the test.
	var mu sync.Mutex
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPath = r.URL.Path
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()

	router, err := mesh.NewRouter()
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	defer router.Close()
	addr := uniqueWorkerAddr(t)
	if err := router.Listen(addr, nil); err != nil {
		t.Fatalf("listen: %v", err)
	}
	d, err := NewDaemon(addr, "node-path", "tok",
		newTestRegistry(engine.NewProxyEngine(srv.URL+"/v1/chat/completions")),
		WithHeartbeatInterval(time.Second))
	if err != nil {
		t.Fatalf("new daemon: %v", err)
	}
	defer d.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = d.Run(ctx) }()

	pipe := waitForHeartbeat(t, router)
	body, ctype := transcriptionBody(t, map[string]string{"model": "any"})
	jobEnv := &protocol.Envelope{ReqID: "job-path", Path: protocol.IngressAudioTranscriptions, ContentType: ctype, Payload: body}
	if err := router.SendTo(pipe, jobEnv.Encode()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		seenPath := gotPath
		mu.Unlock()
		if seenPath != "" {
			break
		}
		msg, err := router.Recv()
		if err != nil {
			continue
		}
		env, derr := protocol.DecodeEnvelope(msg.Body)
		msg.Free()
		if derr != nil || env.ReqID != "job-path" {
			continue
		}
		f, ferr := protocol.DecodeFrame(env.Payload)
		if ferr != nil {
			t.Fatalf("decode frame: %v", ferr)
		}
		if f.Type == protocol.FrameTypeError {
			t.Fatalf("error frame: %s", f.Payload)
		}
	}
	mu.Lock()
	seenPath := gotPath
	mu.Unlock()
	if seenPath != "/v1/audio/transcriptions" {
		t.Errorf("upstream path: got %q want /v1/audio/transcriptions", seenPath)
	}
}
