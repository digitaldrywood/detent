//go:build !windows

package workspace

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/workspace/hookproc"
	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
)

func TestRetentionQuarantineUnremovablePath(t *testing.T) {
	t.Parallel()

	backend := retentionBackend(t)
	now := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	parent := filepath.Join(backend.root, ".detent/quarantine")
	quarantine := filepath.Join(parent, "workspace-"+now.Add(-4*24*time.Hour).Format(quarantineTimestampFormat))
	retentionFixture(t, filepath.Join(quarantine, "file"), now)
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(parent, 0o700); err != nil {
			t.Error(err)
		}
	})
	for range 2 {
		totals, err := backend.SweepRetention(t.Context(), RetentionRequest{Now: now})
		if err == nil || !strings.Contains(err.Error(), filepath.Join(".detent/quarantine", filepath.Base(quarantine))) {
			t.Fatalf("retention error = %v, want quarantine path", err)
		}
		if totals.Quarantine.Count != 0 {
			t.Fatalf("totals=%+v", totals)
		}
	}
}

func TestRetentionWorkspaceSetupRemoval(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon subprocess retention integration test in -short mode")
	}
	for _, tc := range []struct {
		name           string
		separateRunner bool
		livePIDs       bool
	}{
		{name: "preserves workspace while live process is reported", separateRunner: true, livePIDs: true},
		{name: "removes dead workspace with stale pending setup marker without registry owner", separateRunner: true, livePIDs: false},
		{name: "removes expired workspace with owned daemon and clears setup marker", separateRunner: false, livePIDs: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemon := newHookDaemonFixture(t)
			sibling := newHookDaemonFixture(t)
			registerHookDaemonScanner(t, daemon, sibling)

			source := gitfixture.SourceRepo(t)
			root := filepath.Join(t.TempDir(), "workspaces")
			opts := LocalGitOptions{
				Root:       root,
				SourceRoot: source,
				AutoBranch: true,
				Hooks:      Hooks{AfterCreate: daemon.command, Timeout: hookCompletionTimeout()},
			}
			backend, err := NewLocalGit(opts)
			if err != nil {
				t.Fatal(err)
			}
			backend.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }

			ctx := t.Context()
			issue := Issue{ID: "wi_retention_1", Identifier: "EXAMPLE-1"}
			info, err := backend.Create(ctx, issue)
			if err != nil {
				t.Fatal(err)
			}
			id := daemon.identity(t)
			if alive, err := procgroup.Alive(id); err != nil || !alive {
				t.Fatalf("daemon not alive after create: alive=%t err=%v", alive, err)
			}
			if err := backend.recordCleanupOwnership(ctx, info, issue, true); err != nil {
				t.Fatal(err)
			}

			opts.Hooks.AfterCreate = sibling.command
			withSibling, err := ReconfigureBackend(backend, KindLocalGit, opts)
			if err != nil {
				t.Fatal(err)
			}
			siblingIssue := Issue{ID: "wi_retention_2", Identifier: "EXAMPLE-2"}
			siblingInfo, err := withSibling.Create(ctx, siblingIssue)
			if err != nil {
				t.Fatal(err)
			}
			siblingID := sibling.identity(t)
			if alive, err := procgroup.Alive(siblingID); err != nil || !alive {
				t.Fatalf("sibling daemon not alive: alive=%t err=%v", alive, err)
			}
			siblingIssue.Terminal = true
			siblingIssue.LandedHeadSHA = strings.TrimSpace(runGit(t, siblingInfo.Path, "rev-parse", "HEAD"))
			t.Cleanup(func() {
				if _, err := backend.CleanupIssue(context.Background(), siblingIssue); err != nil {
					t.Errorf("cleanup sibling: %v", err)
				}
			})

			sweeper := backend
			if tc.separateRunner {
				restarted, err := NewLocalGit(LocalGitOptions{Root: root, SourceRoot: source, AutoBranch: true})
				if err != nil {
					t.Fatal(err)
				}
				if tc.livePIDs {
					restarted.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return []int{id.PID}, nil }
				} else {
					restarted.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }
				}
				sweeper = restarted
				t.Cleanup(func() {
					_ = backend.uses.Stop(context.Background(), info.Path)
				})
			}

			now := time.Now().UTC()
			request := RetentionRequest{
				Now: now,
				Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
					return map[string]time.Time{issue.ID: now.Add(-48 * time.Hour)}, nil
				},
			}
			totals, err := sweeper.SweepRetention(ctx, request)
			if err != nil {
				t.Fatalf("SweepRetention() error = %v", err)
			}
			if tc.livePIDs {
				if totals.Workspaces.Count != 0 {
					t.Fatalf("totals = %+v, want 0 removed", totals)
				}
				if _, statErr := os.Stat(info.Path); statErr != nil {
					t.Fatalf("live workspace missing: %v", statErr)
				}
				if alive, aliveErr := procgroup.Alive(id); aliveErr != nil || !alive {
					t.Fatalf("live daemon stopped on skipped sweep: alive=%t err=%v", alive, aliveErr)
				}
				if alive, aliveErr := procgroup.Alive(siblingID); aliveErr != nil || !alive {
					t.Fatalf("sibling daemon stopped on skipped sweep: alive=%t err=%v", alive, aliveErr)
				}
				return
			}

			if totals.Workspaces.Count != 1 {
				t.Fatalf("totals = %+v, want 1 removed", totals)
			}
			if _, statErr := os.Stat(info.Path); !errors.Is(statErr, fs.ErrNotExist) {
				t.Fatalf("expired workspace still present: %v", statErr)
			}
			if !tc.separateRunner {
				if alive, aliveErr := procgroup.Alive(id); aliveErr != nil || alive {
					t.Fatalf("owned daemon survived retention removal: alive=%t err=%v", alive, aliveErr)
				}
			}
			if alive, aliveErr := procgroup.Alive(siblingID); aliveErr != nil || !alive {
				t.Fatalf("sibling daemon stopped during retention removal: alive=%t err=%v", alive, aliveErr)
			}
			var freshRegistry hookproc.Registry
			if err := freshRegistry.CheckWorkspaceSetupRemoval(root, info.Path); err != nil {
				t.Fatalf("pending setup marker not cleared after retention removal: %v", err)
			}
		})
	}
}
