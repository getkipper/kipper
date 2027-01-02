package twofa

import (
	"sync"
	"time"
)

const (
	// The short window limits bursts of guesses. Attempts become available
	// as failures age out.
	rateLimitWindow = 5 * time.Minute
	rateLimitMax    = 5

	// The daily limit also catches guesses spread across short windows.
	dailyLimitWindow = 24 * time.Hour
	dailyLimitMax    = 20
)

// rateLimiter tracks failures in memory per identity. Device codes share a
// limit across operations. Bootstrap and recovery codes each have separate
// limits. Process-local limits assume a single console-api replica.
type rateLimiter struct {
	mu       sync.Mutex
	failures map[string][]time.Time
	daily    map[string][]time.Time
}

func newRateLimiter() *rateLimiter {
	return &rateLimiter{failures: make(map[string][]time.Time), daily: make(map[string][]time.Time)}
}

// wait returns the longer remaining lockout, or zero if another attempt is
// allowed.
func (r *rateLimiter) wait(key string) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	var wait time.Duration
	if window := recent(r.failures, key, rateLimitWindow); len(window) >= rateLimitMax {
		wait = time.Until(window[len(window)-rateLimitMax].Add(rateLimitWindow))
	}
	if daily := recent(r.daily, key, dailyLimitWindow); len(daily) >= dailyLimitMax {
		wait = max(wait, time.Until(daily[len(daily)-dailyLimitMax].Add(dailyLimitWindow)))
	}
	return wait
}

// recordFailure records a failed attempt and reports whether either limit was
// reached so the caller can emit a security event.
func (r *rateLimiter) recordFailure(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.failures[key] = append(recent(r.failures, key, rateLimitWindow), now)
	r.daily[key] = append(recent(r.daily, key, dailyLimitWindow), now)
	return len(r.failures[key]) == rateLimitMax || len(r.daily[key]) == dailyLimitMax
}

// reset clears short-term failures after success. Keeping the daily count
// prevents each successful sign-in from giving an attacker more guesses.
func (r *rateLimiter) reset(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.failures, key)
}

// forgive clears both failure windows when a new device passes verification.
func (r *rateLimiter) forgive(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.failures, key)
	delete(r.daily, key)
}

// recent prunes and returns the failures still inside the window. Callers
// hold the lock.
func recent(failures map[string][]time.Time, key string, window time.Duration) []time.Time {
	cutoff := time.Now().Add(-window)
	var kept []time.Time
	for _, t := range failures[key] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		delete(failures, key)
	} else {
		failures[key] = kept
	}
	return kept
}
