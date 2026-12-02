package landing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/connector/github"
	"github.com/digitaldrywood/detent/internal/forgeavailability"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/hookproc"
	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
)

func TestClassifyLandingPush(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		out  string
		want string
	}{
		{name: "github protected branch", out: "remote: error: GH006: Protected branch update failed for refs/heads/develop.", want: LandRefusalProtected},
		{name: "github required checks rule", out: "remote: error: GH013: Repository rule violations: 3 of 3 required status checks are expected", want: LandRefusalProtected},
		{name: "hook declined", out: "! [remote rejected] main -> main (pre-receive hook declined)", want: LandRefusalProtected},
		{name: "base moved", out: "! [rejected] main -> main (fetch first)", want: LandRefusalBaseMoved},
		{name: "stale lease", out: "! [rejected] main -> main (stale info)", want: LandRefusalBaseMoved},
		{name: "unknown", out: "fatal: unable to access 'https://example.test/': Could not resolve host", want: ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			command := &gitexec.CommandError{Command: "git", Args: []string{"push"}, ExitCode: 1, Output: test.out}
			err := classifyLandingPush(command, "main")
			var refusal *LandRefusal
			if errors.As(err, &refusal) != (test.want != "") || refusal != nil && refusal.Kind != test.want {
				t.Fatalf("classifyLandingPush(%q) = %v, want kind %q", test.out, err, test.want)
			}
			if test.want == LandRefusalProtected && refusal.TargetBranch != "main" {
				t.Fatalf("protected refusal lost push target: %#v", refusal)
			}
			var recorded *gitexec.CommandError
			if !errors.As(err, &recorded) || recorded != command {
				t.Fatal("landing push classification discarded command diagnostics")
			}
		})
	}
}

func TestLandingIncorporationRejectsForgedObjects(t *testing.T) {
	t.Parallel()
	source := gitfixture.SourceRepo(t)
	base := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
	gitfixture.Git(t, source, "checkout", "-b", "feature")
	gitfixture.WriteFile(t, source, "feature.txt", "feature\n")
	gitfixture.Git(t, source, "add", "feature.txt")
	gitfixture.Git(t, source, "commit", "-m", "Add feature")
	head := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
	gitfixture.Git(t, source, "checkout", "main")
	gitfixture.Git(t, source, "merge", "--squash", head)
	gitfixture.Git(t, source, "commit", "-m", "Incorporate source")
	target := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
	proof, err := incorporatedSourceDelta(t.Context(), source, base, target, head)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(LandResult{Incorporation: proof})
	if err != nil {
		t.Fatal(err)
	}
	var transported LandResult
	if err := json.Unmarshal(encoded, &transported); err != nil {
		t.Fatal(err)
	}
	if transported.Incorporation == nil || len(transported.Incorporation.Objects) == 0 {
		t.Fatal("landing transport lost incorporation objects")
	}
	proof = transported.Incorporation

	for _, test := range []string{"valid", "forged equal trees", "wrong target commit", "unincorporated target", "corrupt pack", "missing pack"} {
		t.Run(test, func(t *testing.T) {
			candidate := *proof
			pack := proof.Objects
			switch test {
			case "forged equal trees":
				candidate.TargetTreeSHA, candidate.MergeTreeSHA = strings.Repeat("a", 40), strings.Repeat("a", 40)
			case "wrong target commit":
				candidate.TargetHeadSHA = strings.Repeat("e", 40)
			case "unincorporated target":
				candidate.TargetHeadSHA = base
				candidate.TargetTreeSHA = strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", base+"^{tree}"))
				candidate.MergeTreeSHA = candidate.TargetTreeSHA
			case "corrupt pack":
				pack = append([]byte(nil), pack...)
				pack[len(pack)-1] ^= 1
			case "missing pack":
				pack = nil
			}
			if err := VerifyLandingIncorporation(t.Context(), candidate, pack); (err == nil) != (test == "valid") {
				t.Fatalf("verification error = %v", err)
			}
		})
	}
}

