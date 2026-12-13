//go:build linux

package service

import (
	"fmt"
	"math"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func FileIdentity(file *os.File, info os.FileInfo) (string, bool) {
	return fileIdentityWithStatx(file, info, unix.Statx)
}

func fileIdentityWithStatx(
	file *os.File,
	info os.FileInfo,
	statx func(dirfd int, path string, flags int, mask int, statx *unix.Statx_t) error,
) (string, bool) {
	if file == nil || !SingleLinkFileInfo(info) {
		return "", false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", false
	}
	rawConn, err := file.SyscallConn()
	if err != nil {
		return "", false
	}
	var stx unix.Statx_t
	var statxErr error
	if err := rawConn.Control(func(fd uintptr) {
		if fd > math.MaxInt {
			statxErr = os.ErrInvalid
			return
		}
		statxErr = statx(int(fd), "", unix.AT_EMPTY_PATH, unix.STATX_BTIME, &stx)
	}); err != nil || statxErr != nil || stx.Mask&unix.STATX_BTIME == 0 {
		return "", false
	}
	return fmt.Sprintf("%x_%x_%x_%x", stat.Dev, stat.Ino, stx.Btime.Sec, stx.Btime.Nsec), true
}

func FileIdentityInRoot(root *os.Root, name string, info os.FileInfo) (identity string, ok bool) {
	if root == nil || !SingleLinkFileInfo(info) {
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
