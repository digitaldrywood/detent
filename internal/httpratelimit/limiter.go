package httpratelimit

import (
	"math"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

type Limiter struct {
	mu          sync.Mutex
	entries     map[string]*bucket
	oldest      *bucket
	newest      *bucket
	limit       rate.Limit
	limitHeader int
	burst       int
	stopped     bool
}

type bucket struct {
	key      string
	limiter  *rate.Limiter
	lastSeen time.Time
	older    *bucket
	newer    *bucket
}

func New(requestsPerMinute int, burst int) *Limiter {
	if requestsPerMinute <= 0 {
		requestsPerMinute = 120
	}
	if burst <= 0 {
		burst = requestsPerMinute
	}
	return &Limiter{
		entries:     map[string]*bucket{},
		limit:       rate.Every(time.Minute / time.Duration(requestsPerMinute)),
		limitHeader: requestsPerMinute,
		burst:       burst,
	}
}

func (l *Limiter) Allow(key string, now time.Time) (bool, int) {
	if l == nil {
		return true, 0
	}
	key = strings.TrimSpace(key)
	if key == "" {
		key = "unknown"
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped {
		return true, l.burst
	}
	cutoff := now.Add(-10 * time.Minute)
	l.cleanupLocked(cutoff)
	entry := l.entries[key]
	if entry != nil && entry.lastSeen.Before(cutoff) {
		l.unlinkLocked(entry)
		entry = nil
	}
	if entry == nil {
		entry = &bucket{key: key, limiter: rate.NewLimiter(l.limit, l.burst)}
		l.entries[key] = entry
		l.appendLocked(entry)
	} else if entry != l.newest {
		l.unlinkLocked(entry)
		l.appendLocked(entry)
	}
	entry.lastSeen = now
	allowed := entry.limiter.AllowN(now, 1)
	remaining := int(math.Floor(entry.limiter.TokensAt(now)))
	if remaining < 0 {
		remaining = 0
	}
	return allowed, remaining
}

func (l *Limiter) Limit() int {
	if l == nil {
		return 0
	}
	return l.limitHeader
}

func (l *Limiter) Stop() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stopped = true
	l.entries = nil
	l.oldest = nil
	l.newest = nil
}

func (l *Limiter) cleanupLocked(cutoff time.Time) {
	for range 32 {
		entry := l.oldest
		if entry == nil || !entry.lastSeen.Before(cutoff) {
			return
		}
		delete(l.entries, entry.key)
		l.unlinkLocked(entry)
	}
}

func (l *Limiter) unlinkLocked(entry *bucket) {
	if entry.older == nil {
		l.oldest = entry.newer
	} else {
		entry.older.newer = entry.newer
	}
	if entry.newer == nil {
		l.newest = entry.older
	} else {
		entry.newer.older = entry.older
	}
	entry.older = nil
	entry.newer = nil
}

func (l *Limiter) appendLocked(entry *bucket) {
	entry.older = l.newest
	if l.newest == nil {
		l.oldest = entry
	} else {
		l.newest.newer = entry
	}
	l.newest = entry
}
