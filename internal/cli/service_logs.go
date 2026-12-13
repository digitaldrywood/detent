package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/service"
)

const (
	serviceLogRetentionInterval         = time.Second
	serviceLogExcessBackupPassLimit     = 64
	serviceLogSlotMarkerMaxBytes        = 512
	serviceLogCompactOverwriteChunkSize = 64 * 1024
)

type serviceLog struct {
	path                         string
	stream                       *os.File
	pruneRoot                    *os.Root
	pruneDir                     *os.File
	rotateProbeIndex             int
	rotateGapIndex               int
	rotateEvictGap               bool
	rotateProbedSlots            []os.FileInfo
	onBackupProbe                func(name string)
	onPublishAfterMove           func(name string) error
	onPublishAfterTruncate       func(snapshotName string) error
	onTrimBeforeRename           func(name string) error
	onTrimAfterRename            func(name string) error
	onCompactAfterTruncate       func(snapshotName string) error
	onCompactAfterPublish        func(snapshotName string) error
	onCompactAfterOverwriteChunk func(snapshotName string, written int64) error
	onCompactAfterRestore        func(snapshotName string) error
	fileIdentity                 func(*os.File, os.FileInfo) (string, bool)
}

type excessBackupCandidate struct {
	name  string
	index int
	info  os.FileInfo
}

type oversizedBackupCandidate struct {
	index int
	info  os.FileInfo
}

type backupSlotSnapshot struct {
	slots      []os.FileInfo
	firstGap   int
	maxBackups int
}

func (log *serviceLog) resetRotateState() {
	log.rotateProbeIndex = 0
	log.rotateGapIndex = 0
	log.rotateEvictGap = false
	log.rotateProbedSlots = nil
}

func (log *serviceLog) probedSlotInfo(index int) os.FileInfo {
	if index < 1 || index > len(log.rotateProbedSlots) {
		return nil
	}
	return log.rotateProbedSlots[index-1]
}

func (log *serviceLog) rotateStateValid(maxBackups int) bool {
	if log.rotateGapIndex > maxBackups || log.rotateProbeIndex > maxBackups {
		return false
	}
	if log.rotateGapIndex == 0 {
		if log.rotateProbeIndex == 0 {
			return len(log.rotateProbedSlots) == 0
		}
		return log.rotateProbeIndex > 1 && len(log.rotateProbedSlots) == log.rotateProbeIndex-1
	}
	expectedSlots := log.rotateGapIndex - 1
	if log.rotateEvictGap {
		expectedSlots = log.rotateGapIndex
	}
	return len(log.rotateProbedSlots) == expectedSlots
}

func (log *serviceLog) closePruneHandles() error {
	var err error
	if log.pruneDir != nil {
		err = errors.Join(err, log.pruneDir.Close())
		log.pruneDir = nil
	}
	if log.pruneRoot != nil {
		err = errors.Join(err, log.pruneRoot.Close())
		log.pruneRoot = nil
	}
	return err
}

func (log *serviceLog) close() error {
	err := log.closePruneHandles()
	log.resetRotateState()
	return err
}

func startBootServiceLogRetention(ctx context.Context, cfg BootConfig) func() {
	manager := cfg.serviceManager
	if !cfg.serviceManagerSet {
		manager = service.ManagerFromProcessEnvironment(runtime.GOOS, os.LookupEnv)
	}
	stdout, stderr := cfg.serviceStdout, cfg.serviceStderr
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}
	return startServiceLogRetentionWithInterval(ctx, string(manager), cfg.Global.Path, runtimeLogRotation(cfg.Runtime), stdout, stderr, cfg.serviceLogRetentionInterval)
}

func startServiceLogRetention(ctx context.Context, manager, configPath string, rotation logRotation, stdout, stderr *os.File) func() {
	return startServiceLogRetentionWithInterval(ctx, manager, configPath, rotation, stdout, stderr, serviceLogRetentionInterval)
}

func startServiceLogRetentionWithInterval(ctx context.Context, manager, configPath string, rotation logRotation, stdout, stderr *os.File, interval time.Duration) func() {
	if manager != string(service.ManagerLaunchd) && manager != string(service.ManagerSystemd) && manager != string(service.ManagerScheduledTask) {
		return func() {}
	}
	if strings.TrimSpace(configPath) == "" {
		return func() {}
	}
	if interval <= 0 {
		interval = serviceLogRetentionInterval
	}
	if rotation.MaxSizeBytes <= 0 {
		rotation.MaxSizeBytes = int64(defaultRuntimeLogMaxSizeBytes)
	}
	if rotation.MaxBackups <= 0 {
		rotation.MaxBackups = defaultRuntimeLogMaxBackups
	}
	outPath, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
	logs := []serviceLog{{path: outPath, stream: stdout}, {path: errPath, stream: stderr}}
	retain := func(allowUnmarkedUpgrade bool) {
		for i := range logs {
			if err := logs[i].retainWithOptions(rotation, io.Copy, allowUnmarkedUpgrade); err != nil {
				slog.WarnContext(ctx, "retain service log failed", "path", logs[i].path, "error", err)
			}
		}
	}
	retain(true)
	retentionCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			for i := range logs {
				if err := logs[i].close(); err != nil {
					slog.WarnContext(ctx, "close service log directory failed", "path", logs[i].path, "error", err)
				}
			}
		}()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-retentionCtx.Done():
				return
			case <-ticker.C:
				retain(false)
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (log *serviceLog) resolveFileIdentity(file *os.File, info os.FileInfo) (string, bool) {
	if log.fileIdentity != nil {
		return log.fileIdentity(file, info)
	}
	return service.FileIdentity(file, info)
}

func (log *serviceLog) retain(rotation logRotation) error {
	return log.retainWithCopy(rotation, io.Copy)
}

func (log *serviceLog) retainWithCopy(rotation logRotation, copySnapshot func(io.Writer, io.Reader) (int64, error)) error {
	return log.retainWithOptions(rotation, copySnapshot, false)
}

func (log *serviceLog) retainWithOptions(rotation logRotation, copySnapshot func(io.Writer, io.Reader) (int64, error), allowUnmarkedUpgrade bool) (retErr error) {
	if log.stream == nil {
		return nil
	}
	streamInfo, err := log.stream.Stat()
	if err != nil {
		return err
	}
	if !streamInfo.Mode().IsRegular() {
		return nil
	}
	if !service.SingleLinkFile(log.stream, streamInfo) {
		return log.close()
	}
	dir := filepath.Dir(log.path)
	dirInfo, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return log.close()
	}
	if err != nil {
		return errors.Join(err, log.close())
	}
	if !dirInfo.IsDir() {
		return log.close()
	}
	info, err := os.Lstat(log.path)
	if errors.Is(err, os.ErrNotExist) {
		return log.close()
	}
	if err != nil {
		return err
	}
	if !service.SingleLinkFileInfo(info) || !os.SameFile(info, streamInfo) {
		return log.close()
	}
	streamID, ok := log.resolveFileIdentity(log.stream, streamInfo)
	if !ok || streamID == "" {
		return log.close()
	}
	dirRoot, ok, err := openOwnedLogRoot(dir, dirInfo)
	if err != nil {
		return errors.Join(err, log.close())
	}
	if !ok {
		return log.close()
	}
	defer func() {
		retErr = errors.Join(retErr, dirRoot.Close())
	}()
	base := filepath.Base(log.path)
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return log.close()
	}
	installID, ownedActive, err := ensureActiveLogIdentityInRoot(dir, dirInfo, dirRoot, base, streamID, streamInfo)
	if err != nil {
		return errors.Join(err, log.close())
	}
	if !ownedActive {
		if allowUnmarkedUpgrade {
			if upgradeErr := upgradeUnmarkedActiveLogInRoot(dir, dirInfo, dirRoot, base, installID, streamInfo); upgradeErr != nil {
				return errors.Join(upgradeErr, log.close())
			}
		}
		return log.close()
	}
	recoveredCompact, owned, err := log.recoverPendingCompactInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, rotation.MaxSizeBytes)
	if err != nil {
		return err
	}
	if !owned {
		return nil
	}
	if recoveredCompact {
		refreshedInfo, statErr := log.stream.Stat()
		if statErr != nil {
			return statErr
		}
		if !service.SingleLinkFile(log.stream, refreshedInfo) || !os.SameFile(refreshedInfo, streamInfo) {
			return log.close()
		}
		streamInfo = refreshedInfo
		info = refreshedInfo
	}
	oversized, pruneErr := log.scanAndPruneLogBackups(dirInfo, streamInfo, rotation)
	needRotate := info.Size() > rotation.MaxSizeBytes
	if !needRotate {
		log.resetRotateState()
	}
	if !needRotate && len(oversized) == 0 {
		return pruneErr
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return errors.Join(pruneErr, log.close())
	}
	if needRotate {
		owned, shiftedMin, shiftedMax, removedMax, err := log.rotateActiveInRoot(dir, dirInfo, dirRoot, base, installID, streamInfo, rotation, copySnapshot)
		if err != nil {
			return errors.Join(pruneErr, err)
		}
		if !owned {
			return pruneErr
		}
		shifted := oversized[:0]
		for _, candidate := range oversized {
			if removedMax && candidate.index == rotation.MaxBackups {
				continue
			}
			if shiftedMin > 0 && candidate.index >= shiftedMin && candidate.index <= shiftedMax {
				candidate.index++
			}
			shifted = append(shifted, candidate)
		}
		oversized = shifted
	}
	if len(oversized) > 0 {
		if err := log.trimOversizedLogBackupsInRoot(dir, dirInfo, dirRoot, base, installID, streamInfo, oversized, rotation.MaxSizeBytes, copySnapshot); err != nil {
			return errors.Join(pruneErr, err)
		}
	}
	return pruneErr
}

