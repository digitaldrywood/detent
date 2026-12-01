package toolcache

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const inactiveBlockingFlags = unix.UF_IMMUTABLE | unix.UF_APPEND

func inactiveEntryHasBlockingFlags(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Flags&inactiveBlockingFlags != 0
}

func clearInactiveDirectoryFlags(fd, parent int, name string, stat unix.Stat_t) error {
	if stat.Flags&inactiveBlockingFlags == 0 {
		return nil
	}
	flags := stat.Flags &^ inactiveBlockingFlags
	if fd >= 0 {
		return unix.Fchflags(fd, int(flags))
	}
	if err := setInactiveFlagsAt(parent, name, flags); err != nil {
		return err
	}
	var current unix.Stat_t
	if err := unix.Fstatat(parent, name, &current, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if current.Mode != stat.Mode || current.Uid != stat.Uid || current.Dev != stat.Dev || current.Ino != stat.Ino || current.Flags != flags {
		return errors.New("cache directory changed during flag repair")
	}
	return nil
}

func (s *inactiveLinkScan) repairEntry(cache *os.Root, name string, info os.FileInfo) (bool, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || stat.Nlink == 0 {
		return false, nil
	}
	if !info.Mode().IsRegular() {
		if stat.Nlink != 1 || stat.Flags&inactiveBlockingFlags == 0 {
			return false, nil
		}
		return clearInactiveEntryFlagsAt(cache, name, stat)
	}
	if stat.Nlink == 1 {
		return repairInactiveFile(cache, name, stat)
	}
	return s.observe(cache, name, stat)
}

func repairInactiveFile(cache *os.Root, name string, stat *syscall.Stat_t) (bool, error) {
	repairedFlags := stat.Flags&inactiveBlockingFlags != 0
	if repairedFlags {
		cleared, err := clearInactiveOutputFlags(cache, name, stat)
		if err != nil || !cleared {
			return false, err
		}
	}
	reset, err := resetInactiveFileACL(cache, name, stat)
	if repairedFlags && errors.Is(err, os.ErrPermission) {
		return true, nil
	}
	return reset, err
}

func clearInactiveOutputFlags(cache *os.Root, name string, expected *syscall.Stat_t) (_ bool, err error) {
	file, err := cache.OpenFile(name, os.O_RDONLY|cacheReadFlags, 0)
	if errors.Is(err, os.ErrPermission) {
		return clearInactiveEntryFlagsAt(cache, name, expected)
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open flagged cache output: %w", err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	var current unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &current); err != nil {
		return false, fmt.Errorf("verify flagged cache output: %w", err)
	}
	if !sameInactiveOutput(current, expected) || current.Ctim != unix.Timespec(expected.Ctimespec) {
		return false, nil
	}
	if err := unix.Fchflags(int(file.Fd()), int(current.Flags&^inactiveBlockingFlags)); err != nil {
		return false, fmt.Errorf("clear cache output flags: %w", err)
	}
	return true, nil
}

func sameInactiveOutput(current unix.Stat_t, expected *syscall.Stat_t) bool {
	return current.Mode&unix.S_IFMT == expected.Mode&unix.S_IFMT && current.Dev == expected.Dev && current.Ino == expected.Ino &&
		current.Uid == expected.Uid && current.Nlink == expected.Nlink
}

func clearInactiveEntryFlagsAt(cache *os.Root, name string, expected *syscall.Stat_t) (_ bool, err error) {
	dir, err := cache.Open(filepath.Dir(name))
	if err != nil {
		return false, fmt.Errorf("open cache for flag repair: %w", err)
	}
	defer func() { err = errors.Join(err, dir.Close()) }()
	name = filepath.Base(name)
	fd := int(dir.Fd())
	var current unix.Stat_t
	const noFollowAny = 0x0800
	const statFlags = unix.AT_SYMLINK_NOFOLLOW | noFollowAny
	if err := unix.Fstatat(fd, name, &current, statFlags); err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
			return false, nil
		}
		return false, fmt.Errorf("verify unreadable cache output: %w", err)
	}
	if !sameInactiveOutput(current, expected) || current.Ctim != unix.Timespec(expected.Ctimespec) ||
		current.Btim != unix.Timespec(expected.Birthtimespec) {
		return false, nil
	}
	flags := current.Flags &^ inactiveBlockingFlags
	if err := setInactiveFlagsAt(fd, name, flags); err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
			return false, nil
		}
		return false, fmt.Errorf("clear unreadable cache output flags: %w", err)
	}
	if err := unix.Fstatat(fd, name, &current, statFlags); err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
			return false, nil
		}
		return false, fmt.Errorf("recheck unreadable cache output: %w", err)
	}
	return sameInactiveOutput(current, expected) && current.Btim == unix.Timespec(expected.Birthtimespec) && current.Flags == flags, nil
}

func setInactiveFlagsAt(parent int, name string, flags uint32) error {
	attrs := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_FLAGS}
	return setCacheAttributesAt(parent, name, &attrs, unsafe.Pointer(&flags), unsafe.Sizeof(flags))
}
