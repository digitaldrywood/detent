package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/hubclient"
	executioncontract "github.com/digitaldrywood/detent/internal/hubclient/execution"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/project"
	runnerpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func initRetentionOriginRepo(t *testing.T, dir string) string {
	t.Helper()
	checkout(t, dir)
	workflow := "---\ntracker:\n  kind: hub_native\n  repository: example-org/example-project\n---\nWork the issue.\n"
	if err := os.WriteFile(filepath.Join(dir, "WORKFLOW.md"), []byte(workflow), 0o600); err != nil {
		t.Fatal(err)
	}
	runDoctorWorkflowSourceGit(t, dir, "add", "WORKFLOW.md")
	runDoctorWorkflowSourceGit(t, dir, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "use hub_native workflow")
	return dir
}

func cloneOriginForRetentionTest(t *testing.T, origin, cloneURL string) func(context.Context, string, string) error {
	t.Helper()
	return func(ctx context.Context, gotURL, target string) error {
		if gotURL != cloneURL {
			return errors.New("unexpected clone URL: " + gotURL)
		}
		cmd := exec.CommandContext(ctx, "git", "clone", "-q", origin, target)
		if out, err := cmd.CombinedOutput(); err != nil {
			return errors.New("git clone: " + err.Error() + ": " + string(out))
		}
		setURL := exec.CommandContext(ctx, "git", "-C", target, "remote", "set-url", "origin", cloneURL)
		if out, err := setURL.CombinedOutput(); err != nil {
			return errors.New("git remote set-url: " + err.Error() + ": " + string(out))
		}
		insteadOf := exec.CommandContext(ctx, "git", "-C", target, "config", "url."+origin+".insteadOf", cloneURL)
		if out, err := insteadOf.CombinedOutput(); err != nil {
			return errors.New("git config insteadOf: " + err.Error() + ": " + string(out))
		}
		return nil
	}
}

