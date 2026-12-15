//go:build unix

package workspace

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"golang.org/x/sys/unix"
)

func tightenDetentWorkspaceRoot(path string) error {
	clean := filepath.Clean(path)
	var children []string
	for cur := clean; ; {
		if filepath.Base(cur) == ".detent" {
			slices.Reverse(children)
			return tightenPrivateDirectoryChain(cur, children)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil
		}
		children = append(children, filepath.Base(cur))
		cur = parent
	}
}

func tightenPrivateDirectoryChain(dir string, children []string) (resultErr error) {
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Open(dir, flags, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return nil
		}
		return fmt.Errorf("inspect workspace root: %w", err)
	}
	defer func() {
		if fd >= 0 {
			resultErr = errors.Join(resultErr, unix.Close(fd))
		}
	}()
	if err := tightenPrivateDirectoryFD(fd); err != nil {
		return err
	}
	for _, child := range children {
		nextFD, err := unix.Openat(fd, child, flags, 0)
		if err != nil {
			if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
				return nil
			}
			return fmt.Errorf("inspect workspace root: %w", err)
		}
		if err := unix.Close(fd); err != nil {
			fd = nextFD
			return fmt.Errorf("close workspace root: %w", err)
		}
		fd = nextFD
		if err := tightenPrivateDirectoryFD(fd); err != nil {
			return err
		}
	}
	return nil
}

func tightenPrivateDirectoryFD(fd int) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return fmt.Errorf("inspect workspace root: %w", err)
	}
	if stat.Mode&0o7777 == 0o700 {
		return nil
	}
	if err := unix.Fchmod(fd, 0o700); err != nil {
		return fmt.Errorf("tighten workspace root permissions: %w", err)
	}
	return nil
}
