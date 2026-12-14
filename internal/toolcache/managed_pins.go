package toolcache

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"sync"
)

const PinScratchEnvironment = "DETENT_GO_PIN_SCRATCH"
const PinScratchRootEnvironment = "DETENT_GO_PIN_SCRATCH_ROOT"

type trackedPinScratch struct {
	mu          sync.Mutex
	root        *os.Root
	builds      *os.Root
	scan        *os.File
	removal     pinRemovalCursors
	nextOwner   int
	keepExports bool
}

func (m *Managed) TrackPinScratch(path string) (func() error, error) {
	if m == nil {
		return func() error { return nil }, nil
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	scratch := &trackedPinScratch{root: root}
	m.pinsMu.Lock()
	m.pinScratch = append(m.pinScratch, scratch)
	m.pinsMu.Unlock()
	return sync.OnceValue(func() error {
		m.pinsMu.Lock()
		index := slices.Index(m.pinScratch, scratch)
		m.pinScratch = slices.Delete(m.pinScratch, index, index+1)
		if index < m.nextPinScratch {
			m.nextPinScratch--
		}
		m.pinsMu.Unlock()
		return scratch.close()
	}), nil
}

func (m *Managed) retireScratchPins(ctx context.Context) (resultErr error) {
	const scratchBudget = 4
	m.pinsMu.Lock()
	var roots [scratchBudget]*trackedPinScratch
	count := min(len(m.pinScratch), len(roots))
	for index := range count {
		m.nextPinScratch %= len(m.pinScratch)
		roots[index] = m.pinScratch[m.nextPinScratch]
		m.nextPinScratch++
	}
	m.pinsMu.Unlock()
	for _, scratch := range roots[:count] {
		if err := ctx.Err(); err != nil {
			return errors.Join(resultErr, err)
		}
		resultErr = errors.Join(resultErr, scratch.retire())
	}
	return resultErr
}

func (s *trackedPinScratch) retire() error {
	builds, names, err := s.nextBatch()
	if err != nil || builds == nil {
		return err
	}
	return errors.Join(s.retireBatch(builds, names), builds.Close())
}

func (s *trackedPinScratch) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := errors.Join(s.closeScan(), s.removal.closeAll(), s.root.Close())
	s.root = nil
	return err
}

func (s *trackedPinScratch) retireBatch(builds *os.Root, names []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.root == nil || len(names) == 0 {
		return nil
	}
	if s.removal == nil {
		s.removal = make(pinRemovalCursors)
	}
	start := s.nextOwner % len(names)
	s.nextOwner = (start + 1) % len(names)
	if start != 0 {
		names = slices.Concat(names[start:], names[:start])
	}
	if s.keepExports {
		names = privateBuildPins(names)
	}
	return retireAbandonedBuildPins(builds, buildPinOwner{}, names, s.removal)
}

func (s *trackedPinScratch) nextBatch() (*os.Root, []string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.root == nil {
		return nil, nil, nil
	}
	if s.scan == nil {
		builds, err := s.root.OpenRoot(buildPinDirectory)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, nil
		}
		if err != nil {
			return nil, nil, err
		}
		scan, err := builds.Open(".")
		if err != nil {
			return nil, nil, errors.Join(err, builds.Close())
		}
		s.builds, s.scan = builds, scan
	}
	names, err := s.scan.Readdirnames(pinScanEntries)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, nil, errors.Join(err, s.closeScan())
	}
	if len(names) == 0 {
		return nil, nil, s.closeScan()
	}
	builds, err := s.builds.OpenRoot(".")
	if len(names) < pinScanEntries {
		err = errors.Join(err, s.closeScan())
	}
	if err != nil && builds != nil {
		return nil, nil, errors.Join(err, builds.Close())
	}
	return builds, names, err
}

func (s *trackedPinScratch) closeScan() error {
	if s.scan == nil {
		return nil
	}
	err := errors.Join(s.scan.Close(), s.builds.Close())
	s.builds, s.scan = nil, nil
	return err
}
