//go:build unix

package piagent

import (
	"errors"
	"os"
	"syscall"
)

func openRegularAuthFile(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) // #nosec G304 -- path is resolved from Pi's configured agent directory or HOME.
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		closeErr := file.Close()
		return nil, errors.Join(errors.New("pi authentication source is not a regular file"), closeErr)
	}
	return file, nil
}
