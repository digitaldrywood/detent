package workspace

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/gotestreceipt"
	"github.com/digitaldrywood/detent/internal/testenv"
)

func TestMain(m *testing.M) {
	if gotestreceipt.IsWrapperInvocation(os.Args[0]) {
		os.Exit(gotestreceipt.RunWrapper(os.Args[1:], os.Getenv, os.Stdin, os.Stdout, os.Stderr))
	}
	if err := flag.Set("test.parallel", "8"); err != nil {
		panic(err)
	}
	os.Exit(runWorkspaceTests(m))
}

func TestLocalGitInfoForIssueNamespacesKeysByProjectID(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	backend := &LocalGit{
		root:       root,
		autoBranch: true,
	}

	tests := []struct {
		name          string
		issue         Issue
		wantKey       string
		wantKeyPrefix string
	}{
		{
			name:    "legacy issue identifier without project id",
			issue:   Issue{Identifier: "digitaldrywood/detent#42"},
			wantKey: "digitaldrywood_detent_42",
		},
		{
			name:    "reserved detent metadata key",
			issue:   Issue{Identifier: ".detent"},
			wantKey: "issue",
		},
		{
			name:          "alpha project",
			issue:         Issue{ProjectID: "alpha", Identifier: "digitaldrywood/detent#42"},
			wantKeyPrefix: "alpha-digitaldrywood_detent_42-",
		},
		{
			name:          "bravo project same identifier",
			issue:         Issue{ProjectID: "bravo", Identifier: "digitaldrywood/detent#42"},
			wantKeyPrefix: "bravo-digitaldrywood_detent_42-",
		},
		{
			name:          "project ids with same safe key",
			issue:         Issue{ProjectID: "foo/bar", Identifier: "baz"},
			wantKeyPrefix: "foo_bar-baz-",
		},
		{
			name:          "second project id with same safe key",
			issue:         Issue{ProjectID: "foo_bar", Identifier: "baz"},
			wantKeyPrefix: "foo_bar-baz-",
		},
		{
			name:          "separator ambiguity left",
			issue:         Issue{ProjectID: "foo", Identifier: "bar-baz"},
			wantKeyPrefix: "foo-bar-baz-",
		},
		{
			name:          "separator ambiguity right",
			issue:         Issue{ProjectID: "foo-bar", Identifier: "baz"},
			wantKeyPrefix: "foo-bar-baz-",
		},
	}

	keys := make(map[string]string, len(tests))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info, err := backend.infoForIssue(tt.issue)
			if err != nil {
				t.Fatalf("infoForIssue() error = %v", err)
			}
			switch {
			case tt.wantKey != "" && info.Key != tt.wantKey:
				t.Fatalf("Key = %q, want %q", info.Key, tt.wantKey)
			case tt.wantKeyPrefix != "" && !strings.HasPrefix(info.Key, tt.wantKeyPrefix):
				t.Fatalf("Key = %q, want prefix %q", info.Key, tt.wantKeyPrefix)
			case tt.wantKeyPrefix != "" && len(info.Key) == len(tt.wantKeyPrefix):
				t.Fatalf("Key = %q, want digest suffix", info.Key)
			}
			if filepath.Base(info.Path) != info.Key {
				t.Fatalf("Path basename = %q, want %q", filepath.Base(info.Path), info.Key)
			}
			wantBranch := "detent/" + strings.ToLower(info.Key)
			if info.Branch != wantBranch {
				t.Fatalf("Branch = %q, want %q", info.Branch, wantBranch)
			}

			keys[tt.name] = info.Key
		})
	}

	for leftName, leftKey := range keys {
		for rightName, rightKey := range keys {
			if leftName >= rightName {
				continue
			}
			if leftKey == rightKey {
				t.Fatalf("%s and %s both produced key %q", leftName, rightName, leftKey)
			}
		}
	}
}

func TestLocalGitCreateAndCleanupWithoutHooks(t *testing.T) {
	t.Parallel()

	source := initSourceRepo(t)
	publishCleanupSource(t, source)
	root := filepath.Join(t.TempDir(), "workspaces")

	backend, err := NewBackend(KindLocalGit, LocalGitOptions{
		Root:       root,
		SourceRoot: source,
		AutoBranch: true,
	})
	if err != nil {
		t.Fatalf("NewBackend() error = %v", err)
	}

	info, err := backend.Create(context.Background(), Issue{Identifier: "DD-NATIVE"})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	if !info.Created {
		t.Fatal("Create() Created = false, want true")
	}
	if got := strings.TrimSpace(runGit(t, info.Path, "branch", "--show-current")); got != "detent/dd-native" {
		t.Fatalf("worktree branch = %q, want detent/dd-native", got)
	}
	if got := readFile(t, filepath.Join(info.Path, "README.md")); got != "source repo\n" {
		t.Fatalf("README.md = %q, want source repo", got)
	}

	if err := backend.Cleanup(context.Background(), "DD-NATIVE"); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	if _, err := os.Stat(info.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("workspace exists after cleanup, stat error = %v", err)
	}
	if got := runGit(t, source, "worktree", "list", "--porcelain"); strings.Contains(got, info.Path) {
		t.Fatalf("git worktree list still contains removed path:\n%s", got)
	}
	if branchExists(t, source, "detent/dd-native") {
		t.Fatal("detent/dd-native branch still exists after cleanup")
	}
}

func TestLocalGitCreatePrunesMissingRegisteredWorktree(t *testing.T) {
	t.Parallel()

	source := initSourceRepo(t)
	root := filepath.Join(t.TempDir(), "workspaces")
	backend, err := NewLocalGit(LocalGitOptions{
		Root:       root,
		SourceRoot: source,
		AutoBranch: true,
	})
	if err != nil {
		t.Fatalf("NewLocalGit() error = %v", err)
	}
	issue := Issue{Identifier: "DD-STALE-REGISTRATION"}
	first, err := backend.Create(context.Background(), issue)
	if err != nil {
		t.Fatalf("first Create() error = %v", err)
	}
	movedPath := filepath.Join(t.TempDir(), "moved-workspace")
	if err := os.Rename(first.Path, movedPath); err != nil {
		t.Fatalf("move registered worktree: %v", err)
	}
	if got := runGit(t, source, "worktree", "list", "--porcelain"); !strings.Contains(got, filepath.ToSlash(first.Path)) {
		t.Fatalf("git worktree list does not contain missing registered path:\n%s", got)
	}

	second, err := backend.Create(context.Background(), issue)
	if err != nil {
		t.Fatalf("second Create() error = %v", err)
	}
	if !second.Created {
		t.Fatal("second Create() Created = false, want true")
	}
	if second.Path != first.Path {
		t.Fatalf("second Create() Path = %q, want %q", second.Path, first.Path)
	}
	if got := strings.TrimSpace(runGit(t, second.Path, "branch", "--show-current")); got != first.Branch {
		t.Fatalf("second worktree branch = %q, want %q", got, first.Branch)
	}
}

