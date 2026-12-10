package regularfile

import (
	"errors"
	"io"
	"os"
)

func ReadFile(path string) ([]byte, error) {
	return read(path, os.OpenFile)
}

func ReadRootFile(root *os.Root, path string) ([]byte, error) {
	return read(path, root.OpenFile)
}

func read(path string, open func(string, int, os.FileMode) (*os.File, error)) ([]byte, error) {
	file, err := open(path, os.O_RDONLY|nonblock, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = &os.PathError{Op: "read", Path: path, Err: errors.New("expected a regular file")}
	}
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	raw, err := io.ReadAll(file)
	return raw, errors.Join(err, file.Close())
}
