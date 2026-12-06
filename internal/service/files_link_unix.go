//go:build unix

package service

import (
	"os"
	"syscall"
)

func SingleLinkFileInfo(info os.FileInfo) bool {
	if info == nil || !info.Mode().IsRegular() {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 1
}

func SingleLinkFile(_ *os.File, info os.FileInfo) bool {
	return SingleLinkFileInfo(info)
}

func SingleLinkInRoot(_ *os.Root, _ string, info os.FileInfo) bool {
	return SingleLinkFileInfo(info)
}
