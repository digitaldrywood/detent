package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
)

func runWorkspaceTests(m *testing.M) int {
	home, err := os.MkdirTemp("", "workspace-home-")
	if err != nil {
		panic(err)
	}
	defer func() {
		if removeErr := os.RemoveAll(home); removeErr != nil {
			fmt.Fprintf(os.Stderr, "remove workspace test home: %v\n", removeErr)
		}
	}()
	if err := os.Setenv("HOME", home); err != nil {
		panic(err)
	}
	stubReapProcessScanner()
	return gitfixture.RunTests(m)
}
func privateTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}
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

var (
	landingFixtureSeedOnce sync.Once
	landingFixtureSeedErr  error
	landingFixtureSeed     struct {
		root          string
		infoRelPath   string
		info          Info
		issue         Issue
		head          string
		worktreeName  string
		ownershipFile string
	}
)

func buildLandingFixtureSeed() error {
	rawRoot, err := os.MkdirTemp("", "workspace-landing-seed-")
	if err != nil {
		return err
	}
	seedRoot, err := filepath.EvalSymlinks(rawRoot)
	if err != nil {
		return err
	}
	source := filepath.Join(seedRoot, "source")
	remote := filepath.Join(seedRoot, "remote", "origin.git")
	workspaces := filepath.Join(seedRoot, "workspaces")
	if err := os.MkdirAll(source, 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(remote, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(source, "README.md"), []byte("source repo\n"), 0o600); err != nil {
		return err
	}
	ctx := context.Background()
	run := func(dir string, args ...string) (string, error) {
		return gitexec.WithEnvCapture(ctx, dir, nil, false, args...)
	}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "core.autocrlf", "false"},
		{"config", "user.name", "Test User"},
		{"config", "user.email", "test@example.com"},
		{"config", "commit.gpgsign", "false"},
		{"add", "README.md"},
		{"commit", "-m", "initial"},
	} {
		if _, err := run(source, args...); err != nil {
			return err
		}
	}
	if _, err := run(remote, "init", "--bare", "-b", "main"); err != nil {
		return err
	}
	if _, err := run(source, "remote", "add", "origin", remote); err != nil {
		return err
	}
	if _, err := run(source, "push", "-u", "origin", "main"); err != nil {
		return err
	}
	backend, err := NewBackend(KindLocalGit, LocalGitOptions{Root: workspaces, SourceRoot: source, AutoBranch: true})
	if err != nil {
		return err
	}
	local, ok := backend.(*LocalGit)
	if !ok {
		return fmt.Errorf("backend is %T, want *LocalGit", backend)
	}
	issue := Issue{Identifier: "DD-LAND"}
	info, err := local.infoForIssue(issue)
	if err != nil {
		return err
	}
	if _, err := run(source, "worktree", "add", "-b", info.Branch, info.Path, "main"); err != nil {
		return err
	}
	if err := local.recordCleanupOwnership(ctx, info, issue, true); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(info.Path, "feature.txt"), []byte("feature\n"), 0o600); err != nil {
		return err
	}
	if _, err := run(info.Path, "add", "feature.txt"); err != nil {
		return err
	}
	if _, err := run(info.Path, "commit", "-m", "feature one"); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(info.Path, "feature.txt"), []byte("feature\nmore\n"), 0o600); err != nil {
		return err
	}
	if _, err := run(info.Path, "commit", "-am", "feature two"); err != nil {
		return err
	}
	headOut, err := run(info.Path, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	infoRelPath, err := filepath.Rel(workspaces, info.Path)
	if err != nil {
		return err
	}
	wtEntries, err := os.ReadDir(filepath.Join(source, ".git", "worktrees"))
	if err != nil || len(wtEntries) != 1 {
		return fmt.Errorf("seed worktree entries = %d, err = %v", len(wtEntries), err)
	}
	sum := sha256.Sum256([]byte(filepath.Clean(info.Path)))
	landingFixtureSeed.root = seedRoot
	landingFixtureSeed.infoRelPath = infoRelPath
	landingFixtureSeed.info = info
	landingFixtureSeed.issue = issue
	landingFixtureSeed.head = strings.TrimSpace(headOut)
	landingFixtureSeed.worktreeName = wtEntries[0].Name()
	landingFixtureSeed.ownershipFile = filepath.Join(".detent", "cleanup-ownership", hex.EncodeToString(sum[:])[:24]+".json")
	return nil
}

