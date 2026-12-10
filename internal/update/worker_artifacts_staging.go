package update

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/digitaldrywood/detent/internal/instancelock"
)

const (
	stagingIDHexLen              = 16
	stagingInstallPrefix         = ".install-"
	stagingArchivePrefix         = ".archive-"
	stagingLockPrefix            = ".stage-"
	stagingLockSuffix            = ".lock"
	defaultStagingScanBudget     = 32
	defaultStagingReclaimBudget  = 8
	maxTrackedPassLockCandidates = 32
	maxTrackedPassRemainingGens  = 128
)

type StagingReclaimReport struct {
	ScannedEntries int
	ReclaimedItems int
	ReclaimedBytes int64
	SkippedActive  int
	SkippedForeign int
	Complete       bool
}

type stagingKind uint8

const (
	stagingKindInstall stagingKind = iota + 1
	stagingKindArchive
	stagingKindLock
)

func canonicalInstallationID(root string) string {
	sum := sha256.Sum256([]byte(canonicalRootPath(root)))
	return hex.EncodeToString(sum[:stagingIDHexLen/2])
}

func canonicalRootPath(path string) string {
	clean := filepath.Clean(path)
	var suffix []string
	cur := clean
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return filepath.Clean(resolved)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
	}
}

func newStagingGenerationID() (string, error) {
	var raw [stagingIDHexLen / 2]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate worker artifact generation id: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

func stagingInstallNamePrefix(installationID, generationID string) string {
	return stagingInstallPrefix + installationID + "-" + generationID + "-"
}

func stagingArchiveNamePrefix(installationID, generationID string) string {
	return stagingArchivePrefix + installationID + "-" + generationID + "-"
}

func stagingLockPath(root, installationID, generationID string) string {
	return filepath.Join(root, stagingLockPrefix+installationID+"-"+generationID+stagingLockSuffix)
}

func parseStagingEntry(name string, entryType fs.FileMode) (stagingKind, string, string, bool) {
	if entryType&fs.ModeSymlink != 0 {
		return 0, "", "", false
	}
	switch {
	case strings.HasPrefix(name, stagingInstallPrefix):
		if !entryType.IsDir() {
			return 0, "", "", false
		}
		installID, genID, ok := parseBoundStagingSuffix(strings.TrimPrefix(name, stagingInstallPrefix))
		if !ok {
			return 0, "", "", false
		}
		return stagingKindInstall, installID, genID, true
	case strings.HasPrefix(name, stagingArchivePrefix):
		if !entryType.IsRegular() {
			return 0, "", "", false
		}
		installID, genID, ok := parseBoundStagingSuffix(strings.TrimPrefix(name, stagingArchivePrefix))
		if !ok {
			return 0, "", "", false
		}
		return stagingKindArchive, installID, genID, true
	case strings.HasPrefix(name, stagingLockPrefix) && strings.HasSuffix(name, stagingLockSuffix):
		if !entryType.IsRegular() {
			return 0, "", "", false
		}
		rest := strings.TrimSuffix(strings.TrimPrefix(name, stagingLockPrefix), stagingLockSuffix)
		if len(rest) != 2*stagingIDHexLen+1 || rest[stagingIDHexLen] != '-' {
			return 0, "", "", false
		}
		installID := rest[:stagingIDHexLen]
		genID := rest[stagingIDHexLen+1:]
		if !isLowerHexID(installID) || !isLowerHexID(genID) {
			return 0, "", "", false
		}
		return stagingKindLock, installID, genID, true
	default:
		return 0, "", "", false
	}
}

func parseBoundStagingSuffix(rest string) (string, string, bool) {
	minLen := 2*stagingIDHexLen + 3
	if len(rest) < minLen || rest[stagingIDHexLen] != '-' || rest[2*stagingIDHexLen+1] != '-' {
		return "", "", false
	}
	installID := rest[:stagingIDHexLen]
	genID := rest[stagingIDHexLen+1 : 2*stagingIDHexLen+1]
	if !isLowerHexID(installID) || !isLowerHexID(genID) {
		return "", "", false
	}
	return installID, genID, true
}

func isLowerHexID(s string) bool {
	if len(s) != stagingIDHexLen {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func (a *WorkerArtifacts) ReclaimStaging(ctx context.Context) (StagingReclaimReport, error) {
	if a == nil {
		return StagingReclaimReport{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return StagingReclaimReport{}, err
	}
	if !a.reclaimMu.TryLock() {
		return StagingReclaimReport{}, nil
	}
	defer a.reclaimMu.Unlock()

	if a.stageScan == nil {
		dir, err := os.Open(a.root)
		if errors.Is(err, os.ErrNotExist) {
			return StagingReclaimReport{Complete: true}, nil
		}
		if err != nil {
			return StagingReclaimReport{}, fmt.Errorf("open worker artifact cache: %w", err)
		}
		a.stageScan = dir
		a.resetStagePassTracking()
	}

	scanBudget := a.stageScanBudget
	if scanBudget <= 0 {
		scanBudget = defaultStagingScanBudget
	}
	reclaimBudget := a.stageReclaimBudget
	if reclaimBudget <= 0 {
		reclaimBudget = defaultStagingReclaimBudget
	}

	var report StagingReclaimReport
	var errs []error
	for report.ScannedEntries < scanBudget && report.ReclaimedItems < reclaimBudget {
		if err := ctx.Err(); err != nil {
			return report, errors.Join(append(errs, err)...)
		}
		entries, err := a.stageScan.ReadDir(1)
		if errors.Is(err, io.EOF) {
			errs = append(errs, a.cleanupPassStaleLocks())
			errs = append(errs, a.closeStageScanLocked())
			report.Complete = true
			return report, errors.Join(errs...)
		}
		if err != nil {
			errs = append(errs, err, a.closeStageScanLocked())
			return report, errors.Join(errs...)
		}
		entry := entries[0]
		report.ScannedEntries++
		kind, installID, genID, ok := parseStagingEntry(entry.Name(), entry.Type())
		if !ok {
			continue
		}
		if installID != a.installationID {
			report.SkippedForeign++
			continue
		}
		if genID == a.generationID {
			report.SkippedActive++
			continue
		}
		entryPath := filepath.Join(a.root, entry.Name())
		if kind == stagingKindLock {
			inspection, inspectErr := instancelock.Inspect(entryPath)
			if inspectErr != nil {
				errs = append(errs, inspectErr)
				continue
			}
			if inspection.Status == instancelock.StatusHeld {
				report.SkippedActive++
				continue
			}
			if inspection.Status == instancelock.StatusMissing {
				continue
			}
			if len(a.passStaleLockGens) < maxTrackedPassLockCandidates {
				a.passStaleLockGens[genID] = entryPath
			}
			continue
		}

		reclaimedBytes, active, foreign, reclaimErr := a.reclaimBoundStage(entryPath, kind, genID)
		if active {
			report.SkippedActive++
			a.markPassRemainingGen(genID)
			continue
		}
		if foreign {
			report.SkippedForeign++
			a.markPassRemainingGen(genID)
			continue
		}
		if reclaimErr != nil {
			a.markPassRemainingGen(genID)
			errs = append(errs, reclaimErr)
			continue
		}
		if reclaimedBytes >= 0 {
			report.ReclaimedItems++
			report.ReclaimedBytes += reclaimedBytes
		}
	}
	return report, errors.Join(errs...)
}

func (a *WorkerArtifacts) reclaimBoundStage(entryPath string, kind stagingKind, genID string) (int64, bool, bool, error) {
	lockPath := stagingLockPath(a.root, a.installationID, genID)
	lockInfo, err := os.Lstat(lockPath)
	if err != nil || !lockInfo.Mode().IsRegular() {
		return -1, false, true, nil
	}
	inspection, err := instancelock.Inspect(lockPath)
	if err != nil {
		return -1, false, false, err
	}
	switch inspection.Status {
	case instancelock.StatusHeld:
		return -1, true, false, nil
	case instancelock.StatusMissing:
		return -1, false, true, nil
	}
	lock, err := instancelock.Acquire(lockPath)
	if errors.Is(err, instancelock.ErrHeld) {
		return -1, true, false, nil
	}
	if err != nil {
		return -1, false, false, err
	}
	defer func() {
		discardUpdateError(lock.Close())
	}()

	info, err := os.Lstat(entryPath)
	if errors.Is(err, os.ErrNotExist) {
		return -1, false, false, nil
	}
	if err != nil {
		return -1, false, false, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return -1, false, true, nil
	}
	switch kind {
	case stagingKindArchive:
		if !info.Mode().IsRegular() {
			return -1, false, true, nil
		}
		size := info.Size()
		if err := os.Remove(entryPath); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return -1, false, false, nil
			}
			return -1, false, false, err
		}
		return size, false, false, nil
	case stagingKindInstall:
		if !info.IsDir() {
			return -1, false, true, nil
		}
		size, err := stagingDirBytes(entryPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return -1, false, false, nil
			}
			return -1, false, false, err
		}
		if err := os.RemoveAll(entryPath); err != nil {
			return -1, false, false, err
		}
		return size, false, false, nil
	default:
		return -1, false, true, nil
	}
}

func stagingDirBytes(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.Type()&fs.ModeSymlink != 0 || !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		total += info.Size()
		return nil
	})
	return total, err
}