func (log *serviceLog) rotateActiveInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	installID string,
	streamInfo os.FileInfo,
	rotation logRotation,
	copySnapshot func(io.Writer, io.Reader) (int64, error),
) (owned bool, shiftedMin, shiftedMax int, removedMax bool, retErr error) {
	if rotation.MaxBackups < 1 {
		log.resetRotateState()
		return true, 0, 0, false, nil
	}
	streamID, ok := log.resolveFileIdentity(log.stream, streamInfo)
	if !ok {
		return false, 0, 0, false, log.close()
	}
	if !log.rotateStateValid(rotation.MaxBackups) {
		log.resetRotateState()
	}
	if log.rotateGapIndex == 0 && log.rotateProbeIndex <= 1 {
		recovered, owned, err := log.recoverPendingTruncateInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, rotation.MaxSizeBytes)
		if err != nil {
			log.resetRotateState()
			return owned, 0, 0, false, err
		}
		if !owned {
			return false, 0, 0, false, nil
		}
		if recovered {
			return true, 0, 0, false, nil
		}
	}
	remaining := serviceLogExcessBackupPassLimit
	if log.rotateGapIndex == 0 {
		startIndex := log.rotateProbeIndex
		if startIndex < 1 {
			startIndex = 1
		}
		for index := startIndex; index <= rotation.MaxBackups && remaining > 0; index++ {
			name := rotatedLogPath(base, index)
			if log.onBackupProbe != nil {
				log.onBackupProbe(name)
			}
			remaining--
			info, err := dirRoot.Lstat(name)
			if errors.Is(err, os.ErrNotExist) {
				log.rotateGapIndex = index
				log.rotateProbeIndex = 0
				log.rotateEvictGap = false
				break
			}
			if err != nil {
				log.resetRotateState()
				return true, 0, 0, false, err
			}
			if !info.Mode().IsRegular() || !service.SingleLinkInRoot(dirRoot, name, info) {
				owned, err := log.compactActiveInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, rotation.MaxSizeBytes, copySnapshot)
				return owned, 0, 0, false, err
			}
			mismatched, needsOwnedRecord, err := inspectBackupSlotMarkerInRoot(dirRoot, base, installID, index, name, info, false)
			if err != nil {
				log.resetRotateState()
				return true, 0, 0, false, err
			}
			if mismatched {
				owned, err := log.compactActiveInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, rotation.MaxSizeBytes, copySnapshot)
				return owned, 0, 0, false, err
			}
			if needsOwnedRecord {
				recorded, err := recordOwnedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, index, name, info)
				if err != nil {
					log.resetRotateState()
					return true, 0, 0, false, err
				}
				if !recorded {
					return false, 0, 0, false, log.close()
				}
			}
			log.rotateProbedSlots = append(log.rotateProbedSlots, info)
			if index == rotation.MaxBackups {
				log.rotateGapIndex = rotation.MaxBackups
				log.rotateProbeIndex = 0
				log.rotateEvictGap = true
				break
			}
			log.rotateProbeIndex = index + 1
		}
		if log.rotateGapIndex == 0 {
			return true, 0, 0, false, nil
		}
	}
	neededForFinish := log.rotateGapIndex - 1
	if log.rotateEvictGap {
		neededForFinish++
	}
	if neededForFinish > remaining {
		if remaining == 0 || neededForFinish <= serviceLogExcessBackupPassLimit {
			return true, 0, 0, false, nil
		}
		if log.rotateEvictGap {
			checkStart := max(1, log.rotateGapIndex-serviceLogExcessBackupPassLimit+1)
			sameSlots, err := sameProbedSlotsInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, checkStart, log.rotateProbedSlots[checkStart-1:log.rotateGapIndex])
			if err != nil || !sameSlots {
				return false, 0, 0, false, errors.Join(err, log.close())
			}
			if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) || !service.SingleLinkFile(log.stream, streamInfo) {
				return false, 0, 0, false, log.close()
			}
			maxName := rotatedLogPath(base, log.rotateGapIndex)
			if log.onBackupProbe != nil {
				log.onBackupProbe(maxName)
			}
			remaining--
			if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) || !service.SingleLinkFile(log.stream, streamInfo) {
				return false, 0, 0, false, log.close()
			}
			info, err := dirRoot.Lstat(maxName)
			if errors.Is(err, os.ErrNotExist) {
				return false, 0, 0, false, log.close()
			}
			if err != nil {
				log.resetRotateState()
				return true, 0, 0, false, err
			}
			if !info.Mode().IsRegular() {
				log.resetRotateState()
				return true, 0, 0, false, fmt.Errorf("log backup %s is not a regular file", maxName)
			}
			if !service.SingleLinkInRoot(dirRoot, maxName, info) {
				log.resetRotateState()
				return true, 0, 0, false, fmt.Errorf("log backup %s has multiple links", maxName)
			}
			evictInfo := log.probedSlotInfo(log.rotateGapIndex)
			if !sameBackupSlotInfo(info, evictInfo) {
				recordErr := recordMismatchedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, log.rotateGapIndex, maxName)
				return false, 0, 0, false, errors.Join(recordErr, log.close())
			}
			mismatched, err := isKnownMismatchedBackupInRoot(dirRoot, base, installID, log.rotateGapIndex, maxName, info)
			if err != nil {
				log.resetRotateState()
				return true, 0, 0, false, err
			}
			if mismatched {
				return false, 0, 0, false, log.close()
			}
			activeMatches, err := activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
			if err != nil {
				log.resetRotateState()
				return true, 0, 0, false, err
			}
			if !activeMatches {
				return false, 0, 0, false, log.close()
			}
			if err := dirRoot.Remove(maxName); err != nil && !errors.Is(err, os.ErrNotExist) {
				log.resetRotateState()
				return true, 0, 0, false, err
			}
			removedMax = true
			if err := removeServiceLogSlotMarkerInRoot(dir, dirInfo, dirRoot, base, installID, streamInfo, log.rotateGapIndex); err != nil {
				log.resetRotateState()
				return true, 0, 0, removedMax, err
			}
			log.rotateEvictGap = false
			log.rotateProbedSlots = log.rotateProbedSlots[:log.rotateGapIndex-1]
		}
		for remaining > 0 && log.rotateGapIndex > 1 {
			if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) || !service.SingleLinkFile(log.stream, streamInfo) {
				return false, shiftedMin, shiftedMax, removedMax, log.close()
			}
			toName := rotatedLogPath(base, log.rotateGapIndex)
			if _, err := dirRoot.Lstat(toName); !errors.Is(err, os.ErrNotExist) {
				if err != nil {
					log.resetRotateState()
					return true, shiftedMin, shiftedMax, removedMax, err
				}
				recordErr := recordMismatchedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, log.rotateGapIndex, toName)
				return false, shiftedMin, shiftedMax, removedMax, errors.Join(recordErr, log.close())
			}
			fromIndex := log.rotateGapIndex - 1
			fromName := rotatedLogPath(base, fromIndex)
			if log.onBackupProbe != nil {
				log.onBackupProbe(fromName)
			}
			remaining--
			if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) || !service.SingleLinkFile(log.stream, streamInfo) {
				return false, shiftedMin, shiftedMax, removedMax, log.close()
			}
			info, err := dirRoot.Lstat(fromName)
			if errors.Is(err, os.ErrNotExist) {
				return false, shiftedMin, shiftedMax, removedMax, log.close()
			}
			if err != nil {
				log.resetRotateState()
				return true, shiftedMin, shiftedMax, removedMax, err
			}
			if !info.Mode().IsRegular() {
				log.resetRotateState()
				return true, shiftedMin, shiftedMax, removedMax, fmt.Errorf("log backup %s is not a regular file", fromName)
			}
			if !service.SingleLinkInRoot(dirRoot, fromName, info) {
				log.resetRotateState()
				return true, shiftedMin, shiftedMax, removedMax, fmt.Errorf("log backup %s has multiple links", fromName)
			}
			expected := log.probedSlotInfo(fromIndex)
			if !sameBackupSlotInfo(info, expected) {
				recordErr := recordMismatchedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, fromIndex, fromName)
				return false, shiftedMin, shiftedMax, removedMax, errors.Join(recordErr, log.close())
			}
			mismatched, err := isKnownMismatchedBackupInRoot(dirRoot, base, installID, fromIndex, fromName, info)
			if err != nil {
				log.resetRotateState()
				return true, shiftedMin, shiftedMax, removedMax, err
			}
			if mismatched {
				return false, shiftedMin, shiftedMax, removedMax, log.close()
			}
			activeMatches, err := activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
			if err != nil {
				log.resetRotateState()
				return true, shiftedMin, shiftedMax, removedMax, err
			}
			if !activeMatches {
				return false, shiftedMin, shiftedMax, removedMax, log.close()
			}
			toIndex := log.rotateGapIndex
			recorded, err := recordOwnedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, toIndex, fromName, info)
			if err != nil {
				log.resetRotateState()
				return true, shiftedMin, shiftedMax, removedMax, err
			}
			if !recorded {
				return false, shiftedMin, shiftedMax, removedMax, log.close()
			}
			if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) || !service.SingleLinkFile(log.stream, streamInfo) {
				return false, shiftedMin, shiftedMax, removedMax, log.close()
			}
			activeMatches, err = activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
			if err != nil {
				log.resetRotateState()
				return true, shiftedMin, shiftedMax, removedMax, err
			}
			if !activeMatches {
				return false, shiftedMin, shiftedMax, removedMax, log.close()
			}
			if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, fromName, info) {
				recordErr := recordMismatchedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, fromIndex, fromName)
				return false, shiftedMin, shiftedMax, removedMax, errors.Join(recordErr, log.close())
			}
			if err := moveFileNoReplaceInRoot(dirRoot, fromName, toName); err != nil {
				if errors.Is(err, os.ErrExist) {
					recordErr := recordMismatchedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, toIndex, toName)
					return false, shiftedMin, shiftedMax, removedMax, errors.Join(recordErr, log.close())
				}
				if errors.Is(err, os.ErrNotExist) {
					return false, shiftedMin, shiftedMax, removedMax, log.close()
				}
				log.resetRotateState()
				return true, shiftedMin, shiftedMax, removedMax, err
			}
			if shiftedMax == 0 {
				shiftedMax = fromIndex
			}
			shiftedMin = fromIndex
			log.rotateGapIndex = fromIndex
			log.rotateProbedSlots = log.rotateProbedSlots[:fromIndex-1]
			if err := removeServiceLogSlotMarkerInRoot(dir, dirInfo, dirRoot, base, installID, streamInfo, fromIndex); err != nil {
				log.resetRotateState()
				return true, shiftedMin, shiftedMax, removedMax, err
			}
		}
		if log.rotateGapIndex > 1 {
			return true, shiftedMin, shiftedMax, removedMax, nil
		}
	}
	backups := backupSlotSnapshot{
		slots:      log.rotateProbedSlots,
		maxBackups: log.rotateGapIndex,
	}
	if !log.rotateEvictGap {
		backups.firstGap = log.rotateGapIndex
	}
	sameSlots, err := sameBackupSlotsInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, backups)
	if err != nil || !sameSlots {
		return false, shiftedMin, shiftedMax, removedMax, errors.Join(err, log.close())
	}
	backupName, backupInfo, copiedEnd, tailSHA256, owned, err := log.stageRotateSnapshotInRoot(dir, dirInfo, dirRoot, base, streamInfo, rotation.MaxSizeBytes, copySnapshot)
	if err != nil {
		if owned {
			log.resetRotateState()
		}
		return owned, shiftedMin, shiftedMax, removedMax, err
	}
	if !owned {
		return false, shiftedMin, shiftedMax, removedMax, nil
	}
	backupPublished := false
	defer func() {
		if !backupPublished {
			retErr = errors.Join(retErr, removeOwnedSnapshotInRoot(dir, dirInfo, dirRoot, backupName, backupInfo))
		}
		log.resetRotateState()
	}()
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, backupName, backupInfo) {
		return false, shiftedMin, shiftedMax, removedMax, log.close()
	}
	activeMatches, err := activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
	if err != nil {
		return true, shiftedMin, shiftedMax, removedMax, err
	}
	if !activeMatches {
		return false, shiftedMin, shiftedMax, removedMax, log.close()
	}
	rotated, finalShiftedMax, finalRemovedMax, err := rotateLogBackupsInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, backups)
	if err != nil {
		if !rotated {
			return false, shiftedMin, shiftedMax, removedMax, errors.Join(err, log.close())
		}
		return true, shiftedMin, shiftedMax, removedMax, err
	}
	if !rotated {
		return false, shiftedMin, shiftedMax, removedMax, log.close()
	}
	if finalShiftedMax > 0 {
		shiftedMin = 1
		if finalShiftedMax > shiftedMax {
			shiftedMax = finalShiftedMax
		}
	}
	removedMax = removedMax || finalRemovedMax
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, backupName, backupInfo) {
		return false, shiftedMin, shiftedMax, removedMax, log.close()
	}
	activeMatches, err = activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
	if err != nil {
		return true, shiftedMin, shiftedMax, removedMax, err
	}
	if !activeMatches {
		return false, shiftedMin, shiftedMax, removedMax, log.close()
	}
	if _, err := dirRoot.Lstat(rotatedLogPath(base, 1)); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return true, shiftedMin, shiftedMax, removedMax, err
		}
		recordErr := recordMismatchedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, 1, rotatedLogPath(base, 1))
		return false, shiftedMin, shiftedMax, removedMax, errors.Join(recordErr, log.close())
	}
	var recorded bool
	if backupInfo.Size() > 0 && tailSHA256 != "" {
		recorded, err = recordOwnedBackupPendingTruncateInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, backupName, backupInfo, copiedEnd, tailSHA256)
	} else {
		recorded, err = recordOwnedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, 1, backupName, backupInfo)
	}
	if err != nil {
		return true, shiftedMin, shiftedMax, removedMax, err
	}
	if !recorded {
		return false, shiftedMin, shiftedMax, removedMax, log.close()
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, backupName, backupInfo) {
		return false, shiftedMin, shiftedMax, removedMax, log.close()
	}
	activeMatches, err = activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
	if err != nil {
		return true, shiftedMin, shiftedMax, removedMax, err
	}
	if !activeMatches {
		return false, shiftedMin, shiftedMax, removedMax, log.close()
	}
	if err := moveFileNoReplaceInRoot(dirRoot, backupName, rotatedLogPath(base, 1)); err != nil {
		if errors.Is(err, os.ErrExist) {
			recordErr := recordMismatchedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, 1, rotatedLogPath(base, 1))
			return false, shiftedMin, shiftedMax, removedMax, errors.Join(recordErr, log.close())
		}
		if errors.Is(err, os.ErrNotExist) {
			return false, shiftedMin, shiftedMax, removedMax, log.close()
		}
		return true, shiftedMin, shiftedMax, removedMax, err
	}
	backupPublished = true
	if log.onPublishAfterMove != nil {
		if err := log.onPublishAfterMove(rotatedLogPath(base, 1)); err != nil {
			return true, shiftedMin, shiftedMax, removedMax, err
		}
	}
	owned, err = log.finishPendingTruncateInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, backupInfo, copiedEnd, rotation.MaxSizeBytes)
	if err != nil {
		return owned, shiftedMin, shiftedMax, removedMax, err
	}
	if !owned {
		return false, shiftedMin, shiftedMax, removedMax, nil
	}
	return true, shiftedMin, shiftedMax, removedMax, nil
}

func (log *serviceLog) finishPendingTruncateInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	installID string,
	streamID string,
	streamInfo os.FileInfo,
	slot1Info os.FileInfo,
	copiedEnd int64,
	maxSizeBytes int64,
) (owned bool, retErr error) {
	carryover, owned, err := log.readAppendedTailInRoot(dir, dirInfo, dirRoot, base, streamInfo, copiedEnd, maxSizeBytes)
	if err != nil {
		return owned, err
	}
	if !owned {
		return false, nil
	}
	owned, err = log.verifyPublishedSlot1InRoot(dir, dirInfo, dirRoot, base, installID, slot1Info)
	if err != nil || !owned {
		return owned, err
	}
	var snapName string
	var snapInfo os.FileInfo
	truncated := false
	if len(carryover) > 0 {
		snapName, snapInfo, owned, err = stageCombinedCompactSnapshotInRoot(dir, dirInfo, dirRoot, base, streamID, "", nil, carryover, maxSizeBytes)
		if err != nil {
			return owned, err
		}
		if !owned {
			return false, log.close()
		}
		defer func() {
			if truncated {
				return
			}
			retErr = errors.Join(retErr, removeOwnedSnapshotInRoot(dir, dirInfo, dirRoot, snapName, snapInfo))
		}()
		recorded, err := writeServiceLogCompactMarkerInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, snapName, snapInfo, 0, 0, "")
		if err != nil {
			return true, err
		}
		if !recorded {
			return false, log.close()
		}
		defer func() {
			if truncated {
				return
			}
			retErr = errors.Join(retErr, removeServiceLogCompactMarkerInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo))
		}()
	}
	owned, err = log.truncateActiveInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo)
	if err != nil || !owned {
		return owned, err
	}
	truncated = true
	if log.onPublishAfterTruncate != nil {
		if err := log.onPublishAfterTruncate(snapName); err != nil {
			return true, err
		}
	}
	if len(carryover) > 0 {
		owned, err = log.finishCompactInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, maxSizeBytes, snapName, snapInfo, 0, 0, "")
		if err != nil || !owned {
			return owned, err
		}
	} else {
		if _, err := log.stream.Seek(0, io.SeekStart); err != nil {
			return true, err
		}
	}
	slot1Name := rotatedLogPath(base, 1)
	if slot1Info != nil && sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, slot1Name, slot1Info) {
		if _, err := recordOwnedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, 1, slot1Name, slot1Info); err != nil {
			return true, err
		}
	}
	return true, nil
}

func (log *serviceLog) compactActiveInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	installID string,
	streamID string,
	streamInfo os.FileInfo,
	maxSizeBytes int64,
	copySnapshot func(io.Writer, io.Reader) (int64, error),
) (owned bool, retErr error) {
	return log.compactActiveInRootWithHooks(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, maxSizeBytes, copySnapshot, true)
}

