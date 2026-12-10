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
	"runtime"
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

func acquireStageLock(root, installationID string) (string, *instancelock.Lock, string, error) {
	for range 2 {
		genID, err := newStagingGenerationID()
		if err != nil {
			return "", nil, "", err
		}
		lockPath := stagingLockPath(root, installationID, genID)
		lock, err := instancelock.Acquire(lockPath)
		if err != nil {
			return "", nil, "", fmt.Errorf("acquire worker staging lock: %w", err)
		}
		_, statErr := os.Lstat(lockPath)
		if statErr == nil {
			return genID, lock, lockPath, nil
		}
		discardUpdateError(lock.Close())
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		return "", nil, "", fmt.Errorf("verify worker staging lock: %w", statErr)
	}
	return "", nil, "", errors.New("acquire worker staging lock: lock path was removed during acquisition")
}

func retireStageLock(lock *instancelock.Lock, lockPath string) error {
	if lock == nil {
		return nil
	}
	if runtime.GOOS == "windows" {
		closeErr := lock.Close()
		removeErr := os.Remove(lockPath)
		if errors.Is(removeErr, os.ErrNotExist) {
			removeErr = nil
		}
		return errors.Join(closeErr, removeErr)
	}
	removeErr := os.Remove(lockPath)
	if errors.Is(removeErr, os.ErrNotExist) {
		removeErr = nil
	}
	closeErr := lock.Close()
	return errors.Join(removeErr, closeErr)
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

func isKnownInstallStageFile(name string) bool {
	return name == projectName ||
		name == windowsExecutableName ||
		strings.HasPrefix(name, "."+projectName+".update-") ||
		strings.HasPrefix(name, "."+windowsExecutableName+".update-")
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
		if a.stageChildScan != nil {
			if err := a.resumeInstallStageStep(ctx, &report, scanBudget); err != nil {
				errs = append(errs, err)
				if ctx.Err() != nil {
					return report, errors.Join(errs...)
				}
			}
			continue
		}
		entries, err := a.stageScan.ReadDir(1)
		if errors.Is(err, io.EOF) {
			errs = append(errs, a.cleanupPassStaleLocks())
			errs = append(errs, a.closeStageScanLocked(true))
			report.Complete = true
			return report, errors.Join(errs...)
		}
		if err != nil {
			errs = append(errs, err, a.closeStageScanLocked(false))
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
		entryPath := filepath.Join(a.root, entry.Name())
		if kind == stagingKindLock {
			inspection, inspectErr := instancelock.Inspect(entryPath)
			if inspectErr != nil {
				errs = append(errs, inspectErr)
				continue
			}
			if inspection.Status == instancelock.StatusHeld {
				report.SkippedActive++
				a.disqualifyLockCandidate(genID)
				continue
			}
			if inspection.Status == instancelock.StatusMissing {
				continue
			}
			a.trackPassStaleLockCandidate(genID, entryPath)
			continue
		}

		if kind == stagingKindArchive {
			reclaimedBytes, active, foreign, lockMissing, reclaimErr := a.reclaimBoundArchive(entryPath, genID)
			if active {
				report.SkippedActive++
				a.markPassRemainingGen(genID)
				continue
			}
			if foreign {
				report.SkippedForeign++
				if lockMissing {
					a.disqualifyLockCandidate(genID)
				} else {
					a.markPassRemainingGen(genID)
				}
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
			continue
		}

		if kind == stagingKindInstall {
			if err := a.startInstallStageReclaim(ctx, entryPath, genID, &report, scanBudget); err != nil {
				errs = append(errs, err)
				if ctx.Err() != nil {
					return report, errors.Join(errs...)
				}
			}
		}
	}
	return report, errors.Join(errs...)
}

func (a *WorkerArtifacts) acquireExistingStageLock(genID string) (*instancelock.Lock, bool, bool, error) {
	lockPath := stagingLockPath(a.root, a.installationID, genID)
	lockInfo, err := os.Lstat(lockPath)
	if err != nil || !lockInfo.Mode().IsRegular() {
		return nil, false, true, nil
	}
	inspection, err := instancelock.Inspect(lockPath)
	if err != nil {
		return nil, false, false, err
	}
	switch inspection.Status {
	case instancelock.StatusHeld:
		return nil, true, false, nil
	case instancelock.StatusMissing:
		return nil, false, true, nil
	}
	lock, err := instancelock.Acquire(lockPath)
	if errors.Is(err, instancelock.ErrHeld) {
		return nil, true, false, nil
	}
	if err != nil {
		return nil, false, false, err
	}
	return lock, false, false, nil
}

func (a *WorkerArtifacts) reclaimBoundArchive(entryPath, genID string) (int64, bool, bool, bool, error) {
	lock, active, foreign, err := a.acquireExistingStageLock(genID)
	if active || foreign || err != nil {
		return -1, active, foreign, foreign, err
	}
	defer func() {
		discardUpdateError(lock.Close())
	}()

	info, err := os.Lstat(entryPath)
	if errors.Is(err, os.ErrNotExist) {
		return -1, false, false, false, nil
	}
	if err != nil {
		return -1, false, false, false, err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return -1, false, true, false, nil
	}
	size := info.Size()
	if err := os.Remove(entryPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return -1, false, false, false, nil
		}
		return -1, false, false, false, err
	}
	return size, false, false, false, nil
}

func (a *WorkerArtifacts) startInstallStageReclaim(ctx context.Context, entryPath, genID string, report *StagingReclaimReport, scanBudget int) error {
	lock, active, foreign, err := a.acquireExistingStageLock(genID)
	if active {
		report.SkippedActive++
		a.markPassRemainingGen(genID)
		return nil
	}
	if foreign {
		report.SkippedForeign++
		a.disqualifyLockCandidate(genID)
		return nil
	}
	if err != nil {
		a.markPassRemainingGen(genID)
		return err
	}
	defer func() {
		discardUpdateError(lock.Close())
	}()

	info, err := os.Lstat(entryPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		a.markPassRemainingGen(genID)
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		report.SkippedForeign++
		a.markPassRemainingGen(genID)
		return nil
	}
	dir, err := os.Open(entryPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		a.markPassRemainingGen(genID)
		return err
	}
	a.stageChildScan = dir
	a.stageChildPath = entryPath
	a.stageChildGenID = genID
	a.stageChildUnexpected = false
	return a.reclaimInstallStageStepLocked(ctx, report, scanBudget)
}

func (a *WorkerArtifacts) resumeInstallStageStep(ctx context.Context, report *StagingReclaimReport, scanBudget int) error {
	genID := a.stageChildGenID
	lock, active, foreign, err := a.acquireExistingStageLock(genID)
	if active {
		closeErr := a.closeStageChildScanLocked()
		report.SkippedActive++
		a.markPassRemainingGen(genID)
		return closeErr
	}
	if foreign {
		closeErr := a.closeStageChildScanLocked()
		report.SkippedForeign++
		a.disqualifyLockCandidate(genID)
		return closeErr
	}
	if err != nil {
		closeErr := a.closeStageChildScanLocked()
		a.markPassRemainingGen(genID)
		return errors.Join(err, closeErr)
	}
	defer func() {
		discardUpdateError(lock.Close())
	}()
	return a.reclaimInstallStageStepLocked(ctx, report, scanBudget)
}

func (a *WorkerArtifacts) reclaimInstallStageStepLocked(ctx context.Context, report *StagingReclaimReport, scanBudget int) error {
	for report.ScannedEntries < scanBudget {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := a.stageChildScan.ReadDir(1)
		if errors.Is(err, io.EOF) {
			stagePath := a.stageChildPath
			genID := a.stageChildGenID
			unexpected := a.stageChildUnexpected
			closeErr := a.closeStageChildScanLocked()
			if unexpected {
				report.SkippedForeign++
				a.markPassRemainingGen(genID)
				return closeErr
			}
			if err := ctx.Err(); err != nil {
				a.markPassRemainingGen(genID)
				return errors.Join(closeErr, err)
			}
			if err := os.Remove(stagePath); err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return closeErr
				}
				a.markPassRemainingGen(genID)
				return errors.Join(closeErr, err)
			}
			report.ReclaimedItems++
			return closeErr
		}
		if err != nil {
			genID := a.stageChildGenID
			closeErr := a.closeStageChildScanLocked()
			a.markPassRemainingGen(genID)
			return errors.Join(err, closeErr)
		}
		entry := entries[0]
		report.ScannedEntries++
		name := entry.Name()
		if entry.Type()&fs.ModeSymlink != 0 || !entry.Type().IsRegular() || !isKnownInstallStageFile(name) {
			a.stageChildUnexpected = true
			continue
		}
		childPath := filepath.Join(a.stageChildPath, name)
		info, err := os.Lstat(childPath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			a.stageChildUnexpected = true
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular() {
			a.stageChildUnexpected = true
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.Remove(childPath); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			a.stageChildUnexpected = true
			return err
		}
		report.ReclaimedBytes += info.Size()
	}
	return nil
}