func TestRunWorktreeAddWithPrune(t *testing.T) {
	t.Parallel()

	initialPruneErr := errors.New("initial prune failed")
	retryPruneErr := errors.New("retry prune failed")
	nonRetryErr := errors.New("exit status 1")
	exit128Err := errors.New("exit status 128")
	retryAddErr := errors.New("retry add failed")
	nonRetryCommandErr := &CommandError{ExitCode: 1, Err: nonRetryErr}
	exit128CommandErr := &CommandError{ExitCode: 128, Err: exit128Err}

	tests := []struct {
		name        string
		pruneErrors []error
		addErrors   []error
		wantPrunes  int
		wantAdds    int
		wantErrors  []error
	}{
		{
			name:       "successful add",
			addErrors:  []error{nil},
			wantPrunes: 1,
			wantAdds:   1,
		},
		{
			name:        "initial prune fails",
			pruneErrors: []error{initialPruneErr},
			wantPrunes:  1,
			wantErrors:  []error{initialPruneErr},
		},
		{
			name:       "non-128 add is not retried",
			addErrors:  []error{nonRetryCommandErr},
			wantPrunes: 1,
			wantAdds:   1,
			wantErrors: []error{nonRetryErr},
		},
		{
			name:        "exit 128 succeeds after prune",
			pruneErrors: []error{nil, nil},
			addErrors:   []error{exit128CommandErr, nil},
			wantPrunes:  2,
			wantAdds:    2,
		},
		{
			name:        "retry prune fails",
			pruneErrors: []error{nil, retryPruneErr},
			addErrors:   []error{exit128CommandErr},
			wantPrunes:  2,
			wantAdds:    1,
			wantErrors:  []error{exit128Err, retryPruneErr},
		},
		{
			name:        "retry add fails without another retry",
			pruneErrors: []error{nil, nil},
			addErrors:   []error{exit128CommandErr, retryAddErr},
			wantPrunes:  2,
			wantAdds:    2,
			wantErrors:  []error{retryAddErr},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			pruneCalls := 0
			addCalls := 0
			err := runWorktreeAddWithPrune(func() error {
				call := pruneCalls
				pruneCalls++
				if call >= len(tt.pruneErrors) {
					return nil
				}
				return tt.pruneErrors[call]
			}, func() error {
				call := addCalls
				addCalls++
				if call >= len(tt.addErrors) {
					return nil
				}
				return tt.addErrors[call]
			})

			if len(tt.wantErrors) == 0 && err != nil {
				t.Fatalf("runWorktreeAddWithPrune() error = %v, want nil", err)
			}
			if len(tt.wantErrors) > 0 && err == nil {
				t.Fatal("runWorktreeAddWithPrune() error = nil, want error")
			}
			for _, wantErr := range tt.wantErrors {
				if !errors.Is(err, wantErr) {
					t.Errorf("runWorktreeAddWithPrune() error = %v, want errors.Is(%v)", err, wantErr)
				}
			}
			if pruneCalls != tt.wantPrunes {
				t.Errorf("prune calls = %d, want %d", pruneCalls, tt.wantPrunes)
			}
			if addCalls != tt.wantAdds {
				t.Errorf("add calls = %d, want %d", addCalls, tt.wantAdds)
			}
		})
	}
}

func TestLocalGitCreateDoesNotFallBackWhenOriginIsUnavailable(t *testing.T) {
	t.Parallel()

	source := initSourceRepo(t)
	runGit(t, source, "remote", "add", "origin", filepath.Join(t.TempDir(), "missing.git"))
	backend, err := NewLocalGit(LocalGitOptions{
		Root:       filepath.Join(t.TempDir(), "workspaces"),
		SourceRoot: source,
		AutoBranch: true,
	})
	if err != nil {
		t.Fatalf("NewLocalGit() error = %v", err)
	}
	issue := Issue{Identifier: "DD-UNAVAILABLE-ORIGIN"}

	_, err = backend.Create(context.Background(), issue)
	if err == nil {
		t.Fatal("Create() error = nil, want unavailable origin error")
	}
	if !strings.Contains(err.Error(), "inspect published workspace branch") {
		t.Fatalf("Create() error = %v, want published branch lookup context", err)
	}
	info, infoErr := backend.infoForIssue(issue)
	if infoErr != nil {
		t.Fatalf("infoForIssue() error = %v", infoErr)
	}
	if _, statErr := os.Stat(info.Path); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("workspace stat error = %v, want workspace absent", statErr)
	}
	if branchExists(t, source, info.Branch) {
		t.Fatalf("branch %q exists after failed Create()", info.Branch)
	}
}

func TestLocalGitPrepareMergeRebasesAndPushesCleanBranch(t *testing.T) {
	t.Parallel()

	source := initSourceRepo(t)
	remote := initBareRemote(t)
	runGit(t, source, "remote", "add", "origin", remote)
	runGit(t, source, "push", "-u", "origin", "main")

	root := filepath.Join(t.TempDir(), "workspaces")
	backend, err := NewBackend(KindLocalGit, LocalGitOptions{
		Root:       root,
		SourceRoot: source,
		AutoBranch: true,
	})
	if err != nil {
		t.Fatalf("NewBackend() error = %v", err)
	}
	preparer, ok := backend.(MergePreparer)
	if !ok {
		t.Fatal("backend does not implement MergePreparer")
	}
	issue := Issue{Identifier: "DD-MERGE"}
	info, err := backend.Create(context.Background(), issue)
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(info.Path, "feature.txt"), []byte("feature\n"), 0o600); err != nil {
		t.Fatalf("write feature: %v", err)
	}
	runGit(t, info.Path, "add", "feature.txt")
	runGit(t, info.Path, "commit", "-m", "feature")
	runGit(t, info.Path, "push", "origin", "HEAD:refs/heads/"+info.Branch)

	if err := os.WriteFile(filepath.Join(source, "main.txt"), []byte("main\n"), 0o600); err != nil {
		t.Fatalf("write main: %v", err)
	}
	runGit(t, source, "add", "main.txt")
	runGit(t, source, "commit", "-m", "main change")
	runGit(t, source, "push", "origin", "main")

	result, err := preparer.PrepareMerge(context.Background(), info, issue, MergePrepareOptions{})
	if err != nil {
		t.Fatalf("PrepareMerge() error = %v", err)
	}
	if result.Status != MergePrepareStatusClean {
		t.Fatalf("PrepareMerge() status = %q, want clean", result.Status)
	}
	if !result.DiffStat.IsEmpty() {
		t.Fatalf("PrepareMerge() DiffStat = %#v, want zero", result.DiffStat)
	}
	if !result.HeadChanged {
		t.Fatal("PrepareMerge() HeadChanged = false, want true after rebase")
	}
	if got := readFile(t, filepath.Join(info.Path, "main.txt")); got != "main\n" {
		t.Fatalf("main.txt = %q, want rebased main file", got)
	}
	head := strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD"))
	remoteHead := strings.Fields(runGit(t, source, "ls-remote", "origin", "refs/heads/"+info.Branch))
	if len(remoteHead) == 0 || remoteHead[0] != head {
		t.Fatalf("remote branch head = %#v, want %s", remoteHead, head)
	}

	result, err = preparer.PrepareMerge(context.Background(), info, issue, MergePrepareOptions{})
	if err != nil {
		t.Fatalf("second PrepareMerge() error = %v", err)
	}
	if result.HeadChanged {
		t.Fatal("second PrepareMerge() HeadChanged = true, want false for unchanged head")
	}
}

func TestLocalGitPrepareMergeUsesDevBranch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		remoteDefault string
		opts          MergePrepareOptions
	}{
		{name: "remote default", remoteDefault: "dev"},
		{name: "explicit target", remoteDefault: "main", opts: MergePrepareOptions{TargetBranch: "dev"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			testLocalGitPrepareMergeUsesDevBranch(t, tt.remoteDefault, tt.opts)
		})
	}
}

func testLocalGitPrepareMergeUsesDevBranch(t *testing.T, remoteDefault string, opts MergePrepareOptions) {
	t.Helper()

	source := initSourceRepo(t)
	remote := initBareRemote(t)
	runGit(t, source, "remote", "add", "origin", remote)
	runGit(t, source, "push", "-u", "origin", "main")
	runGit(t, source, "switch", "-c", "dev")
	if err := os.WriteFile(filepath.Join(source, "dev.txt"), []byte("dev\n"), 0o600); err != nil {
		t.Fatalf("write dev file: %v", err)
	}
	runGit(t, source, "add", "dev.txt")
	runGit(t, source, "commit", "-m", "dev branch")
	runGit(t, source, "push", "-u", "origin", "dev")
	runGit(t, source, "config", "--replace-all", "remote.origin.fetch", "+refs/heads/main:refs/remotes/origin/main")
	runGit(t, source, "update-ref", "-d", "refs/remotes/origin/dev")
	runGit(t, remote, "symbolic-ref", "HEAD", "refs/heads/"+remoteDefault)

	root := filepath.Join(t.TempDir(), "workspaces")
	backend, err := NewBackend(KindLocalGit, LocalGitOptions{
		Root:       root,
		SourceRoot: source,
		AutoBranch: true,
	})
	if err != nil {
		t.Fatalf("NewBackend() error = %v", err)
	}
	preparer, ok := backend.(MergePreparer)
	if !ok {
		t.Fatal("backend does not implement MergePreparer")
	}
	issue := Issue{Identifier: "DD-DEFAULT-BRANCH"}
	info, err := backend.Create(context.Background(), issue)
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(info.Path, "feature.txt"), []byte("feature\n"), 0o600); err != nil {
		t.Fatalf("write feature: %v", err)
	}
	runGit(t, info.Path, "add", "feature.txt")
	runGit(t, info.Path, "commit", "-m", "feature")
	runGit(t, info.Path, "push", "origin", "HEAD:refs/heads/"+info.Branch)

	runGit(t, source, "switch", "main")
	if err := os.WriteFile(filepath.Join(source, "main-latest.txt"), []byte("main\n"), 0o600); err != nil {
		t.Fatalf("write latest main file: %v", err)
	}
	runGit(t, source, "add", "main-latest.txt")
	runGit(t, source, "commit", "-m", "main latest")
	runGit(t, source, "push", "origin", "main")
	runGit(t, source, "switch", "dev")
	if err := os.WriteFile(filepath.Join(source, "dev-latest.txt"), []byte("dev latest\n"), 0o600); err != nil {
		t.Fatalf("write latest dev file: %v", err)
	}
	runGit(t, source, "add", "dev-latest.txt")
	runGit(t, source, "commit", "-m", "dev latest")
	runGit(t, source, "push", "origin", "dev")

	result, err := preparer.PrepareMerge(context.Background(), info, issue, opts)
	if err != nil {
		t.Fatalf("PrepareMerge() error = %v", err)
	}
	if result.Status != MergePrepareStatusClean {
		t.Fatalf("PrepareMerge() status = %q, want clean", result.Status)
	}
	if got := readFile(t, filepath.Join(info.Path, "dev-latest.txt")); got != "dev latest\n" {
		t.Fatalf("dev-latest.txt = %q, want rebased dev file", got)
	}
	if _, err := os.Stat(filepath.Join(info.Path, "main-latest.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("main-latest.txt stat error = %v, want file absent", err)
	}
}

