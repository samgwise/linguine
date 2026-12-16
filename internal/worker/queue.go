package worker

import (
	"sync"
)

// defaultRemainingTokens is the per-job remaining-work estimate for a model
// with no observed usage yet. A heavy generation is the right pessimism: at
// the scheduler's default throughput assumption (35 tok/s) one in-flight
// dispatch on an unmeasured model prices at ~29 s of wait — past the 15 s
// default swap cost, so a busy node hands off to an idle cold one before
// any measurements exist. The per-model average takes over as usage is
// observed.
const defaultRemainingTokens = 1024

// tokenStats is the worker's per-model generation-size memory: an
// exponentially weighted average of the completion tokens each request
// produced, observed from the usage objects in the bytes the proxy loop
// forwards anyway. It seeds the remaining-work estimate for a new in-flight
// dispatch. Safe for concurrent use.
type tokenStats struct {
	mu            sync.Mutex
	ewma          map[string]float64 // model -> average completion tokens
	defaultTokens float64
}

// tokenStatsEwmaAlpha is how strongly one request's token count pulls the
// running average (0.3 ≈ the last ~3 requests dominate), matching the other
// EWMA-backed estimates in the scheduler.
const tokenStatsEwmaAlpha = 0.3

func newTokenStats(defaultTokens float64) *tokenStats {
	if defaultTokens <= 0 {
		defaultTokens = defaultRemainingTokens
	}
	return &tokenStats{ewma: make(map[string]float64), defaultTokens: defaultTokens}
}

// observe folds one completed request's completion-token count into the
// model's average. Requests without a model label are ignored (their engine
// is the fallback anyway); non-positive counts are ignored.
func (s *tokenStats) observe(model string, completionTokens int) {
	if model == "" || completionTokens <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d := float64(completionTokens)
	if prev, ok := s.ewma[model]; ok {
		s.ewma[model] = prev + tokenStatsEwmaAlpha*(d-prev)
	} else {
		s.ewma[model] = d
	}
}

// mean returns the model's average completion tokens: the measured average
// when one exists, otherwise the default estimate.
func (s *tokenStats) mean(model string) float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.ewma[model]; ok {
		return v
	}
	return s.defaultTokens
}

// tokenLedger tracks each in-flight dispatch's remaining-token estimate so
// the heartbeat can report the node's outstanding generation work
// (protocol.Heartbeat.QueuedTokens). handleJob registers an entry at
// dispatch (seeded from tokenStats), consumes estimates as stream chunks
// cross the proxy loop, and removes the entry on completion. Safe for
// concurrent use.
type tokenLedger struct {
	mu        sync.Mutex
	remaining map[string]int64 // reqID -> remaining-token estimate
}

func newTokenLedger() *tokenLedger {
	return &tokenLedger{remaining: make(map[string]int64)}
}

// add registers a job's initial remaining-work estimate.
func (l *tokenLedger) add(reqID string, tokens int64) {
	if tokens < 0 {
		tokens = 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.remaining[reqID] = tokens
}

// consume subtracts generated tokens from a job's remaining estimate,
// flooring at zero (a stream that runs longer than estimated reports zero,
// not a debt).
func (l *tokenLedger) consume(reqID string, tokens int64) {
	if tokens <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if cur, ok := l.remaining[reqID]; ok {
		cur -= tokens
		if cur < 0 {
			cur = 0
		}
		l.remaining[reqID] = cur
	}
}

// remove drops a job's entry (completion, error, or abort).
func (l *tokenLedger) remove(reqID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.remaining, reqID)
}

// queued sums the outstanding estimates — the heartbeat's queued_tokens.
func (l *tokenLedger) queued() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	var sum int64
	for _, v := range l.remaining {
		sum += v
	}
	if sum > int64(^uint(0)>>1) { // clamp to int's range
		return int(^uint(0) >> 1)
	}
	return int(sum)
}
