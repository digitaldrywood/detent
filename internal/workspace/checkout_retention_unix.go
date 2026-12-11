//go:build unix

package workspace

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

func checkoutFileIdentity(info fs.FileInfo) string {
	if info == nil {
		return ""
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat == nil {
		return ""
	}
	return fmt.Sprintf("unix:%d:%d", stat.Dev, stat.Ino)
}

func checkoutPathIdentity(path string) string {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return ""
	}
	return checkoutFileIdentity(info)
}

func checkoutRootIdentity(root *os.Root, rel string) string {
	info, err := root.Lstat(rel)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return ""
	}
	return checkoutFileIdentity(info)
}
