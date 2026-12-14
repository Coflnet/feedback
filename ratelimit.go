package main

import (
	"sync"
	"time"
)

// windowLimiter allows max requests per key in fixed windows. It is in
// memory per replica, which is enough to protect the database; fiber's
// limiter middleware would pull in another dependency (tinylib/msgp).
type windowLimiter struct {
	mu          sync.Mutex
	max         int
	window      time.Duration
	windowStart time.Time
	counts      map[string]int
}

func newWindowLimiter(max int, window time.Duration) *windowLimiter {
	return &windowLimiter{max: max, window: window, counts: map[string]int{}}
}

// exhausted reports whether key used up the current window, without
// counting a request.
func (l *windowLimiter) exhausted(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.windowStart) >= l.window {
		return false
	}
	return l.counts[key] >= l.max
}

// allow counts a request for key and reports whether it is within the limit.
// All counts reset together when the window ends, so memory stays bounded by
// the keys of one window.
func (l *windowLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.windowStart) >= l.window {
		l.windowStart = now
		l.counts = map[string]int{}
	}
	if l.counts[key] >= l.max {
		return false
	}
	l.counts[key]++
	return true
}

// recentTokens remembers token hashes that resolved recently, so they are
// served while unknown tokens exhaust the miss budget. Only real tokens are
// added, which bounds its size by the active confirmation pages.
type recentTokens struct {
	mu     sync.Mutex
	ttl    time.Duration
	hashes map[string]time.Time
}

func newRecentTokens(ttl time.Duration) *recentTokens {
	return &recentTokens{ttl: ttl, hashes: map[string]time.Time{}}
}

func (r *recentTokens) remember(hash string, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hashes[hash] = now.Add(r.ttl)
	for known, expiresAt := range r.hashes {
		if !expiresAt.After(now) {
			delete(r.hashes, known)
		}
	}
}

func (r *recentTokens) known(hash string, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	expiresAt, ok := r.hashes[hash]
	return ok && expiresAt.After(now)
}
