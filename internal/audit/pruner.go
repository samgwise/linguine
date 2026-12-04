package audit

import (
	"database/sql"
	"fmt"
	"log"
	"time"
)

// Pruner periodically deletes audit history older than the retention
// window. It runs on its own ticker goroutine: pruning is a background
// housekeeping concern, never on a request path. Both audit tables share
// the one retention window — request history and admin auth events are
// equally "history" once past it.
type Pruner struct {
	db        *sql.DB
	retention time.Duration // rows older than this are deleted; <= 0 keeps forever
	interval  time.Duration // ticker period between prune passes
	stop      chan struct{}
	done      chan struct{}
}

// NewPruner builds a pruner over the control-plane database. A non-positive
// interval falls back to one hour. Call Start, then Stop on shutdown.
func NewPruner(db *sql.DB, retention, interval time.Duration) *Pruner {
	if interval <= 0 {
		interval = time.Hour
	}
	return &Pruner{
		db:        db,
		retention: retention,
		interval:  interval,
		stop:      make(chan struct{}),
		done:      make(chan struct{}),
	}
}

// Start launches the background prune loop. A non-positive retention
// disables pruning (history is kept forever); the loop exits immediately.
func (p *Pruner) Start() {
	go p.run()
}

func (p *Pruner) run() {
	defer close(p.done)
	if p.retention <= 0 {
		return
	}
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-ticker.C:
			n, err := p.PruneOnce()
			if err != nil {
				log.Printf("[audit] prune: %v", err)
				continue
			}
			if n > 0 {
				log.Printf("[audit] pruned %d rows older than %s", n, p.retention)
			}
		}
	}
}

// PruneOnce deletes request and admin audit rows older than the retention
// cutoff, returning the number of rows removed. Safe to call directly
// (tests, CLI) without the ticker running.
func (p *Pruner) PruneOnce() (int64, error) {
	if p.retention <= 0 {
		return 0, nil
	}
	cut := time.Now().UTC().Add(-p.retention).Format(sqliteTimeFormat)
	var total int64
	for _, table := range []string{"request_audit_logs", "admin_audit_logs"} {
		res, err := p.db.Exec(`DELETE FROM `+table+` WHERE created_at < ?`, cut)
		if err != nil {
			return total, fmt.Errorf("audit: prune %s: %w", table, err)
		}
		if n, err := res.RowsAffected(); err == nil {
			total += n
		}
	}
	return total, nil
}

// Stop cancels the prune loop and waits for it to exit.
func (p *Pruner) Stop() {
	close(p.stop)
	<-p.done
}
