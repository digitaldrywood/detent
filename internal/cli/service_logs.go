package cli

import (
	"context"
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
	pruneDir          *os.File
	lastPassInspected int
}

func (log *serviceLog) close() error {
	if log.pruneDir == nil {
		return nil
	}
	err := log.pruneDir.Close()
	log.pruneDir = nil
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
	if !info.Mode().IsRegular() || !os.SameFile(info, streamInfo) {
		return log.close()
	}
	pruneErr := log.pruneExcessLogBackups(dirInfo, rotation.MaxBackups)
	if info.Size() <= rotation.MaxSizeBytes {
		return pruneErr
	}
	if !sameOwnedServiceLog(dir, dirInfo, log.path, streamInfo) {
		return errors.Join(pruneErr, log.close())
	}
	if err := verifyRegularLogBackups(log.path, rotation.MaxBackups); err != nil {
		return errors.Join(pruneErr, err)
	}
	source, err := os.Open(log.path)
	if err != nil {
		return errors.Join(pruneErr, err)
	}
	defer func() {
		retErr = errors.Join(retErr, source.Close())
	}()
	sourceInfo, err := source.Stat()
	if err != nil {
		return errors.Join(pruneErr, err)
	}
	if !os.SameFile(sourceInfo, streamInfo) || !sameOwnedServiceLog(dir, dirInfo, log.path, streamInfo) {
		return errors.Join(pruneErr, log.close())
	}
	backup, err := os.CreateTemp(dir, filepath.Base(log.path)+".snapshot-*")
	if err != nil {
		return errors.Join(pruneErr, err)
	}
	defer func() {
		if err := os.Remove(backup.Name()); !errors.Is(err, os.ErrNotExist) {
			retErr = errors.Join(retErr, err)
		}
	}()
	tail := io.NewSectionReader(source, max(0, sourceInfo.Size()-rotation.MaxSizeBytes), rotation.MaxSizeBytes)
	_, copyErr := copySnapshot(backup, tail)
	if err := errors.Join(copyErr, backup.Close()); err != nil {
		return errors.Join(pruneErr, fmt.Errorf("snapshot service log: %w", err))
	}
	if !sameOwnedServiceLog(dir, dirInfo, log.path, streamInfo) {
		return errors.Join(pruneErr, log.close())
	}
	if err := rotateLogBackups(log.path, rotation.MaxBackups); err != nil {
		return errors.Join(pruneErr, err)
	}
	if err := os.Rename(backup.Name(), rotatedLogPath(log.path, 1)); err != nil {
		return errors.Join(pruneErr, err)
	}
	if !sameOwnedServiceLog(dir, dirInfo, log.path, streamInfo) {
		return errors.Join(pruneErr, log.close())
	}
	if err := log.stream.Truncate(0); err != nil {
		return errors.Join(pruneErr, err)
	}
	if _, err := log.stream.Seek(0, io.SeekStart); err != nil {
		return errors.Join(pruneErr, err)
	}
	return pruneErr
}

