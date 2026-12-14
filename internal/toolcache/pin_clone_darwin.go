package toolcache

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

const independentCachePins = true

func cloneCachePin(source *os.File, pins *os.Root, name string, size int64, output []byte) (_ bool, err error) {
	dir, err := pins.Open(".")
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, dir.Close()) }()
	if err := unix.Fclonefileat(int(source.Fd()), int(dir.Fd()), name, unix.CLONE_NOFOLLOW|unix.CLONE_NOOWNERCOPY); err != nil {
		return false, nil
	}
	info, err := pins.Lstat(name)
	if err != nil {
		return false, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || stat.Nlink != 1 || int(stat.Uid) != os.Geteuid() {
		return false, errors.New("cache clone is not an independent file")
	}
	if stat.Flags&inactiveBlockingFlags != 0 {
		cleared, err := clearInactiveOutputFlags(pins, name, stat)
		if err != nil || !cleared {
			return false, errors.Join(errors.New("restore cache clone access"), err)
		}
	}
	file, opened, err := openRegularCacheEntry(pins, name)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	if !os.SameFile(info, opened) || opened.Size() != size || !outputMatches(file, size, output) {
		return false, errors.New("cache clone content mismatch")
	}
	return true, nil
}