func (a *WorkerArtifacts) cleanupPassStaleLocks() error {
	if a.passRemainingOverflow || len(a.passStaleLockGens) == 0 {
		return nil
	}
	var errs []error
	for genID, lockPath := range a.passStaleLockGens {
		if _, remaining := a.passRemainingStageGens[genID]; remaining {
			continue
		}
		info, err := os.Lstat(lockPath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		inspection, err := instancelock.Inspect(lockPath)
		if err != nil || inspection.Status == instancelock.StatusHeld || inspection.Status == instancelock.StatusMissing {
			continue
		}
		if err := os.Remove(lockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (a *WorkerArtifacts) markPassRemainingGen(genID string) {
	if a.passRemainingOverflow {
		return
	}
	if len(a.passRemainingStageGens) >= maxTrackedPassRemainingGens {
		a.passRemainingOverflow = true
		return
	}
	a.passRemainingStageGens[genID] = struct{}{}
}

func (a *WorkerArtifacts) resetStagePassTracking() {
	a.passStaleLockGens = make(map[string]string)
	a.passRemainingStageGens = make(map[string]struct{})
	a.passRemainingOverflow = false
}

func (a *WorkerArtifacts) closeStageScanLocked() error {
	a.passStaleLockGens = nil
	a.passRemainingStageGens = nil
	a.passRemainingOverflow = false
	if a.stageScan == nil {
		return nil
	}
	err := a.stageScan.Close()
	a.stageScan = nil
	return err
}

func (a *WorkerArtifacts) Close() error {
	if a == nil {
		return nil
	}
	a.reclaimMu.Lock()
	defer a.reclaimMu.Unlock()
	return a.closeStageScanLocked()
}
