package toolcache

import (
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"unsafe"

	"github.com/ebitengine/purego"
)

func readPinDirents(fd int, buffer []byte) (int, error) {
	readEntries, err := purego.Dlsym(purego.RTLD_DEFAULT, "__getdirentries64")
	if err != nil {
		return 0, fmt.Errorf("resolve directory reader: %w", err)
	}
	var base int64
	n, _, errno := purego.SyscallN(readEntries, uintptr(fd), uintptr(unsafe.Pointer(&buffer[0])), uintptr(len(buffer)), uintptr(unsafe.Pointer(&base)))
	runtime.KeepAlive(buffer)
	if int(n) < 0 {
		if errno == 0 {
			return 0, errors.New("read directory entries")
		}
		return 0, syscall.Errno(errno)
	}
	return int(n), nil
}
