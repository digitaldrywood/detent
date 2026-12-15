//go:build unix

package service

import (
	"os"
	"syscall"
)

func SingleLink(info os.FileInfo) bool {
	if info == nil {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return true
	}
	return stat.Nlink <= 1
}

func SingleLinkFile(_ *os.File, info os.FileInfo) bool {
	return SingleLink(info)
}

func SingleLinkInRoot(_ *os.Root, _ string, info os.FileInfo) bool {
	return SingleLink(info)
}
