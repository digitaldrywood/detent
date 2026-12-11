package update

import (
	"bytes"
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
	stagingArchiveDigestHexLen   = sha256.Size * 2
	stagingInstallPrefix         = ".install-"
	stagingArchivePrefix         = ".archive-"
	stagingLockPrefix            = ".stage-"
	stagingLockSuffix            = ".lock"
	stageBindingFileName         = ".detent-stage-owner"
	maxStageBindingBytes         = 512
	controllerCachePrefix        = "controller-"
	defaultStagingScanBudget     = 32
	defaultStagingReclaimBudget  = 8
	maxTrackedPassLockCandidates = 32
	maxTrackedPassRemainingGens  = 128
	maxTrackedSubdirVerifyStates = 16
)

type stageLockVerifyState struct {
	verifyStaleLockGens map[string]string
	staleLockCursor     string
}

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

func stagingArchiveNamePrefix(installationID, generationID, archiveDigest string) string {
	return stagingArchivePrefix + installationID + "-" + generationID + "-" + archiveDigest + "-"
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

func expectedInstallStageBinding(installationID, generationID, stageName string) []byte {
	return []byte("installation_id=" + installationID + "\ngeneration_id=" + generationID + "\nstage_name=" + stageName + "\n")
}

func writeInstallStageBinding(stageDir, installationID, generationID string) error {
	stageName := filepath.Base(stageDir)
	content := expectedInstallStageBinding(installationID, generationID, stageName)
	bindingPath := filepath.Join(stageDir, stageBindingFileName)
	file, err := os.OpenFile(bindingPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.Write(content); err != nil {
		return errors.Join(err, file.Close())
	}
	if err := file.Sync(); err != nil {
		return errors.Join(err, file.Close())
	}
	return file.Close()
}

func removeInstallStageBinding(dir string) error {
	err := os.Remove(filepath.Join(dir, stageBindingFileName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func verifyInstallStageBinding(stageRoot *os.Root, installationID, generationID, stageName string) (bool, error) {
	if stageRoot == nil {
		return false, nil
	}
	info, err := stageRoot.Lstat(stageBindingFileName)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false, nil
	}
	expected := expectedInstallStageBinding(installationID, generationID, stageName)
	if info.Size() != int64(len(expected)) || info.Size() > maxStageBindingBytes {
		return false, nil
	}
	file, err := stageRoot.Open(stageBindingFileName)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() {
		discardUpdateError(file.Close())
	}()
	fdInfo, err := file.Stat()
	if err != nil {
		return false, err
	}
	if !fdInfo.Mode().IsRegular() || !os.SameFile(info, fdInfo) {
		return false, nil
	}
	data, err := io.ReadAll(io.LimitReader(file, maxStageBindingBytes+1))
	if err != nil {
		return false, err
	}
	return bytes.Equal(data, expected), nil
}

func parseStagingEntry(name string, entryType fs.FileMode) (stagingKind, string, string, string, bool) {
	if entryType&fs.ModeSymlink != 0 {
		return 0, "", "", "", false
	}
	switch {
	case strings.HasPrefix(name, stagingInstallPrefix):
		if !entryType.IsDir() {
			return 0, "", "", "", false
		}
		installID, genID, ok := parseBoundStagingSuffix(strings.TrimPrefix(name, stagingInstallPrefix))
		if !ok {
			return 0, "", "", "", false
		}
		return stagingKindInstall, installID, genID, "", true
	case strings.HasPrefix(name, stagingArchivePrefix):
		if !entryType.IsRegular() {
			return 0, "", "", "", false
		}
		installID, genID, digest, ok := parseBoundArchiveStagingSuffix(strings.TrimPrefix(name, stagingArchivePrefix))
		if !ok {
			return 0, "", "", "", false
		}
		return stagingKindArchive, installID, genID, digest, true
	case strings.HasPrefix(name, stagingLockPrefix) && strings.HasSuffix(name, stagingLockSuffix):
		if !entryType.IsRegular() {
			return 0, "", "", "", false
		}
		rest := strings.TrimSuffix(strings.TrimPrefix(name, stagingLockPrefix), stagingLockSuffix)
		if len(rest) != 2*stagingIDHexLen+1 || rest[stagingIDHexLen] != '-' {
			return 0, "", "", "", false
		}
		installID := rest[:stagingIDHexLen]
		genID := rest[stagingIDHexLen+1:]
		if !isLowerHexID(installID) || !isLowerHexID(genID) {
			return 0, "", "", "", false
		}
		return stagingKindLock, installID, genID, "", true
	default:
		return 0, "", "", "", false
	}
}

func parseBoundArchiveStagingSuffix(rest string) (string, string, string, bool) {
	digestStart := 2*stagingIDHexLen + 2
	digestEnd := digestStart + stagingArchiveDigestHexLen
	minLen := digestEnd + 2
	if len(rest) < minLen ||
		rest[stagingIDHexLen] != '-' ||
		rest[2*stagingIDHexLen+1] != '-' ||
		rest[digestEnd] != '-' {
		return "", "", "", false
	}
	installID := rest[:stagingIDHexLen]
	genID := rest[stagingIDHexLen+1 : 2*stagingIDHexLen+1]
	digest := rest[digestStart:digestEnd]
	if !isLowerHexID(installID) || !isLowerHexID(genID) || !isLowerHexLen(digest, stagingArchiveDigestHexLen) {
		return "", "", "", false
	}
	return installID, genID, digest, true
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
	return isLowerHexLen(s, stagingIDHexLen)
}

func isLowerHexLen(s string, wantLen int) bool {
	if len(s) != wantLen {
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
		a.subdirSeenInScan = make(map[string]struct{})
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
			if errors.Is(err, io.EOF) {
				errs = append(errs, a.cleanupPassStaleLocks(&a.subdirLockState))
				a.saveSubdirVerifyStateLocked(a.stageSubdirPath)
				errs = append(errs, a.closeStageSubdirScanLocked())
				continue
			}
			if errors.Is(err, os.ErrNotExist) {
				delete(a.subdirVerifyState, a.stageSubdirPath)
				errs = append(errs, a.closeStageSubdirScanLocked())
				continue
			}
			if err != nil {
				delete(a.subdirVerifyState, a.stageSubdirPath)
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
	if saved, ok := a.subdirVerifyState[subdirPath]; ok {
		a.subdirLockState.verifyStaleLockGens = saved.verifyStaleLockGens
		a.subdirLockState.staleLockCursor = saved.staleLockCursor
		if a.subdirSeenInScan != nil {
			a.subdirSeenInScan[subdirPath] = struct{}{}
		}
	}
	a.subdirLockState.resetPass()
	return nil
}

func (a *WorkerArtifacts) saveSubdirVerifyStateLocked(subdirPath string) {
	if len(a.subdirLockState.verifyStaleLockGens) == 0 && a.subdirLockState.staleLockCursor == "" {
		delete(a.subdirVerifyState, subdirPath)
		return
	}
	if a.subdirVerifyState == nil {
		a.subdirVerifyState = make(map[string]stageLockVerifyState)
	}
	if _, exists := a.subdirVerifyState[subdirPath]; !exists && len(a.subdirVerifyState) >= maxTrackedSubdirVerifyStates {
		return
	}
	a.subdirVerifyState[subdirPath] = stageLockVerifyState{
		verifyStaleLockGens: a.subdirLockState.verifyStaleLockGens,
		staleLockCursor:     a.subdirLockState.staleLockCursor,
	}
	if a.subdirSeenInScan != nil {
		a.subdirSeenInScan[subdirPath] = struct{}{}
	}
}

func (a *WorkerArtifacts) processStagingDirEntry(ctx context.Context, stageDir string, lockState *stageLockPassState, entry os.DirEntry, report *StagingReclaimReport, scanBudget int) error {
	kind, installID, genID, archiveDigest, ok := parseStagingEntry(entry.Name(), entry.Type())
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
		reclaimedBytes, active, foreign, lockDisqualified, reclaimErr := a.reclaimBoundArchive(ctx, stageDir, entry.Name(), genID, archiveDigest)
		if active {
			report.SkippedActive++
			lockState.markPassRemainingGen(genID)
			return nil
		}
		if foreign {
			report.SkippedForeign++
			if reclaimErr != nil {
				lockState.markPassRemainingGen(genID)
				return reclaimErr
			}
			if lockDisqualified {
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
	if a.beforeStageLockAcquire != nil {
		a.beforeStageLockAcquire(lockPath)
	}
	lock, err := instancelock.AcquireExisting(lockPath)
	if errors.Is(err, instancelock.ErrHeld) {
		return nil, true, false, nil
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, instancelock.ErrIdentityChanged) {
		return nil, false, true, nil
	}
	if err != nil {
		return nil, false, false, err
	}
	return lock, false, false, nil
}

func verifyArchiveStageBinding(ctx context.Context, stageRoot *os.Root, entryName, expectedDigest string) (os.FileInfo, bool, bool, error) {
	if stageRoot == nil || !isLowerHexLen(expectedDigest, stagingArchiveDigestHexLen) {
		return nil, false, false, nil
	}
	lstatInfo, err := stageRoot.Lstat(entryName)
	if errors.Is(err, os.ErrNotExist) {
		return nil, true, false, nil
	}
	if err != nil {
		return nil, false, false, err
	}
	if lstatInfo.Mode()&fs.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return nil, false, false, nil
	}
	file, err := stageRoot.Open(entryName)
	if errors.Is(err, os.ErrNotExist) {
		return nil, true, false, nil
	}
	if err != nil {
		return nil, false, false, err
	}
	fdInfo, err := file.Stat()
	if err != nil {
		return nil, false, false, errors.Join(err, file.Close())
	}
	if !fdInfo.Mode().IsRegular() || !os.SameFile(lstatInfo, fdInfo) {
		discardUpdateError(file.Close())
		return nil, false, false, nil
	}
	hasher := sha256.New()
	buf := make([]byte, 32*1024)
	for {
		if err := ctx.Err(); err != nil {
			discardUpdateError(file.Close())
			return nil, false, false, err
		}
		n, readErr := file.Read(buf)
		if n > 0 {
			_, _ = hasher.Write(buf[:n])
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			discardUpdateError(file.Close())
			return nil, false, false, readErr
		}
	}
	if err := file.Close(); err != nil {
		return nil, false, false, err
	}
	if hex.EncodeToString(hasher.Sum(nil)) != expectedDigest {
		return nil, false, false, nil
	}
	return fdInfo, false, true, nil
}

func (a *WorkerArtifacts) reclaimBoundArchive(ctx context.Context, stageDir, entryName, genID, expectedDigest string) (int64, bool, bool, bool, error) {
	lock, active, foreign, err := a.acquireExistingStageLock(stageDir, genID)
	if active || foreign || err != nil {
		return -1, active, foreign, foreign, err
	}
	lockPath := stagingLockPath(stageDir, a.installationID, genID)
	defer func() {
		if lock != nil {
			discardUpdateError(lock.Close())
		}
	}()
	retireMismatchLock := func() error {
		if lock == nil {
			return nil
		}
		retireErr := retireStageLock(lock, lockPath)
		lock = nil
		return retireErr
	}

	stageRoot, err := os.OpenRoot(stageDir)
	if errors.Is(err, os.ErrNotExist) {
		return -1, false, false, false, nil
	}
	if err != nil {
		return -1, false, false, false, err
	}
	defer func() {
		discardUpdateError(stageRoot.Close())
	}()

	fdInfo, missing, bound, err := verifyArchiveStageBinding(ctx, stageRoot, entryName, expectedDigest)
	if missing {
		return -1, false, false, false, nil
	}
	if err != nil {
		return -1, false, false, false, err
	}
	if !bound {
		retireErr := retireMismatchLock()
		return -1, false, true, retireErr == nil, retireErr
	}

	curInfo, err := stageRoot.Lstat(entryName)
	if errors.Is(err, os.ErrNotExist) {
		return -1, false, false, false, nil
	}
	if err != nil {
		return -1, false, false, false, err
	}
	if curInfo.Mode()&fs.ModeSymlink != 0 || !curInfo.Mode().IsRegular() || !os.SameFile(fdInfo, curInfo) {
		retireErr := retireMismatchLock()
		return -1, false, true, retireErr == nil, retireErr
	}
	if err := ctx.Err(); err != nil {
		return -1, false, false, false, err
	}
	if err := stageRoot.Remove(entryName); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return -1, false, false, false, nil
		}
		return -1, false, false, false, err
	}
	return fdInfo.Size(), false, false, false, nil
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
	lockPath := stagingLockPath(stageDir, a.installationID, genID)
	defer func() {
		if lock != nil {
			discardUpdateError(lock.Close())
		}
	}()
	retireMismatchLock := func() error {
		if lock == nil {
			return nil
		}
		retireErr := retireStageLock(lock, lockPath)
		lock = nil
		return retireErr
	}

	lockInfo, err := lock.Stat()
	if err != nil {
		lockState.markPassRemainingGen(genID)
		return err
	}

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
	stageRoot, err := os.OpenRoot(entryPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		lockState.markPassRemainingGen(genID)
		return err
	}
	dir, err := stageRoot.Open(".")
	if err != nil {
		discardUpdateError(stageRoot.Close())
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		lockState.markPassRemainingGen(genID)
		return err
	}
	dirInfo, err := dir.Stat()
	if err != nil {
		discardUpdateError(dir.Close())
		discardUpdateError(stageRoot.Close())
		lockState.markPassRemainingGen(genID)
		return err
	}
	if !dirInfo.IsDir() || !os.SameFile(info, dirInfo) {
		discardUpdateError(dir.Close())
		discardUpdateError(stageRoot.Close())
		retireErr := retireMismatchLock()
		report.SkippedForeign++
		if retireErr != nil {
			lockState.markPassRemainingGen(genID)
			return retireErr
		}
		lockState.disqualifyLockCandidate(genID)
		return nil
	}
	bound, err := verifyInstallStageBinding(stageRoot, a.installationID, genID, filepath.Base(entryPath))
	if err != nil {
		discardUpdateError(dir.Close())
		discardUpdateError(stageRoot.Close())
		lockState.markPassRemainingGen(genID)
		return err
	}
	if !bound {
		discardUpdateError(dir.Close())
		discardUpdateError(stageRoot.Close())
		retireErr := retireMismatchLock()
		report.SkippedForeign++
		if retireErr != nil {
			lockState.markPassRemainingGen(genID)
			return retireErr
		}
		lockState.disqualifyLockCandidate(genID)
		return nil
	}
	a.stageChildRoot = stageRoot
	a.stageChildScan = dir
	a.stageChildInfo = dirInfo
	a.stageChildLockInfo = lockInfo
	a.stageChildDir = stageDir
	a.stageChildPath = entryPath
	a.stageChildGenID = genID
	a.stageChildUnexpected = false
	return a.reclaimInstallStageStepLocked(ctx, lockState, report, scanBudget, retireMismatchLock)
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
	lockPath := stagingLockPath(stageDir, a.installationID, genID)
	defer func() {
		if lock != nil {
			discardUpdateError(lock.Close())
		}
	}()
	retireMismatchLock := func() error {
		if lock == nil {
			return nil
		}
		retireErr := retireStageLock(lock, lockPath)
		lock = nil
		return retireErr
	}
	lockInfo, err := lock.Stat()
	if err != nil {
		closeErr := a.closeStageChildScanLocked()
		lockState.markPassRemainingGen(genID)
		return errors.Join(err, closeErr)
	}
	if a.stageChildLockInfo == nil || !os.SameFile(a.stageChildLockInfo, lockInfo) {
		closeErr := a.closeStageChildScanLocked()
		retireErr := retireMismatchLock()
		report.SkippedForeign++
		if retireErr != nil {
			lockState.markPassRemainingGen(genID)
			return errors.Join(closeErr, retireErr)
		}
		lockState.disqualifyLockCandidate(genID)
		return closeErr
	}
	missing, mismatch, err := a.verifyStageChildIdentityLocked()
	if missing {
		return a.closeStageChildScanLocked()
	}
	if mismatch {
		closeErr := a.closeStageChildScanLocked()
		retireErr := retireMismatchLock()
		report.SkippedForeign++
		if retireErr != nil {
			lockState.markPassRemainingGen(genID)
			return errors.Join(closeErr, retireErr)
		}
		lockState.disqualifyLockCandidate(genID)
		return closeErr
	}
	if err != nil {
		closeErr := a.closeStageChildScanLocked()
		lockState.markPassRemainingGen(genID)
		return errors.Join(err, closeErr)
	}
	bound, err := verifyInstallStageBinding(a.stageChildRoot, a.installationID, genID, filepath.Base(a.stageChildPath))
	if err != nil {
		closeErr := a.closeStageChildScanLocked()
		lockState.markPassRemainingGen(genID)
		return errors.Join(err, closeErr)
	}
	if !bound {
		closeErr := a.closeStageChildScanLocked()
		retireErr := retireMismatchLock()
		report.SkippedForeign++
		if retireErr != nil {
			lockState.markPassRemainingGen(genID)
			return errors.Join(closeErr, retireErr)
		}
		lockState.disqualifyLockCandidate(genID)
		return closeErr
	}
	return a.reclaimInstallStageStepLocked(ctx, lockState, report, scanBudget, retireMismatchLock)
}

func (a *WorkerArtifacts) verifyStageChildIdentityLocked() (bool, bool, error) {
	if a.stageChildInfo == nil || a.stageChildPath == "" {
		return false, true, nil
	}
	curInfo, err := os.Lstat(a.stageChildPath)
	if errors.Is(err, os.ErrNotExist) {
		return true, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if curInfo.Mode()&fs.ModeSymlink != 0 || !curInfo.IsDir() || !os.SameFile(a.stageChildInfo, curInfo) {
		return false, true, nil
	}
	return false, false, nil
}

func (a *WorkerArtifacts) reclaimInstallStageStepLocked(ctx context.Context, lockState *stageLockPassState, report *StagingReclaimReport, scanBudget int, retireMismatchLock func() error) error {
	for report.ScannedEntries < scanBudget {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := a.stageChildScan.ReadDir(1)
		if errors.Is(err, io.EOF) {
			stagePath := a.stageChildPath
			genID := a.stageChildGenID
			unexpected := a.stageChildUnexpected
			if unexpected {
				closeErr := a.closeStageChildScanLocked()
				report.SkippedForeign++
				lockState.markPassRemainingGen(genID)
				return closeErr
			}
			missing, mismatch, verifyErr := a.verifyStageChildIdentityLocked()
			if missing {
				return a.closeStageChildScanLocked()
			}
			if mismatch {
				closeErr := a.closeStageChildScanLocked()
				var retireErr error
				if retireMismatchLock != nil {
					retireErr = retireMismatchLock()
				}
				report.SkippedForeign++
				if retireErr != nil {
					lockState.markPassRemainingGen(genID)
					return errors.Join(closeErr, retireErr)
				}
				lockState.disqualifyLockCandidate(genID)
				return closeErr
			}
			if verifyErr != nil {
				closeErr := a.closeStageChildScanLocked()
				lockState.markPassRemainingGen(genID)
				return errors.Join(verifyErr, closeErr)
			}
			bound, bindErr := verifyInstallStageBinding(a.stageChildRoot, a.installationID, genID, filepath.Base(stagePath))
			if bindErr != nil {
				closeErr := a.closeStageChildScanLocked()
				lockState.markPassRemainingGen(genID)
				return errors.Join(bindErr, closeErr)
			}
			if !bound {
				closeErr := a.closeStageChildScanLocked()
				var retireErr error
				if retireMismatchLock != nil {
					retireErr = retireMismatchLock()
				}
				report.SkippedForeign++
				if retireErr != nil {
					lockState.markPassRemainingGen(genID)
					return errors.Join(closeErr, retireErr)
				}
				lockState.disqualifyLockCandidate(genID)
				return closeErr
			}
			if err := ctx.Err(); err != nil {
				closeErr := a.closeStageChildScanLocked()
				lockState.markPassRemainingGen(genID)
				return errors.Join(closeErr, err)
			}
			if removeBindErr := a.stageChildRoot.Remove(stageBindingFileName); removeBindErr != nil && !errors.Is(removeBindErr, os.ErrNotExist) {
				closeErr := a.closeStageChildScanLocked()
				lockState.markPassRemainingGen(genID)
				return errors.Join(closeErr, removeBindErr)
			}
			var removeErr, closeErr error
			if runtime.GOOS == "windows" {
				closeErr = a.closeStageChildScanLocked()
				removeErr = os.Remove(stagePath)
			} else {
				removeErr = os.Remove(stagePath)
				closeErr = a.closeStageChildScanLocked()
			}
			if removeErr != nil {
				if errors.Is(removeErr, os.ErrNotExist) {
					return closeErr
				}
				lockState.markPassRemainingGen(genID)
				return errors.Join(closeErr, removeErr)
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
		if name == stageBindingFileName {
			if entry.Type()&fs.ModeSymlink != 0 || !entry.Type().IsRegular() {
				a.stageChildUnexpected = true
			}
			continue
		}
		if entry.Type()&fs.ModeSymlink != 0 || !entry.Type().IsRegular() || !isKnownInstallStageFile(name) {
			a.stageChildUnexpected = true
			continue
		}
		missing, mismatch, verifyErr := a.verifyStageChildIdentityLocked()
		if missing {
			return a.closeStageChildScanLocked()
		}
		if mismatch {
			genID := a.stageChildGenID
			closeErr := a.closeStageChildScanLocked()
			var retireErr error
			if retireMismatchLock != nil {
				retireErr = retireMismatchLock()
			}
			report.SkippedForeign++
			if retireErr != nil {
				lockState.markPassRemainingGen(genID)
				return errors.Join(closeErr, retireErr)
			}
			lockState.disqualifyLockCandidate(genID)
			return closeErr
		}
		if verifyErr != nil {
			genID := a.stageChildGenID
			closeErr := a.closeStageChildScanLocked()
			lockState.markPassRemainingGen(genID)
			return errors.Join(verifyErr, closeErr)
		}
		info, err := a.stageChildRoot.Lstat(name)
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
		if err := a.stageChildRoot.Remove(name); err != nil {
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
		if a.beforeStaleLockRemove != nil {
			a.beforeStaleLockRemove(lockPath)
		}
		lock, err := instancelock.AcquireExisting(lockPath)
		if errors.Is(err, instancelock.ErrHeld) || errors.Is(err, os.ErrNotExist) || errors.Is(err, instancelock.ErrIdentityChanged) {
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
	a.stageChildInfo = nil
	a.stageChildLockInfo = nil
	a.stageChildUnexpected = false
	var scanErr, rootErr error
	if a.stageChildScan != nil {
		scanErr = a.stageChildScan.Close()
		a.stageChildScan = nil
	}
	if a.stageChildRoot != nil {
		rootErr = a.stageChildRoot.Close()
		a.stageChildRoot = nil
	}
	return errors.Join(scanErr, rootErr)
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
		a.subdirVerifyState = nil
	} else {
		for subdirPath := range a.subdirVerifyState {
			if _, seen := a.subdirSeenInScan[subdirPath]; !seen {
				delete(a.subdirVerifyState, subdirPath)
			}
		}
	}
	a.subdirSeenInScan = nil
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
