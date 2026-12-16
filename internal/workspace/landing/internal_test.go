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
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/connector/github"
	"github.com/digitaldrywood/detent/internal/forgeavailability"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/hookproc"
	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
	"github.com/digitaldrywood/detent/internal/workspace/internal/model"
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
			err := VerifyLandingIncorporation(t.Context(), candidate, pack)
			if (err == nil) != (test == "valid") {
				t.Fatalf("verification error = %v", err)
			}
			if test != "valid" && !errors.Is(err, ErrInvalidIncorporation) {
				t.Fatalf("forged incorporation error = %v, want %v", err, ErrInvalidIncorporation)
			}
		})
	}
}

func TestVerifyLandingIncorporationErrorClassification(t *testing.T) {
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

	noopInit := func(context.Context, string, ...string) error { return nil }
	for _, tt := range []struct {
		name          string
		callerTimeout time.Duration
		cancelAfter   time.Duration
		gitDelay      time.Duration
		initErr       error
		indexPackErr  error
		revParseTree  string
		mergeTreeErr  error
		wantErr       error
		wantInvalid   bool
	}{
		{
			name:          "slow valid beyond 15s succeeds within request deadline",
			callerTimeout: 30 * time.Second,
			gitDelay:      20 * time.Second,
			revParseTree:  proof.TargetTreeSHA,
		},
		{
			name:          "deadline exceeded is not invalid incorporation",
			callerTimeout: 10 * time.Second,
			gitDelay:      20 * time.Second,
			revParseTree:  proof.TargetTreeSHA,
			wantErr:       context.DeadlineExceeded,
		},
		{
			name:          "canceled context is not invalid incorporation",
			callerTimeout: 30 * time.Second,
			cancelAfter:   5 * time.Second,
			gitDelay:      20 * time.Second,
			revParseTree:  proof.TargetTreeSHA,
			wantErr:       context.Canceled,
		},
		{
			name:          "init scratch failure is not invalid incorporation",
			callerTimeout: 30 * time.Second,
			initErr:       os.ErrPermission,
			wantErr:       os.ErrPermission,
		},
		{
			name:          "missing git binary is not invalid incorporation",
			callerTimeout: 30 * time.Second,
			indexPackErr:  exec.ErrNotFound,
			wantErr:       exec.ErrNotFound,
		},
		{
			name:          "disk exhaustion exit 128 is not invalid incorporation",
			callerTimeout: 30 * time.Second,
			indexPackErr:  &gitexec.CommandError{Command: "git", Args: []string{"index-pack"}, ExitCode: 128, Output: "fatal: unable to create temporary file: No space left on device\n", Err: errors.New("exit status 128")},
		},
		{
			name:          "permission failure exit 128 is not invalid incorporation",
			callerTimeout: 30 * time.Second,
			indexPackErr:  &gitexec.CommandError{Command: "git", Args: []string{"index-pack"}, ExitCode: 128, Output: "fatal: insufficient permission for adding an object to repository database\n", Err: errors.New("exit status 128")},
		},
		{
			name:          "index-pack object rejection is invalid incorporation",
			callerTimeout: 30 * time.Second,
			indexPackErr:  &gitexec.CommandError{Command: "git", Args: []string{"index-pack"}, ExitCode: 128, Output: "fatal: pack is corrupted (SHA1 mismatch)\n", Err: errors.New("exit status 128")},
			wantInvalid:   true,
		},
		{
			name:          "mismatched target tree is invalid incorporation",
			callerTimeout: 30 * time.Second,
			revParseTree:  strings.Repeat("b", 40),
			wantInvalid:   true,
		},
		{
			name:          "merge-tree exit rejection is invalid incorporation",
			callerTimeout: 30 * time.Second,
			revParseTree:  proof.TargetTreeSHA,
			mergeTreeErr:  &gitexec.CommandError{Command: "git", Args: []string{"merge-tree"}, ExitCode: 1, Err: errors.New("exit status 1")},
			wantInvalid:   true,
		},
		{
			name:          "merge-tree unable to read tree is invalid incorporation",
			callerTimeout: 30 * time.Second,
			revParseTree:  proof.TargetTreeSHA,
			mergeTreeErr:  &gitexec.CommandError{Command: "git", Args: []string{"merge-tree"}, ExitCode: 128, Output: "fatal: unable to read tree 1111111111111111111111111111111111111111\n", Err: errors.New("exit status 128")},
			wantInvalid:   true,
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
				gitFn := func(ctx context.Context, _ string, _ []byte, args ...string) (string, error) {
					if tt.gitDelay > 0 && slices.Contains(args, "index-pack") {
						select {
						case <-time.After(tt.gitDelay):
						case <-ctx.Done():
							return "", ctx.Err()
						}
					}
					switch {
					case slices.Contains(args, "index-pack"):
						return "", tt.indexPackErr
					case slices.Contains(args, "rev-parse"):
						return tt.revParseTree + "\n", nil
					case slices.Contains(args, "merge-tree"):
						if tt.mergeTreeErr != nil {
							return "", tt.mergeTreeErr
						}
						return proof.MergeTreeSHA + "\n", nil
					default:
						return "", nil
					}
				}
				err := verifyLandingIncorporation(ctx, *proof, proof.Objects, initFn, gitFn)
				if tt.wantErr == nil && !tt.wantInvalid && tt.indexPackErr == nil {
					if err != nil {
						t.Fatalf("verifyLandingIncorporation() unexpected error = %v", err)
					}
					return
				}
				if err == nil {
					t.Fatal("verifyLandingIncorporation() = nil, want error")
				}
				if errors.Is(err, ErrInvalidIncorporation) != tt.wantInvalid {
					t.Fatalf("errors.Is(%v, ErrInvalidIncorporation) = %t, want %t", err, errors.Is(err, ErrInvalidIncorporation), tt.wantInvalid)
				}
				if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
					t.Fatalf("verifyLandingIncorporation() error = %v, want %v", err, tt.wantErr)
				}
			})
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

