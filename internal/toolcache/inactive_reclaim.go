package toolcache

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

const inactiveReclaimBudget = 128
const inactiveReclaimOpenDirectories = 8

type InactiveReclaimer struct {
	consumerEpoch [16]byte
	root          string
	path          []byte
	scan          *os.File
	parents       []inactiveDirectoryScan
	lastRetained  string
	skipThrough   string
	links         inactiveLinkScan
	singlePass    bool
	observeOnly   bool
}

type inactiveDirectoryScan struct {
	pathLength   int
	file         *os.File
	lastRetained string
}

func (s *InactiveReclaimer) reclaim(ctx context.Context, root string, bytes int64) (removed int64, done bool, err error) {
	if s.root != root {
		if err := s.Close(); err != nil {
			return 0, true, err
		}
		s.root = root
	}
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) || err == nil && !info.IsDir() {
		return 0, true, nil
	}
	if err != nil {
		return 0, true, err
	}
	if !s.observeOnly {
		if err := restoreInactiveCacheAccess(root, info); err != nil {
			return 0, true, err
		}
	}
	cache, err := os.OpenRoot(root)
	if err != nil {
		return 0, true, err
	}
	defer func() { err = errors.Join(err, cache.Close()) }()
	opened, err := cache.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		return 0, true, err
	}
	if s.scan != nil && !cacheDirectoryMatches(cache, s.directory(), s.scan) {
		if err := s.resetScan(); err != nil {
			return 0, true, err
		}
	}
	if !s.observeOnly && s.scan != nil && s.directory() != "." {
		if err := s.restoreDirectoryAccess(cache); err != nil {
			return 0, true, err
		}
	}
	for steps := 0; steps < inactiveReclaimBudget && removed < bytes; steps++ {
		if err := ctx.Err(); err != nil {
			return removed, false, err
		}
		if s.scan == nil {
			if err := s.openDirectory(cache); err != nil {
				return removed, true, err
			}
			continue
		}
		entries, err := s.scan.ReadDir(1)
		if errors.Is(err, io.EOF) {
			if done, err := s.finishDirectory(cache); done || err != nil {
				return removed, done, err
			}
			continue
		}
		if err != nil {
			return removed, true, err
		}
		entry := entries[0]
		if s.skipThrough != "" {
			if entry.Name() == s.skipThrough {
				s.skipThrough = ""
			}
			continue
		}
		name := filepath.Join(s.directory(), entry.Name())
		if entry.IsDir() {
			if err := s.descend(entry.Name()); err != nil {
				return removed, true, err
			}
			continue
		}
		if s.observeOnly {
			if err := s.links.observeCompanion(cache, name); err != nil {
				return removed, true, err
			}
			continue
		}
		size, err := s.unlinkInactiveEntry(cache, name)
		if err != nil {
			return removed, true, err
		}
		removed += size
	}
	return removed, false, nil
}

func (s *InactiveReclaimer) directory() string {
	if len(s.path) == 0 {
		return "."
	}
	return string(s.path)
}

func (s *InactiveReclaimer) descend(component string) error {
	s.parents = append(s.parents, inactiveDirectoryScan{pathLength: len(s.path), file: s.scan, lastRetained: s.lastRetained})
	if len(s.path) != 0 {
		s.path = append(s.path, filepath.Separator)
	}
	s.path = append(s.path, component...)
	s.scan, s.lastRetained = nil, ""
	if oldest := len(s.parents) - inactiveReclaimOpenDirectories; oldest >= 0 {
		frame := &s.parents[oldest]
		if frame.file != nil {
			err := frame.file.Close()
			frame.file = nil
			return err
		}
	}
	return nil
}

func (s *InactiveReclaimer) openDirectory(cache *os.Root) error {
	info, err := cache.Lstat(s.directory())
	if errors.Is(err, os.ErrNotExist) || err == nil && !info.IsDir() {
		return s.resetScan()
	}
	if err != nil {
		return err
	}
	if !s.observeOnly && s.directory() != "." {
		if err := restoreInactiveNestedAccess(cache, s.directory(), info); err != nil {
			return err
		}
	}
	scan, err := cache.Open(s.directory())
	if err != nil {
		return err
	}
	opened, err := scan.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return errors.Join(err, scan.Close(), s.resetScan())
	}
	s.scan = scan
	s.skipThrough = s.lastRetained
	return nil
}

func (s *InactiveReclaimer) restoreDirectoryAccess(cache *os.Root) error {
	info, err := s.scan.Stat()
	if err != nil {
		return err
	}
	return restoreInactiveNestedAccess(cache, s.directory(), info)
}

func (s *InactiveReclaimer) finishDirectory(cache *os.Root) (bool, error) {
	directory := s.directory()
	err := s.scan.Close()
	s.scan = nil
	s.skipThrough = ""
	if err != nil {
		return true, err
	}
	if directory == "." {
		s.lastRetained = ""
		return s.singlePass || !s.links.nextPass(), nil
	}
	if !s.observeOnly {
		err = cache.Remove(directory)
	}
	retained := s.observeOnly || errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, os.ErrPermission)
	if err != nil && !errors.Is(err, os.ErrNotExist) && !retained {
		return true, err
	}
	last := len(s.parents) - 1
	parent := s.parents[last]
	s.parents[last] = inactiveDirectoryScan{}
	s.parents = s.parents[:last]
	s.path = s.path[:parent.pathLength]
	s.scan, s.lastRetained = parent.file, parent.lastRetained
	if retained {
		s.lastRetained = strings.Clone(filepath.Base(directory))
	}
	if s.scan == nil {
		return false, nil
	}
	if !cacheDirectoryMatches(cache, s.directory(), s.scan) {
		return false, s.resetScan()
	}
	if !s.observeOnly && s.directory() != "." {
		return false, s.restoreDirectoryAccess(cache)
	}
	return false, nil
}