func rewriteSeedFile(path, oldRoot, newRoot string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return os.WriteFile(path, bytes.ReplaceAll(raw, []byte(oldRoot), []byte(newRoot)), 0o600)
}

type landingSeedCopyFS struct{ fs.FS }

func (f landingSeedCopyFS) ReadDir(name string) ([]fs.DirEntry, error) {
	entries, err := fs.ReadDir(f.FS, name)
	if err != nil {
		return nil, err
	}
	filtered := make([]fs.DirEntry, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".lock") {
			continue
		}
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".sample") && strings.HasSuffix(name, "hooks") {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered, nil
}

func newLandingFixture(t *testing.T) landingFixture {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping Git subprocess integration test in -short mode")
	}
	landingFixtureSeedOnce.Do(func() {
		landingFixtureSeedErr = buildLandingFixtureSeed()
	})
	if landingFixtureSeedErr != nil {
		t.Fatalf("build landing fixture seed: %v", landingFixtureSeedErr)
	}
	rawDst := testenv.TempDir(t)
	dstRoot, err := filepath.EvalSymlinks(rawDst)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(dstRoot, landingSeedCopyFS{os.DirFS(landingFixtureSeed.root)}); err != nil {
		t.Fatalf("copy landing fixture seed: %v", err)
	}
	source := filepath.Join(dstRoot, "source")
	remote := filepath.Join(dstRoot, "remote", "origin.git")
	workspaces := filepath.Join(dstRoot, "workspaces")
	info := landingFixtureSeed.info
	info.Path = filepath.Join(workspaces, landingFixtureSeed.infoRelPath)

	for _, path := range []string{
		filepath.Join(source, ".git", "config"),
		filepath.Join(source, ".git", "worktrees", landingFixtureSeed.worktreeName, "gitdir"),
		filepath.Join(info.Path, ".git"),
	} {
		if err := rewriteSeedFile(path, landingFixtureSeed.root, dstRoot); err != nil {
			t.Fatalf("rewrite seed path %s: %v", path, err)
		}
	}
	oldOwnership := filepath.Join(workspaces, landingFixtureSeed.ownershipFile)
	if raw, err := os.ReadFile(oldOwnership); err == nil {
		sum := sha256.Sum256([]byte(filepath.Clean(info.Path)))
		newOwnership := filepath.Join(workspaces, ".detent", "cleanup-ownership", hex.EncodeToString(sum[:])[:24]+".json")
		if err := os.WriteFile(newOwnership, bytes.ReplaceAll(raw, []byte(landingFixtureSeed.root), []byte(dstRoot)), 0o600); err != nil {
			t.Fatalf("write ownership record: %v", err)
		}
		if newOwnership != oldOwnership {
			if err := os.Remove(oldOwnership); err != nil {
				t.Fatalf("remove seed ownership record: %v", err)
			}
		}
	}

	if _, err := gitexec.WithEnvCapture(t.Context(), info.Path, nil, false, "update-index", "-q", "--refresh"); err != nil {
		t.Fatalf("refresh landing fixture index: %v", err)
	}

	backend, err := NewBackend(KindLocalGit, LocalGitOptions{Root: workspaces, SourceRoot: source, AutoBranch: true})
	if err != nil {
		t.Fatalf("NewBackend() error = %v", err)
	}
	local, ok := backend.(*LocalGit)
	if !ok {
		t.Fatalf("backend is %T, want *LocalGit", backend)
	}
	return landingFixture{source: source, remote: remote, backend: local, issue: landingFixtureSeed.issue, info: info, head: landingFixtureSeed.head}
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
