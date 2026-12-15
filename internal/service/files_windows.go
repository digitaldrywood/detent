//go:build windows

package service

import (
	"os"
	"syscall"
)

func SingleLink(info os.FileInfo) bool {
	return info != nil
}

func SingleLinkFile(file *os.File, info os.FileInfo) bool {
	if file == nil || info == nil {
		return false
	}
	var handleInfo syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(syscall.Handle(file.Fd()), &handleInfo); err != nil {
		return false
	}
	return handleInfo.NumberOfLinks <= 1
}

func SingleLinkInRoot(root *os.Root, name string, info os.FileInfo) bool {
	if root == nil || info == nil || !info.Mode().IsRegular() {
		return false
	}
	file, err := root.Open(name)
	if err != nil {
		return false
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(opened, info) {
		return false
	}
	return SingleLinkFile(file, opened)
}
