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
	"strconv"
	"strings"

	"github.com/digitaldrywood/detent/internal/instancelock"
)

const (
	stagingIDHexLen              = 16
	stagingInstallPrefix         = ".install-"
	stagingArchivePrefix         = ".archive-"
	stagingLockPrefix            = ".stage-"
	stagingLockSuffix            = ".lock"
	stagingQuarantineSuffix      = ".rm-"
	stageBindingFileName         = ".detent-stage-owner"
	archiveStageFileName         = "archive"
	maxStageBindingBytes         = 512
	controllerCachePrefix        = "controller-"
	defaultStagingScanBudget     = 32
	defaultStagingReclaimBudget  = 8
	maxTrackedPassLockCandidates = 32
	maxTrackedPassRemainingGens  = 128
	maxTrackedSubdirVerifyStates = 16
)

type staleLockCandidate struct {
	path string
	info os.FileInfo
}

type stageLockVerifyState struct {
	verifyStaleLockGens map[string]staleLockCandidate
	staleLockCursor     string
}

type stageLockPassState struct {
	passStaleLockGens      map[string]staleLockCandidate
	verifyStaleLockGens    map[string]staleLockCandidate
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

type stageDirRemoveHooks struct {
	afterIdentityCheck   func(string)
	afterQuarantineMove  func(string, string) error
	afterBindingUnlink   func(string, string) error
	beforeDeletingRemove func(string) error
}

type stageQuarantinePhase string

const (
	stageQuarantinePending      stageQuarantinePhase = "pending"
	stageQuarantineDeleting     stageQuarantinePhase = "deleting"
	stageQuarantineDeletingMove stageQuarantinePhase = "deleting_move"
	stageQuarantineBinding      stageQuarantinePhase = "binding"
)

type stageQuarantineRecord struct {
	phase          stageQuarantinePhase
	quarantineName string
	restoreName    string
	dev            uint64
	ino            uint64
}

func isValidStageQuarantinePhase(phase stageQuarantinePhase) bool {
	return phase == stageQuarantinePending ||
		phase == stageQuarantineDeleting ||
		phase == stageQuarantineDeletingMove ||
		phase == stageQuarantineBinding
}

func (r stageQuarantineRecord) matchesDeletingEntry(name string) bool {
	if r.phase == stageQuarantineDeleting {
		return r.quarantineName == name
	}
	if r.phase == stageQuarantineDeletingMove {
		return r.quarantineName == name || r.restoreName == name
	}
	return false
}

func (r stageQuarantineRecord) matchesBindingEntry(name string, dir *os.File, info os.FileInfo) bool {
	if (r.phase != stageQuarantineBinding && r.phase != stageQuarantinePending) || r.quarantineName != name {
		return false
	}
	if r.phase == stageQuarantineBinding && r.dev == 0 && r.ino == 0 {
		return true
	}
	return matchesStageDirIdentity(dir, info, r.dev, r.ino)
}

func parseStageQuarantineRecord(raw string) (stageQuarantineRecord, bool) {
	if raw == "" {
		return stageQuarantineRecord{}, false
	}
	parts := strings.Split(raw, "/")
	if len(parts) != 5 {
		return stageQuarantineRecord{}, false
	}
	phase := stageQuarantinePhase(parts[0])
	if !isValidStageQuarantinePhase(phase) {
		return stageQuarantineRecord{}, false
	}
	quarantineName := parts[1]
	restoreName := parts[2]
	if !isSafeStageEntryName(quarantineName) || !isSafeStageEntryName(restoreName) {
		return stageQuarantineRecord{}, false
	}
	if !isValidStageQuarantineTargetName(phase, quarantineName) {
		return stageQuarantineRecord{}, false
	}
	dev, err := strconv.ParseUint(parts[3], 16, 64)
	if err != nil {
		return stageQuarantineRecord{}, false
	}
	ino, err := strconv.ParseUint(parts[4], 16, 64)
	if err != nil {
		return stageQuarantineRecord{}, false
	}
	return stageQuarantineRecord{
		phase:          phase,
		quarantineName: quarantineName,
		restoreName:    restoreName,
		dev:            dev,
		ino:            ino,
	}, true
}

func isSafeStageEntryName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	return !strings.ContainsAny(name, "/\\\r\n")
}

func isValidStageQuarantineTargetName(phase stageQuarantinePhase, name string) bool {
	if phase == stageQuarantineBinding {
		kind, _, _, ok := parseStagingEntry(name, fs.ModeDir)
		return ok && (kind == stagingKindInstall || kind == stagingKindArchive)
	}
	if _, _, _, _, ok := parseQuarantinedStagingEntry(name); ok {
		return true
	}
	if phase == stageQuarantineDeleting {
		kind, _, _, ok := parseStagingEntry(name, fs.ModeDir)
		return ok && (kind == stagingKindInstall || kind == stagingKindArchive)
	}
	return false
}