func (log *serviceLog) compactActiveInRootWithHooks(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	installID string,
	streamID string,
	streamInfo os.FileInfo,
	maxSizeBytes int64,
	copySnapshot func(io.Writer, io.Reader) (int64, error),
	runHooks bool,
) (owned bool, retErr error) {
	log.resetRotateState()
	if maxSizeBytes <= 0 {
		return true, nil
	}
	backupName, backupInfo, copiedEnd, _, owned, err := log.stageRotateSnapshotInRoot(dir, dirInfo, dirRoot, base, streamInfo, maxSizeBytes, copySnapshot)
	if err != nil || !owned {
		return owned, err
	}
	keepSnapshot := false
	defer func() {
		if keepSnapshot {
			return
		}
		retErr = errors.Join(retErr, removeOwnedSnapshotInRoot(dir, dirInfo, dirRoot, backupName, backupInfo))
	}()
	carryover, owned, err := log.readAppendedTailInRoot(dir, dirInfo, dirRoot, base, streamInfo, copiedEnd, maxSizeBytes)
	if err != nil || !owned {
		return owned, err
	}
	if len(carryover) > 0 {
		combinedName, combinedInfo, stillOwned, err := stageCombinedCompactSnapshotInRoot(dir, dirInfo, dirRoot, base, streamID, backupName, backupInfo, carryover, maxSizeBytes)
		if err != nil || !stillOwned {
			return stillOwned, err
		}
		oldName, oldInfo := backupName, backupInfo
		backupName, backupInfo = combinedName, combinedInfo
		if err := removeOwnedSnapshotInRoot(dir, dirInfo, dirRoot, oldName, oldInfo); err != nil {
			return true, err
		}
	}
	recorded, err := writeServiceLogCompactMarkerInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, backupName, backupInfo, 0, 0, "")
	if err != nil {
		return true, err
	}
	if !recorded {
		return false, log.close()
	}
	truncated := false
	defer func() {
		if truncated {
			keepSnapshot = true
			return
		}
		retErr = errors.Join(retErr, removeServiceLogCompactMarkerInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo))
	}()
	owned, err = log.truncateActiveInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo)
	if err != nil || !owned {
		return owned, err
	}
	truncated = true
	if runHooks && log.onCompactAfterTruncate != nil {
		if err := log.onCompactAfterTruncate(backupName); err != nil {
			return true, err
		}
	}
	return log.finishCompactInRootWithHooks(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, maxSizeBytes, backupName, backupInfo, 0, 0, "", runHooks)
}

func (log *serviceLog) finishCompactInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	installID string,
	streamID string,
	streamInfo os.FileInfo,
	maxSizeBytes int64,
	snapName string,
	snapInfo os.FileInfo,
	consumedEnd int64,
	consumedLen int64,
	consumedSHA256 string,
) (bool, error) {
	return log.finishCompactInRootWithHooks(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, maxSizeBytes, snapName, snapInfo, consumedEnd, consumedLen, consumedSHA256, true)
}

func (log *serviceLog) finishCompactInRootWithHooks(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	installID string,
	streamID string,
	streamInfo os.FileInfo,
	maxSizeBytes int64,
	snapName string,
	snapInfo os.FileInfo,
	consumedEnd int64,
	consumedLen int64,
	consumedSHA256 string,
	runHooks bool,
) (bool, error) {
	cleanupCompact := func(name string, info os.FileInfo) error {
		markerErr := removeServiceLogCompactMarkerInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo)
		snapErr := removeOwnedSnapshotInRoot(dir, dirInfo, dirRoot, name, info)
		return errors.Join(markerErr, snapErr)
	}
	curInfo, err := log.stream.Stat()
	if err != nil {
		return true, err
	}
	if !service.SingleLinkFile(log.stream, curInfo) || !os.SameFile(curInfo, streamInfo) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return false, log.close()
	}
	activeMatches, err := activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
	if err != nil {
		return true, err
	}
	if !activeMatches {
		return false, log.close()
	}
	restoreLen := min(snapInfo.Size(), maxSizeBytes)
	restoreSkip := snapInfo.Size() - restoreLen
	if curInfo.Size() == 0 {
		if restoreLen > 0 {
			stillOwned, err := log.restoreCompactSnapshotInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, snapName, snapInfo, restoreSkip, restoreLen)
			if err != nil || !stillOwned {
				return stillOwned, err
			}
		}
		return true, cleanupCompact(snapName, snapInfo)
	}
	if curInfo.Size() >= restoreLen {
		prefixMatch, stillOwned, err := log.compactPrefixMatchesInRoot(dir, dirInfo, dirRoot, base, streamInfo, snapName, snapInfo, restoreSkip, restoreLen)
		if err != nil || !stillOwned {
			return stillOwned, err
		}
		if prefixMatch {
			return true, cleanupCompact(snapName, snapInfo)
		}
	}
	if curInfo.Size() > maxSizeBytes {
		return true, cleanupCompact(snapName, snapInfo)
	}
	startOffset := int64(0)
	if consumedEnd > 0 && consumedLen > 0 && consumedSHA256 != "" {
		matches, stillOwned, err := log.activeMatchesPublishedTailInRoot(dir, dirInfo, dirRoot, base, streamInfo, consumedEnd, consumedLen, consumedSHA256)
		if err != nil || !stillOwned {
			return stillOwned, err
		}
		if matches {
			startOffset = consumedEnd
		}
	}
	if startOffset == 0 && curInfo.Size() >= serviceLogCompactOverwriteChunkSize {
		matchedPrefix, stillOwned, err := log.compactMatchedChunkPrefixInRoot(dir, dirInfo, dirRoot, base, streamInfo, snapName, snapInfo, restoreSkip, serviceLogCompactOverwriteChunkSize)
		if err != nil || !stillOwned {
			return stillOwned, err
		}
		startOffset = matchedPrefix
	}
	publishUnconsumed := func(offset int64) (int64, bool, bool, error) {
		unconsumed, activeEnd, windowLen, windowSHA256, owned, err := log.readAppendedTailWithDigestInRoot(dir, dirInfo, dirRoot, base, streamInfo, offset, maxSizeBytes)
		if err != nil || !owned {
			return offset, false, owned, err
		}
		if len(unconsumed) == 0 {
			return offset, false, true, nil
		}
		combinedName, combinedInfo, owned, err := stageCombinedCompactSnapshotInRoot(dir, dirInfo, dirRoot, base, streamID, snapName, snapInfo, unconsumed, maxSizeBytes)
		if err != nil || !owned {
			return offset, false, owned, err
		}
		recorded, err := writeServiceLogCompactMarkerInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, combinedName, combinedInfo, activeEnd, windowLen, windowSHA256)
		if err != nil {
			return offset, false, true, errors.Join(err, removeOwnedSnapshotInRoot(dir, dirInfo, dirRoot, combinedName, combinedInfo))
		}
		if !recorded {
			return offset, false, false, errors.Join(removeOwnedSnapshotInRoot(dir, dirInfo, dirRoot, combinedName, combinedInfo), log.close())
		}
		oldName, oldInfo := snapName, snapInfo
		snapName, snapInfo = combinedName, combinedInfo
		if err := removeOwnedSnapshotInRoot(dir, dirInfo, dirRoot, oldName, oldInfo); err != nil {
			return activeEnd, false, true, err
		}
		return activeEnd, true, true, nil
	}
	nextOffset, published, stillOwned, err := publishUnconsumed(startOffset)
	if err != nil || !stillOwned {
		return stillOwned, err
	}
	if published {
		if runHooks && log.onCompactAfterPublish != nil {
			if err := log.onCompactAfterPublish(snapName); err != nil {
				return true, err
			}
		}
		if nextOffset, _, stillOwned, err = publishUnconsumed(nextOffset); err != nil || !stillOwned {
			return stillOwned, err
		}
	}
	const maxCompactRestoreAttempts = 4
	for attempt := range maxCompactRestoreAttempts {
		snapLen := min(snapInfo.Size(), maxSizeBytes)
		snapSkip := snapInfo.Size() - snapLen
		stillOwned, oversized, err := log.overwriteCompactSnapshotInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, snapName, snapInfo, snapSkip, snapLen, nextOffset, runHooks && attempt == 0)
		if err != nil || !stillOwned {
			return stillOwned, err
		}
		if !oversized {
			if runHooks && attempt == 0 && log.onCompactAfterRestore != nil {
				if err := log.onCompactAfterRestore(snapName); err != nil {
					return true, err
				}
			}
			activeMatches, err := activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
			if err != nil {
				return true, err
			}
			if !activeMatches {
				return false, log.close()
			}
			if err := cleanupCompact(snapName, snapInfo); err != nil {
				return true, err
			}
			curInfo, err = log.stream.Stat()
			if err != nil {
				return true, err
			}
			if !service.SingleLinkFile(log.stream, curInfo) || !os.SameFile(curInfo, streamInfo) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
				return false, log.close()
			}
			if curInfo.Size() <= maxSizeBytes || !runHooks {
				return true, nil
			}
			return log.compactActiveInRootWithHooks(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, maxSizeBytes, io.Copy, false)
		}
		if attempt+1 == maxCompactRestoreAttempts {
			return true, nil
		}
		curInfo, err = log.stream.Stat()
		if err != nil {
			return true, err
		}
		if !service.SingleLinkFile(log.stream, curInfo) || !os.SameFile(curInfo, streamInfo) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
			return false, log.close()
		}
		if curInfo.Size() > maxSizeBytes {
			if err := cleanupCompact(snapName, snapInfo); err != nil {
				return true, err
			}
			if !runHooks {
				return true, nil
			}
			return log.compactActiveInRootWithHooks(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, maxSizeBytes, io.Copy, false)
		}
		nextOffset, _, stillOwned, err = publishUnconsumed(nextOffset)
		if err != nil || !stillOwned {
			return stillOwned, err
		}
	}
	return true, nil
}

func (log *serviceLog) overwriteCompactSnapshotInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	installID string,
	streamID string,
	streamInfo os.FileInfo,
	snapshotName string,
	snapInfo os.FileInfo,
	skip int64,
	length int64,
	expectedEnd int64,
	runHooks bool,
) (owned bool, oversized bool, retErr error) {
	if length <= 0 {
		return true, false, nil
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, snapshotName, snapInfo) {
		return false, false, log.close()
	}
	activeMatches, err := activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
	if err != nil {
		return true, false, err
	}
	if !activeMatches {
		return false, false, log.close()
	}
	opened, err := dirRoot.Open(snapshotName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, false, log.close()
		}
		return true, false, err
	}
	defer func() {
		retErr = errors.Join(retErr, opened.Close())
	}()
	openedInfo, err := opened.Stat()
	if err != nil {
		return true, false, err
	}
	if !service.SingleLinkFile(opened, openedInfo) || !os.SameFile(openedInfo, snapInfo) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, snapshotName, snapInfo) {
		return false, false, log.close()
	}
	dst, err := dirRoot.OpenFile(base, os.O_WRONLY, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, false, log.close()
		}
		return true, false, err
	}
	defer func() {
		retErr = errors.Join(retErr, dst.Close())
	}()
	dstInfo, err := dst.Stat()
	if err != nil {
		return true, false, err
	}
	if !service.SingleLinkFile(dst, dstInfo) || !os.SameFile(dstInfo, streamInfo) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return false, false, log.close()
	}
	if dstInfo.Size() > expectedEnd || dstInfo.Size() > length {
		return true, true, nil
	}
	buf := make([]byte, min(int64(serviceLogCompactOverwriteChunkSize), length))
	reader := io.NewSectionReader(opened, skip, length)
	var offset int64
	for offset < length {
		n := min(int64(len(buf)), length-offset)
		if _, err := io.ReadFull(reader, buf[:n]); err != nil {
			return true, false, fmt.Errorf("read service log compact snapshot: %w", err)
		}
		activeMatches, err := activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
		if err != nil {
			return true, false, err
		}
		if !activeMatches || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
			return false, false, log.close()
		}
		if _, err := dst.WriteAt(buf[:n], offset); err != nil {
			return true, false, fmt.Errorf("restore service log tail: %w", err)
		}
		offset += n
		if runHooks && offset < length && log.onCompactAfterOverwriteChunk != nil {
			if err := log.onCompactAfterOverwriteChunk(snapshotName, offset); err != nil {
				return true, false, err
			}
		}
	}
	if _, err := log.stream.Seek(0, io.SeekEnd); err != nil {
		return true, false, err
	}
	return true, false, nil
}

func stageCombinedCompactSnapshotInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	streamID string,
	backupName string,
	backupInfo os.FileInfo,
	carryover []byte,
	maxSizeBytes int64,
) (name string, info os.FileInfo, owned bool, retErr error) {
	combinedName, combined, combinedInfo, stillOwned, err := createSnapshotInRoot(dir, dirInfo, dirRoot, base, streamID)
	if err != nil || !stillOwned {
		return "", nil, stillOwned, err
	}
	staged := false
	defer func() {
		if staged {
			return
		}
		retErr = errors.Join(retErr, removeOwnedSnapshotInRoot(dir, dirInfo, dirRoot, combinedName, combinedInfo))
	}()
	keepSnapshot := max(0, maxSizeBytes-int64(len(carryover)))
	var copyErr error
	if keepSnapshot > 0 && backupInfo != nil && backupInfo.Size() > 0 {
		if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, backupName, backupInfo) {
			return "", nil, false, combined.Close()
		}
		opened, err := dirRoot.Open(backupName)
		if err != nil {
			closeErr := combined.Close()
			if errors.Is(err, os.ErrNotExist) {
				return "", nil, false, closeErr
			}
			return "", nil, true, errors.Join(err, closeErr)
		}
		openedInfo, statErr := opened.Stat()
		if statErr != nil {
			return "", nil, true, errors.Join(statErr, opened.Close(), combined.Close())
		}
		if !service.SingleLinkFile(opened, openedInfo) || !os.SameFile(openedInfo, backupInfo) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, backupName, backupInfo) {
			return "", nil, false, errors.Join(opened.Close(), combined.Close())
		}
		snapshotLen := min(backupInfo.Size(), keepSnapshot)
		snapshotSkip := backupInfo.Size() - snapshotLen
		_, copyErr = io.Copy(combined, io.NewSectionReader(opened, snapshotSkip, snapshotLen))
		copyErr = errors.Join(copyErr, opened.Close())
	}
	var writeErr error
	if copyErr == nil && len(carryover) > 0 {
		tailCarry := carryover
		if int64(len(tailCarry)) > maxSizeBytes {
			tailCarry = tailCarry[int64(len(tailCarry))-maxSizeBytes:]
		}
		_, writeErr = combined.Write(tailCarry)
	}
	writtenInfo, statErr := combined.Stat()
	closeErr := combined.Close()
	if err := errors.Join(copyErr, writeErr, statErr, closeErr); err != nil {
		return "", nil, true, fmt.Errorf("stage service log compact snapshot: %w", err)
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, combinedName, combinedInfo) {
		return "", nil, false, nil
	}
	staged = true
	return combinedName, writtenInfo, true, nil
}

