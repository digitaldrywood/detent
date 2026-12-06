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
	path          string
	stream        *os.File
	pruneRoot     *os.Root
	pruneDir      *os.File
	onBackupProbe func(name string)
}

type excessBackupCandidate struct {
	name string
	info os.FileInfo
}

func (log *serviceLog) close() error {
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
	oversized, pruneErr := log.scanAndPruneLogBackups(dirInfo, rotation)
	needRotate := info.Size() > rotation.MaxSizeBytes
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
		owned, err := log.rotateActiveInRoot(dir, dirInfo, dirRoot, base, streamInfo, rotation, copySnapshot)
		if err != nil {
			return errors.Join(pruneErr, err)
		}
		if !owned {
			return pruneErr
		}
		shifted := oversized[:0]
		for _, index := range oversized {
			if index < rotation.MaxBackups {
				shifted = append(shifted, index+1)
			}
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
) (owned bool, retErr error) {
	backups, err := snapshotRegularLogBackupsInRoot(dirRoot, base, rotation.MaxBackups)
	if err != nil {
		return true, err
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
	backupPublished := false
	defer func() {
		if backupPublished {
			return
		}
		if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, backupName, backupInfo) {
			return
		}
		if err := dirRoot.Remove(backupName); err != nil && !errors.Is(err, os.ErrNotExist) {
			retErr = errors.Join(retErr, err)
		}
	}()
	tail := io.NewSectionReader(source, max(0, sourceInfo.Size()-rotation.MaxSizeBytes), rotation.MaxSizeBytes)
	_, copyErr := copySnapshot(backup, tail)
	if err := errors.Join(copyErr, backup.Close()); err != nil {
		return true, fmt.Errorf("snapshot service log: %w", err)
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, backupName, backupInfo) {
		return false, log.close()
	}
	rotated, err := rotateLogBackupsInRoot(dir, dirInfo, dirRoot, base, backups)
	if err != nil {
		return true, err
	}
	if !rotated {
		return false, log.close()
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, backupName, backupInfo) {
		return false, log.close()
	}
	if _, err := dirRoot.Lstat(rotatedLogPath(base, 1)); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return true, err
		}
		return false, log.close()
	}
	if err := dirRoot.Rename(backupName, rotatedLogPath(base, 1)); err != nil {
		return true, err
	}
	backupPublished = true
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) || !service.SingleLinkFile(log.stream, streamInfo) {
		return false, log.close()
	}
	if err := log.stream.Truncate(0); err != nil {
		return true, err
	}
	if _, err := log.stream.Seek(0, io.SeekStart); err != nil {
		return true, err
	}
	return true, nil
}

func (log *serviceLog) trimOversizedLogBackupsInRoot(
	dir string,
	dirInfo os.FileInfo,
	dirRoot *os.Root,
	base string,
	streamInfo os.FileInfo,
	oversizedIndices []int,
	maxSizeBytes int64,
	copySnapshot func(io.Writer, io.Reader) (int64, error),
) error {
	var trimErr error
	trimmed := 0
	for _, index := range oversizedIndices {
		if trimmed >= serviceLogExcessBackupPassLimit {
			break
		}
		if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, streamInfo) {
			return errors.Join(trimErr, log.close())
		}
		name := rotatedLogPath(base, index)
		if log.onBackupProbe != nil {
			log.onBackupProbe(name)
		}
		didTrim, err := trimOversizedLogBackupInRoot(dir, dirInfo, dirRoot, base, streamInfo, name, maxSizeBytes, copySnapshot)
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
	if !service.SingleLinkFileInfo(info) || info.Size() <= maxSizeBytes {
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
		!os.SameFile(sourceInfo, info) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, name, info) ||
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
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, name, info) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, snapshotName, snapshotInfo) {
		return false, nil
	}
	if err := dirRoot.Rename(snapshotName, name); err != nil {
		return false, err
	}
	published = true
	return true, nil
}

func (log *serviceLog) scanAndPruneLogBackups(dirInfo os.FileInfo, rotation logRotation) ([]int, error) {
	return log.scanAndPruneLogBackupsWithHook(dirInfo, rotation, nil)
}