func TestLandingMergeResolutionRejectsDifferentPatch(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		resolved string
	}{
		{name: "dropped hunk", resolved: "changed\nkeep\nbase\n"},
		{name: "same count different content", resolved: "changed\nkeep\nother\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			source := gitfixture.SourceRepo(t)
			write := func(content string) {
				if err := os.WriteFile(filepath.Join(source, "file.txt"), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write("base\nkeep\nbase\n")
			gitfixture.Git(t, source, "add", "file.txt")
			gitfixture.Git(t, source, "commit", "-m", "seed")
			base := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
			write("changed\nkeep\nvalue\n")
			gitfixture.Git(t, source, "commit", "-am", "reviewed")
			reviewed := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
			gitfixture.Git(t, source, "reset", "--hard", base)
			write(test.resolved)
			gitfixture.Git(t, source, "commit", "-am", "resolved")
			resolved := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
			same, err := sameLandingDiff(t.Context(), source, reviewed, resolved, base)
			if err != nil {
				t.Fatal(err)
			}
			if same {
				t.Fatal("different source reused the original review")
			}
		})
	}
}

func TestLandingResolutionScopeRejectsNonconflictingChanges(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		conflicts []string
		mut       func(t *testing.T, source string)
		allow     bool
	}{
		{
			name:      "conflicted file edit allowed",
			conflicts: []string{"gen.go"},
			allow:     true,
			mut: func(t *testing.T, source string) {
				if err := os.WriteFile(filepath.Join(source, "gen.go"), []byte("package example\nvar V = 2\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				gitfixture.Git(t, source, "add", "gen.go")
			},
		},
		{
			name: "nonconflicting content change rejected",
			mut: func(t *testing.T, source string) {
				if err := os.WriteFile(filepath.Join(source, "gen.go"), []byte("package example\nvar V = 2\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				gitfixture.Git(t, source, "add", "gen.go")
			},
		},
		{
			name: "mode change rejected",
			mut: func(t *testing.T, source string) {
				gitfixture.Git(t, source, "update-index", "--chmod=+x", "gen.go")
			},
		},
		{
			name: "deletion rejected",
			mut: func(t *testing.T, source string) {
				gitfixture.Git(t, source, "rm", "-f", "gen.go")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			source := gitfixture.SourceRepo(t)
			if err := os.WriteFile(filepath.Join(source, "gen.go"), []byte("package example\nvar V = 1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			gitfixture.Git(t, source, "add", "gen.go")
			before := gitfixture.Git(t, source, "ls-files", "--stage", "-z")
			tc.mut(t, source)
			after := gitfixture.Git(t, source, "ls-files", "--stage", "-z")
			if got := landingResolutionScope(before, after, tc.conflicts); got != tc.allow {
				t.Fatalf("landingResolutionScope() = %v, want %v", got, tc.allow)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestGitHubLandingAPIEndpointOwnership(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, method, path string
	}{
		{"branch merge", "PUT", "repos/example/repo/branches/main/merge"},
		{"repository merge", "PUT", "repos/example/repo/merge"},
		{"read merge", "GET", "repos/example/repo/pulls/7/merge"},
		{"create merge", "POST", "repos/example/repo/pulls/7/merge"},
		{"zero pull number", "PUT", "repos/example/repo/pulls/0/merge"},
		{"negative pull number", "PUT", "repos/example/repo/pulls/-7/merge"},
		{"nonnumeric pull number", "PUT", "repos/example/repo/pulls/main/merge"},
		{"noncanonical pull number", "PUT", "repos/example/repo/pulls/007/merge"},
		{"missing owner", "PUT", "repos//repo/pulls/7/merge"},
		{"missing repository", "PUT", "repos/example//pulls/7/merge"},
		{"wrong resource", "PUT", "repos/example/repo/issues/7/merge"},
		{"extra path component", "PUT", "repos/example/repo/pulls/7/extra/merge"},
		{"query suffix", "PUT", "repos/example/repo/pulls/7/merge?operation=merge"},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, response := range []struct {
				status int
				body   string
			}{
				{http.StatusConflict, `{"message":"Head branch was modified"}`},
				{http.StatusMethodNotAllowed, `{"message":"Base branch was modified. Review and try the merge again."}`},
				{http.StatusMethodNotAllowed, `{"message":"Head branch is out of date. Review and try the merge again."}`},
				{http.StatusMethodNotAllowed, `{"message":"Pull Request has merge conflicts"}`},
			} {
				client, err := github.NewClient(github.ClientConfig{
					TokenSource: github.StaticTokenSource(test.name),
					HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
						return &http.Response{StatusCode: response.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(response.body))}, nil
					})},
				})
				if err != nil {
					t.Fatal(err)
				}
				var result githubLandingMerge
				err = githubLandingAPI(t.Context(), client, &result, test.method, test.path)
				var refusal *LandRefusal
				var status *github.StatusError
				if response.status == http.StatusMethodNotAllowed {
					if !errors.As(err, &refusal) || refusal.Kind != LandRefusalProtected || errors.Is(err, connector.ErrPullRequestBaseOutOfDate) || errors.Is(err, forgeavailability.ErrUnavailable) {
						t.Fatalf("unrelated 405 supplied base-race authority: %v", err)
					}
				} else if err == nil || errors.As(err, &refusal) || !errors.As(err, &status) || status.StatusCode != http.StatusConflict || !errors.Is(err, github.ErrUnexpectedStatus) || result.Merged || result.SHA != "" {
					t.Fatalf("unrelated operation = %#v, %v", result, err)
				}
			}
		})
	}
}

func newTestRemovalHost(root, source string, logger *slog.Logger) *Host {
	return &Host{
		Root:       root,
		SourceRoot: source,
		Logger:     logger,
		Uses:       &hookproc.Registry{},
		RunGit: func(ctx context.Context, args ...string) (string, error) {
			return gitexec.Run(ctx, source, args...)
		},
		IsGitWorkspace: func(ctx context.Context, path string) bool {
			_, err := gitexec.Run(ctx, path, "rev-parse", "--git-dir")
			return err == nil
		},
		IsSourceWorktree: func(ctx context.Context, path string) bool {
			got, err := gitCommonDir(ctx, path)
			if err != nil {
				return false
			}
			want, err := gitCommonDir(ctx, source)
			return err == nil && got == want
		},
		RemoveWorkspacePath: func(_ string, path string) error {
			return os.RemoveAll(path)
		},
	}
}

func TestLandingRemovalFailure(t *testing.T) {
	testLandingRemovalFailure(t, []string{"locked"})
}

func testLandingRemovalFailure(t *testing.T, modes []string) {
	t.Helper()
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			source := gitfixture.SourceRepo(t)
			if resolved, err := filepath.EvalSymlinks(source); err == nil {
				source = resolved
			}
			root := t.TempDir()
			if resolved, err := filepath.EvalSymlinks(root); err == nil {
				root = resolved
			}
			head := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
			path := filepath.Join(root, ".detent", "landing", head, "DD-LAND")
			gitfixture.Git(t, source, "worktree", "add", "--detach", path, head)
			var logs bytes.Buffer
			host := newTestRemovalHost(root, source, slog.New(slog.NewTextHandler(&logs, nil)))
			if mode == "locked" {
				gitfixture.Git(t, source, "worktree", "lock", path)
			} else {
				realGit, err := exec.LookPath("git")
				if err != nil {
					t.Fatal(err)
				}
				wrapper := t.TempDir()
				quoted := "'" + strings.ReplaceAll(realGit, "'", "'\"'\"'") + "'"
				script := "#!/bin/sh\nif [ \"$3\" = worktree ] && [ \"$4\" = remove ]; then exit 23; fi\nexec " + quoted + " \"$@\"\n"
				if err := os.WriteFile(filepath.Join(wrapper, "git"), []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", wrapper+string(os.PathListSeparator)+os.Getenv("PATH"))
			}
			err := host.RemoveLandingWorktree(t.Context(), source, path)
			if mode == "locked" {
				if err == nil {
					t.Fatal("locked worktree removed")
				}
				if _, err := os.Stat(path); err != nil {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("landing directory remains: %v", err)
			}
			if listed := gitfixture.Git(t, source, "worktree", "list", "--porcelain"); strings.Contains(listed, filepath.ToSlash(path)) {
				t.Fatalf("landing registration remains:\n%s", listed)
			}
			if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "landing worktree not removed by git") {
				t.Fatalf("removal failure warning missing: %s", &logs)
			}
		})
	}
}
