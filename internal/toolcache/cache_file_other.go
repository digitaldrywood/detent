//go:build !unix

package toolcache

import (
	"errors"
	"os"
)

const cacheReadFlags = 0

func closeCacheLockOnExec(int) {}

func restoreInactiveCacheAccess(string, os.FileInfo) error { return nil }

func restoreInactiveNestedAccess(cache *os.Root, name string, info os.FileInfo) error {
	if info.Mode().Perm()&0o700 == 0o700 {
		return nil
	}
	return cache.Chmod(name, info.Mode()|0o700)
}

func openCacheFile(path string, flags int) (*os.File, error) {
	info, err := os.Lstat(path)
	if err == nil && !info.Mode().IsRegular() {
		return nil, errors.New("cache file must be a regular file")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return os.OpenFile(path, flags, 0o600)
}
