// Package affinity manages the router's session→node memory: which node last
// served a conversation, so follow-up turns pin to that node while it is
// healthy — its engine's prompt cache likely still holds the conversation's
// KV, and re-routing would pay the replay cost of re-prefilling it.
//
// The session identity is computed by the router (SessionID): a hash of the
// authenticated key, the resolved model and the conversation's first message
// — stable across a conversation's turns and needing no client cooperation.
// Rows live in SQLite (surviving router restarts), expire after the
// configured idle TTL, and are cleaned opportunistically at lookup.
package affinity

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"time"

	"github.com/jonboulle/clockwork"
)

// defaultSessionTTL bounds how long an idle conversation's affinity holds.
// Engines evict prompt caches on their own schedules; the router's memory
// need not outlive a generous idle window.
const defaultSessionTTL = 30 * time.Minute

// SessionID computes a conversation's stable identifier from the
// authenticated key id, the resolved (post-alias) model and the
// conversation's prefix — the first message's content, which every turn of a
// conversation replays unchanged. Returns "" for bodies without messages
// (untargeted probes, audio forms): those carry no session to pin.
func SessionID(apiKeyID, model string, body []byte) string {
	var v struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if apiKeyID == "" || model == "" || len(body) == 0 {
		return ""
	}
	if err := json.Unmarshal(body, &v); err != nil || len(v.Messages) == 0 {
		return ""
	}
	// The first message's raw content — a JSON string or content-parts
	// array — is the conversation's stable anchor. Content bytes hash
	// verbatim: turns append, they never rewrite the first message.
	h := sha256.New()
	h.Write([]byte(apiKeyID))
	h.Write([]byte{0})
	h.Write([]byte(model))
	h.Write([]byte{0})
	h.Write(v.Messages[0].Content)
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// Row is one conversation's affinity: the node to pin to, under which model,
// until when.
type Row struct {
	SessionID string
	NodeID    string
	Model     string
	LastSeen  time.Time
	ExpiresAt time.Time
}

// Repo manages the sessions table. Pin is a synchronous SQLite upsert — a
// single-statement WAL write is fast enough for the /v1 dispatch path and
// keeps last-write-wins ordering per session, which a queued writer would
// complicate.
type Repo struct {
	db  *sql.DB
	clk clockwork.Clock
	ttl time.Duration
}

// NewRepo opens the affinity repo on the given clock (the router's, so tests
// drive expiry deterministically; nil uses the real clock) with the idle TTL
// (0 applies the default).
func NewRepo(clk clockwork.Clock, db *sql.DB, ttl time.Duration) *Repo {
	if clk == nil {
		clk = clockwork.NewRealClock()
	}
	if ttl <= 0 {
		ttl = defaultSessionTTL
	}
	return &Repo{db: db, clk: clk, ttl: ttl}
}

// Lookup returns the session's pinned node, and whether a live (unexpired)
// row exists. A miss opportunistically deletes expired rows — infrequent
// enough per session and bounded by the index on expires_at.
func (r *Repo) Lookup(sessionID string) (Row, bool) {
	if r == nil || sessionID == "" {
		return Row{}, false
	}
	now := r.clk.Now().UTC()
	row := Row{}
	err := r.db.QueryRow(
		`SELECT session_id, node_id, model, last_seen, expires_at
		 FROM sessions WHERE session_id = ? AND expires_at > ?`,
		sessionID, now,
	).Scan(&row.SessionID, &row.NodeID, &row.Model, &row.LastSeen, &row.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		// Best-effort cleanup; a failure here is harmless backlog.
		_, _ = r.db.Exec(`DELETE FROM sessions WHERE expires_at <= ?`, now)
		return Row{}, false
	}
	if err != nil {
		log.Printf("[affinity] lookup %s: %v", sessionID, err)
		return Row{}, false
	}
	return row, true
}

// Pin records (or moves) a session's node, refreshing the TTL. Best-effort:
// a failed pin only costs a cache replay on the next turn, so the error is
// logged, not returned — dispatch must proceed regardless.
func (r *Repo) Pin(sessionID, nodeID, model string) {
	if r == nil || sessionID == "" || nodeID == "" || model == "" {
		return
	}
	now := r.clk.Now().UTC()
	if _, err := r.db.ExecContext(context.Background(),
		`INSERT INTO sessions (session_id, node_id, model, last_seen, expires_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(session_id) DO UPDATE SET
		     node_id = excluded.node_id,
		     model = excluded.model,
		     last_seen = excluded.last_seen,
		     expires_at = excluded.expires_at`,
		sessionID, nodeID, model, now, now.Add(r.ttl),
	); err != nil {
		log.Printf("[affinity] pin %s: %v", sessionID, err)
	}
}
