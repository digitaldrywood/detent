//go:build unix

package piagent

import (
	"errors"
	"os"
	"syscall"
)

func openRegularAuthFile(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		return nil, errors.Join(errors.New("pi authentication observation unavailable"), syscall.Close(fd))
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.Join(errors.New("pi authentication observation unavailable"), file.Close())
	}
	return file, nil
}
