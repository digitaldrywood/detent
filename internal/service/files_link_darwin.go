//go:build darwin

package service

import (
	"fmt"
	"os"
	"syscall"
)

func FileIdentityInfo(info os.FileInfo) (string, bool) {
	if !SingleLinkFileInfo(info) {
		return "", false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("%x_%x_%x_%x_%x", stat.Dev, stat.Ino, stat.Gen, stat.Birthtimespec.Sec, stat.Birthtimespec.Nsec), true
}

func FileIdentity(_ *os.File, info os.FileInfo) (string, bool) {
	return FileIdentityInfo(info)
}

func FileIdentityInRoot(_ *os.Root, _ string, info os.FileInfo) (string, bool) {
	return FileIdentityInfo(info)
}
