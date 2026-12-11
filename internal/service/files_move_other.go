//go:build !darwin && !linux && !windows

package service

import (
	"errors"
	"os"
)

func MoveFileNoReplaceInRoot(dirRoot *os.Root, from, to string) error {
	if !validRootEntryName(from) || !validRootEntryName(to) {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: os.ErrInvalid}
	}
	if err := dirRoot.Link(from, to); err != nil {
		return err
	}
	if err := dirRoot.Remove(from); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
