package hookproc

import (
	"context"
	"os"
	"time"
)

const MinimumProcessScanTimeout = 30 * time.Second

type processScanTimeoutKey struct{}

func WithProcessScanTimeout(ctx context.Context, withTimeout func(context.Context, time.Duration) (context.Context, context.CancelFunc)) context.Context {
	if withTimeout == nil {
		return ctx
	}
	return context.WithValue(ctx, processScanTimeoutKey{}, withTimeout)
}

func ProcessScanTimeoutContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout < MinimumProcessScanTimeout {
		timeout = MinimumProcessScanTimeout
	}
	if withTimeout, ok := ctx.Value(processScanTimeoutKey{}).(func(context.Context, time.Duration) (context.Context, context.CancelFunc)); ok && withTimeout != nil {
		return withTimeout(ctx, timeout)
	}
	return context.WithTimeout(ctx, timeout)
}

type Scanner func(context.Context, string) ([]int, error)

func ScanOwned(ctx context.Context, path string, scan Scanner) ([]int, error) {
	pids, err := scan(ctx, path)
	owned := make([]int, 0, len(pids))
	seen := make(map[int]struct{}, len(pids))
	for _, pid := range pids {
		if pid <= 0 || pid == os.Getpid() {
			continue
		}
		if _, ok := seen[pid]; ok {
			continue
		}
		seen[pid] = struct{}{}
		owned = append(owned, pid)
	}
	return owned, err
}
