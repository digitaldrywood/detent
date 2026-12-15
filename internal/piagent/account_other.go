//go:build !unix

package piagent

import (
	"errors"
	"os"
)

func openRegularAuthFile(path string) (*os.File, error) {
	file, err := os.Open(path) // #nosec G304 -- path is resolved from Pi's configured agent directory or HOME.
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.Join(errors.New("pi authentication observation unavailable"), file.Close())
	}
	return file, nil
}
