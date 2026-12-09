package cli

import (
	"context"
	"crypto/rand"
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
	serviceLogRetentionInterval     = time.Second
	serviceLogExcessBackupPassLimit = 64
)

type serviceLog struct {
	path              string
	stream            *os.File
	pruneRoot         *os.Root
	pruneDir          *os.File
	rotateProbeIndex  int
	rotateGapIndex    int
	rotateEvictGap    bool
	rotateProbedSlots []os.FileInfo
	onBackupProbe     func(name string)
}

type excessBackupCandidate struct {
	name string
	info os.FileInfo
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
	return startServiceLogRetention(ctx, string(manager), cfg.Global.Path, runtimeLogRotation(cfg.Runtime), stdout, stderr)
}

func startServiceLogRetention(ctx context.Context, manager, configPath string, rotation logRotation, stdout, stderr *os.File) func() {
	if manager != string(service.ManagerLaunchd) && manager != string(service.ManagerSystemd) && manager != string(service.ManagerScheduledTask) {
		return func() {}
	}
	if strings.TrimSpace(configPath) == "" {
		return func() {}
	}
	if rotation.MaxSizeBytes <= 0 {
		rotation.MaxSizeBytes = int64(defaultRuntimeLogMaxSizeBytes)
	}
	if rotation.MaxBackups <= 0 {
		rotation.MaxBackups = defaultRuntimeLogMaxBackups
	}
	outPath, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
	logs := []serviceLog{{path: outPath, stream: stdout}, {path: errPath, stream: stderr}}
	retain := func() {
		for i := range logs {
			if err := logs[i].retain(rotation); err != nil {
				slog.WarnContext(ctx, "retain service log failed", "path", logs[i].path, "error", err)
			}
		}
	}
	retain()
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
		ticker := time.NewTicker(serviceLogRetentionInterval)
		defer ticker.Stop()
		for {
			select {
			case <-retentionCtx.Done():
				return
			case <-ticker.C:
				retain()
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (log *serviceLog) retain(rotation logRotation) error {
	return log.retainWithCopy(rotation, io.Copy)
}

func (log *serviceLog) retainWithCopy(rotation logRotation, copySnapshot func(io.Writer, io.Reader) (int64, error)) (retErr error) {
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
	oversized, pruneErr := log.scanAndPruneLogBackups(dirInfo, streamInfo, rotation)
	needRotate := info.Size() > rotation.MaxSizeBytes
	if !needRotate {
		log.resetRotateState()
	}
	if !needRotate && len(oversized) == 0 {
		return pruneErr
	}
	dirRoot, ok, err := openOwnedLogRoot(dir, dirInfo)
	if err != nil {
		return errors.Join(pruneErr, err)
	}
	if !ok {
		return errors.Join(pruneErr, log.close())
	}
	defer func() {
		retErr = errors.Join(retErr, dirRoot.Close())
	}()
	base := filepath.Base(log.path)
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return errors.Join(pruneErr, log.close())
	}
	if needRotate {
		owned, shiftedMin, shiftedMax, removedMax, err := log.rotateActiveInRoot(dir, dirInfo, dirRoot, base, streamInfo, rotation, copySnapshot)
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
		if err := log.trimOversizedLogBackupsInRoot(dir, dirInfo, dirRoot, base, streamInfo, oversized, rotation.MaxSizeBytes, copySnapshot); err != nil {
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
	streamInfo os.FileInfo,
	rotation logRotation,
	copySnapshot func(io.Writer, io.Reader) (int64, error),
) (owned bool, shiftedMin, shiftedMax int, removedMax bool, retErr error) {
	if rotation.MaxBackups < 1 {
		log.resetRotateState()
		return true, 0, 0, false, nil
	}
	if !log.rotateStateValid(rotation.MaxBackups) {
		log.resetRotateState()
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
			if !info.Mode().IsRegular() {
				log.resetRotateState()
				return true, 0, 0, false, fmt.Errorf("log backup %s is not a regular file", name)
			}
			if !service.SingleLinkInRoot(dirRoot, name, info) {
				log.resetRotateState()
				return true, 0, 0, false, fmt.Errorf("log backup %s has multiple links", name)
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
			if !sameProbedSlotsInRoot(dir, dirInfo, dirRoot, base, checkStart, log.rotateProbedSlots[checkStart-1:log.rotateGapIndex]) {
				return false, 0, 0, false, log.close()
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
				return false, 0, 0, false, log.close()
			}
			if err := dirRoot.Remove(maxName); err != nil && !errors.Is(err, os.ErrNotExist) {
				log.resetRotateState()
				return true, 0, 0, false, err
			}
			removedMax = true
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
				return false, shiftedMin, shiftedMax, removedMax, log.close()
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
				return false, shiftedMin, shiftedMax, removedMax, log.close()
			}
			if err := moveFileNoReplaceInRoot(dirRoot, fromName, toName); err != nil {
				if errors.Is(err, os.ErrExist) || errors.Is(err, os.ErrNotExist) {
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
	if !sameBackupSlotsInRoot(dir, dirInfo, dirRoot, base, backups) {
		return false, shiftedMin, shiftedMax, removedMax, log.close()
	}
	backupName, backupInfo, copiedEnd, owned, err := log.stageRotateSnapshotInRoot(dir, dirInfo, dirRoot, base, streamInfo, rotation.MaxSizeBytes, copySnapshot)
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
	rotated, finalShiftedMax, finalRemovedMax, err := rotateLogBackupsInRoot(dir, dirInfo, dirRoot, base, backups)
	if err != nil {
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
	if _, err := dirRoot.Lstat(rotatedLogPath(base, 1)); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return true, shiftedMin, shiftedMax, removedMax, err
		}
		return false, shiftedMin, shiftedMax, removedMax, log.close()
	}
	if err := moveFileNoReplaceInRoot(dirRoot, backupName, rotatedLogPath(base, 1)); err != nil {
		if errors.Is(err, os.ErrExist) || errors.Is(err, os.ErrNotExist) {
			return false, shiftedMin, shiftedMax, removedMax, log.close()
		}
		return true, shiftedMin, shiftedMax, removedMax, err
	}
	backupPublished = true
	carryover, owned, err := log.readAppendedTailInRoot(dir, dirInfo, dirRoot, base, streamInfo, copiedEnd, rotation.MaxSizeBytes)
	if err != nil {
		return owned, shiftedMin, shiftedMax, removedMax, err
	}
	if !owned {
		return false, shiftedMin, shiftedMax, removedMax, nil
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) || !service.SingleLinkFile(log.stream, streamInfo) {
		return false, shiftedMin, shiftedMax, removedMax, log.close()
	}
	if err := log.stream.Truncate(0); err != nil {
		return true, shiftedMin, shiftedMax, removedMax, err
	}
	if _, err := log.stream.Seek(0, io.SeekStart); err != nil {
		return true, shiftedMin, shiftedMax, removedMax, err
	}
	if len(carryover) > 0 {
		if _, err := log.stream.Write(carryover); err != nil {
			return true, shiftedMin, shiftedMax, removedMax, err
		}
	}
	return true, shiftedMin, shiftedMax, removedMax, nil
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

func (log *serviceLog) stageRotateSnapshotInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	streamInfo os.FileInfo,
	maxSizeBytes int64,
	copySnapshot func(io.Writer, io.Reader) (int64, error),
) (name string, info os.FileInfo, copiedEnd int64, owned bool, retErr error) {
	source, err := dirRoot.Open(base)
	if err != nil {
		return "", nil, 0, true, err
	}
	defer func() {
		retErr = errors.Join(retErr, source.Close())
	}()
	sourceInfo, err := source.Stat()
	if err != nil {
		return "", nil, 0, true, err
	}
	if !service.SingleLinkFile(source, sourceInfo) || !os.SameFile(sourceInfo, streamInfo) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return "", nil, 0, false, log.close()
	}
	streamID, ok := service.FileIdentity(log.stream, streamInfo)
	if !ok {
		return "", nil, 0, false, log.close()
	}
	backupName, backup, backupInfo, owned, err := createSnapshotInRoot(dir, dirInfo, dirRoot, base, streamID)
	if err != nil {
		return "", nil, 0, owned, err
	}
	if !owned {
		return "", nil, 0, false, log.close()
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
	_, copyErr := copySnapshot(backup, tail)
	if err := errors.Join(copyErr, backup.Close()); err != nil {
		return "", nil, 0, true, fmt.Errorf("snapshot service log: %w", err)
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, backupName, backupInfo) {
		return "", nil, 0, false, log.close()
	}
	staged = true
	return backupName, backupInfo, copiedEnd, true, nil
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
		if probed := log.probedSlotInfo(candidate.index); probed != nil && !os.SameFile(probed, candidate.info) {
			return errors.Join(trimErr, log.close())
		}
		name := rotatedLogPath(base, candidate.index)
		if log.onBackupProbe != nil {
			log.onBackupProbe(name)
		}
		newInfo, didTrim, err := trimOversizedLogBackupInRoot(dir, dirInfo, dirRoot, base, streamID, streamInfo, name, candidate.info, maxSizeBytes, copySnapshot)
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

func trimOversizedLogBackupInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	streamID string,
	streamInfo os.FileInfo,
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
	if !service.SingleLinkInRoot(dirRoot, name, info) || !os.SameFile(info, expectedInfo) || info.Size() <= maxSizeBytes {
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
	closeErr := snapshot.Close()
	sourceClosed = true
	sourceCloseErr := source.Close()
	if err := errors.Join(copyErr, closeErr, sourceCloseErr); err != nil {
		return nil, false, fmt.Errorf("trim service log backup: %w", err)
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, name, expectedInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, snapshotName, snapshotInfo) {
		return nil, false, nil
	}
	if err := dirRoot.Rename(snapshotName, name); err != nil {
		return nil, false, err
	}
	published = true
	return snapshotInfo, true, nil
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
	var excess []excessBackupCandidate
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() {
			continue
		}
		_, _, isSnapshot := parseServiceLogSnapshotName(base, name)
		index, ok := parseRotatedLogIndex(base, name)
		if !ok && !isSnapshot {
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
			if isOwnedServiceLogSnapshotInRoot(pruneRoot, base, streamID, name, info) {
				excess = append(excess, excessBackupCandidate{name: name, info: info})
			}
			continue
		}
		if index > rotation.MaxBackups {
			excess = append(excess, excessBackupCandidate{name: name, info: info})
			continue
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
		info, err := pruneRoot.Lstat(candidate.name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			pruneErr = errors.Join(pruneErr, err)
			continue
		}
		if !service.SingleLinkInRoot(pruneRoot, candidate.name, info) || !sameBackupSlotInfo(info, candidate.info) {
			continue
		}
		if err := pruneRoot.Remove(candidate.name); err != nil && !errors.Is(err, os.ErrNotExist) {
			pruneErr = errors.Join(pruneErr, err)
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
	if streamID == "" {
		return "", nil, nil, false, nil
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
		info, statErr := file.Stat()
		if statErr != nil {
			closeErr := file.Close()
			return "", nil, nil, true, errors.Join(statErr, closeErr, dirRoot.Remove(tmpName))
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

func sameProbedSlotsInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base string, startIndex int, slots []os.FileInfo) bool {
	if !sameOwnedLogDir(dir, dirInfo) {
		return false
	}
	for i, expected := range slots {
		name := rotatedLogPath(base, startIndex+i)
		info, err := dirRoot.Lstat(name)
		if err != nil || !service.SingleLinkInRoot(dirRoot, name, info) || !sameBackupSlotInfo(info, expected) {
			return false
		}
	}
	return true
}

func sameBackupSlotsInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base string, snapshot backupSlotSnapshot) bool {
	if !sameProbedSlotsInRoot(dir, dirInfo, dirRoot, base, 1, snapshot.slots) {
		return false
	}
	if snapshot.firstGap > 0 {
		if _, err := dirRoot.Lstat(rotatedLogPath(base, snapshot.firstGap)); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

func rotateLogBackupsInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base string, snapshot backupSlotSnapshot) (bool, int, bool, error) {
	if !sameBackupSlotsInRoot(dir, dirInfo, dirRoot, base, snapshot) {
		return false, 0, false, nil
	}
	if snapshot.maxBackups < 1 || len(snapshot.slots) == 0 {
		return true, 0, false, nil
	}
	lastShiftIndex := len(snapshot.slots)
	removedMax := false
	if snapshot.firstGap == 0 {
		maxName := rotatedLogPath(base, snapshot.maxBackups)
		if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, maxName, snapshot.slots[len(snapshot.slots)-1]) {
			return false, 0, false, nil
		}
		if err := dirRoot.Remove(maxName); err != nil && !errors.Is(err, os.ErrNotExist) {
			return true, 0, false, err
		}
		removedMax = true
		lastShiftIndex = len(snapshot.slots) - 1
	}
	for index := lastShiftIndex; index >= 1; index-- {
		from := rotatedLogPath(base, index)
		to := rotatedLogPath(base, index+1)
		if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, from, snapshot.slots[index-1]) {
			return false, 0, false, nil
		}
		if _, err := dirRoot.Lstat(to); !errors.Is(err, os.ErrNotExist) {
			if err != nil {
				return true, 0, false, err
			}
			return false, 0, false, nil
		}
		if err := moveFileNoReplaceInRoot(dirRoot, from, to); err != nil {
			if errors.Is(err, os.ErrExist) || errors.Is(err, os.ErrNotExist) {
				return false, 0, false, nil
			}
			return true, 0, false, err
		}
	}
	return true, lastShiftIndex, removedMax, nil
}

func validRootEntryName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/\`)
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
