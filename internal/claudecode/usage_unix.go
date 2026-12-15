//go:build unix

package claudecode

import (
	"errors"
	"os"
	"syscall"
)

func openRegularCredentialsFile(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		return nil, errors.Join(errors.New("claude oauth credentials unavailable"), syscall.Close(fd))
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.Join(errors.New("claude oauth credentials unavailable"), file.Close())
	}
	return file, nil
}