func (log *serviceLog) recoverPendingCompactInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	installID string,
	streamID string,
	streamInfo os.FileInfo,
	maxSizeBytes int64,
) (recovered bool, owned bool, retErr error) {
	marker, exists, valid, err := readServiceLogCompactMarkerInRoot(dirRoot, base)
	if err != nil {
		return false, true, err
	}
	if !exists || !valid || marker.installID != installID || marker.streamID != streamID {
		return false, true, nil
	}
	snapInfo, err := dirRoot.Lstat(marker.snapshotName)
	if errors.Is(err, os.ErrNotExist) {
		return false, true, removeServiceLogCompactMarkerInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo)
	}
	if err != nil {
		return false, true, err
	}
	if !snapInfo.Mode().IsRegular() || !service.SingleLinkInRoot(dirRoot, marker.snapshotName, snapInfo) {
		return false, true, nil
	}
	snapFileID, ok := service.FileIdentityInRoot(dirRoot, marker.snapshotName, snapInfo)
	if !ok || snapFileID == "" || snapFileID != marker.snapshotFileID || snapInfo.Size() != marker.snapshotSize || snapInfo.ModTime().UnixNano() != marker.snapshotMtime {
		return false, true, nil
	}
	curInfo, err := log.stream.Stat()
	if err != nil {
		return false, true, err
	}
	if !service.SingleLinkFile(log.stream, curInfo) || !os.SameFile(curInfo, streamInfo) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return false, false, log.close()
	}
	cleanupCompact := func(snapName string, info os.FileInfo) error {
		markerErr := removeServiceLogCompactMarkerInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo)
		snapErr := removeOwnedSnapshotInRoot(dir, dirInfo, dirRoot, snapName, info)
		return errors.Join(markerErr, snapErr)
	}
	if maxSizeBytes <= 0 || curInfo.Size() > maxSizeBytes {
		return false, true, cleanupCompact(marker.snapshotName, snapInfo)
	}
	stillOwned, err := log.finishCompactInRoot(
		dir,
		dirInfo,
		dirRoot,
		base,
		installID,
		streamID,
		streamInfo,
		maxSizeBytes,
		marker.snapshotName,
		snapInfo,
		marker.consumedEnd,
		marker.consumedLen,
		marker.consumedSHA256,
	)
	if err != nil || !stillOwned {
		return false, stillOwned, err
	}
	return true, true, nil
}

func (log *serviceLog) restoreCompactSnapshotInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	installID string,
	streamID string,
	streamInfo os.FileInfo,
	snapshotName string,
	snapInfo os.FileInfo,
	skip int64,
	length int64,
) (owned bool, retErr error) {
	if length <= 0 {
		return true, nil
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, snapshotName, snapInfo) {
		return false, log.close()
	}
	activeMatches, err := activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
	if err != nil {
		return true, err
	}
	if !activeMatches {
		return false, log.close()
	}
	opened, err := dirRoot.Open(snapshotName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, log.close()
		}
		return true, err
	}
	defer func() {
		retErr = errors.Join(retErr, opened.Close())
	}()
	openedInfo, err := opened.Stat()
	if err != nil {
		return true, err
	}
	if !service.SingleLinkFile(opened, openedInfo) || !os.SameFile(openedInfo, snapInfo) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, snapshotName, snapInfo) {
		return false, log.close()
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return false, log.close()
	}
	activeMatches, err = activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
	if err != nil {
		return true, err
	}
	if !activeMatches {
		return false, log.close()
	}
	if _, err := log.stream.Seek(0, io.SeekStart); err != nil {
		return true, err
	}
	if _, err := io.Copy(log.stream, io.NewSectionReader(opened, skip, length)); err != nil {
		return true, fmt.Errorf("restore service log tail: %w", err)
	}
	return true, nil
}

func (log *serviceLog) compactPrefixMatchesInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	streamInfo os.FileInfo,
	snapshotName string,
	snapInfo os.FileInfo,
	snapSkip int64,
	compareLen int64,
) (matches bool, owned bool, retErr error) {
	if compareLen <= 0 {
		return true, true, nil
	}
	activeFile, err := dirRoot.Open(base)
	if err != nil {
		return false, true, err
	}
	defer func() {
		retErr = errors.Join(retErr, activeFile.Close())
	}()
	activeInfo, err := activeFile.Stat()
	if err != nil {
		return false, true, err
	}
	if !service.SingleLinkFile(activeFile, activeInfo) || !os.SameFile(activeInfo, streamInfo) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return false, false, log.close()
	}
	snapFile, err := dirRoot.Open(snapshotName)
	if err != nil {
		return false, true, err
	}
	defer func() {
		retErr = errors.Join(retErr, snapFile.Close())
	}()
	openedSnapInfo, err := snapFile.Stat()
	if err != nil {
		return false, true, err
	}
	if !service.SingleLinkFile(snapFile, openedSnapInfo) || !os.SameFile(openedSnapInfo, snapInfo) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, snapshotName, snapInfo) {
		return false, false, log.close()
	}
	if activeInfo.Size() < compareLen || openedSnapInfo.Size() < snapSkip+compareLen {
		return false, true, nil
	}
	activeReader := io.NewSectionReader(activeFile, 0, compareLen)
	snapReader := io.NewSectionReader(snapFile, snapSkip, compareLen)
	const bufSize = 32 * 1024
	activeBuf := make([]byte, min(bufSize, int(compareLen)))
	snapBuf := make([]byte, len(activeBuf))
	remaining := compareLen
	for remaining > 0 {
		chunk := min(int64(len(activeBuf)), remaining)
		if _, err := io.ReadFull(activeReader, activeBuf[:chunk]); err != nil {
			return false, true, err
		}
		if _, err := io.ReadFull(snapReader, snapBuf[:chunk]); err != nil {
			return false, true, err
		}
		if !bytes.Equal(activeBuf[:chunk], snapBuf[:chunk]) {
			return false, true, nil
		}
		remaining -= chunk
	}
	return true, true, nil
}

func (log *serviceLog) compactMatchedChunkPrefixInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	streamInfo os.FileInfo,
	snapshotName string,
	snapInfo os.FileInfo,
	snapSkip int64,
	chunkSize int64,
) (matched int64, owned bool, retErr error) {
	if chunkSize <= 0 {
		return 0, true, nil
	}
	activeFile, err := dirRoot.Open(base)
	if err != nil {
		return 0, true, err
	}
	defer func() {
		retErr = errors.Join(retErr, activeFile.Close())
	}()
	activeInfo, err := activeFile.Stat()
	if err != nil {
		return 0, true, err
	}
	if !service.SingleLinkFile(activeFile, activeInfo) || !os.SameFile(activeInfo, streamInfo) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return 0, false, log.close()
	}
	snapFile, err := dirRoot.Open(snapshotName)
	if err != nil {
		return 0, true, err
	}
	defer func() {
		retErr = errors.Join(retErr, snapFile.Close())
	}()
	openedSnapInfo, err := snapFile.Stat()
	if err != nil {
		return 0, true, err
	}
	if !service.SingleLinkFile(snapFile, openedSnapInfo) || !os.SameFile(openedSnapInfo, snapInfo) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, snapshotName, snapInfo) {
		return 0, false, log.close()
	}
	maxCompare := min(activeInfo.Size(), openedSnapInfo.Size()-snapSkip)
	activeBuf := make([]byte, chunkSize)
	snapBuf := make([]byte, chunkSize)
	for offset := int64(0); offset+chunkSize <= maxCompare; offset += chunkSize {
		if _, err := io.ReadFull(io.NewSectionReader(activeFile, offset, chunkSize), activeBuf); err != nil {
			return 0, true, err
		}
		if _, err := io.ReadFull(io.NewSectionReader(snapFile, snapSkip+offset, chunkSize), snapBuf); err != nil {
			return 0, true, err
		}
		if !bytes.Equal(activeBuf, snapBuf) {
			break
		}
		matched = offset + chunkSize
	}
	return matched, true, nil
}

func (log *serviceLog) verifyPublishedSlot1InRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	installID string,
	slot1Info os.FileInfo,
) (bool, error) {
	if slot1Info == nil || !sameOwnedLogDir(dir, dirInfo) {
		return false, log.close()
	}
	slot1Name := rotatedLogPath(base, 1)
	currentInfo, err := dirRoot.Lstat(slot1Name)
	if errors.Is(err, os.ErrNotExist) {
		return false, log.close()
	}
	if err != nil {
		return true, err
	}
	if !currentInfo.Mode().IsRegular() || !service.SingleLinkInRoot(dirRoot, slot1Name, currentInfo) || !os.SameFile(currentInfo, slot1Info) {
		return false, log.close()
	}
	marker, exists, valid, err := readServiceLogSlotMarkerInRoot(dirRoot, serviceLogSlotMarkerName(base, 1))
	if err != nil {
		return true, err
	}
	if !exists || !valid || !marker.matchesOwner(installID, 1) || marker.kind != "owned" {
		return false, log.close()
	}
	slot1ID, ok := service.FileIdentityInRoot(dirRoot, slot1Name, currentInfo)
	if !ok || slot1ID == "" || slot1ID != marker.fileID || currentInfo.Size() != marker.size || currentInfo.ModTime().UnixNano() != marker.mtimeNano {
		return false, log.close()
	}
	if !sameOwnedLogDir(dir, dirInfo) {
		return false, log.close()
	}
	return true, nil
}

func activeMarkerMatchesInRoot(dirRoot *os.Root, base, installID, streamID string) (bool, error) {
	if installID == "" || streamID == "" {
		return false, nil
	}
	recorded, exists, valid, err := service.ReadActiveLogMarkerInRoot(dirRoot, base)
	if err != nil {
		return false, err
	}
	return exists && valid && recorded.InstallID == installID && recorded.FileID == streamID, nil
}

func (log *serviceLog) truncateActiveInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	installID string,
	streamID string,
	streamInfo os.FileInfo,
) (owned bool, retErr error) {
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) || !service.SingleLinkFile(log.stream, streamInfo) {
		return false, log.close()
	}
	matches, err := activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
	if err != nil {
		return true, err
	}
	if !matches {
		return false, log.close()
	}
	truncFile, err := dirRoot.OpenFile(base, os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
			return false, log.close()
		}
		return true, err
	}
	defer func() {
		retErr = errors.Join(retErr, truncFile.Close())
	}()
	truncInfo, err := truncFile.Stat()
	if err != nil {
		return true, err
	}
	if !truncInfo.Mode().IsRegular() || !service.SingleLinkFile(truncFile, truncInfo) || !os.SameFile(truncInfo, streamInfo) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) || !service.SingleLinkFile(log.stream, streamInfo) {
		return false, log.close()
	}
	matches, err = activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
	if err != nil {
		return true, err
	}
	if !matches {
		return false, log.close()
	}
	if err := truncFile.Truncate(0); err != nil {
		return true, err
	}
	return true, nil
}

func (log *serviceLog) recoverPendingTruncateInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	installID string,
	streamID string,
	streamInfo os.FileInfo,
	maxSizeBytes int64,
) (bool, bool, error) {
	markerName := serviceLogSlotMarkerName(base, 1)
	marker, exists, valid, err := readServiceLogSlotMarkerInRoot(dirRoot, markerName)
	if err != nil {
		return false, true, err
	}
	if !exists || !valid || !marker.matchesOwner(installID, 1) || marker.kind != "owned" || marker.pendingTruncate == nil {
		return false, true, nil
	}
	slot1Name := rotatedLogPath(base, 1)
	slot1Info, err := dirRoot.Lstat(slot1Name)
	if errors.Is(err, os.ErrNotExist) {
		return false, true, nil
	}
	if err != nil {
		return false, true, err
	}
	if !slot1Info.Mode().IsRegular() || !service.SingleLinkInRoot(dirRoot, slot1Name, slot1Info) {
		return false, true, nil
	}
	slot1ID, ok := service.FileIdentityInRoot(dirRoot, slot1Name, slot1Info)
	if !ok || slot1ID == "" || slot1ID != marker.fileID || slot1Info.Size() != marker.size || slot1Info.ModTime().UnixNano() != marker.mtimeNano {
		return false, true, nil
	}
	if marker.pendingTruncate.streamID == streamID {
		matches, stillOwned, err := log.activeMatchesPublishedTailInRoot(dir, dirInfo, dirRoot, base, streamInfo, marker.pendingTruncate.copiedEnd, marker.size, marker.pendingTruncate.tailSHA256)
		if err != nil || !stillOwned {
			return false, stillOwned, err
		}
		if matches {
			stillOwned, err := log.finishPendingTruncateInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, slot1Info, marker.pendingTruncate.copiedEnd, maxSizeBytes)
			if err != nil || !stillOwned {
				return false, stillOwned, err
			}
			log.resetRotateState()
			return true, true, nil
		}
	}
	recorded, err := recordOwnedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, 1, slot1Name, slot1Info)
	if err != nil {
		return false, true, err
	}
	if !recorded {
		return false, false, log.close()
	}
	return false, true, nil
}

func (log *serviceLog) activeMatchesPublishedTailInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	streamInfo os.FileInfo,
	copiedEnd int64,
	backupSize int64,
	wantSHA256 string,
) (matches bool, owned bool, retErr error) {
	if backupSize <= 0 || copiedEnd < backupSize || wantSHA256 == "" {
		return false, true, nil
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) || !service.SingleLinkFile(log.stream, streamInfo) {
		return false, false, log.close()
	}
	source, err := dirRoot.Open(base)
	if err != nil {
		return false, true, err
	}
	defer func() {
		retErr = errors.Join(retErr, source.Close())
	}()
	sourceInfo, err := source.Stat()
	if err != nil {
		return false, true, err
	}
	if !service.SingleLinkFile(source, sourceInfo) || !os.SameFile(sourceInfo, streamInfo) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return false, false, log.close()
	}
	if sourceInfo.Size() < copiedEnd {
		return false, true, nil
	}
	hasher := sha256.New()
	if _, err := io.Copy(hasher, io.NewSectionReader(source, copiedEnd-backupSize, backupSize)); err != nil {
		return false, true, fmt.Errorf("verify published service log tail: %w", err)
	}
	return hex.EncodeToString(hasher.Sum(nil)) == wantSHA256, true, nil
}

