//go:build unix

package workspace

import (
	"fmt"
	"io/fs"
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
