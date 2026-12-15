package cli

import (
	"context"
	"crypto/rand"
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
	serviceLogRetentionInterval = time.Second
	maxServiceLogScanEntries    = 256
	maxServiceLogPrunePerPass   = 64
)

type serviceLogDirCursor struct {
	dirInfo    os.FileInfo
	dirFile    *os.File
	trimCursor int
}

func (c *serviceLogDirCursor) close() error {
	if c == nil || c.dirFile == nil {
		return nil
	}
	err := c.dirFile.Close()
	c.dirFile = nil
	c.dirInfo = nil
	return err
}

func (c *serviceLogDirCursor) nextBatch(dirRoot *os.Root, rootStat os.FileInfo, limit int) ([]os.DirEntry, error) {
	if c == nil {
		dirFile, err := dirRoot.Open(".")
		if err != nil {
			return nil, err
		}
		entries, readErr := dirFile.ReadDir(limit)
		closeErr := dirFile.Close()
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return nil, errors.Join(readErr, closeErr)
		}
		return entries, closeErr
	}
	if c.dirFile != nil && (c.dirInfo == nil || !os.SameFile(c.dirInfo, rootStat)) {
		if err := c.close(); err != nil {
			return nil, err
		}
	}
	if c.dirFile == nil {
		dirFile, err := dirRoot.Open(".")
		if err != nil {
			return nil, err
		}
		c.dirFile = dirFile
		c.dirInfo = rootStat
	}
	entries, readErr := c.dirFile.ReadDir(limit)
	if errors.Is(readErr, io.EOF) || len(entries) < limit {
		if closeErr := c.close(); closeErr != nil {
			return entries, closeErr
		}
		return entries, nil
	}
	if readErr != nil {
		return nil, errors.Join(readErr, c.close())
	}
	return entries, nil
}

type serviceLog struct {
	path   string
	stream *os.File
	cursor *serviceLogDirCursor
}

func startBootServiceLogRetention(ctx context.Context, cfg BootConfig) func() {
	manager := cfg.serviceManager
	if !cfg.serviceManagerSet {
		manager = service.ManagerFromProcessEnvironment(runtime.GOOS, os.LookupEnv)
	}
	stdout, stderr := cfg.serviceStdout, cfg.serviceStderr
	if stdout == nil && stderr == nil && !cfg.serviceManagerSet {
		stdout, stderr = os.Stdout, os.Stderr
	}
	interval := cfg.serviceLogRetentionInterval
	if interval <= 0 {
		interval = serviceLogRetentionInterval
	}
	return startServiceLogRetentionWithInterval(ctx, string(manager), cfg.Global.Path, runtimeLogRotation(cfg.Runtime), stdout, stderr, interval)
}

func startServiceLogRetention(ctx context.Context, manager, configPath string, rotation logRotation, stdout, stderr *os.File) func() {
	return startServiceLogRetentionWithInterval(ctx, manager, configPath, rotation, stdout, stderr, serviceLogRetentionInterval)
}

