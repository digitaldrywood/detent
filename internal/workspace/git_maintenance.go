package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	staleTmpPackAge       = time.Hour
	gitGCInterval         = 6 * time.Hour
	gitGCFailureCooldown  = 30 * time.Minute
	gitGCTimeout          = 5 * time.Minute
	maxTmpPackScanEntries = 8192
	maxTmpPackChunkSize   = 256
	maxTmpPackRemovals    = 64
)

type gitMaintenanceState struct {
	mu       sync.Mutex
	nextGC   time.Time
	inFlight bool
	runGC    func(context.Context, string) error
}

func (l *LocalGit) maintainSourceRepo(ctx context.Context, now time.Time) error {
	if l.sourceRoot == "" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if now.IsZero() {
		now = time.Now()
	}
	commonDir, err := gitCommonDir(ctx, l.sourceRoot)
	if err != nil {
		return fmt.Errorf("source git common dir: %w", err)
	}

	var failures []error
	if err := l.removeStaleTmpPacksLocked(ctx, commonDir, now); err != nil {
		failures = append(failures, err)
	}
	if ctx.Err() != nil {
		return errors.Join(failures...)
	}
	if runGC, ok := l.beginGitGC(now); ok {
		gcErr := runGC(ctx, l.sourceRoot)
		l.finishGitGC(now, gcErr)
		if gcErr != nil {
			failures = append(failures, gcErr)
		}
	}
	return errors.Join(failures...)
}

func (l *LocalGit) removeStaleTmpPacksLocked(ctx context.Context, commonDir string, now time.Time) error {
	release, err := sourceOperationLockFor(commonDir).acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire source git lock: %w", err)
	}
	defer release()
	return l.removeStaleTmpPacks(ctx, commonDir, now)
}

func (l *LocalGit) removeStaleTmpPacks(ctx context.Context, commonDir string, now time.Time) error {
	commonRoot, err := os.OpenRoot(commonDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open git common dir: %w", err)
	}
	defer l.closeRetentionRoot(commonRoot)

	objectsRoot, err := openNonSymlinkSubRoot(commonRoot, "objects")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open objects dir: %w", err)
	}
	defer l.closeRetentionRoot(objectsRoot)

	packRoot, err := openNonSymlinkSubRoot(objectsRoot, "pack")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open objects pack dir: %w", err)
	}
	defer l.closeRetentionRoot(packRoot)

	dir, err := packRoot.Open(".")
	if err != nil {
		return fmt.Errorf("open objects pack dir handle: %w", err)
	}
	defer func() {
		if closeErr := dir.Close(); closeErr != nil {
			l.logger.Warn("close objects pack dir", "error", closeErr)
		}
	}()

	var failures []error
	scanned := 0
	removed := 0
	for scanned < maxTmpPackScanEntries && removed < maxTmpPackRemovals {
		if err := ctx.Err(); err != nil {
			failures = append(failures, err)
			break
		}
		batchSize := min(maxTmpPackChunkSize, maxTmpPackScanEntries-scanned)
		entries, readErr := dir.ReadDir(batchSize)
		for _, entry := range entries {
			scanned++
			if err := ctx.Err(); err != nil {
				failures = append(failures, err)
				return errors.Join(failures...)
			}
			name := entry.Name()
			if !strings.HasPrefix(name, "tmp_pack_") {
				continue
			}
			info, err := packRoot.Lstat(name)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				failures = append(failures, fmt.Errorf("stat stale tmp pack: %w", err))
				continue
			}
			if !info.Mode().IsRegular() || now.Before(info.ModTime().Add(staleTmpPackAge)) {
				continue
			}
			if err := packRoot.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				failures = append(failures, fmt.Errorf("remove stale tmp pack: %w", err))
				continue
			}
			removed++
			if removed >= maxTmpPackRemovals {
				break
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			failures = append(failures, fmt.Errorf("read objects pack dir: %w", readErr))
			break
		}
	}
	return errors.Join(failures...)
}

func openNonSymlinkSubRoot(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", name)
	}
	return parent.OpenRoot(name)
}

func (l *LocalGit) beginGitGC(now time.Time) (func(context.Context, string) error, bool) {
	l.gitMaintenance.mu.Lock()
	defer l.gitMaintenance.mu.Unlock()
	if l.gitMaintenance.inFlight {
		return nil, false
	}
	if !l.gitMaintenance.nextGC.IsZero() && now.Before(l.gitMaintenance.nextGC) {
		return nil, false
	}
	l.gitMaintenance.inFlight = true
	if l.gitMaintenance.runGC != nil {
		return l.gitMaintenance.runGC, true
	}
	return runSourceGitGC, true
}

func (l *LocalGit) finishGitGC(now time.Time, err error) {
	l.gitMaintenance.mu.Lock()
	l.gitMaintenance.inFlight = false
	if err == nil {
		l.gitMaintenance.nextGC = now.Add(gitGCInterval)
	} else {
		l.gitMaintenance.nextGC = now.Add(gitGCFailureCooldown)
	}
	l.gitMaintenance.mu.Unlock()
}

func runSourceGitGC(ctx context.Context, sourceRoot string) error {
	gcCtx, cancel := context.WithTimeout(ctx, gitGCTimeout)
	defer cancel()
	if _, err := runGitAt(gcCtx, sourceRoot, "-c", "gc.autoDetach=false", "gc", "--auto"); err != nil {
		return fmt.Errorf("git gc --auto: %w", err)
	}
	return nil
}
