//go:build unix

package toolcache

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

func restoreInactiveCacheAccess(path string, info os.FileInfo) error {
	resetACL, err := inactiveCacheACLNeedsReset(path)
	if err != nil || !cacheDirectoryNeedsAccessRepair(info, resetACL) {
		return err
	}
	return RestoreCacheDirectoryAccess(path, info, resetACL)
}

func restoreInactiveNestedAccess(cache *os.Root, name string, info os.FileInfo) (err error) {
	parent, err := cache.Open(filepath.Dir(name))
	if err != nil {
		return fmt.Errorf("open cache directory parent: %w", err)
	}
	defer func() { err = errors.Join(err, parent.Close()) }()
	fd, child := int(parent.Fd()), filepath.Base(name)
	aclErr := checkCacheDirectoryACLAt(fd, child, CacheACLNone)
	resetACL := errors.Is(aclErr, ErrUnsafeCacheACL)
	if aclErr != nil && !resetACL {
		return aclErr
	}
	if !cacheDirectoryNeedsAccessRepair(info, resetACL) {
		return nil
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return fmt.Errorf("verify cache directory parent: %w", err)
	}
	if int(stat.Uid) != os.Geteuid() {
		return errors.New("cache directory parent must be owned by the runner")
	}
	return restoreCacheDirectoryAccessAt(fd, child, info, resetACL)
}

func cacheDirectoryNeedsAccessRepair(info os.FileInfo, resetACL bool) bool {
	return resetACL || info.Mode().Perm()&0o700 != 0o700 || inactiveEntryHasBlockingFlags(info)
}

func RestoreCacheDirectoryAccess(path string, info os.FileInfo, resetACL bool) (err error) {
	uid := os.Geteuid()
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	parent, err := unix.Open(filepath.Dir(path), flags, 0)
	if err != nil {
		return fmt.Errorf("open project cache namespace: %w", err)
	}
	defer func() { err = errors.Join(err, unix.Close(parent)) }()
	var namespace unix.Stat_t
	if err := unix.Fstat(parent, &namespace); err != nil {
		return fmt.Errorf("verify project cache namespace: %w", err)
	}
	if int(namespace.Uid) != uid || namespace.Mode&0o077 != 0 {
		return errors.New("project cache namespace must be private and owned by the runner")
	}
	return restoreCacheDirectoryAccessAt(parent, filepath.Base(path), info, resetACL)
}

func restoreCacheDirectoryAccessAt(parent int, name string, info os.FileInfo, resetACL bool) (err error) {
	expected, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || int(expected.Uid) != os.Geteuid() {
		return errors.New("project cache directory must be owned by the runner")
	}
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd := -1
	repairFlag := inactiveEntryHasBlockingFlags(info)
	if !resetACL || repairFlag {
		fd, err = unix.Openat(parent, name, flags, 0)
		if err != nil && !errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("open writable project cache: %w", err)
		}
	}
	var actual unix.Stat_t
	if fd >= 0 {
		defer func() { err = errors.Join(err, unix.Close(fd)) }()
		err = unix.Fstat(fd, &actual)
	} else {
		err = unix.Fstatat(parent, name, &actual, unix.AT_SYMLINK_NOFOLLOW)
	}
	if err != nil {
		return fmt.Errorf("verify writable project cache: %w", err)
	}
	if actual.Mode&unix.S_IFMT != unix.S_IFDIR || actual.Uid != expected.Uid || actual.Dev != expected.Dev || actual.Ino != expected.Ino {
		return errors.New("writable project cache directory changed during preparation")
	}
	if repairFlag {
		if err := clearInactiveDirectoryFlags(fd, parent, name, actual); err != nil {
			return fmt.Errorf("clear cache directory flags: %w", err)
		}
		if !resetACL && info.Mode().Perm()&0o700 == 0o700 {
			return nil
		}
	}
	if resetACL {
		return resetCacheDirectoryACL(parent, name)
	}
	if fd >= 0 {
		err = unix.Fchmod(fd, 0o700)
	} else {
		err = chmodInaccessibleCacheDirectory(parent, name, actual)
	}
	if err != nil {
		return fmt.Errorf("restore writable project cache mode: %w", err)
	}
	return nil
}
