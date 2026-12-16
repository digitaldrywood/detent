package landing_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector/github"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
)

// landingFixture is a source checkout with a bare origin, a workspace backend
// over it, and one attempt worktree with a reviewed commit on its branch.
type landingFixture struct {
	root    string
	source  string
	remote  string
	backend *workspace.LocalGit
	issue   workspace.Issue
	info    workspace.Info
	head    string
}

var (
	landingFixtureSeedOnce sync.Once
	landingFixtureSeedErr  error
	landingFixtureSeed     struct {
		root          string
		infoRelPath   string
		info          workspace.Info
		issue         workspace.Issue
		head          string
		worktreeName  string
		ownershipFile string
	}
)

func buildLandingFixtureSeed() error {
	rawRoot, err := os.MkdirTemp("", "landing-fixture-seed-")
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
	backend, err := workspace.NewBackend(workspace.KindLocalGit, workspace.LocalGitOptions{Root: workspaces, SourceRoot: source, AutoBranch: true})
	if err != nil {
		return err
	}
	local, ok := backend.(*workspace.LocalGit)
	if !ok {
		return fmt.Errorf("backend is %T, want *workspace.LocalGit", backend)
	}
	issue := workspace.Issue{Identifier: "DD-LAND"}
	info, err := local.Create(ctx, issue)
	if err != nil {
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
	updated := bytes.ReplaceAll(raw, []byte(oldRoot), []byte(newRoot))
	return os.WriteFile(path, updated, 0o600)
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
		updated := bytes.ReplaceAll(raw, []byte(landingFixtureSeed.root), []byte(dstRoot))
		if err := os.WriteFile(newOwnership, updated, 0o600); err != nil {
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

	backend, err := workspace.NewBackend(workspace.KindLocalGit, workspace.LocalGitOptions{Root: workspaces, SourceRoot: source, AutoBranch: true})
	if err != nil {
		t.Fatalf("workspace.NewBackend() error = %v", err)
	}
	local, ok := backend.(*workspace.LocalGit)
	if !ok {
		t.Fatalf("backend is %T, want *workspace.LocalGit", backend)
	}
	return landingFixture{root: filepath.Dir(info.Path), source: source, remote: remote, backend: local, issue: landingFixtureSeed.issue, info: info, head: landingFixtureSeed.head}
}

func (f landingFixture) remoteMain(t *testing.T) string {
	t.Helper()
	return strings.TrimSpace(gitfixture.Git(t, f.remote, "rev-parse", "refs/heads/main"))
}

func (f landingFixture) advanceMain(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.source, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	gitfixture.Git(t, f.source, "add", name)
	gitfixture.Git(t, f.source, "commit", "-m", "main: "+name)
	gitfixture.Git(t, f.source, "push", "origin", "main")
}

func (f landingFixture) absorb(t *testing.T) {
	t.Helper()
	gitfixture.Git(t, f.source, "merge", "--squash", f.head)
	gitfixture.Git(t, f.source, "commit", "-m", "absorb source")
	gitfixture.Git(t, f.source, "push", "origin", "main")
	gitfixture.Git(t, f.info.Path, "reset", "--hard", f.remoteMain(t))
}

func TestLocalGitCreateReviewedLanding(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, change, refusal string
		external, detached    bool
		unsafe                bool
		verify                func(*testing.T)
	}{
		{name: "hydrate external reviewed head", external: true},
		{name: "reopen retained item worktree for landing", verify: verifyRetainedItemLanding},
		{name: "reopen the recorded phase despite a newer remote head", verify: verifyPinnedItemPhase},
		{name: "hydrate operator head without external PR"},
		{name: "reuse worker published head", change: "worker"},
		{name: "preserve dirty Code workspace", external: true, change: "dirty"},
		{name: "preserve operator Code workspace and recovery branch", change: "dirty"},
		{name: "preserve dirty detached Code and original branch holder", change: "dirty-held"},
		{name: "preserve Code workspace with detached landing", change: "dirty", detached: true},
		{name: "refuse dirty landing workspace", external: true, change: "landing-dirty", refusal: workspace.LandRefusalHeadMoved},
		{name: "refuse moved landing workspace", change: "landing-head", refusal: workspace.LandRefusalHeadMoved},
		{name: "refuse foreign landing workspace", change: "landing-repository", refusal: workspace.LandRefusalProtected},
		{name: "refuse mutable head", change: "mutable", refusal: workspace.LandRefusalMissingHead},
		{name: "unavailable reviewed commit refuses head moved", change: "missing", refusal: workspace.LandRefusalHeadMoved},
		{name: "refuse redirected landing parent", change: "path", unsafe: true},
		{name: "another reviewed head preserves earlier landing checkout", change: "version"},
		{name: "source lock cancellation preserves owners", change: "locked"},
		{name: "preserve moved source branch", external: true, change: "branch"},
		{name: "preserve another active source worktree", external: true, change: "held"},
		{name: "stale pull ref uses exact published branch", external: true, change: "remote"},
		{name: "stale pull ref refuses missing published branch", external: true, change: "remote-missing", refusal: workspace.LandRefusalHeadMoved},
		{name: "stale pull ref refuses moved published branch", external: true, change: "remote-moved", refusal: workspace.LandRefusalHeadMoved},
		{name: "refuse cross-project source", external: true, change: "repository", refusal: workspace.LandRefusalProtected},
		{name: "refuse cross-org external reference", external: true, change: "external", refusal: workspace.LandRefusalProtected},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if test.verify != nil {
				test.verify(t)
				return
			}
			fixture := newLandingFixture(t)
			branch := "detent/external-source"
			gitfixture.Git(t, fixture.source, "push", "origin", fixture.head+":refs/heads/"+branch, fixture.head+":refs/pull/7/head")
			receiver := filepath.Join(testenv.TempDir(t), "receiver")
			gitfixture.Git(t, fixture.source, "clone", "--no-local", "--single-branch", "--branch", "main", fixture.remote, receiver)
			if _, err := runGitAt(t.Context(), receiver, "cat-file", "-e", fixture.head+"^{commit}"); err == nil {
				t.Fatal("receiver already has the external commit")
			}
			repository := "https://github.com/example/repo"
			testenv.UseGitHubFixtureRemote(t, receiver, fixture.remote, repository)
			backendRoot := filepath.Join(testenv.TempDir(t), "workspaces")
			backend, err := workspace.NewLocalGit(workspace.LocalGitOptions{Root: backendRoot, SourceRoot: receiver, AutoBranch: !test.detached})
			if err != nil {
				t.Fatal(err)
			}
			var requests []string
			client, err := github.NewClient(github.ClientConfig{
				TokenSource: github.StaticTokenSource(t.Name()),
				HTTPClient: landingHTTPClient(func(req *http.Request) (*http.Response, error) {
					requests = append(requests, req.Method)
					body := fmt.Sprintf(`{"number":7,"state":"open","head":{"sha":"%s","ref":"%s","repo":{"full_name":"example/repo"}},"base":{"ref":"main","repo":{"full_name":"example/repo"}}}`, fixture.head, branch)
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			options := &workspace.LandOptions{Repository: repository, HeadSHA: fixture.head, GitHubClient: client}
			if test.external {
				options.External = &tracker.ChangeExternalReference{Provider: "github", ID: "7", URL: repository + "/pull/7"}
			}
			issue := workspace.Issue{ProjectID: "project", Identifier: "native-98", Landing: options}
			var before workspace.Info
			var unchanged []func()
			switch test.change {
			case "mutable":
				options.HeadSHA = "main"
			case "missing":
				options.HeadSHA = strings.Repeat("d", 40)
			case "path":
				other := gitfixture.SourceRepo(t)
				if err := os.MkdirAll(filepath.Join(backendRoot, ".detent"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(other, filepath.Join(backendRoot, ".detent", "landing")); err != nil {
					t.Fatal(err)
				}
				unchanged = append(unchanged, preserveLandingOwner(t, other))
			case "repository":
				options.Repository = "https://github.com/another/repo"
			case "external":
				options.External.URL = "https://github.com/another/repo/pull/7"
			case "remote", "remote-missing", "remote-moved":
				gitfixture.Git(t, fixture.remote, "update-ref", "refs/pull/7/head", fixture.remoteMain(t))
				if test.change == "remote-missing" {
					gitfixture.Git(t, fixture.remote, "update-ref", "-d", "refs/heads/"+branch)
				}
				if test.change == "remote-moved" {
					gitfixture.Git(t, fixture.remote, "update-ref", "refs/heads/"+branch, fixture.remoteMain(t))
				}
			case "branch", "held":
				gitfixture.Git(t, receiver, "branch", branch, "main")
				if test.change == "held" {
					active := filepath.Join(t.TempDir(), "active")
					gitfixture.Git(t, receiver, "worktree", "add", active, branch)
					unchanged = append(unchanged, preserveLandingOwner(t, active))
				}
			case "dirty", "dirty-held", "worker":
				gitfixture.Git(t, receiver, "fetch", "origin", fixture.head)
				prepared := issue
				prepared.Landing = nil
				if test.external {
					prepared.BranchName = branch
				}
				before, err = backend.Create(t.Context(), prepared)
				if err != nil {
					t.Fatal(err)
				}
				if test.change == "worker" {
					gitfixture.Git(t, before.Path, "reset", "--hard", fixture.head)
				}
				if test.change == "dirty" || test.change == "dirty-held" {
					recovery := filepath.Join(t.TempDir(), "recovery")
					gitfixture.Git(t, receiver, "worktree", "add", "-b", "operator/recovery", recovery, fixture.head)
					unchanged = append(unchanged, preserveLandingOwner(t, recovery))
					if err := os.WriteFile(filepath.Join(before.Path, "README.md"), []byte("staged source"), 0o600); err != nil {
						t.Fatal(err)
					}
					gitfixture.Git(t, before.Path, "add", "README.md")
					if err := os.WriteFile(filepath.Join(before.Path, "uncommitted"), []byte("keep me"), 0o600); err != nil {
						t.Fatal(err)
					}
					if test.change == "dirty-held" {
						gitfixture.Git(t, before.Path, "checkout", "--detach")
						holder := filepath.Join(t.TempDir(), "original-owner")
						gitfixture.Git(t, receiver, "worktree", "add", holder, before.Branch)
						unchanged = append(unchanged, preserveLandingOwner(t, holder))
					}
				}
			case "landing-dirty", "landing-head", "version":
				before, err = backend.Create(t.Context(), issue)
				if err != nil {
					t.Fatal(err)
				}
				switch test.change {
				case "landing-dirty":
					if err := os.WriteFile(filepath.Join(before.Path, "uncommitted"), []byte("keep me"), 0o600); err != nil {
						t.Fatal(err)
					}
				case "version":
					options.HeadSHA = fixture.remoteMain(t)
				default:
					gitfixture.Git(t, before.Path, "reset", "--hard", "main")
				}
			case "landing-repository":
				before, err = backend.Create(t.Context(), issue)
				if err != nil {
					t.Fatal(err)
				}
				if err := backend.CleanupLanding(t.Context(), before, issue); err != nil {
					t.Fatal(err)
				}
				gitfixture.SourceRepoAt(t, before.Path)
			}
			if before.Path != "" {
				unchanged = append(unchanged, preserveLandingOwner(t, before.Path))
			}
			unchanged = append(unchanged, preserveLandingOwner(t, receiver), preserveLandingOwner(t, fixture.source), preserveLandingOwner(t, fixture.info.Path))
			bundle := filepath.Join(t.TempDir(), "source.bundle")
			gitfixture.Git(t, fixture.info.Path, "bundle", "create", bundle, "HEAD")
			ctx := t.Context()
			if test.change == "locked" {
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cancelled
			}
			info, err := backend.Create(ctx, issue)
			if test.change == "locked" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("Create() error = %v, want cancellation while source lock is held", err)
				}
			} else if test.unsafe {
				if !errors.Is(err, workspace.ErrUnsafePath) {
					t.Fatalf("Create() error = %v, want unsafe path", err)
				}
			} else if test.refusal != "" {
				var refusal *workspace.LandRefusal
				if !errors.As(err, &refusal) || refusal.Kind != test.refusal {
					t.Fatalf("Create() error = %v, want %s", err, test.refusal)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				head, err := backend.Head(t.Context(), info, issue)
				if err != nil || strings.TrimSpace(head) != options.HeadSHA || test.external && (info.ReviewBranch != branch || info.Branch == branch) {
					t.Fatalf("landing workspace = %#v, head %s, error %v", info, head, err)
				}
				if before.Path != "" && info.Path == before.Path {
					t.Fatal("landing reused Code workspace")
				}
				if err := backend.VerifyReviewTree(t.Context(), info, issue); err != nil {
					t.Fatal(err)
				}
			}
			if test.change == "dirty" {
				if contents, err := os.ReadFile(filepath.Join(before.Path, "uncommitted")); err != nil || string(contents) != "keep me" {
					t.Fatalf("dirty workspace was altered: %s, %v", contents, err)
				}
			}
			if _, err := os.Stat(bundle); err != nil {
				t.Fatal("source bundle was removed", err)
			}
			if head := strings.TrimSpace(gitfixture.Git(t, fixture.info.Path, "rev-parse", "HEAD")); head != fixture.head {
				t.Fatal("source worktree was changed", head)
			}
			for _, check := range unchanged {
				check()
			}
			for _, method := range requests {
				if method != http.MethodGet {
					t.Fatalf("workspace hydration performed external writes: %v", requests)
				}
			}
		})
	}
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
		gitPath := strings.TrimSpace(gitfixture.Git(t, path, "rev-parse", "--git-path", name))
		if !filepath.IsAbs(gitPath) {
			gitPath = filepath.Join(path, gitPath)
		}
		data, err := os.ReadFile(gitPath)
		if err != nil {
			t.Fatal(err)
		}
		files[gitPath] = data
	}
	head := gitfixture.Git(t, path, "rev-parse", "HEAD")
	return func() {
		t.Helper()
		for name, expected := range files {
			actual, err := os.ReadFile(name)
			if err != nil || !bytes.Equal(actual, expected) {
				t.Fatalf("landing changed owner file %s: %v", name, err)
			}
		}
		if actual := gitfixture.Git(t, path, "rev-parse", "HEAD"); actual != head {
			t.Fatalf("landing changed owner head at %s: %s", path, actual)
		}
	}
}

func TestLocalGitLandChangeMethods(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		method      string
		wantParents int
		wantCommits int
		mode        string
	}{
		{name: "squash", method: "squash", wantParents: 1, wantCommits: 1},
		{name: "rolling squash", method: "squash", wantParents: 1, wantCommits: 1, mode: gate.LandingRollingBarrier},
		{name: "merge", method: "merge", wantParents: 2, wantCommits: 1},
		{name: "rebase", method: "rebase", wantParents: 1, wantCommits: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newLandingFixture(t)
			f.advanceMain(t, "main.txt", "main\n")
			before := f.remoteMain(t)
			result, err := f.backend.LandChange(context.Background(), f.info, f.issue, workspace.LandOptions{HeadSHA: f.head, Method: test.method, Message: "Land the feature", PushAttemptBranch: true, LandingMode: test.mode, ValidationCommand: "test -f main.txt && test -f feature.txt"})
			if err != nil {
				t.Fatalf("LandChange() error = %v", err)
			}
			after := f.remoteMain(t)
			if result.MergeSHA != after || result.BaseRef != "main" || result.BaseBefore != before || result.Method != test.method || !result.AttemptBranchPushed {
				t.Fatalf("result = %#v, remote main = %s (was %s)", result, after, before)
			}
			gitfixture.Git(t, f.source, "fetch", "origin")
			landedTree := strings.TrimSpace(gitfixture.Git(t, f.source, "rev-parse", after+"^{tree}"))
			if result.Gate.HeadSHA != after || result.Gate.TreeSHA != landedTree || result.Gate.ExitCode != 0 || result.Gate.DurationNS <= 0 {
				t.Fatalf("gate did not validate the landed tree: %#v, landed tree=%s", result.Gate, landedTree)
			}
			parents := strings.Fields(strings.TrimSpace(gitfixture.Git(t, f.source, "rev-list", "--parents", "-n", "1", after)))
			if len(parents)-1 != test.wantParents {
				t.Fatalf("landed commit has %d parents, want %d", len(parents)-1, test.wantParents)
			}
			commits := strings.Split(strings.TrimSpace(gitfixture.Git(t, f.source, "rev-list", before+".."+after)), "\n")
			if test.method != "merge" && len(commits) != test.wantCommits {
				t.Fatalf("base advanced by %d commits, want %d", len(commits), test.wantCommits)
			}
			tree := gitfixture.Git(t, f.source, "show", after+":feature.txt")
			if !strings.Contains(tree, "more") {
				t.Fatalf("landed feature.txt = %q", tree)
			}
			if got := strings.TrimSpace(gitfixture.Git(t, f.remote, "rev-parse", "refs/heads/"+f.info.Branch)); got != f.head {
				t.Fatalf("attempt branch on the remote = %s, want %s", got, f.head)
			}
			if entries, err := os.ReadDir(filepath.Dir(f.info.Path)); err == nil {
				for _, entry := range entries {
					if strings.HasPrefix(entry.Name(), "landing-") {
						t.Fatalf("landing worktree %s was left behind", entry.Name())
					}
				}
			}
		})
	}
}

func TestLocalGitLandingAlreadyContains(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{false, true} {
		for _, test := range []struct {
			name        string
			method      string
			ancestor    bool
			cherryPick  bool
			reverted    bool
			sourceBase  string
			empty       bool
			normal      bool
			trailer     string
			partial     bool
			unpublished bool
			mismatch    string
			wantReuse   bool
			wantCurrent bool
			wantKind    string
		}{
			{name: "ancestor squash", method: "squash", ancestor: true, wantReuse: true},
			{name: "ancestor merge", method: "merge", ancestor: true, wantReuse: true},
			{name: "ancestor rebase", method: "rebase", ancestor: true, wantReuse: true},
			{name: "exact squash trailer", trailer: "exact", wantReuse: true},
			{name: "different head of same Change", trailer: "different head", wantReuse: true, wantCurrent: true},
			{name: "different Change of same head", trailer: "different change", wantReuse: true, wantCurrent: true},
			{name: "trailer with extra text", trailer: "extra text", wantReuse: true, wantCurrent: true},
			{name: "identical content without trailer", wantReuse: true, wantCurrent: true},
			{name: "cherry-picked squash", method: "squash", cherryPick: true, wantReuse: true, wantCurrent: true},
			{name: "cherry-picked merge", method: "merge", cherryPick: true, wantReuse: true, wantCurrent: true},
			{name: "cherry-picked rebase", method: "rebase", cherryPick: true, wantReuse: true, wantCurrent: true},
			{name: "reverted ancestor and cherry-picked tail do not prove incorporation", reverted: true, wantKind: workspace.LandRefusalNothing},
			{name: "missing reviewed base does not prove incorporation", sourceBase: "missing", wantKind: workspace.LandRefusalNothing},
			{name: "unavailable reviewed base does not prove incorporation", sourceBase: "unavailable", wantKind: workspace.LandRefusalNothing},
			{name: "invalid reviewed base does not prove incorporation", sourceBase: "invalid", wantKind: workspace.LandRefusalNothing},
			{name: "empty own delta squash", method: "squash", empty: true, wantKind: workspace.LandRefusalNothing},
			{name: "empty own delta merge", method: "merge", empty: true, wantKind: workspace.LandRefusalNothing},
			{name: "empty own delta rebase", method: "rebase", empty: true, wantKind: workspace.LandRefusalNothing},
			{name: "normal squash", method: "squash", normal: true},
			{name: "partial change is not already delivered", partial: true, trailer: "different head"},
			{name: "unpublished trailer still requires push", trailer: "exact", unpublished: true},
			{name: "delivered head cannot bypass current head verification", ancestor: true, mismatch: "head", wantKind: workspace.LandRefusalHeadMoved},
			{name: "delivered head cannot bypass worktree verification", ancestor: true, mismatch: "dirty", wantKind: workspace.LandRefusalHeadMoved},
			{name: "delivered head cannot bypass validation receipt", ancestor: true, mismatch: "receipt", wantKind: workspace.LandRefusalHeadMoved},
		} {
			if test.mismatch == "receipt" && !native {
				continue
			}
			t.Run(fmt.Sprintf("native=%t/%s", native, test.name), func(t *testing.T) {
				t.Parallel()
				f := newLandingFixture(t)
				base := f.remoteMain(t)
				integrated := f.head
				if test.empty {
					gitfixture.Git(t, f.info.Path, "revert", "--no-commit", base+".."+f.head)
					gitfixture.Git(t, f.info.Path, "commit", "-m", "revert source delta")
					f.head = strings.TrimSpace(gitfixture.Git(t, f.info.Path, "rev-parse", "HEAD"))
				} else if test.reverted {
					gitfixture.Git(t, f.info.Path, "restore", "--source=HEAD^", "--", "feature.txt")
					if err := os.WriteFile(filepath.Join(f.info.Path, "tail.txt"), []byte("independent reviewed tail\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					gitfixture.Git(t, f.info.Path, "add", "feature.txt", "tail.txt")
					gitfixture.Git(t, f.info.Path, "commit", "--amend", "-m", "independent reviewed tail")
					f.head = strings.TrimSpace(gitfixture.Git(t, f.info.Path, "rev-parse", "HEAD"))
					gitfixture.Git(t, f.source, "merge", "--ff-only", f.head+"^")
					gitfixture.Git(t, f.source, "revert", "--no-edit", "HEAD")
					gitfixture.Git(t, f.source, "cherry-pick", f.head)
				} else if test.cherryPick {
					f.advanceMain(t, "independent.txt", "independent base work\n")
					gitfixture.Git(t, f.source, "cherry-pick", base+".."+f.head)
				} else if test.ancestor {
					gitfixture.Git(t, f.source, "merge", "--ff-only", f.head)
				} else if !test.normal {
					squashedHead := f.head
					if test.partial {
						squashedHead = strings.TrimSpace(gitfixture.Git(t, f.info.Path, "rev-parse", "HEAD^"))
					}
					gitfixture.Git(t, f.source, "merge", "--squash", squashedHead)
					change, trailerHead := "change_1", f.head
					if test.trailer == "different head" {
						trailerHead = strings.TrimSpace(gitfixture.Git(t, f.info.Path, "rev-parse", "HEAD^"))
					}
					if test.trailer == "different change" {
						change = "change_other"
					}
					message := "Prior squash"
					if test.trailer != "" {
						message += fmt.Sprintf("\n\nChange Request %s, round 1, head %s.", change, trailerHead)
						if test.trailer == "extra text" {
							message += " unverified"
						}
					}
					gitfixture.Git(t, f.source, "commit", "-m", message)
					integrated = strings.TrimSpace(gitfixture.Git(t, f.source, "rev-parse", "HEAD"))
				}
				if !test.unpublished {
					f.advanceMain(t, "later.txt", "later independent delivery\n")
				}
				before := f.remoteMain(t)
				if test.wantCurrent {
					integrated = before
				}
				if err := os.WriteFile(filepath.Join(f.remote, "hooks", "pre-receive"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				if test.partial || test.unpublished || test.normal {
					if err := os.Remove(filepath.Join(f.remote, "hooks", "pre-receive")); err != nil {
						t.Fatal(err)
					}
				}
				opts := workspace.LandOptions{ChangeID: "change_1", Native: native, HeadSHA: f.head, SourceBaseSHA: base, Method: test.method}
				switch test.sourceBase {
				case "missing":
					opts.SourceBaseSHA = ""
				case "unavailable":
					opts.SourceBaseSHA = strings.Repeat("a", 40)
				case "invalid":
					opts.SourceBaseSHA = "main"
				}
				if test.mismatch == "head" {
					opts.HeadSHA = strings.TrimSpace(gitfixture.Git(t, f.info.Path, "rev-parse", "HEAD^"))
				}
				if test.mismatch == "dirty" {
					if err := os.WriteFile(filepath.Join(f.info.Path, "feature.txt"), []byte("unreviewed\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if test.mismatch == "receipt" {
					opts.ValidationCommand = "true"
					opts.Validation = &gate.CommandResult{Command: "true", HeadSHA: f.head, TreeSHA: strings.Repeat("a", 40), DurationNS: 1}
				}
				result, err := f.backend.LandChange(t.Context(), f.info, f.issue, opts)
				wantKind := test.wantKind
				if test.partial && !native {
					wantKind = workspace.LandRefusalConflict
				}
				if wantKind != "" {
					var refusal *workspace.LandRefusal
					if !errors.As(err, &refusal) || refusal.Kind != wantKind || result.MergeSHA != "" || f.remoteMain(t) != before {
						t.Fatalf("unproven source treated as delivered: result=%+v error=%v", result, err)
					}
					if test.empty && (refusal.BaseSHA != before || refusal.TargetBranch != "main") {
						t.Fatalf("empty landing lost current-base verification source: %+v", refusal)
					}

					return
				}
				method := test.method
				if method == "" {
					method = "squash"
				}
				if err != nil || result.MergeSHA == "" || result.BaseRef != "main" || result.Method != method {
					t.Fatalf("landing receipt = %+v, error = %v", result, err)
				}
				if test.wantReuse {
					if result.MergeSHA != integrated || result.BaseBefore != before || f.remoteMain(t) != before {
						t.Fatalf("existing delivery lost receipt or pushed: %+v", result)
					}
				} else if result.MergeSHA == integrated || f.remoteMain(t) == before || result.BaseBefore != base && test.unpublished {
					t.Fatalf("undelivered source did not follow normal landing: %+v", result)
				}
				if got := strings.TrimSpace(gitfixture.Git(t, f.info.Path, "rev-parse", "HEAD")); got != f.head {
					t.Fatalf("reviewed head changed to %s", got)
				}
			})
		}
	}
}

func TestRetainedWorktreeCleanupRequiresVerifiedLanding(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"none", "uncommitted", "unpushed"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			f := newLandingFixture(t)
			issue := f.issue
			issue.RetainedLanding = true
			options := workspace.LandOptions{HeadSHA: f.head, Method: "squash"}
			issue.Landing = &options
			if err := f.backend.CleanupLanding(t.Context(), f.info, issue); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(f.info.Path); err != nil {
				t.Fatalf("worktree was removed before landing: %v", err)
			}
			landed, err := f.backend.LandChange(t.Context(), f.info, issue, options)
			if err != nil || landed.MergeSHA == "" || f.remoteMain(t) != landed.MergeSHA {
				t.Fatalf("landing was not verified on the target: %+v, %v", landed, err)
			}
			issue.Terminal, issue.LandedHeadSHA = true, f.head
			switch change {
			case "uncommitted":
				if err := os.WriteFile(filepath.Join(f.info.Path, "unpublished.txt"), []byte("unpublished"), 0600); err != nil {
					t.Fatal(err)
				}
			case "unpushed":
				gitfixture.Git(t, f.info.Path, "commit", "--allow-empty", "-m", "Unpublished commit")
			}
			err = f.backend.CleanupLanding(t.Context(), f.info, issue)
			_, statErr := os.Stat(f.info.Path)
			if change == "none" {
				if err != nil || !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("verified landed worktree was not retired: cleanup=%v stat=%v", err, statErr)
				}
			} else if !errors.Is(err, workspace.ErrWorkspacePreserved) || statErr != nil {
				t.Fatalf("unpublished work was not preserved: cleanup=%v stat=%v", err, statErr)
			}
		})
	}
}

func TestLocalGitLandingCleanup(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"landed", "refused", "conflict", "error", "cancelled", "unreported"} {
		t.Run(outcome, func(t *testing.T) {
			t.Parallel()
			f := newLandingFixture(t)
			repository := "https://github.com/example/repo"
			testenv.UseGitHubFixtureRemote(t, f.source, f.remote, repository)
			opts := workspace.LandOptions{HeadSHA: f.head, Method: "squash", Repository: repository}
			issue := f.issue
			preparedOptions := opts
			issue.Landing = &preparedOptions
			info, err := f.backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			if outcome == "refused" || outcome == "error" || outcome == "cancelled" {
				gitfixture.Git(t, f.source, "worktree", "add", "--detach", filepath.Join(f.root, "landing-"+info.Key), f.head)
			}
			switch outcome {
			case "refused":
				opts.HeadSHA = strings.Repeat("d", 40)
			case "conflict":
				f.advanceMain(t, "feature.txt", "conflicting\n")
			case "error":
				opts.Remote = "missing"
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if outcome == "cancelled" {
				cancel()
			}
			result, err := f.backend.LandChange(ctx, info, issue, opts)
			if (outcome == "landed" || outcome == "unreported") != (err == nil) {
				t.Fatalf("landing outcome %s: %v", outcome, err)
			}
			if outcome == "unreported" {
				if err := workspace.RecordLanding(t.Context(), info, f.head, result); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.backend.CleanupLanding(context.WithoutCancel(ctx), info, issue); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{info.Path, filepath.Join(f.root, "landing-"+info.Key)} {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("landing directory remains: %s: %v", path, err)
				}
				if got := gitfixture.Git(t, f.source, "worktree", "list", "--porcelain"); strings.Contains(got, filepath.ToSlash(path)) {
					t.Fatalf("landing registration remains: %s\n%s", path, got)
				}
			}
			if outcome == "unreported" {
				gitfixture.Git(t, f.source, "worktree", "add", "--detach", info.Path, f.head)
				if kept, ok := keptLanding(t.Context(), info.Path, f.head, "refs/remotes/origin/main"); !ok || kept.MergeSHA != result.MergeSHA {
					t.Fatalf("landing receipt lost after cleanup: %+v, %v", kept, ok)
				}
			}
		})
	}
}

func TestLocalGitLandChangeRefusals(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		integration     bool
		name            string
		arrange         func(*testing.T, landingFixture) workspace.LandOptions
		wantKind        string
		wantGateMessage string
		gateFailure     bool
	}{
		{name: "absorbed source verifies without another merge", integration: true, arrange: func(t *testing.T, f landingFixture) workspace.LandOptions {
			f.absorb(t)
			f.advanceMain(t, "unrelated.txt", "later work\n")
			return workspace.LandOptions{HeadSHA: f.head, Method: "squash"}
		}},
		{name: "discarded source does not prove integration", integration: true, arrange: func(t *testing.T, f landingFixture) workspace.LandOptions {
			f.advanceMain(t, "unrelated.txt", "different work\n")
			gitfixture.Git(t, f.info.Path, "reset", "--hard", f.remoteMain(t))
			return workspace.LandOptions{HeadSHA: f.head, Method: "squash"}
		}, wantKind: workspace.LandRefusalNothing},
		{name: "reverted absorbed source does not prove integration", integration: true, arrange: func(t *testing.T, f landingFixture) workspace.LandOptions {
			f.absorb(t)
			gitfixture.Git(t, f.source, "rm", "feature.txt")
			gitfixture.Git(t, f.source, "commit", "-m", "discard feature")
			gitfixture.Git(t, f.source, "push", "origin", "main")
			gitfixture.Git(t, f.info.Path, "reset", "--hard", f.remoteMain(t))
			return workspace.LandOptions{HeadSHA: f.head, Method: "squash"}
		}, wantKind: workspace.LandRefusalNothing},
		{name: "revert after the absorbed checkpoint refuses the current base", integration: true, arrange: func(t *testing.T, f landingFixture) workspace.LandOptions {
			f.absorb(t)
			gitfixture.Git(t, f.source, "rm", "feature.txt")
			gitfixture.Git(t, f.source, "commit", "-m", "revert after checkpoint")
			gitfixture.Git(t, f.source, "push", "origin", "main")
			return workspace.LandOptions{HeadSHA: f.head, Method: "squash"}
		}, wantKind: workspace.LandRefusalNothing},
		{name: "unpublished checkpoint cannot identify the actual base", integration: true, arrange: func(t *testing.T, f landingFixture) workspace.LandOptions {
			return workspace.LandOptions{HeadSHA: f.head, Method: "squash"}
		}, wantKind: workspace.LandRefusalNothing},
		{name: "unchanged reviewed source proves an existing squash", integration: true, arrange: func(t *testing.T, f landingFixture) workspace.LandOptions {
			gitfixture.Git(t, f.source, "merge", "--squash", f.head)
			gitfixture.Git(t, f.source, "commit", "-m", "existing delivery")
			gitfixture.Git(t, f.source, "push", "origin", "main")
			return workspace.LandOptions{HeadSHA: f.head, Method: "squash"}
		}},
		{name: "unchanged release source verifies its target branch", integration: true, arrange: func(t *testing.T, f landingFixture) workspace.LandOptions {
			gitfixture.Git(t, f.source, "push", "origin", f.head+":refs/heads/release/v1.2")
			return workspace.LandOptions{HeadSHA: f.head, Method: "squash", TargetBranch: "release/v1.2"}
		}},
		{name: "default branch delivery does not prove release delivery", integration: true, arrange: func(t *testing.T, f landingFixture) workspace.LandOptions {
			gitfixture.Git(t, f.source, "push", "origin", "main:refs/heads/release/v1.2")
			gitfixture.Git(t, f.source, "merge", "--ff-only", f.head)
			gitfixture.Git(t, f.source, "push", "origin", "main")
			return workspace.LandOptions{HeadSHA: f.head, Method: "squash", TargetBranch: "release/v1.2"}
		}, wantKind: workspace.LandRefusalNothing},
		{name: "empty published source is not a deliverable", integration: true, arrange: func(t *testing.T, f landingFixture) workspace.LandOptions {
			f.absorb(t)
			return workspace.LandOptions{HeadSHA: strings.TrimSpace(gitfixture.Git(t, f.source, "rev-parse", "HEAD^")), Method: "squash"}
		}, wantKind: workspace.LandRefusalNothing},
		{name: "gate failure preserves reviewed source and remote base", gateFailure: true, wantGateMessage: "landing gate failed:", arrange: func(t *testing.T, f landingFixture) workspace.LandOptions {
			return workspace.LandOptions{HeadSHA: f.head, Method: "squash", ValidationCommand: "git cat-file -e lint-failure-sentinel"}
		}},
		{name: "worktree moved past the reviewed head", arrange: func(t *testing.T, f landingFixture) workspace.LandOptions {
			t.Helper()
			if err := os.WriteFile(filepath.Join(f.info.Path, "late.txt"), []byte("late\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			gitfixture.Git(t, f.info.Path, "add", "late.txt")
			gitfixture.Git(t, f.info.Path, "commit", "-m", "after review")
			return workspace.LandOptions{HeadSHA: f.head, Method: "squash"}
		}, wantKind: workspace.LandRefusalHeadMoved},
		{name: "reviewed head unknown to the checkout", arrange: func(t *testing.T, f landingFixture) workspace.LandOptions {
			return workspace.LandOptions{HeadSHA: strings.Repeat("d", 40), Method: "squash"}
		}, wantKind: workspace.LandRefusalMissingHead},
		{name: "conflict with the base", arrange: func(t *testing.T, f landingFixture) workspace.LandOptions {
			t.Helper()
			f.advanceMain(t, "feature.txt", "conflicting\n")
			return workspace.LandOptions{HeadSHA: f.head, Method: "squash"}
		}, wantKind: workspace.LandRefusalConflict},
		{name: "gate cannot rewrite the validated source", arrange: func(t *testing.T, f landingFixture) workspace.LandOptions {
			t.Helper()
			return workspace.LandOptions{HeadSHA: f.head, Method: "squash", ValidationCommand: "printf changed > feature.txt"}
		}, wantKind: workspace.LandRefusalHeadMoved},
		{name: "nothing left to land", arrange: func(t *testing.T, f landingFixture) workspace.LandOptions {
			t.Helper()
			base := f.remoteMain(t)
			gitfixture.Git(t, f.info.Path, "revert", "--no-commit", base+".."+f.head)
			gitfixture.Git(t, f.info.Path, "commit", "-m", "revert source delta")
			return workspace.LandOptions{HeadSHA: strings.TrimSpace(gitfixture.Git(t, f.info.Path, "rev-parse", "HEAD")), Method: "squash"}
		}, wantKind: workspace.LandRefusalNothing},
		{name: "base branch requires pull requests", arrange: func(t *testing.T, f landingFixture) workspace.LandOptions {
			t.Helper()
			hook := filepath.Join(f.remote, "hooks", "pre-receive")
			if err := os.WriteFile(hook, []byte("#!/bin/sh\necho 'GH006: Protected branch update failed for refs/heads/main.' >&2\necho 'Changes must be made through a pull request.' >&2\nexit 1\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			return workspace.LandOptions{HeadSHA: f.head, Method: "squash"}
		}, wantKind: workspace.LandRefusalProtected},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newLandingFixture(t)
			sourceBase := f.remoteMain(t)
			opts := test.arrange(t, f)
			before := f.remoteMain(t)
			var err error
			var result workspace.LandResult
			if test.integration {
				const repository = "https://github.com/example/integration"
				testenv.UseGitHubFixtureRemote(t, f.source, f.remote, repository)
				opts.Repository = repository
				base := strings.TrimSpace(gitfixture.Git(t, f.info.Path, "rev-parse", "HEAD"))
				result, verifyErr := f.backend.VerifyIntegratedChange(t.Context(), f.info, f.issue, opts, sourceBase, base)
				err = verifyErr
				if test.wantKind == "" {
					target, merge := "main", before
					if opts.TargetBranch != "" {
						target = opts.TargetBranch
						merge = strings.TrimSpace(gitfixture.Git(t, f.remote, "rev-parse", "refs/heads/"+target))
					}
					if err != nil || result.MergeSHA != merge || result.BaseRef != target || result.Method != "squash" || f.remoteMain(t) != before || strings.TrimSpace(gitfixture.Git(t, f.info.Path, "rev-parse", "HEAD")) != base {
						t.Fatalf("integration proof = %+v, error = %v", result, err)
					}
					return
				}
			} else {
				result, err = f.backend.LandChange(context.Background(), f.info, f.issue, opts)
			}
			if test.gateFailure {
				if result.Gate.Command != opts.ValidationCommand || result.Gate.ExitCode == 0 || result.Gate.DurationNS <= 0 || !validLandingHead(result.Gate.TreeSHA) {
					t.Fatalf("failed landing gate lost receipt: %#v", result)
				}
				var validation *workspace.ValidationError
				if !errors.As(err, &validation) || !errors.Is(err, validation.Err) || validation.Result.Stage != gate.StageLanding || validation.Result.Command != opts.ValidationCommand || validation.Result.ExitCode == 0 || validation.Result.DurationNS <= 0 || !strings.HasPrefix(err.Error(), test.wantGateMessage) || !strings.Contains(validation.Output, "lint-failure-sentinel") || f.remoteMain(t) != before || strings.TrimSpace(gitfixture.Git(t, f.info.Path, "rev-parse", "HEAD")) != f.head {
					t.Fatalf("failed gate changed source or base: %v", err)
				}
				return
			}
			var refusal *workspace.LandRefusal
			if !errors.As(err, &refusal) || refusal.Kind != test.wantKind {
				t.Fatalf("LandChange() error = %v, want a %s refusal", err, test.wantKind)
			}
			if test.wantKind == workspace.LandRefusalConflict && (!result.Rebased || !strings.Contains(refusal.Reason, "feature.txt")) {
				t.Fatalf("conflict retry lost marker or files: result=%#v refusal=%v", result, refusal)
			}
			if test.wantKind == workspace.LandRefusalProtected && (refusal.TargetBranch != "main" || !strings.Contains(refusal.Reason, "Changes must be made through a pull request.")) {
				t.Fatalf("protected refusal = %#v", refusal)
			}
			if after := f.remoteMain(t); after != before {
				t.Fatalf("a refused landing moved the base from %s to %s", before, after)
			}
			if status := strings.TrimSpace(gitfixture.Git(t, f.info.Path, "status", "--porcelain")); status != "" {
				t.Fatalf("a refused landing dirtied the attempt worktree: %q", status)
			}
		})
	}
}

func TestLocalGitLandChangeReportsAKeptLanding(t *testing.T) {
	t.Parallel()
	f := newLandingFixture(t)
	sourceBase := f.remoteMain(t)
	first, err := f.backend.LandChange(context.Background(), f.info, f.issue, workspace.LandOptions{HeadSHA: f.head, Method: "squash", Message: "Land the feature", ValidationCommand: "true"})
	if err != nil {
		t.Fatalf("LandChange() error = %v", err)
	}
	// The report to the hub failed after the push: the landing is kept.
	if err := workspace.RecordLanding(context.Background(), f.info, f.head, first); err != nil {
		t.Fatal(err)
	}
	again, err := f.backend.LandChange(context.Background(), f.info, f.issue, workspace.LandOptions{HeadSHA: f.head, Method: "squash", Message: "Land the feature", ValidationCommand: "true"})
	if err != nil {
		t.Fatalf("a kept landing was not reported: %v", err)
	}
	if !reflect.DeepEqual(again.Gate, first.Gate) || again.Gate.Command != "true" || again.MergeSHA != first.MergeSHA || again.BaseRef != first.BaseRef || f.remoteMain(t) != first.MergeSHA {
		t.Fatalf("kept landing = %#v, first = %#v, remote = %s", again, first, f.remoteMain(t))
	}
	if err := workspace.ForgetLanding(context.Background(), f.info); err != nil {
		t.Fatal(err)
	}
	again, err = f.backend.LandChange(context.Background(), f.info, f.issue, workspace.LandOptions{HeadSHA: f.head, SourceBaseSHA: sourceBase, Method: "squash"})
	if err != nil || again.MergeSHA != first.MergeSHA || again.Gate.Command != "" || f.remoteMain(t) != first.MergeSHA {
		t.Fatalf("forgotten receipt did not reprove incorporation: result=%+v error=%v", again, err)
	}
	// A kept landing whose commit is no longer on the base is forgotten.
	if err := workspace.RecordLanding(context.Background(), f.info, f.head, workspace.LandResult{MergeSHA: strings.Repeat("d", 40), BaseRef: "main", Method: "squash"}); err != nil {
		t.Fatal(err)
	}
	again, err = f.backend.LandChange(context.Background(), f.info, f.issue, workspace.LandOptions{HeadSHA: f.head, SourceBaseSHA: sourceBase, Method: "squash"})
	if err != nil || again.MergeSHA != first.MergeSHA || f.remoteMain(t) != first.MergeSHA {
		t.Fatalf("stale receipt did not reprove incorporation: result=%+v error=%v", again, err)
	}
}

func verifyRetainedItemLanding(t *testing.T) {
	t.Helper()
	f := newLandingFixture(t)
	gitfixture.Git(t, f.source, "remote", "set-url", "origin", "https://example.test/owner/repository.git")
	issue := f.issue
	issue.RetainedLanding = true
	issue.Landing = &workspace.LandOptions{Repository: workspace.RepositoryURL(t.Context(), f.source), HeadSHA: f.head}
	info, err := f.backend.Create(t.Context(), issue)
	if err != nil || info.Path != f.info.Path || info.Branch != f.info.Branch || info.Created {
		t.Fatalf("landing should reuse the item workspace: %+v %v", info, err)
	}
	issue.Landing.HeadSHA = strings.Repeat("a", 40)
	if _, err := f.backend.Create(t.Context(), issue); err == nil {
		t.Fatal("landing accepted a different head")
	}
}

func verifyPinnedItemPhase(t *testing.T) {
	t.Helper()
	f := newLandingFixture(t)
	branch := f.info.PublishBranch()
	gitfixture.Git(t, f.info.Path, "push", "origin", "HEAD:refs/heads/"+branch)
	tree := strings.TrimSpace(gitfixture.Git(t, f.info.Path, "rev-parse", "HEAD^{tree}"))
	gitfixture.Git(t, f.info.Path, "commit", "--allow-empty", "-m", "Later unrecorded source")
	gitfixture.Git(t, f.info.Path, "push", "origin", "HEAD:refs/heads/"+branch)
	checkout := filepath.Join(t.TempDir(), "replacement")
	gitfixture.Git(t, f.source, "clone", "--", f.remote, checkout)
	repo := "https://example.test/owner/repository"
	gitfixture.Git(t, checkout, "remote", "set-url", "origin", repo)
	gitfixture.Git(t, checkout, "config", "url."+f.remote+".insteadOf", repo)
	replacement, err := workspace.NewLocalGit(workspace.LocalGitOptions{Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: checkout, AutoBranch: true})
	if err != nil {
		t.Fatal(err)
	}
	issue := f.issue
	issue.PhaseSource = &tracker.NativePhaseReceipt{Branch: branch, HeadSHA: f.head, TreeSHA: tree}
	info, err := replacement.Create(t.Context(), issue)
	if err != nil {
		t.Fatal(err)
	}
	head, err := replacement.Head(t.Context(), info, issue)
	if err != nil || head != f.head || !info.Created {
		t.Fatalf("replacement used %s, want the recorded phase commit %s: %v", head, f.head, err)
	}
}

func TestLocalGitNativeLanding(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name            string
		invalid         int
		moved           bool
		rolling         bool
		receiptMismatch string
		audit           string
		advanced        bool
		patchBytes      int
		alreadyContains string
	}{
		{name: "AlreadyContains ancestor returns the existing landing", invalid: -1, alreadyContains: "ancestor"},
		{name: "AlreadyContains squash trailer returns the existing landing", invalid: -1, alreadyContains: "squash"},
		{name: "audited ancestor returns the existing landing", invalid: -1, alreadyContains: "ancestor", audit: "pass"},
		{name: "audited squash trailer returns the existing landing", invalid: -1, alreadyContains: "squash", audit: "pass"},
		{name: "audited incorporated delta returns the existing landing", invalid: -1, alreadyContains: "content", audit: "pass"},
		{name: "blocking incorporated audit refuses receipt", invalid: -1, alreadyContains: "content", audit: "rework"},
		{name: "stale incorporated audit refuses receipt", invalid: -1, alreadyContains: "content", audit: "stale"},
		{name: "failed incorporated audit refuses receipt", invalid: -1, alreadyContains: "content", audit: "failure"},
		{name: "legacy rolling preserves the validated head", invalid: -1, rolling: true},
		{name: "legacy rolling moved base resquashes", invalid: -1, moved: true, rolling: true},
		{name: "clean validated head skips gate", invalid: -1},
		{name: "missing validation refuses", invalid: 0},
		{name: "wrong head receipt refuses", invalid: 0, receiptMismatch: "head"},
		{name: "wrong tree receipt refuses", invalid: 0, receiptMismatch: "tree"},
		{name: "moved base resquashes without a gate", invalid: -1, moved: true},
		{name: "audit refreshed after approval base advances", invalid: -1, audit: "pass", advanced: true},
		{name: "audit refreshed after rejected push", invalid: -1, audit: "pass", moved: true},
		{name: "audit captures above prompt limit", invalid: -1, audit: "pass", patchBytes: 300 << 10},
		{name: "audit captures above tracker limit", invalid: -1, audit: "pass", patchBytes: 21 << 20},
		{name: "stale audit refuses push", invalid: -1, audit: "stale"},
		{name: "blocking audit refuses push", invalid: -1, audit: "rework"},
		{name: "backend failure refuses push without finding", invalid: -1, audit: "failure"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newLandingFixture(t)
			fixtureBase := f.remoteMain(t)
			var audits []securityaudit.Run
			issue := workspace.Issue{Identifier: "native"}
			info, err := f.backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			file := "change.txt"
			if err := os.WriteFile(filepath.Join(info.Path, file), []byte("feature\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if test.patchBytes > 0 {
				gitfixture.WriteFile(t, info.Path, file, strings.Repeat("feature line\n", test.patchBytes/13+1))
				gitfixture.WriteFile(t, info.Path, "zz-late.txt", "late security change\n")
			}
			gitfixture.Git(t, info.Path, "add", ".")
			gitfixture.Git(t, info.Path, "commit", "-m", file)
			head := strings.TrimSpace(gitfixture.Git(t, info.Path, "rev-parse", "HEAD"))
			tree := strings.TrimSpace(gitfixture.Git(t, info.Path, "rev-parse", "HEAD^{tree}"))
			originalPatch := gitfixture.Git(t, info.Path, "diff", "--no-ext-diff", "--no-textconv", "--find-renames", fixtureBase, head, "--")
			originalHash := sha256.Sum256([]byte(originalPatch))
			options := workspace.LandOptions{Native: true, HeadSHA: head, Method: "squash", TargetBranch: "main", Message: file, ValidationCommand: "exit 73", Validation: &gate.CommandResult{Command: "exit 73", HeadSHA: head, TreeSHA: tree, DurationNS: int64(time.Second)}}
			options.ChangeID = "change_native"
			options.SourceBaseSHA = fixtureBase
			if test.rolling {
				options.LandingMode = gate.LandingRollingBarrier
			}
			if test.invalid == 0 {
				switch test.receiptMismatch {
				case "head":
					options.Validation.HeadSHA = strings.Repeat("a", 40)
				case "tree":
					options.Validation.TreeSHA = strings.Repeat("a", 40)
				default:
					options.Validation = nil
				}
			}
			if test.audit != "" {
				options.Repository = workspace.RepositoryURL(t.Context(), info.Path)
				options.SecurityAuditRequired = true
				options.SecurityAudit = func(_ context.Context, diff workspace.FileDiffs) (*tracker.SecurityAuditReview, error) {
					if test.audit == "failure" {
						return nil, errors.New("backend unavailable")
					}
					var captured strings.Builder
					for _, changed := range diff.Files {
						captured.WriteString(changed.Patch)
					}
					if diff.Truncated || sha256.Sum256([]byte(captured.String())) != originalHash {
						t.Errorf("audit captured %d of %d bytes; truncated=%v", captured.Len(), len(originalPatch), diff.Truncated)
					}
					if test.patchBytes > 0 && (len(originalPatch) <= test.patchBytes || !strings.Contains(captured.String(), "+late security change")) {
						t.Error("large audit lost the late-file change")
					}
					now := time.Now()
					run := securityaudit.Run{ID: 1, InvocationID: fmt.Sprintf("audit-%d", len(audits)), ProjectID: "project", Repository: options.Repository, BaseSHA: diff.BaseSHA, HeadSHA: diff.HeadSHA, ReviewerVersion: securityaudit.ReviewerVersion, ReviewerDigest: securityaudit.ReviewerDigest(), ExitStatus: securityaudit.ExitStatusSuccess, OutputDigest: securityaudit.OutputDigest("pass"), OutputBytes: 4, Verdict: "pass", Summary: "No findings", WorkerPID: 1, WorkerPGID: 1, WorkerStartedAt: now, StartedAt: now, CompletedAt: now}
					audits = append(audits, run)
					if test.audit == "stale" {
						run.BaseSHA = f.head
					}
					verdict := "pass"
					if test.audit == "rework" {
						run.Verdict = "fail"
						run.Findings = []securityaudit.Finding{{ID: "auth", Severity: "p1", Body: "Missing authorization"}}
						verdict = "rework"
					}
					return &tracker.SecurityAuditReview{Landing: true, Verdict: verdict, Run: run}, nil
				}
			}
			if test.alreadyContains != "" {
				integrated := options.HeadSHA
				if test.alreadyContains == "squash" || test.alreadyContains == "content" {
					message := fmt.Sprintf("Prior delivery\n\nChange Request %s, round 1, head %s.", options.ChangeID, options.HeadSHA)
					if test.alreadyContains == "content" {
						message = "Prior delivery"
					}
					integrated = strings.TrimSpace(gitfixture.Git(t, f.source, "commit-tree", options.HeadSHA+"^{tree}", "-p", fixtureBase, "-m", message))
				}
				gitfixture.Git(t, f.source, "push", "origin", integrated+":refs/heads/main")
			}
			if test.advanced {
				f.advanceMain(t, "advanced.txt", "advanced after source approval\n")
			}
			pushes := filepath.Join(t.TempDir(), "pushes")
			if err := os.WriteFile(filepath.Join(f.remote, "hooks", "pre-receive"), []byte("#!/bin/sh\necho push >> '"+pushes+"'\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			base := f.remoteMain(t)
			if test.moved {
				before := base
				f.advanceMain(t, "advanced.txt", "concurrent push\n")
				base = f.remoteMain(t)
				firstAdvance := base
				gitfixture.Git(t, f.remote, "update-ref", "refs/heads/main", before)
				if err := os.Remove(pushes); err != nil {
					t.Fatal(err)
				}
				marker := filepath.Join(t.TempDir(), "advanced")
				hook := "#!/bin/sh\nif [ ! -f '" + marker + "' ]; then\n git --git-dir='" + f.remote + "' update-ref refs/heads/main " + firstAdvance + " " + before + " || exit 1\n touch '" + marker + "'\nfi\n"
				if err := os.WriteFile(filepath.Join(f.source, ".git", "hooks", "pre-push"), []byte(hook), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			result, err := f.backend.LandChange(ctx, info, issue, options)
			if test.invalid == 0 || test.audit != "" && test.audit != "pass" {
				if err == nil || result.MergeSHA != "" || f.remoteMain(t) != base {
					t.Fatalf("refused work advanced the target: %+v, %v", result, err)
				}
				if _, err := os.Stat(pushes); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("refused work pushed: %v", err)
				}
				return
			}
			wantBase, wantPath := base, "clean_push"
			if test.alreadyContains != "" {
				wantPath = ""
				if result.MergeSHA != base {
					t.Fatalf("already delivered change did not reuse the base: %+v", result)
				}
				if test.audit != "" {
					wantBase = fixtureBase
				}
			}
			if err != nil || result.Gate.Command != "" || result.MergeSHA == "" || result.BaseBefore != wantBase || result.Path != wantPath {
				t.Fatalf("landing = %+v, base %s, path %s: %v", result, wantBase, wantPath, err)
			}
			if test.audit == "pass" {
				wantAudits, wantAuditHead := 1, result.MergeSHA
				if test.moved {
					wantAudits = 2
				}
				if test.alreadyContains == "content" {
					wantAuditHead = options.HeadSHA
				}
				if len(audits) != wantAudits || result.SecurityAudit == nil || result.SecurityAudit.Run.BaseSHA != wantBase || result.SecurityAudit.Run.HeadSHA != wantAuditHead {
					t.Fatalf("landing reused audit for another identity: audits=%+v result=%+v", audits, result)
				}
				if test.moved && audits[0].BaseSHA == audits[1].BaseSHA {
					t.Fatal("rejected push reused the previous audit base")
				}
			}
			if f.remoteMain(t) != result.MergeSHA {
				t.Fatal("remote did not advance to the landing head")
			}
			data, err := os.ReadFile(pushes)
			wantPushes := 1
			if test.moved {
				wantPushes = 2
			}
			if test.alreadyContains != "" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("already delivered change pushed again: %q, %v", data, err)
				}
			} else if err != nil || strings.Count(string(data), "push\n") != wantPushes {
				t.Fatalf("pushes = %q, %v", data, err)
			}
		})
	}
}

func TestNoChangeBaseVerification(t *testing.T) {
	t.Parallel()
	const repository = "https://github.com/example/no-change-base"
	for _, tc := range []struct {
		name        string
		mutate      func(t *testing.T, f landingFixture)
		wantRefusal string
	}{
		{
			name:   "unchanged base succeeds",
			mutate: func(*testing.T, landingFixture) {},
		},
		{
			name: "clean fast-forward advance succeeds",
			mutate: func(t *testing.T, f landingFixture) {
				t.Helper()
				f.advanceMain(t, "other1.txt", "advance 1\n")
				f.advanceMain(t, "other2.txt", "advance 2\n")
			},
		},
		{
			name: "rewritten non-ancestor base returns base_moved",
			mutate: func(t *testing.T, f landingFixture) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(f.source, "README.md"), []byte("rewritten history\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				gitfixture.Git(t, f.source, "add", "README.md")
				gitfixture.Git(t, f.source, "commit", "--amend", "-m", "rewrite main")
				gitfixture.Git(t, f.source, "push", "--force", "origin", "main")
			},
			wantRefusal: workspace.LandRefusalBaseMoved,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newLandingFixture(t)
			reviewedBase := f.remoteMain(t)
			gitfixture.Git(t, f.info.Path, "reset", "--hard", reviewedBase)
			testenv.UseGitHubFixtureRemote(t, f.source, f.remote, repository)
			tc.mutate(t, f)
			remoteHead := f.remoteMain(t)

			opts := workspace.LandOptions{
				NoChangeNeeded: true,
				HeadSHA:        reviewedBase,
				Repository:     repository,
				Method:         "squash",
				TargetBranch:   "main",
			}
			integrated, integratedErr := f.backend.VerifyIntegratedChange(t.Context(), f.info, f.issue, opts, reviewedBase, reviewedBase)
			remoteRes, remoteErr := workspace.VerifyNoChangeBase(t.Context(), f.remote, "main", reviewedBase)

			for _, check := range []struct {
				label string
				res   workspace.LandResult
				err   error
			}{
				{label: "VerifyIntegratedChange", res: integrated, err: integratedErr},
				{label: "VerifyNoChangeBase", res: remoteRes, err: remoteErr},
			} {
				if tc.wantRefusal != "" {
					var refusal *workspace.LandRefusal
					if !errors.As(check.err, &refusal) || refusal.Kind != tc.wantRefusal || refusal.BaseSHA != remoteHead || refusal.TargetBranch != "main" {
						t.Fatalf("%s() = (%+v, %v), want refusal kind=%s base=%s", check.label, check.res, check.err, tc.wantRefusal, remoteHead)
					}
					continue
				}
				if check.err != nil || check.res.BaseBefore != reviewedBase || check.res.BaseRef != "main" {
					t.Fatalf("%s() = (%+v, %v), want BaseBefore=%s BaseRef=main", check.label, check.res, check.err, reviewedBase)
				}
			}
		})
	}
}

func TestLocalGitNativeLandingUnreceiptedHeadValidatesOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		method      string
		advanceBase bool
		failGate    bool
	}{
		{name: "moved base with rebase validates once on rebased SHA", method: "rebase", advanceBase: true},
		{name: "moved base with squash validates once on integrated SHA", method: "squash", advanceBase: true},
		{name: "clean base with squash validates once", method: "squash"},
		{name: "failing gate on moved base refuses without pushing", method: "rebase", advanceBase: true, failGate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newLandingFixture(t)
			if tc.advanceBase {
				f.advanceMain(t, "moved.txt", "base moved\n")
			}
			before := f.remoteMain(t)
			trace := filepath.Join(t.TempDir(), "gate-runs.log")
			cmd := fmt.Sprintf("git rev-parse HEAD >> %q && test -f feature.txt", trace)
			if tc.advanceBase {
				cmd += " && test -f moved.txt"
			}
			if tc.failGate {
				cmd = fmt.Sprintf("git rev-parse HEAD >> %q && printf 'lint-error-sentinel\\n' && exit 1", trace)
			}
			result, err := f.backend.LandChange(t.Context(), f.info, f.issue, workspace.LandOptions{
				Native:            true,
				HeadSHA:           f.head,
				Method:            tc.method,
				TargetBranch:      "main",
				Message:           "Land unreceipted head",
				ValidationCommand: cmd,
			})
			data, readErr := os.ReadFile(trace)
			if readErr != nil {
				t.Fatalf("read gate trace: %v", readErr)
			}
			heads := strings.Fields(string(data))
			if tc.failGate {
				var valErr *workspace.ValidationError
				if !errors.As(err, &valErr) || !strings.Contains(valErr.Output, "lint-error-sentinel") || f.remoteMain(t) != before {
					t.Fatalf("failing unreceipted landing = (%+v, %v), want ValidationError without push", result, err)
				}
				if slices.Contains(heads, f.head) {
					t.Fatalf("gate command ran on stale un-rebased head %s: %v", f.head, heads)
				}
				return
			}
			if len(heads) != 1 {
				t.Fatalf("gate command ran %d times (%v), want 1", len(heads), heads)
			}
			if err != nil {
				t.Fatalf("LandChange() error = %v", err)
			}
			if result.MergeSHA == "" || f.remoteMain(t) != result.MergeSHA {
				t.Fatalf("remote main = %s, want %s", f.remoteMain(t), result.MergeSHA)
			}
			if heads[0] != result.MergeSHA || result.Gate.HeadSHA != result.MergeSHA || result.Gate.ExitCode != 0 {
				t.Fatalf("gate ran on %v, result.Gate = %+v, want MergeSHA=%s ExitCode=0", heads, result.Gate, result.MergeSHA)
			}
		})
	}
}
