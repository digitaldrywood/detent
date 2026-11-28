package toolcache

import "golang.org/x/sys/unix"

func readPinDirents(fd int, buffer []byte) (int, error) {
	return unix.ReadDirent(fd, buffer)
}
