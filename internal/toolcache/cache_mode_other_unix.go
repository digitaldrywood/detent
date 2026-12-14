//go:build unix && !linux

package toolcache

import "golang.org/x/sys/unix"

func chmodInaccessibleCacheDirectory(parent int, name string, _ unix.Stat_t) error {
	return unix.Fchmodat(parent, name, 0o700, unix.AT_SYMLINK_NOFOLLOW)
}
