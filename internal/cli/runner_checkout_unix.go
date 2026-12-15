//go:build unix

package cli

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

func tightenPrivateDetentTree(dir, child string) (resultErr error) {
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Open(dir, flags, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return nil
		}
		return fmt.Errorf("inspect detent directory: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, unix.Close(fd)) }()
	if err := tightenPrivateDetentFD(fd); err != nil {
		return err
	}
	if child == "" {
		return nil
	}
	childFD, err := unix.Openat(fd, child, flags, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return nil
		}
		return fmt.Errorf("inspect detent directory: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, unix.Close(childFD)) }()
	return tightenPrivateDetentFD(childFD)
}

func tightenPrivateDetentFD(fd int) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return fmt.Errorf("inspect detent directory: %w", err)
	}
	if stat.Mode&0o7777 == 0o700 {
		return nil
	}
	if err := unix.Fchmod(fd, 0o700); err != nil {
		return fmt.Errorf("tighten detent directory permissions: %w", err)
	}
	return nil
}
