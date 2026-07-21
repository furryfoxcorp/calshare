package share

import (
	"sync"
	"time"
)

// limiter is a per-token sliding-window rate limiter: at most `max` requests
// per `window`. It holds recent request timestamps per token id in memory.
//
// Entries are pruned so the map does not grow without bound as new tokens are
// seen: the current token's entry is dropped when it empties, and a full sweep
// runs at most once per window to evict tokens that have gone idle.
type limiter struct {
	mu        sync.Mutex
	hits      map[int64][]time.Time
	max       int
	window    time.Duration
	lastSweep time.Time
}

func newLimiter(max int, window time.Duration) *limiter {
	return &limiter{hits: map[int64][]time.Time{}, max: max, window: window}
}

// allow reports whether a request for tokenID is permitted right now, and if
// not, how long until it would be.
func (l *limiter) allow(tokenID int64, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.sweep(now)

	cutoff := now.Add(-l.window)
	times := l.hits[tokenID]
	kept := times[:0]
	for _, t := range times {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= l.max {
		retry := kept[0].Add(l.window).Sub(now)
		if retry < 0 {
			retry = 0
		}
		l.hits[tokenID] = kept
		return false, retry
	}
	kept = append(kept, now)
	l.hits[tokenID] = kept
	return true, 0
}

// sweep evicts entries whose timestamps have all aged out. It runs at most once
// per window so the amortized cost stays negligible. Caller must hold l.mu.
func (l *limiter) sweep(now time.Time) {
	if now.Sub(l.lastSweep) < l.window {
		return
	}
	l.lastSweep = now
	cutoff := now.Add(-l.window)
	for id, times := range l.hits {
		live := false
		for _, t := range times {
			if t.After(cutoff) {
				live = true
				break
			}
		}
		if !live {
			delete(l.hits, id)
		}
	}
}