type mergeConflictCase struct {
	name         string
	commits      int
	failSubjects bool
}

func TestLocalGitPrepareMergeAbortsConflictingRebase(t *testing.T) {
	testLocalGitPrepareMergeAbortsConflictingRebase(t, []mergeConflictCase{
		{name: "target intent", commits: 1},
		{name: "bounded target history", commits: 42},
	})
}

func testLocalGitPrepareMergeAbortsConflictingRebase(t *testing.T, tests []mergeConflictCase) {
	t.Helper()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !tt.failSubjects {
				t.Parallel()
			}
			source := initSourceRepo(t)
			remote := initBareRemote(t)
			runGit(t, source, "remote", "add", "origin", remote)
			runGit(t, source, "push", "-u", "origin", "main")

			root := filepath.Join(t.TempDir(), "workspaces")
			backend, err := NewBackend(KindLocalGit, LocalGitOptions{
				Root:       root,
				SourceRoot: source,
				AutoBranch: true,
			})
			if err != nil {
				t.Fatalf("NewBackend() error = %v", err)
			}
			preparer, ok := backend.(MergePreparer)
			if !ok {
				t.Fatal("backend does not implement MergePreparer")
			}
			issue := Issue{Identifier: "DD-CONFLICT"}
			info, err := backend.Create(context.Background(), issue)
			if err != nil {
				t.Fatalf("Create() error = %v", err)
			}
			if err := os.WriteFile(filepath.Join(info.Path, "README.md"), []byte("feature\n"), 0o600); err != nil {
				t.Fatalf("write feature README: %v", err)
			}
			runGit(t, info.Path, "add", "README.md")
			runGit(t, info.Path, "commit", "-m", "feature conflict")

			if err := os.WriteFile(filepath.Join(source, "README.md"), []byte("main\n"), 0o600); err != nil {
				t.Fatalf("write main README: %v", err)
			}
			if err := os.WriteFile(filepath.Join(source, "other.txt"), []byte("unrelated"), 0o600); err != nil {
				t.Fatal(err)
			}
			runGit(t, source, "add", "other.txt")
			runGit(t, source, "commit", "-m", "unrelated target behavior")
			runGit(t, source, "add", "README.md")
			runGit(t, source, "commit", "-m", "main conflict")
			for n := 1; n < tt.commits; n++ {
				if err := os.WriteFile(filepath.Join(source, "README.md"), []byte(fmt.Sprintf("target %d\n", n)), 0o600); err != nil {
					t.Fatal(err)
				}
				runGit(t, source, "add", "README.md")
				runGit(t, source, "commit", "-m", fmt.Sprintf("target conflict %d", n))
			}
			runGit(t, source, "push", "origin", "main")

			if tt.failSubjects {
				realGit, err := exec.LookPath("git")
				if err != nil {
					t.Fatal(err)
				}
				directory := t.TempDir()
				script := "#!/bin/sh\nif [ \"$4\" = \"log\" ]; then exit 29; fi\nexec " + shellQuote(realGit) + " \"$@\"\n"
				if err := os.WriteFile(filepath.Join(directory, "git"), []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))
				subjects, err := mergeTargetCommitSubjects(t.Context(), info.Path, "HEAD", "main", []string{"README.md"})
				if len(subjects) != 0 || err == nil || !strings.Contains(err.Error(), "read merge target commit subjects") {
					t.Fatalf("failed subject lookup = %v, %v", subjects, err)
				}
				var commandErr *CommandError
				if !errors.As(err, &commandErr) || commandErr.ExitCode != 29 {
					t.Fatalf("subject lookup error = %v, want wrapped exit code 29", err)
				}
			}
			result, err := preparer.PrepareMerge(context.Background(), info, issue, MergePrepareOptions{})
			if err != nil {
				t.Fatalf("PrepareMerge() error = %v", err)
			}
			if result.Status != MergePrepareStatusConflict {
				t.Fatalf("PrepareMerge() status = %q, want conflict", result.Status)
			}
			if tt.failSubjects && len(result.TargetCommitSubjects) != 0 {
				t.Fatalf("failed subject lookup = %v, want empty", result.TargetCommitSubjects)
			}
			if !tt.failSubjects && tt.commits == 1 && !slices.Equal(result.TargetCommitSubjects, []string{"main conflict"}) {
				t.Fatalf("target commit subjects = %v", result.TargetCommitSubjects)
			}
			if tt.commits > 40 && (len(result.TargetCommitSubjects) != 41 || result.TargetCommitSubjects[0] != "target conflict 41" || result.TargetCommitSubjects[40] != "[additional target commits truncated]") {
				t.Fatalf("target commit truncation = %v", result.TargetCommitSubjects)
			}
			if len(result.ConflictPaths) != 1 || result.ConflictPaths[0] != "README.md" {
				t.Fatalf("conflict paths = %v, want README.md", result.ConflictPaths)
			}
			if got := strings.TrimSpace(runGit(t, info.Path, "status", "--short")); got != "" {
				t.Fatalf("status after aborted rebase = %q, want clean", got)
			}
			if got := strings.TrimSpace(runGit(t, info.Path, "branch", "--show-current")); got != info.Branch {
				t.Fatalf("branch after aborted rebase = %q, want %q", got, info.Branch)
			}
			if got := readFile(t, filepath.Join(info.Path, "README.md")); got != "feature\n" {
				t.Fatalf("README after aborted rebase = %q, want feature branch content", got)
			}
			inProgress, err := rebaseInProgress(context.Background(), info.Path)
			if err != nil {
				t.Fatalf("rebaseInProgress() error = %v", err)
			}
			if inProgress {
				t.Fatal("rebase still in progress after PrepareMerge conflict")
			}
		})
	}
}

func TestHookErrorOmitsPrivateDiagnostics(t *testing.T) {
	t.Parallel()
	err := &HookError{Hook: "after_create", Command: "private command", Dir: "private path", Output: "private output", Err: errors.New("private cause"), ExitCode: 17}
	if got, want := err.Error(), fmt.Sprintf("%s: after_create (exit status 17)", ErrHookFailed); got != want {
		t.Fatalf("hook failure = %q, want %q", got, want)
	}
}

