//go:build windows

package service

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func MoveFileNoReplaceInRoot(dirRoot *os.Root, from, to string) error {
	if !validRootEntryName(from) || !validRootEntryName(to) {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: os.ErrInvalid}
	}
	fromPtr, err := windows.UTF16PtrFromString(filepath.Join(dirRoot.Name(), from))
	if err != nil {
		return err
	}
	toPtr, err := windows.UTF16PtrFromString(filepath.Join(dirRoot.Name(), to))
	if err != nil {
		return err
	}
	if err := windows.MoveFileEx(fromPtr, toPtr, 0); err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}
