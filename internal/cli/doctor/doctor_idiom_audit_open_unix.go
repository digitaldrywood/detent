//go:build unix

package doctor

import (
	"os"
	"syscall"
)

func openConfinedFileNonBlocking(root *os.Root, rel string) (*os.File, error) {
	return root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
