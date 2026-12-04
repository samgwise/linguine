package audit

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

// seedRow inserts one request_audit_logs row directly, bypassing the async
// writer so aggregate tests are deterministic. An empty createdAt uses the
// table's CURRENT_TIMESTAMP default (always inside a test window).
func seedRow(t *testing.T, db *sql.DB, e Entry, createdAt string) {
	t.Helper()
	q := `INSERT INTO request_audit_logs
		(api_key_id, node_id, model_requested, model_served, prompt_tokens,
		 completion_tokens, ttft_ms, total_duration_ms, was_streamed,
		 was_model_swapped, status_code, created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,COALESCE(?, CURRENT_TIMESTAMP))`
	if _, err := db.Exec(q,
		nullable(e.APIKeyID), nullable(e.NodeID), e.ModelRequested, e.ModelServed,
		e.PromptTokens, e.CompletionTokens, nullableInt(e.TTFTMs), nullableInt(e.TotalDurationMs),
		e.WasStreamed, e.WasModelSwapped, e.StatusCode, nullable(createdAt),
	); err != nil {
		t.Fatalf("seed row: %v", err)
	}
}

// seedNode inserts an extra node row so audit rows can reference it — the
// shared newTestRepo fixture only seeds node-1, and node_id is a foreign key.
func seedNode(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	if _, err := db.Exec(
		`INSERT INTO node_enrollment_tokens (id, node_name, status) VALUES (?, ?, 'active')`, "tok-"+id, id); err != nil {
		t.Fatalf("insert enrollment for %s: %v", id, err)
	}
	if _, err := db.Exec(
		`INSERT INTO nodes (id, token_id, status) VALUES (?, ?, 'offline')`, id, "tok-"+id); err != nil {
		t.Fatalf("insert node %s: %v", id, err)
	}
}

func TestSummaryAggregatesWindow(t *testing.T) {
	repo, db, _ := newTestRepo(t)
	defer repo.Close()
	seedNode(t, db, "node-2")
	now := time.Now().UTC().Format(sqliteTimeFormat)
	seedRow(t, db, Entry{NodeID: "node-1", ModelServed: "m-a", PromptTokens: 10, CompletionTokens: 20, TTFTMs: 100, TotalDurationMs: 600, StatusCode: 200}, now)
	seedRow(t, db, Entry{NodeID: "node-1", ModelServed: "m-b", PromptTokens: 5, StatusCode: 500}, now)
	seedRow(t, db, Entry{NodeID: "node-2", ModelServed: "m-a", PromptTokens: 7, CompletionTokens: 11, TTFTMs: 50, TotalDurationMs: 400, StatusCode: 200}, now)

	s, err := repo.Summary(context.Background(), 24*time.Hour)
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if s.Requests != 3 || s.Errors != 1 || s.PromptTokens != 22 || s.CompletionTokens != 31 {
		t.Errorf("summary: got %+v, want requests=3 errors=1 prompt=22 completion=31", s)
	}
}

func TestSummaryEmptyWindow(t *testing.T) {
	repo, _, _ := newTestRepo(t)
	defer repo.Close()
	s, err := repo.Summary(context.Background(), 24*time.Hour)
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if s.Requests != 0 || s.Errors != 0 || s.PromptTokens != 0 || s.CompletionTokens != 0 {
		t.Errorf("empty summary should be zeroed: got %+v", s)
	}
}

func TestByModelAggregates(t *testing.T) {
	repo, db, _ := newTestRepo(t)
	defer repo.Close()
	seedNode(t, db, "node-2")
	now := time.Now().UTC().Format(sqliteTimeFormat)
	// m-a: two requests; generation times 500ms (600-100) and 350ms (400-50).
	seedRow(t, db, Entry{NodeID: "node-1", ModelServed: "m-a", PromptTokens: 10, CompletionTokens: 20, TTFTMs: 100, TotalDurationMs: 600, StatusCode: 200}, now)
	seedRow(t, db, Entry{NodeID: "node-2", ModelServed: "m-a", PromptTokens: 7, CompletionTokens: 11, TTFTMs: 50, TotalDurationMs: 400, StatusCode: 200}, now)
	// m-b: one failing request with no TTFT (older rows) — TPS divisor uses
	// the full duration, zero tokens keep TPS at 0.
	seedRow(t, db, Entry{NodeID: "node-1", ModelServed: "m-b", TotalDurationMs: 300, StatusCode: 500}, now)

	rows, err := repo.ByModel(context.Background(), 24*time.Hour)
	if err != nil {
		t.Fatalf("by-model: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows: got %d want 2", len(rows))
	}
	// Busiest model first.
	if rows[0].Model != "m-a" {
		t.Fatalf("order: got[0]=%q want m-a", rows[0].Model)
	}
	m := rows[0]
	if m.Requests != 2 || m.Errors != 0 || m.PromptTokens != 17 || m.CompletionTokens != 31 {
		t.Errorf("m-a counts: got %+v", m)
	}
	if m.AvgTTFTMs != 75 || m.AvgDurationMs != 500 || m.MaxDurationMs != 600 {
		t.Errorf("m-a latency: got ttft=%v avg=%v max=%v want 75/500/600", m.AvgTTFTMs, m.AvgDurationMs, m.MaxDurationMs)
	}
	// 31 tokens over 850ms of generation time.
	if want := 31 * 1000.0 / 850.0; m.RealizedTPS < want-0.01 || m.RealizedTPS > want+0.01 {
		t.Errorf("m-a realized TPS: got %v want ~%v", m.RealizedTPS, want)
	}
	b := rows[1]
	if b.Model != "m-b" || b.Requests != 1 || b.Errors != 1 || b.AvgTTFTMs != 0 || b.RealizedTPS != 0 {
		t.Errorf("m-b row: got %+v", b)
	}
}

