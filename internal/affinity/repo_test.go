package affinity

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/samgw/linguine/internal/store"
)

func chatBody(messages ...string) []byte {
	m := make([]map[string]string, len(messages))
	for i, c := range messages {
		m[i] = map[string]string{"role": "user", "content": c}
	}
	b, _ := json.Marshal(map[string]any{"model": "llama-3.1-8b", "messages": m})
	return b
}

func TestSessionIDStableAcrossTurns(t *testing.T) {
	// Turn two appends messages; the first message anchors the identity, so
	// both turns hash identically.
	turn1 := SessionID("key-1", "llama-3.1-8b", chatBody("hello there"))
	turn2 := SessionID("key-1", "llama-3.1-8b", chatBody("hello there", "and then?"))
	if turn1 == "" {
		t.Fatal("session id: got empty, want a hash")
	}
	if turn1 != turn2 {
		t.Errorf("turns of one conversation diverged: %q vs %q", turn1, turn2)
	}
	// A different key, model or opening message is a different session.
	if same := SessionID("key-2", "llama-3.1-8b", chatBody("hello there")); same == turn1 {
		t.Error("different api key should yield a different session")
	}
	if same := SessionID("key-1", "other-model", chatBody("hello there")); same == turn1 {
		t.Error("different model should yield a different session")
	}
	if same := SessionID("key-1", "llama-3.1-8b", chatBody("different opening")); same == turn1 {
		t.Error("different first message should yield a different session")
	}
	// No messages / no key: no session.
	if got := SessionID("key-1", "llama-3.1-8b", []byte(`{"model":"m"}`)); got != "" {
		t.Errorf("body without messages: got %q want empty", got)
	}
	if got := SessionID("", "m", chatBody("hi")); got != "" {
		t.Errorf("no api key: got %q want empty", got)
	}
}

func TestPinLookupExpiryAndRestart(t *testing.T) {
	clk := clockwork.NewFakeClock()
	path := filepath.Join(t.TempDir(), "affinity-test.db")
	st, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	r := NewRepo(clk, st.DB(), 30*time.Minute)

	sid := SessionID("key-1", "llama-3.1-8b", chatBody("hello"))
	if _, ok := r.Lookup(sid); ok {
		t.Fatal("unknown session: got a row, want none")
	}
	r.Pin(sid, "node-a", "llama-3.1-8b")
	row, ok := r.Lookup(sid)
	if !ok || row.NodeID != "node-a" || row.Model != "llama-3.1-8b" {
		t.Fatalf("pinned session: got %v/%v", row, ok)
	}
	// Re-pinning moves the session and refreshes the window.
	r.Pin(sid, "node-b", "llama-3.1-8b")
	if row, ok = r.Lookup(sid); !ok || row.NodeID != "node-b" {
		t.Fatalf("moved session: got %v/%v", row, ok)
	}

	// Expiry: past the TTL the row is gone, and the stale row is cleaned up.
	clk.Advance(31 * time.Minute)
	if _, ok := r.Lookup(sid); ok {
		t.Fatal("expired session: got a row, want none")
	}

	// Router-restart recovery: a fresh repo over the same database sees
	// rows pinned before the restart (within their TTL).
	r.Pin(sid, "node-a", "llama-3.1-8b")
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	st2, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()
	r2 := NewRepo(nil, st2.DB(), 30*time.Minute)
	if row, ok := r2.Lookup(sid); !ok || row.NodeID != "node-a" {
		t.Fatalf("affinity after restart: got %v/%v, want node-a", row, ok)
	}
}