func formatStageQuarantineRecord(rec stageQuarantineRecord) (string, error) {
	if !isValidStageQuarantinePhase(rec.phase) {
		return "", errors.New("invalid stage quarantine phase")
	}
	if !isSafeStageEntryName(rec.quarantineName) || !isSafeStageEntryName(rec.restoreName) {
		return "", errors.New("invalid stage quarantine entry name")
	}
	if !isValidStageQuarantineTargetName(rec.phase, rec.quarantineName) {
		return "", errors.New("invalid stage quarantine target name")
	}
	return fmt.Sprintf("%s/%s/%s/%x/%x", rec.phase, rec.quarantineName, rec.restoreName, rec.dev, rec.ino), nil
}

func setStageQuarantineRecord(lock *instancelock.Lock, rec stageQuarantineRecord) error {
	if lock == nil {
		return nil
	}
	encoded, err := formatStageQuarantineRecord(rec)
	if err != nil {
		return err
	}
	return lock.SetMetadata(encoded)
}

func (a *WorkerArtifacts) shouldRemoveBindingBeforeStageDirRemove() bool {
	return !removeStageBindingInsideQuarantine || (a != nil && a.removeBindingBeforeStageDirRemove)
}

func clearStageQuarantineRecord(lock *instancelock.Lock) error {
	if lock == nil {
		return nil
	}
	return lock.SetMetadata("")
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
		closeErr := lock.ClosePreservingOwner()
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
	closeErr := lock.ClosePreservingOwner()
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

func isKnownStageFile(kind stagingKind, name string) bool {
	switch kind {
	case stagingKindInstall:
		return name == projectName ||
			name == windowsExecutableName ||
			strings.HasPrefix(name, "."+projectName+".update-") ||
			strings.HasPrefix(name, "."+windowsExecutableName+".update-")
	case stagingKindArchive:
		return name == archiveStageFileName
	default:
		return false
	}
}

func expectedStageBinding(installationID, generationID, stageName string) []byte {
	return []byte("installation_id=" + installationID + "\ngeneration_id=" + generationID + "\nstage_name=" + stageName + "\n")
}

func writeStageBinding(stageDir, installationID, generationID string) error {
	stageName := filepath.Base(stageDir)
	content := expectedStageBinding(installationID, generationID, stageName)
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

func createBoundStageDir(root, prefix, installationID, genID string, lock *instancelock.Lock, beforeBinding func(string) error) (string, os.FileInfo, bool, error) {
	var stageName string
	var stagePath string
	created := false
	for range 16 {
		token, err := newStagingGenerationID()
		if err != nil {
			return "", nil, false, err
		}
		candidateName := prefix + token
		candidatePath := filepath.Join(root, candidateName)
		if _, err := os.Lstat(candidatePath); err == nil {
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", nil, false, err
		}
		if lock != nil {
			bindingRec := stageQuarantineRecord{
				phase:          stageQuarantineBinding,
				quarantineName: candidateName,
				restoreName:    candidateName,
			}
			if err := setStageQuarantineRecord(lock, bindingRec); err != nil {
				return "", nil, false, err
			}
		}
		if err := os.Mkdir(candidatePath, 0o700); err != nil {
			if lock != nil {
				discardUpdateError(clearStageQuarantineRecord(lock))
			}
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return "", nil, false, err
		}
		stageName = candidateName
		stagePath = candidatePath
		created = true
		break
	}
	if !created {
		return "", nil, false, errors.New("create worker artifact staging directory: exhausted unique names")
	}
	stageInfo, err := statStageDirIdentity(stagePath)
	if err != nil {
		return stagePath, nil, false, fmt.Errorf("stat worker artifact staging: %w", err)
	}
	stageRoot, err := os.OpenRoot(stagePath)
	if err != nil {
		return stagePath, stageInfo, false, fmt.Errorf("open worker artifact staging: %w", err)
	}
	dir, err := stageRoot.Open(".")
	if err != nil {
		discardUpdateError(stageRoot.Close())
		return stagePath, stageInfo, false, fmt.Errorf("open worker artifact staging directory: %w", err)
	}
	dirInfo, statErr := dir.Stat()
	dev, ino, idOK := stageDirIdentityIDs(dir, dirInfo)
	closeErr := errors.Join(dir.Close(), stageRoot.Close())
	if statErr != nil {
		return stagePath, stageInfo, false, errors.Join(fmt.Errorf("stat worker artifact staging handle: %w", statErr), closeErr)
	}
	if closeErr != nil {
		return stagePath, stageInfo, false, closeErr
	}
	if !dirInfo.IsDir() || !os.SameFile(stageInfo, dirInfo) || !idOK {
		return stagePath, stageInfo, false, errStageDirIdentityMismatch
	}
	if lock != nil {
		bindingRec := stageQuarantineRecord{
			phase:          stageQuarantineBinding,
			quarantineName: stageName,
			restoreName:    stageName,
			dev:            dev,
			ino:            ino,
		}
		if err := setStageQuarantineRecord(lock, bindingRec); err != nil {
			return stagePath, stageInfo, false, fmt.Errorf("record worker artifact staging binding: %w", err)
		}
	}
	if beforeBinding != nil {
		if err := beforeBinding(stagePath); err != nil {
			return stagePath, stageInfo, true, err
		}
	}
	if err := writeStageBinding(stagePath, installationID, genID); err != nil {
		return stagePath, stageInfo, false, fmt.Errorf("bind worker artifact staging: %w", err)
	}
	if lock != nil {
		if err := clearStageQuarantineRecord(lock); err != nil {
			return stagePath, stageInfo, false, fmt.Errorf("clear worker artifact staging binding record: %w", err)
		}
	}
	return stagePath, stageInfo, false, nil
}

func removeInstallStageBinding(dir string) error {
	err := os.Remove(filepath.Join(dir, stageBindingFileName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func verifyStageBinding(stageRoot *os.Root, installationID, generationID, stageName string) (bool, error) {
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
	expected := expectedStageBinding(installationID, generationID, stageName)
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

func parseQuarantinedStagingEntry(name string) (stagingKind, string, string, string, bool) {
	suffixLen := len(stagingQuarantineSuffix) + stagingIDHexLen
	if len(name) <= suffixLen {
		return 0, "", "", "", false
	}
	cut := len(name) - suffixLen
	if name[cut:cut+len(stagingQuarantineSuffix)] != stagingQuarantineSuffix {
		return 0, "", "", "", false
	}
	token := name[cut+len(stagingQuarantineSuffix):]
	if !isLowerHexID(token) {
		return 0, "", "", "", false
	}
	origBaseName := name[:cut]
	switch {
	case strings.HasPrefix(origBaseName, stagingInstallPrefix):
		installID, genID, ok := parseBoundStagingSuffix(strings.TrimPrefix(origBaseName, stagingInstallPrefix))
		if !ok {
			return 0, "", "", "", false
		}
		return stagingKindInstall, installID, genID, origBaseName, true
	case strings.HasPrefix(origBaseName, stagingArchivePrefix):
		installID, genID, ok := parseBoundStagingSuffix(strings.TrimPrefix(origBaseName, stagingArchivePrefix))
		if !ok {
			return 0, "", "", "", false
		}
		return stagingKindArchive, installID, genID, origBaseName, true
	default:
		return 0, "", "", "", false
	}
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
		if !entryType.IsDir() {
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
			if err := a.resumeStageDirStep(ctx, &report, scanBudget); err != nil {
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
	if qKind, qInstallID, qGenID, origBaseName, qOK := parseQuarantinedStagingEntry(entry.Name()); qOK {
		if qInstallID != a.installationID {
			report.SkippedForeign++
			return nil
		}
		return a.reconcileQuarantinedStagingEntry(ctx, qKind, stageDir, entry.Name(), origBaseName, qGenID, lockState, report, scanBudget)
	}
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
		if inspection.MetadataError != nil || inspection.Status != instancelock.StatusStale {
			report.SkippedForeign++
			lockState.disqualifyLockCandidate(genID)
			return nil
		}
		lockState.trackPassStaleLockCandidate(genID, staleLockCandidate{path: entryPath, info: inspection.Info})
		return nil
	}

	if kind == stagingKindInstall || kind == stagingKindArchive {
		return a.startStageDirReclaim(ctx, kind, stageDir, entryPath, genID, lockState, report, scanBudget)
	}
	return nil
}

func (a *WorkerArtifacts) activeLockState() *stageLockPassState {
	if a.stageSubdirScan != nil {
		return &a.subdirLockState
	}
	return &a.rootLockState
}

func (a *WorkerArtifacts) acquireExistingStageLock(stageDir, genID string, expected os.FileInfo) (*instancelock.Lock, bool, bool, error) {
	lockPath := stagingLockPath(stageDir, a.installationID, genID)
	if a.beforeStageLockAcquire != nil {
		a.beforeStageLockAcquire(lockPath)
	}
	lock, err := instancelock.AcquireExistingSameFile(lockPath, expected)
	if errors.Is(err, instancelock.ErrHeld) {
		return nil, true, false, nil
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, instancelock.ErrIdentityChanged) || errors.Is(err, instancelock.ErrMetadataTooLarge) {
		return nil, false, true, nil
	}
	if err != nil {
		return nil, false, false, err
	}
	return lock, false, false, nil
}

func (a *WorkerArtifacts) reconcileQuarantinedStagingEntry(ctx context.Context, kind stagingKind, stageDir, quarantineName, origBaseName, genID string, lockState *stageLockPassState, report *StagingReclaimReport, scanBudget int) error {
	lock, active, foreign, err := a.acquireExistingStageLock(stageDir, genID, nil)
	if active {
		report.SkippedActive++
		lockState.markPassRemainingGen(genID)
		return nil
	}
	if foreign {
		report.SkippedForeign++
		lockState.markPassRemainingGen(genID)
		return nil
	}
	if err != nil {
		lockState.markPassRemainingGen(genID)
		return err
	}
	lockPath := stagingLockPath(stageDir, a.installationID, genID)
	defer func() {
		if lock != nil {
			discardUpdateError(lock.ClosePreservingOwner())
		}
	}()

	lockInfo, err := lock.Stat()
	if err != nil {
		lockState.markPassRemainingGen(genID)
		return err
	}
	lockCandidate := staleLockCandidate{path: lockPath, info: lockInfo}

	rec, hasRec := parseStageQuarantineRecord(lock.Metadata())
	recMatchesQuarantine := hasRec && rec.quarantineName == quarantineName
	recMatchesDeletingRestore := hasRec && rec.phase == stageQuarantineDeletingMove && rec.restoreName == quarantineName
	recMatchesEntry := recMatchesQuarantine || recMatchesDeletingRestore

	entryPath := filepath.Join(stageDir, quarantineName)
	info, err := os.Lstat(entryPath)
	if errors.Is(err, os.ErrNotExist) {
		if recMatchesEntry {
			discardUpdateError(clearStageQuarantineRecord(lock))
		}
		return nil
	}
	if err != nil {
		lockState.markPassRemainingGen(genID)
		return err
	}

	restoreRecordedForeign := func() error {
		shouldRestore := recMatchesQuarantine && (rec.phase == stageQuarantinePending || rec.phase == stageQuarantineDeletingMove)
		if !shouldRestore {
			if (recMatchesQuarantine && rec.phase == stageQuarantineDeleting) || recMatchesDeletingRestore {
				discardUpdateError(clearStageQuarantineRecord(lock))
			}
			report.SkippedForeign++
			lockState.trackPassStaleLockCandidate(genID, lockCandidate)
			return nil
		}
		restoreErr := restoreQuarantinedEntry(stageDir, quarantineName, rec.restoreName)
		if errors.Is(restoreErr, os.ErrNotExist) {
			discardUpdateError(clearStageQuarantineRecord(lock))
			return nil
		}
		if errors.Is(restoreErr, os.ErrExist) {
			report.SkippedForeign++
			lockState.markPassRemainingGen(genID)
			return nil
		}
		if restoreErr != nil {
			lockState.markPassRemainingGen(genID)
			return restoreErr
		}
		discardUpdateError(clearStageQuarantineRecord(lock))
		report.SkippedForeign++
		lockState.trackPassStaleLockCandidate(genID, lockCandidate)
		return nil
	}

	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return restoreRecordedForeign()
	}
	stageRoot, err := os.OpenRoot(entryPath)
	if errors.Is(err, os.ErrNotExist) {
		if recMatchesEntry {
			discardUpdateError(clearStageQuarantineRecord(lock))
		}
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
			if recMatchesEntry {
				discardUpdateError(clearStageQuarantineRecord(lock))
			}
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
		return restoreRecordedForeign()
	}
	bound, err := verifyStageBinding(stageRoot, a.installationID, genID, origBaseName)
	if err != nil {
		discardUpdateError(dir.Close())
		discardUpdateError(stageRoot.Close())
		lockState.markPassRemainingGen(genID)
		return err
	}
	bindingUnlinked := false
	bindingIncomplete := false
	if !bound {
		switch {
		case hasRec && rec.matchesDeletingEntry(quarantineName) && matchesStageDirIdentity(dir, dirInfo, rec.dev, rec.ino):
			bindingUnlinked = true
		case hasRec && rec.phase == stageQuarantinePending && rec.matchesBindingEntry(quarantineName, dir, dirInfo):
			bindingIncomplete = true
		default:
			discardUpdateError(dir.Close())
			discardUpdateError(stageRoot.Close())
			return restoreRecordedForeign()
		}
	}
	a.stageChildRoot = stageRoot
	a.stageChildScan = dir
	a.stageChildInfo = dirInfo
	a.stageChildLockInfo = lockInfo
	a.stageChildDir = stageDir
	a.stageChildPath = entryPath
	a.stageChildBindingName = origBaseName
	a.stageChildGenID = genID
	a.stageChildKind = kind
	a.stageChildUnexpected = false
	a.stageChildBindingUnlinked = bindingUnlinked
	a.stageChildBindingIncomplete = bindingIncomplete
	a.stageChildBindingPreIdentity = false
	return a.reclaimStageDirStepLocked(ctx, lock, lockState, report, scanBudget, lockCandidate)
}

func (a *WorkerArtifacts) startStageDirReclaim(ctx context.Context, kind stagingKind, stageDir, entryPath, genID string, lockState *stageLockPassState, report *StagingReclaimReport, scanBudget int) error {
	lock, active, foreign, err := a.acquireExistingStageLock(stageDir, genID, nil)
	if active {
		report.SkippedActive++
		lockState.markPassRemainingGen(genID)
		return nil
	}
	if foreign {
		report.SkippedForeign++
		lockState.markPassRemainingGen(genID)
		return nil
	}
	if err != nil {
		lockState.markPassRemainingGen(genID)
		return err
	}
	lockPath := stagingLockPath(stageDir, a.installationID, genID)
	defer func() {
		if lock != nil {
			discardUpdateError(lock.ClosePreservingOwner())
		}
	}()

	lockInfo, err := lock.Stat()
	if err != nil {
		lockState.markPassRemainingGen(genID)
		return err
	}
	lockCandidate := staleLockCandidate{path: lockPath, info: lockInfo}

	entryName := filepath.Base(entryPath)
	rec, hasRec := parseStageQuarantineRecord(lock.Metadata())
	recMatchesDeleting := hasRec && rec.matchesDeletingEntry(entryName)
	recMatchesBindingName := hasRec && rec.phase == stageQuarantineBinding && rec.quarantineName == entryName
	recMatchesUnbound := recMatchesDeleting || recMatchesBindingName

	info, err := os.Lstat(entryPath)
	if errors.Is(err, os.ErrNotExist) {
		if recMatchesUnbound {
			discardUpdateError(clearStageQuarantineRecord(lock))
		}
		return nil
	}
	if err != nil {
		lockState.markPassRemainingGen(genID)
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		if recMatchesUnbound {
			discardUpdateError(clearStageQuarantineRecord(lock))
		}
		report.SkippedForeign++
		lockState.markPassRemainingGen(genID)
		return nil
	}
	stageRoot, err := os.OpenRoot(entryPath)
	if errors.Is(err, os.ErrNotExist) {
		if recMatchesUnbound {
			discardUpdateError(clearStageQuarantineRecord(lock))
		}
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
			if recMatchesUnbound {
				discardUpdateError(clearStageQuarantineRecord(lock))
			}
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
		if recMatchesUnbound {
			discardUpdateError(clearStageQuarantineRecord(lock))
		}
		discardUpdateError(dir.Close())
		discardUpdateError(stageRoot.Close())
		report.SkippedForeign++
		lockState.trackPassStaleLockCandidate(genID, lockCandidate)
		return nil
	}
	bound, err := verifyStageBinding(stageRoot, a.installationID, genID, entryName)
	if err != nil {
		discardUpdateError(dir.Close())
		discardUpdateError(stageRoot.Close())
		lockState.markPassRemainingGen(genID)
		return err
	}
	bindingUnlinked := false
	bindingIncomplete := false
	bindingPreIdentity := false
	if !bound {
		switch {
		case recMatchesDeleting && matchesStageDirIdentity(dir, dirInfo, rec.dev, rec.ino):
			bindingUnlinked = true
		case recMatchesBindingName && rec.matchesBindingEntry(entryName, dir, dirInfo):
			bindingIncomplete = true
			bindingPreIdentity = rec.dev == 0 && rec.ino == 0
		default:
			if recMatchesUnbound {
				discardUpdateError(clearStageQuarantineRecord(lock))
			}
			discardUpdateError(dir.Close())
			discardUpdateError(stageRoot.Close())
			report.SkippedForeign++
			lockState.trackPassStaleLockCandidate(genID, lockCandidate)
			return nil
		}
	}
	a.stageChildRoot = stageRoot
	a.stageChildScan = dir
	a.stageChildInfo = dirInfo
	a.stageChildLockInfo = lockInfo
	a.stageChildDir = stageDir
	a.stageChildPath = entryPath
	a.stageChildBindingName = entryName
	a.stageChildGenID = genID
	a.stageChildKind = kind
	a.stageChildUnexpected = false
	a.stageChildBindingUnlinked = bindingUnlinked
	a.stageChildBindingIncomplete = bindingIncomplete
	a.stageChildBindingPreIdentity = bindingPreIdentity
	return a.reclaimStageDirStepLocked(ctx, lock, lockState, report, scanBudget, lockCandidate)
}

func (a *WorkerArtifacts) resumeStageDirStep(ctx context.Context, report *StagingReclaimReport, scanBudget int) error {
	stageDir := a.stageChildDir
	genID := a.stageChildGenID
	lockState := a.activeLockState()
	if a.stageChildLockInfo == nil {
		closeErr := a.closeStageChildScanLocked()
		report.SkippedForeign++
		lockState.markPassRemainingGen(genID)
		return closeErr
	}
	lock, active, foreign, err := a.acquireExistingStageLock(stageDir, genID, a.stageChildLockInfo)
	if active {
		closeErr := a.closeStageChildScanLocked()
		report.SkippedActive++
		lockState.markPassRemainingGen(genID)
		return closeErr
	}
	if foreign {
		closeErr := a.closeStageChildScanLocked()
		report.SkippedForeign++
		lockState.markPassRemainingGen(genID)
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
			discardUpdateError(lock.ClosePreservingOwner())
		}
	}()
	lockInfo, err := lock.Stat()
	if err != nil {
		closeErr := a.closeStageChildScanLocked()
		lockState.markPassRemainingGen(genID)
		return errors.Join(err, closeErr)
	}
	if !os.SameFile(a.stageChildLockInfo, lockInfo) {
		closeErr := a.closeStageChildScanLocked()
		report.SkippedForeign++
		lockState.markPassRemainingGen(genID)
		return closeErr
	}
	lockCandidate := staleLockCandidate{path: lockPath, info: lockInfo}
	missing, mismatch, err := a.verifyStageChildIdentityLocked()
	if missing {
		return a.closeStageChildScanLocked()
	}
	if mismatch {
		closeErr := a.closeStageChildScanLocked()
		report.SkippedForeign++
		lockState.trackPassStaleLockCandidate(genID, lockCandidate)
		return closeErr
	}
	if err != nil {
		closeErr := a.closeStageChildScanLocked()
		lockState.markPassRemainingGen(genID)
		return errors.Join(err, closeErr)
	}
	switch {
	case a.stageChildBindingUnlinked:
		rec, ok := parseStageQuarantineRecord(lock.Metadata())
		if !ok || !rec.matchesDeletingEntry(filepath.Base(a.stageChildPath)) || !matchesStageDirIdentity(a.stageChildScan, a.stageChildInfo, rec.dev, rec.ino) {
			closeErr := a.closeStageChildScanLocked()
			report.SkippedForeign++
			lockState.trackPassStaleLockCandidate(genID, lockCandidate)
			return closeErr
		}
	case a.stageChildBindingIncomplete:
		rec, ok := parseStageQuarantineRecord(lock.Metadata())
		if !ok || !rec.matchesBindingEntry(filepath.Base(a.stageChildPath), a.stageChildScan, a.stageChildInfo) {
			closeErr := a.closeStageChildScanLocked()
			report.SkippedForeign++
			lockState.trackPassStaleLockCandidate(genID, lockCandidate)
			return closeErr
		}
	default:
		bound, err := verifyStageBinding(a.stageChildRoot, a.installationID, genID, a.stageChildBindingName)
		if err != nil {
			closeErr := a.closeStageChildScanLocked()
			lockState.markPassRemainingGen(genID)
			return errors.Join(err, closeErr)
		}
		if !bound {
			closeErr := a.closeStageChildScanLocked()
			report.SkippedForeign++
			lockState.trackPassStaleLockCandidate(genID, lockCandidate)
			return closeErr
		}
	}
	return a.reclaimStageDirStepLocked(ctx, lock, lockState, report, scanBudget, lockCandidate)
}

var (
	errStageDirIdentityMismatch = errors.New("stage directory identity changed")
	errStageDirRestoreFailed    = errors.New("stage directory restore failed")
	errAtomicRenameUnsupported  = errors.New("atomic no-replace rename unsupported")
)

func statStageDirIdentity(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return nil, errStageDirIdentityMismatch
	}
	if !os.SameFile(info, info) {
		return nil, errStageDirIdentityMismatch
	}
	return info, nil
}

func verifyStageDirIdentity(path string, expected os.FileInfo) error {
	if expected == nil || path == "" {
		return errStageDirIdentityMismatch
	}
	curInfo, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if curInfo.Mode()&fs.ModeSymlink != 0 || !curInfo.IsDir() || !os.SameFile(expected, curInfo) {
		return errStageDirIdentityMismatch
	}
	return nil
}

func removeOwnedCreatorStageDir(kind stagingKind, stageDir string, expected os.FileInfo, installationID, genID string, bindingWritten bool, lock *instancelock.Lock) error {
	if err := verifyStageDirIdentity(stageDir, expected); err != nil {
		return err
	}
	stageRoot, err := os.OpenRoot(stageDir)
	if err != nil {
		return err
	}
	dir, err := stageRoot.Open(".")
	if err != nil {
		discardUpdateError(stageRoot.Close())
		return err
	}
	closeStage := func() error {
		return errors.Join(dir.Close(), stageRoot.Close())
	}
	dirInfo, err := dir.Stat()
	if err != nil {
		return errors.Join(err, closeStage())
	}
	if !dirInfo.IsDir() || !os.SameFile(expected, dirInfo) {
		return errors.Join(errStageDirIdentityMismatch, closeStage())
	}
	if bindingWritten {
		bound, err := verifyStageBinding(stageRoot, installationID, genID, filepath.Base(stageDir))
		if err != nil {
			return errors.Join(err, closeStage())
		}
		if !bound {
			return errors.Join(errStageDirIdentityMismatch, closeStage())
		}
	}
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return errors.Join(err, closeStage())
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == stageBindingFileName {
			if entry.Type()&fs.ModeSymlink != 0 || !entry.Type().IsRegular() {
				return errors.Join(errStageDirIdentityMismatch, closeStage())
			}
			continue
		}
		if entry.Type()&fs.ModeSymlink != 0 || !entry.Type().IsRegular() || !isKnownStageFile(kind, name) {
			return errors.Join(errStageDirIdentityMismatch, closeStage())
		}
		if err := verifyStageDirIdentity(stageDir, expected); err != nil {
			return errors.Join(err, closeStage())
		}
		info, err := stageRoot.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return errors.Join(err, closeStage())
		}
		if info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return errors.Join(errStageDirIdentityMismatch, closeStage())
		}
		if err := stageRoot.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return errors.Join(err, closeStage())
		}
	}
	if err := verifyStageDirIdentity(stageDir, expected); err != nil {
		return errors.Join(err, closeStage())
	}
	alreadyDeleting := false
	if !removeStageBindingInsideQuarantine {
		if lock != nil {
			dev, ino, idOK := stageDirIdentityIDs(dir, dirInfo)
			if !idOK {
				return errors.Join(errStageDirIdentityMismatch, closeStage())
			}
			entryName := filepath.Base(stageDir)
			deletingRec := stageQuarantineRecord{
				phase:          stageQuarantineDeleting,
				quarantineName: entryName,
				restoreName:    entryName,
				dev:            dev,
				ino:            ino,
			}
			if err := setStageQuarantineRecord(lock, deletingRec); err != nil {
				return errors.Join(err, closeStage())
			}
			alreadyDeleting = true
		}
		if err := stageRoot.Remove(stageBindingFileName); err != nil && !errors.Is(err, os.ErrNotExist) {
			return errors.Join(err, closeStage())
		}
	}
	closeErr := closeStage()
	removeErr := removeEmptyStageDir(stageDir, expected, removeStageBindingInsideQuarantine, alreadyDeleting, lock, stageDirRemoveHooks{})
	return errors.Join(closeErr, removeErr)
}

