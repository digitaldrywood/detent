package regularfile

import (
	"errors"
	"io"
	"os"
)

func ReadFile(path string) ([]byte, error) {
	return read(path, os.OpenFile, 0)
}

func ReadFileLimit(path string, limit int64) ([]byte, error) {
	return read(path, os.OpenFile, limit)
}

func ReadRootFile(root *os.Root, path string) ([]byte, error) {
	return read(path, root.OpenFile, 0)
}

func read(path string, open func(string, int, os.FileMode) (*os.File, error), limit int64) ([]byte, error) {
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
	var reader io.Reader = file
	if limit > 0 {
		reader = io.LimitReader(file, limit)
	}
	raw, err := io.ReadAll(reader)
	return raw, errors.Join(err, file.Close())
}
