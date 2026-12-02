package worker

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/samgw/linguine/internal/protocol"
)

// blockingEngine proxies by blocking until its request context is cancelled,
// then closing release — a stand-in for an upstream engine mid-generation.
type blockingEngine struct {
	release chan struct{}
}

func (b *blockingEngine) Proxy(ctx context.Context, path, contentType string, body []byte) (io.ReadCloser, error) {
	<-ctx.Done()
	close(b.release)
	return nil, ctx.Err()
}

// TestHandleAbortCancelsInFlightJob checks that an abort frame cancels the
// matching dispatch's context so a client disconnect stops the upstream
// request instead of letting the engine generate for nothing.
func TestHandleAbortCancelsInFlightJob(t *testing.T) {
	release := make(chan struct{})
	d, err := NewDaemon("inproc://linguine-abort-test", "node-abort", "tok", newTestRegistry(&blockingEngine{release: release}))
	if err != nil {
		t.Fatalf("new daemon: %v", err)
	}
	defer d.Close()

	env := &protocol.Envelope{ReqID: "job-42", Path: protocol.IngressChatCompletions, ContentType: "application/json", Payload: []byte(`{}`)}
	done := make(chan struct{})
	go func() {
		// The backtrace is a dummy token; the send of the trailing error
		// frame fails on the unconnected socket and is only logged.
		d.handleJob(context.Background(), []byte{0x80, 0, 0, 0}, env)
		close(done)
	}()

	// Wait until the job has registered its cancel func.
	deadline := time.Now().Add(5 * time.Second)
	for {
		d.mu.Lock()
		n := len(d.jobs)
		d.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job never registered with the daemon")
		}
		time.Sleep(5 * time.Millisecond)
	}

	d.handleAbort([]byte("job-42"))
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("abort did not cancel the in-flight job")
	}

	// The job's exit path must have unregistered it; an abort for the now
	// unknown reqID is a no-op (no panic, no effect).
	d.mu.Lock()
	n := len(d.jobs)
	d.mu.Unlock()
	if n != 0 {
		t.Errorf("jobs after completion: got %d, want 0", n)
	}
	d.handleAbort([]byte("job-42"))
}

// TestIsCleanRunError pins the classification the worker's entrypoint uses
// to decide between a clean shutdown and a fatal startup failure.
func TestIsCleanRunError(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		clean bool
	}{
		{"nil error", nil, true},
		{"context cancelled", context.Canceled, true},
		{"deadline exceeded", context.DeadlineExceeded, false},
		{"dial failure", errors.New("worker: dial router: connection refused"), false},
	}
	for _, tc := range cases {
		if got := IsCleanRunError(tc.err); got != tc.clean {
			t.Errorf("%s: IsCleanRunError = %v, want %v", tc.name, got, tc.clean)
		}
	}
}