func (log *serviceLog) readAppendedTailInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	streamInfo os.FileInfo,
	copiedEnd int64,
	maxSizeBytes int64,
) (carryover []byte, owned bool, retErr error) {
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) || !service.SingleLinkFile(log.stream, streamInfo) {
		return nil, false, log.close()
	}
	curInfo, err := log.stream.Stat()
	if err != nil {
		return nil, true, err
	}
	if !service.SingleLinkFile(log.stream, curInfo) || !os.SameFile(curInfo, streamInfo) {
		return nil, false, log.close()
	}
	if curInfo.Size() <= copiedEnd || maxSizeBytes <= 0 {
		return nil, true, nil
	}
	source, err := dirRoot.Open(base)
	if err != nil {
		return nil, true, err
	}
	defer func() {
		retErr = errors.Join(retErr, source.Close())
	}()
	sourceInfo, err := source.Stat()
	if err != nil {
		return nil, true, err
	}
	if !service.SingleLinkFile(source, sourceInfo) || !os.SameFile(sourceInfo, streamInfo) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return nil, false, log.close()
	}
	if sourceInfo.Size() <= copiedEnd {
		return nil, true, nil
	}
	start := max(copiedEnd, sourceInfo.Size()-maxSizeBytes)
	length := sourceInfo.Size() - start
	if length <= 0 {
		return nil, true, nil
	}
	carryover, err = io.ReadAll(io.NewSectionReader(source, start, length))
	if err != nil {
		return nil, true, fmt.Errorf("read appended service log tail: %w", err)
	}
	return carryover, true, nil
}

func (log *serviceLog) readAppendedTailWithDigestInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	streamInfo os.FileInfo,
	copiedEnd int64,
	maxSizeBytes int64,
) (carryover []byte, activeEnd int64, windowLen int64, tailSHA256 string, owned bool, retErr error) {
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) || !service.SingleLinkFile(log.stream, streamInfo) {
		return nil, 0, 0, "", false, log.close()
	}
	curInfo, err := log.stream.Stat()
	if err != nil {
		return nil, 0, 0, "", true, err
	}
	if !service.SingleLinkFile(log.stream, curInfo) || !os.SameFile(curInfo, streamInfo) {
		return nil, 0, 0, "", false, log.close()
	}
	if curInfo.Size() <= copiedEnd || maxSizeBytes <= 0 {
		return nil, curInfo.Size(), 0, "", true, nil
	}
	source, err := dirRoot.Open(base)
	if err != nil {
		return nil, 0, 0, "", true, err
	}
	defer func() {
		retErr = errors.Join(retErr, source.Close())
	}()
	sourceInfo, err := source.Stat()
	if err != nil {
		return nil, 0, 0, "", true, err
	}
	if !service.SingleLinkFile(source, sourceInfo) || !os.SameFile(sourceInfo, streamInfo) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return nil, 0, 0, "", false, log.close()
	}
	activeEnd = sourceInfo.Size()
	if activeEnd <= copiedEnd {
		return nil, activeEnd, 0, "", true, nil
	}
	start := max(copiedEnd, activeEnd-maxSizeBytes)
	length := activeEnd - start
	if length <= 0 {
		return nil, activeEnd, 0, "", true, nil
	}
	carryover, err = io.ReadAll(io.NewSectionReader(source, start, length))
	if err != nil {
		return nil, 0, 0, "", true, fmt.Errorf("read appended service log tail: %w", err)
	}
	windowLen = min(activeEnd, maxSizeBytes)
	windowStart := activeEnd - windowLen
	hasher := sha256.New()
	if start > windowStart {
		if _, err := io.Copy(hasher, io.NewSectionReader(source, windowStart, start-windowStart)); err != nil {
			return nil, 0, 0, "", true, fmt.Errorf("hash service log tail: %w", err)
		}
	}
	_, _ = hasher.Write(carryover)
	return carryover, activeEnd, windowLen, hex.EncodeToString(hasher.Sum(nil)), true, nil
}

func (log *serviceLog) stageRotateSnapshotInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	streamInfo os.FileInfo,
	maxSizeBytes int64,
	copySnapshot func(io.Writer, io.Reader) (int64, error),
) (name string, info os.FileInfo, copiedEnd int64, tailSHA256 string, owned bool, retErr error) {
	source, err := dirRoot.Open(base)
	if err != nil {
		return "", nil, 0, "", true, err
	}
	defer func() {
		retErr = errors.Join(retErr, source.Close())
	}()
	sourceInfo, err := source.Stat()
	if err != nil {
		return "", nil, 0, "", true, err
	}
	if !service.SingleLinkFile(source, sourceInfo) || !os.SameFile(sourceInfo, streamInfo) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return "", nil, 0, "", false, log.close()
	}
	streamID, ok := service.FileIdentity(log.stream, streamInfo)
	if !ok {
		return "", nil, 0, "", false, log.close()
	}
	backupName, backup, backupInfo, owned, err := createSnapshotInRoot(dir, dirInfo, dirRoot, base, streamID)
	if err != nil {
		return "", nil, 0, "", owned, err
	}
	if !owned {
		return "", nil, 0, "", false, log.close()
	}
	staged := false
	defer func() {
		if staged {
			return
		}
		retErr = errors.Join(retErr, removeOwnedSnapshotInRoot(dir, dirInfo, dirRoot, backupName, backupInfo))
	}()
	copiedEnd = sourceInfo.Size()
	tail := io.NewSectionReader(source, max(0, copiedEnd-maxSizeBytes), maxSizeBytes)
	hasher := sha256.New()
	_, copyErr := copySnapshot(backup, io.TeeReader(tail, hasher))
	writtenInfo, statErr := backup.Stat()
	closeErr := backup.Close()
	if err := errors.Join(copyErr, statErr, closeErr); err != nil {
		return "", nil, 0, "", true, fmt.Errorf("snapshot service log: %w", err)
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, backupName, backupInfo) {
		return "", nil, 0, "", false, log.close()
	}
	staged = true
	return backupName, writtenInfo, copiedEnd, hex.EncodeToString(hasher.Sum(nil)), true, nil
}

func removeOwnedSnapshotInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, name string, info os.FileInfo) error {
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, name, info) {
		return nil
	}
	if err := dirRoot.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (log *serviceLog) trimOversizedLogBackupsInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	installID string,
	streamInfo os.FileInfo,
	oversized []oversizedBackupCandidate,
	maxSizeBytes int64,
	copySnapshot func(io.Writer, io.Reader) (int64, error),
) error {
	streamID, ok := service.FileIdentity(log.stream, streamInfo)
	if !ok {
		return log.close()
	}
	var trimErr error
	trimmed := 0
	for _, candidate := range oversized {
		if trimmed >= serviceLogExcessBackupPassLimit {
			break
		}
		if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
			return errors.Join(trimErr, log.close())
		}
		activeMatches, err := activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
		if err != nil {
			return errors.Join(trimErr, err)
		}
		if !activeMatches {
			return errors.Join(trimErr, log.close())
		}
		name := rotatedLogPath(base, candidate.index)
		if probed := log.probedSlotInfo(candidate.index); probed != nil && !sameBackupSlotInfo(candidate.info, probed) {
			recordErr := recordMismatchedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, candidate.index, name)
			return errors.Join(trimErr, recordErr, log.close())
		}
		if log.onBackupProbe != nil {
			log.onBackupProbe(name)
		}
		newInfo, didTrim, err := log.trimOversizedLogBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, candidate.index, name, candidate.info, maxSizeBytes, copySnapshot)
		if err != nil {
			trimErr = errors.Join(trimErr, err)
		}
		if didTrim {
			trimmed++
			if candidate.index >= 1 && candidate.index <= len(log.rotateProbedSlots) && os.SameFile(log.rotateProbedSlots[candidate.index-1], candidate.info) {
				log.rotateProbedSlots[candidate.index-1] = newInfo
			}
		}
	}
	return trimErr
}

func (log *serviceLog) trimOversizedLogBackupInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	installID string,
	streamID string,
	streamInfo os.FileInfo,
	index int,
	name string,
	expectedInfo os.FileInfo,
	maxSizeBytes int64,
	copySnapshot func(io.Writer, io.Reader) (int64, error),
) (trimmedInfo os.FileInfo, trimmed bool, retErr error) {
	info, err := dirRoot.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !service.SingleLinkInRoot(dirRoot, name, info) {
		return nil, false, nil
	}
	if !os.SameFile(info, expectedInfo) {
		return nil, false, recordMismatchedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, index, name)
	}
	mismatched, err := isKnownMismatchedBackupInRoot(dirRoot, base, installID, index, name, info)
	if err != nil || mismatched {
		return nil, false, err
	}
	if info.Size() <= maxSizeBytes {
		return nil, false, nil
	}
	source, err := dirRoot.Open(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	sourceClosed := false
	defer func() {
		if !sourceClosed {
			retErr = errors.Join(retErr, source.Close())
		}
	}()
	sourceInfo, err := source.Stat()
	if err != nil {
		return nil, false, err
	}
	if !service.SingleLinkFile(source, sourceInfo) ||
		!os.SameFile(sourceInfo, expectedInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, name, expectedInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		if sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) && !sameRegularFileInRoot(dirRoot, name, expectedInfo) {
			return nil, false, recordMismatchedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, index, name)
		}
		return nil, false, nil
	}
	if sourceInfo.Size() <= maxSizeBytes {
		return nil, false, nil
	}
	snapshotName, snapshot, snapshotInfo, owned, err := createSnapshotInRoot(dir, dirInfo, dirRoot, base, streamID)
	if err != nil || !owned {
		return nil, false, err
	}
	published := false
	defer func() {
		if published {
			return
		}
		if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, snapshotName, snapshotInfo) {
			return
		}
		if err := dirRoot.Remove(snapshotName); err != nil && !errors.Is(err, os.ErrNotExist) {
			retErr = errors.Join(retErr, err)
		}
	}()
	tail := io.NewSectionReader(source, max(0, sourceInfo.Size()-maxSizeBytes), maxSizeBytes)
	_, copyErr := copySnapshot(snapshot, tail)
	trimmedInfo, statErr := snapshot.Stat()
	closeErr := snapshot.Close()
	sourceClosed = true
	sourceCloseErr := source.Close()
	if err := errors.Join(copyErr, statErr, closeErr, sourceCloseErr); err != nil {
		return nil, false, fmt.Errorf("trim service log backup: %w", err)
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, name, expectedInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, snapshotName, snapshotInfo) {
		if sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) && !sameRegularFileInRoot(dirRoot, name, expectedInfo) {
			return nil, false, recordMismatchedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, index, name)
		}
		return nil, false, nil
	}
	recorded, err := recordOwnedBackupTransitionInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, index, name, expectedInfo, snapshotName, trimmedInfo)
	if err != nil {
		return nil, false, err
	}
	if !recorded {
		return nil, false, nil
	}
	if log.onTrimBeforeRename != nil {
		if err := log.onTrimBeforeRename(name); err != nil {
			return nil, false, err
		}
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, name, expectedInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, snapshotName, snapshotInfo) {
		if sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) && !sameRegularFileInRoot(dirRoot, name, expectedInfo) {
			return nil, false, recordMismatchedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, index, name)
		}
		return nil, false, nil
	}
	activeMatches, err := activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
	if err != nil {
		return nil, false, err
	}
	if !activeMatches {
		return nil, false, log.close()
	}
	transitionMatches, err := ownedBackupTransitionMatchesInRoot(dirRoot, base, installID, index, name, expectedInfo, snapshotName, trimmedInfo)
	if err != nil {
		return nil, false, err
	}
	if !transitionMatches {
		return nil, false, nil
	}
	if err := dirRoot.Rename(snapshotName, name); err != nil {
		return nil, false, err
	}
	published = true
	if log.onTrimAfterRename != nil {
		if err := log.onTrimAfterRename(name); err != nil {
			return trimmedInfo, true, err
		}
	}
	if _, err := recordOwnedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, index, name, trimmedInfo); err != nil {
		return trimmedInfo, true, err
	}
	return trimmedInfo, true, nil
}

func (log *serviceLog) scanAndPruneLogBackups(dirInfo, streamInfo os.FileInfo, rotation logRotation) ([]oversizedBackupCandidate, error) {
	return log.scanAndPruneLogBackupsWithHook(dirInfo, streamInfo, rotation, nil)
}

