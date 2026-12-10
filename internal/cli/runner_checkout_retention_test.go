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
	"testing"
	"time"

	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/hubclient"
	"github.com/digitaldrywood/detent/internal/project"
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

func TestRunnerCheckoutRetentionFixture(t *testing.T) {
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

	const cloneURL = "https://github.com/example-org/example-project.git"
	installed := globalconfig.Project{ID: "prj_installed", Workdir: filepath.Join(workspaceRoot, "prj_installed")}
	if err := prepareRunnerCheckoutWithClone(t.Context(), installed, cloneURL, cloneOriginForRetentionTest(t, origin, cloneURL)); err != nil {
		t.Fatalf("prepareRunnerCheckoutWithClone() error = %v", err)
	}

	if _, err := os.Stat(filepath.Join(installed.Workdir, ".git", runnerCheckoutIdentityFile)); err != nil {
		t.Fatalf("creation identity missing after publication: %v", err)
	}

	operatorCheckout := filepath.Join(workspaceRoot, "operator-checkout")
	if err := cloneOriginForRetentionTest(t, origin, cloneURL)(t.Context(), cloneURL, operatorCheckout); err != nil {
		t.Fatalf("clone operator checkout: %v", err)
	}
	if _, err := os.Stat(filepath.Join(operatorCheckout, ".git", runnerCheckoutIdentityFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("operator checkout unexpectedly has identity marker: %v", err)
	}

	interruptedStaging := filepath.Join(workspaceRoot, runnerCheckoutStagingPrefix+"crashed")
	if err := cloneOriginForRetentionTest(t, origin, cloneURL)(t.Context(), cloneURL, interruptedStaging); err != nil {
		t.Fatalf("create interrupted staging: %v", err)
	}

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	var retention runnerCheckoutRetention
	t.Cleanup(func() { _ = retention.close() })

	noProcs := func(context.Context, string) ([]int, error) { return nil, nil }

	activeReport, err := retention.sweep(t.Context(), runnerCheckoutRetentionRequest{
		Now:              time.Now().UTC(),
		WorkspaceRoot:    workspaceRoot,
		ActiveWorkdirs:   map[string]struct{}{canonicalCheckoutPath(installed.Workdir): {}},
		ActiveProjectIDs: map[string]struct{}{"prj_installed": {}},
		Logger:           logger,
		ProcessScanner:   noProcs,
	})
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
	if _, err := os.Stat(installed.Workdir); err != nil {
		t.Fatalf("active installed clone was removed: %v", err)
	}
	if _, err := os.Stat(operatorCheckout); err != nil {
		t.Fatalf("operator checkout was removed: %v", err)
	}

	detachedReport, err := retention.sweep(t.Context(), runnerCheckoutRetentionRequest{
		Now:            time.Now().UTC(),
		WorkspaceRoot:  workspaceRoot,
		Logger:         logger,
		ProcessScanner: noProcs,
	})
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
	if !strings.Contains(logs.String(), "runner checkout retention sweep") || !strings.Contains(logs.String(), "bytes_reclaimed=") {
		t.Fatalf("expected retention diagnostics in logs, got:\n%s", logs.String())
	}
}

func TestRunnerCheckoutRetentionPreservationGuards(t *testing.T) {
	t.Parallel()
	const cloneURL = "https://github.com/example-org/example-project.git"

	tests := []struct {
		name           string
		setup          func(t *testing.T, base, workspaceRoot, clonePath string) (activeIDs map[string]struct{}, scanner func(context.Context, string) ([]int, error), cleanup func())
		wantRetired    bool
		verifySurvived func(t *testing.T, base, clonePath string)
	}{
		{
			name: "borrowed checkout without identity",
			setup: func(t *testing.T, _, _, clonePath string) (map[string]struct{}, func(context.Context, string) ([]int, error), func()) {
				if err := os.Remove(filepath.Join(clonePath, ".git", runnerCheckoutIdentityFile)); err != nil {
					t.Fatal(err)
				}
				return nil, nil, nil
			},
		},
		{
			name: "ownership mismatch moved workdir",
			setup: func(t *testing.T, _, workspaceRoot, clonePath string) (map[string]struct{}, func(context.Context, string) ([]int, error), func()) {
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
			setup: func(t *testing.T, _, _, clonePath string) (map[string]struct{}, func(context.Context, string) ([]int, error), func()) {
				if err := os.WriteFile(filepath.Join(clonePath, ".git", runnerCheckoutIdentityFile), []byte("{corrupt"), 0o600); err != nil {
					t.Fatal(err)
				}
				return nil, nil, nil
			},
		},
		{
			name: "ownership mismatch repointed remote",
			setup: func(t *testing.T, _, _, clonePath string) (map[string]struct{}, func(context.Context, string) ([]int, error), func()) {
				runDoctorWorkflowSourceGit(t, clonePath, "remote", "set-url", "origin", "https://github.com/other-org/other-repo.git")
				return nil, nil, nil
			},
		},
		{
			name: "active project lease",
			setup: func(t *testing.T, _, _, _ string) (map[string]struct{}, func(context.Context, string) ([]int, error), func()) {
				return map[string]struct{}{"prj_target": {}}, nil, nil
			},
		},
		{
			name: "live linked worktree",
			setup: func(t *testing.T, base, _, clonePath string) (map[string]struct{}, func(context.Context, string) ([]int, error), func()) {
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
			setup: func(t *testing.T, _, _, clonePath string) (map[string]struct{}, func(context.Context, string) ([]int, error), func()) {
				if err := os.WriteFile(filepath.Join(clonePath, "WORKFLOW.md"), []byte("dirty\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return nil, nil, nil
			},
		},
		{
			name: "untracked file",
			setup: func(t *testing.T, _, _, clonePath string) (map[string]struct{}, func(context.Context, string) ([]int, error), func()) {
				if err := os.WriteFile(filepath.Join(clonePath, "notes.txt"), []byte("untracked\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return nil, nil, nil
			},
		},
		{
			name: "unpushed local commit",
			setup: func(t *testing.T, _, _, clonePath string) (map[string]struct{}, func(context.Context, string) ([]int, error), func()) {
				if err := os.WriteFile(filepath.Join(clonePath, "local.txt"), []byte("commit\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runDoctorWorkflowSourceGit(t, clonePath, "add", "local.txt")
				runDoctorWorkflowSourceGit(t, clonePath, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "local work")
				return nil, nil, nil
			},
		},
		{
			name: "live detent branch reference",
			setup: func(t *testing.T, _, _, clonePath string) (map[string]struct{}, func(context.Context, string) ([]int, error), func()) {
				runDoctorWorkflowSourceGit(t, clonePath, "branch", "detent/issue-42", "HEAD")
				return nil, nil, nil
			},
		},
		{
			name: "stash reference",
			setup: func(t *testing.T, _, _, clonePath string) (map[string]struct{}, func(context.Context, string) ([]int, error), func()) {
				if err := os.WriteFile(filepath.Join(clonePath, "WORKFLOW.md"), []byte("stashed\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runDoctorWorkflowSourceGit(t, clonePath, "-c", "user.name=Detent Test", "-c", "user.email=test@example.com", "stash", "push", "-m", "wip")
				return nil, nil, nil
			},
		},
		{
			name: "exact-source landing record",
			setup: func(t *testing.T, _, _, clonePath string) (map[string]struct{}, func(context.Context, string) ([]int, error), func()) {
				if err := os.WriteFile(filepath.Join(clonePath, ".git", "detent-landing-abc123.json"), []byte(`{"head_sha":"deadbeef"}`), 0o600); err != nil {
					t.Fatal(err)
				}
				return nil, nil, nil
			},
		},
		{
			name: "dependent workspaces directory",
			setup: func(t *testing.T, _, _, clonePath string) (map[string]struct{}, func(context.Context, string) ([]int, error), func()) {
				dir := filepath.Join(clonePath, ".detent", "workspaces", "attempt-1")
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				return nil, nil, nil
			},
		},
		{
			name: "live process in checkout",
			setup: func(t *testing.T, _, _, _ string) (map[string]struct{}, func(context.Context, string) ([]int, error), func()) {
				return nil, func(context.Context, string) ([]int, error) { return []int{424242}, nil }, nil
			},
		},
		{
			name: "in-progress git merge",
			setup: func(t *testing.T, _, _, clonePath string) (map[string]struct{}, func(context.Context, string) ([]int, error), func()) {
				if err := os.WriteFile(filepath.Join(clonePath, ".git", "MERGE_HEAD"), []byte("deadbeef\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return nil, nil, nil
			},
		},
		{
			name: "active in-flight checkout path",
			setup: func(t *testing.T, _, _, clonePath string) (map[string]struct{}, func(context.Context, string) ([]int, error), func()) {
				release := trackRunnerCheckoutPath(clonePath)
				return nil, nil, release
			},
		},
		{
			name:        "clean detached runner clone retires",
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
			workspaceRoot := filepath.Join(base, "workspaces")
			if err := os.MkdirAll(workspaceRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			target := globalconfig.Project{ID: "prj_target", Workdir: filepath.Join(workspaceRoot, "prj_target")}
			if err := prepareRunnerCheckoutWithClone(t.Context(), target, cloneURL, cloneOriginForRetentionTest(t, origin, cloneURL)); err != nil {
				t.Fatalf("prepareRunnerCheckoutWithClone() error = %v", err)
			}

			var activeIDs map[string]struct{}
			scanner := func(context.Context, string) ([]int, error) { return nil, nil }
			if tc.setup != nil {
				var customScanner func(context.Context, string) ([]int, error)
				var cleanup func()
				activeIDs, customScanner, cleanup = tc.setup(t, base, workspaceRoot, target.Workdir)
				if cleanup != nil {
					defer cleanup()
				}
				if customScanner != nil {
					scanner = customScanner
				}
			}

			var retention runnerCheckoutRetention
			t.Cleanup(func() { _ = retention.close() })
			report, err := retention.sweep(t.Context(), runnerCheckoutRetentionRequest{
				Now:              time.Now().UTC(),
				WorkspaceRoot:    workspaceRoot,
				ActiveProjectIDs: activeIDs,
				ProcessScanner:   scanner,
			})
			if err != nil {
				t.Fatalf("sweep() error = %v", err)
			}
			if tc.wantRetired {
				if report.Clones.Count != 1 {
					t.Fatalf("retired clones = %d, want 1", report.Clones.Count)
				}
				if _, err := os.Lstat(target.Workdir); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("retired clone still exists: %v", err)
				}
				return
			}
			if report.Clones.Count != 0 {
				t.Fatalf("preserved clone was retired: %+v", report)
			}
			if tc.verifySurvived != nil {
				tc.verifySurvived(t, base, target.Workdir)
			} else if _, err := os.Stat(filepath.Join(target.Workdir, ".git")); err != nil {
				t.Fatalf("preserved clone disappeared: %v", err)
			}
		})
	}
}

func TestRunnerCheckoutRetentionSerializesCommonDir(t *testing.T) {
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
	const cloneURL = "https://github.com/example-org/example-project.git"
	target := globalconfig.Project{ID: "prj_locked", Workdir: filepath.Join(workspaceRoot, "prj_locked")}
	if err := prepareRunnerCheckoutWithClone(t.Context(), target, cloneURL, cloneOriginForRetentionTest(t, origin, cloneURL)); err != nil {
		t.Fatal(err)
	}

	_, release, err := workspace.AcquireSourceCommonDirLock(t.Context(), target.Workdir)
	if err != nil {
		t.Fatalf("AcquireSourceCommonDirLock() error = %v", err)
	}
	released := false
	defer func() {
		if !released {
			release()
		}
	}()

	var retention runnerCheckoutRetention
	t.Cleanup(func() { _ = retention.close() })

	sweepDone := make(chan runnerCheckoutRetentionReport, 1)
	go func() {
		report, _ := retention.sweep(t.Context(), runnerCheckoutRetentionRequest{
			Now:            time.Now().UTC(),
			WorkspaceRoot:  workspaceRoot,
			ProcessScanner: func(context.Context, string) ([]int, error) { return nil, nil },
		})
		sweepDone <- report
	}()

	// While the common-dir lock is held, the clone must remain intact.
	select {
	case report := <-sweepDone:
		t.Fatalf("sweep completed while common-dir lock was held: %+v", report)
	default:
	}
	if _, err := os.Stat(filepath.Join(target.Workdir, ".git")); err != nil {
		t.Fatalf("clone disappeared while common-dir lock was held: %v", err)
	}

	released = true
	release()

	report := <-sweepDone
	if report.Clones.Count != 1 {
		t.Fatalf("after lock release clones retired = %d, want 1", report.Clones.Count)
	}
	if _, err := os.Lstat(target.Workdir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("clone still exists after lock release: %v", err)
	}
}

func TestRunnerCheckoutRetentionBoundedPasses(t *testing.T) {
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
	const cloneURL = "https://github.com/example-org/example-project.git"
	for _, id := range []string{"prj_1", "prj_2", "prj_3", "prj_4", "prj_5"} {
		selected := globalconfig.Project{ID: id, Workdir: filepath.Join(workspaceRoot, id)}
		if err := prepareRunnerCheckoutWithClone(t.Context(), selected, cloneURL, cloneOriginForRetentionTest(t, origin, cloneURL)); err != nil {
			t.Fatalf("prepare %s: %v", id, err)
		}
	}

	retention := runnerCheckoutRetention{budget: 2}
	t.Cleanup(func() { _ = retention.close() })
	noProcs := func(context.Context, string) ([]int, error) { return nil, nil }

	totalRetired := 0
	var totalBytes int64
	passes := 0
	for passes < 5 && totalRetired < 5 {
		passes++
		report, err := retention.sweep(t.Context(), runnerCheckoutRetentionRequest{
			Now:            time.Now().UTC(),
			WorkspaceRoot:  workspaceRoot,
			ProcessScanner: noProcs,
		})
		if err != nil {
			t.Fatalf("pass %d error = %v", passes, err)
		}
		if report.Scanned > 2 {
			t.Fatalf("pass %d scanned %d entries, want <= 2", passes, report.Scanned)
		}
		totalRetired += report.Clones.Count
		totalBytes += report.Clones.Bytes
	}
	if totalRetired != 5 || totalBytes <= 0 {
		t.Fatalf("bounded passes retired %d clones (%d bytes) in %d passes, want 5 clones", totalRetired, totalBytes, passes)
	}
	if passes < 3 {
		t.Fatalf("bounded passes finished in %d passes, expected at least 3 for 5 clones with budget 2", passes)
	}
}

func TestRunnerProjectsProvisionDetachAndRestart(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	originAlpha := initRetentionOriginRepo(t, filepath.Join(base, "origin-alpha"))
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

	// Operator-borrowed checkout and interrupted staging directory present in workspaceRoot.
	borrowedCheckout := filepath.Join(workspaceRoot, "operator-borrowed")
	if err := cloneOriginForRetentionTest(t, originBorrowed, borrowedURL)(t.Context(), borrowedURL, borrowedCheckout); err != nil {
		t.Fatal(err)
	}
	interruptedStaging := filepath.Join(workspaceRoot, runnerCheckoutStagingPrefix+"stale")
	if err := cloneOriginForRetentionTest(t, originAlpha, alphaURL)(t.Context(), alphaURL, interruptedStaging); err != nil {
		t.Fatal(err)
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

	makeProjects := func(t *testing.T, logs *bytes.Buffer) (*runnerProjects, *hubclient.Scheduler, *globalconfig.Config) {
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
		scheduler, err := hubclient.NewScheduler(client, hubclient.SchedulerConfig{
			Machine:           hubclient.Machine{ID: file.Identity.MachineID, Hostname: "host", Capacity: 2, Version: "test"},
			HeartbeatInterval: time.Second,
			LeaseTTL:          5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		applied := cfg
		p := &runnerProjects{
			client: client,
			cfg:    cfg,
			setup:  project.NewRunnerSetup(file.Identity.RunnerID, nil, logger),
			logger: logger,
			checks: map[string]runnerauth.LocalChecks{},
			runtime: func() globalconfig.Config {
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
			_ = p.retention.close()
		})
		return p, scheduler, &applied
	}

	ctx := workspace.WithProcessSource(t.Context(), func(context.Context, string) ([]int, error) { return nil, nil })

	var logs bytes.Buffer
	p, scheduler, applied := makeProjects(t, &logs)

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
	for _, dir := range []string{alphaWorkdir, betaWorkdir} {
		if _, err := os.Stat(filepath.Join(dir, ".git", runnerCheckoutIdentityFile)); err != nil {
			t.Fatalf("provisioned clone %s missing creation identity: %v", dir, err)
		}
	}

	// Create a live linked worktree on prj_beta.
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
	if last := p.retention.last(); last.Clones.Count != 1 || last.Clones.Bytes <= 0 {
		t.Fatalf("expected prj_alpha retirement report, got %+v", last)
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
	restarted, restartedScheduler, _ := makeProjects(t, &restartLogs)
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
	if last := restarted.retention.last(); last.Clones.Count != 1 || last.Clones.Bytes <= 0 {
		t.Fatalf("expected prj_beta retirement report after restart, got %+v", last)
	}
	if !strings.Contains(restartLogs.String(), "runner checkout retention sweep") || !strings.Contains(restartLogs.String(), "clones_removed=1") {
		t.Fatalf("expected reclaimed bytes logged on restart, got:\n%s", restartLogs.String())
	}
	if _, err := os.Stat(borrowedCheckout); err != nil {
		t.Fatalf("borrowed checkout did not survive full lifecycle: %v", err)
	}
}
