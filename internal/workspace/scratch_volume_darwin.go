package workspace

import (
	"context"

	"github.com/digitaldrywood/detent/internal/workspace/internal/scratchvol"
)

const (
	scratchVolumeImage = scratchvol.ImageName
	scratchVolumeMount = scratchvol.MountName
	scratchVolumeBytes = scratchvol.MaxBytes
)

func PrepareIsolatedScratchVolume(ctx context.Context, root, scratch string) (string, error) {
	return prepareIsolatedScratchVolume(ctx, root, scratch, scratchVolumeBytes)
}

func prepareIsolatedScratchVolume(ctx context.Context, root, scratch string, size uint64) (string, error) {
	scratch, err := validateWorkspacePath(root, scratch)
	if err != nil {
		return "", err
	}
	return scratchvol.Prepare(ctx, root, scratch, size)
}

func CleanupScratchVolumes(ctx context.Context, root string) error {
	return scratchvol.Cleanup(ctx, root)
}

func detachScratchVolumes(ctx context.Context, root string) error {
	return scratchvol.Detach(ctx, root)
}

func hasScratchVolume(root string) (bool, error) {
	return scratchvol.HasVolume(root)
}

func hasMountedScratchVolume(root string) (bool, error) {
	return scratchvol.HasMountedVolume(root)
}