func TestLocalGitRepositoryDiscoveryStaysWithinCandidate(t *testing.T) {
	t.Parallel()

	enclosing := initSourceRepo(t)
	source := filepath.Join(enclosing, "source")
	initSourceRepoAt(t, source)
	sourceSubdir := filepath.Join(source, "subdir")
	if err := os.MkdirAll(sourceSubdir, 0o700); err != nil {
		t.Fatalf("mkdir source subdirectory: %v", err)
	}
	root := filepath.Join(enclosing, "workspaces")

	backend, err := NewLocalGit(LocalGitOptions{
		Root:       root,
		SourceRoot: sourceSubdir,
		AutoBranch: true,
	})
	if err != nil {
		t.Fatalf("NewLocalGit() error = %v", err)
	}
	managed, err := backend.Create(context.Background(), Issue{Identifier: "DD-MANAGED"})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	foreign := filepath.Join(root, "DD-FOREIGN")
	initSourceRepoAt(t, foreign)
	unmanaged := filepath.Join(root, "DD-UNMANAGED")
	if err := os.MkdirAll(unmanaged, 0o700); err != nil {
		t.Fatalf("mkdir unmanaged workspace: %v", err)
	}

	tests := []struct {
		name       string
		path       string
		wantGit    bool
		wantSource bool
	}{
		{name: "managed worktree", path: managed.Path, wantGit: true, wantSource: true},
		{name: "foreign repository", path: foreign, wantGit: true, wantSource: false},
		{name: "unmanaged nested directory", path: unmanaged, wantGit: false, wantSource: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := backend.isGitWorkspace(context.Background(), test.path); got != test.wantGit {
				t.Errorf("isGitWorkspace() = %t, want %t", got, test.wantGit)
			}
			if got := backend.isSourceWorktree(context.Background(), test.path); got != test.wantSource {
				t.Errorf("isSourceWorktree() = %t, want %t", got, test.wantSource)
			}
		})
	}
}

func TestCleanupOwnedPathConfinesRemovalToRegisteredRoot(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		path       func(root string, outside string) string
		wantErr    bool
		wantExists bool
	}{
		{
			name: "registered descendant",
			path: func(root string, _ string) string {
				return filepath.Join(root, "run-2011")
			},
		},
		{
			name: "cleanup root",
			path: func(root string, _ string) string {
				return root
			},
			wantErr:    true,
			wantExists: true,
		},
		{
			name: "outside root",
			path: func(_ string, outside string) string {
				return outside
			},
			wantErr:    true,
			wantExists: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			outside := t.TempDir()
			path := tt.path(root, outside)
			if path != root && path != outside {
				if err := os.MkdirAll(filepath.Join(path, "cache"), 0o700); err != nil {
					t.Fatalf("create cleanup path: %v", err)
				}
			}
			err := CleanupOwnedPath(t.Context(), root, path)
			if got := err != nil; got != tt.wantErr {
				t.Fatalf("CleanupOwnedPath() error = %v, want error %v", err, tt.wantErr)
			}
			_, statErr := os.Stat(path)
			if got := statErr == nil; got != tt.wantExists {
				t.Fatalf("cleanup path exists = %v, want %v, stat error = %v", got, tt.wantExists, statErr)
			}
		})
	}
}

func TestPrepareWorkerScratchPreservesPriorAttempt(t *testing.T) {
	t.Parallel()
	workspacePath := t.TempDir()
	t.Cleanup(func() { _ = os.RemoveAll(WorkerScratchRoot(workspacePath)) })
	prior, err := PrepareWorkerScratch(t.Context(), workspacePath)
	if err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(prior, "fixture")
	if err := os.WriteFile(fixture, []byte("prior attempt"), 0o600); err != nil {
		t.Fatal(err)
	}
	resumed, err := PrepareWorkerScratch(t.Context(), workspacePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(fixture); err != nil {
		t.Fatalf("resumed attempt removed prior fixture: %v", err)
	}
	if resumed == prior {
		t.Fatal("attempts share scratch ownership")
	}
	if err := CleanupOwnedPath(t.Context(), workspacePath, prior); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(resumed); err != nil {
		t.Fatalf("prior cleanup removed resumed scratch: %v", err)
	}
}

func TestPrepareWorkerScratchPreservesGitExclude(t *testing.T) {
	t.Parallel()

	workspacePath := initSourceRepo(t)
	excludePath := filepath.Join(workspacePath, ".git", "info", "exclude")
	before, err := os.ReadFile(excludePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(WorkerScratchRoot(workspacePath)) })
	scratchPath, err := PrepareWorkerScratch(context.Background(), workspacePath)
	if err != nil {
		t.Fatalf("PrepareWorkerScratch() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(scratchPath, "cache"), []byte("temporary"), 0o600); err != nil {
		t.Fatalf("write worker scratch: %v", err)
	}

	status := runCommand(t, workspacePath, "git", "status", "--short", "--untracked-files=all")
	if strings.Contains(status, ".detent/worker-tmp") {
		t.Fatalf("git status includes worker scratch:\n%s", status)
	}
	after, err := os.ReadFile(excludePath)
	if err != nil {
		t.Fatalf("read git exclude: %v", err)
	}
	if string(after) != string(before) {
		t.Fatalf("scratch preparation changed git exclude: %q", after)
	}
}

func TestLocalGitCleanupRejectsForeignGitRepoWithoutBeforeRemove(t *testing.T) {
	t.Parallel()

	source := initSourceRepo(t)
	root := filepath.Join(t.TempDir(), "workspaces")
	foreign := filepath.Join(root, "DD-FOREIGN")
	tracePath := filepath.Join(t.TempDir(), "cleanup.trace")
	if err := os.MkdirAll(foreign, 0o700); err != nil {
		t.Fatalf("mkdir foreign repo: %v", err)
	}
	runCommand(t, foreign, "git", "init", "-b", "main")

	backend, err := NewBackend(KindLocalGit, LocalGitOptions{
		Root:       root,
		SourceRoot: source,
		AutoBranch: true,
		Hooks: Hooks{
			BeforeRemove: "printf 'ran\n' > " + shellQuote(tracePath),
			Timeout:      hookCompletionTimeout(),
		},
	})
	if err != nil {
		t.Fatalf("NewBackend() error = %v", err)
	}

	err = backend.Cleanup(context.Background(), "DD-FOREIGN")
	if err == nil {
		t.Fatal("Cleanup() error = nil, want foreign repo error")
	}
	if !strings.Contains(err.Error(), "not managed by source") {
		t.Fatalf("Cleanup() error = %v, want not managed by source", err)
	}
	if _, err := os.Stat(tracePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("before_remove hook ran, stat error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(foreign, ".git")); err != nil {
		t.Fatalf("foreign repo was removed, stat error = %v", err)
	}
}

func TestLocalGitRejectsExistingGitRepoFromDifferentSource(t *testing.T) {
	t.Parallel()

	source := initSourceRepo(t)
	root := filepath.Join(t.TempDir(), "workspaces")
	foreign := filepath.Join(root, "DD-FOREIGN")
	if err := os.MkdirAll(foreign, 0o700); err != nil {
		t.Fatalf("mkdir foreign repo: %v", err)
	}
	runCommand(t, foreign, "git", "init", "-b", "main")

	backend, err := NewBackend(KindLocalGit, LocalGitOptions{
		Root:       root,
		SourceRoot: source,
		AutoBranch: true,
	})
	if err != nil {
		t.Fatalf("NewBackend() error = %v", err)
	}

	_, err = backend.Create(context.Background(), Issue{Identifier: "DD-FOREIGN"})
	if err == nil {
		t.Fatal("Create() error = nil, want foreign repo error")
	}
	if !strings.Contains(err.Error(), "not managed by source") {
		t.Fatalf("Create() error = %v, want not managed by source", err)
	}
	if _, err := os.Stat(filepath.Join(foreign, ".git")); err != nil {
		t.Fatalf("foreign repo was removed, stat error = %v", err)
	}
}

func waitForFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stat %s: %v", path, err)
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			t.Fatalf("timed out waiting for %s", path)
		}
	}
}

func waitForError(t *testing.T, result <-chan error, timeout time.Duration) error {
	t.Helper()

	select {
	case err := <-result:
		return err
	case <-time.After(timeout):
		t.Fatal("timed out waiting for result")
		return nil
	}
}

func linkedWorktreeGitDir(t *testing.T, workspacePath string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(workspacePath, ".git"))
	if err != nil {
		t.Fatalf("read linked worktree .git file: %v", err)
	}
	gitDir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
	if !ok || strings.TrimSpace(gitDir) == "" {
		t.Fatalf("linked worktree .git file = %q, want gitdir path", data)
	}
	return mustCanonicalExistingPath(t, gitDir)
}

func branchExists(t *testing.T, dir string, branch string) bool {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "git", "-C", dir, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	err := cmd.Run()
	if err == nil {
		return true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false
	}
	t.Fatalf("git show-ref failed: %v", err)
	return false
}

