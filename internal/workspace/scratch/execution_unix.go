//go:build unix

package scratch

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/digitaldrywood/detent/internal/toolcache"
)

func PrepareExecutionRoot(canonicalize func(string) (string, error)) (string, error) {
	return executionScratchRoot(true, canonicalize)
}

func ExistingExecutionRoot(canonicalize func(string) (string, error)) (string, error) {
	return executionScratchRoot(false, canonicalize)
}

func executionScratchRoot(create bool, canonicalize func(string) (string, error)) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve runner home: %w", err)
	}
	home, err = canonicalize(home)
	if err != nil {
		return "", fmt.Errorf("resolve runner home path: %w", err)
	}
	parent := filepath.Join(home, ".detent-worker-scratch")
	root := filepath.Join(parent, "execution")
	if !create {
		if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
			return "", nil
		} else if err != nil {
			return "", fmt.Errorf("inspect runner execution scratch: %w", err)
		}
	}
	if err := verifyExecutionScratchDirectory(home, false); err != nil {
		return "", err
	}
	for dir := filepath.Dir(home); ; dir = filepath.Dir(dir) {
		if err := verifyExecutionScratchAncestor(dir); err != nil {
			return "", err
		}
		if filepath.Dir(dir) == dir {
			break
		}
	}
	for _, dir := range []string{parent, root} {
		if create {
			if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
				return "", fmt.Errorf("create runner execution scratch: %w", err)
			}
		}
		if err := verifyExecutionScratchDirectory(dir, true); err != nil {
			return "", err
		}
	}
	return root, nil
}

func verifyExecutionScratchAncestor(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect runner execution scratch ancestor: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || stat.Uid != 0 && int(stat.Uid) != os.Geteuid() ||
		info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0 {
		return errors.New("execution scratch ancestor can be replaced by another account")
	}
	return toolcache.CheckCacheDirectoryACL(path, toolcache.CacheACLReadOnly)
}

func verifyExecutionScratchDirectory(path string, private bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect runner execution scratch directory: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || int(stat.Uid) != os.Geteuid() || info.Mode().Perm()&0o022 != 0 ||
		private && info.Mode().Perm()&0o077 != 0 {
		return errors.New("execution scratch requires a runner-owned private directory")
	}
	policy := toolcache.CacheACLReadOnly
	if private {
		policy = toolcache.CacheACLDenyOnly
	}
	return toolcache.CheckCacheDirectoryACL(path, policy)
}
