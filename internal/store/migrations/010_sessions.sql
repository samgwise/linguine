-- linguine migration 010: session affinity — the router's memory of which
-- node last served a conversation, so follow-up turns pin to that node while
-- it is healthy and cheap enough (its engine's prompt cache likely still
-- holds the conversation's KV). session_id is a router-computed hash of the
-- authenticated key, model and conversation prefix — clients need cooperate
-- in nothing. node_id is a node NAME, not a foreign key: affinity to a
-- vanished node is handled by lookup-then-health-check, and node rows must
-- be free to outlive or outlast sessions. Expired rows are cleaned
-- opportunistically at lookup. Source of truth: design/schema.dbml.
-- Statements are split on ';' by the migration runner (comment/string aware).

CREATE TABLE sessions (
    session_id TEXT PRIMARY KEY NOT NULL,
    node_id    TEXT NOT NULL,
    model      TEXT NOT NULL,
    last_seen  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    expires_at DATETIME NOT NULL
);

CREATE INDEX idx_sessions_expires ON sessions(expires_at);
