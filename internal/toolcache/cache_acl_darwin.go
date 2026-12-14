package toolcache

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

var loadCacheSetattrlistat = sync.OnceValues(func() (uintptr, error) {
	return purego.Dlsym(purego.RTLD_DEFAULT, "setattrlistat")
})

type emptyCacheSecurity struct {
	magic uint32
	owner [16]byte
	group [16]byte
	count uint32
	flags uint32
}

func resetCacheDirectoryACL(parent int, name string) error {
	attrs := unix.Attrlist{
		Bitmapcount: unix.ATTR_BIT_MAP_COUNT,
		Commonattr:  unix.ATTR_CMN_ACCESSMASK | unix.ATTR_CMN_EXTENDED_SECURITY,
	}
	data := struct {
		mode   uint32
		offset int32
		length uint32
		acl    emptyCacheSecurity
	}{
		mode:   0o700,
		offset: 8,
		length: uint32(unsafe.Sizeof(emptyCacheSecurity{})),
		acl:    emptyCacheSecurity{magic: 0x012cc16d, count: 0xffffffff},
	}
	if err := setCacheAttributesAt(parent, name, &attrs, unsafe.Pointer(&data), unsafe.Sizeof(data)); err != nil {
		return fmt.Errorf("reset project cache directory access: %w", err)
	}
	return nil
}

var loadCacheFsetattrlist = sync.OnceValues(func() (uintptr, error) {
	return purego.Dlsym(purego.RTLD_DEFAULT, "fsetattrlist")
})

func resetInactiveFileACL(cache *os.Root, name string, expected *syscall.Stat_t) (_ bool, err error) {
	file, err := cache.OpenFile(name, unix.O_EVTONLY|cacheReadFlags, 0)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	var stat unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &stat); err != nil {
		return false, fmt.Errorf("verify cache file before access repair: %w", err)
	}
	if !sameInactiveOutput(stat, expected) || stat.Btim != unix.Timespec(expected.Birthtimespec) {
		return false, nil
	}
	if expected.Flags&inactiveBlockingFlags == 0 && stat.Ctim != unix.Timespec(expected.Ctimespec) {
		return false, nil
	}
	setAttributes, err := loadCacheFsetattrlist()
	if err != nil {
		return false, fmt.Errorf("resolve cache file attribute setter: %w", err)
	}
	attrs := unix.Attrlist{
		Bitmapcount: unix.ATTR_BIT_MAP_COUNT,
		Commonattr:  unix.ATTR_CMN_EXTENDED_SECURITY,
	}
	data := struct {
		offset int32
		length uint32
		acl    emptyCacheSecurity
	}{
		offset: 8,
		length: uint32(unsafe.Sizeof(emptyCacheSecurity{})),
		acl:    emptyCacheSecurity{magic: 0x012cc16d, count: 0xffffffff},
	}
	result, _, errno := purego.SyscallN(setAttributes, file.Fd(), uintptr(unsafe.Pointer(&attrs)), uintptr(unsafe.Pointer(&data)), unsafe.Sizeof(data), 0)
	if int32(result) != 0 {
		return false, fmt.Errorf("reset inactive cache file ACL: %w", unix.Errno(errno))
	}
	return true, nil
}

func setCacheAttributesAt(parent int, name string, attrs *unix.Attrlist, data unsafe.Pointer, size uintptr) error {
	setattrlistat, err := loadCacheSetattrlistat()
	if err != nil {
		return fmt.Errorf("resolve project cache attribute setter: %w", err)
	}
	path, err := unix.BytePtrFromString(name)
	if err != nil {
		return fmt.Errorf("encode project cache entry name: %w", err)
	}
	const noFollowAny = 0x00000800
	result, _, errno := purego.SyscallN(setattrlistat, uintptr(parent), uintptr(unsafe.Pointer(path)), uintptr(unsafe.Pointer(attrs)), uintptr(data), size, noFollowAny)
	if int32(result) != 0 {
		return unix.Errno(errno)
	}
	return nil
}
