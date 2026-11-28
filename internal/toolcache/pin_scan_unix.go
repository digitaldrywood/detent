//go:build darwin || linux

package toolcache

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

const pinScanBytes = 32 << 10
const pinUnlinkBudget = 2048

func scanBuildPinBatch(root *os.Root, visit func([]string) error) (resultErr error) {
	state, err := ensurePinDir(root, ".scan-state", false)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, state.Close()) }()
	lock, err := state.OpenFile("lock", os.O_RDONLY|os.O_CREATE|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, lock.Close()) }()
	info, err := lock.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errors.Join(errors.New("invalid pin scan cursor"), err)
	}
	if err := tryCacheLock(lock, false); errors.Is(err, errCacheInUse) {
		return nil
	} else if err != nil {
		return err
	}
	offset, err := readPinScanOffset(state)
	if err != nil {
		return err
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, dir.Close()) }()
	buffer := make([]byte, pinScanBytes)
	names, next, err := scanPinDir(dir, buffer, offset)
	if offset != 0 && err != nil {
		names, next, err = scanPinDir(dir, buffer, 0)
	}
	if err != nil {
		return err
	}
	if err := writePinScanOffset(state, next); err != nil {
		return err
	}
	return visit(names)
}

func readPinScanOffset(root *os.Root) (int64, error) {
	file, err := root.OpenFile("offset", os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return 0, errors.Join(errors.New("invalid pin scan offset"), err, file.Close())
	}
	var record [8]byte
	_, readErr := io.ReadFull(file, record[:])
	if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
		return 0, file.Close()
	}
	return max(0, int64(binary.LittleEndian.Uint64(record[:]))), errors.Join(readErr, file.Close())
}

func removeReleasedBuildPins(root *os.Root, name string, budget int) (used int, resultErr error) {
	pins, err := root.OpenFile(name, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
		return 1, nil
	}
	if err != nil {
		return 1, err
	}
	defer func() { resultErr = errors.Join(resultErr, pins.Close()) }()
	entries, err := pins.ReadDir(budget)
	if err != nil && !errors.Is(err, io.EOF) {
		return 1, err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if err := unix.Unlinkat(int(pins.Fd()), entry.Name(), 0); err != nil && !errors.Is(err, os.ErrNotExist) {
			resultErr = errors.Join(resultErr, err)
		}
	}
	used = max(1, len(entries))
	if len(entries) < budget {
		if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, unix.ENOTEMPTY) {
			resultErr = errors.Join(resultErr, err)
		}
	}
	return used, resultErr
}

func writePinScanOffset(root *os.Root, offset int64) (err error) {
	name := "offset-" + rand.Text()
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if removeErr := root.Remove(name); !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}()
	var record [8]byte
	binary.LittleEndian.PutUint64(record[:], uint64(offset))
	_, writeErr := file.Write(record[:])
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return root.Rename(name, "offset")
}

func scanPinDir(dir *os.File, buffer []byte, offset int64) ([]string, int64, error) {
	raw, err := dir.SyscallConn()
	if err != nil {
		return nil, 0, err
	}
	var names []string
	var next int64
	var scanErr error
	err = raw.Control(func(fd uintptr) {
		_, scanErr = unix.Seek(int(fd), offset, io.SeekStart)
		if scanErr != nil {
			return
		}
		canWrap := offset != 0
		for remaining := buffer; len(remaining) >= 512; {
			n, err := readPinDirents(int(fd), remaining)
			if err != nil {
				scanErr = err
				return
			}
			if n == 0 {
				if !canWrap {
					return
				}
				canWrap = false
				if _, scanErr = unix.Seek(int(fd), 0, io.SeekStart); scanErr != nil {
					return
				}
				continue
			}
			_, _, names = unix.ParseDirent(remaining[:n], -1, names)
			remaining = remaining[n:]
		}
		next, scanErr = unix.Seek(int(fd), 0, io.SeekCurrent)
	})
	return names, next, errors.Join(err, scanErr)
}
