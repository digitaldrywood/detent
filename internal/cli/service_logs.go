package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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
	path   string
	stream *os.File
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
		for _, log := range logs {
			if err := log.retain(rotation); err != nil {
				slog.WarnContext(ctx, "retain service log failed", "path", log.path, "error", err)
			}
		}
	}
	retain()
	retentionCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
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
	if !streamInfo.Mode().IsRegular() {
		return nil
	}
	info, err := os.Lstat(log.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !os.SameFile(info, streamInfo) {
		return nil
	}
	pruneErr := pruneExcessLogBackups(log.path, rotation.MaxBackups)
	if info.Size() <= rotation.MaxSizeBytes {
		return pruneErr
	}
	if err := verifyRegularLogBackups(log.path, rotation.MaxBackups); err != nil {
		return errors.Join(pruneErr, err)
	}
	source, err := os.Open(log.path)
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
	if !os.SameFile(sourceInfo, streamInfo) {
		return nil
	}
	backup, err := os.CreateTemp(filepath.Dir(log.path), filepath.Base(log.path)+".snapshot-*")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.Remove(backup.Name()); !errors.Is(err, os.ErrNotExist) {
			retErr = errors.Join(retErr, err)
		}
	}()
	tail := io.NewSectionReader(source, max(0, sourceInfo.Size()-rotation.MaxSizeBytes), rotation.MaxSizeBytes)
	_, copyErr := copySnapshot(backup, tail)
	if err := errors.Join(copyErr, backup.Close()); err != nil {
		return fmt.Errorf("snapshot service log: %w", err)
	}
	if err := rotateLogBackups(log.path, rotation.MaxBackups); err != nil {
		return errors.Join(pruneErr, err)
	}
	if err := os.Rename(backup.Name(), rotatedLogPath(log.path, 1)); err != nil {
		return errors.Join(pruneErr, err)
	}
	if err := log.stream.Truncate(0); err != nil {
		return errors.Join(pruneErr, err)
	}
	if _, err := log.stream.Seek(0, io.SeekStart); err != nil {
		return errors.Join(pruneErr, err)
	}
	return pruneErr
}

func pruneExcessLogBackups(path string, maxBackups int) error {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	base := filepath.Base(path)
	var excess []int
	for _, entry := range entries {
		index, ok := parseRotatedLogIndex(base, entry.Name())
		if !ok || index <= maxBackups {
			continue
		}
		if !entry.Type().IsRegular() {
			continue
		}
		excess = append(excess, index)
	}
	slices.SortFunc(excess, func(a, b int) int {
		return cmp.Compare(b, a)
	})
	var pruneErr error
	attempted := 0
	for _, index := range excess {
		if attempted >= serviceLogExcessBackupPassLimit {
			break
		}
		attempted++
		backupPath := rotatedLogPath(path, index)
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
	if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
		return nil, nil, fmt.Errorf("create service log directory: %w", err)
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

func openRegularServiceLog(path string) (*os.File, error) {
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
	if !opened.Mode().IsRegular() || !after.Mode().IsRegular() || !os.SameFile(opened, after) || (before != nil && !os.SameFile(before, opened)) {
		return nil, errors.Join(fmt.Errorf("service log %s changed during open", filepath.Base(path)), file.Close())
	}
	return file, nil
}
