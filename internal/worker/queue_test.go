package worker

import "testing"

func TestTokenStatsDefaultSeedAndBlend(t *testing.T) {
	s := newTokenStats(0)
	if got := s.mean("llama"); got != defaultRemainingTokens {
		t.Errorf("no history: got %v want %v (default estimate)", got, defaultRemainingTokens)
	}
	// First observation seeds the average outright...
	s.observe("llama", 500)
	if got := s.mean("llama"); got != 500 {
		t.Errorf("first observation: got %v want 500", got)
	}
	// ...later ones blend: 500 + 0.3*(250-500) = 425.
	s.observe("llama", 250)
	if got := s.mean("llama"); got != 425 {
		t.Errorf("ewma blend: got %v want 425", got)
	}
	// Models stay independent, unlabelled requests are ignored.
	if got := s.mean("gemma"); got != defaultRemainingTokens {
		t.Errorf("independent models: got %v want %v", got, defaultRemainingTokens)
	}
	s.observe("gemma", 0)
	s.observe("", 100)
	if got := s.mean("gemma"); got != defaultRemainingTokens {
		t.Errorf("ignored observations: got %v want %v", got, defaultRemainingTokens)
	}
}

func TestTokenLedgerQueuedSum(t *testing.T) {
	l := newTokenLedger()
	if got := l.queued(); got != 0 {
		t.Errorf("empty ledger: got %d want 0", got)
	}
	l.add("a", 300)
	l.add("b", 500)
	if got := l.queued(); got != 800 {
		t.Errorf("two jobs: got %d want 800", got)
	}
	// Consumption tracks progress, flooring at zero.
	l.consume("a", 100)
	if got := l.queued(); got != 700 {
		t.Errorf("after consume: got %d want 700", got)
	}
	l.consume("a", 1000)
	if got := l.queued(); got != 500 {
		t.Errorf("floored at zero: got %d want 500", got)
	}
	// Removal (completion) drops the entry entirely.
	l.remove("a")
	l.remove("ghost")
	if got := l.queued(); got != 500 {
		t.Errorf("after removal: got %d want 500", got)
	}
	l.remove("b")
	if got := l.queued(); got != 0 {
		t.Errorf("drained: got %d want 0", got)
	}
}
