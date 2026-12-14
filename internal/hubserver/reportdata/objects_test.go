package reportdata

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestReadObjectsBoundsConcurrencyToEight(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const (
			capLimit = 8
			count    = 24
		)
		records := make([]int, count)
		for i := range records {
			records[i] = i
		}
		release := make(chan struct{})
		done := make(chan struct{})
		var active atomic.Int32
		var values []int
		var errs []error
		go func() {
			defer close(done)
			values, errs = ReadObjects(records, func(n int) (int, error) {
				active.Add(1)
				<-release
				active.Add(-1)
				return n * 2, nil
			})
		}()
		synctest.Wait()
		if got := active.Load(); got != capLimit {
			close(release)
			<-done
			t.Fatalf("active workers while blocked = %d, want %d", got, capLimit)
		}
		close(release)
		<-done
		for i := range records {
			if errs[i] != nil {
				t.Fatalf("record %d error = %v", i, errs[i])
			}
			if values[i] != i*2 {
				t.Fatalf("record %d value = %d, want %d", i, values[i], i*2)
			}
		}
	})
}
