package changesource

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace/checkpoint"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
)

func TestCaptureChangeSourceCompressesRevisions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-git change source compression integration test in -short mode")
	}
	t.Parallel()
	for _, packed := range []bool{false, true} {
		name := "loose"
		if packed {
			name = "packed"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			source := gitfixture.SourceRepo(t)
			gitfixture.Git(t, source, "config", "gc.auto", "0")
			gitfixture.WriteFile(t, source, ".gitattributes", "*.bin -diff\n")
			gitfixture.WriteFile(t, source, "nested/.gitattributes", "*.bin -text\n")
			gitfixture.Git(t, source, "add", ".gitattributes", "nested/.gitattributes")
			gitfixture.Git(t, source, "commit", "-m", "inherited attributes")
			data := make([]byte, 5<<20)
			if _, err := rand.Read(data); err != nil {
				t.Fatal(err)
			}
			base := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
			for i := range 5 {
				data[i] ^= 1
				if err := os.WriteFile(filepath.Join(source, "nested/blob.bin"), data, 0o600); err != nil {
					t.Fatal(err)
				}
				gitfixture.Git(t, source, "add", "nested/blob.bin")
				if i == 4 {
					gitfixture.Git(t, source, "rm", ".gitattributes")
				}
				gitfixture.Git(t, source, "commit", "-m", "blob revision")
			}
			if packed {
				gitfixture.Git(t, source, "repack", "-ad")
			}
			head := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
			capture, err := Capture(t.Context(), source, base, head)
			if err != nil {
				t.Fatal(err)
			}
			if len(capture.Bundle) >= 2*len(data) {
				t.Fatalf("repeated blob revisions were not compressed: bundle bytes=%d", len(capture.Bundle))
			}
			if err := Verify(t.Context(), capture.Source, capture.Bundle); err != nil {
				t.Fatalf("captured pack cannot be verified without repository objects: %v", err)
			}
		})
	}
}
func TestVerifyChangeSourceKeepsSourceWorktree(t *testing.T) {
	source := gitfixture.SourceRepo(t)
	base := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
	gitfixture.WriteFile(t, source, "README.md", "edited source\n")
	gitfixture.Git(t, source, "commit", "-am", "edit source")
	head := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
	capture, err := Capture(t.Context(), source, base, head)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(source)
	gitDir := filepath.Join(source, ".git")
	t.Setenv("GIT_DIR", gitDir)
	t.Setenv("GIT_COMMON_DIR", gitDir)
	t.Setenv("GIT_WORK_TREE", source)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(gitDir, "index"))
	t.Setenv("GIT_OBJECT_DIRECTORY", filepath.Join(gitDir, "objects"))
	if err := Verify(t.Context(), capture.Source, capture.Bundle); err != nil {
		t.Error(err)
	}
	if bare := strings.TrimSpace(gitfixture.Git(t, source, "config", "--file", filepath.Join(gitDir, "config"), "--get", "core.bare")); bare != "false" {
		t.Errorf("source core.bare = %q, want false", bare)
	}
}

func TestCaptureUpstreamMergeExcludedPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		mode            string
		wantErr         bool
		wantErrContains string
	}{
		{name: "upstream merge touching .detent succeeds", mode: "clean_merge"},
		{name: "merge resolution parent order touching .detent succeeds", mode: "resolution_merge"},
		{name: "rebased onto upstream touching .detent succeeds", mode: "rebase"},
		{name: "retain phase history merge after rebase onto upstream .detent succeeds", mode: "retain_phase_history"},
		{name: "retain phase history with worker .detent in old parent rejected", mode: "retain_phase_history_worker_detent", wantErr: true, wantErrContains: `excluded source path ".detent/environment.md"`},
		{name: "ours merge reverting newer upstream .detent parent rejected", mode: "ours_merge_revert_newer_parent", wantErr: true, wantErrContains: `excluded source path ".detent/environment.md"`},
		{name: "worker commit modifying .detent before merge rejected", mode: "worker_detent_before_merge", wantErr: true, wantErrContains: `excluded source path ".detent/environment.md"`},
		{name: "merge commit modifying .detent rejected", mode: "merge_modify_detent", wantErr: true, wantErrContains: `excluded source path ".detent/environment.md"`},
		{name: "merge commit reverting upstream .detent rejected", mode: "merge_revert_detent", wantErr: true, wantErrContains: `excluded source path ".detent/environment.md"`},
		{name: "merge commit adding .env rejected", mode: "merge_add_env", wantErr: true, wantErrContains: `excluded source path ".env"`},
		{name: "worker commit after merge modifying .detent rejected", mode: "worker_detent_after_merge", wantErr: true, wantErrContains: `excluded source path ".detent/environment.md"`},
		{name: "worker commit after merge adding .env rejected", mode: "worker_env_after_merge", wantErr: true, wantErrContains: `excluded source path ".env"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			source := gitfixture.SourceRepo(t)
			gitfixture.WriteFile(t, source, ".detent/environment.md", "v1\n")
			gitfixture.WriteFile(t, source, "app.go", "package app\n")
			gitfixture.Git(t, source, "add", ".detent/environment.md", "app.go")
			gitfixture.Git(t, source, "commit", "-m", "base commit A")
			commitA := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))

			gitfixture.Git(t, source, "checkout", "-b", "feature", commitA)
			gitfixture.WriteFile(t, source, "app.go", "package app\n\nfunc Feature() {}\n")
			gitfixture.Git(t, source, "add", "app.go")
			if tt.mode == "worker_detent_before_merge" || tt.mode == "retain_phase_history_worker_detent" {
				gitfixture.WriteFile(t, source, ".detent/environment.md", "worker edit\n")
				gitfixture.Git(t, source, "add", ".detent/environment.md")
			}
			gitfixture.Git(t, source, "commit", "-m", "worker commit W1")
			workerW1 := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))

			gitfixture.Git(t, source, "checkout", "-b", "develop", commitA)
			gitfixture.WriteFile(t, source, ".detent/environment.md", "v2 upstream\n")
			gitfixture.Git(t, source, "add", ".detent/environment.md")
			gitfixture.Git(t, source, "commit", "-m", "upstream commit B touching .detent")
			commitB := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))

			switch tt.mode {
			case "rebase":
				gitfixture.Git(t, source, "checkout", "feature")
				gitfixture.Git(t, source, "rebase", commitB)
			case "retain_phase_history", "retain_phase_history_worker_detent":
				gitfixture.Git(t, source, "checkout", "-b", "rebased", commitB)
				gitfixture.WriteFile(t, source, "app.go", "package app\n\nfunc Feature() {}\n")
				gitfixture.Git(t, source, "add", "app.go")
				gitfixture.Git(t, source, "commit", "-m", "rebased worker commit")
				rebasedHead := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
				rebasedTree := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD^{tree}"))
				mergeSHA := strings.TrimSpace(gitfixture.Git(t, source, "commit-tree", rebasedTree, "-p", rebasedHead, "-p", workerW1, "-m", "fix: retain phase history"))
				gitfixture.Git(t, source, "checkout", "--detach", mergeSHA)
			case "ours_merge_revert_newer_parent":
				gitfixture.Git(t, source, "checkout", "-b", "rebased", commitB)
				gitfixture.WriteFile(t, source, "app.go", "package app\n\nfunc Feature() {}\n")
				gitfixture.Git(t, source, "add", "app.go")
				gitfixture.Git(t, source, "commit", "-m", "rebased worker commit")
				rebasedHead := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
				oldTree := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", workerW1+"^{tree}"))
				mergeSHA := strings.TrimSpace(gitfixture.Git(t, source, "commit-tree", oldTree, "-p", workerW1, "-p", rebasedHead, "-m", "ours merge reverting upstream .detent"))
				gitfixture.Git(t, source, "checkout", "--detach", mergeSHA)
			case "resolution_merge":
				gitfixture.Git(t, source, "checkout", "develop")
				gitfixture.Git(t, source, "merge", "--no-ff", "-m", "resolve onto develop", workerW1)
			case "worker_detent_before_merge":
				gitfixture.Git(t, source, "checkout", "feature")
				gitfixture.Git(t, source, "merge", "--no-ff", "-X", "theirs", "-m", "merge develop taking upstream .detent", commitB)
			case "merge_modify_detent":
				gitfixture.Git(t, source, "checkout", "feature")
				gitfixture.Git(t, source, "merge", "--no-commit", "--no-ff", commitB)
				gitfixture.WriteFile(t, source, ".detent/environment.md", "modified in merge\n")
				gitfixture.Git(t, source, "add", ".detent/environment.md")
				gitfixture.Git(t, source, "commit", "-m", "merge commit modifying .detent")
			case "merge_revert_detent":
				gitfixture.Git(t, source, "checkout", "feature")
				gitfixture.Git(t, source, "merge", "--no-commit", "--no-ff", commitB)
				gitfixture.WriteFile(t, source, ".detent/environment.md", "v1\n")
				gitfixture.Git(t, source, "add", ".detent/environment.md")
				gitfixture.Git(t, source, "commit", "-m", "merge commit reverting upstream .detent")
			case "merge_add_env":
				gitfixture.Git(t, source, "checkout", "feature")
				gitfixture.Git(t, source, "merge", "--no-commit", "--no-ff", commitB)
				gitfixture.WriteFile(t, source, ".env", "KEY=1\n")
				gitfixture.Git(t, source, "add", "--force", ".env")
				gitfixture.Git(t, source, "commit", "-m", "merge commit adding .env")
			default:
				gitfixture.Git(t, source, "checkout", "feature")
				gitfixture.Git(t, source, "merge", "--no-ff", "-m", "merge develop", commitB)
				gitfixture.WriteFile(t, source, "app.go", "package app\n\nfunc Feature() int { return 1 }\n")
				gitfixture.Git(t, source, "add", "app.go")
				if tt.mode == "worker_detent_after_merge" {
					gitfixture.WriteFile(t, source, ".detent/environment.md", "worker edit after merge\n")
					gitfixture.Git(t, source, "add", ".detent/environment.md")
				}
				if tt.mode == "worker_env_after_merge" {
					gitfixture.WriteFile(t, source, ".env", "KEY=1\n")
					gitfixture.Git(t, source, "add", "--force", ".env")
				}
				gitfixture.Git(t, source, "commit", "-m", "worker commit W2")
			}

			head := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
			capture, err := Capture(t.Context(), source, commitB, head)
			if tt.wantErr {
				if !errors.Is(err, checkpoint.ErrUnsafe) {
					t.Fatalf("Capture() error = %v, want %v", err, checkpoint.ErrUnsafe)
				}
				if tt.wantErrContains != "" && !strings.Contains(err.Error(), tt.wantErrContains) {
					t.Fatalf("Capture() error = %q, want substring %q", err.Error(), tt.wantErrContains)
				}
				if len(capture.Bundle) != 0 {
					t.Fatalf("Capture() returned %d bundle bytes on unsafe source", len(capture.Bundle))
				}
				return
			}
			if err != nil {
				t.Fatalf("Capture() unexpected error: %v", err)
			}
			if err := Verify(t.Context(), capture.Source, capture.Bundle); err != nil {
				t.Fatalf("Verify() error: %v", err)
			}
			if strings.Contains(capture.Patch, ".detent/environment.md") {
				t.Fatalf("Capture() patch leaked upstream .detent diff: %s", capture.Patch)
			}
		})
	}
}

func TestVerifyChangeSourceErrorClassification(t *testing.T) {
	t.Parallel()
	source := gitfixture.SourceRepo(t)
	base := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
	gitfixture.WriteFile(t, source, "README.md", "edited source\n")
	gitfixture.Git(t, source, "commit", "-am", "edit source")
	head := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
	capture, err := Capture(t.Context(), source, base, head)
	if err != nil {
		t.Fatal(err)
	}

	noopInit := func(context.Context, string, ...string) error { return nil }
	for _, tt := range []struct {
		name            string
		callerTimeout   time.Duration
		cancelAfter     time.Duration
		gitDelay        time.Duration
		initErr         error
		indexPackErr    error
		catFileErr      error
		wantErr         error
		wantInvalid     bool
		wantErrContains string
	}{
		{
			name:          "slow valid beyond 15s succeeds within request deadline",
			callerTimeout: 30 * time.Second,
			gitDelay:      20 * time.Second,
		},
		{
			name:          "deadline exceeded is not invalid source",
			callerTimeout: 10 * time.Second,
			gitDelay:      20 * time.Second,
			wantErr:       context.DeadlineExceeded,
		},
		{
			name:          "canceled context is not invalid source",
			callerTimeout: 30 * time.Second,
			cancelAfter:   5 * time.Second,
			gitDelay:      20 * time.Second,
			wantErr:       context.Canceled,
		},
		{
			name:          "init scratch failure is not invalid source",
			callerTimeout: 30 * time.Second,
			initErr:       os.ErrPermission,
			wantErr:       os.ErrPermission,
		},
		{
			name:          "missing git binary is not invalid source",
			callerTimeout: 30 * time.Second,
			indexPackErr:  exec.ErrNotFound,
			wantErr:       exec.ErrNotFound,
		},
		{
			name:          "signal kill is not invalid source",
			callerTimeout: 30 * time.Second,
			indexPackErr:  &gitexec.CommandError{Command: "git", Args: []string{"index-pack"}, ExitCode: -1, Err: errors.New("signal: killed")},
		},
		{
			name:          "disk exhaustion exit 128 is not invalid source",
			callerTimeout: 30 * time.Second,
			indexPackErr:  &gitexec.CommandError{Command: "git", Args: []string{"index-pack"}, ExitCode: 128, Output: "fatal: unable to create temporary file: No space left on device\n", Err: errors.New("exit status 128")},
		},
		{
			name:          "permission failure exit 128 is not invalid source",
			callerTimeout: 30 * time.Second,
			indexPackErr:  &gitexec.CommandError{Command: "git", Args: []string{"index-pack"}, ExitCode: 128, Output: "fatal: insufficient permission for adding an object to repository database\n", Err: errors.New("exit status 128")},
		},
		{
			name:          "unrecognized exit 128 is not invalid source",
			callerTimeout: 30 * time.Second,
			indexPackErr:  &gitexec.CommandError{Command: "git", Args: []string{"index-pack"}, ExitCode: 128, Output: "fatal: unexpected internal failure\n", Err: errors.New("exit status 128")},
		},
		{
			name:            "index-pack object rejection is invalid source",
			callerTimeout:   30 * time.Second,
			indexPackErr:    &gitexec.CommandError{Command: "git", Args: []string{"index-pack"}, ExitCode: 128, Output: "fatal: pack is corrupted (SHA1 mismatch)\n", Err: errors.New("exit status 128")},
			wantInvalid:     true,
			wantErrContains: "git bundle create",
		},
		{
			name:            "cat-file exit rejection is invalid source",
			callerTimeout:   30 * time.Second,
			catFileErr:      &gitexec.CommandError{Command: "git", Args: []string{"cat-file"}, ExitCode: 1, Err: errors.New("exit status 1")},
			wantInvalid:     true,
			wantErrContains: "lacks the reviewed commit",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), tt.callerTimeout)
				defer cancel()
				if tt.cancelAfter > 0 {
					go func() {
						select {
						case <-time.After(tt.cancelAfter):
							cancel()
						case <-ctx.Done():
						}
					}()
				}
				initFn := noopInit
				if tt.initErr != nil {
					initFn = func(context.Context, string, ...string) error { return tt.initErr }
				}
				gitFn := func(ctx context.Context, _ string, _ []byte, args ...string) error {
					if tt.gitDelay > 0 && slices.Contains(args, "index-pack") {
						select {
						case <-time.After(tt.gitDelay):
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					if slices.Contains(args, "index-pack") {
						return tt.indexPackErr
					}
					if slices.Contains(args, "cat-file") {
						return tt.catFileErr
					}
					return nil
				}
				err := verifyWith(ctx, capture.Source, capture.Bundle, initFn, gitFn)
				if tt.wantErr == nil && !tt.wantInvalid && tt.indexPackErr == nil {
					if err != nil {
						t.Fatalf("verifyWith() unexpected error = %v", err)
					}
					return
				}
				if err == nil {
					t.Fatal("verifyWith() = nil, want error")
				}
				if errors.Is(err, ErrInvalidSource) != tt.wantInvalid {
					t.Fatalf("errors.Is(%v, ErrInvalidSource) = %t, want %t", err, errors.Is(err, ErrInvalidSource), tt.wantInvalid)
				}
				if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
					t.Fatalf("verifyWith() error = %v, want %v", err, tt.wantErr)
				}
				if tt.wantErrContains != "" && !strings.Contains(err.Error(), tt.wantErrContains) {
					t.Fatalf("verifyWith() error = %q, want substring %q", err.Error(), tt.wantErrContains)
				}
			})
		})
	}
}

func TestMain(m *testing.M) { os.Exit(gitfixture.RunTests(m)) }
