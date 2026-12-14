//go:build !darwin

package toolcache

import "os"

type inactiveLinkScan struct{}

func inactiveEntryHasBlockingFlags(os.FileInfo) bool { return false }

func (*inactiveLinkScan) nextPass() bool { return false }

func (*inactiveLinkScan) repairEntry(*os.Root, string, os.FileInfo) (bool, error) {
	return false, nil
}

func (*inactiveLinkScan) hasTargets() bool { return false }

func (*inactiveLinkScan) observeCompanion(*os.Root, string) error { return nil }