func TestByNodeAggregatesWithUnknownNode(t *testing.T) {
	repo, db, _ := newTestRepo(t)
	defer repo.Close()
	now := time.Now().UTC().Format(sqliteTimeFormat)
	// Two rows on node-1, one on no node: the busiest group must come first
	// (a count tie would leave the order to SQLite).
	seedRow(t, db, Entry{NodeID: "node-1", ModelServed: "m-a", CompletionTokens: 10, TotalDurationMs: 200, StatusCode: 200}, now)
	seedRow(t, db, Entry{NodeID: "node-1", ModelServed: "m-a", StatusCode: 200}, now)
	// A row with no node (unidentified dispatch) groups under the empty id.
	seedRow(t, db, Entry{ModelServed: "m-a", StatusCode: 200}, now)

	rows, err := repo.ByNode(context.Background(), 24*time.Hour)
	if err != nil {
		t.Fatalf("by-node: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows: got %d want 2", len(rows))
	}
	if rows[0].Node != "node-1" || rows[0].Requests != 2 {
		t.Errorf("order: got[0]=%q (%d requests) want node-1 (2)", rows[0].Node, rows[0].Requests)
	}
	if rows[1].Node != "" {
		t.Errorf("unknown node should group under empty id: got %q", rows[1].Node)
	}
}

func TestDailySeriesGroupsByUTCDate(t *testing.T) {
	repo, db, _ := newTestRepo(t)
	defer repo.Close()
	now := time.Now().UTC().Format(sqliteTimeFormat)
	old := time.Now().UTC().Add(-3 * 24 * time.Hour).Format(sqliteTimeFormat)
	seedRow(t, db, Entry{ModelServed: "m-a", PromptTokens: 1, StatusCode: 200}, now)
	seedRow(t, db, Entry{ModelServed: "m-a", StatusCode: 200}, now)
	seedRow(t, db, Entry{ModelServed: "m-a", StatusCode: 200}, old)

	rows, err := repo.DailySeries(context.Background(), 14)
	if err != nil {
		t.Fatalf("daily: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("days: got %d want 2", len(rows))
	}
	if rows[0].Day != old[:10] || rows[0].Requests != 1 {
		t.Errorf("old day: got %+v", rows[0])
	}
	if rows[1].Day != now[:10] || rows[1].Requests != 2 {
		t.Errorf("today: got %+v", rows[1])
	}
}

func TestPrunerDeletesOnlyExpiredRows(t *testing.T) {
	repo, db, _ := newTestRepo(t)
	defer repo.Close()
	now := time.Now().UTC().Format(sqliteTimeFormat)
	seedRow(t, db, Entry{ModelServed: "m-a", StatusCode: 200}, "2020-01-01 00:00:00")
	seedRow(t, db, Entry{ModelServed: "m-a", StatusCode: 200}, now)
	// The admin table shares the retention window.
	if _, err := db.Exec(
		`INSERT INTO admin_audit_logs (event, status_code, created_at) VALUES ('login_ok', 200, '2020-01-01 00:00:00')`); err != nil {
		t.Fatalf("seed admin row: %v", err)
	}

	p := NewPruner(db, 30*24*time.Hour, time.Hour)
	n, err := p.PruneOnce()
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if n != 2 {
		t.Errorf("pruned rows: got %d want 2", n)
	}
	var remaining int
	if err := db.QueryRow(`SELECT COUNT(*) FROM request_audit_logs`).Scan(&remaining); err != nil {
		t.Fatalf("count: %v", err)
	}
	if remaining != 1 {
		t.Errorf("request rows after prune: got %d want 1", remaining)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM admin_audit_logs`).Scan(&remaining); err != nil {
		t.Fatalf("count: %v", err)
	}
	if remaining != 0 {
		t.Errorf("admin rows after prune: got %d want 0", remaining)
	}
}

func TestPrunerZeroRetentionKeepsEverything(t *testing.T) {
	repo, db, _ := newTestRepo(t)
	defer repo.Close()
	seedRow(t, db, Entry{ModelServed: "m-a", StatusCode: 200}, "2020-01-01 00:00:00")

	p := NewPruner(db, 0, time.Hour)
	n, err := p.PruneOnce()
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if n != 0 {
		t.Errorf("retention 0 must keep history forever: pruned %d", n)
	}
	var remaining int
	if err := db.QueryRow(`SELECT COUNT(*) FROM request_audit_logs`).Scan(&remaining); err != nil {
		t.Fatalf("count: %v", err)
	}
	if remaining != 1 {
		t.Errorf("rows after no-op prune: got %d want 1", remaining)
	}
}
