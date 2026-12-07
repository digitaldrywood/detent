package reportdata

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestReadObjectsBoundsConcurrencyToEight(t *testing.T) {
	t.Parallel()
	const (
		capLimit = 8
		count    = 24
	)
	records := make([]int, count)
	for i := range records {
		records[i] = i
	}
	release := make(chan struct{})
	var closeOnce sync.Once
	t.Cleanup(func() { closeOnce.Do(func() { close(release) }) })

	var active, maxActive atomic.Int32
	values, errs := ReadObjects(records, func(n int) (int, error) {
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		if cur >= capLimit {
			closeOnce.Do(func() { close(release) })
		}
		select {
		case <-release:
		case <-t.Context().Done():
		}
		active.Add(-1)
		return n * 2, nil
	})
	if got := maxActive.Load(); got <= 1 || got > capLimit {
		t.Fatalf("max concurrent workers = %d, want in (1, %d]", got, capLimit)
	}
	for i := range records {
		if errs[i] != nil {
			t.Fatalf("record %d error = %v", i, errs[i])
		}
		if values[i] != i*2 {
			t.Fatalf("record %d value = %d, want %d", i, values[i], i*2)
		}
	}
}
