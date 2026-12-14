//go:build !darwin && !linux

package toolcache

import "os"

const pinUnlinkBudget = 0

func (pinRemovalCursors) remove(*os.Root, string, int) (int, error) { return 0, nil }
