//go:build windows

package service

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

func SingleLinkFileInfo(info os.FileInfo) bool {
	return info != nil && info.Mode().IsRegular()
}

func SingleLinkFile(file *os.File, info os.FileInfo) bool {
	if file == nil || info == nil || !info.Mode().IsRegular() {
		return false
	}
	var handleInfo windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &handleInfo); err != nil {
		return false
	}
	return handleInfo.NumberOfLinks == 1
}

func SingleLinkInRoot(root *os.Root, name string, info os.FileInfo) (ok bool) {
	if root == nil || info == nil || !info.Mode().IsRegular() {
		return false
	}
	file, err := root.Open(name)
	if err != nil {
		return false
	}
	defer func() {
		if file.Close() != nil {
			ok = false
		}
	}()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(opened, info) {
		return false
	}
	return SingleLinkFile(file, opened)
}

func FileIdentity(file *os.File, info os.FileInfo) (string, bool) {
	if file == nil || info == nil || !info.Mode().IsRegular() {
		return "", false
	}
	var handleInfo windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &handleInfo); err != nil {
		return "", false
	}
	if handleInfo.NumberOfLinks != 1 {
		return "", false
	}
	return fmt.Sprintf("%x_%x_%x_%x_%x",
		handleInfo.VolumeSerialNumber,
		handleInfo.FileIndexHigh,
		handleInfo.FileIndexLow,
		handleInfo.CreationTime.HighDateTime,
		handleInfo.CreationTime.LowDateTime,
	), true
}

func FileIdentityInRoot(root *os.Root, name string, info os.FileInfo) (identity string, ok bool) {
	if root == nil || info == nil || !info.Mode().IsRegular() {
		return "", false
	}
	file, err := root.Open(name)
	if err != nil {
		return "", false
	}
	defer func() {
		if file.Close() != nil {
			identity = ""
			ok = false
		}
	}()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(opened, info) {
		return "", false
	}
	return FileIdentity(file, opened)
}
