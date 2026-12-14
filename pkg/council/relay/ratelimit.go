package relay

import (
	"sync"
	"time"
)

// DefaultDesktopRateLimit caps unauthenticated (no task token) desktop requests per minute so a
// runaway script in the user's terminal cannot starve the council daemon of the hub's 120/min budget.
const DefaultDesktopRateLimit = 60

// rateWindow implements a deterministic sliding-window request limiter.
type rateWindow struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	now    func() time.Time
	times  []time.Time
}

func newRateWindow(limit int, window time.Duration, now func() time.Time) *rateWindow {
	if limit <= 0 {
		limit = DefaultDesktopRateLimit
	}
	if window <= 0 {
		window = time.Minute
	}
	if now == nil {
		now = time.Now
	}
	return &rateWindow{
		limit:  limit,
		window: window,
		now:    now,
		times:  make([]time.Time, 0, limit),
	}
}

// Allow records one request when under the limit and returns (true, 0). When at capacity, it
// returns (false, retryAfter) with the wait until the oldest request expires from the window.
func (r *rateWindow) Allow() (bool, time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	cutoff := now.Add(-r.window)
	keep := 0
	for keep < len(r.times) && !r.times[keep].After(cutoff) {
		keep++
	}
	if keep > 0 {
		copy(r.times, r.times[keep:])
		r.times = r.times[:len(r.times)-keep]
	}

	if len(r.times) >= r.limit {
		retry := r.times[0].Add(r.window).Sub(now)
		if retry < time.Second {
			retry = time.Second
		}
		return false, retry
	}
	r.times = append(r.times, now)
	return true, 0
}