func (a *WorkerArtifacts) cleanupPassStaleLocks() error {
	var errs []error
	if len(a.verifyStaleLockGens) > 0 {
		errs = append(errs, a.retireStaleLockBatch(a.verifyStaleLockGens))
		a.verifyStaleLockGens = nil
	}
	if !a.passRemainingOverflow {
		a.staleLockCursor = ""
		if len(a.passStaleLockGens) > 0 {
			for genID := range a.passRemainingStageGens {
				delete(a.passStaleLockGens, genID)
			}
			errs = append(errs, a.retireStaleLockBatch(a.passStaleLockGens))
		}
		return errors.Join(errs...)
	}
	if len(a.passStaleLockGens) == 0 {
		if a.passCandidateOverflow && a.passMaxTrackedGen > a.staleLockCursor {
			a.staleLockCursor = a.passMaxTrackedGen
		} else {
			a.staleLockCursor = ""
		}
		return errors.Join(errs...)
	}
	nextVerify := make(map[string]string, len(a.passStaleLockGens))
	maxGen := a.passMaxTrackedGen
	for genID, lockPath := range a.passStaleLockGens {
		if _, remaining := a.passRemainingStageGens[genID]; remaining {
			continue
		}
		nextVerify[genID] = lockPath
		if genID > maxGen {
			maxGen = genID
		}
	}
	if len(nextVerify) == 0 {
		if a.passCandidateOverflow && maxGen > a.staleLockCursor {
			a.staleLockCursor = maxGen
		} else {
			a.staleLockCursor = ""
		}
		return errors.Join(errs...)
	}
	a.verifyStaleLockGens = nextVerify
	if a.passCandidateOverflow && maxGen > a.staleLockCursor {
		a.staleLockCursor = maxGen
	} else {
		a.staleLockCursor = ""
	}
	return errors.Join(errs...)
}

