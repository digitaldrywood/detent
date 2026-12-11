//go:build linux

package service

import (
	"errors"
	"math"
	"os"

	"golang.org/x/sys/unix"
)

func MoveFileNoReplaceInRoot(dirRoot *os.Root, from, to string) (retErr error) {
	if !validRootEntryName(from) || !validRootEntryName(to) {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: os.ErrInvalid}
	}
	dirFile, err := dirRoot.Open(".")
	if err != nil {
		return err
	}
	defer func() {
		retErr = errors.Join(retErr, dirFile.Close())
	}()
	rawConn, err := dirFile.SyscallConn()
	if err != nil {
		return err
	}
	var renameErr error
	if err := rawConn.Control(func(fd uintptr) {
		if fd > math.MaxInt {
			renameErr = os.ErrInvalid
			return
		}
		renameErr = unix.Renameat2(int(fd), from, int(fd), to, unix.RENAME_NOREPLACE)
	}); err != nil {
		return err
	}
	if renameErr != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: renameErr}
	}
	return nil
}
