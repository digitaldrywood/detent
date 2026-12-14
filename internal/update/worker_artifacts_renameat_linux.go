//go:build linux

package update

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

var renameatNoReplaceSyscall = func(parentFD int, oldName, newName string) error {
	return unix.Renameat2(parentFD, oldName, parentFD, newName, unix.RENAME_NOREPLACE)
}

func renameatNoReplace(parentFD int, oldName, newName string) error {
	err := renameatNoReplaceSyscall(parentFD, oldName, newName)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP) {
		return fmt.Errorf("%w: %w", errAtomicRenameUnsupported, err)
	}
	return err
}
