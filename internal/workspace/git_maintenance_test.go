package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMaintainSourceRepoStaleTmpPacks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		fileName   string
		age        time.Duration
		isDir      bool
		wantRemove bool
	}{
		{name: "stale tmp_pack removed", fileName: "tmp_pack_stale1", age: 2 * time.Hour, wantRemove: true},
		{name: "boundary tmp_pack removed", fileName: "tmp_pack_boundary", age: staleTmpPackAge, wantRemove: true},
		{name: "fresh tmp_pack preserved", fileName: "tmp_pack_fresh1", age: staleTmpPackAge - time.Second, wantRemove: false},
		{name: "regular pack preserved", fileName: "pack-1234567890.pack", age: 24 * time.Hour, wantRemove: false},
		{name: "tmp_pack directory preserved", fileName: "tmp_pack_dir", age: 24 * time.Hour, isDir: true, wantRemove: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			backend := retentionBackend(t)
			backend.gitMaintenance.runGC = func(context.Context, string) error { return nil }

			commonDir, err := gitCommonDir(t.Context(), backend.sourceRoot)
			if err != nil {
				t.Fatalf("gitCommonDir: %v", err)
			}
			packDir := filepath.Join(commonDir, "objects", "pack")
			if err := os.MkdirAll(packDir, 0o700); err != nil {
				t.Fatalf("mkdir pack dir: %v", err)
			}
			target := filepath.Join(packDir, tc.fileName)
			now := time.Now().Truncate(time.Second)
			at := now.Add(-tc.age)
			if tc.isDir {
				if err := os.Mkdir(target, 0o700); err != nil {
					t.Fatalf("mkdir target: %v", err)
				}
				if err := os.Chtimes(target, at, at); err != nil {
					t.Fatalf("chtimes dir: %v", err)
				}
			} else {
				retentionFixture(t, target, at)
			}

			if _, err := backend.SweepRetention(t.Context(), RetentionRequest{Now: now}); err != nil {
				t.Fatalf("SweepRetention() error = %v", err)
			}

			_, statErr := os.Lstat(target)
			if tc.wantRemove && !errors.Is(statErr, fs.ErrNotExist) {
				t.Fatalf("expected %s to be removed, stat err = %v", tc.fileName, statErr)
			}
			if !tc.wantRemove && statErr != nil {
				t.Fatalf("expected %s to be preserved, stat err = %v", tc.fileName, statErr)
			}
		})
	}
}

func TestMaintainSourceRepoRefusesSymlinkedPackDir(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		symlinkPath func(commonDir string) string
		setupTarget func(outsideDir string) string
	}{
		{
			name:        "symlinked objects/pack",
			symlinkPath: func(commonDir string) string { return filepath.Join(commonDir, "objects", "pack") },
			setupTarget: func(outsideDir string) string { return outsideDir },
		},
		{
			name:        "symlinked objects",
			symlinkPath: func(commonDir string) string { return filepath.Join(commonDir, "objects") },
			setupTarget: func(outsideDir string) string { return filepath.Join(outsideDir, "pack") },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			backend := retentionBackend(t)

			commonDir, err := gitCommonDir(t.Context(), backend.sourceRoot)
			if err != nil {
				t.Fatalf("gitCommonDir: %v", err)
			}
			outsideDir := t.TempDir()
			outsidePackDir := tc.setupTarget(outsideDir)
			now := time.Now().Truncate(time.Second)
			outsideFile := filepath.Join(outsidePackDir, "tmp_pack_outside")
			retentionFixture(t, outsideFile, now.Add(-2*time.Hour))

			linkPath := tc.symlinkPath(commonDir)
			if err := os.RemoveAll(linkPath); err != nil {
				t.Fatalf("remove %s: %v", linkPath, err)
			}
			if err := os.Symlink(outsideDir, linkPath); err != nil {
				t.Fatalf("symlink %s -> %s: %v", linkPath, outsideDir, err)
			}

			_, err = backend.SweepRetention(t.Context(), RetentionRequest{Now: now})
			if err == nil {
				t.Fatalf("expected SweepRetention() to refuse %s, got nil", tc.name)
			}
			if !backend.gitMaintenance.nextGC.IsZero() {
				t.Fatalf("expected git gc not to run when %s is symlinked, nextGC = %v", tc.name, backend.gitMaintenance.nextGC)
			}
			if _, statErr := os.Lstat(outsideFile); statErr != nil {
				t.Fatalf("outside file should be preserved, stat err = %v", statErr)
			}
		})
	}
}

func TestMaintainSourceRepoBoundsTmpPackRemovalsPerSweep(t *testing.T) {
	t.Parallel()
	backend := retentionBackend(t)
	backend.gitMaintenance.runGC = func(context.Context, string) error { return nil }

	commonDir, err := gitCommonDir(t.Context(), backend.sourceRoot)
	if err != nil {
		t.Fatalf("gitCommonDir: %v", err)
	}
	packDir := filepath.Join(commonDir, "objects", "pack")
	now := time.Now().Truncate(time.Second)
	extra := 6
	total := maxTmpPackRemovals + extra
	for i := range total {
		retentionFixture(t, filepath.Join(packDir, fmt.Sprintf("tmp_pack_%03d", i)), now.Add(-2*time.Hour))
	}

	countRemaining := func() int {
		t.Helper()
		entries, err := os.ReadDir(packDir)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		n := 0
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "tmp_pack_") {
				n++
			}
		}
		return n
	}

	if _, err := backend.SweepRetention(t.Context(), RetentionRequest{Now: now}); err != nil {
		t.Fatalf("first SweepRetention() error = %v", err)
	}
	if got := countRemaining(); got != extra {
		t.Fatalf("remaining tmp_pack files after first sweep = %d, want %d", got, extra)
	}

	if _, err := backend.SweepRetention(t.Context(), RetentionRequest{Now: now.Add(time.Minute)}); err != nil {
		t.Fatalf("second SweepRetention() error = %v", err)
	}
	if got := countRemaining(); got != 0 {
		t.Fatalf("remaining tmp_pack files after second sweep = %d, want 0", got)
	}
}

