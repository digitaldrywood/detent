//go:build !windows

package update

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/digitaldrywood/detent/internal/instancelock"

	"golang.org/x/sys/unix"
)

const removeStageBindingInsideQuarantine = true

func removeEmptyStageDir(path string, expected os.FileInfo, hasBinding, alreadyDeleting bool, lock *instancelock.Lock, hooks stageDirRemoveHooks) error {
	if expected == nil || path == "" {
		return errStageDirIdentityMismatch
	}
	expectedStat, ok := expected.Sys().(*syscall.Stat_t)
	if !ok || expectedStat == nil {
		return errStageDirIdentityMismatch
	}
	expectedDev, expectedIno := syscallStatDevIno(expectedStat)
	parentDir := filepath.Dir(path)
	parentFD, err := unix.Open(parentDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	defer func() {
		discardUpdateError(unix.Close(parentFD))
	}()
	baseName := filepath.Base(path)
	curStat, err := fstatatNoFollow(parentFD, baseName)
	if err != nil {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	if !sameUnixStageDirStat(curStat, expectedStat) {
		return errStageDirIdentityMismatch
	}
	if hooks.afterIdentityCheck != nil {
		hooks.afterIdentityCheck(path)
	}
	if alreadyDeleting {
		if hooks.beforeDeletingRemove != nil {
			if err := hooks.beforeDeletingRemove(path); err != nil {
				return err
			}
		}
		return unlinkVerifiedEmptyStageDir(parentFD, path, baseName, expectedStat, expectedDev, expectedIno, lock)
	}
	quarantineName, err := newStageQuarantineName(baseName)
	if err != nil {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	var prevMeta string
	if lock != nil {
		prevMeta = lock.Metadata()
	}
	preRenameRec := stageQuarantineRecord{
		phase:          stageQuarantinePending,
		quarantineName: quarantineName,
		restoreName:    baseName,
		dev:            expectedDev,
		ino:            expectedIno,
	}
	if lock != nil {
		if err := setStageQuarantineRecord(lock, preRenameRec); err != nil {
			return &os.PathError{Op: "remove", Path: path, Err: err}
		}
	}
	if err := renameatNoReplace(parentFD, baseName, quarantineName); err != nil {
		if lock != nil {
			discardUpdateError(lock.SetMetadata(prevMeta))
		}
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	if hooks.afterQuarantineMove != nil {
		if err := hooks.afterQuarantineMove(path, filepath.Join(parentDir, quarantineName)); err != nil {
			return err
		}
	}
	movedStat, err := fstatatNoFollow(parentFD, quarantineName)
	if err != nil {
		restoreErr := renameatNoReplace(parentFD, quarantineName, baseName)
		if lock != nil && (restoreErr == nil || errors.Is(restoreErr, unix.ENOENT)) {
			discardUpdateError(lock.SetMetadata(prevMeta))
		}
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	if !sameUnixStageDirStat(movedStat, expectedStat) {
		restoreErr := renameatNoReplace(parentFD, quarantineName, baseName)
		if lock != nil && (restoreErr == nil || errors.Is(restoreErr, unix.ENOENT)) {
			discardUpdateError(clearStageQuarantineRecord(lock))
		}
		if restoreErr != nil {
			return errors.Join(errStageDirIdentityMismatch, errStageDirRestoreFailed, &os.PathError{Op: "rename", Path: path, Err: restoreErr})
		}
		return errStageDirIdentityMismatch
	}
	if lock != nil {
		deletingRec := stageQuarantineRecord{
			phase:          stageQuarantineDeleting,
			quarantineName: quarantineName,
			restoreName:    baseName,
			dev:            expectedDev,
			ino:            expectedIno,
		}
		if err := setStageQuarantineRecord(lock, deletingRec); err != nil {
			restoreErr := renameatNoReplace(parentFD, quarantineName, baseName)
			if restoreErr == nil || errors.Is(restoreErr, unix.ENOENT) {
				discardUpdateError(clearStageQuarantineRecord(lock))
			}
			return &os.PathError{Op: "remove", Path: path, Err: err}
		}
	}
	if hasBinding {
		qFD, err := unix.Openat(parentFD, quarantineName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return &os.PathError{Op: "remove", Path: path, Err: err}
		}
		var qStat unix.Stat_t
		fstatErr := unix.Fstat(qFD, &qStat)
		if fstatErr != nil || !sameUnixStageDirStat(qStat, expectedStat) {
			discardUpdateError(unix.Close(qFD))
			if fstatErr != nil {
				return &os.PathError{Op: "remove", Path: path, Err: fstatErr}
			}
			return errStageDirIdentityMismatch
		}
		unlinkBindErr := unix.Unlinkat(qFD, stageBindingFileName, 0)
		closeQErr := unix.Close(qFD)
		if unlinkBindErr != nil && !errors.Is(unlinkBindErr, unix.ENOENT) {
			return errors.Join(&os.PathError{Op: "remove", Path: filepath.Join(path, stageBindingFileName), Err: unlinkBindErr}, closeQErr)
		}
		if closeQErr != nil {
			return &os.PathError{Op: "remove", Path: path, Err: closeQErr}
		}
		if hooks.afterBindingUnlink != nil {
			if err := hooks.afterBindingUnlink(path, filepath.Join(parentDir, quarantineName)); err != nil {
				return err
			}
		}
		return unlinkVerifiedEmptyStageDir(parentFD, path, quarantineName, expectedStat, expectedDev, expectedIno, lock)
	}
	if err := unix.Unlinkat(parentFD, quarantineName, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	if lock != nil {
		discardUpdateError(clearStageQuarantineRecord(lock))
	}
	return nil
}

func unlinkVerifiedEmptyStageDir(parentFD int, path, targetName string, expectedStat *syscall.Stat_t, expectedDev, expectedIno uint64, lock *instancelock.Lock) error {
	unlinkName, err := newStageQuarantineName(targetName)
	if err != nil {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	var prevMeta string
	if lock != nil {
		prevMeta = lock.Metadata()
		moveRec := stageQuarantineRecord{
			phase:          stageQuarantineDeletingMove,
			quarantineName: unlinkName,
			restoreName:    targetName,
			dev:            expectedDev,
			ino:            expectedIno,
		}
		if err := setStageQuarantineRecord(lock, moveRec); err != nil {
			return &os.PathError{Op: "remove", Path: path, Err: err}
		}
	}
	if err := renameatNoReplace(parentFD, targetName, unlinkName); err != nil {
		if lock != nil {
			if errors.Is(err, unix.ENOENT) {
				discardUpdateError(clearStageQuarantineRecord(lock))
			} else {
				discardUpdateError(lock.SetMetadata(prevMeta))
			}
		}
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	movedStat, err := fstatatNoFollow(parentFD, unlinkName)
	if err != nil {
		restoreErr := renameatNoReplace(parentFD, unlinkName, targetName)
		if lock != nil && (restoreErr == nil || errors.Is(restoreErr, unix.ENOENT)) {
			discardUpdateError(lock.SetMetadata(prevMeta))
		}
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	if !sameUnixStageDirStat(movedStat, expectedStat) {
		restoreErr := renameatNoReplace(parentFD, unlinkName, targetName)
		if lock != nil && (restoreErr == nil || errors.Is(restoreErr, unix.ENOENT)) {
			discardUpdateError(clearStageQuarantineRecord(lock))
		}
		if restoreErr != nil {
			return errors.Join(errStageDirIdentityMismatch, errStageDirRestoreFailed, &os.PathError{Op: "rename", Path: path, Err: restoreErr})
		}
		return errStageDirIdentityMismatch
	}
	if lock != nil {
		deletingRec := stageQuarantineRecord{
			phase:          stageQuarantineDeleting,
			quarantineName: unlinkName,
			restoreName:    unlinkName,
			dev:            expectedDev,
			ino:            expectedIno,
		}
		if err := setStageQuarantineRecord(lock, deletingRec); err != nil {
			return &os.PathError{Op: "remove", Path: path, Err: err}
		}
	}
	if err := unix.Unlinkat(parentFD, unlinkName, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	if lock != nil {
		discardUpdateError(clearStageQuarantineRecord(lock))
	}
	return nil
}

func restoreQuarantinedEntry(stageDir, quarantineName, origBaseName string) error {
	parentFD, err := unix.Open(stageDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return &os.PathError{Op: "rename", Path: filepath.Join(stageDir, quarantineName), Err: err}
	}
	defer func() {
		discardUpdateError(unix.Close(parentFD))
	}()
	if err := renameatNoReplace(parentFD, quarantineName, origBaseName); err != nil {
		return &os.PathError{Op: "rename", Path: filepath.Join(stageDir, quarantineName), Err: err}
	}
	return nil
}

func fstatatNoFollow(parentFD int, name string) (unix.Stat_t, error) {
	var stat unix.Stat_t
	err := unix.Fstatat(parentFD, name, &stat, unix.AT_SYMLINK_NOFOLLOW)
	return stat, err
}

func sameUnixStageDirStat(cur unix.Stat_t, expected *syscall.Stat_t) bool {
	return cur.Mode&unix.S_IFMT == unix.S_IFDIR && cur.Dev == expected.Dev && cur.Ino == expected.Ino
}

func toUint64[T ~int32 | ~uint32 | ~int64 | ~uint64](v T) uint64 {
	return uint64(v)
}

func syscallStatDevIno(stat *syscall.Stat_t) (uint64, uint64) {
	return toUint64(stat.Dev), stat.Ino
}

func stageDirIdentityIDs(_ *os.File, info os.FileInfo) (uint64, uint64, bool) {
	if info == nil || !info.IsDir() {
		return 0, 0, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat == nil {
		return 0, 0, false
	}
	dev, ino := syscallStatDevIno(stat)
	return dev, ino, true
}

func matchesStageDirIdentity(dir *os.File, info os.FileInfo, dev, ino uint64) bool {
	gotDev, gotIno, ok := stageDirIdentityIDs(dir, info)
	return ok && gotDev == dev && gotIno == ino
}

func newStageQuarantineName(baseName string) (string, error) {
	origBaseName := baseName
	if _, _, _, parsedOrig, ok := parseQuarantinedStagingEntry(baseName); ok {
		origBaseName = parsedOrig
	}
	for range 4 {
		token, err := newStagingGenerationID()
		if err != nil {
			return "", err
		}
		candidate := origBaseName + stagingQuarantineSuffix + token[:stagingIDHexLen]
		if candidate != baseName {
			return candidate, nil
		}
	}
	return "", errors.New("generate distinct quarantine name")
}

func isStageDirNotDirError(err error) bool {
	return errors.Is(err, syscall.ENOTDIR)
}
