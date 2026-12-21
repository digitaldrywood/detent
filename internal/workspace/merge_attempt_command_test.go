package workspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
)

type fakeFencedProcess struct {
	startedErr error
	started    bool
	finished   bool
}

func (f *fakeFencedProcess) Started(context.Context, procgroup.Identity) error {
	f.started = true
	return f.startedErr
}

func (f *fakeFencedProcess) Finished(context.Context, gate.CommandResult, error) error {
	f.finished = true
	return nil
}

func TestStartAttemptCommandFencesUnknownGitSubcommand(t *testing.T) {
	t.Parallel()
	attempt := AttemptWorkspace{
		Organization: "org_example",
		Project:      "prj_example",
		Attempt:      "attempt_11111111111111111111111111111111",
	}
	t.Run("missing owner fails closed", func(t *testing.T) {
		t.Parallel()
		ctx := WithAttemptWorkspace(t.Context(), attempt)
		cmd := exec.CommandContext(ctx, "git", "custom-helper")
		if _, err := commandshell.StartCommand(ctx, cmd); err == nil {
			t.Fatal("unknown git subcommand started without fenced session owner")
		}
	})
	t.Run("requires start acknowledgement before release", func(t *testing.T) {
		t.Parallel()
		ackErr := errors.New("acknowledgement refused")
		proc := &fakeFencedProcess{startedErr: ackErr}
		ctx := WithValidationProcessOwner(t.Context(), func(context.Context, Info, Issue, string) (ValidationProcess, error) {
			return proc, nil
		})
		ctx = WithAttemptWorkspace(ctx, attempt)
		cmd := exec.CommandContext(ctx, "git", "custom-helper")
		_, err := commandshell.StartCommand(ctx, cmd)
		if !errors.Is(err, ackErr) {
			t.Fatalf("StartCommand() error = %v, want %v", err, ackErr)
		}
		if !proc.started || !proc.finished {
			t.Fatalf("started=%v finished=%v, want both true", proc.started, proc.finished)
		}
	})
}

type countingFencedOwner struct {
	reserved atomic.Int64
	started  atomic.Int64
	finished atomic.Int64
}

func (c *countingFencedOwner) owner(context.Context, Info, Issue, string) (ValidationProcess, error) {
	c.reserved.Add(1)
	return &countingFencedProcess{counter: c}, nil
}

type countingFencedProcess struct {
	counter *countingFencedOwner
}

func (p *countingFencedProcess) Started(context.Context, procgroup.Identity) error {
	p.counter.started.Add(1)
	return nil
}

func (p *countingFencedProcess) Finished(context.Context, gate.CommandResult, error) error {
	p.counter.finished.Add(1)
	return nil
}

func TestStartAttemptCommandLocalGitWriteBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-git local write budget integration test in -short mode")
	}
	t.Parallel()

	repo := gitfixture.SourceRepo(t)
	attempt := AttemptWorkspace{
		Organization: "org_example",
		Project:      "prj_example",
		Attempt:      "attempt_11111111111111111111111111111111",
	}

	t.Run("local read-only inspections make zero fenced session writes", func(t *testing.T) {
		counter := &countingFencedOwner{}
		ctx := WithValidationProcessOwner(t.Context(), counter.owner)
		ctx = WithAttemptWorkspace(ctx, attempt)

		inspections := []struct {
			name string
			args []string
		}{
			{name: "rev-parse HEAD", args: []string{"rev-parse", "HEAD"}},
			{name: "symbolic-ref HEAD", args: []string{"symbolic-ref", "--quiet", "--short", "HEAD"}},
			{name: "merge-base", args: []string{"merge-base", "HEAD", "HEAD"}},
			{name: "bounded for-each-ref", args: []string{"for-each-ref", "--count=1", "--format=%(refname)", "refs/remotes"}},
			{name: "ls-files stage", args: []string{"ls-files", "--stage", "-z"}},
			{name: "diff-tree raw", args: []string{"diff-tree", "--root", "--no-commit-id", "--raw", "--no-abbrev", "--no-renames", "-r", "-m", "-z", "HEAD"}},
			{name: "cat-file type", args: []string{"cat-file", "-t", "HEAD"}},
			{name: "rev-list count", args: []string{"rev-list", "--count", "HEAD"}},
		}

		for _, tc := range inspections {
			if _, err := gitexec.Run(ctx, repo, tc.args...); err != nil {
				t.Fatalf("%s (%v) failed: %v", tc.name, tc.args, err)
			}
		}

		if got := counter.reserved.Load(); got != 0 {
			t.Fatalf("local read-only inspections reserved %d fenced sessions, want 0", got)
		}
		if got := counter.started.Load(); got != 0 {
			t.Fatalf("local read-only inspections recorded %d fenced starts, want 0", got)
		}
		if got := counter.finished.Load(); got != 0 {
			t.Fatalf("local read-only inspections recorded %d fenced finishes, want 0", got)
		}
	})

	t.Run("isolated workspace inspections make zero fenced session writes", func(t *testing.T) {
		base := strings.TrimSpace(gitfixture.Git(t, repo, "rev-parse", "HEAD"))
		if err := os.WriteFile(filepath.Join(repo, "committed.txt"), []byte("committed\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitfixture.Git(t, repo, "add", "committed.txt")
		gitfixture.Git(t, repo, "commit", "-m", "add committed file")
		head := strings.TrimSpace(gitfixture.Git(t, repo, "rev-parse", "HEAD"))
		if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("untracked\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		counter := &countingFencedOwner{}
		ctx := WithValidationProcessOwner(t.Context(), counter.owner)
		ctx = WithAttemptWorkspace(ctx, attempt)

		backend, err := NewLocalGit(LocalGitOptions{Root: filepath.Dir(repo), SourceRoot: repo})
		if err != nil {
			t.Fatal(err)
		}
		info := Info{Path: repo}
		issue := Issue{ID: "wi_example", Identifier: "EXAMPLE-1", BaseRef: base, PullRequestHeadSHA: head}

		if stat, err := backend.LiveDiffStat(ctx, info, issue); err != nil || stat.Files != 1 {
			t.Fatalf("LiveDiffStat() = %+v, %v; want 1 changed file", stat, err)
		}
		if rec, err := backend.RecoveryState(ctx, info, issue); err != nil || rec.HeadSHA != head {
			t.Fatalf("RecoveryState() = %+v, %v; want head %s", rec, err, head)
		}
		if prog, err := backend.LocalProgress(ctx, info, issue); err != nil || prog.HeadSHA != head {
			t.Fatalf("LocalProgress() = %+v, %v; want head %s", prog, err, head)
		}
		if diffs, err := GitFileDiffs(ctx, repo, base, 1<<20); err != nil || diffs.HeadSHA != head || len(diffs.Files) == 0 {
			t.Fatalf("GitFileDiffs() = %+v, %v; want non-empty diffs", diffs, err)
		}
		if diffs, err := GitCommitFileDiffs(ctx, repo, base, head, 1<<20); err != nil || diffs.HeadSHA != head || len(diffs.Files) != 1 {
			t.Fatalf("GitCommitFileDiffs() = %+v, %v; want 1 committed file", diffs, err)
		}
		if capture, err := CaptureChangeSource(ctx, repo, base, head); err != nil || capture.Source.HeadSHA != head {
			t.Fatalf("CaptureChangeSource() = %+v, %v; want head %s", capture.Source, err, head)
		}
		if err := os.Remove(filepath.Join(repo, "untracked.txt")); err != nil {
			t.Fatal(err)
		}
		readArgs := []string{"--no-pager", "--literal-pathspecs", "show", "--no-ext-diff", "--no-textconv", head + ":committed.txt"}
		if receipt, err := backend.ReadReviewSource(ctx, info, issue, "git show", readArgs, ReviewOutputRange{Length: ReviewSourcePageBytes}); err != nil || receipt.ExitCode != 0 || !strings.Contains(receipt.Output, "committed\n") {
			t.Fatalf("ReadReviewSource(show) = %+v, %v", receipt, err)
		}
		listArgs := []string{"--no-pager", "--literal-pathspecs", "ls-tree", "-r", "--name-only", head, "--", "."}
		if receipt, err := backend.ReadReviewSource(ctx, info, issue, "git ls-tree", listArgs, ReviewOutputRange{Length: ReviewSourcePageBytes}); err != nil || receipt.ExitCode != 0 || !strings.Contains(receipt.Output, "committed.txt") {
			t.Fatalf("ReadReviewSource(ls-tree) = %+v, %v", receipt, err)
		}
		if _, err := backend.ReadReviewSource(ctx, info, issue, "git checkout", []string{"--no-pager", "--literal-pathspecs", "checkout", "HEAD"}, ReviewOutputRange{Length: ReviewSourcePageBytes}); err == nil {
			t.Fatal("ReadReviewSource() accepted disallowed git subcommand")
		}
		if _, err := ReapProcesses(ctx, repo, 50*time.Millisecond); err != nil {
			t.Fatalf("ReapProcesses() = %v", err)
		}

		if got := counter.reserved.Load(); got != 0 {
			t.Fatalf("isolated workspace inspections reserved %d fenced sessions, want 0", got)
		}
		if got := counter.started.Load(); got != 0 {
			t.Fatalf("isolated workspace inspections recorded %d fenced starts, want 0", got)
		}
		if got := counter.finished.Load(); got != 0 {
			t.Fatalf("isolated workspace inspections recorded %d fenced finishes, want 0", got)
		}
	})

	fencedCommands := []struct {
		name string
		args []string
	}{
		{name: "unbounded for-each-ref", args: []string{"for-each-ref", "--format=%(refname)", "refs/remotes"}},
		{name: "checkout", args: []string{"checkout", "HEAD"}},
		{name: "diff HEAD", args: []string{"diff", "HEAD"}},
	}

	for _, tc := range fencedCommands {
		t.Run("fenced "+tc.name, func(t *testing.T) {
			counter := &countingFencedOwner{}
			ctx := WithValidationProcessOwner(t.Context(), counter.owner)
			ctx = WithAttemptWorkspace(ctx, attempt)

			if _, err := gitexec.Run(ctx, repo, tc.args...); err != nil {
				t.Fatalf("%s (%v) failed: %v", tc.name, tc.args, err)
			}

			if got := counter.reserved.Load(); got != 1 {
				t.Fatalf("%s reserved %d fenced sessions, want 1", tc.name, got)
			}
			if got := counter.started.Load(); got != 1 {
				t.Fatalf("%s recorded %d fenced starts, want 1", tc.name, got)
			}
			if got := counter.finished.Load(); got != 1 {
				t.Fatalf("%s recorded %d fenced finishes, want 1", tc.name, got)
			}
		})
	}
}
