package main

import (
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v2"
)

// clientKey identifies the caller of a public endpoint. The pod is only
// reachable through a gateway fed by Cloudflare, which overwrites
// CF-Connecting-IP. The header is copied because fiber reuses its buffer.
func clientKey(c *fiber.Ctx) string {
	if address := c.Get("CF-Connecting-IP"); address != "" {
		return networkKey(strings.Clone(address))
	}
	return networkKey(c.IP())
}

// networkKey maps an IPv6 address to its /64, which one client can use up
// entirely.
func networkKey(address string) string {
	parsed, err := netip.ParseAddr(address)
	if err != nil || parsed.Unmap().Is4() {
		return address
	}
	return netip.PrefixFrom(parsed.WithZone(""), 64).Masked().String()
}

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
