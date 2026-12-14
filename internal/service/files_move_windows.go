//go:build windows

package service

import (
	"errors"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

type fileRenameInfo struct {
	ReplaceIfExists byte
	RootDirectory   windows.Handle
	FileNameLength  uint32
	FileName        [windows.MAX_PATH]uint16
}

func MoveFileNoReplaceInRoot(dirRoot *os.Root, from, to string) (retErr error) {
	if !validRootEntryName(from) || !validRootEntryName(to) {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: os.ErrInvalid}
	}
	fromName, err := windows.NewNTUnicodeString(from)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	toUTF16, err := windows.UTF16FromString(to)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	if len(toUTF16) > windows.MAX_PATH {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: windows.ERROR_FILENAME_EXCED_RANGE}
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
	var closeErr error
	if err := rawConn.Control(func(fd uintptr) {
		dirHandle := windows.Handle(fd)
		var srcHandle windows.Handle
		var iosb windows.IO_STATUS_BLOCK
		oa := windows.OBJECT_ATTRIBUTES{
			Length:        uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
			RootDirectory: dirHandle,
			ObjectName:    fromName,
			Attributes:    windows.OBJ_CASE_INSENSITIVE,
		}
		err := windows.NtCreateFile(
			&srcHandle,
			windows.SYNCHRONIZE|windows.DELETE,
			&oa,
			&iosb,
			nil,
			0,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			windows.FILE_OPEN,
			windows.FILE_OPEN_REPARSE_POINT|windows.FILE_OPEN_FOR_BACKUP_INTENT|windows.FILE_SYNCHRONOUS_IO_NONALERT,
			0,
			0,
		)
		runtime.KeepAlive(fromName)
		if err != nil {
			if st, ok := errors.AsType[windows.NTStatus](err); ok {
				renameErr = st.Errno()
			} else {
				renameErr = err
			}
			return
		}
		defer func() {
			closeErr = windows.CloseHandle(srcHandle)
		}()
		var renameInfo fileRenameInfo
		renameInfo.ReplaceIfExists = 0
		renameInfo.RootDirectory = dirHandle
		renameInfo.FileNameLength = uint32((len(toUTF16) - 1) * 2)
		copy(renameInfo.FileName[:], toUTF16)
		var renameIOSB windows.IO_STATUS_BLOCK
		err = windows.NtSetInformationFile(
			srcHandle,
			&renameIOSB,
			(*byte)(unsafe.Pointer(&renameInfo)),
			uint32(unsafe.Sizeof(renameInfo)),
			windows.FileRenameInformation,
		)
		if err != nil {
			if st, ok := errors.AsType[windows.NTStatus](err); ok {
				renameErr = st.Errno()
			} else {
				renameErr = err
			}
		}
	}); err != nil {
		return err
	}
	if renameErr != nil {
		linkErr := &os.LinkError{Op: "rename", Old: from, New: to, Err: renameErr}
		if closeErr != nil {
			return errors.Join(linkErr, closeErr)
		}
		return linkErr
	}
	return closeErr
}