func (log *serviceLog) scanAndPruneLogBackupsWithHook(dirInfo os.FileInfo, rotation logRotation, afterDirCheck func(name string)) (oversized []int, pruneErr error) {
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
			pruneErr = errors.Join(pruneErr, log.close())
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
		if !service.SingleLinkFileInfo(info) {
			continue
		}
		if index > rotation.MaxBackups {
			excess = append(excess, excessBackupCandidate{name: name, info: info})
			continue
		}
		if rotation.MaxSizeBytes > 0 && info.Size() > rotation.MaxSizeBytes {
			oversized = append(oversized, index)
		}
	}
	for _, candidate := range excess {
		if !sameOwnedLogDir(dir, dirInfo) {
			return oversized, errors.Join(pruneErr, log.close())
		}
		if afterDirCheck != nil {
			afterDirCheck(candidate.name)
		}
		info, err := pruneRoot.Lstat(candidate.name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			pruneErr = errors.Join(pruneErr, err)
			continue
		}
		if !service.SingleLinkFileInfo(info) || !os.SameFile(info, candidate.info) {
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

func sameOwnedRegularFileInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, name string, expected os.FileInfo) bool {
	if !sameOwnedLogDir(dir, dirInfo) {
		return false
	}
	info, err := dirRoot.Lstat(name)
	return err == nil && service.SingleLinkFileInfo(info) && os.SameFile(info, expected)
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

func snapshotRegularLogBackupsInRoot(dirRoot *os.Root, base string, maxBackups int) ([]os.FileInfo, error) {
	backups := make([]os.FileInfo, maxBackups+1)
	for index := 1; index <= maxBackups; index++ {
		name := rotatedLogPath(base, index)
		info, err := dirRoot.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("log backup %s is not a regular file", name)
		}
		if !service.SingleLinkFileInfo(info) {
			return nil, fmt.Errorf("log backup %s has multiple links", name)
		}
		backups[index] = info
	}
	return backups, nil
}

func sameBackupSlotsInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base string, backups []os.FileInfo) bool {
	if !sameOwnedLogDir(dir, dirInfo) {
		return false
	}
	for index := 1; index < len(backups); index++ {
		name := rotatedLogPath(base, index)
		expected := backups[index]
		info, err := dirRoot.Lstat(name)
		if expected == nil {
			if !errors.Is(err, os.ErrNotExist) {
				return false
			}
			continue
		}
		if err != nil || !service.SingleLinkFileInfo(info) || !os.SameFile(info, expected) {
			return false
		}
	}
	return true
}

func rotateLogBackupsInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base string, backups []os.FileInfo) (bool, error) {
	if !sameBackupSlotsInRoot(dir, dirInfo, dirRoot, base, backups) {
		return false, nil
	}
	maxBackups := len(backups) - 1
	if maxBackups < 1 {
		return true, nil
	}
	if backups[maxBackups] != nil {
		if err := dirRoot.Remove(rotatedLogPath(base, maxBackups)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return true, err
		}
	}
	for index := maxBackups - 1; index >= 1; index-- {
		if backups[index] == nil {
			continue
		}
		from := rotatedLogPath(base, index)
		to := rotatedLogPath(base, index+1)
		if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, from, backups[index]) {
			return false, nil
		}
		if _, err := dirRoot.Lstat(to); !errors.Is(err, os.ErrNotExist) {
			if err != nil {
				return true, err
			}
			return false, nil
		}
		if err := dirRoot.Rename(from, to); err != nil && !errors.Is(err, os.ErrNotExist) {
			return true, err
		}
	}
	return true, nil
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
	if before != nil && !service.SingleLinkFileInfo(before) {
		return nil, fmt.Errorf("service log %s has multiple links", filepath.Base(path))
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
	if !service.SingleLinkFile(file, opened) || !service.SingleLinkFileInfo(after) {
		return nil, errors.Join(fmt.Errorf("service log %s has multiple links", filepath.Base(path)), file.Close())
	}
	return file, nil
}
