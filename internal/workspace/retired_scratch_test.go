package workspace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRetiredScratchReclaimerOrphanGroups(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)
	stale := now.Add(-3 * time.Hour)
	fresh := now.Add(-10 * time.Minute)

	tests := []struct {
		name        string
		dirName     string
		setup       func(t *testing.T, group string)
		inUse       bool
		ticks       int
		wantRemoved bool
	}{
		{
			name:    "reclaims stale 16-hex orphan group with nested attempt",
			dirName: "d055a8e926b11197",
			setup: func(t *testing.T, group string) {
				attemptDir := filepath.Join(group, "001", "attempt-351c4869", "scratch-1")
				if err := os.MkdirAll(attemptDir, 0o700); err != nil {
					t.Fatal(err)
				}
				artifact := filepath.Join(attemptDir, "stale.tmp")
				if err := os.WriteFile(artifact, []byte("stale"), 0o600); err != nil {
					t.Fatal(err)
				}
				setTreeTimes(t, group, stale)
			},
			ticks:       8,
			wantRemoved: true,
		},
		{
			name:    "preserves 16-hex group with fresh file at depth 4",
			dirName: "a4070e8785a3769d",
			setup: func(t *testing.T, group string) {
				scratchDir := filepath.Join(group, "ws", "attempt-key", "scratch-1")
				if err := os.MkdirAll(scratchDir, 0o700); err != nil {
					t.Fatal(err)
				}
				artifact := filepath.Join(scratchDir, "active.tmp")
				if err := os.WriteFile(artifact, []byte("active"), 0o600); err != nil {
					t.Fatal(err)
				}
				setTreeTimes(t, group, stale)
				if err := os.Chtimes(artifact, fresh, fresh); err != nil {
					t.Fatal(err)
				}
			},
			ticks:       8,
			wantRemoved: false,
		},
		{
			name:    "fails closed when entry count exhausts scan budget",
			dirName: "b4070e8785a3769d",
			setup: func(t *testing.T, group string) {
				ws := filepath.Join(group, "ws")
				if err := os.MkdirAll(ws, 0o700); err != nil {
					t.Fatal(err)
				}
				for i := range orphanScratchScanBudget + 2 {
					p := filepath.Join(ws, fmt.Sprintf("f-%03d", i))
					if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				setTreeTimes(t, group, stale)
			},
			ticks:       8,
			wantRemoved: false,
		},
		{
			name:    "fails closed on symlink inside orphan group",
			dirName: "c4070e8785a3769d",
			setup: func(t *testing.T, group string) {
				ws := filepath.Join(group, "ws")
				if err := os.MkdirAll(ws, 0o700); err != nil {
					t.Fatal(err)
				}
				outside := t.TempDir()
				if err := os.Symlink(outside, filepath.Join(ws, "link")); err != nil {
					t.Fatal(err)
				}
				setTreeTimes(t, group, stale)
			},
			ticks:       8,
			wantRemoved: false,
		},
		{
			name:    "preserves 16-hex group currently held in executionUses",
			dirName: "413450c891519e36",
			setup: func(t *testing.T, group string) {
				if err := os.MkdirAll(filepath.Join(group, "001"), 0o700); err != nil {
					t.Fatal(err)
				}
				setTreeTimes(t, group, stale)
			},
			inUse:       true,
			ticks:       8,
			wantRemoved: false,
		},
		{
			name:    "reclaims stale orphan group with read-only subdir across ticks",
			dirName: "e4070e8785a3769d",
			setup: func(t *testing.T, group string) {
				roDir := filepath.Join(group, "001", "ro")
				if err := os.MkdirAll(roDir, 0o700); err != nil {
					t.Fatal(err)
				}
				for i := range 20 {
					p := filepath.Join(roDir, fmt.Sprintf("item-%02d", i))
					if err := os.WriteFile(p, []byte("data"), 0o400); err != nil {
						t.Fatal(err)
					}
				}
				setTreeTimes(t, group, stale)
				if err := os.Chmod(roDir, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })
			},
			ticks:       32,
			wantRemoved: true,
		},
		{
			name:    "ignores non-hex unrelated directory",
			dirName: "not-a-scratch-dir",
			setup: func(t *testing.T, group string) {
				if err := os.MkdirAll(group, 0o700); err != nil {
					t.Fatal(err)
				}
				setTreeTimes(t, group, stale)
			},
			ticks:       8,
			wantRemoved: false,
		},
		{
			name:    "ignores uppercase hex directory",
			dirName: "D055A8E926B11197",
			setup: func(t *testing.T, group string) {
				if err := os.MkdirAll(group, 0o700); err != nil {
					t.Fatal(err)
				}
				setTreeTimes(t, group, stale)
			},
			ticks:       8,
			wantRemoved: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			group := filepath.Join(root, tc.dirName)
			tc.setup(t, group)
			if tc.inUse {
				release, err := executionUses.Use(t.Context(), group)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(release)
			}

			reclaimer := &RetiredScratchReclaimer{
				Now:          func() time.Time { return now },
				OrphanMaxAge: 2 * time.Hour,
			}
			t.Cleanup(func() { _ = reclaimer.Close() })

			for range tc.ticks {
				if err := reclaimer.Reclaim(t.Context(), root); err != nil {
					t.Fatal(err)
				}
			}

			_, origErr := os.Lstat(group)
			_, retiredErr := os.Lstat(group + retiredExecutionScratchSuffix)
			removed := errors.Is(origErr, os.ErrNotExist) && errors.Is(retiredErr, os.ErrNotExist)
			if removed != tc.wantRemoved {
				t.Fatalf("removed = %t, want %t (origErr=%v retiredErr=%v)", removed, tc.wantRemoved, origErr, retiredErr)
			}
		})
	}
}

func setTreeTimes(t *testing.T, root string, ts time.Time) {
	t.Helper()
	var paths []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&os.ModeSymlink == 0 {
			paths = append(paths, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := len(paths) - 1; i >= 0; i-- {
		if err := os.Chtimes(paths[i], ts, ts); err != nil {
			t.Fatal(err)
		}
	}
}
