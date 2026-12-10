package workspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRunnerCheckoutRetentionReclaimsInterruptedRetirementAfterRestart(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	origin := filepath.Join(base, "origin")
	if err := os.MkdirAll(origin, 0o700); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
	}
	runGit(origin, "init", "-q")
	if err := os.WriteFile(filepath.Join(origin, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(origin, "add", "README.md")
	runGit(origin, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "initial")

	workspaceRoot := filepath.Join(base, "workspaces")
	if err := os.MkdirAll(workspaceRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	const (
		repo     = "example-org/example-project"
		cloneURL = "https://github.com/" + repo + ".git"
	)
	cloneDir := filepath.Join(workspaceRoot, "prj_retire_crash")
	runGit(base, "clone", "-q", origin, cloneDir)
	runGit(cloneDir, "remote", "set-url", "origin", cloneURL)
	if err := WriteCheckoutIdentity(cloneDir, cloneDir, "prj_retire_crash", repo); err != nil {
		t.Fatalf("WriteCheckoutIdentity() error = %v", err)
	}

	operatorRetirePrefix := filepath.Join(workspaceRoot, checkoutRetirePrefix+"operator")
	runGit(base, "clone", "-q", origin, operatorRetirePrefix)
	if err := os.WriteFile(filepath.Join(operatorRetirePrefix, "keep.txt"), []byte("operator-work\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var retiredStagingPath string
	noProcs := ProcessSource(func(context.Context, string) ([]int, error) { return nil, nil })
	interruptedCtx := WithProcessSource(t.Context(), noProcs)
	interruptedCtx = context.WithValue(interruptedCtx, retireAfterRenameHookKey{}, func(path string) error {
		retiredStagingPath = path
		return context.Canceled
	})

	_, err = SweepProjectCheckouts(interruptedCtx, RetentionRequest{
		Now: time.Now().UTC(),
		ProjectCheckouts: &ProjectCheckoutRetention{
			WorkspaceRoot: workspaceRoot,
		},
	}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted sweep error = %v, want context.Canceled", err)
	}
	if retiredStagingPath == "" || !strings.HasPrefix(filepath.Base(retiredStagingPath), checkoutRetirePrefix) {
		t.Fatalf("unexpected retire staging path: %q", retiredStagingPath)
	}
	if _, err := os.Lstat(cloneDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("original clone still exists after rename: %v", err)
	}
	if _, err := os.Stat(filepath.Join(retiredStagingPath, CheckoutIdentityFile)); err != nil {
		t.Fatalf("retire staging identity missing after rename: %v", err)
	}
	if _, err := os.Stat(filepath.Join(retiredStagingPath, "checkout", ".git")); err != nil {
		t.Fatalf("retired checkout payload missing after rename: %v", err)
	}

	restartCtx := WithProcessSource(t.Context(), noProcs)
	report, err := SweepProjectCheckouts(restartCtx, RetentionRequest{
		Now: time.Now().UTC(),
		ProjectCheckouts: &ProjectCheckoutRetention{
			WorkspaceRoot: workspaceRoot,
		},
	}, nil)
	if err != nil {
		t.Fatalf("restart sweep error = %v", err)
	}
	if report.Clones.Count != 1 || report.Clones.Bytes <= 0 {
		t.Fatalf("restart sweep clones = %+v, want 1 reclaimed with bytes > 0", report.Clones)
	}
	if _, err := os.Lstat(retiredStagingPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("interrupted retirement directory still exists after restart: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(operatorRetirePrefix, "keep.txt")); err != nil || string(raw) != "operator-work\n" {
		t.Fatalf("operator directory with retire prefix did not survive: %q, %v", raw, err)
	}
}
