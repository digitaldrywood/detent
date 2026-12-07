package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestSessionLocalCommitProgress(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		change       func(*testing.T, string, string)
		wantProgress bool
	}{
		{name: "new implementation commit", wantProgress: true, change: func(t *testing.T, path, _ string) {
			writeLocalProgressFile(t, path, "implementation.txt", "second implementation\n")
			runRunnerGit(t, path, "commit", "-am", "implement second change")
		}},
		{name: "amended implementation", wantProgress: true, change: func(t *testing.T, path, _ string) {
			writeLocalProgressFile(t, path, "implementation.txt", "amended implementation\n")
			runRunnerGit(t, path, "commit", "--amend", "-am", "amend implementation")
		}},
		{name: "whitespace implementation", wantProgress: true, change: func(t *testing.T, path, _ string) {
			writeLocalProgressFile(t, path, "implementation.txt", " first implementation\n")
			runRunnerGit(t, path, "commit", "-am", "adjust whitespace")
		}},
		{name: "tracked implementation edit", wantProgress: true, change: func(t *testing.T, path, _ string) {
			writeLocalProgressFile(t, path, "implementation.txt", "tracked implementation\n")
		}},
		{name: "committed project knowledge", wantProgress: true, change: func(t *testing.T, path, _ string) {
			if err := os.MkdirAll(filepath.Join(path, ".detent"), 0o700); err != nil {
				t.Fatal(err)
			}
			writeLocalProgressFile(t, path, ".detent/notes.md", "project knowledge\n")
			runRunnerGit(t, path, "add", "-f", ".detent/notes.md")
			runRunnerGit(t, path, "commit", "-m", "update project knowledge")
		}},
		{name: "committed runtime scratch", change: func(t *testing.T, path, _ string) {
			if err := os.MkdirAll(filepath.Join(path, ".detent", "tmp"), 0o700); err != nil {
				t.Fatal(err)
			}
			writeLocalProgressFile(t, path, ".detent/tmp/scratch", "runtime output\n")
			runRunnerGit(t, path, "add", "-f", ".detent/tmp/scratch")
			runRunnerGit(t, path, "commit", "-m", "commit runtime scratch fixture")
		}},
		{name: "unchanged observation", change: func(*testing.T, string, string) {}},
		{name: "empty commit", change: func(t *testing.T, path, _ string) {
			runRunnerGit(t, path, "commit", "--allow-empty", "-m", "empty")
		}},
		{name: "commit metadata churn", change: func(t *testing.T, path, _ string) {
			runRunnerGit(t, path, "commit", "--amend", "--date=2001-01-01T00:00:00Z", "-m", "renamed commit")
		}},
		{name: "untracked noise", change: func(t *testing.T, path, _ string) {
			writeLocalProgressFile(t, path, "unrelated.log", "unrelated output\n")
		}},
		{name: "base only rebase", change: func(t *testing.T, path, source string) {
			writeLocalProgressFile(t, source, "README.md", "upstream change\n")
			runRunnerGit(t, source, "commit", "-am", "update base")
			runRunnerGit(t, path, "rebase", "main")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			source := initRunnerSourceRepo(t)
			backend, err := workspace.NewBackend(workspace.KindLocalGit, workspace.LocalGitOptions{ProcessSource: emptyProcessSource,
				Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: source, AutoBranch: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			issue := workspace.Issue{Identifier: "local-progress", BaseRef: "main"}
			info, err := backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			writeLocalProgressFile(t, info.Path, "implementation.txt", "first implementation\n")
			runRunnerGit(t, info.Path, "add", "implementation.txt")
			runRunnerGit(t, info.Path, "commit", "-m", "implement first change")
			runner := &Runner{}
			probe := func(ctx context.Context) (sessionProgressSnapshot, error) {
				return runner.sessionProgressSnapshot(ctx, backend, info, issue, nil)
			}
			before, err := probe(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			tt.change(t, info.Path, source)
			started := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
			controller := &sessionProgressRecorder{
				lastProgressAt: started, probe: probe,
				now: func() time.Time { return started.Add(time.Minute) },
			}
			observation := sessionProgressObservation(before, started)
			controller.observation = &observation
			controller.refreshSnapshot(t.Context())
			if got := controller.lastProgressAt.After(started); got != tt.wantProgress {
				t.Fatalf("progress = %t, want %t; before=%+v after=%+v", got, tt.wantProgress, before, controller.observation)
			}
		})
	}
}

func writeLocalProgressFile(t *testing.T, path, name, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(path, name), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSessionProgressSnapshotReadFailures(t *testing.T) {
	t.Parallel()
	failed := errors.New("read failed")
	tests := []struct {
		name    string
		backend workspace.Backend
		wantErr bool
	}{
		{name: "recovery failure", backend: &fakeWorkspaceBackend{recoveryErr: failed}, wantErr: true},
		{name: "diff fallback failure", backend: diffOnlyProgressBackend{&fakeWorkspaceBackend{diffErr: failed}}, wantErr: true},
		{name: "diff fallback", backend: diffOnlyProgressBackend{&fakeWorkspaceBackend{diffStat: workspace.DiffStat{Files: 1, Fingerprint: "tracked"}}}},
		{name: "local failure", backend: failingLocalProgressBackend{&fakeWorkspaceBackend{}}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runner := &Runner{}
			_, err := runner.sessionProgressSnapshot(t.Context(), tt.backend, workspace.Info{}, workspace.Issue{}, nil)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error=%v, want error %t", err, tt.wantErr)
			}
		})
	}
}

type diffOnlyProgressBackend struct{ workspace.Backend }

type failingLocalProgressBackend struct{ *fakeWorkspaceBackend }

func (failingLocalProgressBackend) LocalProgress(context.Context, workspace.Info, workspace.Issue) (workspace.LocalProgress, error) {
	return workspace.LocalProgress{}, errors.New("local progress unavailable")
}
