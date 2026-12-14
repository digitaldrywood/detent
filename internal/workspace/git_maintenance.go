package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	staleTmpPackAge = time.Hour
	gitGCInterval   = 6 * time.Hour
	gitGCTimeout    = 5 * time.Minute
)

type gitMaintenanceState struct {
	mu     sync.Mutex
	lastGC time.Time
	runGC  func(context.Context, string) error
}

func (l *LocalGit) maintainSourceRepo(ctx context.Context, now time.Time) error {
	if l.sourceRoot == "" {
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	commonDir, err := gitCommonDir(ctx, l.sourceRoot)
	if err != nil {
		return fmt.Errorf("source git common dir: %w", err)
	}
	release, err := sourceOperationLockFor(commonDir).acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire source git lock: %w", err)
	}
	defer release()

	var failures []error
	if err := l.removeStaleTmpPacks(commonDir, now); err != nil {
		failures = append(failures, err)
	}
	if runGC, ok := l.nextGitGCRunner(now); ok {
		if err := runGC(ctx, l.sourceRoot); err != nil {
			failures = append(failures, err)
		} else {
			l.recordGitGCRun(now)
		}
	}
	return errors.Join(failures...)
}

func (l *LocalGit) removeStaleTmpPacks(commonDir string, now time.Time) error {
	packDir := filepath.Join(commonDir, "objects", "pack")
	packRoot, err := os.OpenRoot(packDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open objects pack dir: %w", err)
	}
	defer l.closeRetentionRoot(packRoot)

	entries, err := fs.ReadDir(packRoot.FS(), ".")
	if err != nil {
		return fmt.Errorf("read objects pack dir: %w", err)
	}
	var failures []error
	for _, entry := range entries {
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
		}
	}
	return errors.Join(failures...)
}

func (l *LocalGit) nextGitGCRunner(now time.Time) (func(context.Context, string) error, bool) {
	l.gitMaintenance.mu.Lock()
	defer l.gitMaintenance.mu.Unlock()
	if !l.gitMaintenance.lastGC.IsZero() && now.Before(l.gitMaintenance.lastGC.Add(gitGCInterval)) {
		return nil, false
	}
	if l.gitMaintenance.runGC != nil {
		return l.gitMaintenance.runGC, true
	}
	return runSourceGitGC, true
}

func (l *LocalGit) recordGitGCRun(now time.Time) {
	l.gitMaintenance.mu.Lock()
	l.gitMaintenance.lastGC = now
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
