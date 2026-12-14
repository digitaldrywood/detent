//go:build !linux && !darwin

package remotecheck

import "errors"

var errDiskSpaceUnsupported = errors.New("disk space inspection unsupported on this platform")

func filesystemFreeBytes(string) (uint64, error) {
	return 0, errDiskSpaceUnsupported
}
