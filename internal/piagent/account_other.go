//go:build !unix

package piagent

import (
	"errors"
	"os"
)

func openRegularAuthFile(path string) (*os.File, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("pi authentication source is not a regular file")
	}
	file, err := os.Open(path) // #nosec G304 -- path is resolved from Pi's configured agent directory or HOME.
	if err != nil {
		return nil, err
	}
	openedInfo, err := file.Stat()
	if err != nil || !openedInfo.Mode().IsRegular() {
		_ = file.Close()
		return nil, errors.New("pi authentication source is not a regular file")
	}
	return file, nil
}
