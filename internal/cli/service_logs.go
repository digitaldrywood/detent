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
	path               string
	stream             *os.File
	pruneRoot          *os.Root
	pruneDir           *os.File
	rotateProbeIndex   int
	rotateGapIndex     int
	rotateEvictGap     bool
	rotateEvictInfo    os.FileInfo
	rotateSnapshotName string
	rotateSnapshotInfo os.FileInfo
	onBackupProbe      func(name string)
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
	valid      bool
}

func (log *serviceLog) resetRotateState() {
	log.rotateProbeIndex = 0
	log.rotateGapIndex = 0
	log.rotateEvictGap = false
	log.rotateEvictInfo = nil
	log.rotateSnapshotName = ""
	log.rotateSnapshotInfo = nil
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
	if !needRotate && log.rotateSnapshotName == "" {
		log.resetRotateState()
	}
	if !needRotate && len(oversized) == 0 && log.rotateSnapshotName == "" {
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
	if !needRotate {
		if err := log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot); err != nil {
			log.resetRotateState()
			return errors.Join(pruneErr, err)
		}
		log.resetRotateState()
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
		cleanupErr := log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot)
		log.resetRotateState()
		return true, 0, 0, false, cleanupErr
	}
	if log.rotateGapIndex > rotation.MaxBackups || log.rotateProbeIndex > rotation.MaxBackups {
		if err := log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot); err != nil {
			log.resetRotateState()
			return true, 0, 0, false, err
		}
		log.resetRotateState()
	}
	remaining := serviceLogExcessBackupPassLimit
	var probedSlots []os.FileInfo
	probedFromStart := false
	if log.rotateGapIndex == 0 {
		startIndex := log.rotateProbeIndex
		if startIndex < 1 {
			startIndex = 1
			probedFromStart = true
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
				log.rotateEvictInfo = nil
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
			if probedFromStart {
				probedSlots = append(probedSlots, info)
			}
			if index == rotation.MaxBackups {
				log.rotateGapIndex = rotation.MaxBackups
				log.rotateProbeIndex = 0
				log.rotateEvictGap = true
				log.rotateEvictInfo = info
				break
			}
			log.rotateProbeIndex = index + 1
		}
		if log.rotateGapIndex == 0 {
			return true, 0, 0, false, nil
		}
	}
	owned, err := log.ensureRotateSnapshotInRoot(dir, dirInfo, dirRoot, base, streamInfo, rotation.MaxSizeBytes, copySnapshot)
	if err != nil {
		if owned {
			log.resetRotateState()
		}
		return owned, 0, 0, false, err
	}
	if !owned {
		return false, 0, 0, false, nil
	}
	neededForFinish := log.rotateGapIndex - 1
	if log.rotateEvictGap {
		neededForFinish++
	}
	if neededForFinish > remaining {
		if log.rotateEvictGap && remaining > 0 {
			if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) || !service.SingleLinkFile(log.stream, streamInfo) {
				return false, 0, 0, false, errors.Join(log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot), log.close())
			}
			maxName := rotatedLogPath(base, log.rotateGapIndex)
			if log.onBackupProbe != nil {
				log.onBackupProbe(maxName)
			}
			remaining--
			if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) || !service.SingleLinkFile(log.stream, streamInfo) {
				return false, 0, 0, false, errors.Join(log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot), log.close())
			}
			info, err := dirRoot.Lstat(maxName)
			if errors.Is(err, os.ErrNotExist) {
				return false, 0, 0, false, errors.Join(log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot), log.close())
			}
			if err != nil {
				cleanupErr := log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot)
				log.resetRotateState()
				return true, 0, 0, false, errors.Join(err, cleanupErr)
			}
			if !info.Mode().IsRegular() {
				cleanupErr := log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot)
				log.resetRotateState()
				return true, 0, 0, false, errors.Join(fmt.Errorf("log backup %s is not a regular file", maxName), cleanupErr)
			}
			if !service.SingleLinkInRoot(dirRoot, maxName, info) {
				cleanupErr := log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot)
				log.resetRotateState()
				return true, 0, 0, false, errors.Join(fmt.Errorf("log backup %s has multiple links", maxName), cleanupErr)
			}
			if log.rotateEvictInfo == nil || !os.SameFile(info, log.rotateEvictInfo) {
				return false, 0, 0, false, errors.Join(log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot), log.close())
			}
			if err := dirRoot.Remove(maxName); err != nil && !errors.Is(err, os.ErrNotExist) {
				cleanupErr := log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot)
				log.resetRotateState()
				return true, 0, 0, false, errors.Join(err, cleanupErr)
			}
			removedMax = true
			log.rotateEvictGap = false
			log.rotateEvictInfo = nil
		}
		for remaining > 0 && log.rotateGapIndex > 1 {
			if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) || !service.SingleLinkFile(log.stream, streamInfo) {
				return false, shiftedMin, shiftedMax, removedMax, errors.Join(log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot), log.close())
			}
			toName := rotatedLogPath(base, log.rotateGapIndex)
			if _, err := dirRoot.Lstat(toName); !errors.Is(err, os.ErrNotExist) {
				if err != nil {
					cleanupErr := log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot)
					log.resetRotateState()
					return true, shiftedMin, shiftedMax, removedMax, errors.Join(err, cleanupErr)
				}
				return false, shiftedMin, shiftedMax, removedMax, errors.Join(log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot), log.close())
			}
			fromIndex := log.rotateGapIndex - 1
			fromName := rotatedLogPath(base, fromIndex)
			if log.onBackupProbe != nil {
				log.onBackupProbe(fromName)
			}
			remaining--
			if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) || !service.SingleLinkFile(log.stream, streamInfo) {
				return false, shiftedMin, shiftedMax, removedMax, errors.Join(log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot), log.close())
			}
			info, err := dirRoot.Lstat(fromName)
			if errors.Is(err, os.ErrNotExist) {
				log.rotateGapIndex = fromIndex
				continue
			}
			if err != nil {
				cleanupErr := log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot)
				log.resetRotateState()
				return true, shiftedMin, shiftedMax, removedMax, errors.Join(err, cleanupErr)
			}
			if !info.Mode().IsRegular() {
				cleanupErr := log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot)
				log.resetRotateState()
				return true, shiftedMin, shiftedMax, removedMax, errors.Join(fmt.Errorf("log backup %s is not a regular file", fromName), cleanupErr)
			}
			if !service.SingleLinkInRoot(dirRoot, fromName, info) {
				cleanupErr := log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot)
				log.resetRotateState()
				return true, shiftedMin, shiftedMax, removedMax, errors.Join(fmt.Errorf("log backup %s has multiple links", fromName), cleanupErr)
			}
			if err := dirRoot.Rename(fromName, toName); err != nil {
				cleanupErr := log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot)
				log.resetRotateState()
				return true, shiftedMin, shiftedMax, removedMax, errors.Join(err, cleanupErr)
			}
			if shiftedMax == 0 {
				shiftedMax = fromIndex
			}
			shiftedMin = fromIndex
			log.rotateGapIndex = fromIndex
		}
		if log.rotateGapIndex > 1 {
			return true, shiftedMin, shiftedMax, removedMax, nil
		}
	}
	backupPublished := false
	defer func() {
		if !backupPublished {
			retErr = errors.Join(retErr, log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot))
		}
		log.resetRotateState()
	}()
	var backups backupSlotSnapshot
	if probedFromStart {
		backups = backupSlotSnapshot{
			slots:      probedSlots,
			maxBackups: log.rotateGapIndex,
			valid:      true,
		}
		if !log.rotateEvictGap {
			backups.firstGap = log.rotateGapIndex
		}
	} else {
		var err error
		backups, err = snapshotRegularLogBackupsInRoot(dirRoot, base, log.rotateGapIndex, log.rotateEvictGap, log.onBackupProbe)
		if err != nil {
			return true, shiftedMin, shiftedMax, removedMax, err
		}
		if !backups.valid {
			return false, shiftedMin, shiftedMax, removedMax, errors.Join(log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot), log.close())
		}
		if log.rotateEvictGap {
			if log.rotateEvictInfo == nil || len(backups.slots) != log.rotateGapIndex || !os.SameFile(backups.slots[len(backups.slots)-1], log.rotateEvictInfo) {
				return false, shiftedMin, shiftedMax, removedMax, errors.Join(log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot), log.close())
			}
		}
	}
	backupName := log.rotateSnapshotName
	backupInfo := log.rotateSnapshotInfo
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, backupName, backupInfo) {
		return false, shiftedMin, shiftedMax, removedMax, errors.Join(log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot), log.close())
	}
	rotated, finalShiftedMax, finalRemovedMax, err := rotateLogBackupsInRoot(dir, dirInfo, dirRoot, base, backups)
	if err != nil {
		return true, shiftedMin, shiftedMax, removedMax, err
	}
	if !rotated {
		return false, shiftedMin, shiftedMax, removedMax, errors.Join(log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot), log.close())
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
		return false, shiftedMin, shiftedMax, removedMax, errors.Join(log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot), log.close())
	}
	if _, err := dirRoot.Lstat(rotatedLogPath(base, 1)); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return true, shiftedMin, shiftedMax, removedMax, err
		}
		return false, shiftedMin, shiftedMax, removedMax, errors.Join(log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot), log.close())
	}
	if err := dirRoot.Rename(backupName, rotatedLogPath(base, 1)); err != nil {
		return true, shiftedMin, shiftedMax, removedMax, err
	}
	backupPublished = true
	log.rotateSnapshotName = ""
	log.rotateSnapshotInfo = nil
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) || !service.SingleLinkFile(log.stream, streamInfo) {
		return false, shiftedMin, shiftedMax, removedMax, log.close()
	}
	if err := log.stream.Truncate(0); err != nil {
		return true, shiftedMin, shiftedMax, removedMax, err
	}
	if _, err := log.stream.Seek(0, io.SeekStart); err != nil {
		return true, shiftedMin, shiftedMax, removedMax, err
	}
	return true, shiftedMin, shiftedMax, removedMax, nil
}

