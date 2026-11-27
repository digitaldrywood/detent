package changesource

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/workspace/checkpoint"
	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
)

func TestCaptureChangeSourceCompressesRevisions(t *testing.T) {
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
		{name: "retain phase history with worker .detent in old parent rejected", mode: "retain_phase_history_worker_detent", wantErr: true, wantErrContains: `excluded source path ".detent/skills/foo.md"`},
		{name: "ours merge reverting newer upstream .detent parent rejected", mode: "ours_merge_revert_newer_parent", wantErr: true, wantErrContains: `excluded source path ".detent/skills/foo.md"`},
		{name: "worker commit modifying .detent before merge rejected", mode: "worker_detent_before_merge", wantErr: true, wantErrContains: `excluded source path ".detent/skills/foo.md"`},
		{name: "merge commit modifying .detent rejected", mode: "merge_modify_detent", wantErr: true, wantErrContains: `excluded source path ".detent/skills/foo.md"`},
		{name: "merge commit reverting upstream .detent rejected", mode: "merge_revert_detent", wantErr: true, wantErrContains: `excluded source path ".detent/skills/foo.md"`},
		{name: "merge commit adding .env rejected", mode: "merge_add_env", wantErr: true, wantErrContains: `excluded source path ".env"`},
		{name: "worker commit after merge modifying .detent rejected", mode: "worker_detent_after_merge", wantErr: true, wantErrContains: `excluded source path ".detent/skills/foo.md"`},
		{name: "worker commit after merge adding .env rejected", mode: "worker_env_after_merge", wantErr: true, wantErrContains: `excluded source path ".env"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			source := gitfixture.SourceRepo(t)
			gitfixture.WriteFile(t, source, ".detent/skills/foo.md", "v1\n")
			gitfixture.WriteFile(t, source, "app.go", "package app\n")
			gitfixture.Git(t, source, "add", ".detent/skills/foo.md", "app.go")
			gitfixture.Git(t, source, "commit", "-m", "base commit A")
			commitA := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))

			gitfixture.Git(t, source, "checkout", "-b", "feature", commitA)
			gitfixture.WriteFile(t, source, "app.go", "package app\n\nfunc Feature() {}\n")
			gitfixture.Git(t, source, "add", "app.go")
			if tt.mode == "worker_detent_before_merge" || tt.mode == "retain_phase_history_worker_detent" {
				gitfixture.WriteFile(t, source, ".detent/skills/foo.md", "worker edit\n")
				gitfixture.Git(t, source, "add", ".detent/skills/foo.md")
			}
			gitfixture.Git(t, source, "commit", "-m", "worker commit W1")
			workerW1 := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))

			gitfixture.Git(t, source, "checkout", "-b", "develop", commitA)
			gitfixture.WriteFile(t, source, ".detent/skills/foo.md", "v2 upstream\n")
			gitfixture.Git(t, source, "add", ".detent/skills/foo.md")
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
				gitfixture.WriteFile(t, source, ".detent/skills/foo.md", "modified in merge\n")
				gitfixture.Git(t, source, "add", ".detent/skills/foo.md")
				gitfixture.Git(t, source, "commit", "-m", "merge commit modifying .detent")
			case "merge_revert_detent":
				gitfixture.Git(t, source, "checkout", "feature")
				gitfixture.Git(t, source, "merge", "--no-commit", "--no-ff", commitB)
				gitfixture.WriteFile(t, source, ".detent/skills/foo.md", "v1\n")
				gitfixture.Git(t, source, "add", ".detent/skills/foo.md")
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
					gitfixture.WriteFile(t, source, ".detent/skills/foo.md", "worker edit after merge\n")
					gitfixture.Git(t, source, "add", ".detent/skills/foo.md")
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
			if strings.Contains(capture.Patch, ".detent/skills/foo.md") {
				t.Fatalf("Capture() patch leaked upstream .detent diff: %s", capture.Patch)
			}
		})
	}
}

func TestDescribeUsesPublishedGitObjects(t *testing.T) {
	source := gitfixture.SourceRepo(t)
	base := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
	gitfixture.WriteFile(t, source, "README.md", "edited source\n")
	gitfixture.Git(t, source, "commit", "-am", "edit source")
	head := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
	before, err := Describe(t.Context(), source, base, head)
	if err != nil || !strings.Contains(before.Patch, "+edited source") {
		t.Fatalf("describe original source = %q, %v", before.Patch, err)
	}
	gitfixture.Git(t, source, "replace", head, base)
	after, err := Describe(t.Context(), source, base, head)
	if err != nil || before.Patch != after.Patch || before.Source != after.Source {
		t.Fatalf("local Git replacement changed the review source: patch = %q, digest = %q, error = %v", after.Patch, after.Source.DiffSHA256, err)
	}
	digest, err := Diff(t.Context(), source, base, head)
	if err != nil || digest != before.Source.DiffSHA256 {
		t.Fatalf("local Git replacement changed the recovered source digest: %q, %v", digest, err)
	}
}

func TestDescribeRendersTextIndependentlyOfDiffAttributes(t *testing.T) {
	source := gitfixture.SourceRepo(t)
	gitfixture.WriteFile(t, source, ".gitattributes", "README.md -diff\n")
	gitfixture.WriteFile(t, source, "nested/.gitattributes", "notes.txt -diff\n")
	gitfixture.WriteFile(t, source, "nested/notes.txt", "original notes\n")
	gitfixture.Git(t, source, "add", ".gitattributes", "nested")
	gitfixture.Git(t, source, "commit", "-m", "add review fixtures")
	base := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
	gitfixture.WriteFile(t, source, "README.md", "updated readme\n")
	gitfixture.WriteFile(t, source, "nested/notes.txt", "updated notes\n")
	gitfixture.WriteFile(t, source, "image.bin", "\x00\x01\x02")
	gitfixture.Git(t, source, "add", "README.md", "nested/notes.txt", "image.bin")
	gitfixture.Git(t, source, "commit", "-m", "update review fixtures")
	head := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
	got, err := Describe(t.Context(), source, base, head)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"+updated readme\n", "-original notes\n", "+updated notes\n", "Binary files /dev/null and b/image.bin differ\n"} {
		if !strings.Contains(got.Patch, line) {
			t.Errorf("retained patch is missing %q", line)
		}
	}
}

func TestDescribeWithholdsPatchForDeniedSourcePaths(t *testing.T) {
	for _, test := range []struct{ before, after string }{
		{before: ".env.example", after: "released example"},
		{before: "released example", after: ".env.example"},
	} {
		t.Run(test.before+" to "+test.after, func(t *testing.T) {
			source := gitfixture.SourceRepo(t)
			gitfixture.WriteFile(t, source, test.before, "fixture\n")
			gitfixture.Git(t, source, "add", "--", test.before)
			gitfixture.Git(t, source, "commit", "-m", "add fixture")
			base := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
			gitfixture.Git(t, source, "mv", "--", test.before, test.after)
			gitfixture.Git(t, source, "commit", "-m", "rename fixture")
			head := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
			got, err := Describe(t.Context(), source, base, head)
			digest, digestErr := Diff(t.Context(), source, base, head)
			if err != nil || digestErr != nil || digest == "" || got.Source.DiffSHA256 != digest || got.Patch != "" {
				t.Fatalf("denied source: patch present=%t digest=%q expected=%q description=%v digest error=%v", got.Patch != "", got.Source.DiffSHA256, digest, err, digestErr)
			}
		})
	}
}

func TestMain(m *testing.M) { os.Exit(gitfixture.RunTests(m)) }
