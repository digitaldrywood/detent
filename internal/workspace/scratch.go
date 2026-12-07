package workspace

import (
	"context"

	"github.com/digitaldrywood/detent/internal/workspace/scratch"
)

type RetiredScratchReclaimer struct {
	reclaimer scratch.RetiredReclaimer
}

func (r *RetiredScratchReclaimer) Reclaim(ctx context.Context, root string) error {
	return r.reclaimer.Reclaim(ctx, root, func(ctx context.Context, path string) ([]int, error) {
		return scanOwnedWorkspaceProcessIDs(ctx, path, workspaceProcessIDs)
	})
}

func (r *RetiredScratchReclaimer) Close() error {
	return r.reclaimer.Close()
}

func PrepareIsolatedScratchVolume(ctx context.Context, root, scratchPath string) (string, error) {
	return scratch.PrepareIsolatedVolume(ctx, root, scratchPath, validateWorkspacePath, canonicalExistingPath)
}

func CleanupScratchVolumes(ctx context.Context, root string) error {
	return scratch.CleanupVolumes(ctx, root, canonicalExistingPath)
}

func PrepareExecutionScratchRoot() (string, error) {
	return scratch.PrepareExecutionRoot(canonicalExistingPath)
}

func ExistingExecutionScratchRoot() (string, error) {
	return scratch.ExistingExecutionRoot(canonicalExistingPath)
}
