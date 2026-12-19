package workspace

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace/internal/scratchvol"
)

func TestPruneOrphanedExecutionScratch(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)
	stale := now.Add(-3 * time.Hour)
	fresh := now.Add(-15 * time.Minute)
	scope := strings.Repeat("a", 32)
	attempt := strings.Repeat("b", 32)
	execName := "attempt-" + scope + "-" + attempt + "-execution"
	retiredName := "attempt-" + scope + "-" + attempt + "-execution-retired"

	tests := []struct {
		name           string
		entryName      string
		inParent       bool
		modTime        time.Time
		inUse          bool
		activeAttempt  bool
		mounted        bool
		mountErr       error
		livePIDs       []int
		wantRemoved    bool
		wantErr        bool
		createImageDMG bool
	}{
		{
			name:           "prunes stale unmounted execution scratch with unmounted dmg",
			entryName:      execName,
			modTime:        stale,
			createImageDMG: true,
			wantRemoved:    true,
		},
		{
			name:        "preserves mounted execution scratch",
			entryName:   execName,
			modTime:     stale,
			mounted:     true,
			wantRemoved: false,
		},
		{
			name:        "preserves execution scratch when mount probe fails",
			entryName:   execName,
			modTime:     stale,
			mountErr:    errors.New("mount probe failed"),
			wantRemoved: false,
			wantErr:     true,
		},
		{
			name:          "preserves active attempt execution scratch",
			entryName:     execName,
			modTime:       stale,
			activeAttempt: true,
			wantRemoved:   false,
		},
		{
			name:        "preserves execution scratch held in executionUses",
			entryName:   execName,
			modTime:     stale,
			inUse:       true,
			wantRemoved: false,
		},
		{
			name:        "preserves execution scratch with live process",
			entryName:   execName,
			modTime:     stale,
			livePIDs:    []int{4242},
			wantRemoved: false,
		},
		{
			name:        "preserves fresh execution scratch",
			entryName:   execName,
			modTime:     fresh,
			wantRemoved: false,
		},
		{
			name:        "prunes retired unmounted execution scratch even when recent",
			entryName:   retiredName,
			modTime:     fresh,
			wantRemoved: true,
		},
		{
			name:        "prunes stale unmounted 16-hex orphan group",
			entryName:   "0123456789abcdef",
			modTime:     stale,
			wantRemoved: true,
		},
		{
			name:        "ignores unrelated directory",
			entryName:   "keep-me",
			modTime:     stale,
			wantRemoved: false,
		},
		{
			name:        "prunes stale unmounted dmg in scratch parent",
			entryName:   scratchvol.ImageName,
			inParent:    true,
			modTime:     stale,
			wantRemoved: true,
		},
		{
			name:        "preserves mounted dmg in scratch parent",
			entryName:   scratchvol.ImageName,
			inParent:    true,
			modTime:     stale,
			mounted:     true,
			wantRemoved: false,
		},
		{
			name:        "preserves allocation lock in scratch parent",
			entryName:   ".detent-volume-allocation",
			inParent:    true,
			modTime:     stale,
			wantRemoved: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parent := t.TempDir()
			execRoot := filepath.Join(parent, "execution")
			if err := os.MkdirAll(execRoot, 0o700); err != nil {
				t.Fatal(err)
			}

			targetBase := execRoot
			if tc.inParent {
				targetBase = parent
			}
			target := filepath.Join(targetBase, tc.entryName)
			if tc.inParent && (tc.entryName == scratchvol.ImageName || tc.entryName == ".detent-volume-allocation") {
				if err := os.WriteFile(target, []byte("payload"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(target, tc.modTime, tc.modTime); err != nil {
					t.Fatal(err)
				}
			} else {
				workerDir := filepath.Join(target, "worker-1")
				if err := os.MkdirAll(workerDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(workerDir, "artifact.tmp"), []byte("data"), 0o600); err != nil {
					t.Fatal(err)
				}
				if tc.createImageDMG {
					if err := os.WriteFile(filepath.Join(workerDir, scratchvol.ImageName), []byte("dmg"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				setTreeTimes(t, target, tc.modTime)
			}

			if tc.inUse {
				release, err := executionUses.Use(t.Context(), target)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(release)
			}

			activeAttempts := map[string]struct{}{}
			if tc.activeAttempt {
				activeAttempts[strings.TrimSuffix(execName, "-execution")] = struct{}{}
			}
			opts := executionScratchPruneOptions{
				now:            now,
				maxAge:         2 * time.Hour,
				activeAttempts: activeAttempts,
				hasMounted: func(string) (bool, error) {
					return tc.mounted, tc.mountErr
				},
				scanProcessPath: func(context.Context, string) ([]int, error) {
					return tc.livePIDs, nil
				},
			}

			var total RemovalTotal
			err := errors.Join(
				pruneExecutionScratchRoot(t.Context(), execRoot, opts, &total),
				pruneExecutionScratchParent(t.Context(), parent, "execution", opts, &total),
			)
			if (err != nil) != tc.wantErr {
				t.Fatalf("prune err = %v, wantErr %t", err, tc.wantErr)
			}

			_, statErr := os.Lstat(target)
			removed := errors.Is(statErr, os.ErrNotExist)
			if removed != tc.wantRemoved {
				t.Fatalf("removed = %t, want %t (statErr=%v)", removed, tc.wantRemoved, statErr)
			}
			if tc.wantRemoved && total.Count == 0 {
				t.Fatalf("total.Count = 0, want > 0")
			}
		})
	}
}

func TestRetiredScratchReclaimerExecutionScratchAndMounts(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)
	stale := now.Add(-3 * time.Hour)
	execName := "attempt-" + strings.Repeat("c", 32) + "-" + strings.Repeat("d", 32) + "-execution"

	tests := []struct {
		name        string
		mounted     bool
		wantRemoved bool
	}{
		{
			name:        "reclaims stale unmounted attempt execution scratch",
			mounted:     false,
			wantRemoved: true,
		},
		{
			name:        "preserves mounted attempt execution scratch",
			mounted:     true,
			wantRemoved: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			target := filepath.Join(root, execName)
			worker := filepath.Join(target, "worker-1")
			if err := os.MkdirAll(worker, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(worker, "tmp"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			setTreeTimes(t, target, stale)

			reclaimer := &RetiredScratchReclaimer{
				Now:          func() time.Time { return now },
				OrphanMaxAge: 2 * time.Hour,
				HasMounted:   func(string) (bool, error) { return tc.mounted, nil },
			}
			t.Cleanup(func() { _ = reclaimer.Close() })

			for range 8 {
				if err := reclaimer.Reclaim(t.Context(), root); err != nil {
					t.Fatal(err)
				}
			}

			_, origErr := os.Lstat(target)
			_, retiredErr := os.Lstat(strings.TrimSuffix(target, "-execution") + retiredExecutionScratchSuffix)
			removed := errors.Is(origErr, os.ErrNotExist) && errors.Is(retiredErr, os.ErrNotExist)
			if removed != tc.wantRemoved {
				t.Fatalf("removed = %t, want %t (origErr=%v retiredErr=%v)", removed, tc.wantRemoved, origErr, retiredErr)
			}
		})
	}
}

func TestSweepRetentionPrunesOrphanedExecutionScratch(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)

	execRoot, err := PrepareExecutionScratchRoot()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)
	stale := now.Add(-3 * time.Hour)

	orphanOwner := AttemptWorkspace{Organization: "org-1", Project: "proj-1", Attempt: "attempt_" + strings.Repeat("1", 32)}
	activeOwner := AttemptWorkspace{Organization: "org-1", Project: "proj-1", Attempt: "attempt_" + strings.Repeat("2", 32)}

	orphanDir, err := orphanOwner.PrepareScratch(execRoot)
	if err != nil {
		t.Fatal(err)
	}
	activeDir, err := activeOwner.PrepareScratch(execRoot)
	if err != nil {
		t.Fatal(err)
	}
	orphanParent := filepath.Dir(orphanDir)
	activeParent := filepath.Dir(activeDir)
	setTreeTimes(t, orphanParent, stale)
	setTreeTimes(t, activeParent, stale)

	backend := &LocalGit{
		root:               t.TempDir(),
		logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
		scanWorkspacePaths: func(context.Context, string) ([]int, error) { return nil, nil },
	}

	totals, err := backend.SweepRetention(t.Context(), RetentionRequest{
		Now: now,
		Active: []Issue{
			{ID: "active-1", AttemptWorkspace: activeOwner},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(orphanParent); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan execution scratch still exists: %v", err)
	}
	if _, err := os.Lstat(activeParent); err != nil {
		t.Fatalf("active execution scratch was removed: %v", err)
	}
	if totals.Attempts.Count == 0 {
		t.Fatalf("totals.Attempts.Count = 0, want > 0")
	}
}

func TestPruneExecutionScratchRootStreamsWithCursor(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)
	stale := now.Add(-3 * time.Hour)
	execRoot := t.TempDir()

	for _, name := range []string{"keep-a", "keep-b", "keep-c"} {
		dir := filepath.Join(execRoot, name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		setTreeTimes(t, dir, stale)
	}

	var targets []string
	for i := range 5 {
		hexDigit := string(rune('a' + i))
		name := "attempt-" + strings.Repeat(hexDigit, 32) + "-" + strings.Repeat("1", 32) + "-execution"
		dir := filepath.Join(execRoot, name)
		if err := os.MkdirAll(filepath.Join(dir, "worker-1"), 0o700); err != nil {
			t.Fatal(err)
		}
		setTreeTimes(t, dir, stale)
		targets = append(targets, dir)
	}

	var cursors executionScratchPruneCursors
	t.Cleanup(func() { _ = cursors.close() })

	opts := executionScratchPruneOptions{
		now:             now,
		maxAge:          2 * time.Hour,
		budget:          2,
		cursors:         &cursors,
		hasMounted:      func(string) (bool, error) { return false, nil },
		scanProcessPath: func(context.Context, string) ([]int, error) { return nil, nil },
	}

	var total RemovalTotal
	for range 6 {
		if err := pruneExecutionScratchRoot(t.Context(), execRoot, opts, &total); err != nil {
			t.Fatal(err)
		}
	}

	for _, target := range targets {
		if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("orphan target %s still exists after streamed sweeps: %v", filepath.Base(target), err)
		}
	}
	for _, keep := range []string{"keep-a", "keep-b", "keep-c"} {
		if _, err := os.Lstat(filepath.Join(execRoot, keep)); err != nil {
			t.Fatalf("unrelated dir %s was removed: %v", keep, err)
		}
	}
}

func TestSweepRetentionPrunesExternalGroupAttemptsWithoutScratchState(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)

	execRoot, err := PrepareExecutionScratchRoot()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 19, 18, 0, 0, 0, time.UTC)
	stale := now.Add(-3 * time.Hour)
	fresh := now.Add(-15 * time.Minute)

	wsRoot := t.TempDir()
	group := workerScratchGroupIn(execRoot, wsRoot)

	activeOwner := AttemptWorkspace{Organization: "org-1", Project: "proj-1", Attempt: "attempt_" + strings.Repeat("a", 32)}
	staleOwner := AttemptWorkspace{Organization: "org-1", Project: "proj-1", Attempt: "attempt_" + strings.Repeat("b", 32)}
	freshOwner := AttemptWorkspace{Organization: "org-1", Project: "proj-1", Attempt: "attempt_" + strings.Repeat("c", 32)}

	cases := []struct {
		name       string
		parentName string
		attemptKey string
		modTime    time.Time
		wantExists bool
	}{
		{name: "stale orphan attempt removed", parentName: "stale-ws", attemptKey: staleOwner.Key(), modTime: stale, wantExists: false},
		{name: "active attempt preserved", parentName: "active-ws", attemptKey: activeOwner.Key(), modTime: stale, wantExists: true},
		{name: "fresh attempt preserved", parentName: "fresh-ws", attemptKey: freshOwner.Key(), modTime: fresh, wantExists: true},
	}

	for _, tc := range cases {
		attemptDir := filepath.Join(group, tc.parentName, tc.attemptKey)
		if err := os.MkdirAll(attemptDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(attemptDir, "tmp.out"), []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
		setTreeTimes(t, filepath.Join(group, tc.parentName), tc.modTime)
	}

	backend := &LocalGit{
		root:               wsRoot,
		logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
		scanWorkspacePaths: func(context.Context, string) ([]int, error) { return nil, nil },
	}

	totals, err := backend.SweepRetention(t.Context(), RetentionRequest{
		Now: now,
		Active: []Issue{
			{ID: "active-1", AttemptWorkspace: activeOwner},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if totals.Attempts.Count == 0 {
		t.Fatalf("totals.Attempts.Count = 0, want > 0")
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			attemptDir := filepath.Join(group, tc.parentName, tc.attemptKey)
			_, statErr := os.Lstat(attemptDir)
			exists := statErr == nil
			if exists != tc.wantExists {
				t.Fatalf("attempt exists = %t, want %t (err = %v)", exists, tc.wantExists, statErr)
			}
			if !tc.wantExists {
				if _, parentErr := os.Lstat(filepath.Join(group, tc.parentName)); !errors.Is(parentErr, os.ErrNotExist) {
					t.Fatalf("empty parent dir still exists: %v", parentErr)
				}
			}
		})
	}
}