func (log *serviceLog) ensureRotateSnapshotInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	streamInfo os.FileInfo,
	maxSizeBytes int64,
	copySnapshot func(io.Writer, io.Reader) (int64, error),
) (owned bool, retErr error) {
	if log.rotateSnapshotName != "" {
		if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) ||
			!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, log.rotateSnapshotName, log.rotateSnapshotInfo) {
			return false, errors.Join(log.removeRotateSnapshotInRoot(dir, dirInfo, dirRoot), log.close())
		}
		return true, nil
	}
	source, err := dirRoot.Open(base)
	if err != nil {
		return true, err
	}
	defer func() {
		retErr = errors.Join(retErr, source.Close())
	}()
	sourceInfo, err := source.Stat()
	if err != nil {
		return true, err
	}
	if !service.SingleLinkFile(source, sourceInfo) || !os.SameFile(sourceInfo, streamInfo) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return false, log.close()
	}
	backupName, backup, backupInfo, err := createSnapshotInRoot(dirRoot, base)
	if err != nil {
		return true, err
	}
	staged := false
	defer func() {
		if staged {
			return
		}
		retErr = errors.Join(retErr, removeOwnedSnapshotInRoot(dir, dirInfo, dirRoot, backupName, backupInfo))
	}()
	tail := io.NewSectionReader(source, max(0, sourceInfo.Size()-maxSizeBytes), maxSizeBytes)
	_, copyErr := copySnapshot(backup, tail)
	if err := errors.Join(copyErr, backup.Close()); err != nil {
		return true, fmt.Errorf("snapshot service log: %w", err)
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, backupName, backupInfo) {
		return false, log.close()
	}
	log.rotateSnapshotName = backupName
	log.rotateSnapshotInfo = backupInfo
	staged = true
	return true, nil
}

