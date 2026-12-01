//go:build unix

package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/digitaldrywood/detent/internal/toolcache"
)

const managedProjectCacheSupported = true

type cacheDirectoryRole uint8

const (
	cacheAncestor cacheDirectoryRole = iota
	cachePrivate
	cacheWritable
)

func prepareProjectCacheDirectories(namespace, root string) error {
	uid := os.Geteuid()
	if err := prepareCachePath(namespace, uid, cachePrivate); err != nil {
		return err
	}
	if err := prepareCacheDirectory(root+".maintenance", uid, cachePrivate); err != nil {
		return err
	}
	return prepareCacheDirectory(root, uid, cacheWritable)
}

func prepareCachePath(path string, uid int, role cacheDirectoryRole) error {
	parent := filepath.Dir(path)
	if parent != path {
		if err := prepareCachePath(parent, uid, cacheAncestor); err != nil {
			return err
		}
	}
	return prepareCacheDirectory(path, uid, role)
}

func prepareCacheDirectory(path string, uid int, role cacheDirectoryRole) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("create project cache directory: %w", err)
		}
		info, err = os.Lstat(path)
	}
	if err != nil {
		return fmt.Errorf("inspect project cache directory: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok {
		return errors.New("project cache path must contain only directories")
	}
	mode, owner := info.Mode(), int(stat.Uid)
	if role != cacheAncestor {
		if owner != uid || role == cachePrivate && mode.Perm()&0o077 != 0 {
			return errors.New("project cache namespace must be private and owned by the runner")
		}
	} else if owner != uid && owner != 0 || mode.Perm()&0o022 != 0 && mode&os.ModeSticky == 0 {
		return errors.New("project cache ancestor can be replaced by another account")
	}
	switch role {
	case cacheAncestor:
		return toolcache.CheckCacheDirectoryACL(path, toolcache.CacheACLReadOnly)
	case cachePrivate:
		return toolcache.CheckCacheDirectoryACL(path, toolcache.CacheACLDenyOnly)
	}
	err = toolcache.CheckCacheDirectoryACL(path, toolcache.CacheACLNone)
	resetACL := errors.Is(err, toolcache.ErrUnsafeCacheACL)
	if err != nil && !resetACL {
		return err
	}
	if resetACL || mode.Perm() != 0o700 {
		return toolcache.RestoreCacheDirectoryAccess(path, info, resetACL)
	}
	return nil
}