func (log *serviceLog) scanAndPruneLogBackupsWithHook(dirInfo, streamInfo os.FileInfo, rotation logRotation, afterDirCheck func(name string)) (oversized []oversizedBackupCandidate, pruneErr error) {
	dir := filepath.Dir(log.path)
	if log.pruneDir != nil || log.pruneRoot != nil {
		if log.pruneDir == nil || log.pruneRoot == nil {
			pruneErr = errors.Join(pruneErr, log.close())
		} else {
			openInfo, openErr := log.pruneDir.Stat()
			rootInfo, rootErr := log.pruneRoot.Stat(".")
			if openErr != nil || rootErr != nil || !openInfo.IsDir() || !rootInfo.IsDir() || !os.SameFile(dirInfo, openInfo) || !os.SameFile(dirInfo, rootInfo) {
				pruneErr = errors.Join(pruneErr, log.close())
			}
		}
	}
	if log.pruneDir == nil {
		root, ok, err := openOwnedLogRoot(dir, dirInfo)
		if err != nil || !ok {
			return nil, errors.Join(pruneErr, err)
		}
		f, err := root.Open(".")
		if err != nil {
			return nil, errors.Join(pruneErr, err, root.Close())
		}
		openInfo, err := f.Stat()
		if err != nil {
			return nil, errors.Join(pruneErr, err, f.Close(), root.Close())
		}
		if !openInfo.IsDir() || !os.SameFile(dirInfo, openInfo) {
			return nil, errors.Join(pruneErr, f.Close(), root.Close())
		}
		log.pruneRoot = root
		log.pruneDir = f
	}
	entries, readErr := log.pruneDir.ReadDir(serviceLogExcessBackupPassLimit)
	doneReading := errors.Is(readErr, io.EOF) || len(entries) < serviceLogExcessBackupPassLimit
	if errors.Is(readErr, io.EOF) {
		readErr = nil
	}
	if readErr != nil {
		return nil, errors.Join(pruneErr, readErr, log.close())
	}
	if doneReading {
		defer func() {
			pruneErr = errors.Join(pruneErr, log.closePruneHandles())
		}()
	}
	pruneRoot := log.pruneRoot
	base := filepath.Base(log.path)
	streamID, _ := service.FileIdentity(log.stream, streamInfo)
	installID, ownedActive, err := ensureActiveLogIdentityInRoot(dir, dirInfo, pruneRoot, base, streamID, streamInfo)
	if err != nil {
		return nil, errors.Join(pruneErr, err)
	}
	if !ownedActive {
		return nil, errors.Join(pruneErr, log.close())
	}
	var excess []excessBackupCandidate
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() {
			continue
		}
		_, _, isSnapshot := parseServiceLogSnapshotName(base, name)
		_, isSlotMarker := parseServiceLogSlotMarkerName(base, name)
		index, ok := parseRotatedLogIndex(base, name)
		if !ok && !isSnapshot && !isSlotMarker {
			continue
		}
		if log.onBackupProbe != nil {
			log.onBackupProbe(name)
		}
		info, err := pruneRoot.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			pruneErr = errors.Join(pruneErr, err)
			continue
		}
		if !service.SingleLinkInRoot(pruneRoot, name, info) {
			continue
		}
		if isSnapshot {
			if isOwnedServiceLogSnapshotInRoot(pruneRoot, base, streamID, name, info) &&
				!isProtectedCompactSnapshotInRoot(pruneRoot, base, installID, streamID, name, info) {
				excess = append(excess, excessBackupCandidate{name: name, info: info})
			}
			continue
		}
		if isSlotMarker {
			if isStaleServiceLogSlotMarkerInRoot(pruneRoot, base, installID, name, info) {
				excess = append(excess, excessBackupCandidate{name: name, info: info})
			}
			continue
		}
		if probed := log.probedSlotInfo(index); probed != nil && !sameBackupSlotInfo(info, probed) {
			pruneErr = errors.Join(pruneErr, recordMismatchedBackupInRoot(dir, dirInfo, pruneRoot, base, installID, streamID, streamInfo, index, name))
			continue
		}
		finalizePendingTruncate := rotation.MaxSizeBytes <= 0 || streamInfo.Size() <= rotation.MaxSizeBytes
		mismatched, needsOwnedRecord, err := inspectBackupSlotMarkerInRoot(pruneRoot, base, installID, index, name, info, finalizePendingTruncate)
		if err != nil {
			pruneErr = errors.Join(pruneErr, err)
			continue
		}
		if mismatched {
			continue
		}
		if index > rotation.MaxBackups {
			excess = append(excess, excessBackupCandidate{name: name, index: index, info: info})
			continue
		}
		if needsOwnedRecord {
			if _, err := recordOwnedBackupInRoot(dir, dirInfo, pruneRoot, base, installID, streamID, streamInfo, index, name, info); err != nil {
				pruneErr = errors.Join(pruneErr, err)
			}
		}
		if rotation.MaxSizeBytes > 0 && info.Size() > rotation.MaxSizeBytes {
			oversized = append(oversized, oversizedBackupCandidate{index: index, info: info})
		}
	}
	for _, candidate := range excess {
		if !sameOwnedRegularFileInRoot(dir, dirInfo, pruneRoot, base, streamInfo) || !service.SingleLinkFile(log.stream, streamInfo) {
			return nil, errors.Join(pruneErr, log.close())
		}
		if afterDirCheck != nil {
			afterDirCheck(candidate.name)
		}
		if !sameRegularFileInRoot(pruneRoot, base, streamInfo) || !service.SingleLinkFile(log.stream, streamInfo) {
			return nil, errors.Join(pruneErr, log.close())
		}
		matches, err := activeMarkerMatchesInRoot(pruneRoot, base, installID, streamID)
		if err != nil {
			return nil, errors.Join(pruneErr, err)
		}
		if !matches {
			return nil, errors.Join(pruneErr, log.close())
		}
		info, err := pruneRoot.Lstat(candidate.name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			pruneErr = errors.Join(pruneErr, err)
			continue
		}
		if !service.SingleLinkInRoot(pruneRoot, candidate.name, info) {
			continue
		}
		if !sameBackupSlotInfo(info, candidate.info) {
			if candidate.index > 0 {
				pruneErr = errors.Join(pruneErr, recordMismatchedBackupInRoot(dir, dirInfo, pruneRoot, base, installID, streamID, streamInfo, candidate.index, candidate.name))
			}
			continue
		}
		if candidate.index > 0 {
			mismatched, _, err := inspectBackupSlotMarkerInRoot(pruneRoot, base, installID, candidate.index, candidate.name, info, false)
			if err != nil {
				pruneErr = errors.Join(pruneErr, err)
				continue
			}
			if mismatched {
				continue
			}
		}
		if err := pruneRoot.Remove(candidate.name); err != nil && !errors.Is(err, os.ErrNotExist) {
			pruneErr = errors.Join(pruneErr, err)
			continue
		}
		if candidate.index > 0 {
			pruneErr = errors.Join(pruneErr, removeServiceLogSlotMarkerInRoot(dir, dirInfo, pruneRoot, base, installID, streamInfo, candidate.index))
		}
	}
	return oversized, pruneErr
}

func openOwnedLogRoot(dir string, expected os.FileInfo) (*os.Root, bool, error) {
	root, err := os.OpenRoot(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	opened, statErr := root.Stat(".")
	after, lstatErr := os.Lstat(dir)
	if statErr != nil || lstatErr != nil {
		closeErr := root.Close()
		if statErr == nil && errors.Is(lstatErr, os.ErrNotExist) {
			return nil, false, closeErr
		}
		return nil, false, errors.Join(statErr, lstatErr, closeErr)
	}
	if !opened.IsDir() || !after.IsDir() || !os.SameFile(expected, opened) || !os.SameFile(opened, after) {
		return nil, false, root.Close()
	}
	return root, true, nil
}

func sameOwnedLogDir(dir string, expected os.FileInfo) bool {
	info, err := os.Lstat(dir)
	return err == nil && info.IsDir() && os.SameFile(expected, info)
}

func sameRegularFileInRoot(dirRoot *os.Root, name string, expected os.FileInfo) bool {
	info, err := dirRoot.Lstat(name)
	return err == nil && service.SingleLinkInRoot(dirRoot, name, info) && os.SameFile(info, expected)
}

func sameOwnedRegularFileInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, name string, expected os.FileInfo) bool {
	if !sameOwnedLogDir(dir, dirInfo) {
		return false
	}
	return sameRegularFileInRoot(dirRoot, name, expected)
}

func createSnapshotInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base, streamID string) (string, *os.File, os.FileInfo, bool, error) {
	return createSnapshotInRootWithStat(dir, dirInfo, dirRoot, base, streamID, (*os.File).Stat)
}

func createSnapshotInRootWithStat(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base, streamID string,
	statFile func(*os.File) (os.FileInfo, error),
) (string, *os.File, os.FileInfo, bool, error) {
	if streamID == "" {
		return "", nil, nil, false, nil
	}
	if statFile == nil {
		statFile = (*os.File).Stat
	}
	for range 8 {
		token := rand.Text()
		tmpName := fmt.Sprintf("%s.staging-%s", base, token)
		file, err := dirRoot.OpenFile(tmpName, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", nil, nil, true, err
		}
		info, statErr := statFile(file)
		if statErr != nil {
			closeErr := file.Close()
			return "", nil, nil, true, errors.Join(statErr, closeErr)
		}
		fileID, ok := service.FileIdentity(file, info)
		closeErr := file.Close()
		if closeErr != nil {
			return "", nil, nil, true, errors.Join(closeErr, removeOwnedSnapshotInRoot(dir, dirInfo, dirRoot, tmpName, info))
		}
		if !ok {
			return "", nil, nil, false, removeOwnedSnapshotInRoot(dir, dirInfo, dirRoot, tmpName, info)
		}
		name := fmt.Sprintf("%s.snapshot-%s-%s-%s", base, streamID, fileID, token)
		if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, tmpName, info) {
			return "", nil, nil, false, nil
		}
		if err := moveFileNoReplaceInRoot(dirRoot, tmpName, name); err != nil {
			cleanupErr := removeOwnedSnapshotInRoot(dir, dirInfo, dirRoot, tmpName, info)
			if errors.Is(err, os.ErrExist) {
				if cleanupErr != nil {
					return "", nil, nil, true, cleanupErr
				}
				continue
			}
			if errors.Is(err, os.ErrNotExist) {
				return "", nil, nil, false, cleanupErr
			}
			return "", nil, nil, true, errors.Join(err, cleanupErr)
		}
		reopened, err := dirRoot.OpenFile(name, os.O_RDWR, 0)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", nil, nil, false, nil
			}
			return "", nil, nil, true, errors.Join(err, removeOwnedSnapshotInRoot(dir, dirInfo, dirRoot, name, info))
		}
		reopenedInfo, err := reopened.Stat()
		if err != nil {
			return "", nil, nil, true, errors.Join(err, reopened.Close(), removeOwnedSnapshotInRoot(dir, dirInfo, dirRoot, name, info))
		}
		reopenedID, ok := service.FileIdentity(reopened, reopenedInfo)
		if !ok || reopenedID != fileID || !os.SameFile(reopenedInfo, info) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, name, info) {
			return "", nil, nil, false, reopened.Close()
		}
		return name, reopened, reopenedInfo, true, nil
	}
	return "", nil, nil, true, errors.New("create service log snapshot: exhausted unique names")
}

func sameBackupSlotInfo(info, expected os.FileInfo) bool {
	return expected != nil && os.SameFile(info, expected) && info.Size() == expected.Size() && info.ModTime().Equal(expected.ModTime())
}

func sameProbedSlotsInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base, installID, streamID string, streamInfo os.FileInfo, startIndex int, slots []os.FileInfo) (bool, error) {
	if !sameOwnedLogDir(dir, dirInfo) {
		return false, nil
	}
	activeMatches, err := activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
	if err != nil || !activeMatches {
		return false, err
	}
	allMatch := true
	var recordErr error
	for i, expected := range slots {
		index := startIndex + i
		name := rotatedLogPath(base, index)
		info, err := dirRoot.Lstat(name)
		if err != nil {
			allMatch = false
			continue
		}
		if !service.SingleLinkInRoot(dirRoot, name, info) {
			allMatch = false
			continue
		}
		if !sameBackupSlotInfo(info, expected) {
			allMatch = false
			recordErr = errors.Join(recordErr, recordMismatchedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, index, name))
			continue
		}
		mismatched, err := isKnownMismatchedBackupInRoot(dirRoot, base, installID, index, name, info)
		if err != nil {
			allMatch = false
			recordErr = errors.Join(recordErr, err)
			continue
		}
		if mismatched {
			allMatch = false
		}
	}
	return allMatch, recordErr
}

func sameBackupSlotsInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base, installID, streamID string, streamInfo os.FileInfo, snapshot backupSlotSnapshot) (bool, error) {
	allMatch, recordErr := sameProbedSlotsInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, 1, snapshot.slots)
	if snapshot.firstGap > 0 {
		gapName := rotatedLogPath(base, snapshot.firstGap)
		if info, err := dirRoot.Lstat(gapName); !errors.Is(err, os.ErrNotExist) {
			allMatch = false
			if err == nil && service.SingleLinkInRoot(dirRoot, gapName, info) {
				recordErr = errors.Join(recordErr, recordMismatchedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, snapshot.firstGap, gapName))
			}
		}
	}
	return allMatch, recordErr
}

func rotateLogBackupsInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base, installID, streamID string, streamInfo os.FileInfo, snapshot backupSlotSnapshot) (bool, int, bool, error) {
	sameSlots, err := sameBackupSlotsInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, snapshot)
	if err != nil || !sameSlots {
		return false, 0, false, err
	}
	if snapshot.maxBackups < 1 || len(snapshot.slots) == 0 {
		return true, 0, false, nil
	}
	lastShiftIndex := len(snapshot.slots)
	removedMax := false
	if snapshot.firstGap == 0 {
		maxName := rotatedLogPath(base, snapshot.maxBackups)
		if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, maxName, snapshot.slots[len(snapshot.slots)-1]) {
			return false, 0, false, recordMismatchedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, snapshot.maxBackups, maxName)
		}
		activeMatches, err := activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
		if err != nil {
			return true, 0, false, err
		}
		if !activeMatches {
			return false, 0, false, nil
		}
		if err := dirRoot.Remove(maxName); err != nil && !errors.Is(err, os.ErrNotExist) {
			return true, 0, false, err
		}
		removedMax = true
		if err := removeServiceLogSlotMarkerInRoot(dir, dirInfo, dirRoot, base, installID, streamInfo, snapshot.maxBackups); err != nil {
			return true, 0, removedMax, err
		}
		lastShiftIndex = len(snapshot.slots) - 1
	}
	for index := lastShiftIndex; index >= 1; index-- {
		from := rotatedLogPath(base, index)
		to := rotatedLogPath(base, index+1)
		if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, from, snapshot.slots[index-1]) {
			return false, 0, false, recordMismatchedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, index, from)
		}
		if _, err := dirRoot.Lstat(to); !errors.Is(err, os.ErrNotExist) {
			if err != nil {
				return true, 0, false, err
			}
			return false, 0, false, recordMismatchedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, index+1, to)
		}
		activeMatches, err := activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
		if err != nil {
			return true, 0, removedMax, err
		}
		if !activeMatches {
			return false, 0, removedMax, nil
		}
		recorded, err := recordOwnedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, index+1, from, snapshot.slots[index-1])
		if err != nil {
			return true, 0, removedMax, err
		}
		if !recorded {
			return false, 0, removedMax, nil
		}
		if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
			return false, 0, removedMax, nil
		}
		activeMatches, err = activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
		if err != nil {
			return true, 0, removedMax, err
		}
		if !activeMatches {
			return false, 0, removedMax, nil
		}
		if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, from, snapshot.slots[index-1]) {
			return false, 0, removedMax, recordMismatchedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, index, from)
		}
		if err := moveFileNoReplaceInRoot(dirRoot, from, to); err != nil {
			if errors.Is(err, os.ErrExist) {
				return false, 0, removedMax, recordMismatchedBackupInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, index+1, to)
			}
			if errors.Is(err, os.ErrNotExist) {
				return false, 0, removedMax, nil
			}
			return true, 0, removedMax, err
		}
		if err := removeServiceLogSlotMarkerInRoot(dir, dirInfo, dirRoot, base, installID, streamInfo, index); err != nil {
			return true, 0, removedMax, err
		}
	}
	return true, lastShiftIndex, removedMax, nil
}

