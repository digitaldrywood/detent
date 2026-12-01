//go:build !darwin

package workspace

import "context"

func PrepareIsolatedScratchVolume(_ context.Context, _, scratch string) (string, error) {
	return scratch, nil
}

func detachScratchVolumes(context.Context, string) error { return nil }
