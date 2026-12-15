//go:build unix

package cli

import (
	"io"
	"os"

	"golang.org/x/sys/unix"
)

func ensureAppendMode(file *os.File) error {
	if file == nil {
		return nil
	}
	raw, err := file.SyscallConn()
	if err != nil {
		return err
	}
	var ctlErr error
	if err := raw.Control(func(fd uintptr) {
		flags, err := unix.FcntlInt(fd, unix.F_GETFL, 0)
		if err != nil {
			ctlErr = err
			return
		}
		if flags&unix.O_APPEND != 0 {
			return
		}
		if _, err := unix.FcntlInt(fd, unix.F_SETFL, flags|unix.O_APPEND); err != nil {
			ctlErr = err
		}
	}); err != nil {
		return err
	}
	return ctlErr
}

func truncateActiveLogInRoot(_ *os.Root, _ string, stream *os.File, _ os.FileInfo) error {
	if err := stream.Truncate(0); err != nil {
		return err
	}
	_, err := stream.Seek(0, io.SeekStart)
	return err
}
