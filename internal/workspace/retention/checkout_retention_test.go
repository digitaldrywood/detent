package retention

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/workspace/internal/sourcelock"
)

type testProcessSourceKey struct{}

type ProcessSource = ProcessScanner

func WithProcessSource(ctx context.Context, source ProcessSource) context.Context {
	return context.WithValue(ctx, testProcessSourceKey{}, source)
}

func sweepTestProjectCheckouts(ctx context.Context, request Request, logger *slog.Logger) (RetentionTotals, error) {
	scanner, _ := ctx.Value(testProcessSourceKey{}).(ProcessSource)
	if scanner == nil {
		scanner = func(context.Context, string) ([]int, error) { return nil, nil }
	}
	return SweepProjectCheckouts(ctx, request, scanner, nil, logger)
}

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
	if err := WriteCheckoutIdentity(t.Context(), cloneDir, cloneDir, "prj_retire_crash", repo); err != nil {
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

	_, err = sweepTestProjectCheckouts(interruptedCtx, Request{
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
	report, err := sweepTestProjectCheckouts(restartCtx, Request{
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

	t.Run("preserves dirty post-rename checkout after restart", func(t *testing.T) {
		t.Parallel()
		subBase, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		subOrigin := filepath.Join(subBase, "origin")
		if err := os.MkdirAll(subOrigin, 0o700); err != nil {
			t.Fatal(err)
		}
		runGit(subOrigin, "init", "-q")
		if err := os.WriteFile(filepath.Join(subOrigin, "README.md"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(subOrigin, "add", "README.md")
		runGit(subOrigin, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "initial")

		subWorkspaceRoot := filepath.Join(subBase, "workspaces")
		if err := os.MkdirAll(subWorkspaceRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		dirtyCloneDir := filepath.Join(subWorkspaceRoot, "prj_retire_dirty")
		runGit(subBase, "clone", "-q", subOrigin, dirtyCloneDir)
		runGit(dirtyCloneDir, "remote", "set-url", "origin", cloneURL)
		if err := WriteCheckoutIdentity(t.Context(), dirtyCloneDir, dirtyCloneDir, "prj_retire_dirty", repo); err != nil {
			t.Fatalf("WriteCheckoutIdentity() error = %v", err)
		}

		var stagedPath string
		sentinelPath := ""
		crashCtx := WithProcessSource(t.Context(), noProcs)
		crashCtx = context.WithValue(crashCtx, retireAfterRenameHookKey{}, func(path string) error {
			stagedPath = path
			sentinelPath = filepath.Join(path, "checkout", "post-rename-sentinel.txt")
			if err := os.WriteFile(sentinelPath, []byte("keep-after-crash\n"), 0o600); err != nil {
				return err
			}
			return context.Canceled
		})

		_, err = sweepTestProjectCheckouts(crashCtx, Request{
			Now: time.Now().UTC(),
			ProjectCheckouts: &ProjectCheckoutRetention{
				WorkspaceRoot: subWorkspaceRoot,
			},
		}, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("interrupted dirty sweep error = %v, want context.Canceled", err)
		}
		if stagedPath == "" || sentinelPath == "" {
			t.Fatal("expected retireAfterRenameHook to record staged path and write sentinel")
		}

		report, err := sweepTestProjectCheckouts(WithProcessSource(t.Context(), noProcs), Request{
			Now: time.Now().UTC(),
			ProjectCheckouts: &ProjectCheckoutRetention{
				WorkspaceRoot: subWorkspaceRoot,
				Budget:        20,
			},
		}, nil)
		if err != nil {
			t.Fatalf("restart sweep error = %v", err)
		}
		if report.Clones.Count != 0 {
			t.Fatalf("restart sweep unexpectedly reclaimed dirty post-rename checkout: %+v", report.Clones)
		}
		raw, err := os.ReadFile(sentinelPath)
		if err != nil || string(raw) != "keep-after-crash\n" {
			t.Fatalf("post-rename sentinel did not survive restart: %q, %v", raw, err)
		}

		if err := os.Remove(sentinelPath); err != nil {
			t.Fatalf("remove sentinel: %v", err)
		}
		report, err = sweepTestProjectCheckouts(WithProcessSource(t.Context(), noProcs), Request{
			Now: time.Now().UTC(),
			ProjectCheckouts: &ProjectCheckoutRetention{
				WorkspaceRoot: subWorkspaceRoot,
			},
		}, nil)
		if err != nil {
			t.Fatalf("second restart sweep error = %v", err)
		}
		if report.Clones.Count != 1 || report.Clones.Bytes <= 0 {
			t.Fatalf("second restart sweep clones = %+v, want 1 reclaimed with bytes > 0", report.Clones)
		}
		if _, err := os.Lstat(stagedPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("cleaned post-rename staging still exists: %v", err)
		}
	})

	t.Run("preserves dirty post-rename checkout during normal retirement", func(t *testing.T) {
		t.Parallel()
		subBase, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		subOrigin := filepath.Join(subBase, "origin")
		if err := os.MkdirAll(subOrigin, 0o700); err != nil {
			t.Fatal(err)
		}
		runGit(subOrigin, "init", "-q")
		if err := os.WriteFile(filepath.Join(subOrigin, "README.md"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(subOrigin, "add", "README.md")
		runGit(subOrigin, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "initial")

		subWorkspaceRoot := filepath.Join(subBase, "workspaces")
		if err := os.MkdirAll(subWorkspaceRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		dirtyCloneDir := filepath.Join(subWorkspaceRoot, "prj_retire_dirty_normal")
		runGit(subBase, "clone", "-q", subOrigin, dirtyCloneDir)
		runGit(dirtyCloneDir, "remote", "set-url", "origin", cloneURL)
		if err := WriteCheckoutIdentity(t.Context(), dirtyCloneDir, dirtyCloneDir, "prj_retire_dirty_normal", repo); err != nil {
			t.Fatalf("WriteCheckoutIdentity() error = %v", err)
		}

		hookFired := false
		normalCtx := WithProcessSource(t.Context(), noProcs)
		normalCtx = context.WithValue(normalCtx, retireAfterRenameHookKey{}, func(path string) error {
			hookFired = true
			return os.WriteFile(filepath.Join(path, "checkout", "post-rename-normal-sentinel.txt"), []byte("keep-normal-retire\n"), 0o600)
		})

		report, err := sweepTestProjectCheckouts(normalCtx, Request{
			Now: time.Now().UTC(),
			ProjectCheckouts: &ProjectCheckoutRetention{
				WorkspaceRoot: subWorkspaceRoot,
			},
		}, nil)
		if err != nil {
			t.Fatalf("normal retirement sweep error = %v", err)
		}
		if !hookFired {
			t.Fatal("expected retireAfterRenameHook to run")
		}
		if report.Clones.Count != 0 {
			t.Fatalf("normal retirement sweep unexpectedly deleted dirty post-rename checkout: %+v", report.Clones)
		}
		sentinelPath := filepath.Join(dirtyCloneDir, "post-rename-normal-sentinel.txt")
		raw, err := os.ReadFile(sentinelPath)
		if err != nil || string(raw) != "keep-normal-retire\n" {
			t.Fatalf("post-rename sentinel did not survive normal retirement: %q, %v", raw, err)
		}

		if err := os.Remove(sentinelPath); err != nil {
			t.Fatalf("remove sentinel: %v", err)
		}
		report, err = sweepTestProjectCheckouts(WithProcessSource(t.Context(), noProcs), Request{
			Now: time.Now().UTC(),
			ProjectCheckouts: &ProjectCheckoutRetention{
				WorkspaceRoot: subWorkspaceRoot,
			},
		}, nil)
		if err != nil {
			t.Fatalf("clean retirement sweep error = %v", err)
		}
		if report.Clones.Count != 1 || report.Clones.Bytes <= 0 {
			t.Fatalf("clean retirement sweep clones = %+v, want 1 reclaimed with bytes > 0", report.Clones)
		}
		if _, err := os.Lstat(dirtyCloneDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("clean clone still exists after retirement: %v", err)
		}
	})

	t.Run("preserves interrupted retirement when project or workdir is reassigned before restart", func(t *testing.T) {
		t.Parallel()
		subBase, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		subOrigin := filepath.Join(subBase, "origin")
		if err := os.MkdirAll(subOrigin, 0o700); err != nil {
			t.Fatal(err)
		}
		runGit(subOrigin, "init", "-q")
		if err := os.WriteFile(filepath.Join(subOrigin, "README.md"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(subOrigin, "add", "README.md")
		runGit(subOrigin, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "initial")

		subWorkspaceRoot := filepath.Join(subBase, "workspaces")
		if err := os.MkdirAll(subWorkspaceRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		reassignedCloneDir := filepath.Join(subWorkspaceRoot, "prj_retire_reassigned")
		runGit(subBase, "clone", "-q", subOrigin, reassignedCloneDir)
		runGit(reassignedCloneDir, "remote", "set-url", "origin", cloneURL)
		if err := WriteCheckoutIdentity(t.Context(), reassignedCloneDir, reassignedCloneDir, "prj_retire_reassigned", repo); err != nil {
			t.Fatalf("WriteCheckoutIdentity() error = %v", err)
		}

		var stagedPath string
		crashCtx := WithProcessSource(t.Context(), noProcs)
		crashCtx = context.WithValue(crashCtx, retireAfterRenameHookKey{}, func(path string) error {
			stagedPath = path
			return context.Canceled
		})
		_, err = sweepTestProjectCheckouts(crashCtx, Request{
			Now: time.Now().UTC(),
			ProjectCheckouts: &ProjectCheckoutRetention{
				WorkspaceRoot: subWorkspaceRoot,
			},
		}, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("interrupted retirement sweep error = %v, want context.Canceled", err)
		}
		if stagedPath == "" {
			t.Fatal("expected retireAfterRenameHook to record staged path")
		}

		report, err := sweepTestProjectCheckouts(WithProcessSource(t.Context(), noProcs), Request{
			Now: time.Now().UTC(),
			ProjectCheckouts: &ProjectCheckoutRetention{
				WorkspaceRoot:    subWorkspaceRoot,
				ActiveProjectIDs: map[string]struct{}{"prj_retire_reassigned": {}},
			},
		}, nil)
		if err != nil {
			t.Fatalf("restart sweep with reassigned project error = %v", err)
		}
		if report.Clones.Count != 0 {
			t.Fatalf("restart sweep deleted reassigned project retirement payload: %+v", report.Clones)
		}
		if _, err := os.Stat(filepath.Join(stagedPath, "checkout", ".git")); err != nil {
			t.Fatalf("reassigned project retirement payload did not survive restart: %v", err)
		}

		report, err = sweepTestProjectCheckouts(WithProcessSource(t.Context(), noProcs), Request{
			Now: time.Now().UTC(),
			ProjectCheckouts: &ProjectCheckoutRetention{
				WorkspaceRoot:  subWorkspaceRoot,
				ActiveWorkdirs: map[string]struct{}{reassignedCloneDir: {}},
			},
		}, nil)
		if err != nil {
			t.Fatalf("restart sweep with active recorded workdir error = %v", err)
		}
		if report.Clones.Count != 0 {
			t.Fatalf("restart sweep deleted active recorded workdir retirement payload: %+v", report.Clones)
		}
		if _, err := os.Stat(filepath.Join(stagedPath, "checkout", ".git")); err != nil {
			t.Fatalf("active recorded workdir retirement payload did not survive restart: %v", err)
		}

		report, err = sweepTestProjectCheckouts(WithProcessSource(t.Context(), noProcs), Request{
			Now: time.Now().UTC(),
			ProjectCheckouts: &ProjectCheckoutRetention{
				WorkspaceRoot: subWorkspaceRoot,
			},
		}, nil)
		if err != nil {
			t.Fatalf("detach sweep error = %v", err)
		}
		if report.Clones.Count != 1 || report.Clones.Bytes <= 0 {
			t.Fatalf("detach sweep clones = %+v, want 1 reclaimed with bytes > 0", report.Clones)
		}
		if _, err := os.Lstat(stagedPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("detached retirement wrapper still exists: %v", err)
		}
	})

	t.Run("preserves sibling file added beside checkout during normal retirement", func(t *testing.T) {
		t.Parallel()
		subBase, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		subOrigin := filepath.Join(subBase, "origin")
		if err := os.MkdirAll(subOrigin, 0o700); err != nil {
			t.Fatal(err)
		}
		runGit(subOrigin, "init", "-q")
		if err := os.WriteFile(filepath.Join(subOrigin, "README.md"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(subOrigin, "add", "README.md")
		runGit(subOrigin, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "initial")

		subWorkspaceRoot := filepath.Join(subBase, "workspaces")
		if err := os.MkdirAll(subWorkspaceRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		siblingCloneDir := filepath.Join(subWorkspaceRoot, "prj_retire_sibling")
		runGit(subBase, "clone", "-q", subOrigin, siblingCloneDir)
		runGit(siblingCloneDir, "remote", "set-url", "origin", cloneURL)
		if err := WriteCheckoutIdentity(t.Context(), siblingCloneDir, siblingCloneDir, "prj_retire_sibling", repo); err != nil {
			t.Fatalf("WriteCheckoutIdentity() error = %v", err)
		}

		siblingContent := strings.Repeat("preserve-sibling-file\n", 12000)
		var stagedPath string
		var siblingPath string
		normalCtx := WithProcessSource(t.Context(), noProcs)
		normalCtx = context.WithValue(normalCtx, retireAfterRenameHookKey{}, func(path string) error {
			stagedPath = path
			siblingPath = filepath.Join(path, "sibling.txt")
			return os.WriteFile(siblingPath, []byte(siblingContent), 0o600)
		})

		report, err := sweepTestProjectCheckouts(normalCtx, Request{
			Now: time.Now().UTC(),
			ProjectCheckouts: &ProjectCheckoutRetention{
				WorkspaceRoot: subWorkspaceRoot,
			},
		}, nil)
		if err != nil {
			t.Fatalf("normal retirement sweep with sibling file error = %v", err)
		}
		if stagedPath == "" || siblingPath == "" {
			t.Fatal("expected retireAfterRenameHook to write sibling file")
		}
		if report.Clones.Count != 1 || report.Clones.Bytes <= 0 {
			t.Fatalf("normal retirement sweep clones = %+v, want 1 reclaimed with bytes > 0", report.Clones)
		}
		if report.Clones.Bytes >= int64(len(siblingContent)) {
			t.Fatalf("reclaimed bytes %d unexpectedly included sibling file size %d", report.Clones.Bytes, len(siblingContent))
		}
		if _, err := os.Lstat(filepath.Join(stagedPath, "checkout")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("retired checkout payload still exists: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(stagedPath, CheckoutIdentityFile)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("retired checkout marker still exists: %v", err)
		}
		raw, err := os.ReadFile(siblingPath)
		if err != nil || string(raw) != siblingContent {
			t.Fatalf("sibling file did not survive normal retirement: len=%d, err=%v", len(raw), err)
		}

		followUp, err := sweepTestProjectCheckouts(WithProcessSource(t.Context(), noProcs), Request{
			Now: time.Now().UTC(),
			ProjectCheckouts: &ProjectCheckoutRetention{
				WorkspaceRoot: subWorkspaceRoot,
			},
		}, nil)
		if err != nil {
			t.Fatalf("follow-up sweep error = %v", err)
		}
		if followUp.Clones.Count != 0 || followUp.Staging.Count != 0 {
			t.Fatalf("follow-up sweep unexpectedly reclaimed sibling wrapper: %+v", followUp)
		}
		raw, err = os.ReadFile(siblingPath)
		if err != nil || string(raw) != siblingContent {
			t.Fatalf("sibling file did not survive follow-up sweep: len=%d, err=%v", len(raw), err)
		}
	})

	t.Run("preserves borrowed replacement swapped during staging process scan", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name     string
			dirName  string
			isRetire bool
		}{
			{name: "clone staging", dirName: CheckoutStagingPrefix + "swap-clone", isRetire: false},
			{name: "retire staging", dirName: checkoutRetirePrefix + "swap-retire", isRetire: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				subBase, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				subOrigin := filepath.Join(subBase, "origin")
				if err := os.MkdirAll(subOrigin, 0o700); err != nil {
					t.Fatal(err)
				}
				runGit(subOrigin, "init", "-q")
				if err := os.WriteFile(filepath.Join(subOrigin, "README.md"), []byte("hello\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runGit(subOrigin, "add", "README.md")
				runGit(subOrigin, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "initial")

				subWorkspaceRoot := filepath.Join(subBase, "workspaces")
				if err := os.MkdirAll(subWorkspaceRoot, 0o700); err != nil {
					t.Fatal(err)
				}
				stagingDir := filepath.Join(subWorkspaceRoot, tc.dirName)
				stagedCheckout := filepath.Join(stagingDir, "checkout")
				if err := os.MkdirAll(stagedCheckout, 0o700); err != nil {
					t.Fatal(err)
				}
				targetWorkdir := filepath.Join(subWorkspaceRoot, "prj_staging_swap")
				if err := WriteCheckoutStagingIdentity(stagingDir, targetWorkdir, "prj_staging_swap", repo); err != nil {
					t.Fatalf("WriteCheckoutStagingIdentity() error = %v", err)
				}
				runGit(subBase, "clone", "-q", subOrigin, stagedCheckout)
				runGit(stagedCheckout, "remote", "set-url", "origin", cloneURL)
				if tc.isRetire {
					if err := WriteCheckoutIdentity(t.Context(), stagedCheckout, targetWorkdir, "prj_staging_swap", repo); err != nil {
						t.Fatalf("WriteCheckoutIdentity() error = %v", err)
					}
				}

				borrowedReplacement := filepath.Join(subBase, "borrowed-staging-replacement")
				runGit(subBase, "clone", "-q", subOrigin, borrowedReplacement)
				if err := os.WriteFile(filepath.Join(borrowedReplacement, "sentinel.txt"), []byte("borrowed-uncommitted\n"), 0o600); err != nil {
					t.Fatal(err)
				}

				swapped := false
				swapScanner := ProcessSource(func(_ context.Context, path string) ([]int, error) {
					if !swapped && canonicalCheckoutRetentionPath(path) == canonicalCheckoutRetentionPath(stagingDir) {
						swapped = true
						movedAside := filepath.Join(subBase, "moved-staging")
						if err := os.Rename(stagingDir, movedAside); err != nil {
							return nil, err
						}
						if err := os.Rename(borrowedReplacement, stagingDir); err != nil {
							return nil, err
						}
					}
					return nil, nil
				})

				report, err := sweepTestProjectCheckouts(WithProcessSource(t.Context(), swapScanner), Request{
					Now: time.Now().UTC(),
					ProjectCheckouts: &ProjectCheckoutRetention{
						WorkspaceRoot: subWorkspaceRoot,
					},
				}, nil)
				if err != nil {
					t.Fatalf("sweepTestProjectCheckouts() error = %v", err)
				}
				if !swapped {
					t.Fatal("process scanner did not fire for staging directory")
				}
				if report.Staging.Count != 0 || report.Clones.Count != 0 {
					t.Fatalf("unexpected removals after staging swap: staging=%+v clones=%+v", report.Staging, report.Clones)
				}
				raw, err := os.ReadFile(filepath.Join(stagingDir, "sentinel.txt"))
				if err != nil || string(raw) != "borrowed-uncommitted\n" {
					t.Fatalf("borrowed replacement sentinel did not survive staging swap: %q, %v", raw, err)
				}
			})
		}
	})

	t.Run("preserves borrowed checkout child swapped inside clone staging", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			swapOnScan bool
			extraFile  bool
		}{
			{name: "child swapped before sweep", swapOnScan: false},
			{name: "child swapped during process scan", swapOnScan: true},
			{name: "unaccounted sibling file in staging root", extraFile: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				subBase, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				subOrigin := filepath.Join(subBase, "origin")
				if err := os.MkdirAll(subOrigin, 0o700); err != nil {
					t.Fatal(err)
				}
				runGit(subOrigin, "init", "-q")
				if err := os.WriteFile(filepath.Join(subOrigin, "README.md"), []byte("hello\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runGit(subOrigin, "add", "README.md")
				runGit(subOrigin, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "initial")

				subWorkspaceRoot := filepath.Join(subBase, "workspaces")
				if err := os.MkdirAll(subWorkspaceRoot, 0o700); err != nil {
					t.Fatal(err)
				}
				stagingDir := filepath.Join(subWorkspaceRoot, CheckoutStagingPrefix+"child-swap")
				stagedCheckout := filepath.Join(stagingDir, "checkout")
				if err := os.MkdirAll(stagedCheckout, 0o700); err != nil {
					t.Fatal(err)
				}
				targetWorkdir := filepath.Join(subWorkspaceRoot, "prj_child_swap")
				if err := WriteCheckoutStagingIdentity(stagingDir, targetWorkdir, "prj_child_swap", repo); err != nil {
					t.Fatalf("WriteCheckoutStagingIdentity() error = %v", err)
				}
				runGit(subBase, "clone", "-q", subOrigin, stagedCheckout)
				runGit(stagedCheckout, "remote", "set-url", "origin", cloneURL)

				borrowedChild := filepath.Join(subBase, "borrowed-child-checkout")
				runGit(subBase, "clone", "-q", subOrigin, borrowedChild)
				runGit(borrowedChild, "remote", "set-url", "origin", cloneURL)
				if err := os.WriteFile(filepath.Join(borrowedChild, "sentinel.txt"), []byte("borrowed-child-untracked\n"), 0o600); err != nil {
					t.Fatal(err)
				}

				if tc.extraFile {
					if err := os.WriteFile(filepath.Join(stagingDir, "unaccounted-sibling.txt"), []byte("keep-sibling\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				} else if !tc.swapOnScan {
					movedAside := filepath.Join(subBase, "moved-child")
					if err := os.Rename(stagedCheckout, movedAside); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(borrowedChild, stagedCheckout); err != nil {
						t.Fatal(err)
					}
				}

				swapped := false
				scanner := noProcs
				if tc.swapOnScan {
					scanner = ProcessSource(func(_ context.Context, path string) ([]int, error) {
						if !swapped && canonicalCheckoutRetentionPath(path) == canonicalCheckoutRetentionPath(stagingDir) {
							swapped = true
							movedAside := filepath.Join(subBase, "moved-child-scan")
							if err := os.Rename(stagedCheckout, movedAside); err != nil {
								return nil, err
							}
							if err := os.Rename(borrowedChild, stagedCheckout); err != nil {
								return nil, err
							}
						}
						return nil, nil
					})
				}

				report, err := sweepTestProjectCheckouts(WithProcessSource(t.Context(), scanner), Request{
					Now: time.Now().UTC(),
					ProjectCheckouts: &ProjectCheckoutRetention{
						WorkspaceRoot: subWorkspaceRoot,
					},
				}, nil)
				if err != nil {
					t.Fatalf("sweepTestProjectCheckouts() error = %v", err)
				}
				if tc.swapOnScan && !swapped {
					t.Fatal("process scanner did not fire for clone staging directory")
				}
				if report.Staging.Count != 0 || report.Clones.Count != 0 {
					t.Fatalf("unexpected removals: staging=%+v clones=%+v", report.Staging, report.Clones)
				}
				if tc.extraFile {
					raw, err := os.ReadFile(filepath.Join(stagingDir, "unaccounted-sibling.txt"))
					if err != nil || string(raw) != "keep-sibling\n" {
						t.Fatalf("unaccounted sibling did not survive: %q, %v", raw, err)
					}
				} else {
					raw, err := os.ReadFile(filepath.Join(stagedCheckout, "sentinel.txt"))
					if err != nil || string(raw) != "borrowed-child-untracked\n" {
						t.Fatalf("borrowed child sentinel did not survive: %q, %v", raw, err)
					}
				}
			})
		}
	})

	t.Run("preserves staging payload with unpublished commit or index-only edits leaving only .git", func(t *testing.T) {
		t.Parallel()
		subBase, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		subOrigin := filepath.Join(subBase, "origin")
		if err := os.MkdirAll(subOrigin, 0o700); err != nil {
			t.Fatal(err)
		}
		runGit(subOrigin, "init", "-q")
		if err := os.WriteFile(filepath.Join(subOrigin, "README.md"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(subOrigin, "add", "README.md")
		runGit(subOrigin, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "initial")

		subWorkspaceRoot := filepath.Join(subBase, "workspaces")
		if err := os.MkdirAll(subWorkspaceRoot, 0o700); err != nil {
			t.Fatal(err)
		}

		assertOnlyGitDir := func(t *testing.T, dir string) {
			t.Helper()
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 || entries[0].Name() != ".git" {
				t.Fatalf("expected only .git in %s, got %d entries", dir, len(entries))
			}
		}

		unpublishedStaging := filepath.Join(subWorkspaceRoot, CheckoutStagingPrefix+"unpublished-empty-worktree")
		unpublishedCheckout := filepath.Join(unpublishedStaging, "checkout")
		if err := os.MkdirAll(unpublishedCheckout, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := WriteCheckoutStagingIdentity(unpublishedStaging, filepath.Join(subWorkspaceRoot, "prj_unpublished"), "prj_unpublished", repo); err != nil {
			t.Fatalf("WriteCheckoutStagingIdentity(unpublished) error = %v", err)
		}
		runGit(subBase, "clone", "-q", subOrigin, unpublishedCheckout)
		runGit(unpublishedCheckout, "remote", "set-url", "origin", cloneURL)
		runGit(unpublishedCheckout, "rm", "-q", "README.md")
		runGit(unpublishedCheckout, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "delete last tracked file")
		assertOnlyGitDir(t, unpublishedCheckout)
		revCmd := exec.CommandContext(t.Context(), "git", "rev-parse", "HEAD")
		revCmd.Dir = unpublishedCheckout
		revOut, err := revCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git rev-parse HEAD: %v\n%s", err, revOut)
		}
		unpublishedSHA := strings.TrimSpace(string(revOut))

		unbornIndexStaging := filepath.Join(subWorkspaceRoot, CheckoutStagingPrefix+"unborn-index-only")
		unbornIndexCheckout := filepath.Join(unbornIndexStaging, "checkout")
		if err := os.MkdirAll(unbornIndexCheckout, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := WriteCheckoutStagingIdentity(unbornIndexStaging, filepath.Join(subWorkspaceRoot, "prj_unborn_index"), "prj_unborn_index", repo); err != nil {
			t.Fatalf("WriteCheckoutStagingIdentity(unbornIndex) error = %v", err)
		}
		runGit(unbornIndexCheckout, "init", "-q")
		if err := os.WriteFile(filepath.Join(unbornIndexCheckout, "staged.txt"), []byte("unborn-index-secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(unbornIndexCheckout, "add", "staged.txt")
		if err := os.Remove(filepath.Join(unbornIndexCheckout, "staged.txt")); err != nil {
			t.Fatal(err)
		}
		assertOnlyGitDir(t, unbornIndexCheckout)

		stagedEditStaging := filepath.Join(subWorkspaceRoot, CheckoutStagingPrefix+"staged-edit-index-only")
		stagedEditCheckout := filepath.Join(stagedEditStaging, "checkout")
		if err := os.MkdirAll(stagedEditCheckout, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := WriteCheckoutStagingIdentity(stagedEditStaging, filepath.Join(subWorkspaceRoot, "prj_staged_edit"), "prj_staged_edit", repo); err != nil {
			t.Fatalf("WriteCheckoutStagingIdentity(stagedEdit) error = %v", err)
		}
		runGit(subBase, "clone", "-q", subOrigin, stagedEditCheckout)
		runGit(stagedEditCheckout, "remote", "set-url", "origin", cloneURL)
		if err := os.WriteFile(filepath.Join(stagedEditCheckout, "README.md"), []byte("staged-index-only-edit\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(stagedEditCheckout, "add", "README.md")
		if err := os.Remove(filepath.Join(stagedEditCheckout, "README.md")); err != nil {
			t.Fatal(err)
		}
		assertOnlyGitDir(t, stagedEditCheckout)

		stagedDeleteStaging := filepath.Join(subWorkspaceRoot, CheckoutStagingPrefix+"staged-delete-index-only")
		stagedDeleteCheckout := filepath.Join(stagedDeleteStaging, "checkout")
		if err := os.MkdirAll(stagedDeleteCheckout, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := WriteCheckoutStagingIdentity(stagedDeleteStaging, filepath.Join(subWorkspaceRoot, "prj_staged_delete"), "prj_staged_delete", repo); err != nil {
			t.Fatalf("WriteCheckoutStagingIdentity(stagedDelete) error = %v", err)
		}
		runGit(subBase, "clone", "-q", subOrigin, stagedDeleteCheckout)
		runGit(stagedDeleteCheckout, "remote", "set-url", "origin", cloneURL)
		runGit(stagedDeleteCheckout, "rm", "-q", "README.md")
		assertOnlyGitDir(t, stagedDeleteCheckout)

		emptyInitStaging := filepath.Join(subWorkspaceRoot, CheckoutStagingPrefix+"interrupted-init")
		emptyInitCheckout := filepath.Join(emptyInitStaging, "checkout")
		if err := os.MkdirAll(emptyInitCheckout, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := WriteCheckoutStagingIdentity(emptyInitStaging, filepath.Join(subWorkspaceRoot, "prj_empty_init"), "prj_empty_init", repo); err != nil {
			t.Fatalf("WriteCheckoutStagingIdentity(emptyInit) error = %v", err)
		}
		runGit(emptyInitCheckout, "init", "-q")

		conflictingOriginStaging := filepath.Join(subWorkspaceRoot, CheckoutStagingPrefix+"interrupted-conflicting-origin")
		conflictingOriginCheckout := filepath.Join(conflictingOriginStaging, "checkout")
		if err := os.MkdirAll(conflictingOriginCheckout, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := WriteCheckoutStagingIdentity(conflictingOriginStaging, filepath.Join(subWorkspaceRoot, "prj_conflicting_origin"), "prj_conflicting_origin", repo); err != nil {
			t.Fatalf("WriteCheckoutStagingIdentity(conflictingOrigin) error = %v", err)
		}
		runGit(conflictingOriginCheckout, "init", "-q")
		const conflictingOriginURL = "https://github.com/other-org/other-project.git"
		runGit(conflictingOriginCheckout, "remote", "add", "origin", conflictingOriginURL)
		assertOnlyGitDir(t, conflictingOriginCheckout)

		fetchedOnlyStaging := filepath.Join(subWorkspaceRoot, CheckoutStagingPrefix+"interrupted-fetch")
		fetchedOnlyCheckout := filepath.Join(fetchedOnlyStaging, "checkout")
		if err := os.MkdirAll(fetchedOnlyCheckout, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := WriteCheckoutStagingIdentity(fetchedOnlyStaging, filepath.Join(subWorkspaceRoot, "prj_fetched_only"), "prj_fetched_only", repo); err != nil {
			t.Fatalf("WriteCheckoutStagingIdentity(fetchedOnly) error = %v", err)
		}
		runGit(subBase, "clone", "--no-checkout", "-q", subOrigin, fetchedOnlyCheckout)
		runGit(fetchedOnlyCheckout, "remote", "set-url", "origin", cloneURL)
		runGit(fetchedOnlyCheckout, "config", "url."+subOrigin+".insteadOf", cloneURL)
		assertOnlyGitDir(t, fetchedOnlyCheckout)

		emptyGitDirStaging := filepath.Join(subWorkspaceRoot, CheckoutStagingPrefix+"interrupted-empty-git-dir")
		emptyGitDirCheckout := filepath.Join(emptyGitDirStaging, "checkout")
		if err := os.MkdirAll(filepath.Join(emptyGitDirCheckout, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := WriteCheckoutStagingIdentity(emptyGitDirStaging, filepath.Join(subWorkspaceRoot, "prj_empty_git_dir"), "prj_empty_git_dir", repo); err != nil {
			t.Fatalf("WriteCheckoutStagingIdentity(emptyGitDir) error = %v", err)
		}

		unaccountedGitDirStaging := filepath.Join(subWorkspaceRoot, CheckoutStagingPrefix+"interrupted-unaccounted-git-dir")
		unaccountedGitDirCheckout := filepath.Join(unaccountedGitDirStaging, "checkout")
		if err := os.MkdirAll(filepath.Join(unaccountedGitDirCheckout, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(unaccountedGitDirCheckout, ".git", "unaccounted.txt"), []byte("keep-unaccounted\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := WriteCheckoutStagingIdentity(unaccountedGitDirStaging, filepath.Join(subWorkspaceRoot, "prj_unaccounted_git_dir"), "prj_unaccounted_git_dir", repo); err != nil {
			t.Fatalf("WriteCheckoutStagingIdentity(unaccountedGitDir) error = %v", err)
		}

		unaccountedSiblingStaging := filepath.Join(subWorkspaceRoot, CheckoutStagingPrefix+"interrupted-empty-git-with-sibling")
		unaccountedSiblingCheckout := filepath.Join(unaccountedSiblingStaging, "checkout")
		if err := os.MkdirAll(filepath.Join(unaccountedSiblingCheckout, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(unaccountedSiblingCheckout, "unaccounted.txt"), []byte("keep-sibling\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := WriteCheckoutStagingIdentity(unaccountedSiblingStaging, filepath.Join(subWorkspaceRoot, "prj_unaccounted_sibling"), "prj_unaccounted_sibling", repo); err != nil {
			t.Fatalf("WriteCheckoutStagingIdentity(unaccountedSibling) error = %v", err)
		}

		report, err := sweepTestProjectCheckouts(WithProcessSource(t.Context(), noProcs), Request{
			Now: time.Now().UTC(),
			ProjectCheckouts: &ProjectCheckoutRetention{
				WorkspaceRoot: subWorkspaceRoot,
				Budget:        20,
			},
		}, nil)
		if err != nil {
			t.Fatalf("sweepTestProjectCheckouts() error = %v", err)
		}
		if report.Staging.Count != 3 || report.Clones.Count != 0 {
			t.Fatalf("unexpected removals: staging=%+v clones=%+v, want staging=3 clones=0", report.Staging, report.Clones)
		}
		if _, err := os.Lstat(emptyInitStaging); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("interrupted empty git init staging should be reclaimed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(conflictingOriginCheckout, ".git")); err != nil {
			t.Fatalf("interrupted staging with conflicting origin should be preserved: %v", err)
		}
		originCmd := exec.CommandContext(t.Context(), "git", "config", "--get", "remote.origin.url")
		originCmd.Dir = conflictingOriginCheckout
		originOut, err := originCmd.CombinedOutput()
		if err != nil || strings.TrimSpace(string(originOut)) != conflictingOriginURL {
			t.Fatalf("conflicting staging origin = %q, err=%v, want %q", strings.TrimSpace(string(originOut)), err, conflictingOriginURL)
		}
		if _, err := os.Lstat(fetchedOnlyStaging); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("interrupted no-checkout clone staging should be reclaimed: %v", err)
		}
		if _, err := os.Lstat(emptyGitDirStaging); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("interrupted empty .git dir staging should be reclaimed: %v", err)
		}
		if raw, err := os.ReadFile(filepath.Join(unaccountedGitDirCheckout, ".git", "unaccounted.txt")); err != nil || string(raw) != "keep-unaccounted\n" {
			t.Fatalf("unaccounted file inside uninitialized .git did not survive: %q, %v", raw, err)
		}
		if raw, err := os.ReadFile(filepath.Join(unaccountedSiblingCheckout, "unaccounted.txt")); err != nil || string(raw) != "keep-sibling\n" {
			t.Fatalf("unaccounted sibling next to empty .git did not survive: %q, %v", raw, err)
		}

		showCmd := exec.CommandContext(t.Context(), "git", "show", "-s", "--format=%s", unpublishedSHA)
		showCmd.Dir = unpublishedCheckout
		showOut, err := showCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("unpublished commit %s is not readable after sweep: %v\n%s", unpublishedSHA, err, showOut)
		}
		if got := strings.TrimSpace(string(showOut)); got != "delete last tracked file" {
			t.Fatalf("unpublished commit subject = %q, want %q", got, "delete last tracked file")
		}

		unbornShow := exec.CommandContext(t.Context(), "git", "show", ":staged.txt")
		unbornShow.Dir = unbornIndexCheckout
		unbornOut, err := unbornShow.CombinedOutput()
		if err != nil {
			t.Fatalf("unborn staged blob is not readable after sweep: %v\n%s", err, unbornOut)
		}
		if string(unbornOut) != "unborn-index-secret\n" {
			t.Fatalf("unborn staged blob = %q, want %q", string(unbornOut), "unborn-index-secret\n")
		}

		editShow := exec.CommandContext(t.Context(), "git", "show", ":README.md")
		editShow.Dir = stagedEditCheckout
		editOut, err := editShow.CombinedOutput()
		if err != nil {
			t.Fatalf("staged index edit is not readable after sweep: %v\n%s", err, editOut)
		}
		if string(editOut) != "staged-index-only-edit\n" {
			t.Fatalf("staged index edit = %q, want %q", string(editOut), "staged-index-only-edit\n")
		}

		deleteDiff := exec.CommandContext(t.Context(), "git", "diff", "--cached", "--name-status", "HEAD")
		deleteDiff.Dir = stagedDeleteCheckout
		deleteOut, err := deleteDiff.CombinedOutput()
		if err != nil {
			t.Fatalf("staged deletion check failed after sweep: %v\n%s", err, deleteOut)
		}
		if got := strings.TrimSpace(string(deleteOut)); got != "D\tREADME.md" {
			t.Fatalf("staged deletion diff = %q, want %q", got, "D\tREADME.md")
		}
	})

	t.Run("resumes retirement interrupted during recursive removal while preserving replacement payload", func(t *testing.T) {
		t.Parallel()
		subBase, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		subOrigin := filepath.Join(subBase, "origin")
		if err := os.MkdirAll(subOrigin, 0o700); err != nil {
			t.Fatal(err)
		}
		runGit(subOrigin, "init", "-q")
		if err := os.WriteFile(filepath.Join(subOrigin, "README.md"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(subOrigin, "add", "README.md")
		runGit(subOrigin, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "initial")

		subWorkspaceRoot := filepath.Join(subBase, "workspaces")
		if err := os.MkdirAll(subWorkspaceRoot, 0o700); err != nil {
			t.Fatal(err)
		}

		provisionClone := func(projectID string) string {
			t.Helper()
			dir := filepath.Join(subWorkspaceRoot, projectID)
			runGit(subBase, "clone", "-q", subOrigin, dir)
			runGit(dir, "remote", "set-url", "origin", cloneURL)
			if err := WriteCheckoutIdentity(t.Context(), dir, dir, projectID, repo); err != nil {
				t.Fatalf("WriteCheckoutIdentity(%s) error = %v", projectID, err)
			}
			return dir
		}

		interruptDuringRemoval := func(projectID string, removeRel string, holdActive map[string]struct{}) string {
			t.Helper()
			provisionClone(projectID)
			var retiredPath string
			crashCtx := WithProcessSource(t.Context(), noProcs)
			crashCtx = context.WithValue(crashCtx, retireDuringRemovalHookKey{}, func(path string) error {
				retiredPath = path
				if removeRel != "" {
					if err := os.RemoveAll(filepath.Join(path, "checkout", removeRel)); err != nil {
						return err
					}
				}
				return context.Canceled
			})
			_, sweepErr := sweepTestProjectCheckouts(crashCtx, Request{
				Now: time.Now().UTC(),
				ProjectCheckouts: &ProjectCheckoutRetention{
					WorkspaceRoot:    subWorkspaceRoot,
					ActiveProjectIDs: holdActive,
				},
			}, nil)
			if !errors.Is(sweepErr, context.Canceled) {
				t.Fatalf("interrupted removal sweep(%s) error = %v, want context.Canceled", projectID, sweepErr)
			}
			if retiredPath == "" {
				t.Fatalf("expected retireDuringRemovalHook to capture path for %s", projectID)
			}
			if _, err := os.Stat(filepath.Join(retiredPath, "checkout", "README.md")); err != nil {
				t.Fatalf("expected remaining payload file in %s after mid-removal interrupt: %v", retiredPath, err)
			}
			return retiredPath
		}

		markerDeletedRetire := interruptDuringRemoval("prj_mid_removal_marker", filepath.Join(".git", CheckoutIdentityFile), nil)
		gitDeletedRetire := interruptDuringRemoval("prj_mid_removal_git", ".git", map[string]struct{}{
			"prj_mid_removal_marker": {},
		})
		replacedRetire := interruptDuringRemoval("prj_mid_removal_replaced", ".git", map[string]struct{}{
			"prj_mid_removal_marker": {},
			"prj_mid_removal_git":    {},
		})
		sentinelAddedRetire := interruptDuringRemoval("prj_mid_removal_sentinel", "", map[string]struct{}{
			"prj_mid_removal_marker":   {},
			"prj_mid_removal_git":      {},
			"prj_mid_removal_replaced": {},
		})
		editedAfterStopRetire := interruptDuringRemoval("prj_mid_removal_edited", "", map[string]struct{}{
			"prj_mid_removal_marker":   {},
			"prj_mid_removal_git":      {},
			"prj_mid_removal_replaced": {},
			"prj_mid_removal_sentinel": {},
		})

		replacementDir := filepath.Join(subBase, "replacement-payload")
		if err := os.MkdirAll(replacementDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(replacementDir, "replacement-keep.txt"), []byte("do-not-delete\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(filepath.Join(replacedRetire, "checkout")); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(replacementDir, filepath.Join(replacedRetire, "checkout")); err != nil {
			t.Fatal(err)
		}

		postStopSentinel := filepath.Join(sentinelAddedRetire, "checkout", "post-stop-sentinel.txt")
		if err := os.WriteFile(postStopSentinel, []byte("keep-after-committed-stop\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		editedReadme := filepath.Join(editedAfterStopRetire, "checkout", "README.md")
		if err := os.WriteFile(editedReadme, []byte("edited-after-committed-stop\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		report, err := sweepTestProjectCheckouts(WithProcessSource(t.Context(), noProcs), Request{
			Now: time.Now().UTC(),
			ProjectCheckouts: &ProjectCheckoutRetention{
				WorkspaceRoot: subWorkspaceRoot,
				Budget:        20,
			},
		}, nil)
		if err != nil {
			t.Fatalf("restart sweep error = %v", err)
		}
		if report.Clones.Count != 2 || report.Clones.Bytes <= 0 {
			t.Fatalf("restart sweep clones = %+v, want count=2 and bytes>0", report.Clones)
		}
		if _, err := os.Lstat(markerDeletedRetire); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("retire directory interrupted after inner marker deletion still exists: %v", err)
		}
		if _, err := os.Lstat(gitDeletedRetire); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("retire directory interrupted after .git deletion still exists: %v", err)
		}
		if raw, err := os.ReadFile(filepath.Join(replacedRetire, "checkout", "replacement-keep.txt")); err != nil || string(raw) != "do-not-delete\n" {
			t.Fatalf("replacement payload inside interrupted retire wrapper did not survive: %q, %v", raw, err)
		}
		if raw, err := os.ReadFile(postStopSentinel); err != nil || string(raw) != "keep-after-committed-stop\n" {
			t.Fatalf("sentinel added after committed stop did not survive: %q, %v", raw, err)
		}
		if raw, err := os.ReadFile(editedReadme); err != nil || string(raw) != "edited-after-committed-stop\n" {
			t.Fatalf("tracked file edited after committed stop did not survive: %q, %v", raw, err)
		}
	})

	t.Run("publishes removal commit marker atomically and recovers with either marker version", func(t *testing.T) {
		t.Parallel()
		subBase, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		subOrigin := filepath.Join(subBase, "origin")
		if err := os.MkdirAll(subOrigin, 0o700); err != nil {
			t.Fatal(err)
		}
		runGit(subOrigin, "init", "-q")
		if err := os.WriteFile(filepath.Join(subOrigin, "README.md"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(subOrigin, "add", "README.md")
		runGit(subOrigin, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "initial")

		subWorkspaceRoot := filepath.Join(subBase, "workspaces")
		if err := os.MkdirAll(subWorkspaceRoot, 0o700); err != nil {
			t.Fatal(err)
		}

		provisionClone := func(projectID string) string {
			t.Helper()
			dir := filepath.Join(subWorkspaceRoot, projectID)
			runGit(subBase, "clone", "-q", subOrigin, dir)
			runGit(dir, "remote", "set-url", "origin", cloneURL)
			if err := WriteCheckoutIdentity(t.Context(), dir, dir, projectID, repo); err != nil {
				t.Fatalf("WriteCheckoutIdentity(%s) error = %v", projectID, err)
			}
			return dir
		}

		provisionClone("prj_atomic_before_rename")
		var beforeRenameRetire string
		beforeRenameCtx := WithProcessSource(t.Context(), noProcs)
		beforeRenameCtx = context.WithValue(beforeRenameCtx, retireAfterRenameHookKey{}, func(path string) error {
			beforeRenameRetire = path
			return nil
		})
		beforeRenameCtx = context.WithValue(beforeRenameCtx, commitIdentityBeforeRenameHookKey{}, func(tmpRel string) error {
			if err := os.WriteFile(filepath.Join(beforeRenameRetire, tmpRel), []byte("{\"truncated\":"), 0o600); err != nil {
				return err
			}
			return context.Canceled
		})
		_, sweepErr := sweepTestProjectCheckouts(beforeRenameCtx, Request{
			Now: time.Now().UTC(),
			ProjectCheckouts: &ProjectCheckoutRetention{
				WorkspaceRoot: subWorkspaceRoot,
			},
		}, nil)
		if !errors.Is(sweepErr, context.Canceled) {
			t.Fatalf("before-rename interrupted sweep error = %v, want context.Canceled", sweepErr)
		}
		if beforeRenameRetire == "" {
			t.Fatal("expected retireAfterRenameHook to capture before-rename path")
		}
		rawOldMarker, err := os.ReadFile(filepath.Join(beforeRenameRetire, CheckoutIdentityFile))
		if err != nil {
			t.Fatalf("read pre-commit marker after interrupted atomic write: %v", err)
		}
		var oldMarker CheckoutIdentity
		if err := json.Unmarshal(rawOldMarker, &oldMarker); err != nil {
			t.Fatalf("pre-commit marker corrupted during atomic write: %v", err)
		}
		if oldMarker.RemovalCommitted {
			t.Fatalf("pre-commit marker unexpectedly has RemovalCommitted=true")
		}

		provisionClone("prj_atomic_after_rename")
		var afterRenameRetire string
		afterRenameCtx := WithProcessSource(t.Context(), noProcs)
		afterRenameCtx = context.WithValue(afterRenameCtx, retireDuringRemovalHookKey{}, func(path string) error {
			afterRenameRetire = path
			if err := os.RemoveAll(filepath.Join(path, "checkout", ".git")); err != nil {
				return err
			}
			return context.Canceled
		})
		_, sweepErr = sweepTestProjectCheckouts(afterRenameCtx, Request{
			Now: time.Now().UTC(),
			ProjectCheckouts: &ProjectCheckoutRetention{
				WorkspaceRoot:    subWorkspaceRoot,
				ActiveProjectIDs: map[string]struct{}{"prj_atomic_before_rename": {}},
			},
		}, nil)
		if !errors.Is(sweepErr, context.Canceled) {
			t.Fatalf("after-rename interrupted sweep error = %v, want context.Canceled", sweepErr)
		}
		if afterRenameRetire == "" {
			t.Fatal("expected retireDuringRemovalHook to capture after-rename path")
		}
		rawNewMarker, err := os.ReadFile(filepath.Join(afterRenameRetire, CheckoutIdentityFile))
		if err != nil {
			t.Fatalf("read committed marker after atomic rename: %v", err)
		}
		var newMarker CheckoutIdentity
		if err := json.Unmarshal(rawNewMarker, &newMarker); err != nil {
			t.Fatalf("committed marker corrupted after atomic rename: %v", err)
		}
		if !newMarker.RemovalCommitted || newMarker.RemovalManifest == nil {
			t.Fatalf("committed marker missing RemovalCommitted/RemovalManifest: %+v", newMarker)
		}

		report, err := sweepTestProjectCheckouts(WithProcessSource(t.Context(), noProcs), Request{
			Now: time.Now().UTC(),
			ProjectCheckouts: &ProjectCheckoutRetention{
				WorkspaceRoot: subWorkspaceRoot,
				Budget:        20,
			},
		}, nil)
		if err != nil {
			t.Fatalf("restart sweep error = %v", err)
		}
		if report.Clones.Count != 2 || report.Clones.Bytes <= 0 {
			t.Fatalf("restart sweep clones = %+v, want count=2 and bytes>0", report.Clones)
		}
		if _, err := os.Lstat(beforeRenameRetire); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("before-rename retire wrapper still exists after restart: %v", err)
		}
		if _, err := os.Lstat(afterRenameRetire); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("after-rename retire wrapper still exists after restart: %v", err)
		}
	})

	t.Run("resumes ordinary clone staging interrupted during recursive removal while preserving unexpected contents", func(t *testing.T) {
		t.Parallel()
		subBase, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		subOrigin := filepath.Join(subBase, "origin")
		if err := os.MkdirAll(subOrigin, 0o700); err != nil {
			t.Fatal(err)
		}
		runGit(subOrigin, "init", "-q")
		if err := os.WriteFile(filepath.Join(subOrigin, "README.md"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(subOrigin, "add", "README.md")
		runGit(subOrigin, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "initial")

		subWorkspaceRoot := filepath.Join(subBase, "workspaces")
		if err := os.MkdirAll(subWorkspaceRoot, 0o700); err != nil {
			t.Fatal(err)
		}

		interruptOrdinaryStaging := func(suffix, projectID string, holdActiveWorkdirs map[string]struct{}) string {
			t.Helper()
			stagingDir := filepath.Join(subWorkspaceRoot, CheckoutStagingPrefix+suffix)
			stagedCheckout := filepath.Join(stagingDir, "checkout")
			if err := os.MkdirAll(stagedCheckout, 0o700); err != nil {
				t.Fatal(err)
			}
			targetWorkdir := filepath.Join(subWorkspaceRoot, projectID)
			if err := WriteCheckoutStagingIdentity(stagingDir, targetWorkdir, projectID, repo); err != nil {
				t.Fatalf("WriteCheckoutStagingIdentity(%s) error = %v", suffix, err)
			}
			runGit(subBase, "clone", "-q", subOrigin, stagedCheckout)
			runGit(stagedCheckout, "remote", "set-url", "origin", cloneURL)
			runGit(stagedCheckout, "config", "url."+subOrigin+".insteadOf", cloneURL)

			var capturedPath string
			crashCtx := WithProcessSource(t.Context(), noProcs)
			crashCtx = context.WithValue(crashCtx, retireDuringRemovalHookKey{}, func(path string) error {
				capturedPath = path
				if err := os.RemoveAll(filepath.Join(path, "checkout", ".git")); err != nil {
					return err
				}
				return context.Canceled
			})
			_, sweepErr := sweepTestProjectCheckouts(crashCtx, Request{
				Now: time.Now().UTC(),
				ProjectCheckouts: &ProjectCheckoutRetention{
					WorkspaceRoot:  subWorkspaceRoot,
					ActiveWorkdirs: holdActiveWorkdirs,
				},
			}, nil)
			if !errors.Is(sweepErr, context.Canceled) {
				t.Fatalf("interrupted ordinary staging sweep(%s) error = %v, want context.Canceled", suffix, sweepErr)
			}
			if capturedPath == "" {
				t.Fatalf("expected removal hook to capture ordinary staging path for %s", suffix)
			}
			if _, err := os.Stat(filepath.Join(capturedPath, "checkout", ".git")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected .git removed during interrupted ordinary staging %s: %v", suffix, err)
			}
			if _, err := os.Stat(filepath.Join(capturedPath, "checkout", "README.md")); err != nil {
				t.Fatalf("expected tracked README.md to remain in %s after interrupt: %v", suffix, err)
			}
			return capturedPath
		}

		accountedStaging := interruptOrdinaryStaging("ordinary-accounted", "prj_ordinary_accounted", nil)
		unexpectedFileStaging := interruptOrdinaryStaging("ordinary-unexpected", "prj_ordinary_unexpected", map[string]struct{}{
			accountedStaging: {},
		})
		modifiedRemnantStaging := interruptOrdinaryStaging("ordinary-modified", "prj_ordinary_modified", map[string]struct{}{
			accountedStaging:      {},
			unexpectedFileStaging: {},
		})

		unexpectedPath := filepath.Join(unexpectedFileStaging, "checkout", "unexpected-after-stop.txt")
		if err := os.WriteFile(unexpectedPath, []byte("keep-unexpected-staging\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		modifiedReadmePath := filepath.Join(modifiedRemnantStaging, "checkout", "README.md")
		if err := os.WriteFile(modifiedReadmePath, []byte("edited-staging-remnant\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		report, err := sweepTestProjectCheckouts(WithProcessSource(t.Context(), noProcs), Request{
			Now: time.Now().UTC(),
			ProjectCheckouts: &ProjectCheckoutRetention{
				WorkspaceRoot: subWorkspaceRoot,
				Budget:        20,
			},
		}, nil)
		if err != nil {
			t.Fatalf("restart sweep for ordinary staging error = %v", err)
		}
		if report.Staging.Count != 1 || report.Staging.Bytes <= 0 {
			t.Fatalf("restart sweep staging = %+v, want count=1 and bytes>0", report.Staging)
		}
		if _, err := os.Lstat(accountedStaging); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("ordinary staging with accounted-for remnants still exists after restart: %v", err)
		}
		if raw, err := os.ReadFile(unexpectedPath); err != nil || string(raw) != "keep-unexpected-staging\n" {
			t.Fatalf("unexpected file in ordinary staging did not survive restart: %q, %v", raw, err)
		}
		if raw, err := os.ReadFile(modifiedReadmePath); err != nil || string(raw) != "edited-staging-remnant\n" {
			t.Fatalf("modified remnant in ordinary staging did not survive restart: %q, %v", raw, err)
		}
	})

	t.Run("preserves files added or edited after manifest commit when sweep continues", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name      string
			isStaging bool
			mutate    func(t *testing.T, checkoutDir string) (verifyPath, wantContent string)
		}{
			{
				name:      "detached clone sentinel added before removal",
				isStaging: false,
				mutate: func(t *testing.T, checkoutDir string) (string, string) {
					t.Helper()
					p := filepath.Join(checkoutDir, "post-commit-sentinel.txt")
					want := "keep-clone-sentinel\n"
					if err := os.WriteFile(p, []byte(want), 0o600); err != nil {
						t.Fatal(err)
					}
					return p, want
				},
			},
			{
				name:      "detached clone tracked file edited before removal",
				isStaging: false,
				mutate: func(t *testing.T, checkoutDir string) (string, string) {
					t.Helper()
					p := filepath.Join(checkoutDir, "README.md")
					want := "edited-clone-before-removal\n"
					if err := os.WriteFile(p, []byte(want), 0o600); err != nil {
						t.Fatal(err)
					}
					return p, want
				},
			},
			{
				name:      "interrupted staging sentinel added before removal",
				isStaging: true,
				mutate: func(t *testing.T, checkoutDir string) (string, string) {
					t.Helper()
					p := filepath.Join(checkoutDir, "post-commit-staging-sentinel.txt")
					want := "keep-staging-sentinel\n"
					if err := os.WriteFile(p, []byte(want), 0o600); err != nil {
						t.Fatal(err)
					}
					return p, want
				},
			},
			{
				name:      "interrupted staging tracked file edited before removal",
				isStaging: true,
				mutate: func(t *testing.T, checkoutDir string) (string, string) {
					t.Helper()
					p := filepath.Join(checkoutDir, "README.md")
					want := "edited-staging-before-removal\n"
					if err := os.WriteFile(p, []byte(want), 0o600); err != nil {
						t.Fatal(err)
					}
					return p, want
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				subBase, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				subOrigin := filepath.Join(subBase, "origin")
				if err := os.MkdirAll(subOrigin, 0o700); err != nil {
					t.Fatal(err)
				}
				runGit(subOrigin, "init", "-q")
				if err := os.WriteFile(filepath.Join(subOrigin, "README.md"), []byte("hello\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runGit(subOrigin, "add", "README.md")
				runGit(subOrigin, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "initial")

				subWorkspaceRoot := filepath.Join(subBase, "workspaces")
				if err := os.MkdirAll(subWorkspaceRoot, 0o700); err != nil {
					t.Fatal(err)
				}

				if tc.isStaging {
					stagingDir := filepath.Join(subWorkspaceRoot, CheckoutStagingPrefix+"post-commit")
					stagedCheckout := filepath.Join(stagingDir, "checkout")
					if err := os.MkdirAll(stagedCheckout, 0o700); err != nil {
						t.Fatal(err)
					}
					targetWorkdir := filepath.Join(subWorkspaceRoot, "prj_post_commit_staging")
					if err := WriteCheckoutStagingIdentity(stagingDir, targetWorkdir, "prj_post_commit_staging", repo); err != nil {
						t.Fatalf("WriteCheckoutStagingIdentity() error = %v", err)
					}
					runGit(subBase, "clone", "-q", subOrigin, stagedCheckout)
					runGit(stagedCheckout, "remote", "set-url", "origin", cloneURL)
					runGit(stagedCheckout, "config", "url."+subOrigin+".insteadOf", cloneURL)
				} else {
					cloneDir := filepath.Join(subWorkspaceRoot, "prj_post_commit_clone")
					runGit(subBase, "clone", "-q", subOrigin, cloneDir)
					runGit(cloneDir, "remote", "set-url", "origin", cloneURL)
					if err := WriteCheckoutIdentity(t.Context(), cloneDir, cloneDir, "prj_post_commit_clone", repo); err != nil {
						t.Fatalf("WriteCheckoutIdentity() error = %v", err)
					}
				}

				var verifyPath, wantContent string
				hookFired := false
				sweepCtx := WithProcessSource(t.Context(), noProcs)
				sweepCtx = context.WithValue(sweepCtx, retireDuringRemovalHookKey{}, func(path string) error {
					hookFired = true
					verifyPath, wantContent = tc.mutate(t, filepath.Join(path, "checkout"))
					return nil
				})

				report, err := sweepTestProjectCheckouts(sweepCtx, Request{
					Now: time.Now().UTC(),
					ProjectCheckouts: &ProjectCheckoutRetention{
						WorkspaceRoot: subWorkspaceRoot,
					},
				}, nil)
				if err != nil {
					t.Fatalf("sweepTestProjectCheckouts() error = %v", err)
				}
				if !hookFired {
					t.Fatal("expected retireDuringRemovalHook to fire")
				}
				if report.Clones.Count != 0 || report.Clones.Bytes != 0 || report.Staging.Count != 0 || report.Staging.Bytes != 0 {
					t.Fatalf("expected no reported reclamation when checkout changed after manifest commit, got clones=%+v staging=%+v", report.Clones, report.Staging)
				}
				if raw, err := os.ReadFile(verifyPath); err != nil || string(raw) != wantContent {
					t.Fatalf("post-commit work did not survive continuing sweep: %q, %v", raw, err)
				}

				followUp, err := sweepTestProjectCheckouts(WithProcessSource(t.Context(), noProcs), Request{
					Now: time.Now().UTC(),
					ProjectCheckouts: &ProjectCheckoutRetention{
						WorkspaceRoot: subWorkspaceRoot,
					},
				}, nil)
				if err != nil {
					t.Fatalf("follow-up sweepTestProjectCheckouts() error = %v", err)
				}
				if followUp.Clones.Count != 0 || followUp.Staging.Count != 0 {
					t.Fatalf("follow-up sweep unexpectedly reclaimed modified checkout: clones=%+v staging=%+v", followUp.Clones, followUp.Staging)
				}
				if raw, err := os.ReadFile(verifyPath); err != nil || string(raw) != wantContent {
					t.Fatalf("post-commit work did not survive follow-up sweep: %q, %v", raw, err)
				}
			})
		}
	})

	t.Run("observes origin tags outside shared locks and revalidates refs under lock", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name             string
			addLocalRaceTag  bool
			wantStagingCount int
		}{
			{
				name:             "origin-only tagged staging reclaims without holding shared locks",
				addLocalRaceTag:  false,
				wantStagingCount: 1,
			},
			{
				name:             "local tag created during unlocked remote lookup is preserved",
				addLocalRaceTag:  true,
				wantStagingCount: 0,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				subBase, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				subOrigin := filepath.Join(subBase, "origin")
				if err := os.MkdirAll(subOrigin, 0o700); err != nil {
					t.Fatal(err)
				}
				runGit(subOrigin, "init", "-q")
				if err := os.WriteFile(filepath.Join(subOrigin, "README.md"), []byte("hello\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runGit(subOrigin, "add", "README.md")
				runGit(subOrigin, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "initial")
				runGit(subOrigin, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "tag.gpgsign=false", "tag", "-a", "v1.0.0", "-m", "origin release", "HEAD")

				subWorkspaceRoot := filepath.Join(subBase, "workspaces")
				if err := os.MkdirAll(subWorkspaceRoot, 0o700); err != nil {
					t.Fatal(err)
				}
				stagingDir := filepath.Join(subWorkspaceRoot, CheckoutStagingPrefix+"tagged-origin")
				stagedCheckout := filepath.Join(stagingDir, "checkout")
				if err := os.MkdirAll(stagedCheckout, 0o700); err != nil {
					t.Fatal(err)
				}
				targetWorkdir := filepath.Join(subWorkspaceRoot, "prj_tagged_staging")
				if err := WriteCheckoutStagingIdentity(stagingDir, targetWorkdir, "prj_tagged_staging", ""); err != nil {
					t.Fatalf("WriteCheckoutStagingIdentity() error = %v", err)
				}
				runGit(subBase, "clone", "-q", subOrigin, stagedCheckout)

				canonicalRoot := canonicalCheckoutRetentionPath(subWorkspaceRoot)
				expectedGitDir := canonicalCheckoutRetentionPath(filepath.Join(stagedCheckout, ".git"))
				hookCalled := false
				var lockCheckErr error

				sweepCtx := WithProcessSource(t.Context(), noProcs)
				sweepCtx = context.WithValue(sweepCtx, originRemoteTagsHookKey{}, func(gitDir string) error {
					hookCalled = true
					state := checkoutRetentionStateFor(canonicalRoot)
					if !state.mu.TryLock() {
						lockCheckErr = errors.New("retention root mutex held during readOriginRemoteTags")
						return nil
					}
					state.mu.Unlock()

					canceledCtx, cancel := context.WithCancel(context.Background())
					cancel()
					release, acquireErr := sourcelock.For(expectedGitDir).Acquire(canceledCtx)
					if acquireErr != nil {
						lockCheckErr = fmt.Errorf("source common-dir lock held during readOriginRemoteTags: %w", acquireErr)
						return nil
					}
					release()

					if tc.addLocalRaceTag {
						runGit(filepath.Dir(gitDir), "tag", "local-race-tag", "HEAD")
					}
					return nil
				})

				report, err := sweepTestProjectCheckouts(sweepCtx, Request{
					Now: time.Now().UTC(),
					ProjectCheckouts: &ProjectCheckoutRetention{
						WorkspaceRoot: subWorkspaceRoot,
					},
				}, nil)
				if err != nil {
					t.Fatalf("sweepTestProjectCheckouts() error = %v", err)
				}
				if !hookCalled {
					t.Fatal("expected originRemoteTagsHook to fire")
				}
				if lockCheckErr != nil {
					t.Fatal(lockCheckErr)
				}
				if report.Staging.Count != tc.wantStagingCount {
					t.Fatalf("staging count = %d, want %d (report=%+v)", report.Staging.Count, tc.wantStagingCount, report.Staging)
				}
				if tc.addLocalRaceTag {
					cmd := exec.CommandContext(t.Context(), "git", "rev-parse", "--verify", "refs/tags/local-race-tag")
					cmd.Dir = stagedCheckout
					if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) == "" {
						t.Fatalf("local race tag did not survive: %v (%q)", err, strings.TrimSpace(string(out)))
					}
				} else {
					if _, err := os.Lstat(stagingDir); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("origin-only tagged staging directory still exists: %v", err)
					}
				}
			})
		}
	})

	t.Run("preserves work added or changed during final process scan", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			mode       string
			mutateFile string
			mutateData string
		}{
			{
				name:       "detached clone addition during final scan",
				mode:       "detached_clone",
				mutateFile: "late-sentinel.txt",
				mutateData: "preserve-late-addition\n",
			},
			{
				name:       "detached clone edit during final scan",
				mode:       "detached_clone",
				mutateFile: "README.md",
				mutateData: "edited-during-final-scan\n",
			},
			{
				name:       "interrupted clone staging addition during final scan",
				mode:       "clone_staging",
				mutateFile: "late-sentinel.txt",
				mutateData: "preserve-staging-addition\n",
			},
			{
				name:       "interrupted clone staging edit during final scan",
				mode:       "clone_staging",
				mutateFile: "README.md",
				mutateData: "edited-staging-during-scan\n",
			},
			{
				name:       "interrupted retire staging addition during final scan",
				mode:       "retire_staging",
				mutateFile: "late-sentinel.txt",
				mutateData: "preserve-retire-staging-addition\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				subBase, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				subOrigin := filepath.Join(subBase, "origin")
				if err := os.MkdirAll(subOrigin, 0o700); err != nil {
					t.Fatal(err)
				}
				runGit(subOrigin, "init", "-q")
				if err := os.WriteFile(filepath.Join(subOrigin, "README.md"), []byte("hello\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runGit(subOrigin, "add", "README.md")
				runGit(subOrigin, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "initial")

				subWorkspaceRoot := filepath.Join(subBase, "workspaces")
				if err := os.MkdirAll(subWorkspaceRoot, 0o700); err != nil {
					t.Fatal(err)
				}

				var expectedSurvivalDir string
				var targetScanMatch func(string) bool

				switch tc.mode {
				case "detached_clone":
					cloneDir := filepath.Join(subWorkspaceRoot, "prj_final_scan_race")
					runGit(subBase, "clone", "-q", subOrigin, cloneDir)
					runGit(cloneDir, "remote", "set-url", "origin", cloneURL)
					if err := WriteCheckoutIdentity(t.Context(), cloneDir, cloneDir, "prj_final_scan_race", repo); err != nil {
						t.Fatalf("WriteCheckoutIdentity() error = %v", err)
					}
					expectedSurvivalDir = cloneDir
					targetScanMatch = func(path string) bool {
						return filepath.Base(path) == "checkout" &&
							strings.HasPrefix(filepath.Base(filepath.Dir(path)), checkoutRetirePrefix)
					}
				case "clone_staging":
					stagingDir := filepath.Join(subWorkspaceRoot, CheckoutStagingPrefix+"final-scan-race")
					stagedCheckout := filepath.Join(stagingDir, "checkout")
					if err := os.MkdirAll(stagedCheckout, 0o700); err != nil {
						t.Fatal(err)
					}
					targetWorkdir := filepath.Join(subWorkspaceRoot, "prj_staging_scan_race")
					if err := WriteCheckoutStagingIdentity(stagingDir, targetWorkdir, "prj_staging_scan_race", repo); err != nil {
						t.Fatalf("WriteCheckoutStagingIdentity() error = %v", err)
					}
					runGit(subBase, "clone", "-q", subOrigin, stagedCheckout)
					runGit(stagedCheckout, "remote", "set-url", "origin", cloneURL)
					runGit(stagedCheckout, "config", "url."+subOrigin+".insteadOf", cloneURL)
					expectedSurvivalDir = stagedCheckout
					wantScanPath := canonicalCheckoutRetentionPath(stagedCheckout)
					targetScanMatch = func(path string) bool {
						return canonicalCheckoutRetentionPath(path) == wantScanPath
					}
				case "retire_staging":
					stagingDir := filepath.Join(subWorkspaceRoot, checkoutRetirePrefix+"final-scan-race")
					stagedCheckout := filepath.Join(stagingDir, "checkout")
					if err := os.MkdirAll(stagedCheckout, 0o700); err != nil {
						t.Fatal(err)
					}
					targetWorkdir := filepath.Join(subWorkspaceRoot, "prj_retire_scan_race")
					runGit(subBase, "clone", "-q", subOrigin, stagedCheckout)
					runGit(stagedCheckout, "remote", "set-url", "origin", cloneURL)
					if err := WriteCheckoutIdentity(t.Context(), stagedCheckout, targetWorkdir, "prj_retire_scan_race", repo); err != nil {
						t.Fatalf("WriteCheckoutIdentity() error = %v", err)
					}
					payloadID := checkoutPathIdentity(stagedCheckout)
					if err := WriteCheckoutStagingIdentityForPayload(stagingDir, targetWorkdir, "prj_retire_scan_race", repo, payloadID); err != nil {
						t.Fatalf("WriteCheckoutStagingIdentityForPayload() error = %v", err)
					}
					expectedSurvivalDir = stagedCheckout
					wantScanPath := canonicalCheckoutRetentionPath(stagedCheckout)
					targetScanMatch = func(path string) bool {
						return canonicalCheckoutRetentionPath(path) == wantScanPath
					}
				default:
					t.Fatalf("unknown mode %q", tc.mode)
				}

				mutated := false
				scanner := ProcessSource(func(_ context.Context, path string) ([]int, error) {
					if !mutated && targetScanMatch(path) {
						mutated = true
						if err := os.WriteFile(filepath.Join(path, tc.mutateFile), []byte(tc.mutateData), 0o600); err != nil {
							return nil, err
						}
					}
					return nil, nil
				})

				report, err := sweepTestProjectCheckouts(WithProcessSource(t.Context(), scanner), Request{
					Now: time.Now().UTC(),
					ProjectCheckouts: &ProjectCheckoutRetention{
						WorkspaceRoot: subWorkspaceRoot,
					},
				}, nil)
				if err != nil {
					t.Fatalf("sweepTestProjectCheckouts() error = %v", err)
				}
				if !mutated {
					t.Fatalf("final process scanner did not fire for %s", tc.mode)
				}
				if report.Clones.Count != 0 || report.Clones.Bytes != 0 || report.Staging.Count != 0 || report.Staging.Bytes != 0 {
					t.Fatalf("unexpected reclamation after late mutation: clones=%+v staging=%+v", report.Clones, report.Staging)
				}
				raw, err := os.ReadFile(filepath.Join(expectedSurvivalDir, tc.mutateFile))
				if err != nil || string(raw) != tc.mutateData {
					t.Fatalf("mutated file %s did not survive at %s: got %q, err=%v", tc.mutateFile, expectedSurvivalDir, string(raw), err)
				}
			})
		}
	})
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
	if err := WriteCheckoutIdentity(t.Context(), cloneDir, cloneDir, "prj_locked", repo); err != nil {
		t.Fatalf("WriteCheckoutIdentity() error = %v", err)
	}

	commonDir, release, err := acquireCheckoutCommonDirLock(t.Context(), cloneDir)
	if err != nil {
		t.Fatalf("acquireCheckoutCommonDirLock() error = %v", err)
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
		report, _ := sweepTestProjectCheckouts(ctx, Request{
			Now: time.Now().UTC(),
			ProjectCheckouts: &ProjectCheckoutRetention{
				WorkspaceRoot: workspaceRoot,
			},
		}, nil)
		sweepDone <- report
	}()

	lock := sourcelock.For(commonDir)
	testenv.WaitUntil(t, t.Context(), func() error {
		select {
		case report := <-sweepDone:
			t.Fatalf("sweep completed while common-dir lock was held: %+v", report)
		default:
		}
		if lock.Waiters() == 0 {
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
		if err := WriteCheckoutIdentity(t.Context(), ownedDir, ownedDir, "prj_swap", repo); err != nil {
			t.Fatalf("WriteCheckoutIdentity() error = %v", err)
		}

		borrowedReplacement := filepath.Join(subBase, "borrowed-replacement")
		runGit(t, subBase, "clone", "-q", subOrigin, borrowedReplacement)
		runGit(t, borrowedReplacement, "remote", "set-url", "origin", cloneURL)
		if err := os.WriteFile(filepath.Join(borrowedReplacement, "operator-lock-swap.txt"), []byte("keep-me\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		subCommonDir, subRelease, err := acquireCheckoutCommonDirLock(t.Context(), ownedDir)
		if err != nil {
			t.Fatalf("acquireCheckoutCommonDirLock() error = %v", err)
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
			report, _ := sweepTestProjectCheckouts(subCtx, Request{
				Now: time.Now().UTC(),
				ProjectCheckouts: &ProjectCheckoutRetention{
					WorkspaceRoot: subWorkspaceRoot,
				},
			}, nil)
			subSweepDone <- report
		}()

		subLock := sourcelock.For(subCommonDir)
		testenv.WaitUntil(t, t.Context(), func() error {
			select {
			case report := <-subSweepDone:
				t.Fatalf("sweep completed while common-dir lock was held: %+v", report)
			default:
			}
			if subLock.Waiters() == 0 {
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

func TestCheckoutIdentityAndManifestHandles(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dirA := filepath.Join(base, "dir-a")
	dirB := filepath.Join(base, "dir-b")
	if err := os.MkdirAll(dirA, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o700); err != nil {
		t.Fatal(err)
	}
	fileA := filepath.Join(dirA, "file.txt")
	if err := os.WriteFile(fileA, []byte("payload\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	rootA, err := os.OpenRoot(dirA)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := rootA.Close(); closeErr != nil {
			t.Errorf("close rootA: %v", closeErr)
		}
	}()

	pathID := checkoutPathIdentity(dirA)
	rootID := CheckoutRootIdentity(rootA, ".")
	if pathID == "" || rootID == "" {
		t.Fatalf("expected non-empty directory identities: path=%q root=%q", pathID, rootID)
	}
	if pathID != rootID {
		t.Fatalf("directory identity mismatch: path=%q root=%q", pathID, rootID)
	}
	if otherID := checkoutPathIdentity(dirB); otherID == "" || otherID == pathID {
		t.Fatalf("expected distinct directory identity for dirB: dirA=%q dirB=%q", pathID, otherID)
	}
	if fileID := checkoutPathIdentity(fileA); fileID != "" {
		t.Fatalf("expected empty identity for regular file, got %q", fileID)
	}

	canonicalA := canonicalCheckoutRetentionPath(dirA)
	initial := CheckoutIdentity{
		Schema:          checkoutIdentitySchema,
		StagingDir:      canonicalA,
		Workdir:         filepath.Join(base, "target"),
		ProjectID:       "prj_handles",
		Repository:      "example-org/example-project",
		PayloadIdentity: pathID,
	}
	if err := writeCheckoutIdentityAtomicInRoot(rootA, CheckoutIdentityFile, initial, nil); err != nil {
		t.Fatalf("writeCheckoutIdentityAtomicInRoot(initial) error = %v", err)
	}
	got, ok := readVerifiedStagingIdentityInRoot(rootA, canonicalA)
	if !ok || got.PayloadIdentity != pathID || got.RemovalCommitted {
		t.Fatalf("readVerifiedStagingIdentityInRoot(initial) = %+v, %v", got, ok)
	}

	payloadDir := filepath.Join(dirB, "payload")
	if err := os.MkdirAll(payloadDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(payloadDir, "tracked.txt"), []byte("clean\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	payloadRoot, err := os.OpenRoot(payloadDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := payloadRoot.Close(); closeErr != nil {
			t.Errorf("close payloadRoot: %v", closeErr)
		}
	}()

	manifest, err := captureCheckoutRemovalManifest(t.Context(), payloadRoot)
	if err != nil {
		t.Fatalf("captureCheckoutRemovalManifest() error = %v", err)
	}
	if !verifyRemovalManifestInRoot(t.Context(), payloadRoot, manifest) {
		t.Fatal("verifyRemovalManifestInRoot() = false on unmodified payload")
	}

	if err := commitStagingRemoval(t.Context(), rootA, initial, pathID, manifest); err != nil {
		t.Fatalf("commitStagingRemoval() error = %v", err)
	}
	committed, ok := readVerifiedStagingIdentityInRoot(rootA, canonicalA)
	if !ok || !committed.RemovalCommitted || !removalManifestsEqual(committed.RemovalManifest, manifest) {
		t.Fatalf("readVerifiedStagingIdentityInRoot(committed) = %+v, %v", committed, ok)
	}

	sentinelPath := filepath.Join(payloadDir, "late.txt")
	if err := os.WriteFile(sentinelPath, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	removedAll, err := removeVerifiedManifestContents(t.Context(), payloadRoot, manifest)
	if err != nil {
		t.Fatalf("removeVerifiedManifestContents(with sentinel) error = %v", err)
	}
	if removedAll {
		t.Fatal("removeVerifiedManifestContents() unexpectedly returned true with late sentinel")
	}
	if raw, err := os.ReadFile(sentinelPath); err != nil || string(raw) != "keep\n" {
		t.Fatalf("late sentinel did not survive: %q, %v", raw, err)
	}
	if err := os.Remove(sentinelPath); err != nil {
		t.Fatal(err)
	}
	removedAll, err = removeVerifiedManifestContents(t.Context(), payloadRoot, manifest)
	if err != nil || !removedAll {
		t.Fatalf("removeVerifiedManifestContents(clean) = %v, %v; want true, nil", removedAll, err)
	}

	lockKey := canonicalCheckoutRetentionPath(filepath.Join(base, "common-dir-lock"))
	releaseFirst, err := sourcelock.For(lockKey).Acquire(t.Context())
	if err != nil {
		t.Fatalf("first lock acquire error = %v", err)
	}
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := sourcelock.For(lockKey).Acquire(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("contended lock acquire error = %v, want context.Canceled", err)
	}
	releaseFirst()
	releaseSecond, err := sourcelock.For(lockKey).Acquire(t.Context())
	if err != nil {
		t.Fatalf("second lock acquire after release error = %v", err)
	}
	releaseSecond()
}

func TestRunnerCheckoutRetentionSafetyHardening(t *testing.T) {
	t.Parallel()

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	noProcs := ProcessSource(func(context.Context, string) ([]int, error) { return nil, nil })

	t.Run("cleanup refuses symlink-replaced staging wrapper", func(t *testing.T) {
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		outsideDir := filepath.Join(base, "outside")
		if err := os.MkdirAll(outsideDir, 0o700); err != nil {
			t.Fatal(err)
		}
		outsideMarker := filepath.Join(outsideDir, CheckoutIdentityFile)
		if err := os.WriteFile(outsideMarker, []byte("keep-outside\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		stagingDir := filepath.Join(base, CheckoutStagingPrefix+"symlink-target")
		if err := os.MkdirAll(stagingDir, 0o700); err != nil {
			t.Fatal(err)
		}
		expectedStagingID := CheckoutPayloadIdentity(stagingDir)
		if err := os.Remove(stagingDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDir, stagingDir); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		if err := CleanupCheckoutStagingWithIdentity(stagingDir, expectedStagingID, ""); err != nil {
			t.Fatalf("CleanupCheckoutStagingWithIdentity() error = %v", err)
		}
		if raw, err := os.ReadFile(outsideMarker); err != nil || string(raw) != "keep-outside\n" {
			t.Fatalf("outside marker was modified or deleted: %q, %v", raw, err)
		}
	})

	t.Run("atomic identity write does not truncate pre-existing hard link", func(t *testing.T) {
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(base, "dir")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		outsideFile := filepath.Join(base, "outside-secret.txt")
		if err := os.WriteFile(outsideFile, []byte("original-content\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		hardLinkTmp := filepath.Join(dir, checkoutIdentityTempFile)
		if err := os.Link(outsideFile, hardLinkTmp); err != nil {
			t.Skipf("hard link unavailable: %v", err)
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = root.Close() }()
		rec := CheckoutIdentity{
			Schema:    checkoutIdentitySchema,
			Workdir:   dir,
			CreatedAt: time.Now().UTC(),
		}
		if err := writeCheckoutIdentityInRoot(root, CheckoutIdentityFile, rec); err != nil {
			t.Fatalf("writeCheckoutIdentityInRoot() error = %v", err)
		}
		if raw, err := os.ReadFile(outsideFile); err != nil || string(raw) != "original-content\n" {
			t.Fatalf("hard-linked outside file was overwritten: %q, %v", raw, err)
		}
	})

	t.Run("preserves unpublished commit referenced by locally fabricated origin ref", func(t *testing.T) {
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		originDir := filepath.Join(base, "origin")
		if err := os.MkdirAll(originDir, 0o700); err != nil {
			t.Fatal(err)
		}
		runGit(originDir, "init", "-q")
		if err := os.WriteFile(filepath.Join(originDir, "README.md"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(originDir, "add", "README.md")
		runGit(originDir, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "initial")

		workspaceRoot := filepath.Join(base, "workspaces")
		if err := os.MkdirAll(workspaceRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		cloneURL := "https://github.com/example-org/example-repo.git"
		repo := "example-org/example-repo"

		fabricatedClone := filepath.Join(workspaceRoot, "prj_fabricated_origin")
		runGit(base, "clone", "-q", originDir, fabricatedClone)
		runGit(fabricatedClone, "remote", "set-url", "origin", cloneURL)
		runGit(fabricatedClone, "config", "url."+originDir+".insteadOf", cloneURL)
		if err := WriteCheckoutIdentity(t.Context(), fabricatedClone, fabricatedClone, "prj_fabricated_origin", repo); err != nil {
			t.Fatalf("WriteCheckoutIdentity() error = %v", err)
		}
		if err := os.WriteFile(filepath.Join(fabricatedClone, "README.md"), []byte("unpublished\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(fabricatedClone, "add", "README.md")
		runGit(fabricatedClone, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "unpublished")
		unpubSHA := runGit(fabricatedClone, "rev-parse", "HEAD")
		runGit(fabricatedClone, "update-ref", "refs/remotes/origin/fabricated", unpubSHA)
		runGit(fabricatedClone, "reset", "--hard", "origin/HEAD")

		report, err := sweepTestProjectCheckouts(WithProcessSource(t.Context(), noProcs), Request{
			Now: time.Now().UTC(),
			ProjectCheckouts: &ProjectCheckoutRetention{
				WorkspaceRoot: workspaceRoot,
				Budget:        10,
			},
		}, nil)
		if err != nil {
			t.Fatalf("sweepTestProjectCheckouts() error = %v", err)
		}
		if report.Clones.Count != 0 {
			t.Fatalf("expected clone with fabricated origin ref to survive, got %+v", report.Clones)
		}
		if got := runGit(fabricatedClone, "rev-parse", "refs/remotes/origin/fabricated"); got != unpubSHA {
			t.Fatalf("unpublished commit lost: got %q want %q", got, unpubSHA)
		}
	})

	t.Run("reconciles interrupted staging with leftover temp identity file", func(t *testing.T) {
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		originDir := filepath.Join(base, "origin")
		if err := os.MkdirAll(originDir, 0o700); err != nil {
			t.Fatal(err)
		}
		runGit(originDir, "init", "-q")
		if err := os.WriteFile(filepath.Join(originDir, "README.md"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(originDir, "add", "README.md")
		runGit(originDir, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "initial")

		workspaceRoot := filepath.Join(base, "workspaces")
		if err := os.MkdirAll(workspaceRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		cloneURL := "https://github.com/example-org/example-repo.git"
		repo := "example-org/example-repo"

		stagingDir := filepath.Join(workspaceRoot, CheckoutStagingPrefix+"interrupted-inner-tmp")
		stagedCheckout := filepath.Join(stagingDir, "checkout")
		if err := os.MkdirAll(stagedCheckout, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := WriteCheckoutStagingIdentity(stagingDir, filepath.Join(workspaceRoot, "prj_tmp"), "prj_tmp", repo); err != nil {
			t.Fatalf("WriteCheckoutStagingIdentity() error = %v", err)
		}
		runGit(base, "clone", "-q", originDir, stagedCheckout)
		runGit(stagedCheckout, "remote", "set-url", "origin", cloneURL)
		runGit(stagedCheckout, "config", "url."+originDir+".insteadOf", cloneURL)
		if err := os.WriteFile(filepath.Join(stagedCheckout, ".git", checkoutIdentityTempFile), []byte("{partial"), 0o600); err != nil {
			t.Fatal(err)
		}

		report, err := sweepTestProjectCheckouts(WithProcessSource(t.Context(), noProcs), Request{
			Now: time.Now().UTC(),
			ProjectCheckouts: &ProjectCheckoutRetention{
				WorkspaceRoot: workspaceRoot,
				Budget:        10,
			},
		}, nil)
		if err != nil {
			t.Fatalf("sweepTestProjectCheckouts() error = %v", err)
		}
		if report.Staging.Count != 1 {
			t.Fatalf("expected interrupted staging with temp identity file to be reclaimed, got %+v", report.Staging)
		}
		if _, err := os.Lstat(stagingDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("interrupted staging dir still exists: %v", err)
		}
	})

	t.Run("refuses staging identity write on substituted wrapper and preserves unaccounted modules file", func(t *testing.T) {
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		wrapperA := filepath.Join(base, CheckoutStagingPrefix+"wrapper-a")
		wrapperB := filepath.Join(base, CheckoutStagingPrefix+"wrapper-b")
		if err := os.MkdirAll(wrapperA, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(wrapperB, 0o700); err != nil {
			t.Fatal(err)
		}
		idA := CheckoutPayloadIdentity(wrapperA)
		if err := WriteCheckoutStagingIdentityForWrapper(wrapperB, idA, filepath.Join(base, "w"), "prj_a", "example-org/example-repo", ""); err == nil {
			t.Fatal("WriteCheckoutStagingIdentityForWrapper() succeeded on mismatched wrapper identity")
		}
		if _, err := os.Lstat(filepath.Join(wrapperB, CheckoutIdentityFile)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected marker written into mismatched wrapper: %v", err)
		}

		modulesDir := filepath.Join(base, "modules-with-file")
		if err := os.MkdirAll(modulesDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(modulesDir, "unaccounted.txt"), []byte("keep\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if checkModulesDirSafeToRetire(t.Context(), base, modulesDir, modulesDir, make(map[string]struct{}), nil) {
			t.Fatal("checkModulesDirSafeToRetire() accepted regular file inside modules directory")
		}
	})
}
