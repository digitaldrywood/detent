package reportdata

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestReadObjectsRunsSixteenWorkersConcurrently(t *testing.T) {
	t.Parallel()
	const count = 16
	records := make([]int, count)
	for i := range records {
		records[i] = i
	}
	release := make(chan struct{})
	var closeOnce sync.Once
	t.Cleanup(func() { closeOnce.Do(func() { close(release) }) })

	var active atomic.Int32
	values, errs := ReadObjects(records, func(n int) (int, error) {
		if active.Add(1) == count {
			closeOnce.Do(func() { close(release) })
		}
		<-release
		return n * 2, nil
	})
	for i := range records {
		if errs[i] != nil {
			t.Fatalf("record %d error = %v", i, errs[i])
		}
		if values[i] != i*2 {
			t.Fatalf("record %d value = %d, want %d", i, values[i], i*2)
		}
	}
}