func installGitCreationWrapper(t *testing.T, mode string, source string, target string) {
	t.Helper()

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("locate git: %v", err)
	}
	wrapperDir := t.TempDir()
	wrapperPath := filepath.Join(wrapperDir, "git")
	var action string
	switch mode {
	case "partial_failure":
		action = "mkdir -p " + shellQuote(target) + "\n" +
			"printf 'partial_failure\\n' > " + shellQuote(filepath.Join(target, "forensics.txt")) + "\n" +
			"printf 'synthetic worktree add failure\\n' >&2\n" +
			"exit 23"
	case "standalone_after_add":
		action = shellQuote(realGit) + " \"$@\"\n" +
			"status=$?\n" +
			"if [ \"$status\" -ne 0 ]; then exit \"$status\"; fi\n" +
			shellQuote(realGit) + " -C " + shellQuote(source) + " worktree remove --force " + shellQuote(target) + "\n" +
			shellQuote(realGit) + " clone --quiet " + shellQuote(source) + " " + shellQuote(target) + "\n" +
			"printf 'standalone_after_add\\n' > " + shellQuote(filepath.Join(target, "forensics.txt")) + "\n" +
			"exit 0"
	default:
		t.Fatalf("unknown git wrapper mode %q", mode)
	}
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"-C\" ] && [ \"$3\" = \"worktree\" ] && [ \"$4\" = \"add\" ]; then\n" +
		action + "\n" +
		"fi\n" +
		"exec " + shellQuote(realGit) + " \"$@\"\n"
	if err := os.WriteFile(wrapperPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write git wrapper: %v", err)
	}
	t.Setenv("PATH", wrapperDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func restoreWritableTree(t *testing.T, path string) {
	t.Helper()

	err := filepath.WalkDir(path, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if entry.IsDir() {
			return os.Chmod(path, 0o700)
		}
		return os.Chmod(path, 0o600)
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("restore writable tree: %v", err)
	}
}

func mustCanonicalExistingPath(t *testing.T, path string) string {
	t.Helper()

	canonical, err := canonicalExistingPath(path)
	if err != nil {
		t.Fatalf("canonicalExistingPath(%q) error = %v", path, err)
	}
	return canonical
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

type mergeResolvedHeadCase struct {
	name       string
	before     string
	gate       string
	wantError  string
	wantStage  string
	wantPushed bool
	mode       string
}

func TestLocalGitPrepareMergeValidatesResolvedHead(t *testing.T) {
	testLocalGitPrepareMergeValidatesResolvedHead(t, []mergeResolvedHeadCase{
		{name: "legacy rolling resolved head rejects failed gate", mode: gate.LandingRollingBarrier, gate: "exit 1", wantError: "merge-fallback verification gate failed", wantStage: gate.StageMergeFallbackVerification},
		{name: "resolved committed head", wantPushed: true},
		{name: "already pushed head", before: "push"},
		{name: "gate failure", gate: "git detent-invalid-gate", wantError: "merge-fallback verification gate failed", wantStage: gate.StageMergeFallbackVerification},
		{name: "push failure", before: "reject push", wantError: "push validated merge resolution"},
		{name: "dirty resolution", before: "dirty", wantError: "not source-clean"},
		{name: "stale target", before: "base", wantError: "does not contain"},
		{name: "replaced remote", before: "remote", wantError: "remote branch changed before"},
		{name: "gate changes head", gate: "git commit --allow-empty -m changed", wantError: "changed during"},
		{name: "gate dirties source", gate: "git rm README.md", wantError: "not source-clean"},
		{name: "gate changes branch", gate: "git checkout -b other", wantError: "owned workspace branch"},
		{name: "gate changes target", gate: "base", wantError: "does not contain"},
		{name: "gate replaces remote", gate: "remote", wantError: "changed during"},
	})
}

func testLocalGitPrepareMergeValidatesResolvedHead(t *testing.T, tests []mergeResolvedHeadCase) {
	t.Helper()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			source := initSourceRepo(t)
			remote := initBareRemote(t)
			runGit(t, source, "remote", "add", "origin", remote)
			runGit(t, source, "push", "-u", "origin", "main")
			backend, err := NewBackend(KindLocalGit, LocalGitOptions{
				Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: source, AutoBranch: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			issue := Issue{Identifier: "DD-RESOLVED"}
			info, err := backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			runGit(t, info.Path, "push", "origin", "HEAD:"+info.Branch)
			expectedRemote := strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD"))
			runGit(t, info.Path, "commit", "--allow-empty", "-m", "resolved")
			head := strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD"))
			mutateRemote := func(branch string) {
				runGit(t, source, "commit", "--allow-empty", "-m", "external")
				runGit(t, source, "push", "origin", "HEAD:"+branch)
			}
			switch tt.before {
			case "push":
				runGit(t, info.Path, "push", "origin", "HEAD:"+info.Branch)
			case "dirty":
				runGit(t, info.Path, "rm", "README.md")
			case "base":
				mutateRemote("main")
			case "remote":
				mutateRemote(info.Branch)
			case "reject push":
				if err := os.WriteFile(filepath.Join(remote, "hooks", "pre-receive"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			remoteBefore := strings.TrimSpace(runGit(t, source, "ls-remote", "origin", "refs/heads/"+info.Branch))
			command := "git config detent.validation passed"
			switch tt.gate {
			case "base", "remote":
				branch := "main"
				if tt.gate == "remote" {
					branch = info.Branch
				}
				relativeSource, err := filepath.Rel(info.Path, source)
				if err != nil {
					t.Fatal(err)
				}
				relativeSource = filepath.ToSlash(relativeSource)
				command += " && git -C " + relativeSource + " commit --allow-empty -m external && git -C " + relativeSource + " push origin HEAD:" + branch
			default:
				if tt.gate != "" {
					command += " && " + tt.gate
				}
			}
			result, err := backend.(MergePreparer).PrepareMerge(t.Context(), info, issue, MergePrepareOptions{
				LandingMode: tt.mode, TargetBranch: "main", VerifyResolution: true, ValidationCommand: command, ExpectedRemoteHead: expectedRemote,
			})
			if tt.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) {
					t.Fatalf("PrepareMerge() = %#v, %v; want error containing %q", result, err, tt.wantError)
				}
				if tt.wantStage != "" {
					var validation *ValidationError
					if !errors.As(err, &validation) || validation.Stage != tt.wantStage || validation.Error() != tt.wantError+": exit status 1" {
						t.Fatalf("PrepareMerge() validation = %+v, %v; want stage %q and message %q", validation, err, tt.wantStage, tt.wantError+": exit status 1")
					}
				}
				if tt.gate != "remote" {
					if got := strings.TrimSpace(runGit(t, source, "ls-remote", "origin", "refs/heads/"+info.Branch)); got != remoteBefore {
						t.Fatalf("remote changed on failed validation: %q, want %q", got, remoteBefore)
					}
				}
				return
			}
			if err != nil || result.Status != MergePrepareStatusClean || result.HeadSHA != head || result.HeadChanged != tt.wantPushed {
				t.Fatalf("PrepareMerge() = %#v, %v; want validated head %s, pushed %t", result, err, head, tt.wantPushed)
			}
			if got := strings.TrimSpace(runGit(t, info.Path, "config", "--get", "detent.validation")); got != "passed" {
				t.Fatalf("local gate evidence = %q", got)
			}

			if got := strings.Fields(runGit(t, source, "ls-remote", "origin", "refs/heads/"+info.Branch))[0]; got != head {
				t.Fatalf("remote head = %s, want %s", got, head)
			}
		})
	}
}

func TestLocalGitMergeFallbackRetryRevalidatesAheadHead(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name        string
		failedGate  bool
		advanceBase bool
	}{
		{name: "gate failure", failedGate: true},
		{name: "push rejection"},
		{name: "target advances after gate failure", failedGate: true, advanceBase: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			source := initSourceRepo(t)
			remote := initBareRemote(t)
			runGit(t, source, "remote", "add", "origin", remote)
			runGit(t, source, "push", "-u", "origin", "main")
			backend, err := NewBackend(KindLocalGit, LocalGitOptions{
				Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: source, AutoBranch: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			issue := Issue{Identifier: "DD-FALLBACK-RETRY"}
			info, err := backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(info.Path, "README.md"), []byte("feature\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			runGit(t, info.Path, "add", "README.md")
			runGit(t, info.Path, "commit", "-m", "feature")
			runGit(t, info.Path, "push", "origin", "HEAD:"+info.Branch)
			remoteHead := strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD"))
			if err := os.WriteFile(filepath.Join(source, "README.md"), []byte("main\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			runGit(t, source, "add", "README.md")
			runGit(t, source, "commit", "-m", "main conflict")
			runGit(t, source, "push", "origin", "main")
			preparer := backend.(MergePreparer)
			opts := MergePrepareOptions{TargetBranch: "main", ExpectedRemoteHead: remoteHead, ValidationCommand: "git config detent.validation passed"}
			precheck, err := preparer.PrepareMerge(t.Context(), info, issue, opts)
			if err != nil || precheck.Status != MergePrepareStatusConflict {
				t.Fatalf("conflict precheck = %#v, %v", precheck, err)
			}
			if _, err := runGitAt(t.Context(), info.Path, "merge", "--no-edit", "origin/main"); err == nil {
				t.Fatal("expected worker merge conflict")
			}
			if err := os.WriteFile(filepath.Join(info.Path, "README.md"), []byte("resolved\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			runGit(t, info.Path, "add", "README.md")
			runGit(t, info.Path, "commit", "-m", "resolve main conflict")
			resolvedHead := strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD"))
			hook := filepath.Join(remote, "hooks", "pre-receive")
			if tt.failedGate {
				opts.ValidationCommand = "git detent-invalid-gate"
			} else if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			verify := opts
			verify.VerifyResolution = true
			if _, err := preparer.PrepareMerge(t.Context(), info, issue, verify); err == nil {
				t.Fatal("expected initial verification failure")
			}
			if tt.advanceBase {
				runGit(t, source, "commit", "--allow-empty", "-m", "advance target during retry")
				runGit(t, source, "push", "origin", "main")
			}
			retry, err := preparer.PrepareMerge(t.Context(), info, issue, opts)
			if tt.advanceBase {
				if err != nil || retry.Status != MergePrepareStatusConflict {
					t.Fatalf("advanced target retry = %#v, %v; want worker fallback", retry, err)
				}
			} else if err == nil {
				t.Fatal("retry published an unverified head")
			}
			if got := strings.Fields(runGit(t, source, "ls-remote", "origin", "refs/heads/"+info.Branch))[0]; got != remoteHead {
				t.Fatalf("remote head after failed retry = %s, want %s", got, remoteHead)
			}
			if got := strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD")); got != resolvedHead {
				t.Fatalf("local head after failed retry = %s, want %s", got, resolvedHead)
			}
			if tt.advanceBase {
				return
			}
			if !tt.failedGate {
				if err := os.Remove(hook); err != nil {
					t.Fatal(err)
				}
			}
			opts.ValidationCommand = "git config detent.validation retried"
			result, err := preparer.PrepareMerge(t.Context(), info, issue, opts)
			if err != nil || result.Status != MergePrepareStatusClean || result.HeadSHA != resolvedHead || !result.HeadChanged {
				t.Fatalf("validated retry = %#v, %v; want published resolved head", result, err)
			}
			if got := strings.TrimSpace(runGit(t, info.Path, "config", "--get", "detent.validation")); got != "retried" {
				t.Fatalf("retry gate evidence = %q", got)
			}
			if got := strings.Fields(runGit(t, source, "ls-remote", "origin", "refs/heads/"+info.Branch))[0]; got != resolvedHead {
				t.Fatalf("remote head after validated retry = %s, want %s", got, resolvedHead)
			}
		})
	}
}

// hookCompletionTimeout is a deadlock budget for shell hooks, not a timeout
// behavior assertion. Allow extra scheduling time when tests oversubscribe CPUs.
func hookCompletionTimeout() time.Duration {
	parallel, err := strconv.Atoi(flag.Lookup("test.parallel").Value.String())
	if err != nil {
		panic(err)
	}
	return hookCompletionBudget(parallel, runtime.GOMAXPROCS(0))
}

func hookCompletionBudget(parallel, procs int) time.Duration {
	return 10 * time.Second * time.Duration(max(1, (parallel+procs-1)/procs))
}

func TestHookCompletionBudget(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name            string
		parallel, procs int
		want            time.Duration
	}{
		{"serial", 1, 8, 10 * time.Second},
		{"one per CPU", 8, 8, 10 * time.Second},
		{"oversubscribed", 8, 2, 40 * time.Second},
		{"round up", 5, 2, 30 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := hookCompletionBudget(tt.parallel, tt.procs); got != tt.want {
				t.Fatalf("budget = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLocalGitPrepareMergeValidatesTheCleanHeadItPushes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		validate       bool
		dirtySubmodule bool
		command        string
		wantStatus     MergePrepareStatus
		wantValidated  bool
		wantPublished  bool
		mode           string
	}{
		{name: "gate passes on the rebased head", validate: true, command: "test -f main.txt", wantStatus: MergePrepareStatusClean, wantValidated: true, wantPublished: true},
		{name: "gate modifies a tracked submodule file", validate: true, dirtySubmodule: true, command: "printf changed > modules/example/README.md"},
		{name: "gate fails on the rebased head", validate: true, command: "test ! -f main.txt", wantStatus: MergePrepareStatusConflict},
		{name: "legacy rolling mode rejects failed validation", mode: gate.LandingRollingBarrier, validate: true, command: "false", wantStatus: MergePrepareStatusConflict},
		{name: "validation not requested", validate: false, command: "false", wantStatus: MergePrepareStatusClean, wantPublished: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			source := initSourceRepo(t)
			if tt.dirtySubmodule {
				submodule := initSourceRepo(t)
				runGit(t, source, "-c", "protocol.file.allow=always", "submodule", "add", submodule, "modules/example")
				runGit(t, source, "commit", "-m", "add submodule")
			}
			remote := initBareRemote(t)
			runGit(t, source, "remote", "add", "origin", remote)
			runGit(t, source, "push", "-u", "origin", "main")
			backend, err := NewBackend(KindLocalGit, LocalGitOptions{Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: source, AutoBranch: true})
			if err != nil {
				t.Fatalf("NewBackend() error = %v", err)
			}
			preparer := backend.(MergePreparer)
			issue := Issue{Identifier: "DD-GATE"}
			info, err := backend.Create(context.Background(), issue)
			if err != nil {
				t.Fatalf("Create() error = %v", err)
			}
			if tt.dirtySubmodule {
				runGit(t, info.Path, "-c", "protocol.file.allow=always", "submodule", "update", "--init")
			}
			if err := os.WriteFile(filepath.Join(info.Path, "feature.txt"), []byte("feature\n"), 0o600); err != nil {
				t.Fatalf("write feature: %v", err)
			}
			runGit(t, info.Path, "add", "feature.txt")
			runGit(t, info.Path, "commit", "-m", "feature")
			runGit(t, info.Path, "push", "origin", "HEAD:refs/heads/"+info.Branch)
			published := strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD"))
			if err := os.WriteFile(filepath.Join(source, "main.txt"), []byte("main\n"), 0o600); err != nil {
				t.Fatalf("write main: %v", err)
			}
			runGit(t, source, "add", "main.txt")
			runGit(t, source, "commit", "-m", "main change")
			runGit(t, source, "push", "origin", "main")

			result, err := preparer.PrepareMerge(context.Background(), info, issue, MergePrepareOptions{LandingMode: tt.mode, ValidateHead: tt.validate, ValidationCommand: tt.command, ExpectedRemoteHead: published})
			if tt.dirtySubmodule {
				remoteHead := strings.Fields(runGit(t, source, "ls-remote", "origin", "refs/heads/"+info.Branch))[0]
				if !errors.Is(err, ErrMergeResolutionInvalid) || result.Validated || remoteHead != published {
					t.Fatalf("dirty submodule: result=%+v err=%v published=%s, want rejection and %s", result, err, remoteHead, published)
				}
				return
			}
			if err != nil {
				t.Fatalf("PrepareMerge() error = %v", err)
			}
			if result.Status != tt.wantStatus || result.Validated != tt.wantValidated {
				t.Fatalf("PrepareMerge() = status %q validated %v, want %q %v (%s)", result.Status, result.Validated, tt.wantStatus, tt.wantValidated, result.Message)
			}
			local := strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD"))
			remoteHead := strings.Fields(runGit(t, source, "ls-remote", "origin", "refs/heads/"+info.Branch))[0]
			if tt.wantPublished {
				if remoteHead != local || result.HeadSHA != local || local == published {
					t.Fatalf("published head: remote %s, local %s, result %s, before %s", remoteHead, local, result.HeadSHA, published)
				}
				return
			}
			if local != published || remoteHead != published || result.HeadSHA != "" {
				t.Fatalf("a failed gate must leave the published head: local %s, remote %s, result %q, want %s", local, remoteHead, result.HeadSHA, published)
			}
			if !strings.Contains(result.Message, "configured gate failed") {
				t.Fatalf("conflict message = %q", result.Message)
			}
		})
	}
}

func TestPrepareWorkerScratchIsOutsideWorkspace(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		workspace func(t *testing.T) string
	}{
		{name: "plain directory", workspace: func(t *testing.T) string { return t.TempDir() }},
		{name: "git repository", workspace: initSourceRepo},
		{name: "legacy scratch present", workspace: func(t *testing.T) string {
			path := t.TempDir()
			if err := os.MkdirAll(filepath.Join(path, filepath.FromSlash(workerScratchRelativePath), "attempt-legacy"), 0o700); err != nil {
				t.Fatal(err)
			}
			return path
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			workspacePath := tt.workspace(t)
			scratchPath, err := PrepareWorkerScratch(t.Context(), workspacePath)
			if err != nil {
				t.Fatalf("PrepareWorkerScratch() error = %v", err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(WorkerScratchRoot(workspacePath)) })
			canonicalWorkspace := mustCanonicalExistingPath(t, workspacePath)
			if pathWithin(canonicalWorkspace, scratchPath) {
				t.Fatalf("scratch path %q is inside workspace %q", scratchPath, canonicalWorkspace)
			}
			if !pathWithin(workerScratchBase(), scratchPath) {
				t.Fatalf("scratch path %q is outside the OS temp scratch base %q", scratchPath, workerScratchBase())
			}
			if filepath.Dir(scratchPath) != WorkerScratchRoot(workspacePath) || !strings.HasPrefix(filepath.Base(scratchPath), "attempt-") {
				t.Fatalf("scratch path %q is not an attempt of %q", scratchPath, WorkerScratchRoot(workspacePath))
			}
			info, err := os.Stat(scratchPath)
			if err != nil || !info.IsDir() {
				t.Fatalf("scratch stat = %v, %v", info, err)
			}
			if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
				t.Fatalf("scratch mode = %v, want 0700", info.Mode().Perm())
			}
			if err := CleanupWorkerScratch(t.Context(), workspacePath, scratchPath); err != nil {
				t.Fatalf("CleanupWorkerScratch() error = %v", err)
			}
			if _, err := os.Stat(scratchPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("scratch remains after cleanup: %v", err)
			}
		})
	}
}

func TestPrepareWorkerScratchIgnoresAnotherAccountsScratchBase(t *testing.T) {
	tempRoot := t.TempDir()
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, tempRoot)
	}
	if err := os.Mkdir(filepath.Join(tempRoot, workerScratchBaseName), 0o500); err != nil {
		t.Fatal(err)
	}
	workspacePath := t.TempDir()
	scratchPath, err := PrepareWorkerScratch(t.Context(), workspacePath)
	if err != nil {
		t.Fatalf("PrepareWorkerScratch() error = %v, want scratch outside the shared base another account owns", err)
	}
	if err := CleanupWorkerScratch(t.Context(), workspacePath, scratchPath); err != nil {
		t.Fatalf("CleanupWorkerScratch() error = %v", err)
	}
}

func TestWorkerScratchRootSeparatesWorkspaces(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	tests := []struct {
		name  string
		left  string
		right string
		same  bool
	}{
		{name: "same workspace", left: filepath.Join(parent, "a"), right: filepath.Join(parent, "a") + string(filepath.Separator), same: true},
		{name: "sibling workspaces", left: filepath.Join(parent, "a"), right: filepath.Join(parent, "b")},
		{name: "same name different roots", left: filepath.Join(parent, "one", "a"), right: filepath.Join(parent, "two", "a")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			left, right := WorkerScratchRoot(tt.left), WorkerScratchRoot(tt.right)
			if (left == right) != tt.same {
				t.Fatalf("WorkerScratchRoot(%q) = %q, WorkerScratchRoot(%q) = %q, want same %v", tt.left, left, tt.right, right, tt.same)
			}
			for _, root := range []string{left, right} {
				if pathWithin(parent, root) {
					t.Fatalf("scratch root %q is inside the workspace tree %q", root, parent)
				}
			}
		})
	}
}

func TestCleanupOwnedPathRemovesExternalWorkerScratch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		removeWorkspace  bool
		otherWorkspace   bool
		shared           bool
		wantErr          bool
		wantScratchGone  bool
		wantParentExists bool
	}{
		{name: "workspace present", wantScratchGone: true, wantParentExists: true},
		{name: "shared base scratch", shared: true, wantScratchGone: true, wantParentExists: true},
		{name: "shared base scratch with workspace removed", shared: true, removeWorkspace: true, wantScratchGone: true, wantParentExists: true},
		{name: "workspace removed", removeWorkspace: true, wantScratchGone: true, wantParentExists: true},
		{name: "other workspace scratch", otherWorkspace: true, wantErr: true, wantParentExists: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			parent := t.TempDir()
			t.Cleanup(func() { _ = os.RemoveAll(workerScratchGroup(parent)) })
			workspacePath := filepath.Join(parent, "workspace")
			otherPath := filepath.Join(parent, "other")
			for _, path := range []string{workspacePath, otherPath} {
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.RemoveAll(WorkerScratchRoot(path)) })
			}
			owner := workspacePath
			if tt.otherWorkspace {
				owner = otherPath
			}
			scratchPath, err := PrepareWorkerScratch(t.Context(), owner)
			if err != nil {
				t.Fatal(err)
			}
			if tt.shared {
				group := workerScratchGroupIn(sharedWorkerScratchBase(), bestEffortCanonicalPath(parent))
				t.Cleanup(func() { _ = os.RemoveAll(group) })
				scratchPath = filepath.Join(group, "workspace", "attempt-test")
				if err := ensurePrivateDirectories(sharedWorkerScratchBase(), scratchPath); err != nil {
					t.Fatal(err)
				}
			}
			if tt.removeWorkspace {
				if err := os.RemoveAll(workspacePath); err != nil {
					t.Fatal(err)
				}
			}
			err = CleanupOwnedPath(t.Context(), workspacePath, scratchPath)
			if (err != nil) != tt.wantErr {
				t.Fatalf("CleanupOwnedPath() error = %v, want error %v", err, tt.wantErr)
			}
			if _, err := os.Stat(scratchPath); errors.Is(err, os.ErrNotExist) != tt.wantScratchGone {
				t.Fatalf("scratch removed = %v, want %v", err, tt.wantScratchGone)
			}
			if _, err := os.Stat(filepath.Dir(scratchPath)); (err == nil) != tt.wantParentExists {
				t.Fatalf("scratch parent exists = %v, want %v", err, tt.wantParentExists)
			}
		})
	}
}

