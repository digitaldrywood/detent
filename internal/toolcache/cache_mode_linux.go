package toolcache

import (
	"errors"
	"strconv"

	"golang.org/x/sys/unix"
)

func chmodInaccessibleCacheDirectory(parent int, name string, expected unix.Stat_t) (err error) {
	const flags = unix.O_PATH | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Openat(parent, name, flags, 0)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unix.Close(fd)) }()
	var actual unix.Stat_t
	if err := unix.Fstat(fd, &actual); err != nil {
		return err
	}
	if actual.Mode&unix.S_IFMT != unix.S_IFDIR || actual.Uid != expected.Uid || actual.Dev != expected.Dev || actual.Ino != expected.Ino {
		return errors.New("writable project cache directory changed during preparation")
	}
	return unix.Chmod("/proc/self/fd/"+strconv.Itoa(fd), 0o700)
}
