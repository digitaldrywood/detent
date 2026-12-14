package workspace

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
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
			name:      "retries after failure without advancing window",
			sweeps:    []time.Time{base, base.Add(time.Minute), base.Add(2 * time.Minute)},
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
	if backend.gitMaintenance.lastGC != now {
		t.Fatalf("lastGC = %v, want %v", backend.gitMaintenance.lastGC, now)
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

func TestMaintainSourceRepoSerializesOnCommonDirLock(t *testing.T) {
	t.Parallel()
	backend := retentionBackend(t)
	commonDir, err := gitCommonDir(t.Context(), backend.sourceRoot)
	if err != nil {
		t.Fatalf("gitCommonDir: %v", err)
	}

	entered := make(chan struct{})
	proceed := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-proceed:
		default:
			close(proceed)
		}
	})
	backend.gitMaintenance.runGC = func(context.Context, string) error {
		close(entered)
		<-proceed
		return nil
	}

	done := make(chan error, 1)
	go func() {
		done <- backend.maintainSourceRepo(t.Context(), time.Now())
	}()

	<-entered

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if release, err := sourceOperationLockFor(commonDir).acquire(canceledCtx); err == nil {
		release()
		t.Fatal("expected source common-dir lock to be held during git maintenance")
	} else if !errors.Is(err, context.Canceled) {
		t.Fatalf("acquire with canceled ctx error = %v, want context.Canceled", err)
	}

	close(proceed)
	if err := <-done; err != nil {
		t.Fatalf("maintainSourceRepo() error = %v", err)
	}

	release, err := sourceOperationLockFor(commonDir).acquire(t.Context())
	if err != nil {
		t.Fatalf("acquire after maintenance error = %v", err)
	}
	release()
}
