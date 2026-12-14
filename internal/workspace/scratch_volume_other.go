//go:build !darwin

package workspace

import (
	"context"

	"github.com/digitaldrywood/detent/internal/workspace/internal/scratchvol"
)

func PrepareIsolatedScratchVolume(_ context.Context, _, scratch string) (string, error) {
	return scratch, nil
}

func CleanupScratchVolumes(context.Context, string) error { return nil }

func detachScratchVolumes(context.Context, string) error { return nil }

func hasMountedScratchVolume(root string) (bool, error) {
	return scratchvol.HasMountedVolume(root)
}