func (a *WorkerArtifacts) retireStaleLockBatch(candidates map[string]string) error {
	var errs []error
	for _, lockPath := range candidates {
		info, err := os.Lstat(lockPath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if a.beforeStaleLockRemove != nil {
			a.beforeStaleLockRemove(lockPath)
		}
		lock, err := instancelock.Acquire(lockPath)
		if errors.Is(err, instancelock.ErrHeld) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := retireStageLock(lock, lockPath); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (a *WorkerArtifacts) trackPassStaleLockCandidate(genID, lockPath string) {
	if _, verifying := a.verifyStaleLockGens[genID]; verifying {
		return
	}
	if _, remaining := a.passRemainingStageGens[genID]; remaining {
		return
	}
	if a.staleLockCursor != "" && genID <= a.staleLockCursor {
		return
	}
	if len(a.passStaleLockGens) < maxTrackedPassLockCandidates {
		a.passStaleLockGens[genID] = lockPath
		if genID > a.passMaxTrackedGen {
			a.passMaxTrackedGen = genID
		}
		return
	}
	a.passCandidateOverflow = true
	maxGen := ""
	for candidate := range a.passStaleLockGens {
		if candidate > maxGen {
			maxGen = candidate
		}
	}
	if maxGen != "" && genID < maxGen {
		delete(a.passStaleLockGens, maxGen)
		a.passStaleLockGens[genID] = lockPath
		a.passMaxTrackedGen = ""
		for candidate := range a.passStaleLockGens {
			if candidate > a.passMaxTrackedGen {
				a.passMaxTrackedGen = candidate
			}
		}
	}
}

func (a *WorkerArtifacts) disqualifyLockCandidate(genID string) {
	delete(a.passStaleLockGens, genID)
	delete(a.verifyStaleLockGens, genID)
}

func (a *WorkerArtifacts) markPassRemainingGen(genID string) {
	a.disqualifyLockCandidate(genID)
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
	a.passMaxTrackedGen = ""
	a.passCandidateOverflow = false
}

func (a *WorkerArtifacts) closeStageChildScanLocked() error {
	a.stageChildPath = ""
	a.stageChildGenID = ""
	a.stageChildUnexpected = false
	if a.stageChildScan == nil {
		return nil
	}
	err := a.stageChildScan.Close()
	a.stageChildScan = nil
	return err
}

func (a *WorkerArtifacts) closeStageScanLocked(preserveVerify bool) error {
	a.passStaleLockGens = nil
	a.passRemainingStageGens = nil
	a.passRemainingOverflow = false
	a.passMaxTrackedGen = ""
	a.passCandidateOverflow = false
	if !preserveVerify {
		a.verifyStaleLockGens = nil
		a.staleLockCursor = ""
	}
	childErr := a.closeStageChildScanLocked()
	if a.stageScan == nil {
		return childErr
	}
	err := a.stageScan.Close()
	a.stageScan = nil
	return errors.Join(childErr, err)
}

func (a *WorkerArtifacts) Close() error {
	if a == nil {
		return nil
	}
	a.reclaimMu.Lock()
	defer a.reclaimMu.Unlock()
	return a.closeStageScanLocked(false)
}
