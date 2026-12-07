package rework

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
	"github.com/digitaldrywood/detent/internal/workspace/internal/model"
)

func TestPausedRebaseSnapshotRejectsFIFO(t *testing.T) {
	if wtPath := os.Getenv("DETENT_TEST_SNAPSHOT_FIFO_PATH"); wtPath != "" {
		if _, err := testGit().pausedRebaseSnapshot(t.Context(), wtPath); !errors.Is(err, model.ErrMergeResolutionInvalid) {
			t.Fatalf("pausedRebaseSnapshot(fifo) err = %v, want ErrMergeResolutionInvalid", err)
		}
		return
	}
	t.Parallel()
	mkfifo, err := exec.LookPath("mkfifo")
	if err != nil {
		t.Skip("mkfifo unavailable")
	}
	repo := gitfixture.SourceRepo(t)
	wtPath := filepath.Join(t.TempDir(), "linked-worktree")
	gitfixture.Git(t, repo, "worktree", "add", "-b", "feature", wtPath)
	dotGitRaw, err := os.ReadFile(filepath.Join(wtPath, ".git"))
	if err != nil {
		t.Fatalf("read linked worktree .git file: %v", err)
	}
	gitDir, ok := strings.CutPrefix(strings.TrimSpace(string(dotGitRaw)), "gitdir: ")
	if !ok || strings.TrimSpace(gitDir) == "" {
		t.Fatalf("linked worktree .git file = %q, want gitdir path", dotGitRaw)
	}
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(wtPath, gitDir)
	}
	gitDir, err = filepath.EvalSymlinks(gitDir)
	if err != nil {
		t.Fatalf("resolve linked worktree gitdir: %v", err)
	}
	rebaseDir := filepath.Join(gitDir, "rebase-apply")
	if err := os.MkdirAll(rebaseDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rebaseDir, "last"), []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(rebaseDir, "0001")
	if out, err := exec.CommandContext(t.Context(), mkfifo, fifoPath).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo failed: %v (%s)", err, out)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestPausedRebaseSnapshotRejectsFIFO$")
	cmd.WaitDelay = time.Second
	cmd.Env = append(os.Environ(),
		"DETENT_TEST_SNAPSHOT_FIFO_PATH="+wtPath,
		"GOCOVERDIR="+t.TempDir(),
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("pausedRebaseSnapshot(fifo) subprocess failed: %v\n%s", err, out)
	}
}