func (s *InactiveReclaimer) unlinkInactiveEntry(cache *os.Root, name string) (bytes int64, err error) {
	info, err := cache.Lstat(name)
	if errors.Is(err, os.ErrNotExist) || err == nil && info.IsDir() {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if info.Mode().IsRegular() {
		hasOtherLinks, err := cacheEntryPinned(cache, name)
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		if !hasOtherLinks {
			bytes = info.Size()
		}
	}
	removeErr := cache.Remove(name)
	if errors.Is(removeErr, os.ErrPermission) {
		repaired, err := s.links.repairEntry(cache, name, info)
		if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, os.ErrPermission) {
			return 0, err
		}
		if repaired {
			actual, err := cache.Lstat(name)
			if errors.Is(err, os.ErrNotExist) || err == nil && !os.SameFile(info, actual) {
				return 0, nil
			}
			if err != nil {
				return 0, err
			}
			removeErr = cache.Remove(name)
		}
	}
	if errors.Is(removeErr, os.ErrNotExist) || errors.Is(removeErr, os.ErrPermission) {
		return 0, nil
	}
	if removeErr != nil {
		return 0, removeErr
	}
	return bytes, nil
}

func (s *InactiveReclaimer) resetScan() (err error) {
	s.path = nil
	if s.scan != nil {
		err = s.scan.Close()
		s.scan = nil
	}
	for _, parent := range s.parents {
		if parent.file != nil {
			err = errors.Join(err, parent.file.Close())
		}
	}
	s.parents = nil
	s.lastRetained, s.skipThrough = "", ""
	s.links = inactiveLinkScan{}
	return err
}

func (s *InactiveReclaimer) Close() error {
	s.root = ""
	return s.resetScan()
}

type releasedProjectCacheKey struct{}

func WithReleasedProjectCache(ctx context.Context, root string) context.Context {
	return context.WithValue(ctx, releasedProjectCacheKey{}, root)
}

type ReleasedScratchReclaimer struct {
	scratch       InactiveReclaimer
	companion     InactiveReclaimer
	cache         string
	epoch         [16]byte
	epochKnown    bool
	checkingLinks bool
	scanCompanion bool
}

func ReclaimReleasedScratch(ctx context.Context, root string) (err error) {
	var reclaimer ReleasedScratchReclaimer
	defer func() { err = errors.Join(err, reclaimer.Close()) }()
	for {
		if done, err := reclaimer.Reclaim(ctx, root); done || err != nil {
			return err
		}
	}
}

func (s *ReleasedScratchReclaimer) Reclaim(ctx context.Context, root string) (done bool, err error) {
	cache := ManagedBuildFromContext(ctx)
	if released, ok := ctx.Value(releasedProjectCacheKey{}).(string); ok {
		cache = released
	}
	if runtime.GOOS != "darwin" {
		cache = ""
	}
	if s.scratch.root != root || s.cache != cache {
		if err := s.Close(); err != nil {
			return false, err
		}
		s.cache = cache
		s.scratch.singlePass = cache != ""
	}
	if !s.checkingLinks {
		_, done, err := s.scratch.reclaim(ctx, root, math.MaxInt64)
		if err != nil || !done || cache == "" || !s.scratch.links.nextPass() {
			return done, err
		}
		s.checkingLinks = true
		s.scanCompanion = s.scratch.links.hasTargets()
		return false, nil
	}

	managed := &Managed{root: cache, maintenance: cache + ".maintenance"}
	marker, err := os.Lstat(filepath.Join(managed.maintenance, ".detent-owner"))
	if errors.Is(err, os.ErrNotExist) {
		s.checkingLinks = false
		s.scratch.singlePass = false
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !marker.Mode().IsRegular() {
		return false, errors.New("released project cache has an invalid owner marker")
	}
	admission, err := managed.tryLock(ctx, "admission", false)
	if err != nil {
		return false, err
	}
	if admission == nil {
		return false, errCacheInUse
	}
	defer func() { err = errors.Join(err, releaseCacheLock(admission)) }()
	consumers, err := managed.tryLock(ctx, "consumers", false)
	if err != nil {
		return false, err
	}
	if consumers == nil {
		return false, errCacheInUse
	}
	defer func() { err = errors.Join(err, releaseCacheLock(consumers)) }()
	epoch, err := readCacheConsumerEpoch(consumers)
	if err != nil {
		return false, err
	}
	if s.epochKnown && s.epoch != epoch {
		return false, s.Close()
	}
	s.epoch, s.epochKnown = epoch, true

	if s.scanCompanion {
		if s.companion.root == "" {
			s.companion = InactiveReclaimer{root: cache, singlePass: true, observeOnly: true, links: s.scratch.links}
		}
		_, done, err := s.companion.reclaim(ctx, cache, math.MaxInt64)
		if err != nil || !done {
			return false, err
		}
		s.scratch.links = s.companion.links
		s.scanCompanion = false
		return false, s.companion.Close()
	}
	_, done, err = s.scratch.reclaim(ctx, root, math.MaxInt64)
	if err != nil || !done || !s.scratch.links.nextPass() {
		return done, err
	}
	s.scanCompanion = s.scratch.links.hasTargets()
	return false, nil
}

func (s *ReleasedScratchReclaimer) Close() error {
	err := errors.Join(s.scratch.Close(), s.companion.Close())
	*s = ReleasedScratchReclaimer{}
	return err
}
