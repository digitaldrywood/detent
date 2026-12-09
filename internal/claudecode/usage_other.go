//go:build !unix

package claudecode

import (
	"errors"
	"os"
)

func openRegularCredentialsFile(path string) (*os.File, error) {
	file, err := os.Open(path) // #nosec G304 -- path is resolved from Claude's configured directory or HOME.
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.Join(errors.New("claude oauth credentials unavailable"), file.Close())
	}
	return file, nil
}