type serviceLogSlotIdentity struct {
	fileID    string
	size      int64
	mtimeNano int64
}

func (id serviceLogSlotIdentity) matches(fileID string, info os.FileInfo) bool {
	return fileID == id.fileID && info.Size() == id.size && info.ModTime().UnixNano() == id.mtimeNano
}

type serviceLogPendingTruncate struct {
	streamID   string
	copiedEnd  int64
	tailSHA256 string
}

type serviceLogSlotMarker struct {
	kind            string
	installID       string
	index           int
	fileID          string
	size            int64
	mtimeNano       int64
	next            *serviceLogSlotIdentity
	pendingTruncate *serviceLogPendingTruncate
}

func (m serviceLogSlotMarker) matchesOwner(installID string, index int) bool {
	return installID != "" && index > 0 && m.installID == installID && m.index == index
}

func serviceLogSlotMarkerName(base string, index int) string {
	return fmt.Sprintf("%s.slot-%d", base, index)
}

func parseServiceLogSlotMarkerName(base, name string) (index int, ok bool) {
	suffix, found := strings.CutPrefix(name, base+".slot-")
	if !found || suffix == "" {
		return 0, false
	}
	parsedIndex, err := strconv.Atoi(suffix)
	if err != nil || parsedIndex <= 0 || strconv.Itoa(parsedIndex) != suffix {
		return 0, false
	}
	return parsedIndex, true
}

func parseServiceLogSlotIdentity(fields []string) (serviceLogSlotIdentity, bool) {
	if len(fields) != 3 || fields[0] == "" {
		return serviceLogSlotIdentity{}, false
	}
	size, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || size < 0 {
		return serviceLogSlotIdentity{}, false
	}
	mtimeNano, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil {
		return serviceLogSlotIdentity{}, false
	}
	return serviceLogSlotIdentity{
		fileID:    fields[0],
		size:      size,
		mtimeNano: mtimeNano,
	}, true
}

func parseServiceLogSlotMarker(raw []byte) (serviceLogSlotMarker, bool) {
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return serviceLogSlotMarker{}, false
	}
	switch fields[0] {
	case "owned":
		if len(fields) != 6 && len(fields) != 9 && len(fields) != 10 {
			return serviceLogSlotMarker{}, false
		}
		if fields[1] == "" {
			return serviceLogSlotMarker{}, false
		}
		index, err := strconv.Atoi(fields[2])
		if err != nil || index <= 0 || strconv.Itoa(index) != fields[2] {
			return serviceLogSlotMarker{}, false
		}
		primary, ok := parseServiceLogSlotIdentity(fields[3:6])
		if !ok {
			return serviceLogSlotMarker{}, false
		}
		marker := serviceLogSlotMarker{
			kind:      "owned",
			installID: fields[1],
			index:     index,
			fileID:    primary.fileID,
			size:      primary.size,
			mtimeNano: primary.mtimeNano,
		}
		if len(fields) == 9 {
			next, ok := parseServiceLogSlotIdentity(fields[6:9])
			if !ok {
				return serviceLogSlotMarker{}, false
			}
			marker.next = &next
		}
		if len(fields) == 10 {
			if index != 1 || fields[6] != "truncate" || fields[7] == "" || primary.size <= 0 {
				return serviceLogSlotMarker{}, false
			}
			copiedEnd, err := strconv.ParseInt(fields[8], 10, 64)
			if err != nil || copiedEnd < primary.size {
				return serviceLogSlotMarker{}, false
			}
			decoded, err := hex.DecodeString(fields[9])
			if err != nil || len(decoded) != sha256.Size || strings.ToLower(fields[9]) != fields[9] {
				return serviceLogSlotMarker{}, false
			}
			marker.pendingTruncate = &serviceLogPendingTruncate{
				streamID:   fields[7],
				copiedEnd:  copiedEnd,
				tailSHA256: fields[9],
			}
		}
		return marker, true
	case "mismatch":
		if len(fields) != 4 || fields[1] == "" || fields[3] == "" {
			return serviceLogSlotMarker{}, false
		}
		index, err := strconv.Atoi(fields[2])
		if err != nil || index <= 0 || strconv.Itoa(index) != fields[2] {
			return serviceLogSlotMarker{}, false
		}
		return serviceLogSlotMarker{
			kind:      "mismatch",
			installID: fields[1],
			index:     index,
			fileID:    fields[3],
		}, true
	default:
		return serviceLogSlotMarker{}, false
	}
}

func readServiceLogSlotMarkerInRoot(dirRoot *os.Root, markerName string) (marker serviceLogSlotMarker, exists bool, valid bool, retErr error) {
	info, err := dirRoot.Lstat(markerName)
	if errors.Is(err, os.ErrNotExist) {
		return serviceLogSlotMarker{}, false, false, nil
	}
	if err != nil {
		return serviceLogSlotMarker{}, true, false, err
	}
	if !service.SingleLinkInRoot(dirRoot, markerName, info) || info.Size() > serviceLogSlotMarkerMaxBytes {
		return serviceLogSlotMarker{}, true, false, nil
	}
	file, err := dirRoot.Open(markerName)
	if errors.Is(err, os.ErrNotExist) {
		return serviceLogSlotMarker{}, false, false, nil
	}
	if err != nil {
		return serviceLogSlotMarker{}, true, false, err
	}
	defer func() {
		retErr = errors.Join(retErr, file.Close())
	}()
	openedInfo, err := file.Stat()
	if err != nil {
		return serviceLogSlotMarker{}, true, false, err
	}
	if !service.SingleLinkFile(file, openedInfo) || !os.SameFile(openedInfo, info) || openedInfo.Size() > serviceLogSlotMarkerMaxBytes {
		return serviceLogSlotMarker{}, true, false, nil
	}
	raw, err := io.ReadAll(io.LimitReader(file, serviceLogSlotMarkerMaxBytes+1))
	if err != nil {
		return serviceLogSlotMarker{}, true, false, err
	}
	if len(raw) > serviceLogSlotMarkerMaxBytes {
		return serviceLogSlotMarker{}, true, false, nil
	}
	parsed, ok := parseServiceLogSlotMarker(raw)
	if !ok {
		return serviceLogSlotMarker{}, true, false, nil
	}
	return parsed, true, true, nil
}

func writeServiceLogSlotMarkerInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base, installID, streamID string, streamInfo os.FileInfo, index int, content string) (written bool, retErr error) {
	if installID == "" || streamID == "" || index <= 0 || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return false, nil
	}
	activeMatches, err := activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
	if err != nil || !activeMatches {
		return false, err
	}
	markerName := serviceLogSlotMarkerName(base, index)
	var existingInfo os.FileInfo
	if info, err := dirRoot.Lstat(markerName); err == nil {
		if !service.SingleLinkInRoot(dirRoot, markerName, info) || info.Size() > serviceLogSlotMarkerMaxBytes {
			return false, nil
		}
		if existing, exists, valid, readErr := readServiceLogSlotMarkerInRoot(dirRoot, markerName); readErr != nil {
			return false, readErr
		} else if exists && (!valid || !existing.matchesOwner(installID, index)) {
			return false, nil
		}
		existingInfo = info
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	tmpName, tmpFile, tmpInfo, owned, err := createSnapshotInRoot(dir, dirInfo, dirRoot, base, streamID)
	if err != nil || !owned {
		return false, err
	}
	published := false
	defer func() {
		if published {
			return
		}
		retErr = errors.Join(retErr, removeOwnedSnapshotInRoot(dir, dirInfo, dirRoot, tmpName, tmpInfo))
	}()
	_, writeErr := io.WriteString(tmpFile, content)
	closeErr := tmpFile.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return false, err
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, tmpName, tmpInfo) {
		return false, nil
	}
	activeMatches, err = activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
	if err != nil || !activeMatches {
		return false, err
	}
	if existingInfo == nil {
		if err := moveFileNoReplaceInRoot(dirRoot, tmpName, markerName); err != nil {
			if errors.Is(err, os.ErrExist) || errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			return false, err
		}
		published = true
		return true, nil
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, markerName, existingInfo) {
		return false, nil
	}
	if err := dirRoot.Rename(tmpName, markerName); err != nil {
		return false, err
	}
	published = true
	return true, nil
}

func isKnownMismatchedBackupInRoot(dirRoot *os.Root, base, installID string, index int, name string, info os.FileInfo) (bool, error) {
	mismatched, _, err := inspectBackupSlotMarkerInRoot(dirRoot, base, installID, index, name, info, false)
	return mismatched, err
}

func inspectBackupSlotMarkerInRoot(dirRoot *os.Root, base, installID string, index int, name string, info os.FileInfo, finalizePendingTruncate bool) (bool, bool, error) {
	if index <= 0 {
		return false, false, nil
	}
	if installID == "" {
		return true, false, nil
	}
	markerName := serviceLogSlotMarkerName(base, index)
	marker, exists, valid, err := readServiceLogSlotMarkerInRoot(dirRoot, markerName)
	if err != nil {
		return false, false, err
	}
	if !exists || !valid || !marker.matchesOwner(installID, index) {
		return true, false, nil
	}
	fileID, ok := service.FileIdentityInRoot(dirRoot, name, info)
	if !ok || fileID == "" {
		return true, false, nil
	}
	switch marker.kind {
	case "owned":
		primaryMatch := fileID == marker.fileID && info.Size() == marker.size && info.ModTime().UnixNano() == marker.mtimeNano
		nextMatch := marker.next != nil && marker.next.matches(fileID, info)
		if !primaryMatch && !nextMatch {
			return true, false, nil
		}
		needsOwnedRecord := marker.next != nil || (marker.pendingTruncate != nil && finalizePendingTruncate)
		return false, needsOwnedRecord, nil
	case "mismatch":
		return true, false, nil
	default:
		return true, false, nil
	}
}

func recordOwnedBackupInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base, installID, streamID string, streamInfo os.FileInfo, index int, name string, info os.FileInfo) (bool, error) {
	if installID == "" || streamID == "" || index <= 0 || info == nil || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return false, nil
	}
	fileID, ok := service.FileIdentityInRoot(dirRoot, name, info)
	if !ok || fileID == "" {
		return false, nil
	}
	content := fmt.Sprintf("owned %s %d %s %d %d\n", installID, index, fileID, info.Size(), info.ModTime().UnixNano())
	return writeServiceLogSlotMarkerInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, index, content)
}

func recordOwnedBackupPendingTruncateInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base, installID, streamID string, streamInfo os.FileInfo, name string, info os.FileInfo, copiedEnd int64, tailSHA256 string) (bool, error) {
	if installID == "" || streamID == "" || info == nil || info.Size() <= 0 || copiedEnd < info.Size() || tailSHA256 == "" || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return false, nil
	}
	fileID, ok := service.FileIdentityInRoot(dirRoot, name, info)
	if !ok || fileID == "" {
		return false, nil
	}
	content := fmt.Sprintf("owned %s 1 %s %d %d truncate %s %d %s\n", installID, fileID, info.Size(), info.ModTime().UnixNano(), streamID, copiedEnd, tailSHA256)
	return writeServiceLogSlotMarkerInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, 1, content)
}

func recordOwnedBackupTransitionInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base, installID, streamID string, streamInfo os.FileInfo, index int, currentName string, currentInfo os.FileInfo, nextName string, nextInfo os.FileInfo) (bool, error) {
	if installID == "" || streamID == "" || index <= 0 || currentInfo == nil || nextInfo == nil || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return false, nil
	}
	currentID, ok := service.FileIdentityInRoot(dirRoot, currentName, currentInfo)
	if !ok || currentID == "" {
		return false, nil
	}
	nextID, ok := service.FileIdentityInRoot(dirRoot, nextName, nextInfo)
	if !ok || nextID == "" {
		return false, nil
	}
	content := fmt.Sprintf("owned %s %d %s %d %d %s %d %d\n", installID, index, currentID, currentInfo.Size(), currentInfo.ModTime().UnixNano(), nextID, nextInfo.Size(), nextInfo.ModTime().UnixNano())
	return writeServiceLogSlotMarkerInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, index, content)
}

func ownedBackupTransitionMatchesInRoot(dirRoot *os.Root, base, installID string, index int, currentName string, currentInfo os.FileInfo, nextName string, nextInfo os.FileInfo) (bool, error) {
	if installID == "" || index <= 0 || currentInfo == nil || nextInfo == nil {
		return false, nil
	}
	currentID, ok := service.FileIdentityInRoot(dirRoot, currentName, currentInfo)
	if !ok || currentID == "" {
		return false, nil
	}
	nextID, ok := service.FileIdentityInRoot(dirRoot, nextName, nextInfo)
	if !ok || nextID == "" {
		return false, nil
	}
	marker, exists, valid, err := readServiceLogSlotMarkerInRoot(dirRoot, serviceLogSlotMarkerName(base, index))
	if err != nil {
		return false, err
	}
	if !exists || !valid || marker.kind != "owned" || !marker.matchesOwner(installID, index) || marker.next == nil || marker.pendingTruncate != nil {
		return false, nil
	}
	primary := serviceLogSlotIdentity{
		fileID:    marker.fileID,
		size:      marker.size,
		mtimeNano: marker.mtimeNano,
	}
	return primary.matches(currentID, currentInfo) && marker.next.matches(nextID, nextInfo), nil
}

func removeServiceLogSlotMarkerInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base, installID string, streamInfo os.FileInfo, index int) error {
	if installID == "" || index <= 0 || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return nil
	}
	markerName := serviceLogSlotMarkerName(base, index)
	info, err := dirRoot.Lstat(markerName)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !service.SingleLinkInRoot(dirRoot, markerName, info) || info.Size() > serviceLogSlotMarkerMaxBytes {
		return nil
	}
	if marker, exists, valid, err := readServiceLogSlotMarkerInRoot(dirRoot, markerName); err != nil {
		return err
	} else if !exists || !valid || !marker.matchesOwner(installID, index) {
		return nil
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) || !sameRegularFileInRoot(dirRoot, markerName, info) {
		return nil
	}
	if err := dirRoot.Remove(markerName); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func recordMismatchedBackupInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base, installID, streamID string, streamInfo os.FileInfo, index int, name string) error {
	if installID == "" || streamID == "" || index <= 0 || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return nil
	}
	markerName := serviceLogSlotMarkerName(base, index)
	if _, exists, _, err := readServiceLogSlotMarkerInRoot(dirRoot, markerName); err != nil {
		return err
	} else if exists {
		return nil
	}
	info, err := dirRoot.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	fileID, ok := service.FileIdentityInRoot(dirRoot, name, info)
	if !ok || fileID == "" {
		return nil
	}
	content := fmt.Sprintf("mismatch %s %d %s\n", installID, index, fileID)
	_, err = writeServiceLogSlotMarkerInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, index, content)
	return err
}

