package toolcache

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

type inactiveLinkInode struct {
	device int32
	inode  uint64
}

const inactiveLinkRecords = int(^uint16(0))

type inactiveLinkTarget struct {
	linkCount uint16
	changedAt syscall.Timespec
	ids       map[uint64]struct{}
}

type inactiveLinkScan struct {
	targets   map[inactiveLinkInode]*inactiveLinkTarget
	records   int
	verifying bool
	revisit   bool
	cleanup   bool
}

func (s *inactiveLinkScan) nextPass() bool {
	if !s.verifying && len(s.targets) != 0 {
		s.verifying = true
		return true
	}
	if s.revisit {
		*s = inactiveLinkScan{cleanup: true}
		return true
	}
	*s = inactiveLinkScan{}
	return false
}

func (s *inactiveLinkScan) observe(cache *os.Root, name string, stat *syscall.Stat_t) (bool, error) {
	if s.cleanup {
		return false, nil
	}
	key := inactiveLinkInode{device: stat.Dev, inode: stat.Ino}
	target := s.targets[key]
	if target == nil {
		if s.verifying || s.records+int(stat.Nlink) > inactiveLinkRecords {
			return false, nil
		}
		if s.targets == nil {
			s.targets = make(map[inactiveLinkInode]*inactiveLinkTarget)
		}
		target = &inactiveLinkTarget{linkCount: stat.Nlink}
		s.targets[key] = target
		s.records += int(stat.Nlink)
	}
	complete, err := target.record(cache, name, stat)
	if err != nil || !complete {
		return false, err
	}
	cleared, err := repairInactiveFile(cache, name, stat)
	if cleared {
		delete(s.targets, key)
		s.records -= int(target.linkCount)
		s.revisit = true
	}
	return cleared, err
}

func (s *inactiveLinkScan) hasTargets() bool {
	return len(s.targets) != 0
}

func (s *inactiveLinkScan) observeCompanion(cache *os.Root, name string) error {
	info, err := cache.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || stat.Uid != uint32(os.Geteuid()) {
		return nil
	}
	target := s.targets[inactiveLinkInode{device: stat.Dev, inode: stat.Ino}]
	if target == nil {
		return nil
	}
	_, err = target.record(cache, name, stat)
	return err
}

func (target *inactiveLinkTarget) record(cache *os.Root, name string, stat *syscall.Stat_t) (bool, error) {
	if stat.Nlink != target.linkCount {
		return false, nil
	}
	if target.ids == nil {
		target.ids = make(map[uint64]struct{})
		target.changedAt = stat.Ctimespec
	}
	if stat.Ctimespec != target.changedAt {
		return false, nil
	}
	link, err := inactiveLinkID(cache, name, inactiveLinkInode{device: stat.Dev, inode: stat.Ino})
	if err != nil || link == 0 {
		return false, err
	}
	if len(target.ids) < int(target.linkCount) {
		target.ids[link] = struct{}{}
	}
	return len(target.ids) == int(target.linkCount), nil
}

var loadCacheGetattrlistat = sync.OnceValues(func() (uintptr, error) {
	return purego.Dlsym(purego.RTLD_DEFAULT, "getattrlistat")
})

func inactiveLinkID(cache *os.Root, name string, inode inactiveLinkInode) (uint64, error) {
	getattrlistat, err := loadCacheGetattrlistat()
	if err != nil {
		return 0, fmt.Errorf("resolve cache hard-link attribute reader: %w", err)
	}
	const linkIDAttribute = 0x10
	const noFollowAny = 0x800
	attrs := unix.Attrlist{
		Bitmapcount: unix.ATTR_BIT_MAP_COUNT,
		Commonattr:  unix.ATTR_CMN_DEVID | unix.ATTR_CMN_FILEID,
		Forkattr:    linkIDAttribute,
	}
	path, err := unix.BytePtrFromString(filepath.Base(name))
	if err != nil {
		return 0, fmt.Errorf("encode cache hard-link name: %w", err)
	}
	dir, err := cache.Open(filepath.Dir(name))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("open cache for hard-link verification: %w", err)
	}
	var data [24]byte
	result, _, _ := purego.SyscallN(getattrlistat, dir.Fd(), uintptr(unsafe.Pointer(path)), uintptr(unsafe.Pointer(&attrs)), uintptr(unsafe.Pointer(&data)), uintptr(len(data)), noFollowAny|unix.FSOPT_ATTR_CMN_EXTENDED)
	if err := dir.Close(); err != nil {
		return 0, err
	}
	if int32(result) != 0 || binary.NativeEndian.Uint32(data[:4]) != uint32(len(data)) ||
		int32(binary.NativeEndian.Uint32(data[4:8])) != inode.device || binary.NativeEndian.Uint64(data[8:16]) != inode.inode {
		return 0, nil
	}
	return binary.NativeEndian.Uint64(data[16:24]), nil
}
