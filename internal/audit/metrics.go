package audit

import (
	"context"
	"fmt"
	"time"
)

// sqliteTimeFormat matches SQLite's CURRENT_TIMESTAMP rendering, which is
// what populates created_at. Cutoffs formatted this way compare correctly
// against stored values (both are UTC strings).
const sqliteTimeFormat = "2006-01-02 15:04:05"

// Summary is the request/token/error total for one usage window.
type Summary struct {
	Requests         int64
	Errors           int64
	PromptTokens     int64
	CompletionTokens int64
}

// ModelRow aggregates one served model's usage over a window.
type ModelRow struct {
	Model            string
	Requests         int64
	Errors           int64
	PromptTokens     int64
	CompletionTokens int64
	AvgTTFTMs        float64
	AvgDurationMs    float64
	MaxDurationMs    int64
	// RealizedTPS is completion tokens per second of generation time,
	// summed across the window: the per-model throughput figure the
	// router's future cost model can learn from.
	RealizedTPS float64
}

// NodeRow aggregates one worker node's usage over a window. Node is empty
// for rows written before a node was identifiable.
type NodeRow struct {
	Node             string
	Requests         int64
	Errors           int64
	PromptTokens     int64
	CompletionTokens int64
	AvgTTFTMs        float64
	AvgDurationMs    float64
	MaxDurationMs    int64
	RealizedTPS      float64
}

// DailyRow is one UTC day's usage volume, chart-ready.
type DailyRow struct {
	Day              string
	Requests         int64
	Errors           int64
	PromptTokens     int64
	CompletionTokens int64
}

// cutoff renders the window's start as a SQLite-comparable timestamp.
func cutoff(window time.Duration) string {
	return time.Now().UTC().Add(-window).Format(sqliteTimeFormat)
}

// Summary totals requests, errors and token counts over the window.
func (r *Repo) Summary(ctx context.Context, window time.Duration) (Summary, error) {
	row := r.db.QueryRowContext(ctx, `
		SELECT COUNT(*),
		       COALESCE(SUM(CASE WHEN status_code >= 400 THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(prompt_tokens), 0),
		       COALESCE(SUM(completion_tokens), 0)
		FROM request_audit_logs
		WHERE created_at >= ?`, cutoff(window))
	var s Summary
	if err := row.Scan(&s.Requests, &s.Errors, &s.PromptTokens, &s.CompletionTokens); err != nil {
		return Summary{}, fmt.Errorf("audit: summary: %w", err)
	}
	return s, nil
}

// aggregation select list shared by ByModel and ByNode: counts, token sums,
// latency averages, and realized throughput guarded against a zero/NULL
// generation-time divisor.
const aggregateColumns = `
	COUNT(*),
	COALESCE(SUM(CASE WHEN status_code >= 400 THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(prompt_tokens), 0),
	COALESCE(SUM(completion_tokens), 0),
	COALESCE(AVG(ttft_ms), 0),
	COALESCE(AVG(total_duration_ms), 0),
	COALESCE(MAX(total_duration_ms), 0),
	CASE WHEN COALESCE(SUM(COALESCE(total_duration_ms, 0) - COALESCE(ttft_ms, 0)), 0) > 0
	     THEN SUM(completion_tokens) * 1000.0 / SUM(COALESCE(total_duration_ms, 0) - COALESCE(ttft_ms, 0))
	     ELSE 0 END`

// ByModel aggregates usage per served model over the window, busiest first.
func (r *Repo) ByModel(ctx context.Context, window time.Duration) ([]ModelRow, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT model_served, `+aggregateColumns+`
		FROM request_audit_logs
		WHERE created_at >= ?
		GROUP BY model_served
		ORDER BY COUNT(*) DESC`, cutoff(window))
	if err != nil {
		return nil, fmt.Errorf("audit: by-model: %w", err)
	}
	defer rows.Close()
	var out []ModelRow
	for rows.Next() {
		var m ModelRow
		if err := rows.Scan(&m.Model, &m.Requests, &m.Errors, &m.PromptTokens,
			&m.CompletionTokens, &m.AvgTTFTMs, &m.AvgDurationMs, &m.MaxDurationMs, &m.RealizedTPS); err != nil {
			return nil, fmt.Errorf("audit: by-model scan: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ByNode aggregates usage per worker node over the window, busiest first.
func (r *Repo) ByNode(ctx context.Context, window time.Duration) ([]NodeRow, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT COALESCE(node_id, ''), `+aggregateColumns+`
		FROM request_audit_logs
		WHERE created_at >= ?
		GROUP BY node_id
		ORDER BY COUNT(*) DESC`, cutoff(window))
	if err != nil {
		return nil, fmt.Errorf("audit: by-node: %w", err)
	}
	defer rows.Close()
	var out []NodeRow
	for rows.Next() {
		var n NodeRow
		if err := rows.Scan(&n.Node, &n.Requests, &n.Errors, &n.PromptTokens,
			&n.CompletionTokens, &n.AvgTTFTMs, &n.AvgDurationMs, &n.MaxDurationMs, &n.RealizedTPS); err != nil {
			return nil, fmt.Errorf("audit: by-node scan: %w", err)
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// ErrorRow aggregates one failure reason's occurrence count over a window.
type ErrorRow struct {
	Message  string
	Requests int64
	LastSeen string // SQLite timestamp of the most recent occurrence
}

// TopErrors aggregates the most common failure reasons over the window,
// busiest first. Rows whose error message predates capture (NULL) are
// excluded — they have nothing to group by.
func (r *Repo) TopErrors(ctx context.Context, window time.Duration, limit int) ([]ErrorRow, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT error_message, COUNT(*), MAX(created_at)
		FROM request_audit_logs
		WHERE created_at >= ? AND status_code >= 400 AND error_message IS NOT NULL
		GROUP BY error_message
		ORDER BY COUNT(*) DESC LIMIT ?`, cutoff(window), limit)
	if err != nil {
		return nil, fmt.Errorf("audit: top errors: %w", err)
	}
	defer rows.Close()
	var out []ErrorRow
	for rows.Next() {
		var e ErrorRow
		if err := rows.Scan(&e.Message, &e.Requests, &e.LastSeen); err != nil {
			return nil, fmt.Errorf("audit: top errors scan: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// DailySeries returns per-UTC-day usage volume for the last days days.
func (r *Repo) DailySeries(ctx context.Context, days int) ([]DailyRow, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT date(created_at),
		       COUNT(*),
		       COALESCE(SUM(CASE WHEN status_code >= 400 THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(prompt_tokens), 0),
		       COALESCE(SUM(completion_tokens), 0)
		FROM request_audit_logs
		WHERE created_at >= ?
		GROUP BY date(created_at)
		ORDER BY date(created_at)`, cutoff(time.Duration(days)*24*time.Hour))
	if err != nil {
		return nil, fmt.Errorf("audit: daily series: %w", err)
	}
	defer rows.Close()
	var out []DailyRow
	for rows.Next() {
		var d DailyRow
		if err := rows.Scan(&d.Day, &d.Requests, &d.Errors, &d.PromptTokens, &d.CompletionTokens); err != nil {
			return nil, fmt.Errorf("audit: daily series scan: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
