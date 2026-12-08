//go:build !unix

package piagent

import (
	"errors"
	"os"
)

func openPiAuthFile(path string) (*os.File, error) {
	file, err := os.Open(path) // #nosec G304 -- path is resolved from Pi's configured agent directory or HOME.
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, errors.New("pi authentication observation unavailable")
	}
	return file, nil
}
