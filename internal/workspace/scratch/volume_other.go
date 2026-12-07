//go:build !darwin

package scratch

import "context"

func PrepareIsolatedVolume(_ context.Context, _, scratch string, _ func(root, path string) (string, error), _ func(string) (string, error)) (string, error) {
	return scratch, nil
}

func CleanupVolumes(context.Context, string, func(string) (string, error)) error { return nil }

func DetachVolumes(context.Context, string, func(string) (string, error)) error { return nil }
