//go:build unix

package toolcache

import (
	"errors"
	"os"
	"syscall"
)

const cacheReadFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK

func closeCacheLockOnExec(fd int) { syscall.CloseOnExec(fd) }

func openCacheFile(path string, flags int) (*os.File, error) {
	return os.OpenFile(path, flags|cacheReadFlags, 0o600)
}

func tryCacheLock(file *os.File, shared bool) error {
	mode := syscall.LOCK_EX
	if shared {
		mode = syscall.LOCK_SH
	}
	err := syscall.Flock(int(file.Fd()), mode|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return errCacheInUse
	}
	return err
}

func releaseCacheLock(file *os.File) error {
	if file == nil {
		return nil
	}
	return errors.Join(syscall.Flock(int(file.Fd()), syscall.LOCK_UN), file.Close())
}

func cacheEntryPinned(root *os.Root, name string) (bool, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return false, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return !ok || stat.Nlink > 1, nil
}
