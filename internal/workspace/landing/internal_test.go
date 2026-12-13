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
		{name: "github protected branch", out: "remote: error: GH006: Protected branch update failed for refs/heads/develop.", want: LandRefusalHook},
		{name: "github required checks rule", out: "remote: error: GH013: Repository rule violations: 3 of 3 required status checks are expected", want: LandRefusalChecksPending},
		{name: "hook declined", out: "! [remote rejected] main -> main (pre-receive hook declined)", want: LandRefusalHook},
		{name: "required check failed", out: "required status check failed", want: LandRefusalChecksFailed},
		{name: "direct delivery policy", out: "GH013: Changes must be made through a pull request.", want: LandRefusalProtected},
		{name: "instance authentication", out: "Permission denied (publickey)"},
		{name: "base moved", out: "! [rejected] main -> main (fetch first)", want: LandRefusalBaseMoved},
		{name: "stale lease", out: "! [rejected] main -> main (stale info)", want: LandRefusalBaseMoved},
		{name: "ref lock race", out: "remote: error: cannot lock ref 'refs/heads/main': is at bbbbbbbb but expected aaaaaaaa\n! [remote rejected] cccccccc -> main (failed to update ref)", want: LandRefusalBaseMoved},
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
			if refusal != nil && (refusal.TargetBranch != "main" || !strings.Contains(refusal.Reason, test.out)) {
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
	if testing.Short() {
		t.Skip("skipping Git subprocess integration test in -short mode")
	}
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
	testLandingRemovalFailure(t, []string{"locked", "locked after registration check"})
}

func testLandingRemovalFailure(t *testing.T, modes []string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping Git subprocess integration test in -short mode")
	}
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
			switch mode {
			case "locked":
				gitfixture.Git(t, source, "worktree", "lock", path)
			case "locked after registration check":
				baseRunGit := host.RunGit
				locked := false
				host.RunGit = func(ctx context.Context, args ...string) (string, error) {
					out, err := baseRunGit(ctx, args...)
					if err == nil && !locked && len(args) >= 2 && args[0] == "worktree" && args[1] == "list" {
						locked = true
						gitfixture.Git(t, source, "worktree", "lock", path)
					}
					return out, err
				}
			default:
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
			if mode == "locked" || mode == "locked after registration check" {
				if err == nil {
					t.Fatal("locked worktree removed")
				}
				if _, err := os.Stat(path); err != nil {
					t.Fatalf("locked worktree checkout was deleted: %v", err)
				}
				if listed := gitfixture.Git(t, source, "worktree", "list", "--porcelain"); !strings.Contains(listed, filepath.ToSlash(path)) {
					t.Fatalf("locked worktree registration was removed:\n%s", listed)
				}
				if mode == "locked after registration check" {
					if !strings.Contains(err.Error(), "locked") {
						t.Fatalf("expected locked error, got %v", err)
					}
					if !strings.Contains(logs.String(), "landing worktree not removed by git") {
						t.Fatalf("expected git removal failure log, got %s", &logs)
					}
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