func isStaleServiceLogSlotMarkerInRoot(dirRoot *os.Root, base, installID, name string, info os.FileInfo) bool {
	if installID == "" || info == nil || info.Size() > serviceLogSlotMarkerMaxBytes {
		return false
	}
	wantIndex, ok := parseServiceLogSlotMarkerName(base, name)
	if !ok {
		return false
	}
	slotName := rotatedLogPath(base, wantIndex)
	_, err := dirRoot.Lstat(slotName)
	if !errors.Is(err, os.ErrNotExist) {
		return false
	}
	marker, exists, valid, err := readServiceLogSlotMarkerInRoot(dirRoot, name)
	return err == nil && exists && valid && marker.matchesOwner(installID, wantIndex)
}

func parseServiceLogSnapshotName(base, name string) (streamID, fileID string, ok bool) {
	suffix, found := strings.CutPrefix(name, base+".snapshot-")
	if !found || suffix == "" {
		return "", "", false
	}
	parts := strings.Split(suffix, "-")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func isOwnedServiceLogSnapshotInRoot(dirRoot *os.Root, base, streamID, name string, info os.FileInfo) bool {
	if streamID == "" {
		return false
	}
	wantStreamID, wantFileID, ok := parseServiceLogSnapshotName(base, name)
	if !ok || wantStreamID != streamID {
		return false
	}
	actualFileID, ok := service.FileIdentityInRoot(dirRoot, name, info)
	return ok && actualFileID == wantFileID
}

type serviceLogCompactMarker struct {
	installID      string
	streamID       string
	snapshotName   string
	snapshotFileID string
	snapshotSize   int64
	snapshotMtime  int64
	consumedEnd    int64
	consumedLen    int64
	consumedSHA256 string
}

func serviceLogCompactMarkerName(base string) string {
	return base + ".compact"
}

func parseServiceLogCompactMarker(base string, raw []byte) (serviceLogCompactMarker, bool) {
	fields := strings.Fields(string(raw))
	if (len(fields) != 7 && len(fields) != 10) || fields[0] != "compact" {
		return serviceLogCompactMarker{}, false
	}
	installID := fields[1]
	streamID := fields[2]
	snapshotName := fields[3]
	snapshotFileID := fields[4]
	if installID == "" || streamID == "" || snapshotName == "" || snapshotFileID == "" {
		return serviceLogCompactMarker{}, false
	}
	snapStreamID, snapFileID, ok := parseServiceLogSnapshotName(base, snapshotName)
	if !ok || snapStreamID != streamID || snapFileID != snapshotFileID {
		return serviceLogCompactMarker{}, false
	}
	size, err := strconv.ParseInt(fields[5], 10, 64)
	if err != nil || size < 0 {
		return serviceLogCompactMarker{}, false
	}
	mtimeNano, err := strconv.ParseInt(fields[6], 10, 64)
	if err != nil {
		return serviceLogCompactMarker{}, false
	}
	marker := serviceLogCompactMarker{
		installID:      installID,
		streamID:       streamID,
		snapshotName:   snapshotName,
		snapshotFileID: snapshotFileID,
		snapshotSize:   size,
		snapshotMtime:  mtimeNano,
	}
	if len(fields) == 10 {
		consumedEnd, err := strconv.ParseInt(fields[7], 10, 64)
		if err != nil || consumedEnd <= 0 {
			return serviceLogCompactMarker{}, false
		}
		consumedLen, err := strconv.ParseInt(fields[8], 10, 64)
		if err != nil || consumedLen <= 0 || consumedLen > consumedEnd {
			return serviceLogCompactMarker{}, false
		}
		decoded, err := hex.DecodeString(fields[9])
		if err != nil || len(decoded) != sha256.Size || strings.ToLower(fields[9]) != fields[9] {
			return serviceLogCompactMarker{}, false
		}
		marker.consumedEnd = consumedEnd
		marker.consumedLen = consumedLen
		marker.consumedSHA256 = fields[9]
	}
	return marker, true
}

func readServiceLogCompactMarkerInRoot(dirRoot *os.Root, base string) (marker serviceLogCompactMarker, exists bool, valid bool, retErr error) {
	markerName := serviceLogCompactMarkerName(base)
	info, err := dirRoot.Lstat(markerName)
	if errors.Is(err, os.ErrNotExist) {
		return serviceLogCompactMarker{}, false, false, nil
	}
	if err != nil {
		return serviceLogCompactMarker{}, true, false, err
	}
	if !info.Mode().IsRegular() || !service.SingleLinkInRoot(dirRoot, markerName, info) || info.Size() > serviceLogSlotMarkerMaxBytes {
		return serviceLogCompactMarker{}, true, false, nil
	}
	file, err := dirRoot.Open(markerName)
	if errors.Is(err, os.ErrNotExist) {
		return serviceLogCompactMarker{}, false, false, nil
	}
	if err != nil {
		return serviceLogCompactMarker{}, true, false, err
	}
	defer func() {
		retErr = errors.Join(retErr, file.Close())
	}()
	openedInfo, err := file.Stat()
	if err != nil {
		return serviceLogCompactMarker{}, true, false, err
	}
	if !openedInfo.Mode().IsRegular() || !service.SingleLinkFile(file, openedInfo) || !os.SameFile(openedInfo, info) || openedInfo.Size() > serviceLogSlotMarkerMaxBytes {
		return serviceLogCompactMarker{}, true, false, nil
	}
	raw, err := io.ReadAll(io.LimitReader(file, serviceLogSlotMarkerMaxBytes+1))
	if err != nil {
		return serviceLogCompactMarker{}, true, false, err
	}
	if len(raw) > serviceLogSlotMarkerMaxBytes {
		return serviceLogCompactMarker{}, true, false, nil
	}
	parsed, ok := parseServiceLogCompactMarker(base, raw)
	if !ok {
		return serviceLogCompactMarker{}, true, false, nil
	}
	return parsed, true, true, nil
}

func writeServiceLogCompactMarkerInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	installID string,
	streamID string,
	streamInfo os.FileInfo,
	snapshotName string,
	snapshotInfo os.FileInfo,
	consumedEnd int64,
	consumedLen int64,
	consumedSHA256 string,
) (written bool, retErr error) {
	if installID == "" || streamID == "" || snapshotName == "" || snapshotInfo == nil || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return false, nil
	}
	activeMatches, err := activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
	if err != nil || !activeMatches {
		return false, err
	}
	snapFileID, ok := service.FileIdentityInRoot(dirRoot, snapshotName, snapshotInfo)
	if !ok || snapFileID == "" {
		return false, nil
	}
	markerName := serviceLogCompactMarkerName(base)
	var existingInfo os.FileInfo
	if info, err := dirRoot.Lstat(markerName); err == nil {
		if !info.Mode().IsRegular() || !service.SingleLinkInRoot(dirRoot, markerName, info) || info.Size() > serviceLogSlotMarkerMaxBytes {
			return false, nil
		}
		if existing, exists, valid, readErr := readServiceLogCompactMarkerInRoot(dirRoot, base); readErr != nil {
			return false, readErr
		} else if exists && (!valid || existing.installID != installID || existing.streamID != streamID) {
			return false, nil
		}
		existingInfo = info
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	tmpName, tmpFile, tmpInfo, owned, err := createSnapshotInRoot(dir, dirInfo, dirRoot, base, streamID)
	if err != nil || !owned {
		return false, err
	}
	published := false
	defer func() {
		if published {
			return
		}
		retErr = errors.Join(retErr, removeOwnedSnapshotInRoot(dir, dirInfo, dirRoot, tmpName, tmpInfo))
	}()
	content := fmt.Sprintf("compact %s %s %s %s %d %d\n", installID, streamID, snapshotName, snapFileID, snapshotInfo.Size(), snapshotInfo.ModTime().UnixNano())
	if consumedEnd > 0 && consumedLen > 0 && consumedSHA256 != "" {
		content = fmt.Sprintf("compact %s %s %s %s %d %d %d %d %s\n", installID, streamID, snapshotName, snapFileID, snapshotInfo.Size(), snapshotInfo.ModTime().UnixNano(), consumedEnd, consumedLen, consumedSHA256)
	}
	_, writeErr := io.WriteString(tmpFile, content)
	closeErr := tmpFile.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return false, err
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, tmpName, tmpInfo) {
		return false, nil
	}
	activeMatches, err = activeMarkerMatchesInRoot(dirRoot, base, installID, streamID)
	if err != nil || !activeMatches {
		return false, err
	}
	if existingInfo == nil {
		if err := moveFileNoReplaceInRoot(dirRoot, tmpName, markerName); err != nil {
			if errors.Is(err, os.ErrExist) || errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			return false, err
		}
		published = true
		return true, nil
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, markerName, existingInfo) {
		return false, nil
	}
	if err := dirRoot.Rename(tmpName, markerName); err != nil {
		return false, err
	}
	published = true
	return true, nil
}

func removeServiceLogCompactMarkerInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base, installID, streamID string, streamInfo os.FileInfo) error {
	if installID == "" || streamID == "" || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return nil
	}
	markerName := serviceLogCompactMarkerName(base)
	info, err := dirRoot.Lstat(markerName)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !service.SingleLinkInRoot(dirRoot, markerName, info) || info.Size() > serviceLogSlotMarkerMaxBytes {
		return nil
	}
	if marker, exists, valid, err := readServiceLogCompactMarkerInRoot(dirRoot, base); err != nil {
		return err
	} else if !exists || !valid || marker.installID != installID || marker.streamID != streamID {
		return nil
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) || !sameRegularFileInRoot(dirRoot, markerName, info) {
		return nil
	}
	if err := dirRoot.Remove(markerName); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func isProtectedCompactSnapshotInRoot(dirRoot *os.Root, base, installID, streamID, name string, info os.FileInfo) bool {
	if installID == "" || streamID == "" || info == nil {
		return false
	}
	marker, exists, valid, err := readServiceLogCompactMarkerInRoot(dirRoot, base)
	if err != nil || !exists || !valid || marker.installID != installID || marker.streamID != streamID || marker.snapshotName != name {
		return false
	}
	actualFileID, ok := service.FileIdentityInRoot(dirRoot, name, info)
	return ok && actualFileID == marker.snapshotFileID && info.Size() == marker.snapshotSize && info.ModTime().UnixNano() == marker.snapshotMtime
}

func parseRotatedLogIndex(base, name string) (int, bool) {
	suffix, ok := strings.CutPrefix(name, base+".")
	if !ok || suffix == "" {
		return 0, false
	}
	index, err := strconv.Atoi(suffix)
	if err != nil || index <= 0 || strconv.Itoa(index) != suffix {
		return 0, false
	}
	return index, true
}

func ensureActiveLogIdentityInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base, streamID string, streamInfo os.FileInfo) (string, bool, error) {
	if streamID == "" || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return "", false, nil
	}
	installID, err := service.ActiveLogInstallIdentity(dir, base)
	if err != nil {
		return "", false, err
	}
	recorded, exists, valid, err := service.ReadActiveLogMarkerInRoot(dirRoot, base)
	if err != nil {
		return "", false, err
	}
	if exists {
		return installID, valid && recorded.InstallID == installID && recorded.FileID == streamID, nil
	}
	evidenced, err := hasIndependentStreamOwnershipInRoot(dirRoot, base, installID, streamID)
	if err != nil || !evidenced {
		return installID, false, err
	}
	written, err := service.WriteActiveLogMarkerInRoot(dir, dirInfo, dirRoot, base, installID, streamID, streamInfo, false)
	return installID, written, err
}

func upgradeUnmarkedActiveLogInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base, installID string, streamInfo os.FileInfo) error {
	if installID == "" || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return nil
	}
	_, activeExists, _, err := service.ReadActiveLogMarkerInRoot(dirRoot, base)
	if err != nil || activeExists {
		return err
	}
	_, compactExists, _, err := readServiceLogCompactMarkerInRoot(dirRoot, base)
	if err != nil || compactExists {
		return err
	}
	slotMarker, slotExists, slotValid, err := readServiceLogSlotMarkerInRoot(dirRoot, serviceLogSlotMarkerName(base, 1))
	if err != nil {
		return err
	}
	if slotExists && (!slotValid || !slotMarker.matchesOwner(installID, 1)) {
		return nil
	}
	_, err = service.UpgradeUnmarkedServiceLogInRoot(dir, dirInfo, dirRoot, base, installID, streamInfo)
	return err
}

func hasIndependentStreamOwnershipInRoot(dirRoot *os.Root, base, installID, streamID string) (bool, error) {
	if installID == "" || streamID == "" {
		return false, nil
	}
	compactMarker, exists, valid, err := readServiceLogCompactMarkerInRoot(dirRoot, base)
	if err != nil {
		return false, err
	}
	if exists && valid && compactMarker.installID == installID && compactMarker.streamID == streamID {
		return true, nil
	}
	slotMarker, exists, valid, err := readServiceLogSlotMarkerInRoot(dirRoot, serviceLogSlotMarkerName(base, 1))
	if err != nil {
		return false, err
	}
	if exists && valid && slotMarker.kind == "owned" && slotMarker.matchesOwner(installID, 1) &&
		slotMarker.pendingTruncate != nil && slotMarker.pendingTruncate.streamID == streamID {
		return true, nil
	}
	return false, nil
}

func moveFileNoReplaceInRoot(dirRoot *os.Root, from, to string) error {
	return service.MoveFileNoReplaceInRoot(dirRoot, from, to)
}

func openScheduledTaskLogs(configPath string) (*os.File, *os.File, error) {
	outPath, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
	stdout, err := service.OpenRegularServiceLog(outPath)
	if err != nil {
		return nil, nil, fmt.Errorf("open service stdout: %w", err)
	}
	stderr, err := service.OpenRegularServiceLog(errPath)
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("open service stderr: %w", err), stdout.Close())
	}
	return stdout, stderr, nil
}
