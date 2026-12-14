//go:build unix

package workspace

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

func checkoutDirIdentity(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	return checkoutDirIdentityFromInfo(info)
}

func checkoutDirIdentityFromRoot(_ *os.Root, _ string, info fs.FileInfo) (string, error) {
	return checkoutDirIdentityFromInfo(info)
}

func checkoutDirIdentityFromInfo(info fs.FileInfo) (string, error) {
	if info == nil {
		return "", errors.New("missing file info for checkout identity")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", errors.New("unavailable stat identity")
	}
	return fmt.Sprintf("unix:%v:%v", stat.Dev, stat.Ino), nil
}

func pinCheckoutDirForGitRemove(root *os.Root, relativePath string, expectedInfo fs.FileInfo) (func() error, error) {
	dir, err := root.Open(relativePath)
	if errors.Is(err, fs.ErrPermission) {
		return func() error { return nil }, nil
	}
	if err != nil {
		return nil, err
	}
	info, err := dir.Stat()
	if err != nil {
		return nil, errors.Join(err, dir.Close())
	}
	if expectedInfo != nil && !os.SameFile(expectedInfo, info) {
		return nil, errors.Join(fmt.Errorf("%w: checkout directory was replaced", ErrWorkspacePreserved), dir.Close())
	}
	closed := false
	return func() error {
		if closed {
			return nil
		}
		closed = true
		return dir.Close()
	}, nil
}