func createInterruptedStagingFixture(t *testing.T, workspaceRoot, name, targetWorkdir, projectID, repo, origin, cloneURL string) string {
	t.Helper()
	stagingDir := filepath.Join(workspaceRoot, workspace.CheckoutStagingPrefix+name)
	checkoutDir := filepath.Join(stagingDir, "checkout")
	if err := os.MkdirAll(checkoutDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteCheckoutStagingIdentity(stagingDir, targetWorkdir, projectID, repo); err != nil {
		t.Fatal(err)
	}
	if err := cloneOriginForRetentionTest(t, origin, cloneURL)(t.Context(), cloneURL, checkoutDir); err != nil {
		t.Fatalf("populate interrupted staging: %v", err)
	}
	return stagingDir
}

func createInterruptedStagingWithIdentityFixture(t *testing.T, workspaceRoot, name, targetWorkdir, projectID, repo, origin, cloneURL string) string {
	t.Helper()
	stagingDir := createInterruptedStagingFixture(t, workspaceRoot, name, targetWorkdir, projectID, repo, origin, cloneURL)
	if err := workspace.WriteCheckoutIdentity(t.Context(), filepath.Join(stagingDir, "checkout"), targetWorkdir, projectID, repo); err != nil {
		t.Fatalf("record interrupted staging checkout identity: %v", err)
	}
	return stagingDir
}

func TestRunnerCheckoutRetentionFixture(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-git checkout retention integration test in -short mode")
	}
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	origin := initRetentionOriginRepo(t, filepath.Join(base, "origin"))
	runDoctorWorkflowSourceGit(t, origin, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "tag.gpgsign=false", "tag", "-a", "v1.0.0", "-m", "origin release tag", "HEAD")
	runDoctorWorkflowSourceGit(t, origin, "tag", "v1.0.0-lw", "HEAD")
	workspaceRoot := filepath.Join(base, "workspaces")
	if err := os.MkdirAll(workspaceRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	const (
		repo     = "example-org/example-project"
		cloneURL = "https://github.com/" + repo + ".git"
	)
	installed := globalconfig.Project{ID: "prj_installed", Workdir: filepath.Join(workspaceRoot, "prj_installed")}
	stagingIdentityObservedBeforeClone := false
	baseClone := cloneOriginForRetentionTest(t, origin, cloneURL)
	if err := prepareRunnerCheckoutWithClone(t.Context(), installed, cloneURL, func(ctx context.Context, gotURL, target string) error {
		stagingDir := filepath.Dir(target)
		if _, statErr := os.Stat(filepath.Join(stagingDir, workspace.CheckoutIdentityFile)); statErr == nil {
			stagingIdentityObservedBeforeClone = true
		}
		return baseClone(ctx, gotURL, target)
	}); err != nil {
		t.Fatalf("prepareRunnerCheckoutWithClone() error = %v", err)
	}
	if !stagingIdentityObservedBeforeClone {
		t.Fatal("staging creation identity was not recorded before clone started")
	}
	if _, err := os.Stat(filepath.Join(installed.Workdir, ".git", workspace.CheckoutIdentityFile)); err != nil {
		t.Fatalf("creation identity missing after publication: %v", err)
	}

	operatorCheckout := filepath.Join(workspaceRoot, "operator-checkout")
	if err := baseClone(t.Context(), cloneURL, operatorCheckout); err != nil {
		t.Fatalf("clone operator checkout: %v", err)
	}
	if _, err := os.Stat(filepath.Join(operatorCheckout, ".git", workspace.CheckoutIdentityFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("operator checkout unexpectedly has identity marker: %v", err)
	}

	samePrefixBorrowed := filepath.Join(workspaceRoot, workspace.CheckoutStagingPrefix+"backup")
	if err := baseClone(t.Context(), cloneURL, samePrefixBorrowed); err != nil {
		t.Fatalf("clone same-prefix borrowed checkout: %v", err)
	}
	if err := os.WriteFile(filepath.Join(samePrefixBorrowed, "uncommitted.txt"), []byte("keep-operator-work\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	interruptedStaging := createInterruptedStagingFixture(t, workspaceRoot, "crashed", installed.Workdir, installed.ID, repo, origin, cloneURL)
	if _, err := os.Stat(filepath.Join(interruptedStaging, "checkout", ".git", workspace.CheckoutIdentityFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("interrupted staging unexpectedly has inner identity marker: %v", err)
	}

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	ctx := workspace.WithProcessSource(t.Context(), func(context.Context, string) ([]int, error) { return nil, nil })

	activeReport, err := workspace.SweepProjectCheckouts(ctx, workspace.RetentionRequest{
		Now: time.Now().UTC(),
		ProjectCheckouts: &workspace.ProjectCheckoutRetention{
			WorkspaceRoot:    workspaceRoot,
			ActiveWorkdirs:   map[string]struct{}{canonicalCheckoutPath(installed.Workdir): {}},
			ActiveProjectIDs: map[string]struct{}{"prj_installed": {}},
		},
	}, logger)
	if err != nil {
		t.Fatalf("active sweep error = %v", err)
	}
	if activeReport.Staging.Count != 1 || activeReport.Staging.Bytes <= 0 {
		t.Fatalf("active sweep staging = %+v, want 1 removed with bytes > 0", activeReport.Staging)
	}
	if activeReport.Clones.Count != 0 {
		t.Fatalf("active sweep retired active clone: %+v", activeReport.Clones)
	}
	if _, err := os.Lstat(interruptedStaging); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("interrupted staging still exists: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(samePrefixBorrowed, "uncommitted.txt")); err != nil || string(raw) != "keep-operator-work\n" {
		t.Fatalf("same-prefix borrowed checkout did not survive: %q, %v", raw, err)
	}
	if _, err := os.Stat(installed.Workdir); err != nil {
		t.Fatalf("active installed clone was removed: %v", err)
	}
	if _, err := os.Stat(operatorCheckout); err != nil {
		t.Fatalf("operator checkout was removed: %v", err)
	}

	detachedReport, err := workspace.SweepProjectCheckouts(ctx, workspace.RetentionRequest{
		Now: time.Now().UTC(),
		ProjectCheckouts: &workspace.ProjectCheckoutRetention{
			WorkspaceRoot: workspaceRoot,
		},
	}, logger)
	if err != nil {
		t.Fatalf("detached sweep error = %v", err)
	}
	if detachedReport.Clones.Count != 1 || detachedReport.Clones.Bytes <= 0 {
		t.Fatalf("detached sweep clones = %+v, want 1 removed with bytes > 0", detachedReport.Clones)
	}
	if _, err := os.Lstat(installed.Workdir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("detached runner-created clone still exists: %v", err)
	}
	if _, err := os.Stat(operatorCheckout); err != nil {
		t.Fatalf("operator checkout did not survive detach retirement: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(samePrefixBorrowed, "uncommitted.txt")); err != nil || string(raw) != "keep-operator-work\n" {
		t.Fatalf("same-prefix borrowed checkout did not survive detach retirement: %q, %v", raw, err)
	}
	if !strings.Contains(logs.String(), "workspace retention sweep") {
		t.Fatalf("expected retention diagnostics in logs, got:\n%s", logs.String())
	}

	t.Run("empty origin clone retires on detach while operator checkout survives", func(t *testing.T) {
		t.Parallel()
		subBase, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		emptyOrigin := filepath.Join(subBase, "empty-origin.git")
		if err := os.MkdirAll(emptyOrigin, 0o700); err != nil {
			t.Fatal(err)
		}
		runDoctorWorkflowSourceGit(t, emptyOrigin, "init", "--bare", "-q")

		subWorkspaceRoot := filepath.Join(subBase, "workspaces")
		if err := os.MkdirAll(subWorkspaceRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		const (
			emptyRepo     = "example-org/empty-project"
			emptyCloneURL = "https://github.com/" + emptyRepo + ".git"
		)
		emptyClone := cloneOriginForRetentionTest(t, emptyOrigin, emptyCloneURL)

		installedEmpty := globalconfig.Project{ID: "prj_empty_installed", Workdir: filepath.Join(subWorkspaceRoot, "prj_empty_installed")}
		if err := prepareRunnerCheckoutWithClone(t.Context(), installedEmpty, emptyCloneURL, emptyClone); err != nil {
			t.Fatalf("prepareRunnerCheckoutWithClone(empty) error = %v", err)
		}

		dirtyEmpty := globalconfig.Project{ID: "prj_empty_dirty", Workdir: filepath.Join(subWorkspaceRoot, "prj_empty_dirty")}
		if err := prepareRunnerCheckoutWithClone(t.Context(), dirtyEmpty, emptyCloneURL, emptyClone); err != nil {
			t.Fatalf("prepareRunnerCheckoutWithClone(dirty empty) error = %v", err)
		}
		if err := os.WriteFile(filepath.Join(dirtyEmpty.Workdir, "local.txt"), []byte("untracked\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		operatorEmpty := filepath.Join(subWorkspaceRoot, "operator-empty")
		if err := emptyClone(t.Context(), emptyCloneURL, operatorEmpty); err != nil {
			t.Fatalf("clone operator empty checkout: %v", err)
		}

		subCtx := workspace.WithProcessSource(t.Context(), func(context.Context, string) ([]int, error) { return nil, nil })
		activeEmptyReport, err := workspace.SweepProjectCheckouts(subCtx, workspace.RetentionRequest{
			Now: time.Now().UTC(),
			ProjectCheckouts: &workspace.ProjectCheckoutRetention{
				WorkspaceRoot:    subWorkspaceRoot,
				ActiveProjectIDs: map[string]struct{}{installedEmpty.ID: {}},
				ActiveWorkdirs:   map[string]struct{}{installedEmpty.Workdir: {}},
			},
		}, nil)
		if err != nil {
			t.Fatalf("active empty sweep error = %v", err)
		}
		if activeEmptyReport.Clones.Count != 0 {
			t.Fatalf("active empty sweep retired clones = %+v, want 0", activeEmptyReport.Clones)
		}

		detachedEmptyReport, err := workspace.SweepProjectCheckouts(subCtx, workspace.RetentionRequest{
			Now: time.Now().UTC(),
			ProjectCheckouts: &workspace.ProjectCheckoutRetention{
				WorkspaceRoot: subWorkspaceRoot,
			},
		}, nil)
		if err != nil {
			t.Fatalf("detached empty sweep error = %v", err)
		}
		if detachedEmptyReport.Clones.Count != 1 || detachedEmptyReport.Clones.Bytes <= 0 {
			t.Fatalf("detached empty sweep clones = %+v, want 1 removed with bytes > 0", detachedEmptyReport.Clones)
		}
		if _, err := os.Lstat(installedEmpty.Workdir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("detached empty runner clone still exists: %v", err)
		}
		if _, err := os.Stat(filepath.Join(operatorEmpty, ".git")); err != nil {
			t.Fatalf("operator checkout of empty origin did not survive: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dirtyEmpty.Workdir, "local.txt")); err != nil {
			t.Fatalf("dirty empty runner clone did not survive: %v", err)
		}
	})
}

func TestPrepareRunnerCheckoutPreservesReplacedStagingPayload(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	origin := initRetentionOriginRepo(t, filepath.Join(base, "origin"))
	workspaceRoot := filepath.Join(base, "workspaces")
	if err := os.MkdirAll(workspaceRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	const (
		repo     = "example-org/example-project"
		cloneURL = "https://github.com/" + repo + ".git"
	)
	borrowed := filepath.Join(base, "borrowed-replacement")
	baseClone := cloneOriginForRetentionTest(t, origin, cloneURL)
	if err := baseClone(t.Context(), cloneURL, borrowed); err != nil {
		t.Fatalf("clone borrowed replacement: %v", err)
	}
	borrowedID := workspace.CheckoutPayloadIdentity(borrowed)
	if borrowedID == "" {
		t.Fatal("failed to resolve borrowed payload identity")
	}

	selected := globalconfig.Project{ID: "prj_replaced", Workdir: filepath.Join(workspaceRoot, "prj_replaced")}
	var replacedTarget string
	err = prepareRunnerCheckoutWithClone(t.Context(), selected, cloneURL, func(_ context.Context, _, target string) error {
		replacedTarget = target
		if rmErr := os.Remove(target); rmErr != nil {
			return rmErr
		}
		return os.Rename(borrowed, target)
	})
	if err == nil {
		t.Fatal("prepareRunnerCheckoutWithClone() succeeded despite replaced staging payload")
	}
	if _, statErr := os.Lstat(selected.Workdir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("replaced staging payload was published to %s: %v", selected.Workdir, statErr)
	}
	if gotID := workspace.CheckoutPayloadIdentity(replacedTarget); gotID != borrowedID {
		t.Fatalf("borrowed replacement did not survive deferred cleanup: got payload identity %q, want %q", gotID, borrowedID)
	}
	if _, statErr := os.Stat(filepath.Join(replacedTarget, "WORKFLOW.md")); statErr != nil {
		t.Fatalf("borrowed replacement files did not survive: %v", statErr)
	}
	if _, statErr := os.Lstat(filepath.Join(replacedTarget, ".git", workspace.CheckoutIdentityFile)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("borrowed replacement unexpectedly received runner marker: %v", statErr)
	}

	ctx := workspace.WithProcessSource(t.Context(), func(context.Context, string) ([]int, error) { return nil, nil })
	report, sweepErr := workspace.SweepProjectCheckouts(ctx, workspace.RetentionRequest{
		Now:              time.Now().UTC(),
		ProjectCheckouts: &workspace.ProjectCheckoutRetention{WorkspaceRoot: workspaceRoot},
	}, nil)
	if sweepErr != nil {
		t.Fatalf("SweepProjectCheckouts() error = %v", sweepErr)
	}
	if report.Clones.Count != 0 || report.Staging.Count != 0 {
		t.Fatalf("unexpected removals after payload mismatch: clones=%+v staging=%+v", report.Clones, report.Staging)
	}
	if gotID := workspace.CheckoutPayloadIdentity(replacedTarget); gotID != borrowedID {
		t.Fatalf("borrowed replacement did not survive retention sweep: got payload identity %q, want %q", gotID, borrowedID)
	}

	t.Run("replaced before outer staging marker write and stopped before inner marker", func(t *testing.T) {
		t.Parallel()
		subBase, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		subOrigin := initRetentionOriginRepo(t, filepath.Join(subBase, "origin"))
		subWorkspaceRoot := filepath.Join(subBase, "workspaces")
		if err := os.MkdirAll(subWorkspaceRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		subBorrowed := filepath.Join(subBase, "borrowed-before-outer-marker")
		subBaseClone := cloneOriginForRetentionTest(t, subOrigin, cloneURL)
		if err := subBaseClone(t.Context(), cloneURL, subBorrowed); err != nil {
			t.Fatalf("clone borrowed replacement: %v", err)
		}
		subBorrowedID := workspace.CheckoutPayloadIdentity(subBorrowed)
		if subBorrowedID == "" {
			t.Fatal("failed to resolve borrowed payload identity")
		}

		subSelected := globalconfig.Project{ID: "prj_replaced_outer", Workdir: filepath.Join(subWorkspaceRoot, "prj_replaced_outer")}
		var (
			subReplacedTarget string
			capturedOuterRaw  []byte
		)
		hookCtx := context.WithValue(t.Context(), beforeStagingIdentityHookKey{}, func(target string) error {
			subReplacedTarget = target
			if rmErr := os.Remove(target); rmErr != nil {
				return rmErr
			}
			return os.Rename(subBorrowed, target)
		})
		err = prepareRunnerCheckoutWithClone(hookCtx, subSelected, cloneURL, func(_ context.Context, _, target string) error {
			outerPath := filepath.Join(filepath.Dir(target), workspace.CheckoutIdentityFile)
			raw, readErr := os.ReadFile(outerPath)
			if readErr != nil {
				t.Fatalf("read outer staging marker: %v", readErr)
			}
			capturedOuterRaw = raw
			var outer workspace.CheckoutIdentity
			if unmarshalErr := json.Unmarshal(raw, &outer); unmarshalErr != nil {
				t.Fatalf("decode outer staging marker: %v", unmarshalErr)
			}
			if outer.PayloadIdentity == "" {
				t.Fatal("outer staging marker recorded empty payload identity")
			}
			if outer.PayloadIdentity == subBorrowedID {
				t.Fatalf("outer staging marker recorded replacement operator payload identity %q", subBorrowedID)
			}
			return context.Canceled
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("prepareRunnerCheckoutWithClone() error = %v, want context.Canceled", err)
		}
		if _, statErr := os.Lstat(subSelected.Workdir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("replaced staging payload was published to %s: %v", subSelected.Workdir, statErr)
		}
		if gotID := workspace.CheckoutPayloadIdentity(subReplacedTarget); gotID != subBorrowedID {
			t.Fatalf("borrowed replacement did not survive deferred cleanup: got payload identity %q, want %q", gotID, subBorrowedID)
		}
		if _, statErr := os.Lstat(filepath.Join(subReplacedTarget, ".git", workspace.CheckoutIdentityFile)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("borrowed replacement unexpectedly received inner runner marker: %v", statErr)
		}

		outerPath := filepath.Join(filepath.Dir(subReplacedTarget), workspace.CheckoutIdentityFile)
		if writeErr := os.WriteFile(outerPath, capturedOuterRaw, 0o600); writeErr != nil {
			t.Fatalf("restore outer staging marker to simulate crash before cleanup: %v", writeErr)
		}

		restartCtx := workspace.WithProcessSource(t.Context(), func(context.Context, string) ([]int, error) { return nil, nil })
		restartReport, sweepErr := workspace.SweepProjectCheckouts(restartCtx, workspace.RetentionRequest{
			Now:              time.Now().UTC(),
			ProjectCheckouts: &workspace.ProjectCheckoutRetention{WorkspaceRoot: subWorkspaceRoot},
		}, nil)
		if sweepErr != nil {
			t.Fatalf("SweepProjectCheckouts() after restart error = %v", sweepErr)
		}
		if restartReport.Clones.Count != 0 || restartReport.Staging.Count != 0 {
			t.Fatalf("restart reconciliation removed replaced operator checkout: clones=%+v staging=%+v", restartReport.Clones, restartReport.Staging)
		}
		if gotID := workspace.CheckoutPayloadIdentity(subReplacedTarget); gotID != subBorrowedID {
			t.Fatalf("borrowed replacement did not survive restart reconciliation: got payload identity %q, want %q", gotID, subBorrowedID)
		}
		if _, statErr := os.Stat(filepath.Join(subReplacedTarget, "WORKFLOW.md")); statErr != nil {
			t.Fatalf("borrowed replacement files did not survive restart reconciliation: %v", statErr)
		}
	})
}

func TestRunnerCheckoutRetentionPreservationGuards(t *testing.T) {
	t.Parallel()
	const (
		repo     = "example-org/example-project"
		cloneURL = "https://github.com/" + repo + ".git"
	)

	var (
		reflogCommit      string
		annotatedTagOID   string
		lightweightTagOID string
		repointedTagOID   string
	)
	tests := []struct {
		name           string
		setupOrigin    func(t *testing.T, origin string)
		setup          func(t *testing.T, base, origin, workspaceRoot, clonePath string) (activeIDs map[string]struct{}, scanner workspace.ProcessSource, cleanup func())
		wantRetired    bool
		verifySurvived func(t *testing.T, base, clonePath string)
	}{
		{
			name: "borrowed checkout without identity",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				if err := os.Remove(filepath.Join(clonePath, ".git", workspace.CheckoutIdentityFile)); err != nil {
					t.Fatal(err)
				}
				return nil, nil, nil
			},
		},
		{
			name: "ownership mismatch moved workdir",
			setup: func(t *testing.T, _, _, workspaceRoot, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				moved := filepath.Join(workspaceRoot, "moved-copy")
				if err := os.Rename(clonePath, moved); err != nil {
					t.Fatal(err)
				}
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, base, _ string) {
				if _, err := os.Stat(filepath.Join(base, "workspaces", "moved-copy", ".git")); err != nil {
					t.Fatalf("moved checkout was not preserved: %v", err)
				}
			},
		},
		{
			name: "ownership mismatch corrupt identity json",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				if err := os.WriteFile(filepath.Join(clonePath, ".git", workspace.CheckoutIdentityFile), []byte("{corrupt"), 0o600); err != nil {
					t.Fatal(err)
				}
				return nil, nil, nil
			},
		},
		{
			name: "ownership mismatch repointed remote",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				runDoctorWorkflowSourceGit(t, clonePath, "remote", "set-url", "origin", "https://github.com/other-org/other-repo.git")
				return nil, nil, nil
			},
		},
		{
			name: "active project lease",
			setup: func(t *testing.T, _, _, _, _ string) (map[string]struct{}, workspace.ProcessSource, func()) {
				return map[string]struct{}{"prj_target": {}}, nil, nil
			},
		},
		{
			name: "live linked worktree",
			setup: func(t *testing.T, base, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				linked := filepath.Join(base, "linked-wt")
				runDoctorWorkflowSourceGit(t, clonePath, "worktree", "add", "--detach", linked, "HEAD")
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, base, clonePath string) {
				if _, err := os.Stat(filepath.Join(base, "linked-wt", "WORKFLOW.md")); err != nil {
					t.Fatalf("linked worktree did not survive: %v", err)
				}
				if _, err := os.Stat(filepath.Join(clonePath, ".git")); err != nil {
					t.Fatalf("source clone with linked worktree did not survive: %v", err)
				}
			},
		},
		{
			name: "dirty tracked file",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				if err := os.WriteFile(filepath.Join(clonePath, "WORKFLOW.md"), []byte("dirty\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return nil, nil, nil
			},
		},
		{
			name: "edited assume-unchanged tracked file",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				runDoctorWorkflowSourceGit(t, clonePath, "update-index", "--assume-unchanged", "WORKFLOW.md")
				if err := os.WriteFile(filepath.Join(clonePath, "WORKFLOW.md"), []byte("assume-unchanged-local-edit\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if status := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "status", "--porcelain", "--untracked-files=all", "--ignored")); status != "" {
					t.Fatalf("expected git status to hide assume-unchanged edit, got %q", status)
				}
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				raw, err := os.ReadFile(filepath.Join(clonePath, "WORKFLOW.md"))
				if err != nil || string(raw) != "assume-unchanged-local-edit\n" {
					t.Fatalf("assume-unchanged tracked file edit did not survive: %q, %v", raw, err)
				}
			},
		},
		{
			name: "untracked file",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				if err := os.WriteFile(filepath.Join(clonePath, "notes.txt"), []byte("untracked\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return nil, nil, nil
			},
		},
		{
			name: "ignored local file",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				excludePath := filepath.Join(clonePath, ".git", "info", "exclude")
				if err := os.MkdirAll(filepath.Dir(excludePath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(excludePath, []byte("*.local\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(clonePath, "config.local"), []byte("local-secret-config\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				raw, err := os.ReadFile(filepath.Join(clonePath, "config.local"))
				if err != nil || string(raw) != "local-secret-config\n" {
					t.Fatalf("ignored local file did not survive: %q, %v", raw, err)
				}
			},
		},
		{
			name: "unpushed local commit",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				if err := os.WriteFile(filepath.Join(clonePath, "local.txt"), []byte("commit\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runDoctorWorkflowSourceGit(t, clonePath, "add", "local.txt")
				runDoctorWorkflowSourceGit(t, clonePath, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "local work")
				return nil, nil, nil
			},
		},
		{
			name: "unpushed commit reachable only via local tag",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				origBranch := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "rev-parse", "--abbrev-ref", "HEAD"))
				runDoctorWorkflowSourceGit(t, clonePath, "checkout", "-b", "temp-tag-branch")
				if err := os.WriteFile(filepath.Join(clonePath, "tagged.txt"), []byte("tagged-only\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runDoctorWorkflowSourceGit(t, clonePath, "add", "tagged.txt")
				runDoctorWorkflowSourceGit(t, clonePath, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "tagged-only commit")
				runDoctorWorkflowSourceGit(t, clonePath, "tag", "v-local-only")
				runDoctorWorkflowSourceGit(t, clonePath, "checkout", origBranch)
				runDoctorWorkflowSourceGit(t, clonePath, "branch", "-D", "temp-tag-branch")
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				if out := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "rev-parse", "--verify", "refs/tags/v-local-only")); out == "" {
					t.Fatal("local tag did not survive")
				}
			},
		},
		{
			name: "local annotated tag on unchanged remote commit",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				runDoctorWorkflowSourceGit(t, clonePath, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "tag.gpgsign=false", "tag", "-a", "v-local-annotated", "-m", "local annotated tag message", "HEAD")
				annotatedTagOID = strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "rev-parse", "--verify", "refs/tags/v-local-annotated"))
				if got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "cat-file", "-t", annotatedTagOID)); got != "tag" {
					t.Fatalf("annotated tag object type = %q, want tag", got)
				}
				if got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "rev-list", "--count", "HEAD", "--all", "--reflog", "--not", "--remotes")); got != "0" {
					t.Fatalf("expected zero unpushed commits for annotated tag on unchanged remote commit, got %q", got)
				}
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				if annotatedTagOID == "" {
					t.Fatal("annotated tag object ID was not recorded")
				}
				if got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "rev-parse", "--verify", "refs/tags/v-local-annotated")); got != annotatedTagOID {
					t.Fatalf("annotated tag object ID = %q, want %q", got, annotatedTagOID)
				}
				if got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "cat-file", "-t", annotatedTagOID)); got != "tag" {
					t.Fatalf("annotated tag object type after sweep = %q, want tag", got)
				}
				if got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "for-each-ref", "--format=%(contents)", "refs/tags/v-local-annotated")); got != "local annotated tag message" {
					t.Fatalf("annotated tag message = %q, want %q", got, "local annotated tag message")
				}
			},
		},
		{
			name: "local lightweight tag on unchanged remote commit",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				runDoctorWorkflowSourceGit(t, clonePath, "tag", "v-local-lightweight", "HEAD")
				lightweightTagOID = strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "rev-parse", "--verify", "refs/tags/v-local-lightweight"))
				if got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "cat-file", "-t", lightweightTagOID)); got != "commit" {
					t.Fatalf("lightweight tag object type = %q, want commit", got)
				}
				if got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "rev-list", "--count", "HEAD", "--all", "--reflog", "--not", "--remotes")); got != "0" {
					t.Fatalf("expected zero unpushed commits for lightweight tag on unchanged remote commit, got %q", got)
				}
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				if lightweightTagOID == "" {
					t.Fatal("lightweight tag object ID was not recorded")
				}
				if got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "rev-parse", "--verify", "refs/tags/v-local-lightweight")); got != lightweightTagOID {
					t.Fatalf("lightweight tag object ID = %q, want %q", got, lightweightTagOID)
				}
			},
		},
		{
			name: "repointed provisioned tag preserved",
			setupOrigin: func(t *testing.T, origin string) {
				runDoctorWorkflowSourceGit(t, origin, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "tag.gpgsign=false", "tag", "-a", "v1.0.0", "-m", "origin release tag", "HEAD")
			},
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				runDoctorWorkflowSourceGit(t, clonePath, "tag", "-f", "v1.0.0", "HEAD")
				repointedTagOID = strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "rev-parse", "--verify", "refs/tags/v1.0.0"))
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				if repointedTagOID == "" {
					t.Fatal("repointed tag object ID was not recorded")
				}
				if got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "rev-parse", "--verify", "refs/tags/v1.0.0")); got != repointedTagOID {
					t.Fatalf("repointed tag object ID = %q, want %q", got, repointedTagOID)
				}
			},
		},
		{
			name: "unpushed commit retained only in reflog",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				origHead := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "rev-parse", "HEAD"))
				if err := os.WriteFile(filepath.Join(clonePath, "reflog-only.txt"), []byte("reflog-only\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runDoctorWorkflowSourceGit(t, clonePath, "add", "reflog-only.txt")
				runDoctorWorkflowSourceGit(t, clonePath, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "reflog-only commit")
				reflogCommit = strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "rev-parse", "HEAD"))
				runDoctorWorkflowSourceGit(t, clonePath, "reset", "--hard", origHead)
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				if reflogCommit == "" {
					t.Fatal("reflog commit SHA was not recorded")
				}
				if got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "rev-parse", "--verify", reflogCommit+"^{commit}")); got != reflogCommit {
					t.Fatalf("reflog commit %s is not readable after sweep: got %q", reflogCommit, got)
				}
				if got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "show", reflogCommit+":reflog-only.txt")); got != "reflog-only" {
					t.Fatalf("reflog commit content = %q, want %q", got, "reflog-only")
				}
			},
		},
		{
			name: "live detent branch reference",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				runDoctorWorkflowSourceGit(t, clonePath, "branch", "detent/issue-42", "HEAD")
				return nil, nil, nil
			},
		},
		{
			name: "live non-detent local branch reference",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				runDoctorWorkflowSourceGit(t, clonePath, "branch", "feature-live", "HEAD")
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				if out := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "rev-parse", "--verify", "refs/heads/feature-live")); out == "" {
					t.Fatal("non-detent local branch did not survive")
				}
			},
		},
		{
			name: "live non-branch local ref",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				runDoctorWorkflowSourceGit(t, clonePath, "update-ref", "refs/notes/commits", "HEAD")
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				if out := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "rev-parse", "--verify", "refs/notes/commits")); out == "" {
					t.Fatal("local non-branch ref did not survive")
				}
			},
		},
		{
			name: "stash reference",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				if err := os.WriteFile(filepath.Join(clonePath, "WORKFLOW.md"), []byte("stashed\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runDoctorWorkflowSourceGit(t, clonePath, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "stash", "push", "-m", "wip")
				return nil, nil, nil
			},
		},
		{
			name: "exact-source landing record",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				if err := os.WriteFile(filepath.Join(clonePath, ".git", "detent-landing-abc123.json"), []byte(`{"head_sha":"deadbeef"}`), 0o600); err != nil {
					t.Fatal(err)
				}
				return nil, nil, nil
			},
		},
		{
			name: "dependent workspaces directory",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				dir := filepath.Join(clonePath, ".detent", "workspaces", "attempt-1")
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				return nil, nil, nil
			},
		},
		{
			name: "live process in checkout",
			setup: func(t *testing.T, _, _, _, _ string) (map[string]struct{}, workspace.ProcessSource, func()) {
				return nil, func(context.Context, string) ([]int, error) { return []int{424242}, nil }, nil
			},
		},
		{
			name: "in-progress git merge",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				if err := os.WriteFile(filepath.Join(clonePath, ".git", "MERGE_HEAD"), []byte("deadbeef\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return nil, nil, nil
			},
		},
		{
			name: "active in-flight checkout path",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				release := workspace.TrackActiveCheckoutPath(clonePath)
				return nil, nil, release
			},
		},
		{
			name: "staging directory with moved path mismatch",
			setup: func(t *testing.T, _, origin, workspaceRoot, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				staging := createInterruptedStagingFixture(t, workspaceRoot, "orig", clonePath, "prj_target", repo, origin, cloneURL)
				moved := filepath.Join(workspaceRoot, workspace.CheckoutStagingPrefix+"moved")
				if err := os.Rename(staging, moved); err != nil {
					t.Fatal(err)
				}
				return map[string]struct{}{"prj_target": {}}, nil, nil
			},
			verifySurvived: func(t *testing.T, base, _ string) {
				if _, err := os.Stat(filepath.Join(base, "workspaces", workspace.CheckoutStagingPrefix+"moved", workspace.CheckoutIdentityFile)); err != nil {
					t.Fatalf("moved staging directory was not preserved: %v", err)
				}
			},
		},
		{
			name: "interrupted staging with contradicting inner identity",
			setup: func(t *testing.T, _, origin, workspaceRoot, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				staging := createInterruptedStagingFixture(t, workspaceRoot, "inner-mismatch", clonePath, "prj_target", repo, origin, cloneURL)
				checkoutDir := filepath.Join(staging, "checkout")
				if err := workspace.WriteCheckoutIdentity(t.Context(), checkoutDir, clonePath, "prj_other", repo); err != nil {
					t.Fatalf("WriteCheckoutIdentity() error = %v", err)
				}
				return map[string]struct{}{"prj_target": {}}, nil, nil
			},
			verifySurvived: func(t *testing.T, base, _ string) {
				if _, err := os.Stat(filepath.Join(base, "workspaces", workspace.CheckoutStagingPrefix+"inner-mismatch", "checkout", ".git", workspace.CheckoutIdentityFile)); err != nil {
					t.Fatalf("interrupted staging with contradicting inner identity was not preserved: %v", err)
				}
			},
		},
		{
			name: "interrupted staging with local lightweight tag on origin commit",
			setup: func(t *testing.T, _, origin, workspaceRoot, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				staging := createInterruptedStagingFixture(t, workspaceRoot, "local-lw-tag", clonePath, "prj_target", repo, origin, cloneURL)
				checkoutDir := filepath.Join(staging, "checkout")
				runDoctorWorkflowSourceGit(t, checkoutDir, "tag", "local-staging-lw", "HEAD")
				return map[string]struct{}{"prj_target": {}}, nil, nil
			},
			verifySurvived: func(t *testing.T, base, _ string) {
				checkoutDir := filepath.Join(base, "workspaces", workspace.CheckoutStagingPrefix+"local-lw-tag", "checkout")
				if got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, checkoutDir, "rev-parse", "--verify", "refs/tags/local-staging-lw")); got == "" {
					t.Fatal("local lightweight tag in interrupted staging did not survive")
				}
			},
		},
		{
			name: "interrupted staging with local annotated tag on origin commit",
			setup: func(t *testing.T, _, origin, workspaceRoot, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				staging := createInterruptedStagingFixture(t, workspaceRoot, "local-ann-tag", clonePath, "prj_target", repo, origin, cloneURL)
				checkoutDir := filepath.Join(staging, "checkout")
				runDoctorWorkflowSourceGit(t, checkoutDir, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "tag.gpgsign=false", "tag", "-a", "local-staging-ann", "-m", "keep local staging note", "HEAD")
				return map[string]struct{}{"prj_target": {}}, nil, nil
			},
			verifySurvived: func(t *testing.T, base, _ string) {
				checkoutDir := filepath.Join(base, "workspaces", workspace.CheckoutStagingPrefix+"local-ann-tag", "checkout")
				if got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, checkoutDir, "rev-parse", "--verify", "refs/tags/local-staging-ann")); got == "" {
					t.Fatal("local annotated tag in interrupted staging did not survive")
				}
			},
		},
		{
			name: "interrupted staging with packed local annotated tag on origin commit",
			setup: func(t *testing.T, _, origin, workspaceRoot, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				staging := createInterruptedStagingFixture(t, workspaceRoot, "local-packed-ann-tag", clonePath, "prj_target", repo, origin, cloneURL)
				checkoutDir := filepath.Join(staging, "checkout")
				runDoctorWorkflowSourceGit(t, checkoutDir, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "tag.gpgsign=false", "tag", "-a", "local-staging-packed", "-m", "keep packed staging note", "origin/HEAD")
				runDoctorWorkflowSourceGit(t, checkoutDir, "pack-refs")
				return map[string]struct{}{"prj_target": {}}, nil, nil
			},
			verifySurvived: func(t *testing.T, base, _ string) {
				checkoutDir := filepath.Join(base, "workspaces", workspace.CheckoutStagingPrefix+"local-packed-ann-tag", "checkout")
				oid := strings.TrimSpace(runDoctorWorkflowSourceGit(t, checkoutDir, "rev-parse", "--verify", "refs/tags/local-staging-packed"))
				if oid == "" {
					t.Fatal("packed local annotated tag in interrupted staging did not survive")
				}
				if got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, checkoutDir, "cat-file", "-t", oid)); got != "tag" {
					t.Fatalf("packed local tag object type = %q, want tag", got)
				}
				if got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, checkoutDir, "for-each-ref", "--format=%(contents)", "refs/tags/local-staging-packed")); got != "keep packed staging note" {
					t.Fatalf("packed local tag message = %q, want %q", got, "keep packed staging note")
				}
			},
		},
		{
			name: "operator replaces checkout during process scan",
			setup: func(t *testing.T, base, origin, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				borrowed := filepath.Join(base, "borrowed-during-scan")
				if err := cloneOriginForRetentionTest(t, origin, cloneURL)(t.Context(), cloneURL, borrowed); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(borrowed, "operator-swap.txt"), []byte("borrowed-during-scan\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				movedAside := filepath.Join(base, "moved-during-scan")
				swapped := false
				scanner := workspace.ProcessSource(func(_ context.Context, path string) ([]int, error) {
					if !swapped && filepath.Clean(path) == filepath.Clean(clonePath) {
						swapped = true
						if err := os.Rename(clonePath, movedAside); err != nil {
							return nil, err
						}
						if err := os.Rename(borrowed, clonePath); err != nil {
							return nil, err
						}
					}
					return nil, nil
				})
				return nil, scanner, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				raw, err := os.ReadFile(filepath.Join(clonePath, "operator-swap.txt"))
				if err != nil || string(raw) != "borrowed-during-scan\n" {
					t.Fatalf("borrowed checkout contents did not survive post-scan swap: %q, %v", raw, err)
				}
				if _, err := os.Stat(filepath.Join(clonePath, ".git", workspace.CheckoutIdentityFile)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("swapped borrowed checkout unexpectedly has identity marker: %v", err)
				}
			},
		},
		{
			name: "initialized submodule with unpublished local branch",
			setup: func(t *testing.T, base, origin, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				subOrigin := initRetentionOriginRepo(t, filepath.Join(base, "sub-origin"))
				runDoctorWorkflowSourceGit(t, origin, "-c", "protocol.file.allow=always", "submodule", "add", subOrigin, "deps/sub")
				runDoctorWorkflowSourceGit(t, origin, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "add submodule")

				runDoctorWorkflowSourceGit(t, clonePath, "remote", "set-url", "origin", origin)
				runDoctorWorkflowSourceGit(t, clonePath, "pull", "--ff-only", "origin")
				runDoctorWorkflowSourceGit(t, clonePath, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive")
				runDoctorWorkflowSourceGit(t, clonePath, "remote", "set-url", "origin", cloneURL)

				subWorktree := filepath.Join(clonePath, "deps", "sub")
				gitlinkSHA := strings.TrimSpace(runDoctorWorkflowSourceGit(t, subWorktree, "rev-parse", "HEAD"))
				runDoctorWorkflowSourceGit(t, subWorktree, "checkout", "-b", "local-wip")
				if err := os.WriteFile(filepath.Join(subWorktree, "sub-wip.txt"), []byte("unpublished-submodule-work\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runDoctorWorkflowSourceGit(t, subWorktree, "add", "sub-wip.txt")
				runDoctorWorkflowSourceGit(t, subWorktree, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "unpublished submodule commit")
				runDoctorWorkflowSourceGit(t, subWorktree, "checkout", "--detach", gitlinkSHA)
				if status := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "status", "--porcelain", "--untracked-files=all", "--ignored")); status != "" {
					t.Fatalf("expected clean parent status with submodule on gitlink HEAD, got %q", status)
				}
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				subWorktree := filepath.Join(clonePath, "deps", "sub")
				wipSHA := strings.TrimSpace(runDoctorWorkflowSourceGit(t, subWorktree, "rev-parse", "--verify", "refs/heads/local-wip"))
				if wipSHA == "" {
					t.Fatal("submodule local-wip branch did not survive")
				}
				content := strings.TrimSpace(runDoctorWorkflowSourceGit(t, subWorktree, "show", wipSHA+":sub-wip.txt"))
				if content != "unpublished-submodule-work" {
					t.Fatalf("submodule unpublished commit content = %q, want %q", content, "unpublished-submodule-work")
				}
			},
		},
		{
			name: "operator filesystem copy replacing detached checkout at same path",
			setup: func(t *testing.T, base, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				copiedDir := filepath.Join(base, "operator-copied-checkout")
				if err := os.CopyFS(copiedDir, os.DirFS(clonePath)); err != nil {
					t.Fatalf("CopyFS(%s): %v", clonePath, err)
				}
				if _, err := os.Stat(filepath.Join(copiedDir, ".git", workspace.CheckoutIdentityFile)); err != nil {
					t.Fatalf("expected copied marker in filesystem copy: %v", err)
				}
				if err := os.RemoveAll(clonePath); err != nil {
					t.Fatalf("RemoveAll(%s): %v", clonePath, err)
				}
				if err := os.Rename(copiedDir, clonePath); err != nil {
					t.Fatalf("Rename(%s, %s): %v", copiedDir, clonePath, err)
				}
				if status := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "status", "--porcelain", "--untracked-files=all", "--ignored")); status != "" {
					t.Fatalf("expected clean copied checkout before sweep, got %q", status)
				}
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				if _, err := os.Stat(filepath.Join(clonePath, "WORKFLOW.md")); err != nil {
					t.Fatalf("operator filesystem copy did not survive sweep: %v", err)
				}
			},
		},
		{
			name: "locally authored pre-commit hook",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				hookPath := filepath.Join(clonePath, ".git", "hooks", "pre-commit")
				if err := os.MkdirAll(filepath.Dir(hookPath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(hookPath, []byte("#!/bin/sh\necho local-hook\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				if status := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "status", "--porcelain", "--untracked-files=all", "--ignored")); status != "" {
					t.Fatalf("expected clean status with local pre-commit hook, got %q", status)
				}
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				raw, err := os.ReadFile(filepath.Join(clonePath, ".git", "hooks", "pre-commit"))
				if err != nil || string(raw) != "#!/bin/sh\necho local-hook\n" {
					t.Fatalf("locally authored pre-commit hook did not survive: %q, %v", raw, err)
				}
			},
		},
		{
			name: "edited pre-commit.sample hook",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				hookPath := filepath.Join(clonePath, ".git", "hooks", "pre-commit.sample")
				if err := os.MkdirAll(filepath.Dir(hookPath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(hookPath, []byte("#!/bin/sh\n# operator edited sample hook\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				if status := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "status", "--porcelain", "--untracked-files=all", "--ignored")); status != "" {
					t.Fatalf("expected clean status with edited pre-commit.sample, got %q", status)
				}
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				raw, err := os.ReadFile(filepath.Join(clonePath, ".git", "hooks", "pre-commit.sample"))
				if err != nil || string(raw) != "#!/bin/sh\n# operator edited sample hook\n" {
					t.Fatalf("edited pre-commit.sample hook did not survive: %q, %v", raw, err)
				}
			},
		},
		{
			name: "locally added custom.sample hook",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				hookPath := filepath.Join(clonePath, ".git", "hooks", "custom.sample")
				if err := os.MkdirAll(filepath.Dir(hookPath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(hookPath, []byte("#!/bin/sh\necho custom-sample\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				raw, err := os.ReadFile(filepath.Join(clonePath, ".git", "hooks", "custom.sample"))
				if err != nil || string(raw) != "#!/bin/sh\necho custom-sample\n" {
					t.Fatalf("locally added custom.sample hook did not survive: %q, %v", raw, err)
				}
			},
		},
		{
			name: "local core.hooksPath configuration",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				hookPath := filepath.Join(clonePath, ".git", "custom-hooks", "pre-commit")
				if err := os.MkdirAll(filepath.Dir(hookPath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(hookPath, []byte("#!/bin/sh\necho custom-hooks-path\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				runDoctorWorkflowSourceGit(t, clonePath, "config", "--local", "core.hooksPath", ".git/custom-hooks")
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				raw, err := os.ReadFile(filepath.Join(clonePath, ".git", "custom-hooks", "pre-commit"))
				if err != nil || string(raw) != "#!/bin/sh\necho custom-hooks-path\n" {
					t.Fatalf("custom hooksPath hook did not survive: %q, %v", raw, err)
				}
			},
		},
		{
			name: "interrupted staging with locally authored pre-commit hook",
			setup: func(t *testing.T, _, origin, workspaceRoot, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				staging := createInterruptedStagingWithIdentityFixture(t, workspaceRoot, "local-pre-commit-hook", clonePath, "prj_target", repo, origin, cloneURL)
				hookPath := filepath.Join(staging, "checkout", ".git", "hooks", "pre-commit")
				if err := os.MkdirAll(filepath.Dir(hookPath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(hookPath, []byte("#!/bin/sh\necho staging-hook\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				return map[string]struct{}{"prj_target": {}}, nil, nil
			},
			verifySurvived: func(t *testing.T, base, _ string) {
				hookPath := filepath.Join(base, "workspaces", workspace.CheckoutStagingPrefix+"local-pre-commit-hook", "checkout", ".git", "hooks", "pre-commit")
				raw, err := os.ReadFile(hookPath)
				if err != nil || string(raw) != "#!/bin/sh\necho staging-hook\n" {
					t.Fatalf("interrupted staging pre-commit hook did not survive: %q, %v", raw, err)
				}
			},
		},
		{
			name: "edited .git/info/exclude rules",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				excludePath := filepath.Join(clonePath, ".git", "info", "exclude")
				if err := os.MkdirAll(filepath.Dir(excludePath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(excludePath, []byte("# operator local ignore rules\n*.operator-only\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if status := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "status", "--porcelain", "--untracked-files=all", "--ignored")); status != "" {
					t.Fatalf("expected clean status with edited .git/info/exclude, got %q", status)
				}
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				raw, err := os.ReadFile(filepath.Join(clonePath, ".git", "info", "exclude"))
				if err != nil || string(raw) != "# operator local ignore rules\n*.operator-only\n" {
					t.Fatalf("edited .git/info/exclude did not survive: %q, %v", raw, err)
				}
			},
		},
		{
			name: "interrupted staging with edited .git/info/exclude rules",
			setup: func(t *testing.T, _, origin, workspaceRoot, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				staging := createInterruptedStagingWithIdentityFixture(t, workspaceRoot, "edited-info-exclude", clonePath, "prj_target", repo, origin, cloneURL)
				excludePath := filepath.Join(staging, "checkout", ".git", "info", "exclude")
				if err := os.MkdirAll(filepath.Dir(excludePath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(excludePath, []byte("# operator staging ignore rules\n*.staging-only\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return map[string]struct{}{"prj_target": {}}, nil, nil
			},
			verifySurvived: func(t *testing.T, base, _ string) {
				excludePath := filepath.Join(base, "workspaces", workspace.CheckoutStagingPrefix+"edited-info-exclude", "checkout", ".git", "info", "exclude")
				raw, err := os.ReadFile(excludePath)
				if err != nil || string(raw) != "# operator staging ignore rules\n*.staging-only\n" {
					t.Fatalf("interrupted staging .git/info/exclude did not survive: %q, %v", raw, err)
				}
			},
		},
		{
			name: "added .git/info/attributes rules",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				attributesPath := filepath.Join(clonePath, ".git", "info", "attributes")
				if err := os.MkdirAll(filepath.Dir(attributesPath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(attributesPath, []byte("*.unused-binary diff=operator-custom merge=ours\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if status := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "status", "--porcelain", "--untracked-files=all", "--ignored")); status != "" {
					t.Fatalf("expected clean status with .git/info/attributes, got %q", status)
				}
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				raw, err := os.ReadFile(filepath.Join(clonePath, ".git", "info", "attributes"))
				if err != nil || string(raw) != "*.unused-binary diff=operator-custom merge=ours\n" {
					t.Fatalf(".git/info/attributes did not survive: %q, %v", raw, err)
				}
			},
		},
		{
			name: "interrupted staging with added .git/info/attributes rules",
			setup: func(t *testing.T, _, origin, workspaceRoot, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				staging := createInterruptedStagingWithIdentityFixture(t, workspaceRoot, "added-info-attributes", clonePath, "prj_target", repo, origin, cloneURL)
				attributesPath := filepath.Join(staging, "checkout", ".git", "info", "attributes")
				if err := os.MkdirAll(filepath.Dir(attributesPath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(attributesPath, []byte("*.unused-staging diff=staging-custom\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return map[string]struct{}{"prj_target": {}}, nil, nil
			},
			verifySurvived: func(t *testing.T, base, _ string) {
				attributesPath := filepath.Join(base, "workspaces", workspace.CheckoutStagingPrefix+"added-info-attributes", "checkout", ".git", "info", "attributes")
				raw, err := os.ReadFile(attributesPath)
				if err != nil || string(raw) != "*.unused-staging diff=staging-custom\n" {
					t.Fatalf("interrupted staging .git/info/attributes did not survive: %q, %v", raw, err)
				}
			},
		},
		{
			name: "local core.attributesFile configuration",
			setup: func(t *testing.T, base, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				customAttrs := filepath.Join(base, "custom-attributes")
				if err := os.WriteFile(customAttrs, []byte("*.unused-ext merge=ours\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runDoctorWorkflowSourceGit(t, clonePath, "config", "--local", "core.attributesFile", customAttrs)
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "config", "--local", "--get", "core.attributesFile"))
				if got == "" {
					t.Fatalf("expected core.attributesFile config to survive")
				}
			},
		},
		{
			name: "local branch description in .git/config",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				branch := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "symbolic-ref", "--short", "HEAD"))
				runDoctorWorkflowSourceGit(t, clonePath, "config", "--local", "branch."+branch+".description", "operator branch notes\nkeep this description\n")
				if status := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "status", "--porcelain", "--untracked-files=all", "--ignored")); status != "" {
					t.Fatalf("expected clean status with branch description, got %q", status)
				}
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				branch := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "symbolic-ref", "--short", "HEAD"))
				got := runDoctorWorkflowSourceGit(t, clonePath, "config", "--local", "--get", "branch."+branch+".description")
				if strings.TrimRight(got, "\r\n") != "operator branch notes\nkeep this description" {
					t.Fatalf("branch description did not survive: got %q", got)
				}
			},
		},
		{
			name: "interrupted staging with local branch description in .git/config",
			setup: func(t *testing.T, _, origin, workspaceRoot, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				staging := createInterruptedStagingFixture(t, workspaceRoot, "branch-description", clonePath, "prj_target", repo, origin, cloneURL)
				stagedCheckout := filepath.Join(staging, "checkout")
				branch := strings.TrimSpace(runDoctorWorkflowSourceGit(t, stagedCheckout, "symbolic-ref", "--short", "HEAD"))
				runDoctorWorkflowSourceGit(t, stagedCheckout, "config", "--local", "branch."+branch+".description", "operator staging branch notes\n")
				return map[string]struct{}{"prj_target": {}}, nil, nil
			},
			verifySurvived: func(t *testing.T, base, _ string) {
				stagedCheckout := filepath.Join(base, "workspaces", workspace.CheckoutStagingPrefix+"branch-description", "checkout")
				branch := strings.TrimSpace(runDoctorWorkflowSourceGit(t, stagedCheckout, "symbolic-ref", "--short", "HEAD"))
				got := runDoctorWorkflowSourceGit(t, stagedCheckout, "config", "--local", "--get", "branch."+branch+".description")
				if strings.TrimSpace(got) != "operator staging branch notes" {
					t.Fatalf("interrupted staging branch description did not survive: got %q", got)
				}
			},
		},
		{
			name: "commit reachable only through second remote-tracking ref",
			setup: func(t *testing.T, base, origin, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				sibling := filepath.Join(base, "sibling")
				runDoctorWorkflowSourceGit(t, base, "clone", "-q", origin, sibling)
				if err := os.WriteFile(filepath.Join(sibling, "sibling-only.txt"), []byte("last copy of sibling commit\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runDoctorWorkflowSourceGit(t, sibling, "add", "sibling-only.txt")
				runDoctorWorkflowSourceGit(t, sibling, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "sibling only commit")
				siblingCommit := strings.TrimSpace(runDoctorWorkflowSourceGit(t, sibling, "rev-parse", "HEAD"))
				runDoctorWorkflowSourceGit(t, clonePath, "fetch", "-q", sibling, "HEAD:refs/remotes/sibling/main")
				if err := os.RemoveAll(sibling); err != nil {
					t.Fatal(err)
				}
				if got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "rev-parse", "--verify", "refs/remotes/sibling/main")); got != siblingCommit {
					t.Fatalf("refs/remotes/sibling/main = %q, want %q", got, siblingCommit)
				}
				if status := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "status", "--porcelain", "--untracked-files=all", "--ignored")); status != "" {
					t.Fatalf("expected clean status with second remote-tracking ref, got %q", status)
				}
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				siblingCommit := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "rev-parse", "--verify", "refs/remotes/sibling/main"))
				if siblingCommit == "" {
					t.Fatal("refs/remotes/sibling/main missing after sweep")
				}
				content := runDoctorWorkflowSourceGit(t, clonePath, "show", siblingCommit+":sibling-only.txt")
				if content != "last copy of sibling commit" {
					t.Fatalf("sibling commit content = %q, want %q", content, "last copy of sibling commit")
				}
			},
		},
		{
			name: "commit held only by FETCH_HEAD",
			setup: func(t *testing.T, base, origin, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				sibling := filepath.Join(base, "sibling-fetch-head")
				runDoctorWorkflowSourceGit(t, base, "clone", "-q", origin, sibling)
				if err := os.WriteFile(filepath.Join(sibling, "fetch-head-only.txt"), []byte("last copy in FETCH_HEAD\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runDoctorWorkflowSourceGit(t, sibling, "add", "fetch-head-only.txt")
				runDoctorWorkflowSourceGit(t, sibling, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "fetch head only commit")
				fetchedCommit := strings.TrimSpace(runDoctorWorkflowSourceGit(t, sibling, "rev-parse", "HEAD"))
				runDoctorWorkflowSourceGit(t, clonePath, "fetch", "-q", sibling, "HEAD")
				if err := os.RemoveAll(sibling); err != nil {
					t.Fatal(err)
				}
				if got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "rev-parse", "--verify", "FETCH_HEAD")); got != fetchedCommit {
					t.Fatalf("FETCH_HEAD = %q, want %q", got, fetchedCommit)
				}
				if status := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "status", "--porcelain", "--untracked-files=all", "--ignored")); status != "" {
					t.Fatalf("expected clean status with FETCH_HEAD commit, got %q", status)
				}
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				fetchedCommit := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "rev-parse", "--verify", "FETCH_HEAD"))
				if fetchedCommit == "" {
					t.Fatal("FETCH_HEAD missing after sweep")
				}
				content := runDoctorWorkflowSourceGit(t, clonePath, "show", fetchedCommit+":fetch-head-only.txt")
				if content != "last copy in FETCH_HEAD" {
					t.Fatalf("FETCH_HEAD commit content = %q, want %q", content, "last copy in FETCH_HEAD")
				}
			},
		},
		{
			name: "recovered blob under .git/lost-found",
			setup: func(t *testing.T, base, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				const recoveredContent = "recovered operator blob bytes\nkeep this intact\n"
				sourceFile := filepath.Join(base, "dangling-blob-input.txt")
				if err := os.WriteFile(sourceFile, []byte(recoveredContent), 0o600); err != nil {
					t.Fatal(err)
				}
				blobOID := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "hash-object", "-w", sourceFile))
				if err := os.Remove(sourceFile); err != nil {
					t.Fatal(err)
				}
				runDoctorWorkflowSourceGit(t, clonePath, "fsck", "--lost-found")
				recoveredPath := filepath.Join(clonePath, ".git", "lost-found", "other", blobOID)
				got, err := os.ReadFile(recoveredPath)
				if err != nil {
					t.Fatalf("expected recovered blob at %s: %v", recoveredPath, err)
				}
				if string(got) != recoveredContent {
					t.Fatalf("recovered blob before sweep = %q, want %q", string(got), recoveredContent)
				}
				if status := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "status", "--porcelain", "--untracked-files=all", "--ignored")); status != "" {
					t.Fatalf("expected clean status with .git/lost-found recovery data, got %q", status)
				}
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				const recoveredContent = "recovered operator blob bytes\nkeep this intact\n"
				otherDir := filepath.Join(clonePath, ".git", "lost-found", "other")
				entries, err := os.ReadDir(otherDir)
				if err != nil {
					t.Fatalf("read .git/lost-found/other after sweep: %v", err)
				}
				if len(entries) != 1 {
					t.Fatalf("expected 1 recovered blob in %s, got %d", otherDir, len(entries))
				}
				got, err := os.ReadFile(filepath.Join(otherDir, entries[0].Name()))
				if err != nil {
					t.Fatalf("read recovered blob after sweep: %v", err)
				}
				if string(got) != recoveredContent {
					t.Fatalf("recovered blob after sweep = %q, want %q", string(got), recoveredContent)
				}
			},
		},
		{
			name: "staged content in alternate index under .git/index.saved",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				const altContent = "alternate index staged bytes\npreserve this blob\n"
				altFile := filepath.Join(clonePath, "alt-staged.txt")
				if err := os.WriteFile(altFile, []byte(altContent), 0o600); err != nil {
					t.Fatal(err)
				}
				altIndex := filepath.Join(clonePath, ".git", "index.saved")
				addCmd := exec.CommandContext(t.Context(), "git", "add", "alt-staged.txt")
				addCmd.Dir = clonePath
				addCmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+altIndex)
				if out, err := addCmd.CombinedOutput(); err != nil {
					t.Fatalf("git add with alternate index failed: %v\n%s", err, out)
				}
				if err := os.Remove(altFile); err != nil {
					t.Fatal(err)
				}
				if status := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "status", "--porcelain", "--untracked-files=all", "--ignored")); status != "" {
					t.Fatalf("expected clean default worktree/index status, got %q", status)
				}
				showCmd := exec.CommandContext(t.Context(), "git", "show", ":alt-staged.txt")
				showCmd.Dir = clonePath
				showCmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+altIndex)
				beforeOut, err := showCmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git show from alternate index before sweep failed: %v\n%s", err, beforeOut)
				}
				if string(beforeOut) != altContent {
					t.Fatalf("alternate index content before sweep = %q, want %q", string(beforeOut), altContent)
				}
				return nil, nil, nil
			},
			verifySurvived: func(t *testing.T, _, clonePath string) {
				const altContent = "alternate index staged bytes\npreserve this blob\n"
				altIndex := filepath.Join(clonePath, ".git", "index.saved")
				showCmd := exec.CommandContext(t.Context(), "git", "show", ":alt-staged.txt")
				showCmd.Dir = clonePath
				showCmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+altIndex)
				afterOut, err := showCmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git show from alternate index after sweep failed: %v\n%s", err, afterOut)
				}
				if string(afterOut) != altContent {
					t.Fatalf("alternate index content after sweep = %q, want %q", string(afterOut), altContent)
				}
			},
		},
		{
			name:        "clean detached runner clone retires",
			wantRetired: true,
		},
		{
			name: "clean detached runner clone after origin fetch retires",
			setup: func(t *testing.T, _, origin, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				runDoctorWorkflowSourceGit(t, clonePath, "remote", "set-url", "origin", origin)
				runDoctorWorkflowSourceGit(t, clonePath, "fetch", "-q", "origin")
				runDoctorWorkflowSourceGit(t, clonePath, "remote", "set-url", "origin", cloneURL)
				if _, err := os.Stat(filepath.Join(clonePath, ".git", "FETCH_HEAD")); err != nil {
					t.Fatalf("expected FETCH_HEAD after origin fetch: %v", err)
				}
				return nil, nil, nil
			},
			wantRetired: true,
		},
		{
			name: "clean detached runner clone with initialized submodule and stock hooks retires",
			setup: func(t *testing.T, base, origin, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				subOrigin := initRetentionOriginRepo(t, filepath.Join(base, "sub-origin"))
				runDoctorWorkflowSourceGit(t, origin, "-c", "protocol.file.allow=always", "submodule", "add", subOrigin, "deps/sub")
				runDoctorWorkflowSourceGit(t, origin, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "add submodule")

				runDoctorWorkflowSourceGit(t, clonePath, "remote", "set-url", "origin", origin)
				runDoctorWorkflowSourceGit(t, clonePath, "pull", "--ff-only", "origin")
				runDoctorWorkflowSourceGit(t, clonePath, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive")
				runDoctorWorkflowSourceGit(t, clonePath, "remote", "set-url", "origin", cloneURL)

				subHooksDir := filepath.Join(clonePath, ".git", "modules", "deps", "sub", "hooks")
				entries, err := os.ReadDir(subHooksDir)
				if err != nil {
					t.Fatalf("read submodule hooks dir: %v", err)
				}
				hasSampleHook := false
				for _, entry := range entries {
					if strings.HasSuffix(entry.Name(), ".sample") {
						hasSampleHook = true
						break
					}
				}
				if !hasSampleHook {
					t.Fatalf("expected initialized submodule to contain stock .sample hooks in %s", subHooksDir)
				}
				if status := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "status", "--porcelain", "--untracked-files=all", "--ignored")); status != "" {
					t.Fatalf("expected clean parent status with initialized submodule, got %q", status)
				}
				return nil, nil, nil
			},
			wantRetired: true,
		},
		{
			name: "edited .git/description",
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				descPath := filepath.Join(clonePath, ".git", "description")
				if err := os.WriteFile(descPath, []byte("Operator custom repository description\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if status := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "status", "--porcelain", "--untracked-files=all", "--ignored")); status != "" {
					t.Fatalf("expected clean status with edited .git/description, got %q", status)
				}
				return nil, nil, nil
			},
			wantRetired: false,
			verifySurvived: func(t *testing.T, _, clonePath string) {
				raw, err := os.ReadFile(filepath.Join(clonePath, ".git", "description"))
				if err != nil {
					t.Fatalf("edited .git/description did not survive detach: %v", err)
				}
				if string(raw) != "Operator custom repository description\n" {
					t.Fatalf("edited .git/description = %q, want %q", string(raw), "Operator custom repository description\n")
				}
			},
		},
		{
			name: "clean detached runner clone with origin annotated tag retires",
			setupOrigin: func(t *testing.T, origin string) {
				runDoctorWorkflowSourceGit(t, origin, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "tag.gpgsign=false", "tag", "-a", "v1.0.0", "-m", "origin release tag", "HEAD")
			},
			setup: func(t *testing.T, _, _, _, clonePath string) (map[string]struct{}, workspace.ProcessSource, func()) {
				tagOID := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "rev-parse", "--verify", "refs/tags/v1.0.0"))
				if got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, clonePath, "cat-file", "-t", tagOID)); got != "tag" {
					t.Fatalf("provisioned tag object type = %q, want tag", got)
				}
				return nil, nil, nil
			},
			wantRetired: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			origin := initRetentionOriginRepo(t, filepath.Join(base, "origin"))
			if tc.setupOrigin != nil {
				tc.setupOrigin(t, origin)
			}
			workspaceRoot := filepath.Join(base, "workspaces")
			if err := os.MkdirAll(workspaceRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			target := globalconfig.Project{ID: "prj_target", Workdir: filepath.Join(workspaceRoot, "prj_target")}
			if err := prepareRunnerCheckoutWithClone(t.Context(), target, cloneURL, cloneOriginForRetentionTest(t, origin, cloneURL)); err != nil {
				t.Fatalf("prepareRunnerCheckoutWithClone() error = %v", err)
			}

			var activeIDs map[string]struct{}
			scanner := workspace.ProcessSource(func(context.Context, string) ([]int, error) { return nil, nil })
			if tc.setup != nil {
				var customScanner workspace.ProcessSource
				var cleanup func()
				activeIDs, customScanner, cleanup = tc.setup(t, base, origin, workspaceRoot, target.Workdir)
				if cleanup != nil {
					defer cleanup()
				}
				if customScanner != nil {
					scanner = customScanner
				}
			}

			ctx := workspace.WithProcessSource(t.Context(), scanner)
			report, err := workspace.SweepProjectCheckouts(ctx, workspace.RetentionRequest{
				Now: time.Now().UTC(),
				ProjectCheckouts: &workspace.ProjectCheckoutRetention{
					WorkspaceRoot:    workspaceRoot,
					ActiveProjectIDs: activeIDs,
				},
			}, nil)
			if err != nil {
				t.Fatalf("SweepProjectCheckouts() error = %v", err)
			}
			if tc.wantRetired {
				if report.Clones.Count != 1 || report.Clones.Bytes <= 0 {
					t.Fatalf("retired clones = %+v, want count=1 and bytes>0", report.Clones)
				}
				if _, err := os.Lstat(target.Workdir); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("retired clone still exists: %v", err)
				}
				return
			}
			if report.Clones.Count != 0 || report.Staging.Count != 0 {
				t.Fatalf("preserved directory was retired: %+v", report)
			}
			if tc.verifySurvived != nil {
				tc.verifySurvived(t, base, target.Workdir)
			} else if _, err := os.Stat(filepath.Join(target.Workdir, ".git")); err != nil {
				t.Fatalf("preserved clone disappeared: %v", err)
			}
		})
	}
}

