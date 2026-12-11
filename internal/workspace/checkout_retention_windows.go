//go:build windows

package workspace

import (
	"fmt"
	"os"
	"syscall"
)

const windowsFileFlagOpenReparsePoint = 0x00200000

func checkoutHandleIdentity(handle syscall.Handle) string {
	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(handle, &info); err != nil {
		return ""
	}
	if info.FileAttributes&syscall.FILE_ATTRIBUTE_DIRECTORY == 0 || info.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return ""
	}
	return fmt.Sprintf("windows:%08x:%08x:%08x", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow)
}

func checkoutPathIdentity(path string) string {
	utf16Path, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return ""
	}
	handle, err := syscall.CreateFile(
		utf16Path,
		0,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil,
		syscall.OPEN_EXISTING,
		syscall.FILE_FLAG_BACKUP_SEMANTICS|windowsFileFlagOpenReparsePoint,
		0,
	)
	if err != nil {
		return ""
	}
	id := checkoutHandleIdentity(handle)
	if closeErr := syscall.CloseHandle(handle); closeErr != nil {
		return ""
	}
	return id
}

func checkoutRootIdentity(root *os.Root, rel string) string {
	info, err := root.Lstat(rel)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return ""
	}
	f, err := root.Open(rel)
	if err != nil {
		return ""
	}
	openedInfo, statErr := f.Stat()
	var id string
	if statErr == nil && os.SameFile(info, openedInfo) {
		id = checkoutHandleIdentity(syscall.Handle(f.Fd()))
	}
	if closeErr := f.Close(); closeErr != nil {
		return ""
	}
	return id
}
