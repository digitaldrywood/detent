//go:build unix && !darwin

package toolcache

import "golang.org/x/sys/unix"

func clearInactiveDirectoryFlags(int, int, string, unix.Stat_t) error { return nil }
