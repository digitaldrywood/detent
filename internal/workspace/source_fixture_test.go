package workspace

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
)

func runWorkspaceTests(m *testing.M) int { stubReapProcessScanner(); return gitfixture.RunTests(m) }
func initSourceRepo(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping Git subprocess integration test in -short mode")
	}
	return gitfixture.SourceRepo(t)
}
func initSourceRepoAt(t *testing.T, path string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping Git subprocess integration test in -short mode")
	}
	gitfixture.SourceRepoAt(t, path)
}
func initBareRemote(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping Git subprocess integration test in -short mode")
	}
	return gitfixture.BareRemote(t)
}
func runGit(t *testing.T, path string, args ...string) string {
	t.Helper()
	return gitfixture.Git(t, path, args...)
}
func runCommand(t *testing.T, path, name string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), name, args...)
	cmd.Dir = path
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s failed: %v\n%s", name, strings.Join(args, " "), err, output)
	}
	return string(output)
}
func readFile(t *testing.T, path string) string { t.Helper(); return gitfixture.ReadFile(t, path) }
func checkpointWrite(t *testing.T, root, path, content string) {
	t.Helper()
	gitfixture.WriteFile(t, root, path, content)
}
func writeFileDiffFile(t *testing.T, root, path, content string) {
	t.Helper()
	gitfixture.WriteFile(t, root, path, content)
}

type landingFixture struct {
	source  string
	remote  string
	backend *LocalGit
	issue   Issue
	info    Info
	head    string
}

func newLandingFixture(t *testing.T) landingFixture {
	t.Helper()
	source := initSourceRepo(t)
	remote := initBareRemote(t)
	runGit(t, source, "remote", "add", "origin", remote)
	runGit(t, source, "push", "-u", "origin", "main")
	backend, err := NewBackend(KindLocalGit, LocalGitOptions{Root: filepath.Join(testenv.TempDir(t), "workspaces"), SourceRoot: source, AutoBranch: true})
	if err != nil {
		t.Fatalf("NewBackend() error = %v", err)
	}
	local, ok := backend.(*LocalGit)
	if !ok {
		t.Fatalf("backend is %T, want *LocalGit", backend)
	}
	issue := Issue{Identifier: "DD-LAND"}
	info, err := local.infoForIssue(issue)
	if err != nil {
		t.Fatal(err)
	}
	runGit(t, source, "worktree", "add", "-b", info.Branch, info.Path, "main")
	if err := local.recordCleanupOwnership(t.Context(), info, issue, true); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(info.Path, "feature.txt"), []byte("feature\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, info.Path, "add", "feature.txt")
	runGit(t, info.Path, "commit", "-m", "feature one")
	if err := os.WriteFile(filepath.Join(info.Path, "feature.txt"), []byte("feature\nmore\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, info.Path, "commit", "-am", "feature two")
	head := strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD"))
	return landingFixture{source: source, remote: remote, backend: local, issue: issue, info: info, head: head}
}

func (f landingFixture) remoteMain(t *testing.T) string {
	t.Helper()
	return strings.TrimSpace(runGit(t, f.remote, "rev-parse", "refs/heads/main"))
}

func preserveLandingOwner(t *testing.T, path string) func() {
	t.Helper()
	files := make(map[string][]byte)
	if err := filepath.WalkDir(path, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		data, err := os.ReadFile(name)
		files[name] = data
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"HEAD", "index"} {
		gitPath := strings.TrimSpace(runGit(t, path, "rev-parse", "--git-path", name))
		if !filepath.IsAbs(gitPath) {
			gitPath = filepath.Join(path, gitPath)
		}
		data, err := os.ReadFile(gitPath)
		if err != nil {
			t.Fatal(err)
		}
		files[gitPath] = data
	}
	head := runGit(t, path, "rev-parse", "HEAD")
	return func() {
		t.Helper()
		for name, expected := range files {
			actual, err := os.ReadFile(name)
			if err != nil || !bytes.Equal(actual, expected) {
				t.Fatalf("landing changed owner file %s: %v", name, err)
			}
		}
		if actual := runGit(t, path, "rev-parse", "HEAD"); actual != head {
			t.Fatalf("landing changed owner head at %s: %s", path, actual)
		}
	}
}

type validationProcessFixture struct {
	started  func(procgroup.Identity) error
	finished func(gate.CommandResult, error) error
}

func (p validationProcessFixture) Started(_ context.Context, identity procgroup.Identity) error {
	return p.started(identity)
}

func (p validationProcessFixture) Finished(_ context.Context, result gate.CommandResult, err error) error {
	return p.finished(result, err)
}
