package router

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestAuditRecordsNoWorkerReason checks the 503 path: the reason the client
// saw is stored with the row, along with the key's human-readable name.
func TestAuditRecordsNoWorkerReason(t *testing.T) {
	h := setup(t, 0) // no worker enrolled

	req, err := http.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"ghost-model","stream":false}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+h.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.server.App().Test(req)
	if err != nil {
		t.Fatalf("app test: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status: got %d, want 503", resp.StatusCode)
	}

	_ = h.server.AuditRepo().Close() // flush the async writer
	entries, err := h.server.AuditRepo().Recent(context.Background(), 10, "")
	if err != nil {
		t.Fatalf("recent: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("audit rows: got %d, want 1", len(entries))
	}
	e := entries[0]
	if e.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status: got %d, want 503", e.StatusCode)
	}
	if want := `no worker serving model "ghost-model"`; e.ErrorMessage != want {
		t.Errorf("error message: got %q, want %q", e.ErrorMessage, want)
	}
	if e.KeyName != "test-key" {
		t.Errorf("key name: got %q, want test-key", e.KeyName)
	}
	if e.ModelServed != "ghost-model" {
		t.Errorf("model served: got %q, want ghost-model", e.ModelServed)
	}
}

// TestAuditRecordsEngineErrorReason checks the FrameTypeError path
// end-to-end: a failed resource activation is recorded with the worker's
// reason and the key's name, so the dashboard's 502 row explains itself.
func TestAuditRecordsEngineErrorReason(t *testing.T) {
	h := setup(t, 0)
	drv := &e2eDriver{fail: true}
	h.startResourceDaemon(t, "node-whisper", drv)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := h.server.Start(ctx)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer h.server.Shutdown()
	url := "http://" + ln.Addr().String() + "/v1/chat/completions"

	waitForResourceState(t, h, "node-whisper", "whisper", "cold")

	req, err := http.NewRequest("POST", url, strings.NewReader(`{"model":"whisper-large-v3-turbo","stream":false}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+h.key)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status: got %d, want 502", resp.StatusCode)
	}

	_ = h.server.AuditRepo().Close()
	entries, err := h.server.AuditRepo().Recent(context.Background(), 10, "")
	if err != nil {
		t.Fatalf("recent: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("no audit rows recorded")
	}
	e := entries[0]
	if e.StatusCode != http.StatusBadGateway {
		t.Errorf("status: got %d, want 502", e.StatusCode)
	}
	if !strings.Contains(e.ErrorMessage, "not available") {
		t.Errorf("error message should carry the worker's reason: %q", e.ErrorMessage)
	}
	if e.KeyName != "test-key" {
		t.Errorf("key name: got %q, want test-key", e.KeyName)
	}
}