func (log *serviceLog) removeRotateSnapshotInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root) error {
	name := log.rotateSnapshotName
	info := log.rotateSnapshotInfo
	log.rotateSnapshotName = ""
	log.rotateSnapshotInfo = nil
	if name == "" || info == nil {
		return nil
	}
	return removeOwnedSnapshotInRoot(dir, dirInfo, dirRoot, name, info)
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
	var trimErr error
	trimmed := 0
	for _, candidate := range oversized {
		if trimmed >= serviceLogExcessBackupPassLimit {
			break
		}
		if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
			return errors.Join(trimErr, log.close())
		}
		name := rotatedLogPath(base, candidate.index)
		if log.onBackupProbe != nil {
			log.onBackupProbe(name)
		}
		didTrim, err := trimOversizedLogBackupInRoot(dir, dirInfo, dirRoot, base, streamInfo, name, candidate.info, maxSizeBytes, copySnapshot)
		if err != nil {
			trimErr = errors.Join(trimErr, err)
		}
		if didTrim {
			trimmed++
		}
	}
	return trimErr
}

func trimOversizedLogBackupInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	streamInfo os.FileInfo,
	name string,
	expectedInfo os.FileInfo,
	maxSizeBytes int64,
	copySnapshot func(io.Writer, io.Reader) (int64, error),
) (trimmed bool, retErr error) {
	info, err := dirRoot.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !service.SingleLinkInRoot(dirRoot, name, info) || !os.SameFile(info, expectedInfo) || info.Size() <= maxSizeBytes {
		return false, nil
	}
	source, err := dirRoot.Open(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	sourceClosed := false
	defer func() {
		if !sourceClosed {
			retErr = errors.Join(retErr, source.Close())
		}
	}()
	sourceInfo, err := source.Stat()
	if err != nil {
		return false, err
	}
	if !service.SingleLinkFile(source, sourceInfo) ||
		!os.SameFile(sourceInfo, expectedInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, name, expectedInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
		return false, nil
	}
	if sourceInfo.Size() <= maxSizeBytes {
		return false, nil
	}
	snapshotName, snapshot, snapshotInfo, err := createSnapshotInRoot(dirRoot, base)
	if err != nil {
		return false, err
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
		return false, fmt.Errorf("trim service log backup: %w", err)
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, name, expectedInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, snapshotName, snapshotInfo) {
		return false, nil
	}
	if err := dirRoot.Rename(snapshotName, name); err != nil {
		return false, err
	}
	published = true
	return true, nil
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
	var excess []excessBackupCandidate
	for _, entry := range entries {
		name := entry.Name()
		index, ok := parseRotatedLogIndex(base, name)
		if !ok || !entry.Type().IsRegular() {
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
		if !service.SingleLinkInRoot(pruneRoot, candidate.name, info) || !os.SameFile(info, candidate.info) {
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

func createSnapshotInRoot(dirRoot *os.Root, base string) (string, *os.File, os.FileInfo, error) {
	for range 8 {
		name := fmt.Sprintf("%s.snapshot-%s", base, rand.Text())
		file, err := dirRoot.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", nil, nil, err
		}
		info, statErr := file.Stat()
		if statErr != nil {
			return "", nil, nil, errors.Join(statErr, file.Close(), dirRoot.Remove(name))
		}
		return name, file, info, nil
	}
	return "", nil, nil, errors.New("create service log snapshot: exhausted unique names")
}

func snapshotRegularLogBackupsInRoot(dirRoot *os.Root, base string, limit int, allowEvictLimit bool, onProbe func(string)) (backupSlotSnapshot, error) {
	snapshot := backupSlotSnapshot{maxBackups: limit, valid: true}
	if limit < 1 {
		return snapshot, nil
	}
	for index := 1; index <= limit; index++ {
		name := rotatedLogPath(base, index)
		if onProbe != nil {
			onProbe(name)
		}
		info, err := dirRoot.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			snapshot.firstGap = index
			return snapshot, nil
		}
		if err != nil {
			return backupSlotSnapshot{}, err
		}
		if !info.Mode().IsRegular() {
			return backupSlotSnapshot{}, fmt.Errorf("log backup %s is not a regular file", name)
		}
		if !service.SingleLinkInRoot(dirRoot, name, info) {
			return backupSlotSnapshot{}, fmt.Errorf("log backup %s has multiple links", name)
		}
		if index == limit && !allowEvictLimit {
			snapshot.valid = false
			return snapshot, nil
		}
		snapshot.slots = append(snapshot.slots, info)
	}
	return snapshot, nil
}

func sameBackupSlotsInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base string, snapshot backupSlotSnapshot) bool {
	if !sameOwnedLogDir(dir, dirInfo) {
		return false
	}
	for i, expected := range snapshot.slots {
		name := rotatedLogPath(base, i+1)
		info, err := dirRoot.Lstat(name)
		if err != nil || !service.SingleLinkInRoot(dirRoot, name, info) || !os.SameFile(info, expected) {
			return false
		}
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
		if err := dirRoot.Rename(from, to); err != nil && !errors.Is(err, os.ErrNotExist) {
			return true, 0, false, err
		}
	}
	return true, lastShiftIndex, removedMax, nil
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
