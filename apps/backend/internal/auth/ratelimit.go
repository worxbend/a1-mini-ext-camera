package auth

import (
	"container/list"
	"math"
	"sync"
	"time"
)

const maxRateLimiterBuckets = 4096

// RateLimiter implements a bounded O(1) LRU per-key token bucket for login brute-force protection.
type RateLimiter struct {
	mu         sync.Mutex
	buckets    map[string]*list.Element
	lru        *list.List
	maxBuckets int
	capacity   float64
	refillPS   float64
}

type bucket struct {
	key    string
	tokens float64
	last   time.Time
}

// NewRateLimiter creates a limiter allowing burst attempts refilling at ratePerMin per minute.
func NewRateLimiter(burst int, ratePerMin float64) *RateLimiter {
	if burst < 1 {
		burst = 1
	}
	if ratePerMin < 0 {
		ratePerMin = 0
	}
	return &RateLimiter{
		buckets:    make(map[string]*list.Element),
		lru:        list.New(),
		maxBuckets: maxRateLimiterBuckets,
		capacity:   float64(burst),
		refillPS:   ratePerMin / 60.0,
	}
}

// Allow consumes one token for key and returns true if permitted.
func (r *RateLimiter) Allow(key string) bool {
	ok, _ := r.allowWithRetryAt(key, time.Now())
	return ok
}

// AllowWithRetry consumes one token for key and returns whether the request is permitted
// along with the suggested retry-after duration when denied.
func (r *RateLimiter) AllowWithRetry(key string) (bool, time.Duration) {
	return r.allowWithRetryAt(key, time.Now())
}

func (r *RateLimiter) allowAt(key string, now time.Time) bool {
	ok, _ := r.allowWithRetryAt(key, now)
	return ok
}

func (r *RateLimiter) allowWithRetryAt(key string, now time.Time) (bool, time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if elem, ok := r.buckets[key]; ok {
		r.lru.MoveToFront(elem)
		b := elem.Value.(*bucket)
		elapsed := now.Sub(b.last).Seconds()
		if elapsed > 0 {
			b.tokens = min(r.capacity, b.tokens+elapsed*r.refillPS)
			b.last = now
		}
		if b.tokens < 1 {
			if r.refillPS <= 0 {
				return false, time.Hour
			}
			secs := (1.0 - b.tokens) / r.refillPS
			retry := time.Duration(math.Ceil(secs * float64(time.Second)))
			if retry < time.Millisecond {
				retry = time.Millisecond
			}
			return false, retry
		}
		b.tokens--
		return true, 0
	}

	// Evict least-recently-used buckets in O(1) when at hard capacity.
	for len(r.buckets) >= r.maxBuckets {
		back := r.lru.Back()
		if back == nil {
			break
		}
		evicted := r.lru.Remove(back).(*bucket)
		delete(r.buckets, evicted.key)
	}

	b := &bucket{
		key:    key,
		tokens: r.capacity - 1,
		last:   now,
	}
	r.buckets[key] = r.lru.PushFront(b)
	return true, 0
}
