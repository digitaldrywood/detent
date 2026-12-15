//go:build darwin

package update

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

var renameatNoReplaceSyscall = func(parentFD int, oldName, newName string) error {
	return unix.RenameatxNp(parentFD, oldName, parentFD, newName, unix.RENAME_EXCL)
}

func renameatNoReplace(parentFD int, oldName, newName string) error {
	err := renameatNoReplaceSyscall(parentFD, oldName, newName)
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.ENOSYS) {
		return fmt.Errorf("%w: %w", errAtomicRenameUnsupported, err)
	}
	return err
}