func (log *serviceLog) pruneExcessLogBackups(dirInfo os.FileInfo, maxBackups int) error {
	dir := filepath.Dir(log.path)
	log.lastPassInspected = 0
	var pruneErr error
	if log.pruneDir != nil {
		openInfo, err := log.pruneDir.Stat()
		if err != nil || !openInfo.IsDir() || !os.SameFile(dirInfo, openInfo) {
			pruneErr = errors.Join(pruneErr, log.close())
		}
	}
	if log.pruneDir == nil {
		f, ok, err := openOwnedLogDir(dir, dirInfo)
		if err != nil || !ok {
			return errors.Join(pruneErr, err)
		}
		log.pruneDir = f
	}
	entries, readErr := log.pruneDir.ReadDir(serviceLogExcessBackupPassLimit)
	log.lastPassInspected = len(entries)
	if errors.Is(readErr, io.EOF) || len(entries) < serviceLogExcessBackupPassLimit {
		pruneErr = errors.Join(pruneErr, log.close())
		if errors.Is(readErr, io.EOF) {
			readErr = nil
		}
	}
	if readErr != nil {
		return errors.Join(pruneErr, readErr, log.close())
	}
	base := filepath.Base(log.path)
	for _, entry := range entries {
		index, ok := parseRotatedLogIndex(base, entry.Name())
		if !ok || index <= maxBackups {
			continue
		}
		if !entry.Type().IsRegular() {
			continue
		}
		if !sameOwnedLogDir(dir, dirInfo) {
			return errors.Join(pruneErr, log.close())
		}
		backupPath := rotatedLogPath(log.path, index)
		info, err := os.Lstat(backupPath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			pruneErr = errors.Join(pruneErr, err)
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err := os.Remove(backupPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			pruneErr = errors.Join(pruneErr, err)
		}
	}
	return pruneErr
}

func openOwnedLogDir(dir string, expected os.FileInfo) (*os.File, bool, error) {
	f, err := os.Open(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	opened, statErr := f.Stat()
	after, lstatErr := os.Lstat(dir)
	if statErr != nil || lstatErr != nil {
		closeErr := f.Close()
		if statErr == nil && errors.Is(lstatErr, os.ErrNotExist) {
			return nil, false, closeErr
		}
		return nil, false, errors.Join(statErr, lstatErr, closeErr)
	}
	if !opened.IsDir() || !after.IsDir() || !os.SameFile(expected, opened) || !os.SameFile(opened, after) {
		return nil, false, f.Close()
	}
	return f, true, nil
}

func sameOwnedLogDir(dir string, expected os.FileInfo) bool {
	info, err := os.Lstat(dir)
	return err == nil && info.IsDir() && os.SameFile(expected, info)
}

func sameOwnedServiceLog(dir string, dirInfo os.FileInfo, path string, streamInfo os.FileInfo) bool {
	if !sameOwnedLogDir(dir, dirInfo) {
		return false
	}
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && os.SameFile(info, streamInfo)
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
	if _, err := ensureRegularServiceLogDir(filepath.Dir(outPath)); err != nil {
		return nil, nil, err
	}
	stdout, err := openRegularServiceLog(outPath)
	if err != nil {
		return nil, nil, fmt.Errorf("open service stdout: %w", err)
	}
	stderr, err := openRegularServiceLog(errPath)
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("open service stderr: %w", err), stdout.Close())
	}
	return stdout, stderr, nil
}

func ensureRegularServiceLogDir(dir string) (os.FileInfo, error) {
	info, err := os.Lstat(dir)
	if err == nil {
		if !info.IsDir() {
			return nil, fmt.Errorf("create service log directory: %s is not a regular directory", filepath.Base(dir))
		}
		return info, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect service log directory: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return nil, fmt.Errorf("create service log directory: %w", err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create service log directory: %w", err)
	}
	info, err = os.Lstat(dir)
	if err != nil {
		return nil, fmt.Errorf("verify service log directory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("create service log directory: %s is not a regular directory", filepath.Base(dir))
	}
	return info, nil
}

func openRegularServiceLog(path string) (*os.File, error) {
	dir := filepath.Dir(path)
	dirBefore, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !dirBefore.IsDir() {
		return nil, fmt.Errorf("service log directory %s is not a regular directory", filepath.Base(dir))
	}
	before, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if before != nil && !before.Mode().IsRegular() {
		return nil, fmt.Errorf("service log %s is not a regular file", filepath.Base(path))
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	after, err := os.Lstat(path)
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	dirAfter, err := os.Lstat(dir)
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	if !dirAfter.IsDir() || !os.SameFile(dirBefore, dirAfter) {
		return nil, errors.Join(fmt.Errorf("service log directory %s changed during open", filepath.Base(dir)), file.Close())
	}
	if !opened.Mode().IsRegular() || !after.Mode().IsRegular() || !os.SameFile(opened, after) || (before != nil && !os.SameFile(before, opened)) {
		return nil, errors.Join(fmt.Errorf("service log %s changed during open", filepath.Base(path)), file.Close())
	}
	return file, nil
}
