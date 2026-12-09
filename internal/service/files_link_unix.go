//go:build unix

package service

import (
	"fmt"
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

func FileIdentityInfo(info os.FileInfo) (string, bool) {
	if !SingleLinkFileInfo(info) {
		return "", false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("%x_%x", uint64(stat.Dev), uint64(stat.Ino)), true
}

func FileIdentity(_ *os.File, info os.FileInfo) (string, bool) {
	return FileIdentityInfo(info)
}

func FileIdentityInRoot(_ *os.Root, _ string, info os.FileInfo) (string, bool) {
	return FileIdentityInfo(info)
}