func TestMaintainSourceRepoGitGCRateLimit(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		sweeps    []time.Time
		failOn    int
		wantCalls int
	}{
		{
			name:      "single sweep runs gc",
			sweeps:    []time.Time{base},
			wantCalls: 1,
		},
		{
			name:      "rate limited within interval",
			sweeps:    []time.Time{base, base.Add(time.Minute), base.Add(gitGCInterval - time.Second)},
			wantCalls: 1,
		},
		{
			name:      "runs again at interval boundary",
			sweeps:    []time.Time{base, base.Add(gitGCInterval - time.Second), base.Add(gitGCInterval)},
			wantCalls: 2,
		},
		{
			name:      "failure cools down before retrying",
			sweeps:    []time.Time{base, base.Add(30 * time.Second), base.Add(gitGCFailureCooldown - time.Second), base.Add(gitGCFailureCooldown)},
			failOn:    1,
			wantCalls: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			backend := retentionBackend(t)
			calls := 0
			gcErr := errors.New("gc failed")
			backend.gitMaintenance.runGC = func(_ context.Context, sourceRoot string) error {
				calls++
				if sourceRoot != backend.sourceRoot {
					t.Errorf("runGC sourceRoot = %q, want %q", sourceRoot, backend.sourceRoot)
				}
				if tc.failOn > 0 && calls == tc.failOn {
					return gcErr
				}
				return nil
			}

			for i, at := range tc.sweeps {
				_, err := backend.SweepRetention(t.Context(), RetentionRequest{Now: at})
				if tc.failOn > 0 && i+1 == tc.failOn {
					if !errors.Is(err, gcErr) {
						t.Fatalf("sweep %d error = %v, want %v", i+1, err, gcErr)
					}
					continue
				}
				if err != nil {
					t.Fatalf("sweep %d error = %v", i+1, err)
				}
			}

			if calls != tc.wantCalls {
				t.Fatalf("runGC calls = %d, want %d", calls, tc.wantCalls)
			}
		})
	}
}

func TestMaintainSourceRepoRealGitGC(t *testing.T) {
	t.Parallel()
	backend := retentionBackend(t)
	now := time.Now().Truncate(time.Second)

	if _, err := backend.SweepRetention(t.Context(), RetentionRequest{Now: now}); err != nil {
		t.Fatalf("SweepRetention() with real git gc --auto error = %v", err)
	}
	wantNext := now.Add(gitGCInterval)
	if backend.gitMaintenance.nextGC != wantNext {
		t.Fatalf("nextGC = %v, want %v", backend.gitMaintenance.nextGC, wantNext)
	}
}

func TestMaintainSourceRepoErrorDoesNotBreakRetention(t *testing.T) {
	t.Parallel()
	backend := retentionBackend(t)
	now := time.Now().Truncate(time.Second)

	staleLog := filepath.Join(backend.root, ".detent", "hook-logs", "stale-hook.log")
	retentionFixture(t, staleLog, now.Add(-15*24*time.Hour))

	commonDir, err := gitCommonDir(t.Context(), backend.sourceRoot)
	if err != nil {
		t.Fatalf("gitCommonDir: %v", err)
	}
	stalePack := filepath.Join(commonDir, "objects", "pack", "tmp_pack_errcase")
	retentionFixture(t, stalePack, now.Add(-2*time.Hour))

	gcErr := errors.New("simulated gc failure")
	backend.gitMaintenance.runGC = func(context.Context, string) error { return gcErr }

	totals, err := backend.SweepRetention(t.Context(), RetentionRequest{Now: now})
	if !errors.Is(err, gcErr) {
		t.Fatalf("SweepRetention() error = %v, want %v", err, gcErr)
	}
	if totals.HookLogs.Count != 1 {
		t.Fatalf("HookLogs.Count = %d, want 1", totals.HookLogs.Count)
	}
	if _, statErr := os.Lstat(staleLog); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("stale hook log still exists: %v", statErr)
	}
	if _, statErr := os.Lstat(stalePack); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("stale tmp_pack still exists: %v", statErr)
	}
}

func TestMaintainSourceRepoGCDoesNotHoldCommonDirLock(t *testing.T) {
	t.Parallel()
	backend := retentionBackend(t)

	entered := make(chan struct{})
	proceed := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-proceed:
		default:
			close(proceed)
		}
	})
	var calls atomic.Int32
	backend.gitMaintenance.runGC = func(context.Context, string) error {
		if calls.Add(1) == 1 {
			close(entered)
			<-proceed
		}
		return nil
	}

	now := time.Now().Truncate(time.Second)
	done := make(chan error, 1)
	go func() {
		done <- backend.maintainSourceRepo(t.Context(), now)
	}()

	<-entered

	release, err := AcquireGitCommonDirLock(t.Context(), backend.sourceRoot)
	if err != nil {
		t.Fatalf("AcquireGitCommonDirLock during git gc error = %v", err)
	}
	release()

	if err := backend.maintainSourceRepo(t.Context(), now.Add(time.Minute)); err != nil {
		t.Fatalf("concurrent maintainSourceRepo() error = %v", err)
	}

	close(proceed)
	if err := <-done; err != nil {
		t.Fatalf("maintainSourceRepo() error = %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("runGC calls = %d, want 1", got)
	}
}
