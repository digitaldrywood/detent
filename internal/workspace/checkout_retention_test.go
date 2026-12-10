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

	"github.com/digitaldrywood/detent/internal/testenv"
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

	borrowedPayloadRetire := filepath.Join(workspaceRoot, checkoutRetirePrefix+"borrowed")
	if err := os.MkdirAll(borrowedPayloadRetire, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteCheckoutStagingIdentity(borrowedPayloadRetire, filepath.Join(workspaceRoot, "prj_other"), "prj_other", repo); err != nil {
		t.Fatalf("WriteCheckoutStagingIdentity(borrowedPayloadRetire) error = %v", err)
	}
	borrowedPayloadCheckout := filepath.Join(borrowedPayloadRetire, "checkout")
	runGit(base, "clone", "-q", origin, borrowedPayloadCheckout)
	if err := os.WriteFile(filepath.Join(borrowedPayloadCheckout, "borrowed-keep.txt"), []byte("borrowed-payload\n"), 0o600); err != nil {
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
	if raw, err := os.ReadFile(filepath.Join(borrowedPayloadCheckout, "borrowed-keep.txt")); err != nil || string(raw) != "borrowed-payload\n" {
		t.Fatalf("retire directory containing borrowed payload did not survive restart: %q, %v", raw, err)
	}
}

func TestRunnerCheckoutRetentionSerializesCommonDir(t *testing.T) {
	t.Parallel()
	runGit := func(t *testing.T, dir string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
	}
	initOrigin := func(t *testing.T, dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		runGit(t, dir, "init", "-q")
		if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(t, dir, "add", "README.md")
		runGit(t, dir, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "initial")
	}

	const (
		repo     = "example-org/example-project"
		cloneURL = "https://github.com/" + repo + ".git"
	)

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	origin := filepath.Join(base, "origin")
	initOrigin(t, origin)
	workspaceRoot := filepath.Join(base, "workspaces")
	if err := os.MkdirAll(workspaceRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	cloneDir := filepath.Join(workspaceRoot, "prj_locked")
	runGit(t, base, "clone", "-q", origin, cloneDir)
	runGit(t, cloneDir, "remote", "set-url", "origin", cloneURL)
	if err := WriteCheckoutIdentity(cloneDir, cloneDir, "prj_locked", repo); err != nil {
		t.Fatalf("WriteCheckoutIdentity() error = %v", err)
	}

	commonDir, release, err := AcquireSourceCommonDirLock(t.Context(), cloneDir)
	if err != nil {
		t.Fatalf("AcquireSourceCommonDirLock() error = %v", err)
	}
	released := false
	defer func() {
		if !released {
			release()
		}
	}()

	ctx := WithProcessSource(t.Context(), func(context.Context, string) ([]int, error) { return nil, nil })
	sweepDone := make(chan RetentionTotals, 1)
	go func() {
		report, _ := SweepProjectCheckouts(ctx, RetentionRequest{
			Now: time.Now().UTC(),
			ProjectCheckouts: &ProjectCheckoutRetention{
				WorkspaceRoot: workspaceRoot,
			},
		}, nil)
		sweepDone <- report
	}()

	lock := sourceOperationLockFor(commonDir)
	testenv.WaitUntil(t, t.Context(), func() error {
		select {
		case report := <-sweepDone:
			t.Fatalf("sweep completed while common-dir lock was held: %+v", report)
		default:
		}
		if lock.waiters.Load() == 0 {
			return errors.New("waiting for sweep to block on common-dir lock")
		}
		return nil
	})
	if _, err := os.Stat(filepath.Join(cloneDir, ".git")); err != nil {
		t.Fatalf("clone removed while common-dir lock was held: %v", err)
	}

	released = true
	release()

	report := <-sweepDone
	if report.Clones.Count != 1 {
		t.Fatalf("retired clones after lock release = %d, want 1", report.Clones.Count)
	}
	if _, err := os.Lstat(cloneDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("clone still exists after lock release: %v", err)
	}

	t.Run("replaces candidate with borrowed checkout while waiting on lock", func(t *testing.T) {
		t.Parallel()
		subBase, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		subOrigin := filepath.Join(subBase, "origin")
		initOrigin(t, subOrigin)
		subWorkspaceRoot := filepath.Join(subBase, "workspaces")
		if err := os.MkdirAll(subWorkspaceRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		ownedDir := filepath.Join(subWorkspaceRoot, "prj_swap")
		runGit(t, subBase, "clone", "-q", subOrigin, ownedDir)
		runGit(t, ownedDir, "remote", "set-url", "origin", cloneURL)
		if err := WriteCheckoutIdentity(ownedDir, ownedDir, "prj_swap", repo); err != nil {
			t.Fatalf("WriteCheckoutIdentity() error = %v", err)
		}

		borrowedReplacement := filepath.Join(subBase, "borrowed-replacement")
		runGit(t, subBase, "clone", "-q", subOrigin, borrowedReplacement)
		runGit(t, borrowedReplacement, "remote", "set-url", "origin", cloneURL)
		if err := os.WriteFile(filepath.Join(borrowedReplacement, "operator-lock-swap.txt"), []byte("keep-me\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		subCommonDir, subRelease, err := AcquireSourceCommonDirLock(t.Context(), ownedDir)
		if err != nil {
			t.Fatalf("AcquireSourceCommonDirLock() error = %v", err)
		}
		subReleased := false
		defer func() {
			if !subReleased {
				subRelease()
			}
		}()

		subCtx := WithProcessSource(t.Context(), func(context.Context, string) ([]int, error) { return nil, nil })
		subSweepDone := make(chan RetentionTotals, 1)
		go func() {
			report, _ := SweepProjectCheckouts(subCtx, RetentionRequest{
				Now: time.Now().UTC(),
				ProjectCheckouts: &ProjectCheckoutRetention{
					WorkspaceRoot: subWorkspaceRoot,
				},
			}, nil)
			subSweepDone <- report
		}()

		subLock := sourceOperationLockFor(subCommonDir)
		testenv.WaitUntil(t, t.Context(), func() error {
			select {
			case report := <-subSweepDone:
				t.Fatalf("sweep completed while common-dir lock was held: %+v", report)
			default:
			}
			if subLock.waiters.Load() == 0 {
				return errors.New("waiting for sweep to reach common-dir lock after initial identity read")
			}
			return nil
		})

		movedAside := filepath.Join(subBase, "moved-owned")
		if err := os.Rename(ownedDir, movedAside); err != nil {
			t.Fatalf("move owned checkout aside: %v", err)
		}
		if err := os.Rename(borrowedReplacement, ownedDir); err != nil {
			t.Fatalf("install borrowed replacement: %v", err)
		}

		subReleased = true
		subRelease()

		report := <-subSweepDone
		if report.Clones.Count != 0 {
			t.Fatalf("retired clones after replacement = %d, want 0", report.Clones.Count)
		}
		if raw, err := os.ReadFile(filepath.Join(ownedDir, "operator-lock-swap.txt")); err != nil || string(raw) != "keep-me\n" {
			t.Fatalf("borrowed replacement contents did not survive lock handoff: %q, %v", raw, err)
		}
		if _, err := os.Stat(filepath.Join(ownedDir, ".git", CheckoutIdentityFile)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("borrowed replacement unexpectedly has identity marker: %v", err)
		}
	})
}