func startServiceLogRetentionWithInterval(ctx context.Context, manager, configPath string, rotation logRotation, stdout, stderr *os.File, interval time.Duration) func() {
	if manager != string(service.ManagerLaunchd) && manager != string(service.ManagerSystemd) && manager != string(service.ManagerScheduledTask) {
		return func() {}
	}
	if rotation.MaxSizeBytes <= 0 {
		rotation.MaxSizeBytes = int64(defaultRuntimeLogMaxSizeBytes)
	}
	if rotation.MaxBackups <= 0 {
		rotation.MaxBackups = defaultRuntimeLogMaxBackups
	}
	if interval <= 0 {
		interval = serviceLogRetentionInterval
	}
	outPath, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
	logs := []serviceLog{
		{path: outPath, stream: stdout, cursor: &serviceLogDirCursor{}},
		{path: errPath, stream: stderr, cursor: &serviceLogDirCursor{}},
	}
	retain := func() {
		for _, log := range logs {
			if err := log.retain(rotation); err != nil {
				slog.WarnContext(ctx, "retain service log failed", "path", log.path, "error", err)
			}
		}
	}
	closeCursors := func() {
		for _, log := range logs {
			if err := log.cursor.close(); err != nil {
				slog.WarnContext(ctx, "close service log scan cursor failed", "path", log.path, "error", err)
			}
		}
	}
	retain()
	retentionCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer closeCursors()
		ticker := time.NewTicker(interval)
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

func (log serviceLog) retain(rotation logRotation) error {
	return log.retainWithCopy(rotation, io.Copy)
}

func (log serviceLog) retainWithCopy(rotation logRotation, copySnapshot func(io.Writer, io.Reader) (int64, error)) (retErr error) {
	if log.stream == nil {
		return nil
	}
	streamInfo, err := log.stream.Stat()
	if err != nil {
		return err
	}
	if !streamInfo.Mode().IsRegular() || !service.SingleLinkFile(log.stream, streamInfo) {
		return nil
	}
	dir := filepath.Dir(log.path)
	base := filepath.Base(log.path)
	dirLstat, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !dirLstat.IsDir() {
		return nil
	}
	dirRoot, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() {
		retErr = errors.Join(retErr, dirRoot.Close())
	}()
	rootStat, err := dirRoot.Stat(".")
	if err != nil {
		return err
	}
	if !rootStat.IsDir() || !os.SameFile(dirLstat, rootStat) {
		return nil
	}
	info, err := dirRoot.Lstat(base)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !service.SingleLinkInRoot(dirRoot, base, info) || !os.SameFile(info, streamInfo) {
		return nil
	}
	if err := ensureAppendMode(log.stream); err != nil {
		return fmt.Errorf("enable append mode on service log: %w", err)
	}
	if info.Size() > rotation.MaxSizeBytes {
		if err := log.rotateActiveInRoot(dirRoot, base, streamInfo, rotation, copySnapshot); err != nil {
			return err
		}
	}
	return pruneServiceLogBackupsInRoot(dirRoot, rootStat, log.cursor, base, streamInfo, rotation, copySnapshot)
}

func (log serviceLog) rotateActiveInRoot(dirRoot *os.Root, base string, streamInfo os.FileInfo, rotation logRotation, copySnapshot func(io.Writer, io.Reader) (int64, error)) (retErr error) {
	source, err := dirRoot.Open(base)
	if err != nil {
		return err
	}
	defer func() {
		retErr = errors.Join(retErr, source.Close())
	}()
	sourceInfo, err := source.Stat()
	if err != nil {
		return err
	}
	if !sourceInfo.Mode().IsRegular() || !service.SingleLinkFile(source, sourceInfo) || !os.SameFile(sourceInfo, streamInfo) {
		return nil
	}
	backup, snapshotName, err := createTempInRoot(dirRoot, base+".snapshot-")
	if err != nil {
		return err
	}
	defer func() {
		if err := dirRoot.Remove(snapshotName); !errors.Is(err, os.ErrNotExist) {
			retErr = errors.Join(retErr, err)
		}
	}()
	tail := io.NewSectionReader(source, max(0, sourceInfo.Size()-rotation.MaxSizeBytes), rotation.MaxSizeBytes)
	_, copyErr := copySnapshot(backup, tail)
	if err := errors.Join(copyErr, backup.Close()); err != nil {
		return fmt.Errorf("snapshot service log: %w", err)
	}
	currentInfo, err := dirRoot.Lstat(base)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !currentInfo.Mode().IsRegular() || !service.SingleLinkInRoot(dirRoot, base, currentInfo) || !os.SameFile(currentInfo, streamInfo) {
		return nil
	}
	if err := rotateLogBackupsInRoot(dirRoot, base, snapshotName, rotation.MaxBackups); err != nil {
		return err
	}
	return truncateActiveLogInRoot(dirRoot, base, log.stream, streamInfo)
}

func rotateLogBackupsInRoot(dirRoot *os.Root, base, snapshotName string, maxBackups int) error {
	for index := 1; index <= maxBackups; index++ {
		name := rotatedLogPath(base, index)
		info, err := dirRoot.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("service log backup %s is not a regular file", name)
		}
		if !service.SingleLinkInRoot(dirRoot, name, info) {
			return fmt.Errorf("service log backup %s has multiple links", name)
		}
	}
	if err := dirRoot.Remove(rotatedLogPath(base, maxBackups)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for index := maxBackups - 1; index >= 1; index-- {
		from := rotatedLogPath(base, index)
		to := rotatedLogPath(base, index+1)
		if err := dirRoot.Rename(from, to); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return dirRoot.Rename(snapshotName, rotatedLogPath(base, 1))
}

func pruneServiceLogBackupsInRoot(dirRoot *os.Root, rootStat os.FileInfo, cursor *serviceLogDirCursor, base string, streamInfo os.FileInfo, rotation logRotation, copySnapshot func(io.Writer, io.Reader) (int64, error)) error {
	removed := 0
	for index := rotation.MaxBackups + 1; index <= rotation.MaxBackups+maxServiceLogPrunePerPass && removed < maxServiceLogPrunePerPass; index++ {
		name := rotatedLogPath(base, index)
		info, err := dirRoot.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || !service.SingleLinkInRoot(dirRoot, name, info) {
			continue
		}
		if !sameActiveLogInRoot(dirRoot, base, streamInfo) {
			return nil
		}
		if err := dirRoot.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		removed++
	}
	if removed < maxServiceLogPrunePerPass {
		entries, err := cursor.nextBatch(dirRoot, rootStat, maxServiceLogScanEntries)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if removed >= maxServiceLogPrunePerPass {
				break
			}
			index, ok := parseRotatedLogIndex(base, entry.Name())
			if !ok || index <= rotation.MaxBackups {
				continue
			}
			info, err := dirRoot.Lstat(entry.Name())
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() || !service.SingleLinkInRoot(dirRoot, entry.Name(), info) {
				continue
			}
			if !sameActiveLogInRoot(dirRoot, base, streamInfo) {
				return nil
			}
			if err := dirRoot.Remove(entry.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			removed++
		}
	}
	startIndex := 1
	if cursor != nil && cursor.trimCursor >= 1 && cursor.trimCursor <= rotation.MaxBackups {
		startIndex = cursor.trimCursor
	}
	checked := 0
	for index := startIndex; index <= rotation.MaxBackups && checked < maxServiceLogPrunePerPass; index++ {
		checked++
		if cursor != nil {
			if index >= rotation.MaxBackups {
				cursor.trimCursor = 1
			} else {
				cursor.trimCursor = index + 1
			}
		}
		name := rotatedLogPath(base, index)
		info, err := dirRoot.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || !service.SingleLinkInRoot(dirRoot, name, info) || info.Size() <= rotation.MaxSizeBytes {
			continue
		}
		if !sameActiveLogInRoot(dirRoot, base, streamInfo) {
			return nil
		}
		if err := trimBackupInRoot(dirRoot, base, name, info, rotation.MaxSizeBytes, copySnapshot); err != nil {
			return err
		}
	}
	return nil
}

func trimBackupInRoot(dirRoot *os.Root, base, name string, expected os.FileInfo, maxSizeBytes int64, copySnapshot func(io.Writer, io.Reader) (int64, error)) (retErr error) {
	source, err := dirRoot.Open(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() {
		retErr = errors.Join(retErr, source.Close())
	}()
	sourceInfo, err := source.Stat()
	if err != nil {
		return err
	}
	if !sourceInfo.Mode().IsRegular() || !service.SingleLinkFile(source, sourceInfo) || !os.SameFile(sourceInfo, expected) || sourceInfo.Size() <= maxSizeBytes {
		return nil
	}
	backup, snapshotName, err := createTempInRoot(dirRoot, base+".snapshot-")
	if err != nil {
		return err
	}
	defer func() {
		if err := dirRoot.Remove(snapshotName); !errors.Is(err, os.ErrNotExist) {
			retErr = errors.Join(retErr, err)
		}
	}()
	tail := io.NewSectionReader(source, max(0, sourceInfo.Size()-maxSizeBytes), maxSizeBytes)
	_, copyErr := copySnapshot(backup, tail)
	if err := errors.Join(copyErr, backup.Close()); err != nil {
		return fmt.Errorf("trim service log backup: %w", err)
	}
	currentInfo, err := dirRoot.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !currentInfo.Mode().IsRegular() || !service.SingleLinkInRoot(dirRoot, name, currentInfo) || !os.SameFile(currentInfo, expected) {
		return nil
	}
	return dirRoot.Rename(snapshotName, name)
}

func sameActiveLogInRoot(dirRoot *os.Root, base string, streamInfo os.FileInfo) bool {
	info, err := dirRoot.Lstat(base)
	if err != nil {
		return false
	}
	return info.Mode().IsRegular() && service.SingleLinkInRoot(dirRoot, base, info) && os.SameFile(info, streamInfo)
}

func createTempInRoot(dirRoot *os.Root, prefix string) (*os.File, string, error) {
	var buf [8]byte
	for range 8 {
		if _, err := rand.Read(buf[:]); err != nil {
			return nil, "", fmt.Errorf("generate snapshot name: %w", err)
		}
		name := prefix + hex.EncodeToString(buf[:])
		file, err := dirRoot.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		return file, name, nil
	}
	return nil, "", errors.New("create snapshot file: exhausted unique names")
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
