//go:build unix

package gotestreceipt

import (
	"errors"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

func lockWrapperRootShared(dir string) func() {
	file, err := os.Open(dir)
	if err != nil {
		return func() {}
	}
	for {
		err = unix.Flock(int(file.Fd()), unix.LOCK_SH)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		closeFile(file)
		return func() {}
	}
	return func() {
		closeFile(file)
	}
}

func tryLockWrapperRootExclusive(rootDir *os.File) bool {
	for {
		err := unix.Flock(int(rootDir.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, unix.EINTR) {
			runtime.KeepAlive(rootDir)
			return err == nil
		}
	}
}

func removeEmptyDirInRoot(_ *os.Root, rootDir *os.File, key string) error {
	for {
		err := unix.Unlinkat(int(rootDir.Fd()), key, unix.AT_REMOVEDIR)
		if !errors.Is(err, unix.EINTR) {
			runtime.KeepAlive(rootDir)
			return err
		}
	}
}
