//go:build darwin || linux

package toolcache

import (
	"errors"
	"io"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

const pinUnlinkBudget = 2048

func (c pinRemovalCursors) remove(root *os.Root, name string, budget int) (used int, resultErr error) {
	pins := c[name]
	if pins == nil {
		var err error
		pins, err = root.OpenFile(name, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
			return 1, nil
		}
		if err != nil {
			return 1, err
		}
		if !cacheDirectoryMatches(root, name, pins) {
			return 1, pins.Close()
		}
	}
	defer func() {
		if c[name] == nil {
			resultErr = errors.Join(resultErr, pins.Close())
		}
	}()
	entries, err := pins.ReadDir(budget)
	if err != nil && !errors.Is(err, io.EOF) {
		delete(c, name)
		return 1, err
	}
	for _, entry := range entries {
		flags := 0
		if entry.IsDir() {
			flags = unix.AT_REMOVEDIR
		}
		err := unix.Unlinkat(int(pins.Fd()), entry.Name(), flags)
		if runtime.GOOS == "darwin" && !entry.IsDir() && errors.Is(err, os.ErrPermission) {
			if repairErr := removeReleasedPin(root, name, pins, entry.Name()); repairErr != nil {
				err = repairErr
			} else {
				continue
			}
		}
		if entry.IsDir() && (errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, os.ErrExist)) {
			continue
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			resultErr = errors.Join(resultErr, err)
		}
	}
	used = max(1, len(entries))
	if len(entries) < budget {
		delete(c, name)
		if cacheDirectoryMatches(root, name, pins) {
			if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, unix.ENOTEMPTY) {
				resultErr = errors.Join(resultErr, err)
			}
		}
	} else if c != nil && len(c) < retainedPinCursors {
		c[name] = pins
	}
	return used, resultErr
}

func removeReleasedPin(root *os.Root, name string, opened *os.File, entry string) (err error) {
	pins, err := root.OpenRoot(name)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, pins.Close()) }()
	pinInfo, err := pins.Stat(".")
	if err != nil {
		return err
	}
	openedInfo, err := opened.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(pinInfo, openedInfo) {
		return nil
	}
	var reclaim InactiveReclaimer
	if _, err := reclaim.unlinkInactiveEntry(pins, entry); err != nil {
		return err
	}
	if _, err := pins.Lstat(entry); !errors.Is(err, os.ErrNotExist) {
		return errors.Join(os.ErrPermission, err)
	}
	return nil
}