func TestRemoveWorkerScratchRootKeepsSharedGroup(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		sibling bool
	}{
		{name: "only workspace"},
		{name: "sibling scratch remains", sibling: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			parent := t.TempDir()
			workspacePath := filepath.Join(parent, "workspace")
			siblingPath := filepath.Join(parent, "sibling")
			t.Cleanup(func() { _ = os.RemoveAll(workerScratchGroup(parent)) })
			paths := []string{workspacePath}
			if tt.sibling {
				paths = append(paths, siblingPath)
			}
			for _, path := range paths {
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
				scratch, err := PrepareWorkerScratch(t.Context(), path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(scratch, "retained"), []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := RemoveWorkerScratchRoot(workspacePath); err != nil {
				t.Fatalf("RemoveWorkerScratchRoot() error = %v", err)
			}
			if _, err := os.Stat(WorkerScratchRoot(workspacePath)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("scratch root remains: %v", err)
			}
			if info, err := os.Stat(workerScratchGroup(parent)); err != nil || !info.IsDir() {
				t.Fatalf("shared scratch group stat = %v, %v", info, err)
			}
			if tt.sibling {
				if entries, err := os.ReadDir(WorkerScratchRoot(siblingPath)); err != nil || len(entries) != 1 {
					t.Fatalf("sibling attempts = %v, %v", entries, err)
				}
			}
		})
	}
}

