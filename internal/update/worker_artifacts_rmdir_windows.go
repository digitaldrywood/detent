//go:build windows

package update

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/digitaldrywood/detent/internal/instancelock"

	"golang.org/x/sys/windows"
)

const (
	windowsErrorDirectory              syscall.Errno = 267
	removeStageBindingInsideQuarantine               = false
)

func removeEmptyStageDir(path string, expected os.FileInfo, _, _ bool, lock *instancelock.Lock, hooks stageDirRemoveHooks) error {
	if expected == nil || path == "" {
		return errStageDirIdentityMismatch
	}
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	handle, err := windows.CreateFile(
		ptr,
		windows.DELETE|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(handle), path)
	closed := false
	defer func() {
		if !closed {
			discardUpdateError(f.Close())
		}
	}()
	var byHandle windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &byHandle); err != nil {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	if byHandle.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || byHandle.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return errStageDirIdentityMismatch
	}
	fdInfo, err := f.Stat()
	if err != nil {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	if !os.SameFile(expected, fdInfo) {
		return errStageDirIdentityMismatch
	}
	if hooks.afterIdentityCheck != nil {
		hooks.afterIdentityCheck(path)
	}
	if hooks.beforeDeletingRemove != nil {
		if err := hooks.beforeDeletingRemove(path); err != nil {
			return err
		}
	}
	deleteFile := byte(1)
	if err := windows.SetFileInformationByHandle(handle, windows.FileDispositionInfo, &deleteFile, 1); err != nil {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	closed = true
	if err := f.Close(); err != nil {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	if lock != nil {
		discardUpdateError(clearStageQuarantineRecord(lock))
	}
	return nil
}

func stageDirIdentityIDs(dir *os.File, info os.FileInfo) (uint64, uint64, bool) {
	if dir == nil || info == nil || !info.IsDir() {
		return 0, 0, false
	}
	var byHandle windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(dir.Fd()), &byHandle); err != nil {
		return 0, 0, false
	}
	if byHandle.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || byHandle.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return 0, 0, false
	}
	fileID := (uint64(byHandle.FileIndexHigh) << 32) | uint64(byHandle.FileIndexLow)
	return uint64(byHandle.VolumeSerialNumber), fileID, true
}

func matchesStageDirIdentity(dir *os.File, info os.FileInfo, dev, ino uint64) bool {
	gotDev, gotIno, ok := stageDirIdentityIDs(dir, info)
	return ok && gotDev == dev && gotIno == ino
}

func restoreQuarantinedEntry(stageDir, quarantineName, _ string) error {
	return &os.PathError{Op: "rename", Path: filepath.Join(stageDir, quarantineName), Err: errAtomicRenameUnsupported}
}

func isStageDirNotDirError(err error) bool {
	return errors.Is(err, windowsErrorDirectory)
}
