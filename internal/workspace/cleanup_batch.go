package workspace

import "context"

type cleanupBatchKey struct{}

type cleanupBatch struct {
	remaining   int
	exhausted   func() bool
	inventories map[*cleanupInventoryScanner]cleanupInventory
}

// WithCleanupBatch bounds workspace removal attempts across the existing cleanup
// and retention passes. The context belongs to one sequential sweep.
func WithCleanupBatch(ctx context.Context, size int) context.Context {
	return WithCleanupBatchBudget(ctx, size, nil)
}

func WithCleanupBatchBudget(ctx context.Context, size int, exhausted func() bool) context.Context {
	return context.WithValue(ctx, cleanupBatchKey{}, &cleanupBatch{
		remaining:   size,
		exhausted:   exhausted,
		inventories: make(map[*cleanupInventoryScanner]cleanupInventory),
	})
}

func takeCleanupSlot(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	batch, ok := ctx.Value(cleanupBatchKey{}).(*cleanupBatch)
	if !ok {
		return true
	}
	if batch.remaining <= 0 {
		return false
	}
	batch.remaining--
	return true
}

func cleanupBatchExhausted(ctx context.Context) bool {
	if ctx.Err() != nil {
		return true
	}
	batch, ok := ctx.Value(cleanupBatchKey{}).(*cleanupBatch)
	return ok && (batch.remaining <= 0 || (batch.exhausted != nil && batch.exhausted()))
}