func TestPrepareWorkerScratchToleratesConcurrentSiblingCleanup(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		sameWorkspace bool
		removeRoot    bool
	}{
		{name: "sibling attempts"},
		{name: "same workspace attempts", sameWorkspace: true},
		{name: "sibling workspace roots", removeRoot: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			parent := t.TempDir()
			t.Cleanup(func() { _ = os.RemoveAll(workerScratchGroup(parent)) })
			var wg sync.WaitGroup
			errs := make(chan error, 8)
			for i := range 8 {
				name := strconv.Itoa(i)
				if tt.sameWorkspace {
					name = "workspace"
				}
				workspacePath := filepath.Join(parent, name)
				if err := os.MkdirAll(workspacePath, 0o700); err != nil {
					t.Fatal(err)
				}
				wg.Go(func() {
					for range 50 {
						scratch, err := PrepareWorkerScratch(t.Context(), workspacePath)
						if err == nil {
							if tt.removeRoot {
								err = RemoveWorkerScratchRoot(workspacePath)
							} else {
								err = CleanupWorkerScratch(t.Context(), workspacePath, scratch)
							}
						}
						if err != nil {
							errs <- err
							return
						}
					}
				})
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				t.Errorf("concurrent scratch lifecycle: %v", err)
			}
		})
	}
}