func TestRunnerCheckoutRetentionViaRunnerSweepRetention(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-git checkout retention sweep integration test in -short mode")
	}
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	origin := initRetentionOriginRepo(t, filepath.Join(base, "origin"))
	runDoctorWorkflowSourceGit(t, origin, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "tag.gpgsign=false", "tag", "-a", "v1.0.0", "-m", "origin release tag", "HEAD")
	runDoctorWorkflowSourceGit(t, origin, "tag", "v1.0.0-lw", "HEAD")
	workspaceRoot := filepath.Join(base, "workspaces")
	if err := os.MkdirAll(workspaceRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	const (
		repo     = "example-org/example-project"
		cloneURL = "https://github.com/" + repo + ".git"
	)
	activeProject := globalconfig.Project{ID: "prj_active", Workdir: filepath.Join(workspaceRoot, "prj_active")}
	detachedProject := globalconfig.Project{ID: "prj_detached", Workdir: filepath.Join(workspaceRoot, "prj_detached")}
	baseClone := cloneOriginForRetentionTest(t, origin, cloneURL)
	if err := prepareRunnerCheckoutWithClone(t.Context(), activeProject, cloneURL, baseClone); err != nil {
		t.Fatal(err)
	}
	if err := prepareRunnerCheckoutWithClone(t.Context(), detachedProject, cloneURL, baseClone); err != nil {
		t.Fatal(err)
	}
	interruptedStaging := createInterruptedStagingWithIdentityFixture(t, workspaceRoot, "interrupted", detachedProject.Workdir, detachedProject.ID, repo, origin, cloneURL)
	borrowedSamePrefix := filepath.Join(workspaceRoot, workspace.CheckoutStagingPrefix+"operator")
	if err := baseClone(t.Context(), cloneURL, borrowedSamePrefix); err != nil {
		t.Fatal(err)
	}

	noProcs := workspace.ProcessSource(func(context.Context, string) ([]int, error) { return nil, nil })
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	backend, err := workspace.NewLocalGitContext(t.Context(), workspace.LocalGitOptions{
		Root:          filepath.Join(activeProject.Workdir, ".detent", "workspaces"),
		SourceRoot:    activeProject.Workdir,
		ProcessSource: noProcs,
		Logger:        logger,
	})
	if err != nil {
		t.Fatalf("NewLocalGitContext() error = %v", err)
	}
	run, err := runnerpkg.NewRunner(runnerpkg.Dependencies{
		ProjectID:     activeProject.ID,
		Workflow:      workflowconfig.Workflow{},
		Workspace:     backend,
		AgentBackend:  stubConversationBackend{},
		ProcessSource: noProcs,
		Logger:        logger,
		ProjectCheckoutRetention: func() *workspace.ProjectCheckoutRetention {
			return &workspace.ProjectCheckoutRetention{
				WorkspaceRoot:    workspaceRoot,
				ActiveWorkdirs:   map[string]struct{}{canonicalCheckoutPath(activeProject.Workdir): {}},
				ActiveProjectIDs: map[string]struct{}{activeProject.ID: {}},
			}
		},
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	totals, err := run.SweepRetention(t.Context(), workspace.RetentionRequest{Now: time.Now().UTC()})
	if err != nil {
		t.Fatalf("Runner.SweepRetention() error = %v", err)
	}
	if totals.Clones.Count != 1 || totals.Clones.Bytes <= 0 {
		t.Fatalf("RetentionTotals.Clones = %+v, want 1 clone with bytes > 0", totals.Clones)
	}
	if totals.Staging.Count != 1 || totals.Staging.Bytes <= 0 {
		t.Fatalf("RetentionTotals.Staging = %+v, want 1 staging dir with bytes > 0", totals.Staging)
	}
	if _, err := os.Lstat(detachedProject.Workdir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("detached clone still exists after Runner.SweepRetention: %v", err)
	}
	if _, err := os.Lstat(interruptedStaging); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("interrupted staging still exists after Runner.SweepRetention: %v", err)
	}
	if _, err := os.Stat(activeProject.Workdir); err != nil {
		t.Fatalf("active project clone disappeared: %v", err)
	}
	if _, err := os.Stat(borrowedSamePrefix); err != nil {
		t.Fatalf("same-prefix borrowed checkout disappeared: %v", err)
	}
	if !strings.Contains(logs.String(), "workspace retention sweep") {
		t.Fatalf("expected workspace retention sweep log, got:\n%s", logs.String())
	}
}

func TestRunnerCheckoutRetentionBoundedPasses(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-git checkout retention bounded passes integration test in -short mode")
	}
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	origin := initRetentionOriginRepo(t, filepath.Join(base, "origin"))
	runDoctorWorkflowSourceGit(t, origin, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "tag.gpgsign=false", "tag", "-a", "v1.0.0", "-m", "origin release tag", "HEAD")
	runDoctorWorkflowSourceGit(t, origin, "tag", "v1.0.0-lw", "HEAD")
	workspaceRoot := filepath.Join(base, "workspaces")
	if err := os.MkdirAll(workspaceRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	const cloneURL = "https://github.com/example-org/example-project.git"
	for _, id := range []string{"prj_1", "prj_2", "prj_3", "prj_4", "prj_5"} {
		selected := globalconfig.Project{ID: id, Workdir: filepath.Join(workspaceRoot, id)}
		if err := prepareRunnerCheckoutWithClone(t.Context(), selected, cloneURL, cloneOriginForRetentionTest(t, origin, cloneURL)); err != nil {
			t.Fatalf("prepare %s: %v", id, err)
		}
	}
	operatorDirs := make([]string, 0, 10)
	for _, name := range []string{"op_01", "op_02", "op_03", "op_04", "op_05", "op_06", "op_07", "op_08", "op_09", "op_10"} {
		dir := filepath.Join(workspaceRoot, name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		operatorDirs = append(operatorDirs, dir)
	}

	ctx := workspace.WithProcessSource(t.Context(), func(context.Context, string) ([]int, error) { return nil, nil })
	totalRetired := 0
	var totalBytes int64
	passes := 0
	totalScanned := 0
	maxScanned := 0
	lastScanned := 2
	for passes < 25 && (totalRetired < 5 || lastScanned == 2) {
		passes++
		report, err := workspace.SweepProjectCheckouts(ctx, workspace.RetentionRequest{
			Now: time.Now().UTC(),
			ProjectCheckouts: &workspace.ProjectCheckoutRetention{
				WorkspaceRoot: workspaceRoot,
				Budget:        2,
			},
		}, nil)
		if err != nil {
			t.Fatalf("pass %d error = %v", passes, err)
		}
		if report.Scanned > 2 {
			t.Fatalf("pass %d examined %d entries, want <= 2", passes, report.Scanned)
		}
		if report.Clones.Count > 2 {
			t.Fatalf("pass %d retired %d clones, want <= 2", passes, report.Clones.Count)
		}
		if report.Scanned > maxScanned {
			maxScanned = report.Scanned
		}
		lastScanned = report.Scanned
		totalScanned += report.Scanned
		totalRetired += report.Clones.Count
		totalBytes += report.Clones.Bytes
	}
	if totalRetired != 5 || totalBytes <= 0 {
		t.Fatalf("bounded passes retired %d clones (%d bytes) in %d passes, want 5 clones", totalRetired, totalBytes, passes)
	}
	if maxScanned != 2 {
		t.Fatalf("max entries examined per pass = %d, want 2", maxScanned)
	}
	if totalScanned < 15 || passes < 8 {
		t.Fatalf("bounded passes examined %d entries across %d passes, expected at least 15 entries over >= 8 passes with budget 2", totalScanned, passes)
	}
	for _, dir := range operatorDirs {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("operator directory %s did not survive bounded passes: %v", dir, err)
		}
	}
}

func TestRunnerProjectsProvisionDetachAndRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-git runner provision detach and restart integration test in -short mode")
	}
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	originAlpha := initRetentionOriginRepo(t, filepath.Join(base, "origin-alpha"))
	runDoctorWorkflowSourceGit(t, originAlpha, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "tag.gpgsign=false", "tag", "-a", "v1.0.0", "-m", "alpha release tag", "HEAD")
	originBeta := initRetentionOriginRepo(t, filepath.Join(base, "origin-beta"))
	originBorrowed := initRetentionOriginRepo(t, filepath.Join(base, "origin-borrowed"))
	workspaceRoot := filepath.Join(base, "workspaces")
	if err := os.MkdirAll(workspaceRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	const (
		alphaRepo    = "example-org/alpha"
		betaRepo     = "example-org/beta"
		borrowedRepo = "example-org/borrowed"
		alphaURL     = "https://github.com/" + alphaRepo + ".git"
		betaURL      = "https://github.com/" + betaRepo + ".git"
		borrowedURL  = "https://github.com/" + borrowedRepo + ".git"
	)

	borrowedCheckout := filepath.Join(workspaceRoot, "operator-borrowed")
	if err := cloneOriginForRetentionTest(t, originBorrowed, borrowedURL)(t.Context(), borrowedURL, borrowedCheckout); err != nil {
		t.Fatal(err)
	}
	samePrefixBorrowed := filepath.Join(workspaceRoot, workspace.CheckoutStagingPrefix+"backup")
	if err := cloneOriginForRetentionTest(t, originBorrowed, borrowedURL)(t.Context(), borrowedURL, samePrefixBorrowed); err != nil {
		t.Fatal(err)
	}
	interruptedStaging := createInterruptedStagingWithIdentityFixture(t, workspaceRoot, "stale", filepath.Join(workspaceRoot, "prj_alpha"), "prj_alpha", alphaRepo, originAlpha, alphaURL)
	packedLocalTagStaging := createInterruptedStagingFixture(t, workspaceRoot, "packed-local-tag", filepath.Join(workspaceRoot, "prj_beta"), "prj_beta", betaRepo, originBeta, betaURL)
	packedLocalTagCheckout := filepath.Join(packedLocalTagStaging, "checkout")
	runDoctorWorkflowSourceGit(t, packedLocalTagCheckout, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "tag.gpgsign=false", "tag", "-a", "local-packed-ann", "-m", "preserve packed local tag", "origin/HEAD")
	runDoctorWorkflowSourceGit(t, packedLocalTagCheckout, "pack-refs")
	packedLocalTagOID := strings.TrimSpace(runDoctorWorkflowSourceGit(t, packedLocalTagCheckout, "rev-parse", "--verify", "refs/tags/local-packed-ann"))
	if _, err := os.Stat(filepath.Join(packedLocalTagCheckout, ".git", "refs", "tags", "local-packed-ann")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected git pack-refs to pack local tag ref, stat err = %v", err)
	}
	if got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, packedLocalTagCheckout, "rev-list", "--count", "HEAD", "--all", "--reflog", "--not", "--remotes")); got != "0" {
		t.Fatalf("expected zero unpublished commits for packed local tag on origin/HEAD, got %q", got)
	}

	var mu sync.Mutex
	assigned := []tracker.ProjectID{"prj_alpha", "prj_beta"}
	repos := map[tracker.ProjectID]string{
		"prj_alpha": alphaRepo,
		"prj_beta":  betaRepo,
	}

	identityDir := filepath.Join(base, "identity")
	if err := os.MkdirAll(identityDir, 0o700); err != nil {
		t.Fatal(err)
	}
	identityPath := filepath.Join(identityDir, "runner-identity.json")

	var file runnerauth.File
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		currentAssigned := slices.Clone(assigned)
		mu.Unlock()
		switch {
		case r.URL.Path == "/api/v1/runners/me" || strings.HasSuffix(r.URL.Path, "/runners/"+file.Identity.RunnerID) || strings.HasSuffix(r.URL.Path, "/identity"):
			resp := file.Identity
			resp.ProjectIDs = currentAssigned
			_ = json.NewEncoder(w).Encode(resp)
		case strings.HasSuffix(r.URL.Path, "/projects/prj_alpha"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"project_id":      "prj_alpha",
				"organization_id": "org_example",
				"repository":      repos["prj_alpha"],
				"clone_url":       alphaURL,
			})
		case strings.HasSuffix(r.URL.Path, "/projects/prj_beta"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"project_id":      "prj_beta",
				"organization_id": "org_example",
				"repository":      repos["prj_beta"],
				"clone_url":       betaURL,
			})
		case strings.HasSuffix(r.URL.Path, "/features") || strings.Contains(r.URL.Path, "capabilit") || r.URL.Path == "/api/v1/hub":
			_ = json.NewEncoder(w).Encode(map[string]any{"features": []string{tracker.NativeProjectCheckoutCapability}})
		case strings.HasSuffix(r.URL.Path, "/policy/observed") || strings.HasSuffix(r.URL.Path, "/policy-observations") || strings.HasSuffix(r.URL.Path, "/policy"):
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	file, err = runnerauth.Initialize(identityPath, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	file.Identity.OrganizationID = "org_example"
	file.Identity.ProjectIDs = slices.Clone(assigned)
	file.Identity.Operations = []string{runnerauth.Read}
	file.Identity.ExpiresAt = time.Now().Add(runnerauth.CredentialTTL)
	if err := runnerauth.Save(identityPath, file); err != nil {
		t.Fatal(err)
	}

	makeProjects := func(t *testing.T, logs *bytes.Buffer) (*runnerProjects, *hubclient.Scheduler, *globalconfig.Config, *atomic.Int32) {
		t.Helper()
		logger := slog.New(slog.NewTextHandler(logs, nil))
		cfg := globalconfig.Config{
			WorkspaceRoot: workspaceRoot,
		}
		cfg.Client.URL = server.URL
		cfg.Client.OrganizationID = "org_example"
		cfg.Client.IdentityFile = identityPath
		client, err := hubclient.New(hubclient.Config{URL: server.URL, IdentityFile: identityPath})
		if err != nil {
			t.Fatal(err)
		}
		applied := cfg
		var runtimeCalls atomic.Int32
		var scheduler *hubclient.Scheduler
		p := &runnerProjects{
			client: client,
			cfg:    cfg,
			setup:  project.NewRunnerSetup(file.Identity.RunnerID, nil, logger),
			logger: logger,
			checks: map[string]runnerauth.LocalChecks{},
			runtime: func() globalconfig.Config {
				runtimeCalls.Add(1)
				return applied
			},
			apply: func(_ context.Context, next globalconfig.Config) error {
				applied = next
				return nil
			},
			checkout: func(ctx context.Context, selected globalconfig.Project, cloneURL string) error {
				origin := originAlpha
				if cloneURL == betaURL {
					origin = originBeta
				}
				return prepareRunnerCheckoutWithClone(ctx, selected, cloneURL, cloneOriginForRetentionTest(t, origin, cloneURL))
			},
			inspect: func(ctx context.Context, cfg globalconfig.Config, name string, emit ...func(runnerauth.LocalChecks)) runnerauth.LocalChecks {
				checks := runnerauth.LocalChecks{
					Checkout:      "passed",
					Configuration: "passed",
					Doctor:        "passed",
					Provider:      "passed",
					Setup:         "passed",
				}
				for _, fn := range emit {
					fn(checks)
				}
				return checks
			},
		}
		scheduler, err = hubclient.NewScheduler(client, hubclient.SchedulerConfig{
			Machine:                  hubclient.Machine{ID: file.Identity.MachineID, Hostname: "host", Capacity: 2, Version: "test"},
			HeartbeatInterval:        time.Second,
			LeaseTTL:                 5 * time.Second,
			ProjectCheckoutRetention: func() *workspace.ProjectCheckoutRetention { return p.checkoutRetentionScope(scheduler) },
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			p.mu.Lock()
			runs := make([]*runnerProjectPreparation, 0, len(p.preparing))
			for _, run := range p.preparing {
				if run != nil {
					run.cancel()
					runs = append(runs, run)
				}
			}
			p.mu.Unlock()
			for _, run := range runs {
				<-run.done
			}
		})
		return p, scheduler, &applied, &runtimeCalls
	}

	ctx := workspace.WithProcessSource(t.Context(), func(context.Context, string) ([]int, error) { return nil, nil })

	var logs bytes.Buffer
	p, scheduler, applied, runtimeCalls := makeProjects(t, &logs)

	// Step 1: Provision both projects and reconcile interrupted staging.
	testenv.WaitUntil(t, ctx, func() error {
		p.lastRefresh = time.Time{}
		if err := p.refresh(ctx, scheduler); err != nil {
			return err
		}
		p.mu.Lock()
		preparing := len(p.preparing)
		p.mu.Unlock()
		if len(applied.Projects) != 2 || preparing > 0 {
			return errors.New("waiting for both projects to finish preparation")
		}
		return nil
	})
	if problems := p.reportedProblems(); len(problems) > 0 {
		t.Fatalf("unexpected setup problems during provisioning: %+v\nlogs:\n%s", problems, logs.String())
	}

	alphaWorkdir := filepath.Join(workspaceRoot, "prj_alpha")
	betaWorkdir := filepath.Join(workspaceRoot, "prj_beta")
	if _, err := os.Lstat(interruptedStaging); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("interrupted staging was not reconciled: %v", err)
	}
	if _, err := os.Stat(samePrefixBorrowed); err != nil {
		t.Fatalf("same-prefix borrowed checkout did not survive provisioning: %v", err)
	}
	for _, dir := range []string{alphaWorkdir, betaWorkdir} {
		if _, err := os.Stat(filepath.Join(dir, ".git", workspace.CheckoutIdentityFile)); err != nil {
			t.Fatalf("provisioned clone %s missing creation identity: %v", dir, err)
		}
	}

	// Steady-state checkoutRetentionScope reuses cached membership without re-enumerating runtime projects.
	beforeScopeCalls := runtimeCalls.Load()
	scope1 := p.checkoutRetentionScope(scheduler)
	scope2 := p.checkoutRetentionScope(scheduler)
	if scope1 == nil || scope2 == nil {
		t.Fatal("expected non-nil checkout retention scope")
	}
	if got := runtimeCalls.Load() - beforeScopeCalls; got != 0 {
		t.Fatalf("checkoutRetentionScope() called runtime %d times on unchanged assignments, want 0", got)
	}
	if !scope1.IsProjectActive("prj_alpha") || !scope1.IsWorkdirActive(alphaWorkdir) {
		t.Fatalf("expected prj_alpha and %s to be active in cached retention scope", alphaWorkdir)
	}

	betaLinkedWorktree := filepath.Join(base, "beta-linked-worktree")
	runDoctorWorkflowSourceGit(t, betaWorkdir, "worktree", "add", "--detach", betaLinkedWorktree, "HEAD")

	// Step 2: Detach prj_alpha while prj_beta remains assigned.
	mu.Lock()
	assigned = []tracker.ProjectID{"prj_beta"}
	mu.Unlock()
	p.lastRefresh = time.Time{}
	if err := p.refresh(ctx, scheduler); err != nil {
		t.Fatalf("refresh after detaching prj_alpha: %v", err)
	}
	if _, err := os.Lstat(alphaWorkdir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("detached prj_alpha clone still exists: %v\nlogs:\n%s", err, logs.String())
	}
	if last := p.lastRetentionTotals(); last.Clones.Count != 1 || last.Clones.Bytes <= 0 {
		t.Fatalf("expected prj_alpha retirement totals, got %+v", last)
	}
	if _, err := os.Stat(betaWorkdir); err != nil {
		t.Fatalf("active prj_beta clone disappeared: %v", err)
	}
	if _, err := os.Stat(borrowedCheckout); err != nil {
		t.Fatalf("borrowed checkout disappeared: %v", err)
	}

	// Step 3: Detach prj_beta while its linked worktree is still live, then restart runner.
	mu.Lock()
	assigned = nil
	mu.Unlock()

	var restartLogs bytes.Buffer
	restarted, restartedScheduler, _, _ := makeProjects(t, &restartLogs)
	restarted.lastRefresh = time.Time{}
	if err := restarted.refresh(ctx, restartedScheduler); err != nil {
		t.Fatalf("restarted refresh with live linked worktree: %v", err)
	}
	if _, err := os.Stat(betaWorkdir); err != nil {
		t.Fatalf("prj_beta clone with live linked worktree did not survive restart: %v", err)
	}
	if _, err := os.Stat(filepath.Join(betaLinkedWorktree, "WORKFLOW.md")); err != nil {
		t.Fatalf("live linked worktree did not survive restart: %v", err)
	}

	// Remove the linked worktree; next retention pass on restarted runner retires prj_beta.
	runDoctorWorkflowSourceGit(t, betaWorkdir, "worktree", "remove", betaLinkedWorktree)
	restarted.lastRefresh = time.Time{}
	if err := restarted.refresh(ctx, restartedScheduler); err != nil {
		t.Fatalf("restarted refresh after worktree removal: %v", err)
	}
	if _, err := os.Lstat(betaWorkdir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("detached prj_beta clone still exists after worktree removal: %v", err)
	}
	if last := restarted.lastRetentionTotals(); last.Clones.Count != 1 || last.Clones.Bytes <= 0 {
		t.Fatalf("expected prj_beta retirement totals after restart, got %+v", last)
	}
	if !strings.Contains(restartLogs.String(), "workspace retention sweep") {
		t.Fatalf("expected reclaimed bytes logged on restart, got:\n%s", restartLogs.String())
	}
	if _, err := os.Stat(borrowedCheckout); err != nil {
		t.Fatalf("borrowed checkout did not survive full lifecycle: %v", err)
	}
	if _, err := os.Stat(samePrefixBorrowed); err != nil {
		t.Fatalf("same-prefix borrowed checkout did not survive full lifecycle: %v", err)
	}
	if _, err := os.Stat(packedLocalTagCheckout); err != nil {
		t.Fatalf("interrupted staging with packed local tag did not survive restart: %v", err)
	}
	if got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, packedLocalTagCheckout, "rev-parse", "--verify", "refs/tags/local-packed-ann")); got != packedLocalTagOID {
		t.Fatalf("packed local tag OID after restart = %q, want %q", got, packedLocalTagOID)
	}
	if got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, packedLocalTagCheckout, "cat-file", "-t", packedLocalTagOID)); got != "tag" {
		t.Fatalf("packed local tag object type after restart = %q, want tag", got)
	}
	if got := strings.TrimSpace(runDoctorWorkflowSourceGit(t, packedLocalTagCheckout, "for-each-ref", "--format=%(contents)", "refs/tags/local-packed-ann")); got != "preserve packed local tag" {
		t.Fatalf("packed local tag message after restart = %q, want %q", got, "preserve packed local tag")
	}

	t.Run("preserves clone adopted by second project while sweep waits on common-dir lock", func(t *testing.T) {
		subBase, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		subOrigin := initRetentionOriginRepo(t, filepath.Join(subBase, "origin"))
		subWorkspaceRoot := filepath.Join(subBase, "workspaces")
		if err := os.MkdirAll(subWorkspaceRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		const (
			sharedRepo = "example-org/shared-adopt"
			sharedURL  = "https://github.com/" + sharedRepo + ".git"
		)

		var subMu sync.Mutex
		subAssigned := []tracker.ProjectID{"prj_adopt_a"}
		subIdentityDir := filepath.Join(subBase, "identity")
		if err := os.MkdirAll(subIdentityDir, 0o700); err != nil {
			t.Fatal(err)
		}
		subIdentityPath := filepath.Join(subIdentityDir, "runner-identity.json")
		var subFile runnerauth.File
		subServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			subMu.Lock()
			currentAssigned := slices.Clone(subAssigned)
			subMu.Unlock()
			switch {
			case r.URL.Path == "/api/v1/runners/me" || strings.HasSuffix(r.URL.Path, "/runners/"+subFile.Identity.RunnerID) || strings.HasSuffix(r.URL.Path, "/identity"):
				resp := subFile.Identity
				resp.ProjectIDs = currentAssigned
				_ = json.NewEncoder(w).Encode(resp)
			case strings.HasSuffix(r.URL.Path, "/projects/prj_adopt_a"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"project_id":      "prj_adopt_a",
					"organization_id": "org_example",
					"repository":      sharedRepo,
					"clone_url":       sharedURL,
				})
			case strings.HasSuffix(r.URL.Path, "/projects/prj_adopt_b"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"project_id":      "prj_adopt_b",
					"organization_id": "org_example",
					"repository":      sharedRepo,
					"clone_url":       sharedURL,
				})
			case strings.HasSuffix(r.URL.Path, "/features") || strings.Contains(r.URL.Path, "capabilit") || r.URL.Path == "/api/v1/hub":
				_ = json.NewEncoder(w).Encode(map[string]any{"features": []string{tracker.NativeProjectCheckoutCapability}})
			case strings.HasSuffix(r.URL.Path, "/policy/observed") || strings.HasSuffix(r.URL.Path, "/policy-observations") || strings.HasSuffix(r.URL.Path, "/policy") || strings.HasSuffix(r.URL.Path, "/release"):
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		}))
		defer subServer.Close()

		subFile, err = runnerauth.Initialize(subIdentityPath, subServer.URL)
		if err != nil {
			t.Fatal(err)
		}
		subFile.Identity.OrganizationID = "org_example"
		subFile.Identity.ProjectIDs = slices.Clone(subAssigned)
		subFile.Identity.Operations = []string{runnerauth.Read}
		subFile.Identity.ExpiresAt = time.Now().Add(runnerauth.CredentialTTL)
		if err := runnerauth.Save(subIdentityPath, subFile); err != nil {
			t.Fatal(err)
		}

		subClient, err := hubclient.New(hubclient.Config{URL: subServer.URL, IdentityFile: subIdentityPath})
		if err != nil {
			t.Fatal(err)
		}
		subCfg := globalconfig.Config{WorkspaceRoot: subWorkspaceRoot}
		subCfg.Client.URL = subServer.URL
		subCfg.Client.OrganizationID = "org_example"
		subCfg.Client.IdentityFile = subIdentityPath
		subApplied := subCfg
		var subAppliedMu sync.Mutex
		var subLogs bytes.Buffer
		subLogger := slog.New(slog.NewTextHandler(&subLogs, nil))
		var subScheduler *hubclient.Scheduler
		subProjects := &runnerProjects{
			client: subClient,
			cfg:    subCfg,
			setup:  project.NewRunnerSetup(subFile.Identity.RunnerID, nil, subLogger),
			logger: subLogger,
			checks: map[string]runnerauth.LocalChecks{},
			runtime: func() globalconfig.Config {
				subAppliedMu.Lock()
				defer subAppliedMu.Unlock()
				return subApplied
			},
			apply: func(_ context.Context, next globalconfig.Config) error {
				subAppliedMu.Lock()
				subApplied = next
				subAppliedMu.Unlock()
				return nil
			},
			checkout: func(ctx context.Context, selected globalconfig.Project, cloneURL string) error {
				return prepareRunnerCheckoutWithClone(ctx, selected, cloneURL, cloneOriginForRetentionTest(t, subOrigin, cloneURL))
			},
			inspect: func(ctx context.Context, cfg globalconfig.Config, name string, emit ...func(runnerauth.LocalChecks)) runnerauth.LocalChecks {
				checks := runnerauth.LocalChecks{
					Checkout:      "passed",
					Configuration: "passed",
					Doctor:        "passed",
					Provider:      "passed",
					Setup:         "passed",
				}
				for _, fn := range emit {
					fn(checks)
				}
				return checks
			},
		}
		subScheduler, err = hubclient.NewScheduler(subClient, hubclient.SchedulerConfig{
			Machine:                  hubclient.Machine{ID: subFile.Identity.MachineID, Hostname: "host", Capacity: 2, Version: "test"},
			HeartbeatInterval:        time.Second,
			LeaseTTL:                 5 * time.Second,
			ProjectCheckoutRetention: func() *workspace.ProjectCheckoutRetention { return subProjects.checkoutRetentionScope(subScheduler) },
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			subProjects.mu.Lock()
			runs := make([]*runnerProjectPreparation, 0, len(subProjects.preparing))
			for _, run := range subProjects.preparing {
				if run != nil {
					run.cancel()
					runs = append(runs, run)
				}
			}
			subProjects.mu.Unlock()
			for _, run := range runs {
				<-run.done
			}
		})

		testenv.WaitUntil(t, ctx, func() error {
			subProjects.lastRefresh = time.Time{}
			if err := subProjects.refresh(ctx, subScheduler); err != nil {
				return err
			}
			subAppliedMu.Lock()
			count := len(subApplied.Projects)
			subAppliedMu.Unlock()
			subProjects.mu.Lock()
			preparing := len(subProjects.preparing)
			subProjects.mu.Unlock()
			if count != 1 || preparing > 0 {
				return errors.New("waiting for prj_adopt_a to finish preparation")
			}
			return nil
		})

		sharedWorkdir := filepath.Join(subWorkspaceRoot, "prj_adopt_a")
		holdWorktree := filepath.Join(subBase, "hold-worktree")
		runDoctorWorkflowSourceGit(t, sharedWorkdir, "worktree", "add", "--detach", holdWorktree, "HEAD")

		// Detach prj_adopt_a while the linked worktree keeps sharedWorkdir alive so membership drops prj_adopt_a.
		subMu.Lock()
		subAssigned = nil
		subMu.Unlock()
		subProjects.lastRefresh = time.Time{}
		if err := subProjects.refresh(ctx, subScheduler); err != nil {
			t.Fatalf("refresh after detaching prj_adopt_a: %v", err)
		}
		runDoctorWorkflowSourceGit(t, sharedWorkdir, "worktree", "remove", holdWorktree)

		// Hold the common-dir lock so the sweep blocks after capturing its scope and passing pre-lock checks.
		_, releaseLock, err := workspace.AcquireSourceCommonDirLock(ctx, sharedWorkdir)
		if err != nil {
			t.Fatalf("AcquireSourceCommonDirLock() error = %v", err)
		}
		lockReleased := false
		defer func() {
			if !lockReleased {
				releaseLock()
			}
		}()

		scope := subProjects.checkoutRetentionScope(subScheduler)
		if scope == nil {
			t.Fatal("expected non-nil checkout retention scope")
		}
		reachedPreLock := make(chan struct{})
		var signalOnce sync.Once
		origProjectActive := scope.IsProjectActive
		scope.IsProjectActive = func(projectID string) bool {
			signalOnce.Do(func() { close(reachedPreLock) })
			return origProjectActive(projectID)
		}

		sweepDone := make(chan workspace.RetentionTotals, 1)
		go func() {
			report, _ := workspace.SweepProjectCheckouts(ctx, workspace.RetentionRequest{
				Now:              time.Now().UTC(),
				ProjectCheckouts: scope,
			}, nil)
			sweepDone <- report
		}()

		<-reachedPreLock

		// Assign the same checkout to a second project before releasing the common-dir lock.
		subMu.Lock()
		subAssigned = []tracker.ProjectID{"prj_adopt_b"}
		subMu.Unlock()
		testenv.WaitUntil(t, ctx, func() error {
			subProjects.lastRefresh = time.Time{}
			if err := subProjects.refresh(ctx, subScheduler); err != nil {
				return err
			}
			subAppliedMu.Lock()
			adopted := len(subApplied.Projects) == 1 && canonicalCheckoutPath(subApplied.Projects[0].Workdir) == canonicalCheckoutPath(sharedWorkdir)
			subAppliedMu.Unlock()
			subProjects.mu.Lock()
			preparing := len(subProjects.preparing)
			subProjects.mu.Unlock()
			if !adopted || preparing > 0 {
				return errors.New("waiting for prj_adopt_b to adopt sharedWorkdir")
			}
			return nil
		})

		lockReleased = true
		releaseLock()

		report := <-sweepDone
		if report.Clones.Count != 0 {
			t.Fatalf("sweep retired checkout adopted by second project: %+v", report.Clones)
		}
		if _, err := os.Stat(filepath.Join(sharedWorkdir, ".git")); err != nil {
			t.Fatalf("adopted checkout did not survive lock-wait sweep: %v", err)
		}

		// Register an active claim for prj_adopt_b (before any worktree or subprocess exists), then detach prj_adopt_b.
		nativeB, err := subClient.Native("org_example", "prj_adopt_b")
		if err != nil {
			t.Fatal(err)
		}
		sourceB, err := hubclient.NewNativeConnector(nativeB)
		if err != nil {
			t.Fatal(err)
		}
		const (
			adoptWorkItemID = "wi_adopt_live_claim"
			adoptFencing    = tracker.FencingToken(42)
		)
		if err := subScheduler.RegisterExecution(
			ctx,
			orchestrator.SchedulingRequest{ProjectID: "prj_adopt_b"},
			connector.Issue{ID: adoptWorkItemID},
			executioncontract.ExecutionClaim{
				Source:   sourceB,
				Lease:    tracker.NativeLease{WorkItemID: adoptWorkItemID, ID: "lease_adopt_b", FencingToken: adoptFencing, ExpiresAt: time.Now().UTC().Add(time.Minute)},
				Deadline: time.Now().UTC().Add(time.Minute),
			},
			nil,
		); err != nil {
			t.Fatalf("RegisterExecution() error = %v", err)
		}
		claimCleaned := false
		defer func() {
			if !claimCleaned {
				_ = subScheduler.ReleaseClaim(context.Background(), adoptWorkItemID, "cleanup")
			}
		}()

		subMu.Lock()
		subAssigned = nil
		subMu.Unlock()
		subProjects.lastRefresh = time.Time{}
		if err := subProjects.refresh(ctx, subScheduler); err != nil {
			t.Fatalf("refresh after detaching prj_adopt_b with live claim: %v", err)
		}
		subAppliedMu.Lock()
		activeAfterDetach := len(subApplied.Projects)
		subAppliedMu.Unlock()
		if activeAfterDetach != 0 {
			t.Fatalf("expected 0 active projects after detaching prj_adopt_b, got %d", activeAfterDetach)
		}
		if _, err := os.Stat(filepath.Join(sharedWorkdir, ".git")); err != nil {
			t.Fatalf("adopted checkout did not survive prj_adopt_b detach while claim was live: %v", err)
		}
		if last := subProjects.lastRetentionTotals(); last.Clones.Count != 0 {
			t.Fatalf("unexpected clone retirement while prj_adopt_b claim was live: %+v", last)
		}

		// End prj_adopt_b's claim: next retention pass reclaims the adopted checkout.
		claimCleaned = true
		if err := subScheduler.ReleaseClaim(ctx, adoptWorkItemID, "done"); err != nil {
			t.Fatalf("ReleaseClaim() error = %v", err)
		}
		if active := subScheduler.ActiveExecutions(); len(active) != 0 {
			t.Fatalf("expected 0 active executions after ReleaseClaim, got %d", len(active))
		}
		subProjects.lastRefresh = time.Time{}
		if err := subProjects.refresh(ctx, subScheduler); err != nil {
			t.Fatalf("refresh after ending prj_adopt_b claim: %v", err)
		}
		if _, err := os.Lstat(sharedWorkdir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("adopted checkout still exists after prj_adopt_b detach and claim completion: %v", err)
		}
		if last := subProjects.lastRetentionTotals(); last.Clones.Count != 1 || last.Clones.Bytes <= 0 {
			t.Fatalf("expected adopted clone retirement totals after claim completion, got %+v", last)
		}
	})

	t.Run("reclaims clone after local unregister while project remains in runner identity", func(t *testing.T) {
		subBase, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		subOrigin := initRetentionOriginRepo(t, filepath.Join(subBase, "origin"))
		subWorkspaceRoot := filepath.Join(subBase, "workspaces")
		if err := os.MkdirAll(subWorkspaceRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		const (
			unregRepo = "example-org/unreg-project"
			unregURL  = "https://github.com/" + unregRepo + ".git"
		)

		subIdentityDir := filepath.Join(subBase, "identity")
		if err := os.MkdirAll(subIdentityDir, 0o700); err != nil {
			t.Fatal(err)
		}
		subIdentityPath := filepath.Join(subIdentityDir, "runner-identity.json")
		var subFile runnerauth.File
		var desiredMu sync.Mutex
		desiredCfg := runnerauth.ProjectConfiguration{
			ProjectID:  "prj_unreg",
			Registered: true,
			Paused:     false,
		}
		subServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/api/v1/runners/me" || strings.HasSuffix(r.URL.Path, "/runners/"+subFile.Identity.RunnerID) || strings.HasSuffix(r.URL.Path, "/identity"):
				_ = json.NewEncoder(w).Encode(subFile.Identity)
			case strings.HasSuffix(r.URL.Path, "/heartbeat"):
				desiredMu.Lock()
				cfgCopy := desiredCfg
				desiredMu.Unlock()
				_ = json.NewEncoder(w).Encode(runnerauth.RoutingSnapshot{
					RunnerID:             subFile.Identity.RunnerID,
					Revision:             2,
					Routing:              runnerauth.Routing{DisplayName: "Example runner", State: "active", CapacityLimit: 2, ProjectIDs: subFile.Identity.ProjectIDs},
					ProjectConfiguration: &cfgCopy,
				})
			case strings.HasSuffix(r.URL.Path, "/projects/prj_unreg"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"project_id":      "prj_unreg",
					"organization_id": "org_example",
					"repository":      unregRepo,
					"clone_url":       unregURL,
				})
			case strings.HasSuffix(r.URL.Path, "/features") || strings.Contains(r.URL.Path, "capabilit") || r.URL.Path == "/api/v1/hub":
				_ = json.NewEncoder(w).Encode(map[string]any{"features": []string{tracker.NativeProjectCheckoutCapability}})
			case strings.HasSuffix(r.URL.Path, "/policy/observed") || strings.HasSuffix(r.URL.Path, "/policy-observations") || strings.HasSuffix(r.URL.Path, "/policy") || strings.HasSuffix(r.URL.Path, "/release"):
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		}))
		defer subServer.Close()

		subFile, err = runnerauth.Initialize(subIdentityPath, subServer.URL)
		if err != nil {
			t.Fatal(err)
		}
		subFile.Identity.OrganizationID = "org_example"
		subFile.Identity.ProjectIDs = []tracker.ProjectID{"prj_unreg"}
		subFile.Identity.Operations = []string{runnerauth.Read}
		subFile.Identity.ExpiresAt = time.Now().Add(runnerauth.CredentialTTL)
		if err := runnerauth.Save(subIdentityPath, subFile); err != nil {
			t.Fatal(err)
		}

		subClient, err := hubclient.New(hubclient.Config{URL: subServer.URL, IdentityFile: subIdentityPath})
		if err != nil {
			t.Fatal(err)
		}
		subCfg := globalconfig.Config{WorkspaceRoot: subWorkspaceRoot}
		subCfg.Client.URL = subServer.URL
		subCfg.Client.OrganizationID = "org_example"
		subCfg.Client.IdentityFile = subIdentityPath
		subApplied := subCfg
		var subLogs bytes.Buffer
		subLogger := slog.New(slog.NewTextHandler(&subLogs, nil))
		var subScheduler *hubclient.Scheduler
		subProjects := &runnerProjects{
			client: subClient,
			cfg:    subCfg,
			setup:  project.NewRunnerSetup(subFile.Identity.RunnerID, nil, subLogger),
			logger: subLogger,
			checks: map[string]runnerauth.LocalChecks{},
			runtime: func() globalconfig.Config {
				return subApplied
			},
			apply: func(_ context.Context, next globalconfig.Config) error {
				subApplied = next
				return nil
			},
			checkout: func(ctx context.Context, selected globalconfig.Project, cloneURL string) error {
				return prepareRunnerCheckoutWithClone(ctx, selected, cloneURL, cloneOriginForRetentionTest(t, subOrigin, cloneURL))
			},
			inspect: func(ctx context.Context, cfg globalconfig.Config, name string, emit ...func(runnerauth.LocalChecks)) runnerauth.LocalChecks {
				checks := runnerauth.LocalChecks{
					Checkout:      "passed",
					Configuration: "passed",
					Doctor:        "passed",
					Provider:      "passed",
					Setup:         "passed",
				}
				for _, fn := range emit {
					fn(checks)
				}
				return checks
			},
		}
		subScheduler, err = hubclient.NewScheduler(subClient, hubclient.SchedulerConfig{
			Machine:                  hubclient.Machine{ID: subFile.Identity.MachineID, Hostname: "host", Capacity: 2, Version: "test"},
			HeartbeatInterval:        time.Second,
			LeaseTTL:                 5 * time.Second,
			ProjectCheckoutRetention: func() *workspace.ProjectCheckoutRetention { return subProjects.checkoutRetentionScope(subScheduler) },
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			subProjects.mu.Lock()
			runs := make([]*runnerProjectPreparation, 0, len(subProjects.preparing))
			for _, run := range subProjects.preparing {
				if run != nil {
					run.cancel()
					runs = append(runs, run)
				}
			}
			subProjects.mu.Unlock()
			for _, run := range runs {
				<-run.done
			}
		})

		testenv.WaitUntil(t, ctx, func() error {
			subProjects.lastRefresh = time.Time{}
			if err := subProjects.refresh(ctx, subScheduler); err != nil {
				return err
			}
			subProjects.mu.Lock()
			preparing := len(subProjects.preparing)
			subProjects.mu.Unlock()
			if len(subApplied.Projects) != 1 || preparing > 0 {
				return errors.New("waiting for prj_unreg to finish preparation")
			}
			return nil
		})

		unregWorkdir := filepath.Join(subWorkspaceRoot, "prj_unreg")
		linkedWorktree := filepath.Join(subBase, "unreg-linked-worktree")
		runDoctorWorkflowSourceGit(t, unregWorkdir, "worktree", "add", "--detach", linkedWorktree, "HEAD")

		// Mark prj_unreg as locally unregistered while keeping prj_unreg in runner identity.
		desiredMu.Lock()
		desiredCfg.Registered = false
		desiredMu.Unlock()
		native, err := subClient.Native("org_example", "prj_unreg")
		if err != nil {
			t.Fatal(err)
		}
		if err := native.HeartbeatMachine(ctx, hubclient.Machine{ID: subFile.Identity.MachineID, Hostname: "host", Capacity: 2, Version: "test"}); err != nil {
			t.Fatalf("HeartbeatMachine() error = %v", err)
		}

		// Refresh while the linked worktree is still live: project is unregistered, NativeProjects still holds prj_unreg, clone survives.
		subProjects.lastRefresh = time.Time{}
		if err := subProjects.refresh(ctx, subScheduler); err != nil {
			t.Fatalf("refresh after unregister with live worktree: %v", err)
		}
		if len(subApplied.Projects) != 0 {
			t.Fatalf("expected 0 active projects after unregister, got %d", len(subApplied.Projects))
		}
		if subApplied.Client.NativeProjects["prj_unreg"] != "prj_unreg" {
			t.Fatalf("expected prj_unreg to remain in registered NativeProjects, got %+v", subApplied.Client.NativeProjects)
		}
		if _, err := os.Stat(unregWorkdir); err != nil {
			t.Fatalf("clone with live worktree did not survive unregister: %v", err)
		}

		// Remove the last dependent worktree: next retention pass reclaims the unregistered clone.
		runDoctorWorkflowSourceGit(t, unregWorkdir, "worktree", "remove", linkedWorktree)
		subProjects.lastRefresh = time.Time{}
		if err := subProjects.refresh(ctx, subScheduler); err != nil {
			t.Fatalf("refresh after removing last dependent worktree: %v", err)
		}
		if _, err := os.Lstat(unregWorkdir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unregistered clone still exists after last dependent work ended: %v\nlogs:\n%s", err, subLogs.String())
		}
		if last := subProjects.lastRetentionTotals(); last.Clones.Count != 1 || last.Clones.Bytes <= 0 {
			t.Fatalf("expected unregistered clone retirement totals, got %+v", last)
		}
	})
}
