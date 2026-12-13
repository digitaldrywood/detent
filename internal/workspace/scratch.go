package workspace

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace/scratch"
)

const (
	orphanScratchScanBudget       = scratch.OrphanScanBudget
	retiredExecutionScratchSuffix = scratch.RetiredExecutionSuffix
)

type RetiredScratchReclaimer struct {
	Now          func() time.Time
	OrphanMaxAge time.Duration
	reclaimer    scratch.RetiredReclaimer
}

func (r *RetiredScratchReclaimer) Reclaim(ctx context.Context, root string) error {
	r.reclaimer.Now = r.Now
	r.reclaimer.OrphanMaxAge = r.OrphanMaxAge
	return r.reclaimer.Reclaim(ctx, root, func(ctx context.Context, path string) ([]int, error) {
		return scanOwnedWorkspaceProcessIDs(ctx, path, workspaceProcessIDs)
	}, cleanupRetentionScratchVolumes)
}

func (r *RetiredScratchReclaimer) Close() error {
	return r.reclaimer.Close()
}

func PrepareExecutionScratchRoot() (string, error) {
	return scratch.PrepareExecutionRoot(canonicalExistingPath)
}

func ExistingExecutionScratchRoot() (string, error) {
	return scratch.ExistingExecutionRoot(canonicalExistingPath)
}