func TestWorkerArtifactCleanupRootScratchBases(t *testing.T) {
	t.Parallel()
	workspacePath := filepath.Join(bestEffortCanonicalPath(t.TempDir()), "workspace")
	shared := filepath.Join(workerScratchGroupIn(sharedWorkerScratchBase(), filepath.Dir(workspacePath)), "workspace")
	for _, test := range []struct {
		name, parent string
		refused      bool
	}{
		{name: "per-user base", parent: WorkerScratchRoot(workspacePath)},
		{name: "base shared by an earlier runner", parent: shared},
		{name: "unrelated temporary directory", parent: filepath.Join(bestEffortCanonicalPath(os.TempDir()), "unrelated"), refused: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			root, err := WorkerArtifactCleanupRoot(workspacePath, filepath.Join(test.parent, "attempt-test"))
			if test.refused {
				if err == nil {
					t.Fatalf("cleanup root = %q, want refusal", root)
				}
				return
			}
			if err != nil || root != test.parent {
				t.Fatalf("cleanup root = %q, %v; want %q", root, err, test.parent)
			}
		})
	}
}

func TestSourceOperationLockSerializesSharedCommonDir(t *testing.T) {
	t.Parallel()
	fixture := newLandingFixture(t)
	other, err := NewLocalGit(LocalGitOptions{Root: filepath.Join(t.TempDir(), "independent"), SourceRoot: fixture.info.Path, AutoBranch: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	release, err := fixture.backend.acquireSourceOperation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	common, err := gitCommonDir(ctx, other.sourceRoot)
	if err != nil {
		release()
		t.Fatal(err)
	}
	shared := sourceOperationLockFor(common)
	if sharedRelease, acquired := shared.TryAcquire(); acquired {
		sharedRelease()
		release()
		t.Fatal("independent workspace does not share the held source mutation lock")
	}
	mutationStarted, mutationDone := make(chan struct{}), make(chan error, 1)
	const mutationRef = "refs/heads/independent-mutation"
	go func() {
		close(mutationStarted)
		release, err := other.acquireSourceOperation(ctx)
		if err != nil {
			mutationDone <- err
			return
		}
		defer release()
		_, err = runGitAt(ctx, fixture.info.Path, "update-ref", mutationRef, fixture.head)
		mutationDone <- err
	}()
	<-mutationStarted
	before, beforeErr := runGitAt(ctx, fixture.info.Path, "for-each-ref", "--format=%(objectname)", mutationRef)
	release()
	if err := <-mutationDone; err != nil {
		t.Fatal(err)
	}
	if beforeErr != nil || strings.TrimSpace(before) != "" {
		t.Fatalf("shared ref mutated while production lock was held: %s, %v", before, beforeErr)
	}
	if got := strings.TrimSpace(runGit(t, fixture.info.Path, "rev-parse", mutationRef)); got != fixture.head {
		t.Fatalf("shared ref mutation did not finish after release: %s", got)
	}
	t.Run("cleanup landing waits for shared source lock", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newLandingFixture(t)
			issue := f.issue
			options := LandOptions{HeadSHA: f.head, Method: "squash"}
			issue.RetainedLanding, issue.Landing = true, &options
			landed, err := f.backend.LandChange(t.Context(), f.info, issue, options)
			if err != nil || landed.MergeSHA == "" || f.remoteMain(t) != landed.MergeSHA {
				t.Fatalf("landing was not verified on the target: %+v, %v", landed, err)
			}
			issue.Terminal, issue.LandedHeadSHA = true, f.head
			peerSource := filepath.Join(testenv.TempDir(t), "peer")
			runGit(t, f.source, "worktree", "add", "--detach", peerSource, "main")
			peer, err := NewLocalGit(LocalGitOptions{Root: testenv.TempDir(t), SourceRoot: peerSource})
			if err != nil {
				t.Fatal(err)
			}
			release, err := peer.acquireSourceOperation(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if release != nil {
					release()
				}
			}()
			branchRef := "refs/heads/" + f.info.Branch
			before := runGit(t, f.source, "worktree", "list", "--porcelain")
			done := make(chan error, 1)
			go func() { done <- f.backend.CleanupLanding(t.Context(), f.info, issue) }()
			synctest.Wait()
			select {
			case err := <-done:
				t.Fatalf("cleanup returned while the shared source lock was held: %v", err)
			default:
			}
			if strings.TrimSpace(runGit(t, f.source, "rev-parse", branchRef)) != f.head ||
				runGit(t, f.source, "worktree", "list", "--porcelain") != before {
				t.Fatal("cleanup changed the branch or worktree registration while the source lock was held")
			}
			release()
			release = nil
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(f.info.Path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("cleanup did not retire the worktree after unlock: %v", err)
			}
		})
	})
}

func TestRemoveReleasedScratchWithRetry(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		removeErrs  []error
		reclaimErr  error
		waitErr     error
		wantErr     error
		wantCalls   int
		wantReclaim int
		wantWaits   int
	}{
		{
			name:       "retries ENOTEMPTY until removed",
			removeErrs: []error{syscall.ENOTEMPTY, syscall.ENOTEMPTY, nil},
			wantCalls:  3,
			wantWaits:  2,
		},
		{
			name:       "treats ErrNotExist after EBUSY as removed",
			removeErrs: []error{syscall.EBUSY, os.ErrNotExist},
			wantCalls:  2,
			wantWaits:  1,
		},
		{
			name:       "returns ENOTEMPTY when attempts exhausted",
			removeErrs: []error{syscall.ENOTEMPTY},
			wantErr:    syscall.ENOTEMPTY,
			wantCalls:  releasedScratchRemoveAttempts,
			wantWaits:  releasedScratchRemoveAttempts - 1,
		},
		{
			name:       "canceled wait preserves primary ENOTEMPTY",
			removeErrs: []error{syscall.ENOTEMPTY, nil},
			waitErr:    context.Canceled,
			wantErr:    syscall.ENOTEMPTY,
			wantCalls:  1,
			wantWaits:  1,
		},
		{
			name:        "reclaims once on permission error then retries ENOTEMPTY",
			removeErrs:  []error{os.ErrPermission, syscall.ENOTEMPTY, nil},
			wantCalls:   3,
			wantReclaim: 1,
			wantWaits:   1,
		},
		{
			name:       "does not retry non-transient error",
			removeErrs: []error{syscall.EIO},
			wantErr:    syscall.EIO,
			wantCalls:  1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			calls := 0
			reclaims := 0
			waits := 0
			err := removeReleasedScratchWithRetry(
				t.Context(),
				func() error {
					idx := min(calls, len(tc.removeErrs)-1)
					calls++
					return tc.removeErrs[idx]
				},
				func(error) error {
					reclaims++
					return tc.reclaimErr
				},
				func(context.Context, time.Duration) error {
					waits++
					return tc.waitErr
				},
			)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("removeReleasedScratchWithRetry() error = %v, want %v", err, tc.wantErr)
			}
			if calls != tc.wantCalls {
				t.Fatalf("remove calls = %d, want %d", calls, tc.wantCalls)
			}
			if reclaims != tc.wantReclaim {
				t.Fatalf("reclaim calls = %d, want %d", reclaims, tc.wantReclaim)
			}
			if waits != tc.wantWaits {
				t.Fatalf("wait calls = %d, want %d", waits, tc.wantWaits)
			}
		})
	}
}