func (a *WorkerArtifacts) verifyStageChildIdentityLocked() (bool, bool, error) {
	err := verifyStageDirIdentity(a.stageChildPath, a.stageChildInfo)
	if err == nil {
		return false, false, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return true, false, nil
	}
	if errors.Is(err, errStageDirIdentityMismatch) {
		return false, true, nil
	}
	return false, false, err
}

func (a *WorkerArtifacts) reclaimStageDirStepLocked(ctx context.Context, lock *instancelock.Lock, lockState *stageLockPassState, report *StagingReclaimReport, scanBudget int, lockCandidate staleLockCandidate) error {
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
				report.SkippedForeign++
				lockState.trackPassStaleLockCandidate(genID, lockCandidate)
				return closeErr
			}
			if verifyErr != nil {
				closeErr := a.closeStageChildScanLocked()
				lockState.markPassRemainingGen(genID)
				return errors.Join(verifyErr, closeErr)
			}
			bindingUnlinked := a.stageChildBindingUnlinked
			bindingIncomplete := a.stageChildBindingIncomplete
			switch {
			case bindingUnlinked:
				rec, ok := parseStageQuarantineRecord(lock.Metadata())
				if !ok || !rec.matchesDeletingEntry(filepath.Base(stagePath)) || !matchesStageDirIdentity(a.stageChildScan, a.stageChildInfo, rec.dev, rec.ino) {
					closeErr := a.closeStageChildScanLocked()
					report.SkippedForeign++
					lockState.trackPassStaleLockCandidate(genID, lockCandidate)
					return closeErr
				}
			case bindingIncomplete:
				rec, ok := parseStageQuarantineRecord(lock.Metadata())
				if !ok || !rec.matchesBindingEntry(filepath.Base(stagePath), a.stageChildScan, a.stageChildInfo) {
					closeErr := a.closeStageChildScanLocked()
					report.SkippedForeign++
					lockState.trackPassStaleLockCandidate(genID, lockCandidate)
					return closeErr
				}
			default:
				bound, bindErr := verifyStageBinding(a.stageChildRoot, a.installationID, genID, a.stageChildBindingName)
				if bindErr != nil {
					closeErr := a.closeStageChildScanLocked()
					lockState.markPassRemainingGen(genID)
					return errors.Join(bindErr, closeErr)
				}
				if !bound {
					closeErr := a.closeStageChildScanLocked()
					report.SkippedForeign++
					lockState.trackPassStaleLockCandidate(genID, lockCandidate)
					return closeErr
				}
			}
			if err := ctx.Err(); err != nil {
				closeErr := a.closeStageChildScanLocked()
				lockState.markPassRemainingGen(genID)
				return errors.Join(closeErr, err)
			}
			hasDeletingRecord := bindingUnlinked
			removeBindingBefore := a.shouldRemoveBindingBeforeStageDirRemove()
			if !bindingUnlinked && removeBindingBefore {
				dev, ino, idOK := stageDirIdentityIDs(a.stageChildScan, a.stageChildInfo)
				if !idOK {
					closeErr := a.closeStageChildScanLocked()
					lockState.markPassRemainingGen(genID)
					return errors.Join(closeErr, errStageDirIdentityMismatch)
				}
				entryName := filepath.Base(stagePath)
				deletingRec := stageQuarantineRecord{
					phase:          stageQuarantineDeleting,
					quarantineName: entryName,
					restoreName:    entryName,
					dev:            dev,
					ino:            ino,
				}
				if setErr := setStageQuarantineRecord(lock, deletingRec); setErr != nil {
					closeErr := a.closeStageChildScanLocked()
					lockState.markPassRemainingGen(genID)
					return errors.Join(closeErr, setErr)
				}
				hasDeletingRecord = true
				if removeBindErr := a.stageChildRoot.Remove(stageBindingFileName); removeBindErr != nil && !errors.Is(removeBindErr, os.ErrNotExist) {
					closeErr := a.closeStageChildScanLocked()
					lockState.markPassRemainingGen(genID)
					return errors.Join(closeErr, removeBindErr)
				}
				if a.afterFinalStageDirBindingUnlink != nil {
					if hookErr := a.afterFinalStageDirBindingUnlink(stagePath, stagePath); hookErr != nil {
						closeErr := a.closeStageChildScanLocked()
						lockState.markPassRemainingGen(genID)
						return errors.Join(closeErr, hookErr)
					}
				}
			}
			expectedInfo := a.stageChildInfo
			closeErr := a.closeStageChildScanLocked()
			if a.beforeFinalStageDirRemove != nil {
				a.beforeFinalStageDirRemove(stagePath)
			}
			removeErr := removeEmptyStageDir(stagePath, expectedInfo, !bindingUnlinked && !removeBindingBefore, hasDeletingRecord, lock, stageDirRemoveHooks{
				afterIdentityCheck:   a.afterFinalStageDirIdentityCheck,
				afterQuarantineMove:  a.afterFinalStageDirQuarantineRename,
				afterBindingUnlink:   a.afterFinalStageDirBindingUnlink,
				beforeDeletingRemove: a.beforeDeletingStageDirRemove,
			})
			if removeErr != nil {
				if errors.Is(removeErr, os.ErrNotExist) {
					if hasDeletingRecord || bindingIncomplete {
						discardUpdateError(clearStageQuarantineRecord(lock))
					}
					return closeErr
				}
				if errors.Is(removeErr, errStageDirIdentityMismatch) || isStageDirNotDirError(removeErr) {
					if (hasDeletingRecord || bindingIncomplete) && !errors.Is(removeErr, errStageDirRestoreFailed) {
						discardUpdateError(clearStageQuarantineRecord(lock))
					}
					report.SkippedForeign++
					lockState.trackPassStaleLockCandidate(genID, lockCandidate)
					return closeErr
				}
				if errors.Is(removeErr, errAtomicRenameUnsupported) {
					lockState.markPassRemainingGen(genID)
					return errors.Join(closeErr, removeErr)
				}
				if verifyErr := verifyStageDirIdentity(stagePath, expectedInfo); errors.Is(verifyErr, errStageDirIdentityMismatch) {
					if (hasDeletingRecord || bindingIncomplete) && !errors.Is(removeErr, errStageDirRestoreFailed) {
						discardUpdateError(clearStageQuarantineRecord(lock))
					}
					report.SkippedForeign++
					lockState.trackPassStaleLockCandidate(genID, lockCandidate)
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
			if a.stageChildBindingPreIdentity || entry.Type()&fs.ModeSymlink != 0 || !entry.Type().IsRegular() {
				a.stageChildUnexpected = true
			}
			continue
		}
		if a.stageChildBindingIncomplete || entry.Type()&fs.ModeSymlink != 0 || !entry.Type().IsRegular() || !isKnownStageFile(a.stageChildKind, name) {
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
			report.SkippedForeign++
			lockState.trackPassStaleLockCandidate(genID, lockCandidate)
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
	nextVerify := make(map[string]staleLockCandidate, len(state.passStaleLockGens))
	maxGen := state.passMaxTrackedGen
	for genID, candidate := range state.passStaleLockGens {
		if _, remaining := state.passRemainingStageGens[genID]; remaining {
			continue
		}
		nextVerify[genID] = candidate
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

func (a *WorkerArtifacts) retireStaleLockBatch(candidates map[string]staleLockCandidate) error {
	var errs []error
	for _, candidate := range candidates {
		if a.beforeStaleLockRemove != nil {
			a.beforeStaleLockRemove(candidate.path)
		}
		lock, err := instancelock.AcquireExistingSameFile(candidate.path, candidate.info)
		if errors.Is(err, instancelock.ErrHeld) || errors.Is(err, os.ErrNotExist) || errors.Is(err, instancelock.ErrIdentityChanged) || errors.Is(err, instancelock.ErrMetadataTooLarge) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := retireStageLock(lock, candidate.path); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *stageLockPassState) trackPassStaleLockCandidate(genID string, candidate staleLockCandidate) {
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
		s.passStaleLockGens[genID] = candidate
		if genID > s.passMaxTrackedGen {
			s.passMaxTrackedGen = genID
		}
		return
	}
	s.passCandidateOverflow = true
	maxGen := ""
	for existing := range s.passStaleLockGens {
		if existing > maxGen {
			maxGen = existing
		}
	}
	if maxGen != "" && genID < maxGen {
		delete(s.passStaleLockGens, maxGen)
		s.passStaleLockGens[genID] = candidate
		s.passMaxTrackedGen = ""
		for existing := range s.passStaleLockGens {
			if existing > s.passMaxTrackedGen {
				s.passMaxTrackedGen = existing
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
	s.passStaleLockGens = make(map[string]staleLockCandidate)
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
	a.stageChildBindingName = ""
	a.stageChildGenID = ""
	a.stageChildKind = 0
	a.stageChildInfo = nil
	a.stageChildLockInfo = nil
	a.stageChildUnexpected = false
	a.stageChildBindingUnlinked = false
	a.stageChildBindingIncomplete = false
	a.stageChildBindingPreIdentity = false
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
