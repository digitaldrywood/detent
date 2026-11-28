//go:build !darwin && !linux

package toolcache

import "os"

const pinUnlinkBudget = 0

func scanBuildPinBatch(*os.Root, func([]string) error) error { return nil }

func removeReleasedBuildPins(*os.Root, string, int) (int, error) { return 0, nil }
