//go:build windows

package service

import (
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
