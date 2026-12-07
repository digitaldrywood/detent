package workspace

import (
	"context"

	"github.com/digitaldrywood/detent/internal/workspace/scratch"
)

const scratchVolumeImage = scratch.VolumeImage
const scratchVolumeMount = scratch.VolumeMount

func prepareIsolatedScratchVolume(ctx context.Context, root, scratchPath string, size uint64) (string, error) {
	return scratch.PrepareIsolatedVolumeSized(ctx, root, scratchPath, size, validateWorkspacePath, canonicalExistingPath)
}

func hasScratchVolume(root string) (bool, error) {
	return scratch.HasVolume(root)
}
