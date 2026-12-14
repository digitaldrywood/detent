package toolcache

import (
	"errors"
	"os"
)

const retainedPinCursors = 4

type pinRemovalCursors map[string]*os.File

func (c pinRemovalCursors) close(name string) error {
	if file := c[name]; file != nil {
		delete(c, name)
		return file.Close()
	}
	return nil
}

func (c pinRemovalCursors) closeAll() (err error) {
	for name := range c {
		err = errors.Join(err, c.close(name))
	}
	return err
}

func (c pinRemovalCursors) prune(root *os.Root) (err error) {
	for name, file := range c {
		if !cacheDirectoryMatches(root, name, file) {
			err = errors.Join(err, c.close(name))
		}
	}
	return err
}

func cacheDirectoryMatches(root *os.Root, name string, opened *os.File) bool {
	info, err := root.Lstat(name)
	if err != nil || !info.IsDir() {
		return false
	}
	actual, err := opened.Stat()
	return err == nil && os.SameFile(info, actual)
}
