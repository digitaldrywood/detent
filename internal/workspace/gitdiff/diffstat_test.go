package gitdiff_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace"
	"github.com/digitaldrywood/detent/internal/workspace/gitdiff"
	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
)

func TestLocalGitSeedReviewHead(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name           string
		advance        bool
		dirty          bool
		missingPullRef bool
		stalePullRef   bool
		missingBranch  bool
		movedBranch    bool
		wantErr        bool
	}{
		{name: "stable head"},
		{name: "matching head with dirty review workspace", dirty: true, wantErr: true},
		{name: "head changes before checkout", advance: true},
		{name: "dirty review workspace", advance: true, dirty: true, wantErr: true},
		{name: "missing pull ref uses published branch", advance: true, missingPullRef: true},
		{name: "missing pull ref and branch", missingPullRef: true, missingBranch: true, wantErr: true},
		{name: "missing pull ref with moved branch", advance: true, missingPullRef: true, movedBranch: true, wantErr: true},
		{name: "stale pull ref uses published branch", advance: true, stalePullRef: true},
		{name: "stale pull ref with dirty workspace", advance: true, stalePullRef: true, dirty: true, wantErr: true},
		{name: "stale pull ref with missing branch", advance: true, stalePullRef: true, missingBranch: true, wantErr: true},
		{name: "stale pull ref with wrong branch head", advance: true, stalePullRef: true, movedBranch: true, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			source := gitfixture.SourceRepo(t)
			remote := filepath.Join(t.TempDir(), "origin.git")
			gitfixture.Git(t, t.TempDir(), "clone", "--bare", source, remote)
			gitfixture.Git(t, source, "remote", "add", "origin", remote)
			backend, err := workspace.NewLocalGit(workspace.LocalGitOptions{Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: source, AutoBranch: true})
			if err != nil {
				t.Fatal(err)
			}
			issue := workspace.Issue{Identifier: "review-head"}
			info, err := backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			a := strings.TrimSpace(gitfixture.Git(t, info.Path, "rev-parse", "HEAD"))
			gitfixture.Git(t, info.Path, "push", "-u", "origin", info.Branch)
			wanted := a
			if tt.advance {
				writer := filepath.Join(t.TempDir(), "writer")
				gitfixture.Git(t, t.TempDir(), "clone", "--branch", info.Branch, remote, writer)
				if err := os.WriteFile(filepath.Join(writer, "review.txt"), []byte("B\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				gitfixture.Git(t, writer, "add", "review.txt")
				gitfixture.Git(t, writer, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "B")
				wanted = strings.TrimSpace(gitfixture.Git(t, writer, "rev-parse", "HEAD"))
				gitfixture.Git(t, writer, "push", "origin", info.Branch)
			}
			if tt.dirty {
				if err := os.WriteFile(filepath.Join(info.Path, "dirty.txt"), []byte("local"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			issue.PullRequestHeadSHA = wanted
			if tt.missingPullRef || tt.stalePullRef {
				issue.PullRequestNumber = 119
				issue.PullRequestBranch = info.Branch
			}
			if tt.stalePullRef {
				gitfixture.Git(t, remote, "update-ref", "refs/pull/119/head", a)
			}
			if tt.missingBranch {
				issue.PullRequestBranch = "missing-review-branch"
			}
			if tt.movedBranch {
				if tt.stalePullRef {
					gitfixture.Git(t, remote, "update-ref", "refs/heads/"+info.Branch, a)
				} else {
					issue.PullRequestHeadSHA = a
				}
			}
			err = backend.SeedReviewHead(t.Context(), info, issue)
			if (err != nil) != tt.wantErr {
				t.Fatalf("SeedReviewHead() error = %v, want error %t", err, tt.wantErr)
			}
			if tt.dirty {
				if !strings.Contains(err.Error(), "review workspace has local changes") {
					t.Fatalf("SeedReviewHead() error = %v, want dirty workspace refusal", err)
				}
				data, readErr := os.ReadFile(filepath.Join(info.Path, "dirty.txt"))
				if readErr != nil || string(data) != "local" {
					t.Fatalf("dirty file = %q, error = %v; want preserved local content", data, readErr)
				}
			}
			if tt.movedBranch || (tt.stalePullRef && tt.missingBranch) {
				var refusal *workspace.LandRefusal
				if !errors.As(err, &refusal) || refusal.Kind != workspace.LandRefusalHeadMoved {
					t.Fatalf("SeedReviewHead() error = %v, want head_moved refusal", err)
				}
			}
			if tt.missingPullRef && tt.missingBranch && (!strings.Contains(err.Error(), "refs/pull/119/head") || !strings.Contains(err.Error(), "refs/heads/missing-review-branch")) {
				t.Fatalf("SeedReviewHead() error = %v, want both missing remote refs", err)
			}
			t.Logf("expected source = %s; seeding error = %v", issue.PullRequestHeadSHA, err)
			head, err := backend.Head(t.Context(), info, issue)
			if err != nil {
				t.Fatal(err)
			}
			if tt.wantErr {
				wanted = a
			}
			if strings.TrimSpace(head) != wanted {
				t.Fatalf("HEAD = %s, want %s", head, wanted)
			}
			t.Logf("final HEAD = %s", strings.TrimSpace(head))
		})
	}
}

func TestLocalGitVerifyReviewTreeAfterSeeding(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-git review tree verification integration test in -short mode")
	}
	gitfixture.ClearManagedGoEnvironment(t)
	t.Setenv("CGO_ENABLED", "0")

	source := gitfixture.SourceRepo(t)
	if err := os.WriteFile(filepath.Join(source, ".gitignore"), []byte("package-data/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitfixture.Git(t, source, "add", ".gitignore")
	gitfixture.Git(t, source, "commit", "-m", "ignored package data fixture")
	backend, err := workspace.NewLocalGit(workspace.LocalGitOptions{Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: source, AutoBranch: true})
	if err != nil {
		t.Fatal(err)
	}
	issue := workspace.Issue{Identifier: "review-tree"}
	info, err := backend.Create(t.Context(), issue)
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.VerifyReviewTree(t.Context(), info, issue); err != nil {
		t.Fatalf("clean review tree: %v", err)
	}
	head, err := backend.Head(t.Context(), info, issue)
	if err != nil {
		t.Fatal(err)
	}
	issue.PullRequestHeadSHA = strings.TrimSpace(head)
	failedCommand := "echo failed; exit 7"
	if runtime.GOOS == "windows" {
		failedCommand = "echo failed & exit /b 7"
	}
	for _, test := range []struct {
		name, command, head string
		exit                int
		wantErr             bool
		toolchainKnown      bool
		probeOnly           bool
		cgo, ignored        bool
	}{
		{name: "direct Go toolchain", command: "go version", toolchainKnown: true},
		{name: "package runtime inputs are unbound with supported flags", command: "go test ./... -short -count=1", probeOnly: true},
		{name: "CGO package commands need independent execution", command: "go test ./...", probeOnly: true, cgo: true},
		{name: "ignored package inputs need independent execution", command: "go test ./...", probeOnly: true, ignored: true},
		{name: "Go binary version operands are unverified", command: "go version tmp/tool", probeOnly: true},
		{name: "version separated into shell commands is unverified", command: "go\nversion", probeOnly: true},
		{name: "external vet analyzer is unverified", command: "go vet -vettool=custom ./...", probeOnly: true},
		{name: "double dash vet analyzer is unverified", command: "go vet --vettool=custom ./...", probeOnly: true},
		{name: "shell escaped vet analyzer is unverified", command: `go vet -vet\tool=custom ./...`, probeOnly: true},
		{name: "separate vet analyzer operand is unverified", command: "go vet -vettool custom ./...", probeOnly: true},
		{name: "external compiler configuration is unverified", command: "go build -gcflags=-importcfg=custom ./...", probeOnly: true},
		{name: "external optimization profile is unverified", command: "go build -pgo=custom ./...", probeOnly: true},
		{name: "double dash optimization profile is unverified", command: "go build --pgo=custom ./...", probeOnly: true},
		{name: "forwarded test arguments are unverified", command: "go test ./... -args -config=custom", probeOnly: true},
		{name: "double dash forwarded test arguments are unverified", command: "go test ./... --args -config=custom", probeOnly: true},
		{name: "implicit custom test arguments are unverified", command: "go test ./... -config=custom", probeOnly: true},
		{name: "custom test flag alias is unverified", command: "go test ./pkg -test.tags=tmp/config.json", probeOnly: true},
		{name: "test flag alias syntax is unverified", command: "go test ./pkg -test.run=Test", probeOnly: true},
		{name: "forwarded positional test input is unverified", command: "go test ./pkg -v tmp/config.json", probeOnly: true},
		{name: "packages after flags are unverified", command: "go test -short ./pkg", probeOnly: true},
		{name: "shell expanded package operands are unverified", command: "go test ./internal/*", probeOnly: true},
		{name: "external Go source operands are unverified", command: "go test /outside/check_test.go", probeOnly: true},
		{name: "ignored Go source operands are unverified", command: "go build ./tmp/check.go", probeOnly: true},
		{name: "package manager toolchain is unverified", command: "pnpm test", probeOnly: true},
		{name: "make target toolchain is unverified", command: "make check-landing", probeOnly: true},
		{name: "external Go executor is unverified", command: "go test -exec=custom ./...", probeOnly: true},
		{name: "alternate Go module is unverified", command: "go test -modfile=other.mod ./...", probeOnly: true},
		{name: "compound command is unverified", command: "go version; pnpm test", probeOnly: true},
		{name: "passing observed output", command: "echo verified"},
		{name: "failed command", command: failedCommand, exit: 7},
		{name: "wrong immutable head", command: "echo must-not-run", head: strings.Repeat("f", 40), wantErr: true},
		{name: "missing command", wantErr: true},
		{name: "dirty result", command: "echo changed > untracked.txt", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.cgo {
				t.Setenv("CGO_ENABLED", "1")
			}
			if test.ignored {
				path := filepath.Join(info.Path, "package-data", "fixture.json")
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := os.Remove(path); err != nil {
						t.Error(err)
					}
				}()
			}
			if test.probeOnly {
				evidence := backend.ReviewCommandEvidence(t.Context(), info, issue, test.command)
				if evidence.Environment.Known() != test.toolchainKnown {
					t.Fatalf("command toolchain applicability: got %v, want %v", evidence.Environment.Known(), test.toolchainKnown)
				}
				if evidence.InputsSHA != "" {
					t.Fatal("unbound package inputs received a reusable identity")
				}
				return
			}
			request := issue
			if test.head != "" {
				request.PullRequestHeadSHA = test.head
			}
			receipt, err := backend.RunReviewCommand(t.Context(), info, request, test.command)
			if (err != nil) != test.wantErr {
				t.Fatalf("receipt=%+v error=%v", receipt, err)
			}
			if !test.wantErr && (receipt.Command != test.command || receipt.HeadSHA != issue.PullRequestHeadSHA || receipt.TreeSHA == "" || receipt.ExitCode != test.exit || receipt.Output == "") {
				t.Fatalf("missing command evidence: %+v", receipt)
			}
			if !test.wantErr && (receipt.Evidence == nil || !receipt.Evidence.Environment.Known()) {
				t.Fatalf("missing host command environment: %+v", receipt.Evidence)
			}
			if !test.wantErr {
				evidence := backend.ReviewCommandEvidence(t.Context(), info, request, test.command)
				environment := evidence.Environment
				if environment.Known() != test.toolchainKnown || (test.toolchainKnown && environment != receipt.Evidence.Environment) {
					t.Fatalf("command toolchain applicability differs: %+v", environment)
				}
				if evidence.InputsSHA != "" || receipt.Evidence.InputsSHA != "" {
					t.Fatal("observed local metadata authorized receipt reuse")
				}
			}
		})
	}
	if err := os.Remove(filepath.Join(info.Path, "untracked.txt")); err != nil {
		t.Fatal(err)
	}
	t.Run("isolated gate resolves the configured base", func(t *testing.T) {
		base := strings.TrimSpace(gitfixture.Git(t, info.Path, "rev-parse", "HEAD^"))
		gitfixture.Git(t, info.Path, "update-ref", "refs/remotes/origin/develop", base)
		request := issue
		request.IsolateReviewCommands = true
		receipt, err := backend.RunReviewCommand(t.Context(), info, request, "git merge-base origin/develop HEAD")
		if err != nil || receipt.ExitCode != 0 || strings.TrimSpace(receipt.Output) != base {
			t.Fatalf("isolated gate could not resolve origin/develop at %s: %+v %v", base, receipt, err)
		}
		receipt, err = backend.RunReviewCommand(t.Context(), info, request, "git remote")
		if err != nil || receipt.ExitCode != 0 || strings.TrimSpace(receipt.Output) != "" {
			t.Fatalf("scratch has a configured remote: %+v %v", receipt, err)
		}
		receipt, err = backend.RunReviewCommand(t.Context(), info, request, fmt.Sprintf("git push %q HEAD:refs/heads/isolated-validation-escape", info.Path))
		if err != nil || receipt.ExitCode == 0 || strings.TrimSpace(gitfixture.Git(t, info.Path, "for-each-ref", "refs/heads/isolated-validation-escape")) != "" {
			t.Fatalf("scratch was able to push to retained source: %+v %v", receipt, err)
		}
	})

	t.Run("isolated review command writes", func(t *testing.T) {
		request := issue
		request.IsolateReviewCommands = true
		if receipt, err := backend.RunReviewCommand(t.Context(), info, request, "echo generated > generated.txt"); err != nil || receipt.ExitCode != 0 {
			t.Fatalf("generated output should stay in scratch: %+v %v", receipt, err)
		}
		if receipt, err := backend.RunReviewCommand(t.Context(), info, request, "echo changed > .gitignore"); err != nil || receipt.ExitCode == 0 {
			t.Fatalf("tracked source mutation should fail the check: %+v %v", receipt, err)
		}
		if err := backend.VerifyReviewTree(t.Context(), info, request); err != nil {
			t.Fatalf("review command contaminated retained source: %v", err)
		}
	})
	for i, test := range []struct {
		name   string
		paths  []string
		change func(*testing.T, string)
	}{
		{name: "unstaged modification", paths: []string{"README.md"}, change: func(t *testing.T, path string) {
			if err := os.WriteFile(filepath.Join(path, "README.md"), []byte("private file content"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "staged modification", paths: []string{"README.md"}, change: func(t *testing.T, path string) {
			if err := os.WriteFile(filepath.Join(path, "README.md"), []byte("private file content"), 0o600); err != nil {
				t.Fatal(err)
			}
			gitfixture.Git(t, path, "add", "README.md")
		}},
		{name: "deleted file", paths: []string{"README.md"}, change: func(t *testing.T, path string) {
			if err := os.Remove(filepath.Join(path, "README.md")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "staged rename", paths: []string{"README.md", "renamed file.md"}, change: func(t *testing.T, path string) {
			gitfixture.Git(t, path, "mv", "README.md", "renamed file.md")
		}},
		{name: "untracked nested files", paths: []string{"output/first file.txt", "output/second.txt"}, change: func(t *testing.T, path string) {
			if err := os.Mkdir(filepath.Join(path, "output"), 0o700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"first file.txt", "second.txt"} {
				if err := os.WriteFile(filepath.Join(path, "output", name), []byte("private file content"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			mutationIssue := workspace.Issue{Identifier: fmt.Sprintf("review-mutation-%d", i)}
			mutationInfo, err := backend.Create(t.Context(), mutationIssue)
			if err != nil {
				t.Fatal(err)
			}
			if err := backend.VerifyReviewTree(t.Context(), mutationInfo, mutationIssue); err != nil {
				t.Fatalf("clean review tree: %v", err)
			}
			test.change(t, mutationInfo.Path)
			err = backend.VerifyReviewTree(t.Context(), mutationInfo, mutationIssue)
			want := fmt.Sprintf("review workspace has local changes: %q", test.paths)
			if err == nil || err.Error() != want {
				t.Fatalf("mutation refusal = %v, want %s", err, want)
			}
		})
	}
}

func TestLocalGitSeedReviewHeadUsesPullRequestRef(t *testing.T) {
	t.Parallel()
	source := gitfixture.SourceRepo(t)
	remote := filepath.Join(t.TempDir(), "origin.git")
	gitfixture.Git(t, t.TempDir(), "clone", "--bare", source, remote)
	gitfixture.Git(t, source, "remote", "add", "origin", remote)
	backend, err := workspace.NewLocalGit(workspace.LocalGitOptions{Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: source, AutoBranch: true})
	if err != nil {
		t.Fatal(err)
	}
	issue := workspace.Issue{Identifier: "review-pr-ref"}
	info, err := backend.Create(t.Context(), issue)
	if err != nil {
		t.Fatal(err)
	}
	writer := filepath.Join(t.TempDir(), "writer")
	gitfixture.Git(t, t.TempDir(), "clone", remote, writer)
	if err := os.WriteFile(filepath.Join(writer, "review.txt"), []byte("PR head\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitfixture.Git(t, writer, "add", "review.txt")
	gitfixture.Git(t, writer, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "PR head")
	wanted := strings.TrimSpace(gitfixture.Git(t, writer, "rev-parse", "HEAD"))
	gitfixture.Git(t, writer, "push", "origin", "HEAD:refs/pull/119/head")
	issue.PullRequestHeadSHA = wanted
	issue.PullRequestNumber = 119
	issue.PullRequestBranch = "human-authored-branch"
	if err := backend.SeedReviewHead(t.Context(), info, issue); err != nil {
		t.Fatal(err)
	}
	head, err := backend.Head(t.Context(), info, issue)
	if err != nil || head != wanted {
		t.Fatalf("HEAD = %q, error = %v; want %q", head, err, wanted)
	}
}

func TestLocalGitSeedReviewHeadUsesPullRequestRepository(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name            string
		stalePullRef    bool
		missingBranch   bool
		wrongBranchHead bool
		repositoryURL   bool
	}{
		{name: "pull ref in PR repository"},
		{name: "Hub repository URL", repositoryURL: true},
		{name: "stale pull ref uses PR repository branch", stalePullRef: true},
		{name: "missing PR repository branch cannot use fork branch", stalePullRef: true, missingBranch: true},
		{name: "wrong PR repository branch cannot use fork branch", stalePullRef: true, wrongBranchHead: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			source := gitfixture.SourceRepo(t)
			fork := filepath.Join(t.TempDir(), "fork.git")
			base := filepath.Join(t.TempDir(), "base.git")
			gitfixture.Git(t, t.TempDir(), "clone", "--bare", source, fork)
			gitfixture.Git(t, t.TempDir(), "clone", "--bare", source, base)
			gitfixture.Git(t, source, "remote", "add", "origin", fork)
			backend, err := workspace.NewLocalGit(workspace.LocalGitOptions{Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: source, AutoBranch: true})
			if err != nil {
				t.Fatal(err)
			}
			issue := workspace.Issue{Identifier: "review-base-ref"}
			info, err := backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			writer := filepath.Join(t.TempDir(), "writer")
			gitfixture.Git(t, t.TempDir(), "clone", base, writer)
			if err := os.WriteFile(filepath.Join(writer, "review.txt"), []byte("PR head\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			gitfixture.Git(t, writer, "add", "review.txt")
			gitfixture.Git(t, writer, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "PR head")
			wanted := strings.TrimSpace(gitfixture.Git(t, writer, "rev-parse", "HEAD"))
			initial := strings.TrimSpace(gitfixture.Git(t, info.Path, "rev-parse", "HEAD"))
			if tt.stalePullRef {
				gitfixture.Git(t, base, "update-ref", "refs/pull/119/head", initial)
				gitfixture.Git(t, writer, "push", fork, "HEAD:refs/heads/published-review")
				if !tt.missingBranch {
					head := "HEAD"
					if tt.wrongBranchHead {
						head = initial
					}
					gitfixture.Git(t, writer, "push", "origin", head+":refs/heads/published-review")
				}
			} else {
				gitfixture.Git(t, writer, "push", "origin", "HEAD:refs/pull/119/head")
			}
			gitfixture.Git(t, info.Path, "config", "url."+base+".insteadOf", "https://github.com/example-org/base.git")
			issue.PullRequestRepository = "example-org/base"
			if tt.repositoryURL {
				issue.PullRequestRepository = "https://github.com/example-org/base"
			}
			issue.PullRequestHeadSHA = wanted
			issue.PullRequestNumber = 119
			issue.PullRequestBranch = "published-review"
			err = backend.SeedReviewHead(t.Context(), info, issue)
			if tt.missingBranch || tt.wrongBranchHead {
				var refusal *workspace.LandRefusal
				if !errors.As(err, &refusal) || refusal.Kind != workspace.LandRefusalHeadMoved {
					t.Fatalf("SeedReviewHead() error = %v, want head_moved refusal", err)
				}
				wanted = initial
			} else if err != nil {
				t.Fatal(err)
			}
			head, err := backend.Head(t.Context(), info, issue)
			if err != nil || strings.TrimSpace(head) != wanted {
				t.Fatalf("HEAD = %q, error = %v; want %q", head, err, wanted)
			}
		})
	}
}

func TestLocalGitDiffStat(t *testing.T) {
	source := gitfixture.SourceRepo(t)
	root := filepath.Join(t.TempDir(), "workspaces")

	backend, err := workspace.NewBackend(workspace.KindLocalGit, workspace.LocalGitOptions{
		Root:       root,
		SourceRoot: source,
		AutoBranch: true,
	})
	if err != nil {
		t.Fatalf("workspace.NewBackend() error = %v", err)
	}

	info, err := backend.Create(context.Background(), workspace.Issue{Identifier: "DD-DIFF"})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	head := strings.TrimSpace(gitfixture.Git(t, info.Path, "rev-parse", "HEAD"))
	before := time.Now()
	clean, err := backend.DiffStat(context.Background(), info, workspace.Issue{Identifier: "DD-DIFF"})
	if err != nil {
		t.Fatalf("clean workspace.DiffStat() error = %v", err)
	}
	if !clean.IsEmpty() || clean.TreeSHA == "" || clean.HeadSHA != head || clean.HeadObservedAt.Before(before) || clean.HeadObservedAt.After(time.Now()) {
		t.Fatalf("clean workspace.DiffStat() = %+v, want clean observation of %s", clean, head)
	}
	before = time.Now()
	gitfixture.Git(t, info.Path, "commit", "--allow-empty", "-m", "change checked-out head")
	head = strings.TrimSpace(gitfixture.Git(t, info.Path, "rev-parse", "HEAD"))
	changedHead, err := backend.DiffStat(t.Context(), info, workspace.Issue{Identifier: "DD-DIFF"})
	if err != nil || !changedHead.IsEmpty() || changedHead.HeadSHA != head || changedHead.HeadSHA == clean.HeadSHA || changedHead.TreeSHA != clean.TreeSHA || !changedHead.HeadObservedAt.After(clean.HeadObservedAt) || changedHead.HeadObservedAt.Before(before) {
		t.Fatalf("changed head workspace.DiffStat() = %+v, %v", changedHead, err)
	}

	if err := os.WriteFile(filepath.Join(info.Path, "added.txt"), []byte("first\nsecond\n"), 0o600); err != nil {
		t.Fatalf("write added file: %v", err)
	}
	if err := os.Remove(filepath.Join(info.Path, "README.md")); err != nil {
		t.Fatalf("remove README.md: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(info.Path, ".detent"), 0o700); err != nil {
		t.Fatalf("mkdir .detent: %v", err)
	}
	for _, name := range []string{"notes.md", "lessons.md"} {
		if err := os.WriteFile(filepath.Join(info.Path, ".detent", name), []byte("handoff\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := os.MkdirAll(filepath.Join(info.Path, ".detent", "tmp"), 0o700); err != nil {
		t.Fatalf("mkdir worker scratch: %v", err)
	}
	if err := os.WriteFile(filepath.Join(info.Path, ".detent", "tmp", "scratch"), []byte("temporary\n"), 0o600); err != nil {
		t.Fatalf("write worker scratch: %v", err)
	}

	trace := filepath.Join(t.TempDir(), "git-events.json")
	t.Setenv("GIT_TRACE2_EVENT", trace)
	got, err := backend.DiffStat(context.Background(), info, workspace.Issue{Identifier: "DD-DIFF"})
	if err != nil {
		t.Fatalf("workspace.DiffStat() error = %v", err)
	}
	if got.Files != 4 || got.Added != 4 || got.Removed != 1 || got.Fingerprint == "" {
		t.Fatalf("workspace.DiffStat() = %+v, want 4 files, 4 added, 1 removed, and a fingerprint", got)
	}
	if got.TreeSHA != clean.TreeSHA || got.HeadSHA != head || !got.HeadObservedAt.After(changedHead.HeadObservedAt) {
		t.Fatalf("nonempty head observation = %+v", got)
	}
	data, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	commands := 0
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		var event struct {
			Event string   `json:"event"`
			Argv  []string `json:"argv"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		if event.Event != "start" {
			continue
		}
		commands++
		if slices.Contains(event.Argv, "diff") && !slices.Contains(event.Argv, head) {
			t.Fatalf("diff is not pinned to captured head: %v", event.Argv)
		}
	}
	if commands != 5 {
		t.Fatalf("Git processes per nonempty refresh = %d, want 5", commands)
	}
	originalFingerprint := got.Fingerprint

	if err := os.WriteFile(filepath.Join(info.Path, "added.txt"), []byte("third\nfourth\n"), 0o600); err != nil {
		t.Fatalf("rewrite added file: %v", err)
	}
	contentChanged, err := backend.DiffStat(context.Background(), info, workspace.Issue{Identifier: "DD-DIFF"})
	if err != nil {
		t.Fatalf("content-changed workspace.DiffStat() error = %v", err)
	}
	if contentChanged.Files != got.Files || contentChanged.Added != got.Added || contentChanged.Removed != got.Removed {
		t.Fatalf("content-changed workspace.DiffStat() = %+v, want unchanged counts from %+v", contentChanged, got)
	}
	if contentChanged.Fingerprint == originalFingerprint {
		t.Fatalf("content-changed fingerprint = %q, want different from original", contentChanged.Fingerprint)
	}

	if err := os.Remove(filepath.Join(info.Path, "added.txt")); err != nil {
		t.Fatalf("remove added file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(info.Path, "other.txt"), []byte("third\nfourth\n"), 0o600); err != nil {
		t.Fatalf("write other file: %v", err)
	}
	fileSetChanged, err := backend.DiffStat(context.Background(), info, workspace.Issue{Identifier: "DD-DIFF"})
	if err != nil {
		t.Fatalf("file-set-changed workspace.DiffStat() error = %v", err)
	}
	if fileSetChanged.Files != contentChanged.Files || fileSetChanged.Added != contentChanged.Added || fileSetChanged.Removed != contentChanged.Removed {
		t.Fatalf("file-set-changed workspace.DiffStat() = %+v, want unchanged counts from %+v", fileSetChanged, contentChanged)
	}
	if fileSetChanged.Fingerprint == contentChanged.Fingerprint {
		t.Fatalf("file-set-changed fingerprint = %q, want different from content-changed fingerprint", fileSetChanged.Fingerprint)
	}

	status := gitfixture.Git(t, info.Path, "status", "--short")
	if !strings.Contains(status, "?? other.txt") {
		t.Fatalf("git status = %q, want other.txt to remain untracked", status)
	}
	if !strings.Contains(gitfixture.Git(t, info.Path, "status", "--short", "--untracked-files=all"), ".detent/notes.md") {
		t.Fatal("diagnostics changed repository ignore rules for runtime files")
	}
	gitfixture.Git(t, info.Path, "add", "--", "other.txt")
	gitfixture.Git(t, info.Path, "commit", "-m", "add committed work")
	committed, err := backend.DiffStat(t.Context(), info, workspace.Issue{Identifier: "DD-DIFF"})
	if err != nil || committed.TreeSHA == "" || committed.TreeSHA == clean.TreeSHA {
		t.Fatalf("committed tree = %q, error = %v", committed.TreeSHA, err)
	}
	t.Run("live diff ignores the configured clean filter", func(t *testing.T) {
		issue := workspace.Issue{Identifier: "DD-LIVE-DIFF"}
		info, err := backend.Create(t.Context(), issue)
		if err != nil {
			t.Fatal(err)
		}
		dir := info.Path
		gitfixture.WriteFile(t, dir, ".gitattributes", "README.md filter=fixture\n")
		gitfixture.Git(t, dir, "add", ".gitattributes")
		gitfixture.Git(t, dir, "commit", "-m", "record attributes")
		gitfixture.Git(t, dir, "update-index", "--split-index")
		gitfixture.Git(t, dir, "config", "filter.fixture.clean", "cat; printf x >> filter.log")
		gitfixture.WriteFile(t, dir, "README.md", "updated\n")
		if stat, err := backend.(workspace.LiveDiffStatProvider).LiveDiffStat(t.Context(), info, issue); err != nil || stat.Files != 1 || stat.Fingerprint == "" {
			t.Fatalf("live diff = %+v, %v", stat, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "filter.log")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("clean filter marker stat = %v, want file absent", err)
		}
	})
	for _, format := range []string{"sha1", "sha256"} {
		t.Run("object format/"+format, func(t *testing.T) {
			path := t.TempDir()
			gitfixture.Git(t, path, "init", "--object-format="+format)
			gitfixture.Git(t, path, "config", "user.name", "Test User")
			gitfixture.Git(t, path, "config", "user.email", "test@example.com")
			gitfixture.WriteFile(t, path, "file.txt", "base\n")
			gitfixture.Git(t, path, "add", "file.txt")
			gitfixture.Git(t, path, "commit", "-m", "base")
			want := strings.TrimSpace(gitfixture.Git(t, path, "rev-parse", "HEAD"))
			stat, err := workspace.GitDiffStat(t.Context(), path)
			if err != nil || !stat.IsEmpty() || stat.HeadSHA != want || stat.HeadObservedAt.IsZero() {
				t.Fatalf("%s observation=%+v, %v", format, stat, err)
			}
		})
	}
}

// Diagnostics in linked worktrees must not rewrite their shared exclusions or
// the worker's real index, and must filter runtime paths even when tracked.
func TestWorkspaceDiagnosticsPreserveSharedGitMetadata(t *testing.T) {
	t.Parallel()
	source := gitfixture.SourceRepo(t)
	name := " source whitespace"
	if runtime.GOOS != "windows" {
		name += " \npath\n "
	}
	moved := filepath.Join(t.TempDir(), name)
	if err := os.Rename(source, moved); err != nil {
		t.Fatal(err)
	}
	source = moved
	gitfixture.WriteFile(t, source, ".detent/notes.md", "old human knowledge\n")
	gitfixture.WriteFile(t, source, ".detent/tmp/tracked", "old scratch\n")
	gitfixture.Git(t, source, "add", ".detent/notes.md", ".detent/tmp/tracked")
	gitfixture.Git(t, source, "commit", "-m", "tracked documentation and scratch fixture")
	excludePath := filepath.Join(source, ".git", "info", "exclude")
	exclude := "# operator exclusions without a final newline\n*.operator-local\n.detent/worker-tmp"
	gitfixture.WriteFile(t, source, ".git/info/exclude", exclude)
	before, err := os.Stat(excludePath)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	worktrees := []string{filepath.Join(root, "first"), filepath.Join(root, "second")}
	indexes := make([][]byte, len(worktrees))
	indexPaths := make([]string, len(worktrees))
	for i, path := range worktrees {
		gitfixture.Git(t, source, "worktree", "add", "--detach", path, "HEAD")
		resolved := strings.TrimSpace(gitfixture.Git(t, path, "rev-parse", "--git-path", "info/exclude"))
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(path, resolved)
		}
		shared, err := os.Stat(resolved)
		if err != nil || !os.SameFile(before, shared) {
			t.Fatalf("linked worktree does not share info/exclude: %v", err)
		}
		gitfixture.WriteFile(t, path, "README.md", "source repo\nchanged\n")
		gitfixture.WriteFile(t, path, "new file.txt", "worktree "+filepath.Base(path)+"\n")
		gitfixture.WriteFile(t, path, "secret.operator-local", "ignored\n")
		for _, document := range []string{".detent/notes.md", ".detent/lessons.md"} {
			gitfixture.WriteFile(t, path, document, "human knowledge\n")
		}
		if i == 1 && runtime.GOOS != "windows" {
			if err := os.Symlink(t.TempDir(), filepath.Join(path, ".detent", "worker-tmp")); err != nil {
				t.Fatal(err)
			}
		}
		for _, runtime := range []string{".detent/tmp/tracked", ".detent/tmp/nested/scratch", ".detent/worker-tmp/attempt/scratch"} {
			gitfixture.WriteFile(t, path, runtime, "runtime\n")
		}
		indexPath := strings.TrimSpace(gitfixture.Git(t, path, "rev-parse", "--git-path", "index"))
		if !filepath.IsAbs(indexPath) {
			indexPath = filepath.Join(path, indexPath)
		}
		indexPaths[i] = filepath.Clean(indexPath)
		indexes[i], err = os.ReadFile(indexPaths[i])
		if err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name string
		run  func(*testing.T, string)
	}{
		{"diffstat", func(t *testing.T, path string) {
			stat, err := workspace.GitDiffStat(t.Context(), path)
			if err != nil || stat.Files != 4 || stat.Added != 4 || stat.Removed != 1 || stat.Fingerprint == "" || stat.HeadSHA == "" || stat.HeadObservedAt.IsZero() {
				t.Errorf("workspace.GitDiffStat = %+v, %v; want source and documentation changes with fingerprint", stat, err)
			}
		}},
		{"diff", func(t *testing.T, path string) {
			diff, err := workspace.GitDiff(t.Context(), path, 1<<20)
			if err != nil || diff.Stat.Files != 4 || diff.Truncated || strings.Contains(diff.Patch, ".detent/tmp/") || strings.Contains(diff.Patch, ".detent/worker-tmp/") ||
				!strings.Contains(diff.Patch, "a/.detent/notes.md") || !strings.Contains(diff.Patch, "b/.detent/lessons.md") ||
				!strings.Contains(diff.Patch, "+worktree "+filepath.Base(path)) || !strings.Contains(diff.Patch, "+changed") {
				t.Errorf("workspace.GitDiff = %+v, %v; want this worktree's source and documentation patches", diff, err)
			}
		}},
		{"filediff", func(t *testing.T, path string) {
			diff, err := workspace.GitFileDiffs(t.Context(), path, "", 1<<20)
			if err != nil || len(diff.Files) != 4 {
				t.Errorf("GitFileDiffs = %+v, %v; want source files and human documentation", diff, err)
			}
			var file workspace.FileDiff
			ok := false
			for _, candidate := range diff.Files {
				if candidate.Path == "new file.txt" {
					file, ok = candidate, true
					break
				}
			}
			if !ok || !strings.Contains(file.Patch, "+worktree "+filepath.Base(path)) {
				t.Errorf("missing worktree-specific file patch: %+v", file)
			}
		}},
		{"recovery paths", func(t *testing.T, path string) {
			observation, err := gitdiff.Observe(t.Context(), path, true, nil)
			if err != nil || !slices.Equal(observation.TrackedPaths, []string{".detent/notes.md", "README.md"}) {
				t.Errorf("tracked paths = %v, %v", observation.TrackedPaths, err)
			}
			if err != nil || !slices.Equal(observation.UntrackedPaths, []string{".detent/lessons.md", "new file.txt"}) {
				t.Errorf("untracked paths = %v, %v", observation.UntrackedPaths, err)
			}
		}},
	}
	for _, test := range tests {
		for i, path := range worktrees {
			t.Run(test.name+"/"+filepath.Base(path), func(t *testing.T) {
				t.Parallel()
				test.run(t, path)
				got, err := os.ReadFile(excludePath)
				if err != nil || string(got) != exclude {
					t.Errorf("shared info/exclude changed: %q, %v", got, err)
				}
				after, err := os.Stat(excludePath)
				if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
					t.Errorf("shared info/exclude metadata changed: %v", err)
				}
				index, err := os.ReadFile(indexPaths[i])
				if err != nil || !slices.Equal(index, indexes[i]) {
					t.Errorf("worker index changed: %v", err)
				}
			})
		}
	}
}

func TestLocalGitRecoveryStateDetectsStrandedWork(t *testing.T) {
	t.Parallel()

	source := gitfixture.SourceRepo(t)
	remote := gitfixture.BareRemote(t)
	gitfixture.Git(t, source, "remote", "add", "origin", remote)
	gitfixture.Git(t, source, "push", "-u", "origin", "main")
	root := filepath.Join(t.TempDir(), "workspaces")

	backend, err := workspace.NewBackend(workspace.KindLocalGit, workspace.LocalGitOptions{
		Root:       root,
		SourceRoot: source,
		AutoBranch: true,
	})
	if err != nil {
		t.Fatalf("workspace.NewBackend() error = %v", err)
	}
	provider, ok := backend.(workspace.RecoveryStateProvider)
	if !ok {
		t.Fatal("workspace.NewBackend() did not return a workspace.RecoveryStateProvider")
	}
	issue := workspace.Issue{Identifier: "DD-RECOVERY"}
	info, err := backend.Create(context.Background(), issue)
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	issue.PullRequestHeadSHA = strings.TrimSpace(gitfixture.Git(t, info.Path, "rev-parse", "HEAD"))

	if err := os.WriteFile(filepath.Join(info.Path, "committed.txt"), []byte("committed\n"), 0o600); err != nil {
		t.Fatalf("write committed file: %v", err)
	}
	gitfixture.Git(t, info.Path, "add", "committed.txt")
	gitfixture.Git(t, info.Path, "commit", "-m", "test: add committed work")
	commitSHA := strings.TrimSpace(gitfixture.Git(t, info.Path, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(info.Path, "dirty.txt"), []byte("dirty\n"), 0o600); err != nil {
		t.Fatalf("write dirty file: %v", err)
	}
	gitfixture.Git(t, info.Path, "add", "dirty.txt")

	got, err := provider.RecoveryState(context.Background(), info, issue)
	if err != nil {
		t.Fatalf("workspace.RecoveryState() error = %v", err)
	}
	if got.UnpushedCommits != 1 || got.DiffStat.Files != 1 || got.DiffStat.Added != 1 {
		t.Fatalf("workspace.RecoveryState() = %+v, want one unpushed commit and one dirty file", got)
	}
	if len(got.TrackedPaths) != 1 || got.TrackedPaths[0] != "dirty.txt" {
		t.Fatalf("workspace.RecoveryState().TrackedPaths = %v, want [dirty.txt]", got.TrackedPaths)
	}
	if !got.PullRequestComparisonAvailable || len(got.CommitsNotInPullRequest) != 1 ||
		!strings.Contains(got.CommitsNotInPullRequest[0], commitSHA) ||
		!strings.Contains(got.CommitsNotInPullRequest[0], "test: add committed work") {
		t.Fatalf("workspace.RecoveryState() pull request commit evidence = %v, available=%t, want %s and subject", got.CommitsNotInPullRequest, got.PullRequestComparisonAvailable, commitSHA)
	}
	if len(got.UnpushedCommitRefs) != 1 || !strings.Contains(got.UnpushedCommitRefs[0], commitSHA) {
		t.Fatalf("workspace.RecoveryState().UnpushedCommitRefs = %v, want %s", got.UnpushedCommitRefs, commitSHA)
	}
	if want := strings.TrimSpace(gitfixture.Git(t, info.Path, "rev-parse", "HEAD")); got.HeadSHA != want {
		t.Fatalf("workspace.RecoveryState().HeadSHA = %q, want %q", got.HeadSHA, want)
	}
	gitfixture.Git(t, info.Path, "push", "-u", "origin", "HEAD:"+info.Branch)
	pushed, err := provider.RecoveryState(context.Background(), info, issue)
	if err != nil {
		t.Fatalf("workspace.RecoveryState() after push error = %v", err)
	}
	if pushed.UnpushedCommits != 0 || pushed.DiffStat.Files != got.DiffStat.Files || pushed.DiffStat.Added != got.DiffStat.Added || pushed.DiffStat.Removed != got.DiffStat.Removed || pushed.DiffStat.Fingerprint != got.DiffStat.Fingerprint {
		t.Fatalf("workspace.RecoveryState() after push = %+v, want no unpushed commits and unchanged dirty diff %+v", pushed, got.DiffStat)
	}
}

func TestLocalGitRecoveryStateReportsUntrackedPaths(t *testing.T) {
	t.Parallel()

	source := gitfixture.SourceRepo(t)
	remote := gitfixture.BareRemote(t)
	gitfixture.Git(t, source, "remote", "add", "origin", remote)
	gitfixture.Git(t, source, "push", "-u", "origin", "main")
	backend, err := workspace.NewBackend(workspace.KindLocalGit, workspace.LocalGitOptions{
		Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: source, AutoBranch: true,
	})
	if err != nil {
		t.Fatalf("workspace.NewBackend() error = %v", err)
	}
	provider := backend.(workspace.RecoveryStateProvider)
	issue := workspace.Issue{Identifier: "DD-UNTRACKED"}
	info, err := backend.Create(t.Context(), issue)
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	issue.PullRequestHeadSHA = strings.TrimSpace(gitfixture.Git(t, info.Path, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(info.Path, "session-marker.ses"), []byte("1722600000000 01234567-89ab-cdef-0123-456789abcdef\n"), 0o600); err != nil {
		t.Fatalf("write untracked session marker: %v", err)
	}

	got, err := provider.RecoveryState(t.Context(), info, issue)
	if err != nil {
		t.Fatalf("workspace.RecoveryState() error = %v", err)
	}
	if got.DiffStat.Files != 1 || got.UnpushedCommits != 0 {
		t.Fatalf("workspace.RecoveryState() = %+v, want one aggregate diff file and no unpushed commits", got)
	}
	if len(got.TrackedPaths) != 0 || !slices.Equal(got.UntrackedPaths, []string{"session-marker.ses"}) || len(got.CommitsNotInPullRequest) != 0 || !got.PullRequestComparisonAvailable {
		t.Fatalf("workspace.RecoveryState() evidence = tracked %v untracked %v commits %v available=%t", got.TrackedPaths, got.UntrackedPaths, got.CommitsNotInPullRequest, got.PullRequestComparisonAvailable)
	}
	gitfixture.Git(t, info.Path, "rm", "--cached", "README.md")
	for _, intentToAdd := range []bool{false, true} {
		t.Run(fmt.Sprintf("staged deletion with untracked replacement/intent=%t", intentToAdd), func(t *testing.T) {
			tracked := []string{"README.md"}
			untracked := []string{"README.md", "session-marker.ses"}
			if intentToAdd {
				gitfixture.Git(t, info.Path, "add", "--intent-to-add", "session-marker.ses")
				defer gitfixture.Git(t, info.Path, "reset", "--quiet", "--", "session-marker.ses")
				tracked = append(tracked, "session-marker.ses")
				untracked = []string{"README.md"}
			}
			state, err := provider.RecoveryState(t.Context(), info, issue)
			if err != nil || state.DiffStat.Files != 2 || state.HeadSHA != got.HeadSHA || !slices.Equal(state.TrackedPaths, tracked) || !slices.Equal(state.UntrackedPaths, untracked) {
				t.Fatalf("replacement recovery state = %+v, %v; want tracked=%v untracked=%v", state, err, tracked, untracked)
			}
		})
	}
	if err := os.CopyFS(filepath.Join(info.Path, "nested"), os.DirFS(source)); err != nil {
		t.Fatal(err)
	}
	gitfixture.Git(t, info.Path, "add", "nested")
	gitfixture.Git(t, info.Path, "commit", "-m", "track nested repository")
	gitfixture.Git(t, info.Path, "rm", "--cached", "nested")
	replacement, err := provider.RecoveryState(t.Context(), info, issue)
	if err != nil || replacement.DiffStat.Files != 3 || !slices.Equal(replacement.TrackedPaths, []string{"nested"}) || !slices.Equal(replacement.UntrackedPaths, []string{"README.md", "nested/", "session-marker.ses"}) {
		t.Fatalf("nested repository replacement = %+v, %v", replacement, err)
	}
}

func TestLocalGitDeliverableState(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		push               bool
		advanceRemoteBase  bool
		deleteRemoteBranch bool
		wantCommitsAhead   int
		wantRemoteBranch   bool
	}{
		{name: "zero ahead without remote branch"},
		{name: "pushed commit", push: true, wantCommitsAhead: 1, wantRemoteBranch: true},
		{name: "pushed commit after remote base advances", push: true, advanceRemoteBase: true, wantCommitsAhead: 1, wantRemoteBranch: true},
		{name: "pushed then deleted remote branch", push: true, deleteRemoteBranch: true, wantCommitsAhead: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			source := gitfixture.SourceRepo(t)
			remote := gitfixture.BareRemote(t)
			gitfixture.Git(t, source, "remote", "add", "origin", remote)
			gitfixture.Git(t, source, "push", "-u", "origin", "main")
			backend, err := workspace.NewBackend(workspace.KindLocalGit, workspace.LocalGitOptions{
				Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: source, AutoBranch: true,
			})
			if err != nil {
				t.Fatalf("workspace.NewBackend() error = %v", err)
			}
			provider := backend.(workspace.DeliverableStateProvider)
			issue := workspace.Issue{Identifier: "DD-DELIVERABLE-" + tt.name}
			info, err := backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatalf("Create() error = %v", err)
			}
			if tt.push {
				path := filepath.Join(info.Path, "delivered.txt")
				if err := os.WriteFile(path, []byte("delivered\n"), 0o600); err != nil {
					t.Fatalf("write delivered file: %v", err)
				}
				gitfixture.Git(t, info.Path, "add", "delivered.txt")
				gitfixture.Git(t, info.Path, "commit", "-m", "test: add delivered work")
				gitfixture.Git(t, info.Path, "push", "-u", "origin", "HEAD:"+info.Branch)
			}
			if tt.advanceRemoteBase {
				path := filepath.Join(source, "remote-base.txt")
				if err := os.WriteFile(path, []byte("remote base\n"), 0o600); err != nil {
					t.Fatalf("write remote base file: %v", err)
				}
				gitfixture.Git(t, source, "add", "remote-base.txt")
				gitfixture.Git(t, source, "commit", "-m", "test: advance remote base")
				gitfixture.Git(t, source, "push", "origin", "main")
			}
			if tt.deleteRemoteBranch {
				gitfixture.Git(t, info.Path, "push", "origin", "--delete", info.Branch)
			}

			got, err := provider.DeliverableState(t.Context(), info, issue)
			if err != nil {
				t.Fatalf("workspace.DeliverableState() error = %v", err)
			}
			if got.CommitsAhead != tt.wantCommitsAhead || got.RemoteBranchExists != tt.wantRemoteBranch {
				t.Fatalf("workspace.DeliverableState() = %+v, want commits ahead=%d remote branch=%t", got, tt.wantCommitsAhead, tt.wantRemoteBranch)
			}
			localHead := strings.TrimSpace(gitfixture.Git(t, info.Path, "rev-parse", "HEAD"))
			if got.Remote != "origin" || got.RemoteRef != "refs/heads/"+info.Branch || got.LocalHeadSHA != localHead {
				t.Fatalf("workspace.DeliverableState() ref evidence = %+v, want origin refs/heads/%s local %s", got, info.Branch, localHead)
			}
			if tt.wantRemoteBranch {
				remoteFields := strings.Fields(gitfixture.Git(t, info.Path, "ls-remote", "origin", "refs/heads/"+info.Branch))
				if len(remoteFields) < 1 || got.RemoteHeadSHA != remoteFields[0] {
					t.Fatalf("workspace.DeliverableState().RemoteHeadSHA = %q, want ls-remote fields %v", got.RemoteHeadSHA, remoteFields)
				}
			} else if got.RemoteHeadSHA != "" {
				t.Fatalf("workspace.DeliverableState().RemoteHeadSHA = %q, want empty", got.RemoteHeadSHA)
			}
		})
	}
}

func TestLocalGitRecoveryStateDetectsAmendedCommit(t *testing.T) {
	t.Parallel()

	source := gitfixture.SourceRepo(t)
	remote := gitfixture.BareRemote(t)
	gitfixture.Git(t, source, "remote", "add", "origin", remote)
	gitfixture.Git(t, source, "push", "-u", "origin", "main")
	backend, err := workspace.NewBackend(workspace.KindLocalGit, workspace.LocalGitOptions{
		Root:       filepath.Join(t.TempDir(), "workspaces"),
		SourceRoot: source,
		AutoBranch: true,
	})
	if err != nil {
		t.Fatalf("workspace.NewBackend() error = %v", err)
	}
	provider := backend.(workspace.RecoveryStateProvider)
	issue := workspace.Issue{Identifier: "DD-RECOVERY-AMEND"}
	info, err := backend.Create(context.Background(), issue)
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	path := filepath.Join(info.Path, "work.txt")
	if err := os.WriteFile(path, []byte("first\n"), 0o600); err != nil {
		t.Fatalf("write work file: %v", err)
	}
	gitfixture.Git(t, info.Path, "add", "work.txt")
	gitfixture.Git(t, info.Path, "commit", "-m", "test: add work")
	first, err := provider.RecoveryState(context.Background(), info, issue)
	if err != nil {
		t.Fatalf("workspace.RecoveryState() error = %v", err)
	}

	if err := os.WriteFile(path, []byte("other\n"), 0o600); err != nil {
		t.Fatalf("update work file: %v", err)
	}
	gitfixture.Git(t, info.Path, "add", "work.txt")
	gitfixture.Git(t, info.Path, "commit", "--amend", "--no-edit")
	amended, err := provider.RecoveryState(context.Background(), info, issue)
	if err != nil {
		t.Fatalf("workspace.RecoveryState() after amend error = %v", err)
	}
	if first.UnpushedCommits != amended.UnpushedCommits || !first.DiffStat.IsEmpty() || !amended.DiffStat.IsEmpty() {
		t.Fatalf("amended recovery counts = %+v, want unchanged from %+v", amended, first)
	}
	if first.WorkspaceFingerprint == "" || first.WorkspaceFingerprint == amended.WorkspaceFingerprint {
		t.Fatalf("amended workspace fingerprint = %q, want change from %q", amended.WorkspaceFingerprint, first.WorkspaceFingerprint)
	}
}

func TestLocalGitDiffIsBounded(t *testing.T) {
	t.Parallel()

	source := gitfixture.SourceRepo(t)
	root := filepath.Join(t.TempDir(), "workspaces")

	backend, err := workspace.NewBackend(workspace.KindLocalGit, workspace.LocalGitOptions{
		Root:       root,
		SourceRoot: source,
		AutoBranch: true,
	})
	if err != nil {
		t.Fatalf("workspace.NewBackend() error = %v", err)
	}
	provider, ok := backend.(workspace.DiffProvider)
	if !ok {
		t.Fatal("workspace.NewBackend() did not return a workspace.DiffProvider")
	}

	info, err := backend.Create(context.Background(), workspace.Issue{Identifier: "DD-FULL-DIFF"})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(info.Path, "added.txt"), []byte("first\nsecond\n"), 0o600); err != nil {
		t.Fatalf("write added file: %v", err)
	}
	if err := os.Remove(filepath.Join(info.Path, "README.md")); err != nil {
		t.Fatalf("remove README.md: %v", err)
	}

	tests := []struct {
		name          string
		maxBytes      int
		wantTruncated bool
		wantPatch     []string
		forbidden     []string
	}{
		{
			name:          "inline under limit",
			maxBytes:      4096,
			wantTruncated: false,
			wantPatch: []string{
				"diff --git a/README.md b/README.md",
				"diff --git a/added.txt b/added.txt",
				"+first",
				"+second",
			},
		},
		{name: "zero bytes", maxBytes: 0, wantTruncated: true},
		{
			name:          "stat only over limit",
			maxBytes:      1,
			wantTruncated: true,
			forbidden:     []string{"diff --git", "+first"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			diff, err := provider.Diff(context.Background(), info, workspace.Issue{Identifier: "DD-FULL-DIFF"}, tt.maxBytes)
			if err != nil {
				t.Fatalf("workspace.Diff() error = %v", err)
			}
			if diff.Stat != (workspace.DiffStat{Files: 2, Added: 2, Removed: 1}) {
				t.Fatalf("workspace.Diff().Stat = %+v, want 2 files, 2 added, 1 removed", diff.Stat)
			}
			if diff.Truncated != tt.wantTruncated {
				t.Fatalf("workspace.Diff().Truncated = %v, want %v", diff.Truncated, tt.wantTruncated)
			}
			for _, want := range tt.wantPatch {
				if !strings.Contains(diff.Patch, want) {
					t.Fatalf("workspace.Diff().Patch missing %q:\n%s", want, diff.Patch)
				}
			}
			for _, forbidden := range tt.forbidden {
				if strings.Contains(diff.Patch, forbidden) {
					t.Fatalf("workspace.Diff().Patch contains %q:\n%s", forbidden, diff.Patch)
				}
			}
		})
	}

	status := gitfixture.Git(t, info.Path, "status", "--short")
	if !strings.Contains(status, "?? added.txt") {
		t.Fatalf("git status = %q, want added.txt to remain untracked", status)
	}
}

func TestLocalGitDiffUsesBaseRefForCleanBranch(t *testing.T) {
	t.Parallel()

	source := gitfixture.SourceRepo(t)
	root := filepath.Join(t.TempDir(), "workspaces")

	backend, err := workspace.NewBackend(workspace.KindLocalGit, workspace.LocalGitOptions{
		Root:       root,
		SourceRoot: source,
		AutoBranch: true,
	})
	if err != nil {
		t.Fatalf("workspace.NewBackend() error = %v", err)
	}
	provider, ok := backend.(workspace.DiffProvider)
	if !ok {
		t.Fatal("workspace.NewBackend() did not return a workspace.DiffProvider")
	}

	info, err := backend.Create(context.Background(), workspace.Issue{Identifier: "DD-PR-DIFF"})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	baseRef := strings.TrimSpace(gitfixture.Git(t, info.Path, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(info.Path, "README.md"), []byte("source repo\nvalidator diff\n"), 0o600); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	gitfixture.Git(t, info.Path, "add", "README.md")
	gitfixture.Git(t, info.Path, "commit", "-m", "change readme")

	cleanStatus := gitfixture.Git(t, info.Path, "status", "--short")
	if cleanStatus != "" {
		t.Fatalf("git status = %q, want clean branch", cleanStatus)
	}

	withoutBase, err := provider.Diff(context.Background(), info, workspace.Issue{Identifier: "DD-PR-DIFF"}, 4096)
	if err != nil {
		t.Fatalf("workspace.Diff() without base error = %v", err)
	}
	if withoutBase.Stat != (workspace.DiffStat{}) || withoutBase.Patch != "" {
		t.Fatalf("workspace.Diff() without base = %+v, want clean HEAD diff", withoutBase)
	}

	zero, err := provider.Diff(t.Context(), info, workspace.Issue{Identifier: "DD-PR-DIFF"}, 0)
	if err != nil || zero.Truncated || !zero.Stat.IsEmpty() {
		t.Fatalf("zero-length clean diff = %+v, %v", zero, err)
	}
	withBase, err := provider.Diff(context.Background(), info, workspace.Issue{Identifier: "DD-PR-DIFF", BaseRef: baseRef}, 4096)
	if err != nil {
		t.Fatalf("workspace.Diff() with base error = %v", err)
	}
	if withBase.Stat != (workspace.DiffStat{Files: 1, Added: 1}) {
		t.Fatalf("workspace.Diff().Stat = %+v, want 1 file, 1 added", withBase.Stat)
	}
	if withBase.Truncated {
		t.Fatal("workspace.Diff().Truncated = true, want false")
	}
	if !strings.Contains(withBase.Patch, "+validator diff") {
		t.Fatalf("workspace.Diff().Patch missing committed branch change:\n%s", withBase.Patch)
	}
}

func TestGitRecoveryBaseFingerprintUsesConfiguredBase(t *testing.T) {
	t.Parallel()

	if got := gitdiff.RecoveryBaseFingerprint(t.Context(), "", "base-sha"); got != "base-sha" {
		t.Fatalf("gitdiff.RecoveryBaseFingerprint() = %q, want base-sha", got)
	}
}

func TestGitDiffStatMissingWorkspaceIsClassified(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"missing", "not git", "nested missing git", "unborn", "missing index", "canceled"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "repo")
			if name != "missing" {
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if name == "unborn" {
				gitfixture.Git(t, path, "init")
			}
			if name == "nested missing git" {
				path = filepath.Join(gitfixture.SourceRepo(t), "child")
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
				gitfixture.Git(t, path, "init")
				if err := os.RemoveAll(filepath.Join(path, ".git")); err != nil {
					t.Fatal(err)
				}
			}
			if name == "missing index" || name == "canceled" {
				path = gitfixture.SourceRepo(t)
				if name == "missing index" {
					if err := os.Remove(filepath.Join(path, ".git", "index")); err != nil {
						t.Fatal(err)
					}
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if name == "canceled" {
				cancel()
			}
			stat, err := workspace.GitDiffStat(ctx, path)
			if err == nil || !stat.IsEmpty() || stat.HeadSHA != "" || !stat.HeadObservedAt.IsZero() {
				t.Fatalf("unavailable workspace.DiffStat = %+v, %v", stat, err)
			}
			if name == "missing" && (!workspace.IsMissingWorkspaceError(err) || !errors.Is(err, workspace.ErrMissingWorkspace)) {
				t.Fatalf("missing workspace classification: %v", err)
			}
			if name == "canceled" && !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation lost: %v", err)
			}
		})
	}
}

func TestIsMissingWorkspaceErrorIgnoresUnmarkedNotExist(t *testing.T) {
	t.Parallel()

	err := &os.PathError{Op: "read", Path: filepath.Join(t.TempDir(), "index"), Err: os.ErrNotExist}
	if workspace.IsMissingWorkspaceError(err) {
		t.Fatalf("workspace.IsMissingWorkspaceError(%v) = true, want false", err)
	}
}

func TestLocalGitRecoveryStateExcludesBaseCommits(t *testing.T) {
	t.Parallel()
	for _, withWork := range []bool{false, true} {
		t.Run(fmt.Sprintf("unpushed_work_%t", withWork), func(t *testing.T) {
			t.Parallel()
			source := gitfixture.SourceRepo(t)
			remote := gitfixture.BareRemote(t)
			gitfixture.Git(t, source, "remote", "add", "origin", remote)
			gitfixture.Git(t, source, "push", "-u", "origin", "main")
			oldHead := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
			gitfixture.Git(t, source, "commit", "--allow-empty", "-m", "base advancement")
			gitfixture.Git(t, source, "push", "origin", "main")
			backend, err := workspace.NewBackend(workspace.KindLocalGit, workspace.LocalGitOptions{
				Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: source, AutoBranch: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			issue := workspace.Issue{Identifier: "base-comparison", BaseRef: oldHead, ProgressBaseRef: "main", PullRequestHeadSHA: oldHead}
			info, err := backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			if withWork {
				gitfixture.Git(t, info.Path, "commit", "--allow-empty", "-m", "issue work")
			}
			got, err := backend.(workspace.RecoveryStateProvider).RecoveryState(t.Context(), info, issue)
			if err != nil {
				t.Fatal(err)
			}
			want := 0
			if withWork {
				want = 1
			}
			if !got.PullRequestComparisonAvailable || len(got.CommitsNotInPullRequest) != want || got.UnpushedCommits != want {
				t.Fatalf("workspace.RecoveryState = %+v, want %d work commits", got, want)
			}
			if withWork && !strings.Contains(got.CommitsNotInPullRequest[0], "issue work") {
				t.Fatal(got.CommitsNotInPullRequest)
			}
		})
	}
}
