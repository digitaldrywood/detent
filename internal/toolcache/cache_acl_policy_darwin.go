package toolcache

import (
	"encoding/binary"
	"errors"
	"fmt"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

func CheckCacheDirectoryACL(path string, policy CacheDirectoryACLPolicy) error {
	return checkCacheDirectoryACLAt(unix.AT_FDCWD, path, policy)
}

func checkCacheDirectoryACLAt(parent int, path string, policy CacheDirectoryACLPolicy) error {
	const (
		attrHeaderSize = 12
		fileSecSize    = 44
		fileSecMagic   = 0x012cc16d
		fileSecNoACL   = 0xffffffff
		aceSize        = 24
		maxACECount    = 128
		aceKindMask    = 0xf
		acePermit      = 1
		aceDeny        = 2
		readOnlyRights = (1 << 1) | (1 << 3) | (1 << 7) | (1 << 9) | (1 << 11) | (1 << 20) | (1 << 22) | (1 << 24)
	)
	name, err := unix.BytePtrFromString(path)
	if err != nil {
		return fmt.Errorf("encode project cache path: %w", err)
	}
	getattrlistat, err := loadCacheGetattrlistat()
	if err != nil {
		return fmt.Errorf("resolve project cache attribute reader: %w", err)
	}
	attrs := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_EXTENDED_SECURITY}
	var data [attrHeaderSize + fileSecSize + maxACECount*aceSize]byte
	result, _, errno := purego.SyscallN(getattrlistat, uintptr(parent), uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&attrs)), uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)), unix.FSOPT_NOFOLLOW|unix.FSOPT_REPORT_FULLSIZE)
	if int32(result) != 0 {
		return fmt.Errorf("inspect project cache access control list: %w", unix.Errno(errno))
	}
	invalid := errors.New("invalid project cache access control list")
	read := binary.NativeEndian.Uint32
	size, length := int(read(data[:4])), int(read(data[8:12]))
	if size < attrHeaderSize || size > len(data) {
		return invalid
	}
	if length == 0 {
		return nil
	}
	start := 4 + int(read(data[4:8]))
	if start != attrHeaderSize || length < fileSecSize || length > size-start || read(data[start:]) != fileSecMagic {
		return invalid
	}
	acl := data[start : start+length]
	count := read(acl[36:40])
	if count == fileSecNoACL && length == fileSecSize {
		return nil
	}
	if count > maxACECount || length != fileSecSize+int(count)*aceSize {
		return invalid
	}
	for offset := fileSecSize; offset < len(acl); offset += aceSize {
		kind, rights := read(acl[offset+16:])&aceKindMask, read(acl[offset+20:])
		if policy == CacheACLNone || kind != aceDeny && (kind != acePermit || policy == CacheACLDenyOnly || rights&^readOnlyRights != 0) {
			return ErrUnsafeCacheACL
		}
	}
	return nil
}
