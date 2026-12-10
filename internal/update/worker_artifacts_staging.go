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
	controllerCachePrefix        = "controller-"
	defaultStagingScanBudget     = 32
	defaultStagingReclaimBudget  = 8
	maxTrackedPassLockCandidates = 32
	maxTrackedPassRemainingGens  = 128
)

type stageLockPassState struct {
	passStaleLockGens      map[string]string
	verifyStaleLockGens    map[string]string
	staleLockCursor        string
	passMaxTrackedGen      string
	passCandidateOverflow  bool
	passRemainingStageGens map[string]struct{}
	passRemainingOverflow  bool
}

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

func isControllerCacheDir(name string, entryType fs.FileMode) bool {
	if entryType&fs.ModeSymlink != 0 || !entryType.IsDir() {
		return false
	}
	if !strings.HasPrefix(name, controllerCachePrefix) {
		return false
	}
	rest := strings.TrimPrefix(name, controllerCachePrefix)
	if len(rest) == 0 {
		return false
	}
	for i := range len(rest) {
		if rest[i] < '0' || rest[i] > '9' {
			return false
		}
	}
	return true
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
		scanRoot := a.installationRoot
		if scanRoot == "" {
			scanRoot = a.root
		}
		dir, err := os.Open(scanRoot)
		if errors.Is(err, os.ErrNotExist) {
			return StagingReclaimReport{Complete: true}, nil
		}
		if err != nil {
			return StagingReclaimReport{}, fmt.Errorf("open worker artifact cache: %w", err)
		}
		a.stageScan = dir
		a.rootLockState.resetPass()
	}

	scanBudget := a.stageScanBudget
	if scanBudget <= 0 {
		scanBudget = defaultStagingScanBudget
	}
	reclaimBudget := a.stageReclaimBudget
	if reclaimBudget <= 0 {
		reclaimBudget = defaultStagingReclaimBudget
	}

	scanRoot := a.installationRoot
	if scanRoot == "" {
		scanRoot = a.root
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
		if a.stageSubdirScan != nil {
			entries, err := a.stageSubdirScan.ReadDir(1)
			if errors.Is(err, io.EOF) || errors.Is(err, os.ErrNotExist) {
				if !a.subdirLockState.passRemainingOverflow {
					errs = append(errs, a.cleanupPassStaleLocks(&a.subdirLockState))
				}
				errs = append(errs, a.closeStageSubdirScanLocked())
				continue
			}
			if err != nil {
				errs = append(errs, err, a.closeStageSubdirScanLocked())
				continue
			}
			entry := entries[0]
			report.ScannedEntries++
			if err := a.processStagingDirEntry(ctx, a.stageSubdirPath, &a.subdirLockState, entry, &report, scanBudget); err != nil {
				errs = append(errs, err)
				if ctx.Err() != nil {
					return report, errors.Join(errs...)
				}
			}
			continue
		}
		entries, err := a.stageScan.ReadDir(1)
		if errors.Is(err, io.EOF) {
			errs = append(errs, a.cleanupPassStaleLocks(&a.rootLockState))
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
		if isControllerCacheDir(entry.Name(), entry.Type()) {
			if err := a.openControllerSubdirLocked(filepath.Join(scanRoot, entry.Name())); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if err := a.processStagingDirEntry(ctx, scanRoot, &a.rootLockState, entry, &report, scanBudget); err != nil {
			errs = append(errs, err)
			if ctx.Err() != nil {
				return report, errors.Join(errs...)
			}
		}
	}
	return report, errors.Join(errs...)
}

func (a *WorkerArtifacts) openControllerSubdirLocked(subdirPath string) error {
	info, err := os.Lstat(subdirPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return nil
	}
	dir, err := os.Open(subdirPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	a.stageSubdirScan = dir
	a.stageSubdirPath = subdirPath
	a.subdirLockState.resetAll()
	a.subdirLockState.resetPass()
	return nil
}

func (a *WorkerArtifacts) processStagingDirEntry(ctx context.Context, stageDir string, lockState *stageLockPassState, entry os.DirEntry, report *StagingReclaimReport, scanBudget int) error {
	kind, installID, genID, ok := parseStagingEntry(entry.Name(), entry.Type())
	if !ok {
		return nil
	}
	if installID != a.installationID {
		report.SkippedForeign++
		return nil
	}
	entryPath := filepath.Join(stageDir, entry.Name())
	if kind == stagingKindLock {
		inspection, inspectErr := instancelock.Inspect(entryPath)
		if inspectErr != nil {
			return inspectErr
		}
		if inspection.Status == instancelock.StatusHeld {
			report.SkippedActive++
			lockState.disqualifyLockCandidate(genID)
			return nil
		}
		if inspection.Status == instancelock.StatusMissing {
			return nil
		}
		lockState.trackPassStaleLockCandidate(genID, entryPath)
		return nil
	}

	if kind == stagingKindArchive {
		reclaimedBytes, active, foreign, lockMissing, reclaimErr := a.reclaimBoundArchive(stageDir, entryPath, genID)
		if active {
			report.SkippedActive++
			lockState.markPassRemainingGen(genID)
			return nil
		}
		if foreign {
			report.SkippedForeign++
			if lockMissing {
				lockState.disqualifyLockCandidate(genID)
			} else {
				lockState.markPassRemainingGen(genID)
			}
			return nil
		}
		if reclaimErr != nil {
			lockState.markPassRemainingGen(genID)
			return reclaimErr
		}
		if reclaimedBytes >= 0 {
			report.ReclaimedItems++
			report.ReclaimedBytes += reclaimedBytes
		}
		return nil
	}

	if kind == stagingKindInstall {
		return a.startInstallStageReclaim(ctx, stageDir, entryPath, genID, lockState, report, scanBudget)
	}
	return nil
}

func (a *WorkerArtifacts) activeLockState() *stageLockPassState {
	if a.stageSubdirScan != nil {
		return &a.subdirLockState
	}
	return &a.rootLockState
}

func (a *WorkerArtifacts) acquireExistingStageLock(stageDir, genID string) (*instancelock.Lock, bool, bool, error) {
	lockPath := stagingLockPath(stageDir, a.installationID, genID)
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

func (a *WorkerArtifacts) reclaimBoundArchive(stageDir, entryPath, genID string) (int64, bool, bool, bool, error) {
	lock, active, foreign, err := a.acquireExistingStageLock(stageDir, genID)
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

func (a *WorkerArtifacts) startInstallStageReclaim(ctx context.Context, stageDir, entryPath, genID string, lockState *stageLockPassState, report *StagingReclaimReport, scanBudget int) error {
	lock, active, foreign, err := a.acquireExistingStageLock(stageDir, genID)
	if active {
		report.SkippedActive++
		lockState.markPassRemainingGen(genID)
		return nil
	}
	if foreign {
		report.SkippedForeign++
		lockState.disqualifyLockCandidate(genID)
		return nil
	}
	if err != nil {
		lockState.markPassRemainingGen(genID)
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
		lockState.markPassRemainingGen(genID)
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		report.SkippedForeign++
		lockState.markPassRemainingGen(genID)
		return nil
	}
	dir, err := os.Open(entryPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		lockState.markPassRemainingGen(genID)
		return err
	}
	a.stageChildScan = dir
	a.stageChildDir = stageDir
	a.stageChildPath = entryPath
	a.stageChildGenID = genID
	a.stageChildUnexpected = false
	return a.reclaimInstallStageStepLocked(ctx, lockState, report, scanBudget)
}

func (a *WorkerArtifacts) resumeInstallStageStep(ctx context.Context, report *StagingReclaimReport, scanBudget int) error {
	stageDir := a.stageChildDir
	genID := a.stageChildGenID
	lockState := a.activeLockState()
	lock, active, foreign, err := a.acquireExistingStageLock(stageDir, genID)
	if active {
		closeErr := a.closeStageChildScanLocked()
		report.SkippedActive++
		lockState.markPassRemainingGen(genID)
		return closeErr
	}
	if foreign {
		closeErr := a.closeStageChildScanLocked()
		report.SkippedForeign++
		lockState.disqualifyLockCandidate(genID)
		return closeErr
	}
	if err != nil {
		closeErr := a.closeStageChildScanLocked()
		lockState.markPassRemainingGen(genID)
		return errors.Join(err, closeErr)
	}
	defer func() {
		discardUpdateError(lock.Close())
	}()
	return a.reclaimInstallStageStepLocked(ctx, lockState, report, scanBudget)
}

func (a *WorkerArtifacts) reclaimInstallStageStepLocked(ctx context.Context, lockState *stageLockPassState, report *StagingReclaimReport, scanBudget int) error {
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
				lockState.markPassRemainingGen(genID)
				return closeErr
			}
			if err := ctx.Err(); err != nil {
				lockState.markPassRemainingGen(genID)
				return errors.Join(closeErr, err)
			}
			if err := os.Remove(stagePath); err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return closeErr
				}
				lockState.markPassRemainingGen(genID)
				return errors.Join(closeErr, err)
			}
			report.ReclaimedItems++
			return closeErr
		}
		if err != nil {
			genID := a.stageChildGenID
			closeErr := a.closeStageChildScanLocked()
			lockState.markPassRemainingGen(genID)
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

func (a *WorkerArtifacts) cleanupPassStaleLocks(state *stageLockPassState) error {
	var errs []error
	if len(state.verifyStaleLockGens) > 0 {
		errs = append(errs, a.retireStaleLockBatch(state.verifyStaleLockGens))
		state.verifyStaleLockGens = nil
	}
	if !state.passRemainingOverflow {
		state.staleLockCursor = ""
		if len(state.passStaleLockGens) > 0 {
			for genID := range state.passRemainingStageGens {
				delete(state.passStaleLockGens, genID)
			}
			errs = append(errs, a.retireStaleLockBatch(state.passStaleLockGens))
		}
		return errors.Join(errs...)
	}
	if len(state.passStaleLockGens) == 0 {
		if state.passCandidateOverflow && state.passMaxTrackedGen > state.staleLockCursor {
			state.staleLockCursor = state.passMaxTrackedGen
		} else {
			state.staleLockCursor = ""
		}
		return errors.Join(errs...)
	}
	nextVerify := make(map[string]string, len(state.passStaleLockGens))
	maxGen := state.passMaxTrackedGen
	for genID, lockPath := range state.passStaleLockGens {
		if _, remaining := state.passRemainingStageGens[genID]; remaining {
			continue
		}
		nextVerify[genID] = lockPath
		if genID > maxGen {
			maxGen = genID
		}
	}
	if len(nextVerify) == 0 {
		if state.passCandidateOverflow && maxGen > state.staleLockCursor {
			state.staleLockCursor = maxGen
		} else {
			state.staleLockCursor = ""
		}
		return errors.Join(errs...)
	}
	state.verifyStaleLockGens = nextVerify
	if state.passCandidateOverflow && maxGen > state.staleLockCursor {
		state.staleLockCursor = maxGen
	} else {
		state.staleLockCursor = ""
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

func (s *stageLockPassState) trackPassStaleLockCandidate(genID, lockPath string) {
	if _, verifying := s.verifyStaleLockGens[genID]; verifying {
		return
	}
	if _, remaining := s.passRemainingStageGens[genID]; remaining {
		return
	}
	if s.staleLockCursor != "" && genID <= s.staleLockCursor {
		return
	}
	if len(s.passStaleLockGens) < maxTrackedPassLockCandidates {
		s.passStaleLockGens[genID] = lockPath
		if genID > s.passMaxTrackedGen {
			s.passMaxTrackedGen = genID
		}
		return
	}
	s.passCandidateOverflow = true
	maxGen := ""
	for candidate := range s.passStaleLockGens {
		if candidate > maxGen {
			maxGen = candidate
		}
	}
	if maxGen != "" && genID < maxGen {
		delete(s.passStaleLockGens, maxGen)
		s.passStaleLockGens[genID] = lockPath
		s.passMaxTrackedGen = ""
		for candidate := range s.passStaleLockGens {
			if candidate > s.passMaxTrackedGen {
				s.passMaxTrackedGen = candidate
			}
		}
	}
}

func (s *stageLockPassState) disqualifyLockCandidate(genID string) {
	delete(s.passStaleLockGens, genID)
	delete(s.verifyStaleLockGens, genID)
}

func (s *stageLockPassState) markPassRemainingGen(genID string) {
	s.disqualifyLockCandidate(genID)
	if s.passRemainingOverflow {
		return
	}
	if len(s.passRemainingStageGens) >= maxTrackedPassRemainingGens {
		s.passRemainingOverflow = true
		return
	}
	s.passRemainingStageGens[genID] = struct{}{}
}

func (s *stageLockPassState) resetPass() {
	s.passStaleLockGens = make(map[string]string)
	s.passRemainingStageGens = make(map[string]struct{})
	s.passRemainingOverflow = false
	s.passMaxTrackedGen = ""
	s.passCandidateOverflow = false
}

func (s *stageLockPassState) clearPass() {
	s.passStaleLockGens = nil
	s.passRemainingStageGens = nil
	s.passRemainingOverflow = false
	s.passMaxTrackedGen = ""
	s.passCandidateOverflow = false
}

func (s *stageLockPassState) resetAll() {
	s.clearPass()
	s.verifyStaleLockGens = nil
	s.staleLockCursor = ""
}

func (a *WorkerArtifacts) closeStageChildScanLocked() error {
	a.stageChildDir = ""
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

func (a *WorkerArtifacts) closeStageSubdirScanLocked() error {
	a.stageSubdirPath = ""
	a.subdirLockState.resetAll()
	if a.stageSubdirScan == nil {
		return nil
	}
	err := a.stageSubdirScan.Close()
	a.stageSubdirScan = nil
	return err
}

func (a *WorkerArtifacts) closeStageScanLocked(preserveVerify bool) error {
	a.rootLockState.clearPass()
	if !preserveVerify {
		a.rootLockState.resetAll()
	}
	childErr := a.closeStageChildScanLocked()
	subdirErr := a.closeStageSubdirScanLocked()
	if a.stageScan == nil {
		return errors.Join(childErr, subdirErr)
	}
	err := a.stageScan.Close()
	a.stageScan = nil
	return errors.Join(childErr, subdirErr, err)
}

func (a *WorkerArtifacts) Close() error {
	if a == nil {
		return nil
	}
	a.reclaimMu.Lock()
	defer a.reclaimMu.Unlock()
	return a.closeStageScanLocked(false)
}
