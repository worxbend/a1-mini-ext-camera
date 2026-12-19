package auth

import (
	"sync"
	"time"
)

// RateLimiter implements a simple per-key sliding token bucket for login brute-force protection.
type RateLimiter struct {
	mu       sync.Mutex
	buckets  map[string]*bucket
	capacity float64
	refillPS float64
}

type bucket struct {
	tokens float64
	last   time.Time
}

// NewRateLimiter creates a limiter allowing burst attempts refilling at ratePerMin per minute.
func NewRateLimiter(burst int, ratePerMin float64) *RateLimiter {
	return &RateLimiter{
		buckets:  make(map[string]*bucket),
		capacity: float64(burst),
		refillPS: ratePerMin / 60.0,
	}
}

// Allow consumes one token for key and returns true if permitted.
func (r *RateLimiter) Allow(key string) bool {
	return r.allowAt(key, time.Now())
}

func (r *RateLimiter) allowAt(key string, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(r.buckets) > 4096 {
		cutoff := now.Add(-15 * time.Minute)
		for k, b := range r.buckets {
			if b.last.Before(cutoff) {
				delete(r.buckets, k)
			}
		}
	}

	b, ok := r.buckets[key]
	if !ok {
		r.buckets[key] = &bucket{tokens: r.capacity - 1, last: now}
		return true
	}

	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens = min(r.capacity, b.tokens+elapsed*r.refillPS)
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