func TestValidateLandingLazyBaseAttribution(t *testing.T) {
	t.Parallel()
	const headSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const baseSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	for _, tc := range []struct {
		name             string
		attributeFailure bool
		wantBaseCalls    int
	}{
		{name: "first occurrence landing failure skips RunBaseCommand", attributeFailure: false, wantBaseCalls: 0},
		{name: "repeated landing failure invokes RunBaseCommand", attributeFailure: true, wantBaseCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			baseCalls := 0
			attributed := false
			host := &Host{
				ValidationStageLanding: "landing",
				RunReviewCommand: func(context.Context, model.Info, string, string) (gate.CommandResult, error) {
					return gate.CommandResult{
						Command:  "make pr-gate",
						HeadSHA:  headSHA,
						ExitCode: 1,
						Output:   "FAIL TestLanding: broken",
					}, nil
				},
				RunBaseCommand: func(context.Context, model.Info, string, string, string) (gate.CommandResult, error) {
					baseCalls++
					return gate.CommandResult{
						Command:  "make pr-gate",
						HeadSHA:  baseSHA,
						ExitCode: 0,
					}, nil
				},
				AttributeCommandFailure: func(result *gate.CommandResult, base string, reproduction gate.CommandResult, err error) {
					attributed = true
					obs := gate.CommandObservation(reproduction)
					obs.Complete = obs.Complete && err == nil
					result.BaseReproduction = &obs
					gate.NormalizeCommandAttribution(base, result.HeadSHA, result)
				},
				NewValidationError: func(_ string, _ gate.CommandResult, err error) error {
					return err
				},
			}

			got, err := host.validateLanding(t.Context(), model.Info{Path: t.TempDir()}, Issue{}, "make pr-gate", headSHA, baseSHA, tc.attributeFailure)
			if err == nil {
				t.Fatal("validateLanding() error = nil, want non-nil")
			}
			if baseCalls != tc.wantBaseCalls {
				t.Fatalf("RunBaseCommand calls = %d, want %d", baseCalls, tc.wantBaseCalls)
			}
			if attributed != tc.attributeFailure {
				t.Fatalf("AttributeCommandFailure called = %t, want %t", attributed, tc.attributeFailure)
			}
			if got.Output != "FAIL TestLanding: broken" {
				t.Fatalf("result output = %q, want failure output", got.Output)
			}
		})
	}
}
