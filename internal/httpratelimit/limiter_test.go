package httpratelimit

import (
	"fmt"
	"testing"
	"time"
)

func TestLimiterExpiresAccountsWithBoundedWork(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000, 0)
	limiter := New(2, 5)
	for i := range 100 {
		limiter.Allow(fmt.Sprintf("account-%d", i), now)
	}
	later := now.Add(11 * time.Minute)
	limiter.Allow("example-account", later)
	remaining := len(limiter.entries)
	if remaining >= 101 || remaining <= 1 {
		t.Fatalf("one request left %d buckets, want partial cleanup", remaining)
	}
	for range 10 {
		limiter.Allow("example-account", later)
	}
	if got := len(limiter.entries); got != 1 {
		t.Fatalf("successive requests left %d buckets, want one active account", got)
	}
}
