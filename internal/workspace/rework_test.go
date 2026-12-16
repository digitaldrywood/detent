package workspace

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/reworkdirty"
)

func TestResolveReworkTargetBasePreservesSSHTransport(t *testing.T) {
	for _, tc := range []struct {
		name               string
		originURL          string
		globalConfig       string
		emptyPubRepository bool
		wantProtectedErr   bool
		wantSSHSubstr      string
		forbidSSHSubstr    string
	}{
		{
			name:          "scp_ssh",
			originURL:     "git@github.com:example-org/example-repo.git",
			wantSSHSubstr: "github.com",
		},
		{
			name:          "git_plus_ssh",
			originURL:     "git+ssh://git@github.com/example-org/example-repo.git",
			wantSSHSubstr: "github.com",
		},
		{
			name:          "ssh_plus_git",
			originURL:     "ssh+git://git@github.com/example-org/example-repo.git",
			wantSSHSubstr: "github.com",
		},
		{
			name:            "global_insteadOf_rewrite",
			originURL:       "git@alias.example:wrong-org/wrong-repo.git",
			globalConfig:    "[url \"git@github.com:example-org/example-repo.git\"]\n\tinsteadOf = git@alias.example:wrong-org/wrong-repo.git\n",
			wantSSHSubstr:   "github.com",
			forbidSSHSubstr: "alias.example",
		},
		{
			name:             "overlapping_insteadOf_redirect_rejected",
			originURL:        "git@alias.example:wrong-org/wrong-repo.git",
			globalConfig:     "[url \"git@github.com:example-org/example-repo.git\"]\n\tinsteadOf = git@alias.example:wrong-org/wrong-repo.git\n[url \"git@mirror.invalid:other-org/other-repo.git\"]\n\tinsteadOf = git@github.com:example-org/example-repo.git\n",
			wantProtectedErr: true,
		},
		{
			name:               "empty_publication_repo_global_insteadOf",
			originURL:          "git@alias.example:wrong-org/wrong-repo.git",
			globalConfig:       "[url \"git@github.com:example-org/example-repo.git\"]\n\tinsteadOf = git@alias.example:wrong-org/wrong-repo.git\n",
			emptyPubRepository: true,
			wantSSHSubstr:      "github.com",
			forbidSSHSubstr:    "alias.example",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLandingFixture(t)
			upstream := strings.TrimSpace(runGit(t, f.remote, "rev-parse", "refs/heads/main"))

			fakeBin := t.TempDir()
			sshLog := filepath.Join(fakeBin, "ssh-args.log")
			sshScript := filepath.Join(fakeBin, "ssh")
			script := "#!/bin/sh\n" +
				"printf '%s\\n' \"$*\" >> " + sshLog + "\n" +
				"exec git-upload-pack " + f.remote + "\n"
			if err := os.WriteFile(sshScript, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
			if tc.globalConfig != "" {
				globalCfg := filepath.Join(t.TempDir(), "gitconfig")
				if err := os.WriteFile(globalCfg, []byte(tc.globalConfig), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
			}

			runGit(t, f.info.Path, "remote", "set-url", "origin", tc.originURL)
			issue := f.issue
			if tc.emptyPubRepository {
				issue.PublicationRepository = ""
			} else {
				issue.PublicationRepository = "https://github.com/example-org/example-repo.git"
			}

			got, _, err := f.backend.resolveReworkTargetBase(t.Context(), f.info.Path, issue, MergePrepareOptions{})
			if tc.wantProtectedErr {
				var refusal *LandRefusal
				if !errors.As(err, &refusal) || refusal.Kind != LandRefusalProtected {
					t.Fatalf("overlapping insteadOf err = %v, want LandRefusalProtected", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveReworkTargetBase() error = %v", err)
			}
			if got != upstream {
				t.Fatalf("resolveReworkTargetBase() = %q, want %q", got, upstream)
			}
			logged := readFile(t, sshLog)
			if !strings.Contains(logged, tc.wantSSHSubstr) {
				t.Fatalf("SSH args %q missing %q", logged, tc.wantSSHSubstr)
			}
			if tc.forbidSSHSubstr != "" && strings.Contains(logged, tc.forbidSSHSubstr) {
				t.Fatalf("SSH args %q leaked unrewritten remote %q", logged, tc.forbidSSHSubstr)
			}
		})
	}
}

func TestResolveReworkTargetBaseAuthenticatedHTTPSWithDotGit(t *testing.T) {
	f := newLandingFixture(t)
	upstream := strings.TrimSpace(runGit(t, f.remote, "rev-parse", "refs/heads/main"))

	const wantUser = "rework-user"
	const wantPass = "rework-secret"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != wantUser || pass != wantPass {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/org/repo.git/info/refs" && r.URL.Query().Get("service") == "git-upload-pack" {
			cmd := exec.CommandContext(r.Context(), "git", "upload-pack", "--stateless-rpc", "--advertise-refs", f.remote)
			out, err := cmd.Output()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			header := "# service=git-upload-pack\n"
			_, _ = fmt.Fprintf(w, "%04x%s0000", len(header)+4, header)
			_, _ = w.Write(out)
			return
		}
		if r.URL.Path == "/org/repo.git/git-upload-pack" {
			cmd := exec.CommandContext(r.Context(), "git", "upload-pack", "--stateless-rpc", f.remote)
			cmd.Stdin = r.Body
			out, err := cmd.Output()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
			_, _ = w.Write(out)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	cfgDir := t.TempDir()
	caPath := filepath.Join(cfgDir, "ca.pem")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	helperPath := filepath.Join(cfgDir, "cred-helper.sh")
	helperScript := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"get\" ]; then\n  printf 'username=%s\\npassword=%s\\n'\nfi\n", wantUser, wantPass)
	if err := os.WriteFile(helperPath, []byte(helperScript), 0o700); err != nil {
		t.Fatal(err)
	}
	globalCfg := filepath.Join(cfgDir, "gitconfig")
	cfgContent := fmt.Sprintf("[http]\n\tsslCAInfo = %s\n[credential]\n\thelper = %s\n", caPath, helperPath)
	if err := os.WriteFile(globalCfg, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)

	httpsRepo := srv.URL + "/org/repo.git"
	runGit(t, f.info.Path, "remote", "set-url", "origin", httpsRepo)
	issue := f.issue
	issue.PublicationRepository = httpsRepo

	got, _, err := f.backend.resolveReworkTargetBase(t.Context(), f.info.Path, issue, MergePrepareOptions{})
	if err != nil {
		t.Fatalf("resolveReworkTargetBase() with authenticated HTTPS .git URL error = %v", err)
	}
	if got != upstream {
		t.Fatalf("resolveReworkTargetBase() = %q, want %q", got, upstream)
	}
}

func TestResolveReworkTargetBaseConfiguredRelativeRemote(t *testing.T) {
	t.Parallel()
	f := newLandingFixture(t)
	upstream := strings.TrimSpace(runGit(t, f.remote, "rev-parse", "refs/heads/main"))

	relBase, err := filepath.Rel(f.info.Path, f.remote)
	if err != nil {
		t.Fatal(err)
	}
	unsuffixed := strings.TrimSuffix(relBase, ".git")
	if unsuffixed == relBase {
		bareDir := filepath.Join(filepath.Dir(f.remote), "upstream.git")
		runGit(t, filepath.Dir(f.remote), "clone", "--bare", f.remote, bareDir)
		f.remote = bareDir
		relBase, err = filepath.Rel(f.info.Path, bareDir)
		if err != nil {
			t.Fatal(err)
		}
		unsuffixed = strings.TrimSuffix(relBase, ".git")
	}
	runGit(t, f.info.Path, "remote", "set-url", "origin", unsuffixed)

	issue := f.issue
	issue.PublicationRepository = f.remote
	got, _, err := f.backend.resolveReworkTargetBase(t.Context(), f.info.Path, issue, MergePrepareOptions{})
	if err != nil {
		t.Fatalf("resolveReworkTargetBase() with configured relative remote %q error = %v", unsuffixed, err)
	}
	if got != upstream {
		t.Fatalf("resolveReworkTargetBase() = %q, want %q", got, upstream)
	}

	plainDir := filepath.Join(filepath.Dir(f.remote), strings.TrimSuffix(filepath.Base(f.remote), ".git"))
	if err := os.MkdirAll(filepath.Join(plainDir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	gotWithPlainDir, _, err := f.backend.resolveReworkTargetBase(t.Context(), f.info.Path, issue, MergePrepareOptions{})
	if err != nil {
		t.Fatalf("resolveReworkTargetBase() with plain directory beside %q error = %v", f.remote, err)
	}
	if gotWithPlainDir != upstream {
		t.Fatalf("resolveReworkTargetBase() with plain directory = %q, want %q", gotWithPlainDir, upstream)
	}

	if err := os.RemoveAll(plainDir); err != nil {
		t.Fatal(err)
	}
	runGit(t, f.source, "bundle", "create", plainDir, "HEAD")
	_, _, bundleErr := f.backend.resolveReworkTargetBase(t.Context(), f.info.Path, issue, MergePrepareOptions{})
	var refusal *LandRefusal
	if !errors.As(bundleErr, &refusal) || refusal.Kind != LandRefusalProtected {
		t.Fatalf("resolveReworkTargetBase() with bundle beside .git repo err = %v, want LandRefusalProtected", bundleErr)
	}
}

func TestFinalizeNativeWorkRejectsUnstagedEditDuringValidationWithoutCommitting(t *testing.T) {
	t.Parallel()
	f := newLandingFixture(t)
	headBefore := strings.TrimSpace(runGit(t, f.info.Path, "rev-parse", "HEAD"))
	writeCheckpointFile(t, f.info.Path, "feature.txt", "staged version\n")
	runGit(t, f.info.Path, "add", "feature.txt")

	calls := 0
	_, err := f.backend.FinalizeNativeWork(t.Context(), f.info, f.issue, func(context.Context) error {
		calls++
		if calls == 2 {
			writeCheckpointFile(t, f.info.Path, "feature.txt", "unstaged edit during validation\n")
		}
		return nil
	})
	var incomplete *SourceFinalizationIncomplete
	if !errors.As(err, &incomplete) || incomplete.Status != MergePrepareStatusDirty {
		t.Fatalf("FinalizeNativeWork() err = %v, want dirty SourceFinalizationIncomplete (calls=%d)", err, calls)
	}
	if calls != 2 {
		t.Fatalf("validate calls = %d, want 2", calls)
	}
	headAfter := strings.TrimSpace(runGit(t, f.info.Path, "rev-parse", "HEAD"))
	if headAfter != headBefore {
		t.Fatalf("HEAD advanced from %s to %s after unstaged edit during validation", headBefore, headAfter)
	}
}

func TestPrepareChangeSourceWorktreeRejectsUntrackedFileCreatedDuringLockWait(t *testing.T) {
	t.Parallel()
	source := initSourceRepo(t)
	remote := initBareRemote(t)
	runGit(t, source, "remote", "add", "origin", remote)
	runGit(t, source, "push", "-u", "origin", "main")
	base := strings.TrimSpace(runGit(t, source, "rev-parse", "HEAD"))
	backend, err := NewBackend(KindLocalGit, LocalGitOptions{Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: source, AutoBranch: true})
	if err != nil {
		t.Fatal(err)
	}
	owner := backend.(*LocalGit)
	issue := Issue{Identifier: "native#144", NativeRework: true, BaseRef: base}
	info, err := backend.Create(t.Context(), issue)
	if err != nil {
		t.Fatal(err)
	}
	writeCheckpointFile(t, info.Path, "v1.txt", "version 1\n")
	runGit(t, info.Path, "add", "v1.txt")
	runGit(t, info.Path, "commit", "-m", "version 1")
	runGit(t, info.Path, "checkout", "-b", "other-base", base)
	writeCheckpointFile(t, info.Path, "v2.txt", "version 2\n")
	runGit(t, info.Path, "add", "v2.txt")
	runGit(t, info.Path, "commit", "-m", "version 2")
	v2Head := strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD"))
	runGit(t, info.Path, "checkout", info.Branch)
	runGit(t, info.Path, "reset", "--hard", base)
	runGit(t, info.Path, "branch", "-D", "other-base")

	issue.Source = &ChangeSource{
		Version: tracker.ChangeVersion{
			ID: "ver-2",
			ChangeVersionInput: tracker.ChangeVersionInput{
				BaseSHA: base,
				HeadSHA: v2Head,
			},
		},
	}

	release, err := acquireWorktreeOperation(t.Context(), info.Path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	errCh := make(chan error, 1)
	go func() {
		_, prepErr := owner.prepareChangeSourceWorktree(t.Context(), info, issue)
		errCh <- prepErr
	}()
	if waitErr := waitForWorktreeLockWaiter(t.Context(), info.Path, 2, func() error {
		select {
		case prepErr := <-errCh:
			return fmt.Errorf("prepareChangeSourceWorktree returned before lock wait: %w", prepErr)
		default:
			return nil
		}
	}); waitErr != nil {
		release()
		t.Fatal(waitErr)
	}
	pendingPath := filepath.Join(info.Path, "pending.txt")
	writeCheckpointFile(t, info.Path, "pending.txt", "untracked during wait\n")
	release()

	prepErr := <-errCh
	var refusal *LandRefusal
	if !errors.As(prepErr, &refusal) || refusal.Kind != LandRefusalHeadMoved {
		t.Fatalf("prepareChangeSourceWorktree() err = %v, want LandRefusalHeadMoved", prepErr)
	}
	got, readErr := os.ReadFile(pendingPath)
	if readErr != nil || string(got) != "untracked during wait\n" {
		t.Fatalf("pending.txt after refusal = (%q, %v), want preserved", string(got), readErr)
	}
}

func TestFinalizeNativeWorkSerializesAgainstConcurrentFreshCheckout(t *testing.T) {
	t.Parallel()
	f := newLandingFixture(t)
	baseHead := strings.TrimSpace(runGit(t, f.info.Path, "rev-parse", "HEAD"))
	writeCheckpointFile(t, f.info.Path, "staged.txt", "staged work\n")
	runGit(t, f.info.Path, "add", "staged.txt")

	freshStarted := make(chan struct{})
	freshDone := make(chan error, 1)
	freshIssue := f.issue
	freshIssue.FreshCheckout = true

	calls := 0
	_, err := f.backend.FinalizeNativeWork(t.Context(), f.info, f.issue, func(context.Context) error {
		calls++
		if calls == 1 {
			go func() {
				close(freshStarted)
				_, createErr := f.backend.Create(t.Context(), freshIssue)
				freshDone <- createErr
			}()
			<-freshStarted
			if waitErr := waitForWorktreeLockWaiter(t.Context(), f.info.Path, 2, func() error {
				select {
				case createErr := <-freshDone:
					return fmt.Errorf("fresh checkout bypassed worktree lock: %w", createErr)
				default:
					return nil
				}
			}); waitErr != nil {
				return waitErr
			}
		} else {
			select {
			case createErr := <-freshDone:
				return fmt.Errorf("fresh checkout finished while FinalizeNativeWork held lock: %w", createErr)
			default:
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("FinalizeNativeWork() error = %v", err)
	}
	if createErr := <-freshDone; createErr != nil {
		t.Fatalf("concurrent FreshCheckout error = %v", createErr)
	}
	reflog := runGit(t, f.source, "reflog", "show", "--format=%H %gs", "refs/heads/"+f.info.Branch)
	var foundCommit string
	for _, line := range strings.Split(strings.TrimSpace(reflog), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] != baseHead {
			if strings.Contains(runGit(t, f.source, "show", "--stat", "--format=", fields[0]), "staged.txt") {
				foundCommit = fields[0]
				break
			}
		}
	}
	if foundCommit == "" {
		t.Fatalf("FinalizeNativeWork did not commit staged.txt before FreshCheckout ran; reflog:\n%s", reflog)
	}
}

func TestFinalizeNativeWorkProtectsBranchHolderFromConcurrentFreshCheckout(t *testing.T) {
	t.Parallel()
	f := newLandingFixture(t)
	writeCheckpointFile(t, f.info.Path, "staged.txt", "staged work\n")
	runGit(t, f.info.Path, "add", "staged.txt")

	otherBackend, err := NewBackend(KindLocalGit, LocalGitOptions{
		Root:       filepath.Join(t.TempDir(), "other-workspaces"),
		SourceRoot: f.source,
		AutoBranch: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	otherIssue := f.issue
	otherIssue.FreshCheckout = true

	var otherErr error
	calls := 0
	_, err = f.backend.FinalizeNativeWork(t.Context(), f.info, f.issue, func(context.Context) error {
		calls++
		if calls == 1 {
			_, otherErr = otherBackend.Create(t.Context(), otherIssue)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("FinalizeNativeWork() error = %v", err)
	}
	if !errors.Is(otherErr, ErrMergeResolutionInvalid) {
		t.Fatalf("concurrent FreshCheckout at other path err = %v, want ErrMergeResolutionInvalid", otherErr)
	}
	branchNow := strings.TrimSpace(runGit(t, f.info.Path, "symbolic-ref", "--short", "HEAD"))
	if branchNow != f.info.Branch {
		t.Fatalf("branch after FinalizeNativeWork = %q, want %q", branchNow, f.info.Branch)
	}
}

func TestCreateHoldsWorktreeLockAcrossCheckpointMatchAndReuse(t *testing.T) {
	t.Parallel()
	f := newLandingFixture(t)
	baseHead := strings.TrimSpace(runGit(t, f.info.Path, "rev-parse", "HEAD"))
	writeCheckpointFile(t, f.info.Path, "staged.txt", "staged work\n")
	runGit(t, f.info.Path, "add", "staged.txt")

	treeSHA := strings.TrimSpace(runGit(t, f.info.Path, "write-tree"))
	commitSHA := strings.TrimSpace(runGit(t, f.info.Path, "commit-tree", treeSHA, "-p", baseHead, "-m", "checkpoint"))
	cpRef := "refs/detent/checkpoints/" + f.info.Key + "/attempt-1"
	runGit(t, f.source, "update-ref", cpRef, commitSHA)

	cpIssue := f.issue
	cpIssue.Checkpoint = &CheckpointRef{
		Ref:       cpRef,
		CommitSHA: commitSHA,
		HeadSHA:   baseHead,
		TreeSHA:   treeSHA,
	}

	createStarted := make(chan struct{})
	createDone := make(chan error, 1)
	calls := 0
	_, err := f.backend.FinalizeNativeWork(t.Context(), f.info, f.issue, func(context.Context) error {
		calls++
		if calls == 1 {
			go func() {
				close(createStarted)
				_, createErr := f.backend.Create(t.Context(), cpIssue)
				createDone <- createErr
			}()
			<-createStarted
			if waitErr := waitForWorktreeLockWaiter(t.Context(), f.info.Path, 2, func() error {
				select {
				case createErr := <-createDone:
					return fmt.Errorf("Create bypassed worktree lock during checkpoint check: %w", createErr)
				default:
					return nil
				}
			}); waitErr != nil {
				return waitErr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("FinalizeNativeWork() error = %v", err)
	}
	if createErr := <-createDone; createErr != nil {
		t.Fatalf("Create() with checkpoint after FinalizeNativeWork error = %v", createErr)
	}
	headAfter := strings.TrimSpace(runGit(t, f.info.Path, "rev-parse", "HEAD"))
	if headAfter != baseHead {
		t.Fatalf("HEAD after checkpoint Create = %s, want checkpoint HeadSHA %s", headAfter, baseHead)
	}
}

func TestCreateRetainedPhaseSerializesAgainstFinalizeNativeWork(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		call func(ctx context.Context, f landingFixture, issue Issue) error
	}{
		{
			name: "Create",
			call: func(ctx context.Context, f landingFixture, issue Issue) error {
				_, err := f.backend.Create(ctx, issue)
				return err
			},
		},
		{
			name: "VerifyItemPhaseCheckout",
			call: func(ctx context.Context, f landingFixture, issue Issue) error {
				info := f.info
				info.Created = false
				return f.backend.VerifyItemPhaseCheckout(ctx, info, issue)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newLandingFixture(t)
			writeCheckpointFile(t, f.info.Path, "staged.txt", "staged work\n")
			runGit(t, f.info.Path, "add", "staged.txt")

			retainedIssue := f.issue
			retainedIssue.VerifyPhaseBranch = true
			retainedIssue.RetainPhaseCheckout = true

			started := make(chan struct{})
			done := make(chan error, 1)
			calls := 0
			_, err := f.backend.FinalizeNativeWork(t.Context(), f.info, f.issue, func(context.Context) error {
				calls++
				if calls == 1 {
					go func() {
						close(started)
						done <- tc.call(t.Context(), f, retainedIssue)
					}()
					<-started
					if waitErr := waitForWorktreeLockWaiter(t.Context(), f.info.Path, 2, func() error {
						select {
						case callErr := <-done:
							return fmt.Errorf("%s bypassed worktree lock: %w", tc.name, callErr)
						default:
							return nil
						}
					}); waitErr != nil {
						return waitErr
					}
				} else {
					select {
					case callErr := <-done:
						return fmt.Errorf("%s returned while FinalizeNativeWork held lock: %w", tc.name, callErr)
					default:
					}
				}
				return nil
			})
			if err != nil {
				t.Fatalf("FinalizeNativeWork() error = %v", err)
			}
			if callErr := <-done; callErr != nil {
				t.Fatalf("%s() after FinalizeNativeWork error = %v", tc.name, callErr)
			}
		})
	}
}

func TestGitIndexChecksumDetectsChangeUnderSkipHash(t *testing.T) {
	t.Parallel()
	f := newLandingFixture(t)
	runGit(t, f.info.Path, "config", "index.skipHash", "true")
	indexPath := filepath.Join(linkedWorktreeGitDir(t, f.info.Path), "index")
	fixedTime := time.Unix(1700000000, 0)

	writeCheckpointFile(t, f.info.Path, "file.txt", "aaaa\n")
	runGit(t, f.info.Path, "add", "file.txt")
	if err := os.Chtimes(indexPath, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}
	sumA, err := gitIndexChecksum(t.Context(), f.info.Path)
	if err != nil {
		t.Fatal(err)
	}

	writeCheckpointFile(t, f.info.Path, "file.txt", "bbbb\n")
	runGit(t, f.info.Path, "add", "file.txt")
	if err := os.Chtimes(indexPath, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}
	sumB, err := gitIndexChecksum(t.Context(), f.info.Path)
	if err != nil {
		t.Fatal(err)
	}
	if sumA == sumB {
		t.Fatalf("gitIndexChecksum() identical (%q) across different staged contents with index.skipHash=true", sumA)
	}
}

func TestPrepareReworkRequireCurrentBase(t *testing.T) {
	t.Parallel()
	staleFenceErr := errors.New("stale fencing token")
	interruptedErr := errors.New("interrupted rework preparation")
	for _, tc := range []struct {
		name                                     string
		requireCurrentBase                       bool
		advanceBase                              bool
		itemCommit                               bool
		mergeCommitOnlyFile                      bool
		dirtyStaged                              bool
		dirtyUnstaged                            bool
		dirtyUnstagedTargetChmod                 bool
		dirtyBinaryConflict                      bool
		dirtySameFileStagedAndUnstaged           bool
		dirtyStagedDeleteReplaced                bool
		dirtyFileReplacedByDir                   bool
		dirtyConflict                            bool
		untrackedTargetCollision                 bool
		untrackedTargetSymlink                   bool
		untrackedTargetPathspec                  bool
		untrackedTargetEmbeddedRepo              bool
		untrackedTargetEncoded                   bool
		untrackedNestedOuterSymlink              bool
		dirtyConflictedSymlink                   bool
		dirtyTrackedDirReplacedBySymlink         bool
		patchIDEquivalentConflict                bool
		resolveConflictAndVerify                 bool
		resolveConflictKeepTarget                bool
		skipConflictAndVerify                    bool
		interruptAfterReset                      bool
		interruptBeforeBranchUpdate              bool
		interruptAfterRebase                     bool
		advanceAfterPausedRebase                 bool
		advanceAfterPausedUnstaged               bool
		advanceAfterPausedUnstagedMatchHead      bool
		advanceAfterPausedDeleted                bool
		advanceAfterPausedCleanRebase            bool
		advanceAfterPausedUntrackedAtDeletedPath bool
		advanceAfterUnmergedWithStagedAdd        bool
		conflict                                 bool
		staleFence                               bool
		wantStatus                               MergePrepareStatus
		wantRebased                              bool
		wantFastForwarded                        bool
	}{
		{
			name:               "checkpoint on current base stays unchanged",
			requireCurrentBase: true,
			itemCommit:         true,
			wantStatus:         MergePrepareStatusClean,
		},
		{
			name:               "stale base with item commit rebases onto current base",
			requireCurrentBase: true,
			advanceBase:        true,
			itemCommit:         true,
			wantStatus:         MergePrepareStatusClean,
			wantRebased:        true,
		},
		{
			name:                "stale base with merge checkpoint preserves merge-only file on current base",
			requireCurrentBase:  true,
			advanceBase:         true,
			itemCommit:          true,
			mergeCommitOnlyFile: true,
			wantStatus:          MergePrepareStatusClean,
			wantRebased:         true,
		},
		{
			name:                        "stale base with merge checkpoint interrupted at branch update preserves retained phase verification and merge-only file",
			requireCurrentBase:          true,
			advanceBase:                 true,
			itemCommit:                  true,
			mergeCommitOnlyFile:         true,
			interruptBeforeBranchUpdate: true,
			wantStatus:                  MergePrepareStatusClean,
			wantRebased:                 true,
		},
		{
			name:                "stale base with conflicting merge checkpoint leaves paused rebase on current base and preserves merge-only file",
			requireCurrentBase:  true,
			advanceBase:         true,
			itemCommit:          true,
			mergeCommitOnlyFile: true,
			conflict:            true,
			wantStatus:          MergePrepareStatusConflict,
		},
		{
			name:                     "stale base with merge checkpoint and untracked path newly tracked by target preserves local bytes",
			requireCurrentBase:       true,
			advanceBase:              true,
			itemCommit:               true,
			mergeCommitOnlyFile:      true,
			untrackedTargetCollision: true,
			conflict:                 true,
			wantStatus:               MergePrepareStatusConflict,
		},
		{
			name:                     "stale base with untracked regular file colliding with target symlink replaces symlink and preserves target destination",
			requireCurrentBase:       true,
			advanceBase:              true,
			itemCommit:               true,
			untrackedTargetCollision: true,
			untrackedTargetSymlink:   true,
			conflict:                 true,
			wantStatus:               MergePrepareStatusConflict,
		},
		{
			name:                     "stale base with untracked pathspec-like filename colliding with target preserves both files",
			requireCurrentBase:       true,
			advanceBase:              true,
			itemCommit:               true,
			untrackedTargetCollision: true,
			untrackedTargetPathspec:  true,
			conflict:                 true,
			wantStatus:               MergePrepareStatusConflict,
		},
		{
			name:                        "stale base with untracked embedded git repo colliding with target refuses before deletion and preserves nested commit and dirty file",
			requireCurrentBase:          true,
			advanceBase:                 true,
			itemCommit:                  true,
			untrackedTargetCollision:    true,
			untrackedTargetEmbeddedRepo: true,
		},
		{
			name:                     "stale base with untracked UTF-16LE encoded file colliding with target preserves raw worktree bytes",
			requireCurrentBase:       true,
			advanceBase:              true,
			itemCommit:               true,
			untrackedTargetCollision: true,
			untrackedTargetEncoded:   true,
			conflict:                 true,
			wantStatus:               MergePrepareStatusConflict,
		},
		{
			name:                "stale base with unrelated staged edit and conflicting unstaged binary edit preserves both blobs on current base",
			requireCurrentBase:  true,
			advanceBase:         true,
			itemCommit:          true,
			dirtyStaged:         true,
			dirtyBinaryConflict: true,
			conflict:            true,
			wantStatus:          MergePrepareStatusConflict,
		},
		{
			name:               "stale base without item commits fast-forwards to current base",
			requireCurrentBase: true,
			advanceBase:        true,
			wantStatus:         MergePrepareStatusClean,
			wantFastForwarded:  true,
		},
		{
			name:               "stale base with nonconflicting uncommitted edit fast-forwards and preserves edit",
			requireCurrentBase: true,
			advanceBase:        true,
			dirtyUnstaged:      true,
			wantStatus:         MergePrepareStatusDirty,
			wantFastForwarded:  true,
		},
		{
			name:                     "stale base with unrelated staged edit and unstaged content edit preserves target executable mode",
			requireCurrentBase:       true,
			advanceBase:              true,
			itemCommit:               true,
			dirtyStaged:              true,
			dirtyUnstaged:            true,
			dirtyUnstagedTargetChmod: true,
			wantStatus:               MergePrepareStatusDirty,
			wantRebased:              true,
		},
		{
			name:               "stale base with item commit and staged+unstaged edits rebases and preserves edits",
			requireCurrentBase: true,
			advanceBase:        true,
			itemCommit:         true,
			dirtyStaged:        true,
			dirtyUnstaged:      true,
			wantStatus:         MergePrepareStatusDirty,
			wantRebased:        true,
		},
		{
			name:                "interrupted after reset before replay recovers staged and unstaged edits under same lease",
			requireCurrentBase:  true,
			advanceBase:         true,
			itemCommit:          true,
			dirtyStaged:         true,
			dirtyUnstaged:       true,
			interruptAfterReset: true,
			wantStatus:          MergePrepareStatusDirty,
			wantRebased:         true,
		},
		{
			name:                      "stale base with staged deletion and untracked replacement preserves both index deletion and working-tree bytes",
			requireCurrentBase:        true,
			advanceBase:               true,
			itemCommit:                true,
			dirtyStagedDeleteReplaced: true,
			wantStatus:                MergePrepareStatusDirty,
			wantRebased:               true,
		},
		{
			name:                      "interrupted after rebase before replay recovers staged deletion and untracked replacement under same lease",
			requireCurrentBase:        true,
			advanceBase:               true,
			itemCommit:                true,
			dirtyStaged:               true,
			dirtyStagedDeleteReplaced: true,
			interruptAfterRebase:      true,
			wantStatus:                MergePrepareStatusDirty,
			wantRebased:               true,
		},
		{
			name:                           "stale base with same-file staged and unstaged edits preserves both after rebase",
			requireCurrentBase:             true,
			advanceBase:                    true,
			itemCommit:                     true,
			dirtySameFileStagedAndUnstaged: true,
			wantStatus:                     MergePrepareStatusDirty,
			wantRebased:                    true,
		},
		{
			name:               "stale base with conflicting uncommitted edit prepares conflict on current base",
			requireCurrentBase: true,
			advanceBase:        true,
			dirtyConflict:      true,
			conflict:           true,
			wantStatus:         MergePrepareStatusConflict,
		},
		{
			name:                           "stale base with conflicting same-file staged and unstaged edits preserves both",
			requireCurrentBase:             true,
			advanceBase:                    true,
			itemCommit:                     true,
			dirtySameFileStagedAndUnstaged: true,
			dirtyConflict:                  true,
			conflict:                       true,
			wantStatus:                     MergePrepareStatusConflict,
		},
		{
			name:               "stale base with item commit and conflicting uncommitted edit prepares conflict on current base",
			requireCurrentBase: true,
			advanceBase:        true,
			itemCommit:         true,
			dirtyStaged:        true,
			dirtyConflict:      true,
			conflict:           true,
			wantStatus:         MergePrepareStatusConflict,
		},
		{
			name:                              "unmerged index outside paused rebase preserves newly staged addition and rename across target advance",
			requireCurrentBase:                true,
			advanceBase:                       true,
			itemCommit:                        true,
			dirtyConflict:                     true,
			advanceAfterUnmergedWithStagedAdd: true,
			conflict:                          true,
			wantStatus:                        MergePrepareStatusConflict,
		},
		{
			name:                     "paused rebase on stale target A aborts and resumes conflict against advanced target B",
			requireCurrentBase:       true,
			advanceBase:              true,
			itemCommit:               true,
			advanceAfterPausedRebase: true,
			conflict:                 true,
			wantStatus:               MergePrepareStatusConflict,
		},
		{
			name:                       "paused rebase on stale target A with unstaged partial resolution aborts and preserves resolution bytes against advanced target B",
			requireCurrentBase:         true,
			advanceBase:                true,
			itemCommit:                 true,
			advanceAfterPausedRebase:   true,
			advanceAfterPausedUnstaged: true,
			conflict:                   true,
			wantStatus:                 MergePrepareStatusConflict,
		},
		{
			name:                                "paused rebase on stale target A with unstaged resolution matching paused HEAD preserves exact bytes and unresolved stages against advanced target B",
			requireCurrentBase:                  true,
			advanceBase:                         true,
			itemCommit:                          true,
			advanceAfterPausedRebase:            true,
			advanceAfterPausedUnstagedMatchHead: true,
			conflict:                            true,
			wantStatus:                          MergePrepareStatusConflict,
		},
		{
			name:                                "paused rebase on stale target A with unstaged resolution matching paused HEAD preserves exact bytes when advanced target B rebases cleanly",
			requireCurrentBase:                  true,
			advanceBase:                         true,
			itemCommit:                          true,
			advanceAfterPausedRebase:            true,
			advanceAfterPausedUnstagedMatchHead: true,
			advanceAfterPausedCleanRebase:       true,
			wantRebased:                         true,
			wantStatus:                          MergePrepareStatusDirty,
		},
		{
			name:                          "paused rebase on stale target A with deleted conflicted file absent on paused HEAD preserves deletion when advanced target B rebases cleanly",
			requireCurrentBase:            true,
			advanceBase:                   true,
			itemCommit:                    true,
			advanceAfterPausedRebase:      true,
			advanceAfterPausedDeleted:     true,
			advanceAfterPausedCleanRebase: true,
			wantRebased:                   true,
			wantStatus:                    MergePrepareStatusDirty,
		},
		{
			name:                      "paused rebase on stale target A with deleted conflicted file preserves deletion and unresolved stages against advanced target B",
			requireCurrentBase:        true,
			advanceBase:               true,
			itemCommit:                true,
			advanceAfterPausedRebase:  true,
			advanceAfterPausedDeleted: true,
			conflict:                  true,
			wantStatus:                MergePrepareStatusConflict,
		},
		{
			name:                   "stale base with tracked file replaced by directory containing new file returns conflict and preserves new file",
			requireCurrentBase:     true,
			advanceBase:            true,
			itemCommit:             true,
			dirtyFileReplacedByDir: true,
			conflict:               true,
			wantStatus:             MergePrepareStatusConflict,
		},
		{
			name:               "stale base with item commit, pending edits, and conflict leaves paused rebase on current base and preserves edits",
			requireCurrentBase: true,
			advanceBase:        true,
			itemCommit:         true,
			dirtyStaged:        true,
			dirtyUnstaged:      true,
			conflict:           true,
			wantStatus:         MergePrepareStatusConflict,
		},
		{
			name:                     "stale base with conflict leaves paused rebase on current base and reports conflict",
			requireCurrentBase:       true,
			advanceBase:              true,
			itemCommit:               true,
			conflict:                 true,
			resolveConflictAndVerify: true,
			wantStatus:               MergePrepareStatusConflict,
		},
		{
			name:                      "stale base with conflict resolved keeping target version and clean edit passes retained phase verification",
			requireCurrentBase:        true,
			advanceBase:               true,
			itemCommit:                true,
			conflict:                  true,
			resolveConflictKeepTarget: true,
			wantStatus:                MergePrepareStatusConflict,
		},
		{
			name:                        "untracked nested file under target outer symlink preserves local bytes and symlink destination",
			requireCurrentBase:          true,
			advanceBase:                 true,
			itemCommit:                  true,
			untrackedTargetCollision:    true,
			untrackedNestedOuterSymlink: true,
			conflict:                    true,
			wantStatus:                  MergePrepareStatusConflict,
		},
		{
			name:                        "interrupted after rebase with untracked nested file under target outer symlink preserves local bytes and symlink destination",
			requireCurrentBase:          true,
			advanceBase:                 true,
			itemCommit:                  true,
			untrackedTargetCollision:    true,
			untrackedNestedOuterSymlink: true,
			interruptAfterRebase:        true,
			conflict:                    true,
			wantStatus:                  MergePrepareStatusConflict,
		},
		{
			name:                   "stale base with dirty symlink edit on conflicted file preserves symlink target through conflict handoff",
			requireCurrentBase:     true,
			advanceBase:            true,
			itemCommit:             true,
			dirtyConflictedSymlink: true,
			conflict:               true,
			wantStatus:             MergePrepareStatusConflict,
		},
		{
			name:                             "stale base with tracked child edits under directory replaced by target symlink during paused rebase preserves destination and edits",
			requireCurrentBase:               true,
			advanceBase:                      true,
			itemCommit:                       true,
			dirtyTrackedDirReplacedBySymlink: true,
			conflict:                         true,
			wantStatus:                       MergePrepareStatusConflict,
		},
		{
			name:                                     "stale base paused rebase preserves untracked file at target-deleted path across target advance",
			requireCurrentBase:                       true,
			advanceBase:                              true,
			itemCommit:                               true,
			advanceAfterPausedRebase:                 true,
			advanceAfterPausedUntrackedAtDeletedPath: true,
			conflict:                                 true,
			wantStatus:                               MergePrepareStatusConflict,
		},
		{
			name:                  "stale base with skipped conflicting commit refuses retained phase verification",
			requireCurrentBase:    true,
			advanceBase:           true,
			itemCommit:            true,
			conflict:              true,
			skipConflictAndVerify: true,
			wantStatus:            MergePrepareStatusConflict,
		},
		{
			name:                      "stale base with patch-ID equivalent commit and different content reports conflict and preserves checkpoint",
			requireCurrentBase:        true,
			advanceBase:               true,
			itemCommit:                true,
			patchIDEquivalentConflict: true,
			conflict:                  true,
			wantStatus:                MergePrepareStatusConflict,
		},
		{
			name:               "stale base without current-base intent preserves existing head",
			requireCurrentBase: false,
			advanceBase:        true,
			itemCommit:         true,
			wantStatus:         MergePrepareStatusClean,
		},
		{
			name:               "stale fence refuses before modifying checkout",
			requireCurrentBase: true,
			advanceBase:        true,
			itemCommit:         true,
			staleFence:         true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newLandingFixture(t)
			if tc.dirtyTrackedDirReplacedBySymlink {
				if err := os.MkdirAll(filepath.Join(f.source, "outer"), 0o700); err != nil {
					t.Fatal(err)
				}
				writeCheckpointFile(t, f.source, filepath.Join("outer", "child.txt"), "base child content\n")
				writeCheckpointFile(t, f.source, filepath.Join("outer", "second.txt"), "base second content\n")
				runGit(t, f.source, "add", filepath.Join("outer", "child.txt"), filepath.Join("outer", "second.txt"))
				runGit(t, f.source, "commit", "-m", "track outer directory on old base")
				runGit(t, f.source, "push", "origin", "main")
				runGit(t, f.info.Path, "fetch", "origin", "main")
				runGit(t, f.info.Path, "reset", "--hard", "origin/main")
			}
			if tc.advanceAfterPausedUntrackedAtDeletedPath {
				writeCheckpointFile(t, f.source, "deleted-on-target.txt", "original tracked bytes\n")
				runGit(t, f.source, "add", "deleted-on-target.txt")
				runGit(t, f.source, "commit", "-m", "track deleted-on-target.txt on old base")
				runGit(t, f.source, "push", "origin", "main")
				runGit(t, f.info.Path, "fetch", "origin", "main")
				runGit(t, f.info.Path, "reset", "--hard", "origin/main")
			}
			if tc.untrackedTargetEncoded {
				writeCheckpointFile(t, f.source, ".gitattributes", "*.u16 working-tree-encoding=UTF-16LE\n")
				runGit(t, f.source, "add", ".gitattributes")
				runGit(t, f.source, "commit", "-m", "configure UTF-16LE working-tree-encoding on old base")
				runGit(t, f.source, "push", "origin", "main")
				runGit(t, f.info.Path, "fetch", "origin", "main")
				runGit(t, f.info.Path, "reset", "--hard", "origin/main")
			}
			if tc.advanceAfterPausedCleanRebase && tc.advanceAfterPausedDeleted {
				writeCheckpointFile(t, f.source, "feature.txt", "original feature\n")
				runGit(t, f.source, "add", "feature.txt")
				runGit(t, f.source, "commit", "-m", "track feature.txt on old base")
				runGit(t, f.source, "push", "origin", "main")
				runGit(t, f.info.Path, "fetch", "origin", "main")
				runGit(t, f.info.Path, "reset", "--hard", "origin/main")
			}
			baseBinary := []byte{0x00, 0x01, 'b', 'a', 's', 'e', 0x00, 0xff}
			localBinary := []byte{0x00, 0x02, 'l', 'o', 'c', 'a', 'l', 0x00, 0xfe}
			targetBinary := []byte{0x00, 0x03, 't', 'a', 'r', 'g', 'e', 't', 0x00, 0xfd}
			var baseBinaryOID, localBinaryOID, targetBinaryOID string
			if tc.dirtyBinaryConflict {
				if err := os.WriteFile(filepath.Join(f.source, "asset.bin"), baseBinary, 0o644); err != nil {
					t.Fatal(err)
				}
				runGit(t, f.source, "add", "asset.bin")
				runGit(t, f.source, "commit", "-m", "track asset.bin on old base")
				runGit(t, f.source, "push", "origin", "main")
				runGit(t, f.info.Path, "fetch", "origin", "main")
				runGit(t, f.info.Path, "reset", "--hard", "origin/main")
				baseBinaryOID = strings.TrimSpace(runGit(t, f.source, "rev-parse", "HEAD:asset.bin"))
			}
			oldBase := strings.TrimSpace(runGit(t, f.remote, "rev-parse", "refs/heads/main"))

			if tc.itemCommit {
				itemContent := "item work\n"
				if tc.patchIDEquivalentConflict {
					runGit(t, f.info.Path, "reset", "--hard", oldBase)
					itemContent = "return \"two words\"\n"
				}
				if tc.skipConflictAndVerify {
					writeCheckpointFile(t, f.info.Path, "kept.txt", "first non-conflicting commit\n")
					runGit(t, f.info.Path, "add", "kept.txt")
					runGit(t, f.info.Path, "commit", "-m", "non-conflicting item commit")
				}
				writeCheckpointFile(t, f.info.Path, "feature.txt", itemContent)
				runGit(t, f.info.Path, "add", "feature.txt")
				if tc.skipConflictAndVerify || tc.resolveConflictKeepTarget {
					writeCheckpointFile(t, f.info.Path, "extra.txt", "separate file in conflicting commit\n")
					runGit(t, f.info.Path, "add", "extra.txt")
				}
				runGit(t, f.info.Path, "commit", "-m", "item work")
				if tc.mergeCommitOnlyFile {
					itemBranch := strings.TrimSpace(runGit(t, f.info.Path, "rev-parse", "--abbrev-ref", "HEAD"))
					runGit(t, f.info.Path, "checkout", "-b", "merge-side", oldBase)
					writeCheckpointFile(t, f.info.Path, "side.txt", "side branch work\n")
					runGit(t, f.info.Path, "add", "side.txt")
					runGit(t, f.info.Path, "commit", "-m", "side work")
					runGit(t, f.info.Path, "checkout", itemBranch)
					runGit(t, f.info.Path, "merge", "--no-commit", "--no-ff", "merge-side")
					writeCheckpointFile(t, f.info.Path, "merge-only.txt", "merge resolution file\n")
					runGit(t, f.info.Path, "add", "merge-only.txt")
					runGit(t, f.info.Path, "commit", "-m", "merge side with merge-only file")
					runGit(t, f.info.Path, "branch", "-D", "merge-side")
				}
			} else {
				runGit(t, f.info.Path, "reset", "--hard", oldBase)
			}
			headBefore := strings.TrimSpace(runGit(t, f.info.Path, "rev-parse", "HEAD"))
			if tc.dirtyStaged {
				writeCheckpointFile(t, f.info.Path, "staged-pending.txt", "pending staged edit\n")
				runGit(t, f.info.Path, "add", "staged-pending.txt")
			}
			if tc.dirtyUnstaged {
				writeCheckpointFile(t, f.info.Path, "README.md", "pending unstaged edit\n")
			}
			if tc.dirtyBinaryConflict {
				if err := os.WriteFile(filepath.Join(f.info.Path, "asset.bin"), localBinary, 0o644); err != nil {
					t.Fatal(err)
				}
				localBinaryOID = strings.TrimSpace(runGit(t, f.info.Path, "hash-object", "asset.bin"))
			}
			if tc.dirtyStagedDeleteReplaced {
				runGit(t, f.info.Path, "rm", "--cached", "README.md")
				writeCheckpointFile(t, f.info.Path, "README.md", "untracked replacement bytes\n")
			}
			if tc.dirtyFileReplacedByDir {
				if err := os.Remove(filepath.Join(f.info.Path, "README.md")); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(f.info.Path, "README.md"), 0o700); err != nil {
					t.Fatal(err)
				}
				writeCheckpointFile(t, f.info.Path, filepath.Join("README.md", "new-work.txt"), "uncommitted directory file bytes\n")
			}
			if tc.dirtyConflict {
				if tc.dirtySameFileStagedAndUnstaged {
					writeCheckpointFile(t, f.info.Path, "README.md", "same-file staged edit\n")
					runGit(t, f.info.Path, "add", "README.md")
					writeCheckpointFile(t, f.info.Path, "README.md", "same-file unstaged edit\n")
				} else {
					writeCheckpointFile(t, f.info.Path, "README.md", "conflicting local edit\n")
				}
			} else if tc.dirtySameFileStagedAndUnstaged {
				writeCheckpointFile(t, f.info.Path, "README.md", "same-file staged edit\n")
				runGit(t, f.info.Path, "add", "README.md")
				writeCheckpointFile(t, f.info.Path, "README.md", "same-file unstaged edit\n")
			}
			pathspecCollisionName := ":(literal)draft"
			if runtime.GOOS == "windows" {
				pathspecCollisionName = "[d]raft"
			}
			var nestedRepoHead string
			localUTF16LE := encodeUTF16LE("local encoded\n")
			upstreamUTF16LE := encodeUTF16LE("upstream encoded\n")
			if tc.untrackedTargetCollision {
				if tc.untrackedNestedOuterSymlink {
					if err := os.MkdirAll(filepath.Join(f.info.Path, "outer", "inner"), 0o700); err != nil {
						t.Fatal(err)
					}
					writeCheckpointFile(t, f.info.Path, filepath.Join("outer", "inner", "local.txt"), "local nested untracked bytes\n")
				} else if tc.untrackedTargetPathspec {
					writeCheckpointFile(t, f.info.Path, pathspecCollisionName, "local pathspec untracked bytes\n")
					writeCheckpointFile(t, f.info.Path, "draft", "local draft untracked bytes\n")
				} else if tc.untrackedTargetEmbeddedRepo {
					nestedDir := filepath.Join(f.info.Path, "nested")
					if err := os.MkdirAll(nestedDir, 0o700); err != nil {
						t.Fatal(err)
					}
					runGit(t, nestedDir, "init")
					runGit(t, nestedDir, "config", "user.name", "Detent Test")
					runGit(t, nestedDir, "config", "user.email", "detent@example.com")
					runGit(t, nestedDir, "config", "commit.gpgsign", "false")
					writeCheckpointFile(t, nestedDir, "committed.txt", "nested committed bytes\n")
					runGit(t, nestedDir, "add", "committed.txt")
					runGit(t, nestedDir, "commit", "-m", "nested commit")
					nestedRepoHead = strings.TrimSpace(runGit(t, nestedDir, "rev-parse", "HEAD"))
					writeCheckpointFile(t, nestedDir, "dirty.txt", "nested dirty bytes\n")
				} else if tc.untrackedTargetEncoded {
					if err := os.WriteFile(filepath.Join(f.info.Path, "encoded.u16"), localUTF16LE, 0o644); err != nil {
						t.Fatal(err)
					}
				} else {
					writeCheckpointFile(t, f.info.Path, "target-tracked.txt", "local untracked bytes\n")
				}
			}
			if tc.dirtyConflictedSymlink {
				if err := os.Remove(filepath.Join(f.info.Path, "feature.txt")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("saved-symlink-target.txt", filepath.Join(f.info.Path, "feature.txt")); err != nil {
					t.Fatal(err)
				}
			}
			if tc.dirtyTrackedDirReplacedBySymlink {
				writeCheckpointFile(t, f.info.Path, filepath.Join("outer", "child.txt"), "saved staged child edit\n")
				runGit(t, f.info.Path, "add", filepath.Join("outer", "child.txt"))
				writeCheckpointFile(t, f.info.Path, filepath.Join("outer", "second.txt"), "saved unstaged second edit\n")
			}

			currentBase := oldBase
			var externalSymlinkDest string
			if tc.advanceBase {
				if tc.dirtyConflict {
					writeCheckpointFile(t, f.source, "README.md", "upstream conflicting readme\n")
					runGit(t, f.source, "add", "README.md")
					runGit(t, f.source, "commit", "-m", "upstream conflict readme")
				} else if tc.dirtyBinaryConflict {
					if err := os.WriteFile(filepath.Join(f.source, "asset.bin"), targetBinary, 0o644); err != nil {
						t.Fatal(err)
					}
					runGit(t, f.source, "add", "asset.bin")
					runGit(t, f.source, "commit", "-m", "upstream conflict binary asset")
					targetBinaryOID = strings.TrimSpace(runGit(t, f.source, "rev-parse", "HEAD:asset.bin"))
				} else if tc.untrackedTargetCollision {
					if tc.untrackedNestedOuterSymlink {
						if tc.interruptAfterRebase {
							externalSymlinkDest = t.TempDir()
							if err := os.MkdirAll(filepath.Join(externalSymlinkDest, "inner"), 0o700); err != nil {
								t.Fatal(err)
							}
							writeCheckpointFile(t, externalSymlinkDest, filepath.Join("inner", "local.txt"), "external symlink destination file original\n")
							if err := os.Symlink(externalSymlinkDest, filepath.Join(f.source, "outer")); err != nil {
								t.Fatal(err)
							}
							runGit(t, f.source, "add", "outer")
							runGit(t, f.source, "commit", "-m", "upstream replaces outer directory with external symlink")
						} else {
							if err := os.MkdirAll(filepath.Join(f.source, "dest"), 0o700); err != nil {
								t.Fatal(err)
							}
							writeCheckpointFile(t, f.source, filepath.Join("dest", "inner"), "symlink destination file original\n")
							if err := os.Symlink("dest", filepath.Join(f.source, "outer")); err != nil {
								t.Fatal(err)
							}
							runGit(t, f.source, "add", filepath.Join("dest", "inner"), "outer")
							runGit(t, f.source, "commit", "-m", "upstream replaces outer directory with symlink")
						}
					} else if tc.untrackedTargetSymlink {
						writeCheckpointFile(t, f.source, "symlink-dest.txt", "symlink target original\n")
						if err := os.Symlink("symlink-dest.txt", filepath.Join(f.source, "target-tracked.txt")); err != nil {
							t.Fatal(err)
						}
						runGit(t, f.source, "add", "symlink-dest.txt", "target-tracked.txt")
						runGit(t, f.source, "commit", "-m", "upstream tracks symlink at local untracked path")
					} else if tc.untrackedTargetPathspec {
						writeCheckpointFile(t, f.source, pathspecCollisionName, "upstream pathspec tracked bytes\n")
						runGit(t, f.source, "--literal-pathspecs", "add", "--", pathspecCollisionName)
						runGit(t, f.source, "commit", "-m", "upstream tracks pathspec-like filename")
					} else if tc.untrackedTargetEmbeddedRepo {
						writeCheckpointFile(t, f.source, "nested", "upstream nested file\n")
						runGit(t, f.source, "add", "nested")
						runGit(t, f.source, "commit", "-m", "upstream tracks file at embedded git repo path")
					} else if tc.untrackedTargetEncoded {
						if err := os.WriteFile(filepath.Join(f.source, "encoded.u16"), upstreamUTF16LE, 0o644); err != nil {
							t.Fatal(err)
						}
						runGit(t, f.source, "add", "encoded.u16")
						runGit(t, f.source, "commit", "-m", "upstream tracks UTF-16LE encoded file")
					} else {
						writeCheckpointFile(t, f.source, "target-tracked.txt", "upstream tracked bytes\n")
						runGit(t, f.source, "add", "target-tracked.txt")
						runGit(t, f.source, "commit", "-m", "upstream tracks local untracked path")
					}
				} else if tc.patchIDEquivalentConflict {
					writeCheckpointFile(t, f.source, "feature.txt", "return \"twowords\"\n")
					runGit(t, f.source, "add", "feature.txt")
					runGit(t, f.source, "commit", "-m", "upstream patch-id equivalent literal")
				} else if tc.dirtyUnstagedTargetChmod {
					runGit(t, f.source, "update-index", "--chmod=+x", "README.md")
					if err := os.Chmod(filepath.Join(f.source, "README.md"), 0o755); err != nil {
						t.Fatal(err)
					}
					runGit(t, f.source, "commit", "-m", "make README.md executable on target")
					writeCheckpointFile(t, f.source, "gate-update.txt", "new gate script\n")
					runGit(t, f.source, "add", "gate-update.txt")
					runGit(t, f.source, "commit", "-m", "advance target branch")
				} else if tc.dirtyTrackedDirReplacedBySymlink {
					runGit(t, f.source, "rm", "-r", "outer")
					if err := os.MkdirAll(filepath.Join(f.source, "dest"), 0o700); err != nil {
						t.Fatal(err)
					}
					writeCheckpointFile(t, f.source, filepath.Join("dest", "child.txt"), "symlink destination child original\n")
					writeCheckpointFile(t, f.source, filepath.Join("dest", "second.txt"), "symlink destination second original\n")
					if err := os.Symlink("dest", filepath.Join(f.source, "outer")); err != nil {
						t.Fatal(err)
					}
					writeCheckpointFile(t, f.source, "feature.txt", "upstream conflict\n")
					runGit(t, f.source, "add", filepath.Join("dest", "child.txt"), filepath.Join("dest", "second.txt"), "outer", "feature.txt")
					runGit(t, f.source, "commit", "-m", "upstream replaces outer directory with symlink and conflicts feature.txt")
				} else if (tc.conflict || tc.advanceAfterPausedCleanRebase) && !tc.dirtyFileReplacedByDir {
					if tc.advanceAfterPausedUntrackedAtDeletedPath {
						runGit(t, f.source, "rm", "deleted-on-target.txt")
					}
					if tc.advanceAfterPausedCleanRebase && tc.advanceAfterPausedDeleted {
						runGit(t, f.source, "rm", "feature.txt")
					} else {
						writeCheckpointFile(t, f.source, "feature.txt", "upstream conflict\n")
						runGit(t, f.source, "add", "feature.txt")
					}
					runGit(t, f.source, "commit", "-m", "upstream conflict")
				} else {
					writeCheckpointFile(t, f.source, "gate-update.txt", "new gate script\n")
					runGit(t, f.source, "add", "gate-update.txt")
					runGit(t, f.source, "commit", "-m", "advance target branch")
				}
				runGit(t, f.source, "push", "origin", "main")
				currentBase = strings.TrimSpace(runGit(t, f.remote, "rev-parse", "refs/heads/main"))
				if tc.patchIDEquivalentConflict {
					runGit(t, f.info.Path, "fetch", "origin", "main")
					if cherry := strings.TrimSpace(runGit(t, f.info.Path, "cherry", currentBase, headBefore)); !strings.HasPrefix(cherry, "- ") {
						t.Fatalf("expected matching patch ID in fixture, got git cherry = %q", cherry)
					}
				}
			}

			issue := f.issue
			issue.NativeRework = true
			issue.RequireCurrentBase = tc.requireCurrentBase
			validate := func(ctx context.Context) error {
				if tc.staleFence {
					return staleFenceErr
				}
				return ctx.Err()
			}

			if tc.interruptAfterReset || tc.interruptBeforeBranchUpdate || tc.interruptAfterRebase {
				if tc.interruptAfterReset {
					f.backend.reworkAfterResetHook = func(context.Context) error {
						f.backend.reworkAfterResetHook = nil
						return interruptedErr
					}
				}
				if tc.interruptBeforeBranchUpdate {
					f.backend.reworkBeforeBranchUpdateHook = func(context.Context) error {
						f.backend.reworkBeforeBranchUpdateHook = nil
						return interruptedErr
					}
				}
				if tc.interruptAfterRebase {
					f.backend.reworkAfterRebaseHook = func(context.Context) error {
						f.backend.reworkAfterRebaseHook = nil
						return interruptedErr
					}
				}
				_, firstErr := f.backend.PrepareRework(t.Context(), f.info, issue, MergePrepareOptions{TargetBranch: "main"}, validate)
				if !errors.Is(firstErr, interruptedErr) {
					t.Fatalf("first PrepareRework() err = %v, want %v", firstErr, interruptedErr)
				}
				if dirtyAfterInterrupt, dErr := reworkWorktreeDirty(t.Context(), f.info.Path); dErr != nil || dirtyAfterInterrupt {
					t.Fatalf("expected clean worktree at post-reset interruption boundary: dirty=%t err=%v", dirtyAfterInterrupt, dErr)
				}
				if tc.interruptBeforeBranchUpdate {
					headAtInterrupt := strings.TrimSpace(runGit(t, f.info.Path, "rev-parse", "HEAD"))
					if headAtInterrupt != headBefore {
						t.Fatalf("branch update moved HEAD before replacement commit update: got %s, want %s", headAtInterrupt, headBefore)
					}
					headBeforeTree := strings.TrimSpace(runGit(t, f.info.Path, "rev-parse", headBefore+"^{tree}"))
					retainedIssue := issue
					retainedIssue.RetainPhaseCheckout = true
					retainedIssue.PhaseSource = &tracker.NativePhaseReceipt{
						Branch:  f.info.Branch,
						HeadSHA: headBefore,
						TreeSHA: headBeforeTree,
					}
					if verifyErr := f.backend.VerifyItemPhaseCheckout(t.Context(), f.info, retainedIssue); verifyErr != nil {
						t.Fatalf("VerifyItemPhaseCheckout() after branch-update interruption error = %v", verifyErr)
					}
					if got := readFile(t, filepath.Join(f.info.Path, "merge-only.txt")); got != "merge resolution file\n" {
						t.Fatalf("branch-update interruption lost merge-only file: %q", got)
					}
				}
			}

			if tc.advanceAfterUnmergedWithStagedAdd {
				firstResult, firstErr := f.backend.PrepareRework(t.Context(), f.info, issue, MergePrepareOptions{TargetBranch: "main"}, validate)
				if firstErr != nil {
					t.Fatalf("first PrepareRework() error = %v", firstErr)
				}
				if firstResult.Status != MergePrepareStatusConflict || firstResult.BaseSHA != currentBase {
					t.Fatalf("first PrepareRework() = (%q, %s), want (conflict, %s)", firstResult.Status, firstResult.BaseSHA, currentBase)
				}
				if paused, pErr := rebaseInProgress(t.Context(), f.info.Path); pErr != nil || paused {
					t.Fatalf("expected unmerged index outside paused rebase, got paused=(%t, %v)", paused, pErr)
				}
				if stages := strings.TrimSpace(runGit(t, f.info.Path, "ls-files", "--unmerged", "--", "README.md")); stages == "" {
					t.Fatalf("expected README.md to be unmerged in index before staging addition")
				}
				writeCheckpointFile(t, f.info.Path, "staged-addition.txt", "newly staged addition\n")
				runGit(t, f.info.Path, "add", "staged-addition.txt")
				runGit(t, f.info.Path, "mv", "feature.txt", "renamed-feature.txt")
				writeCheckpointFile(t, f.source, "README.md", "upstream conflict readme v2\n")
				writeCheckpointFile(t, f.source, "target-b.txt", "target b content\n")
				runGit(t, f.source, "add", "README.md", "target-b.txt")
				runGit(t, f.source, "commit", "-m", "advance target branch to B")
				runGit(t, f.source, "push", "origin", "main")
				currentBase = strings.TrimSpace(runGit(t, f.remote, "rev-parse", "refs/heads/main"))
			}

			if tc.advanceAfterPausedRebase {
				firstResult, firstErr := f.backend.PrepareRework(t.Context(), f.info, issue, MergePrepareOptions{TargetBranch: "main"}, validate)
				if firstErr != nil {
					t.Fatalf("first PrepareRework() error = %v", firstErr)
				}
				if firstResult.Status != MergePrepareStatusConflict || firstResult.BaseSHA != currentBase {
					t.Fatalf("first PrepareRework() = (%q, %s), want (conflict, %s)", firstResult.Status, firstResult.BaseSHA, currentBase)
				}
				if tc.advanceAfterPausedUntrackedAtDeletedPath {
					if _, statErr := os.Stat(filepath.Join(f.info.Path, "deleted-on-target.txt")); !os.IsNotExist(statErr) {
						t.Fatalf("expected deleted-on-target.txt to be absent during paused rebase, stat err = %v", statErr)
					}
					writeCheckpointFile(t, f.info.Path, "deleted-on-target.txt", "worker pending bytes at deleted path\n")
					if untracked := strings.TrimSpace(runGit(t, f.info.Path, "ls-files", "--others", "--exclude-standard", "--", "deleted-on-target.txt")); untracked != "deleted-on-target.txt" {
						t.Fatalf("expected deleted-on-target.txt to be untracked during paused rebase, got %q", untracked)
					}
				} else if tc.advanceAfterPausedDeleted {
					if rmErr := os.Remove(filepath.Join(f.info.Path, "feature.txt")); rmErr != nil {
						t.Fatalf("remove conflicted feature.txt during paused rebase: %v", rmErr)
					}
				} else if tc.advanceAfterPausedUnstagedMatchHead {
					writeCheckpointFile(t, f.info.Path, "feature.txt", "upstream conflict\n")
				} else if tc.advanceAfterPausedUnstaged {
					writeCheckpointFile(t, f.info.Path, "feature.txt", "item work feature unstaged partial resolution\n")
				} else {
					writeCheckpointFile(t, f.info.Path, "feature.txt", "item work feature partial resolution\n")
					runGit(t, f.info.Path, "add", "feature.txt")
				}
				writeCheckpointFile(t, f.source, "target-b.txt", "target b content\n")
				if tc.advanceAfterPausedCleanRebase && tc.advanceAfterPausedDeleted {
					writeCheckpointFile(t, f.source, "feature.txt", "original feature\n")
					runGit(t, f.source, "add", "feature.txt", "target-b.txt")
				} else if tc.advanceAfterPausedCleanRebase {
					runGit(t, f.source, "rm", "feature.txt")
					runGit(t, f.source, "add", "target-b.txt")
				} else if tc.advanceAfterPausedUnstagedMatchHead {
					runGit(t, f.source, "add", "target-b.txt")
				} else {
					writeCheckpointFile(t, f.source, "feature.txt", "upstream conflict v2\n")
					runGit(t, f.source, "add", "feature.txt", "target-b.txt")
				}
				runGit(t, f.source, "commit", "-m", "advance target branch to B")
				runGit(t, f.source, "push", "origin", "main")
				currentBase = strings.TrimSpace(runGit(t, f.remote, "rev-parse", "refs/heads/main"))
			}

			result, err := f.backend.PrepareRework(t.Context(), f.info, issue, MergePrepareOptions{TargetBranch: "main"}, validate)
			if tc.staleFence {
				if !errors.Is(err, staleFenceErr) {
					t.Fatalf("PrepareRework() err = %v, want %v", err, staleFenceErr)
				}
				if got := strings.TrimSpace(runGit(t, f.info.Path, "rev-parse", "HEAD")); got != headBefore {
					t.Fatalf("stale fence mutated HEAD from %s to %s", headBefore, got)
				}
				return
			}
			if tc.untrackedTargetEmbeddedRepo {
				var prepErr *ReworkPreparationError
				if !errors.As(err, &prepErr) || prepErr.Reason != ReworkPreparationDirtyWorktree {
					t.Fatalf("PrepareRework() err = %v, want ReworkPreparationDirtyWorktree", err)
				}
				if got := strings.TrimSpace(runGit(t, f.info.Path, "rev-parse", "HEAD")); got != headBefore {
					t.Fatalf("embedded repo refusal mutated HEAD from %s to %s", headBefore, got)
				}
				nestedDir := filepath.Join(f.info.Path, "nested")
				if got := strings.TrimSpace(runGit(t, nestedDir, "rev-parse", "HEAD")); got != nestedRepoHead {
					t.Fatalf("embedded repo HEAD = %q, want %q", got, nestedRepoHead)
				}
				if got := runGit(t, nestedDir, "show", "HEAD:committed.txt"); got != "nested committed bytes\n" {
					t.Fatalf("embedded repo committed.txt = %q, want nested committed bytes", got)
				}
				if got := readFile(t, filepath.Join(nestedDir, "dirty.txt")); got != "nested dirty bytes\n" {
					t.Fatalf("embedded repo dirty.txt = %q, want nested dirty bytes", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("PrepareRework() error = %v", err)
			}
			if result.Status != tc.wantStatus {
				t.Fatalf("PrepareRework() status = %q, want %q (result=%+v)", result.Status, tc.wantStatus, result)
			}
			if result.BaseSHA != currentBase {
				t.Fatalf("PrepareRework() base = %q, want %q", result.BaseSHA, currentBase)
			}
			if _, pendingErr := runGitAt(t.Context(), f.info.Path, "rev-parse", "--verify", "--quiet", worktreeReworkPendingRef+"^{commit}"); pendingErr == nil {
				t.Fatalf("PrepareRework() left %s ref behind after completion", worktreeReworkPendingRef)
			}

			headAfter := strings.TrimSpace(runGit(t, f.info.Path, "rev-parse", "HEAD"))
			if tc.conflict {
				pausedRebaseConflict := tc.itemCommit && !tc.dirtyConflict && !tc.dirtyBinaryConflict && !tc.untrackedTargetCollision && !tc.dirtyFileReplacedByDir
				paused, pErr := rebaseInProgress(t.Context(), f.info.Path)
				if pErr != nil || paused != pausedRebaseConflict {
					t.Fatalf("conflict rebaseInProgress = (%t, %v), want %t", paused, pErr, pausedRebaseConflict)
				}
				wantConflictPath := "feature.txt"
				if tc.dirtyConflict || tc.dirtyFileReplacedByDir {
					wantConflictPath = "README.md"
				} else if tc.dirtyBinaryConflict {
					wantConflictPath = "asset.bin"
				} else if tc.untrackedTargetCollision {
					wantConflictPath = "target-tracked.txt"
					if tc.untrackedNestedOuterSymlink {
						wantConflictPath = "outer"
					} else if tc.untrackedTargetPathspec {
						wantConflictPath = pathspecCollisionName
					} else if tc.untrackedTargetEncoded {
						wantConflictPath = "encoded.u16"
					}
				}
				if len(result.ConflictPaths) == 0 || result.ConflictPaths[0] != wantConflictPath {
					t.Fatalf("ConflictPaths = %v, want [%s]", result.ConflictPaths, wantConflictPath)
				}
				if pausedRebaseConflict {
					if _, ancErr := runGitAt(t.Context(), f.info.Path, "merge-base", "--is-ancestor", currentBase, headAfter); ancErr != nil {
						t.Fatalf("paused rebase conflict HEAD %s does not descend from current base %s: %v", headAfter, currentBase, ancErr)
					}
					if branchHead := strings.TrimSpace(runGit(t, f.info.Path, "rev-parse", "refs/heads/"+f.info.Branch)); branchHead != headBefore {
						t.Fatalf("paused rebase conflict mutated branch ref from %s to %s", headBefore, branchHead)
					}

					if tc.advanceAfterPausedRebase {
						if got := readFile(t, filepath.Join(f.info.Path, "target-b.txt")); got != "target b content\n" {
							t.Fatalf("retried paused rebase missing target B content: %q", got)
						}
						if tc.advanceAfterPausedUntrackedAtDeletedPath {
							if got := readFile(t, filepath.Join(f.info.Path, "deleted-on-target.txt")); got != "worker pending bytes at deleted path\n" {
								t.Fatalf("retried paused rebase lost untracked pending bytes at target-deleted path: got %q, want %q", got, "worker pending bytes at deleted path\n")
							}
							if got := strings.TrimSpace(runGit(t, f.info.Path, "ls-tree", "HEAD", "--", "deleted-on-target.txt")); got != "" {
								t.Fatalf("expected deleted-on-target.txt to remain untracked on target B, got ls-tree %q", got)
							}
							if got := runGit(t, f.info.Path, "show", "refs/heads/"+f.info.Branch+":deleted-on-target.txt"); got != "original tracked bytes\n" {
								t.Fatalf("retried paused rebase mutated branch checkpoint deleted-on-target.txt: %q", got)
							}
						} else if tc.advanceAfterPausedUnstagedMatchHead {
							if got := readFile(t, filepath.Join(f.info.Path, "feature.txt")); got != "upstream conflict\n" {
								t.Fatalf("retried paused rebase lost unstaged resolution matching paused HEAD: got %q, want %q", got, "upstream conflict\n")
							}
							stages := strings.Split(strings.TrimSpace(runGit(t, f.info.Path, "ls-files", "--unmerged", "--", "feature.txt")), "\n")
							if len(stages) < 2 || stages[0] == "" {
								t.Fatalf("retried paused rebase lost unresolved index stages for feature.txt: %v", stages)
							}
						} else if tc.advanceAfterPausedDeleted {
							if _, statErr := os.Stat(filepath.Join(f.info.Path, "feature.txt")); !os.IsNotExist(statErr) {
								t.Fatalf("retried paused rebase restored deleted conflicted file feature.txt, stat err = %v", statErr)
							}
							stages := strings.Split(strings.TrimSpace(runGit(t, f.info.Path, "ls-files", "--unmerged", "--", "feature.txt")), "\n")
							if len(stages) < 2 || stages[0] == "" {
								t.Fatalf("retried paused rebase lost unresolved index stages for deleted feature.txt: %v", stages)
							}
						} else {
							wantPartial := "item work feature partial resolution"
							if tc.advanceAfterPausedUnstaged {
								wantPartial = "item work feature unstaged partial resolution"
							}
							if got := readFile(t, filepath.Join(f.info.Path, "feature.txt")); !strings.Contains(got, "upstream conflict v2") || !strings.Contains(got, wantPartial) || !strings.Contains(got, "<<<<<<<") {
								t.Fatalf("retried paused rebase conflict missing target B or partial resolution content: %q", got)
							}
						}
						if got := runGit(t, f.info.Path, "show", "refs/heads/"+f.info.Branch+":feature.txt"); got != "item work\n" {
							t.Fatalf("retried paused rebase lost branch checkpoint commit content: %q", got)
						}
					}
					if tc.dirtyStaged {
						if got := runGit(t, f.info.Path, "show", ":staged-pending.txt"); got != "pending staged edit\n" {
							t.Fatalf("paused rebase conflict index lost staged edit: %q", got)
						}
						if got := readFile(t, filepath.Join(f.info.Path, "staged-pending.txt")); got != "pending staged edit\n" {
							t.Fatalf("paused rebase conflict worktree lost staged edit bytes: %q", got)
						}
					}
					if tc.dirtyUnstaged {
						if got := readFile(t, filepath.Join(f.info.Path, "README.md")); got != "pending unstaged edit\n" {
							t.Fatalf("paused rebase conflict worktree lost unstaged edit: %q", got)
						}
					}
				} else {
					if _, ancErr := runGitAt(t.Context(), f.info.Path, "merge-base", "--is-ancestor", currentBase, headAfter); ancErr != nil {
						t.Fatalf("conflict HEAD %s does not descend from current base %s: %v", headAfter, currentBase, ancErr)
					}
					if result.HeadSHA != headAfter {
						t.Fatalf("conflict result.HeadSHA = %s, want %s", result.HeadSHA, headAfter)
					}
					if tc.advanceAfterUnmergedWithStagedAdd {
						if got := readFile(t, filepath.Join(f.info.Path, "target-b.txt")); got != "target b content\n" {
							t.Fatalf("retried unmerged checkout missing target B content: %q", got)
						}
						if got := readFile(t, filepath.Join(f.info.Path, "staged-addition.txt")); got != "newly staged addition\n" {
							t.Fatalf("retried unmerged checkout lost staged addition worktree content: %q", got)
						}
						if got := runGit(t, f.info.Path, "show", ":staged-addition.txt"); got != "newly staged addition\n" {
							t.Fatalf("retried unmerged checkout lost staged addition index content: %q", got)
						}
						if got := strings.TrimSpace(runGit(t, f.info.Path, "diff", "--cached", "--name-only", "--", "staged-addition.txt")); got != "staged-addition.txt" {
							t.Fatalf("retried unmerged checkout did not keep staged-addition.txt staged: %q", got)
						}
						if got := readFile(t, filepath.Join(f.info.Path, "renamed-feature.txt")); got != "item work\n" {
							t.Fatalf("retried unmerged checkout lost staged rename destination worktree content: %q", got)
						}
						if got := runGit(t, f.info.Path, "show", ":renamed-feature.txt"); got != "item work\n" {
							t.Fatalf("retried unmerged checkout lost staged rename destination index content: %q", got)
						}
						if _, statErr := os.Stat(filepath.Join(f.info.Path, "feature.txt")); !errors.Is(statErr, os.ErrNotExist) {
							t.Fatalf("retried unmerged checkout kept staged rename source in worktree: stat err = %v", statErr)
						}
						if indexed := strings.TrimSpace(runGit(t, f.info.Path, "ls-files", "--", "feature.txt")); indexed != "" {
							t.Fatalf("retried unmerged checkout kept staged rename source in index: %q", indexed)
						}
						if got := strings.TrimSpace(runGit(t, f.info.Path, "diff", "--cached", "--no-renames", "--name-status", "--", "feature.txt")); got != "D\tfeature.txt" {
							t.Fatalf("retried unmerged checkout lost staged deletion half of rename: %q", got)
						}
					}
				}
				if tc.patchIDEquivalentConflict {
					got := readFile(t, filepath.Join(f.info.Path, "feature.txt"))
					if !strings.Contains(got, "return \"two words\"") || !strings.Contains(got, "<<<<<<<") {
						t.Fatalf("patch-ID equivalent conflict lost checkpoint content or markers: %q", got)
					}
					if rebaseHeadContent := runGit(t, f.info.Path, "show", "REBASE_HEAD:feature.txt"); rebaseHeadContent != "return \"two words\"\n" {
						t.Fatalf("REBASE_HEAD:feature.txt = %q, want checkpoint literal", rebaseHeadContent)
					}
				}
				if tc.dirtyFileReplacedByDir {
					if got := readFile(t, filepath.Join(f.info.Path, "gate-update.txt")); got != "new gate script\n" {
						t.Fatalf("tracked file replaced by directory missing current base update: %q", got)
					}
					if got := readFile(t, filepath.Join(f.info.Path, "feature.txt")); got != "item work\n" {
						t.Fatalf("tracked file replaced by directory lost checkpoint commit work: %q", got)
					}
					if got := readFile(t, filepath.Join(f.info.Path, "README.md", "new-work.txt")); got != "uncommitted directory file bytes\n" {
						t.Fatalf("tracked file replaced by directory lost new file bytes: %q", got)
					}
				}
				if tc.mergeCommitOnlyFile {
					if got := readFile(t, filepath.Join(f.info.Path, "merge-only.txt")); got != "merge resolution file\n" {
						t.Fatalf("merge conflict lost merge-only file: %q", got)
					}
					if got := readFile(t, filepath.Join(f.info.Path, "side.txt")); got != "side branch work\n" {
						t.Fatalf("merge conflict lost side branch file: %q", got)
					}
					if pausedRebaseConflict {
						if got := readFile(t, filepath.Join(f.info.Path, "feature.txt")); !strings.Contains(got, "<<<<<<<") {
							t.Fatalf("merge conflict missing conflict markers: %q", got)
						}
					}
				}
				if tc.untrackedTargetCollision {
					if tc.untrackedNestedOuterSymlink {
						wantOuterTarget := "dest"
						if tc.interruptAfterRebase {
							wantOuterTarget = externalSymlinkDest
						}
						if got := runGit(t, f.info.Path, "show", "HEAD:outer"); got != wantOuterTarget {
							t.Fatalf("nested outer symlink collision HEAD:outer = %q, want %q", got, wantOuterTarget)
						}
						if got := readFile(t, filepath.Join(f.info.Path, "outer", "inner", "local.txt")); got != "local nested untracked bytes\n" {
							t.Fatalf("nested outer symlink collision lost local bytes: %q", got)
						}
						if tc.interruptAfterRebase {
							if got := readFile(t, filepath.Join(externalSymlinkDest, "inner", "local.txt")); got != "external symlink destination file original\n" {
								t.Fatalf("nested outer symlink collision damaged external symlink destination file: %q", got)
							}
						} else if got := readFile(t, filepath.Join(f.info.Path, "dest", "inner")); got != "symlink destination file original\n" {
							t.Fatalf("nested outer symlink collision damaged symlink destination file: %q", got)
						}
					} else if tc.untrackedTargetSymlink {
						if got := runGit(t, f.info.Path, "show", "HEAD:target-tracked.txt"); got != "symlink-dest.txt" {
							t.Fatalf("untracked target symlink collision HEAD:target-tracked.txt = %q, want symlink-dest.txt", got)
						}
						info, statErr := os.Lstat(filepath.Join(f.info.Path, "target-tracked.txt"))
						if statErr != nil {
							t.Fatalf("lstat target-tracked.txt: %v", statErr)
						}
						if !info.Mode().IsRegular() {
							t.Fatalf("untracked target symlink collision mode = %v, want regular file", info.Mode())
						}
						if got := readFile(t, filepath.Join(f.info.Path, "symlink-dest.txt")); got != "symlink target original\n" {
							t.Fatalf("untracked target symlink collision overwrote symlink destination: %q", got)
						}
						if got := readFile(t, filepath.Join(f.info.Path, "target-tracked.txt")); got != "local untracked bytes\n" {
							t.Fatalf("untracked target collision overwrote local bytes: %q", got)
						}
					} else if tc.untrackedTargetPathspec {
						if got := runGit(t, f.info.Path, "show", "HEAD:"+pathspecCollisionName); got != "upstream pathspec tracked bytes\n" {
							t.Fatalf("untracked target pathspec collision HEAD:%s = %q, want upstream pathspec tracked bytes", pathspecCollisionName, got)
						}
						if got := readFile(t, filepath.Join(f.info.Path, pathspecCollisionName)); got != "local pathspec untracked bytes\n" {
							t.Fatalf("untracked target pathspec collision lost %s bytes: %q", pathspecCollisionName, got)
						}
						if got := readFile(t, filepath.Join(f.info.Path, "draft")); got != "local draft untracked bytes\n" {
							t.Fatalf("untracked target pathspec collision lost draft bytes: %q", got)
						}
					} else if tc.untrackedTargetEncoded {
						if got := runGit(t, f.info.Path, "show", "HEAD:encoded.u16"); got != "upstream encoded\n" {
							t.Fatalf("untracked target encoded collision HEAD:encoded.u16 = %q, want upstream encoded", got)
						}
						gotBytes, readErr := os.ReadFile(filepath.Join(f.info.Path, "encoded.u16"))
						if readErr != nil {
							t.Fatalf("read encoded.u16: %v", readErr)
						}
						if !bytes.Equal(gotBytes, localUTF16LE) {
							t.Fatalf("untracked target encoded collision encoded.u16 = %x, want raw UTF-16LE %x", gotBytes, localUTF16LE)
						}
					} else {
						if got := runGit(t, f.info.Path, "show", "HEAD:target-tracked.txt"); got != "upstream tracked bytes\n" {
							t.Fatalf("untracked target collision HEAD:target-tracked.txt = %q, want upstream tracked bytes", got)
						}
						if got := readFile(t, filepath.Join(f.info.Path, "target-tracked.txt")); got != "local untracked bytes\n" {
							t.Fatalf("untracked target collision overwrote local bytes: %q", got)
						}
					}
				}
				if tc.dirtyBinaryConflict {
					if _, ancErr := runGitAt(t.Context(), f.info.Path, "merge-base", "--is-ancestor", currentBase, headAfter); ancErr != nil {
						t.Fatalf("binary conflict HEAD %s does not descend from current base %s: %v", headAfter, currentBase, ancErr)
					}
					if got := runGit(t, f.info.Path, "show", ":staged-pending.txt"); got != "pending staged edit\n" {
						t.Fatalf("binary conflict lost unrelated staged edit: %q", got)
					}
					stages := runGit(t, f.info.Path, "ls-files", "--stage", "--", "asset.bin")
					if !strings.Contains(stages, "100644 "+baseBinaryOID+" 1\tasset.bin") ||
						!strings.Contains(stages, "100644 "+targetBinaryOID+" 2\tasset.bin") ||
						!strings.Contains(stages, "100644 "+localBinaryOID+" 3\tasset.bin") {
						t.Fatalf("binary conflict stages = %q, want base=%s target=%s local=%s", stages, baseBinaryOID, targetBinaryOID, localBinaryOID)
					}
					wtBytes, readErr := os.ReadFile(filepath.Join(f.info.Path, "asset.bin"))
					if readErr != nil {
						t.Fatalf("read conflicted binary worktree file: %v", readErr)
					}
					if !bytes.Equal(wtBytes, targetBinary) {
						t.Fatalf("binary conflict worktree bytes = %x, want target %x", wtBytes, targetBinary)
					}
					if tc.itemCommit {
						if got := readFile(t, filepath.Join(f.info.Path, "feature.txt")); got != "item work\n" {
							t.Fatalf("binary conflict lost checkpoint commit work: %q", got)
						}
					}
				}
				if tc.dirtyConflict {
					got := readFile(t, filepath.Join(f.info.Path, "README.md"))
					wantLocal := "conflicting local edit"
					if tc.dirtySameFileStagedAndUnstaged {
						wantLocal = "same-file unstaged edit"
						if staged := runGit(t, f.info.Path, "show", ":3:README.md"); staged != "same-file staged edit\n" {
							t.Fatalf("dirty conflict index stage 3 lost staged bytes: %q", staged)
						}
					}
					if !strings.Contains(got, "<<<<<<<") || !strings.Contains(got, "upstream conflicting readme") || !strings.Contains(got, wantLocal) {
						t.Fatalf("dirty conflict missing target/local content or conflict markers: %q", got)
					}
					if tc.itemCommit && !tc.advanceAfterUnmergedWithStagedAdd {
						if got := readFile(t, filepath.Join(f.info.Path, "feature.txt")); got != "item work\n" {
							t.Fatalf("dirty conflict lost checkpoint commit work: %q", got)
						}
					}
					if tc.dirtyStaged {
						if got := readFile(t, filepath.Join(f.info.Path, "staged-pending.txt")); got != "pending staged edit\n" {
							t.Fatalf("dirty conflict lost staged edit: %q", got)
						}
					}
					_, finalizeErr := f.backend.FinalizeNativeWork(t.Context(), f.info, issue, validate)
					var incomplete *SourceFinalizationIncomplete
					if !errors.As(finalizeErr, &incomplete) || incomplete.Status != MergePrepareStatusConflict {
						t.Fatalf("FinalizeNativeWork() on unresolved dirty conflict err = %v, want conflict incomplete", finalizeErr)
					}
					return
				}
				_, finalizeErr := f.backend.FinalizeNativeWork(t.Context(), f.info, issue, validate)
				var incomplete *SourceFinalizationIncomplete
				if !errors.As(finalizeErr, &incomplete) || incomplete.Status != MergePrepareStatusConflict {
					t.Fatalf("FinalizeNativeWork() on stale required base err = %v, want conflict incomplete", finalizeErr)
				}
				if tc.skipConflictAndVerify {
					for range 5 {
						active, pErr := rebaseInProgress(t.Context(), f.info.Path)
						if pErr != nil {
							t.Fatalf("rebaseInProgress: %v", pErr)
						}
						if !active {
							break
						}
						_, _ = runGitAt(t.Context(), f.info.Path, "-c", "commit.gpgsign=false", "rebase", "--skip")
					}
					if active, pErr := rebaseInProgress(t.Context(), f.info.Path); pErr != nil || active {
						t.Fatalf("expected skipped conflicting rebase to finish, active=%t err=%v", active, pErr)
					}
					headAfterSkip := strings.TrimSpace(runGit(t, f.info.Path, "rev-parse", "HEAD"))
					if headAfterSkip == currentBase {
						t.Fatalf("expected kept.txt commit above current base %s, got HEAD == base", currentBase)
					}
					if _, statErr := os.Stat(filepath.Join(f.info.Path, "extra.txt")); !os.IsNotExist(statErr) {
						t.Fatalf("expected skipped conflicting commit to drop extra.txt, stat err = %v", statErr)
					}
					headBeforeTree := strings.TrimSpace(runGit(t, f.info.Path, "rev-parse", headBefore+"^{tree}"))
					retainedIssue := issue
					retainedIssue.RetainPhaseCheckout = true
					retainedIssue.PhaseSource = &tracker.NativePhaseReceipt{
						Branch:  f.info.Branch,
						HeadSHA: headBefore,
						TreeSHA: headBeforeTree,
					}
					if verifyErr := f.backend.VerifyItemPhaseCheckout(t.Context(), f.info, retainedIssue); !errors.Is(verifyErr, ErrItemPhaseSource) {
						t.Fatalf("VerifyItemPhaseCheckout() after skipped conflicting rebase error = %v, want ErrItemPhaseSource", verifyErr)
					}
				}
				if tc.dirtyConflictedSymlink {
					gotTarget, linkErr := os.Readlink(filepath.Join(f.info.Path, "feature.txt"))
					if linkErr != nil {
						t.Fatalf("readlink conflicted symlink edit: %v", linkErr)
					}
					if gotTarget != "saved-symlink-target.txt" {
						t.Fatalf("conflicted symlink target = %q, want %q", gotTarget, "saved-symlink-target.txt")
					}
					if stages := strings.TrimSpace(runGit(t, f.info.Path, "ls-files", "--unmerged", "--", "feature.txt")); stages == "" {
						t.Fatalf("expected feature.txt to remain unmerged in index after symlink conflict replay")
					}
					if _, pending, pErr := reworkdirty.LoadPending(t.Context(), f.info.Path); pErr != nil || pending {
						t.Fatalf("expected pending snapshot ref to be cleared after replay: pending=%t err=%v", pending, pErr)
					}
				}
				if tc.dirtyTrackedDirReplacedBySymlink {
					if got := readFile(t, filepath.Join(f.info.Path, "dest", "child.txt")); got != "symlink destination child original\n" {
						t.Fatalf("symlink destination dest/child.txt was modified: got %q", got)
					}
					if got := readFile(t, filepath.Join(f.info.Path, "dest", "second.txt")); got != "symlink destination second original\n" {
						t.Fatalf("symlink destination dest/second.txt was modified: got %q", got)
					}
					if got := readFile(t, filepath.Join(f.info.Path, "outer", "child.txt")); got != "saved staged child edit\n" {
						t.Fatalf("saved staged child edit lost: got %q", got)
					}
					if got := readFile(t, filepath.Join(f.info.Path, "outer", "second.txt")); got != "saved unstaged second edit\n" {
						t.Fatalf("saved unstaged second edit lost: got %q", got)
					}
					if got := runGit(t, f.info.Path, "show", "HEAD:outer"); got != "dest" {
						t.Fatalf("HEAD:outer = %q, want dest", got)
					}
					for _, p := range []string{"outer", "outer/child.txt", "outer/second.txt"} {
						if stages := strings.TrimSpace(runGit(t, f.info.Path, "ls-files", "--unmerged", "--", p)); stages == "" {
							t.Fatalf("expected %s to be unmerged in index after parent symlink collision", p)
						}
					}
					if _, pending, pErr := reworkdirty.LoadPending(t.Context(), f.info.Path); pErr != nil || pending {
						t.Fatalf("expected pending snapshot ref to be cleared after replay: pending=%t err=%v", pending, pErr)
					}
				}
				if tc.resolveConflictKeepTarget {
					for range 5 {
						active, pErr := rebaseInProgress(t.Context(), f.info.Path)
						if pErr != nil {
							t.Fatalf("rebaseInProgress: %v", pErr)
						}
						if !active {
							break
						}
						runGit(t, f.info.Path, "checkout", "--ours", "--", "feature.txt")
						runGit(t, f.info.Path, "add", "feature.txt")
						_, _ = runGitAt(t.Context(), f.info.Path, "-c", "commit.gpgsign=false", "-c", "core.editor=true", "rebase", "--continue")
					}
					if active, pErr := rebaseInProgress(t.Context(), f.info.Path); pErr != nil || active {
						t.Fatalf("expected target-kept conflicting rebase to finish, active=%t err=%v", active, pErr)
					}
					if got := readFile(t, filepath.Join(f.info.Path, "feature.txt")); got != "upstream conflict\n" {
						t.Fatalf("feature.txt = %q, want upstream conflict content", got)
					}
					if got := readFile(t, filepath.Join(f.info.Path, "extra.txt")); got != "separate file in conflicting commit\n" {
						t.Fatalf("extra.txt = %q, want clean checkpoint file preserved", got)
					}
					headBeforeTree := strings.TrimSpace(runGit(t, f.info.Path, "rev-parse", headBefore+"^{tree}"))
					retainedIssue := issue
					retainedIssue.RetainPhaseCheckout = true
					retainedIssue.PhaseSource = &tracker.NativePhaseReceipt{
						Branch:  f.info.Branch,
						HeadSHA: headBefore,
						TreeSHA: headBeforeTree,
					}
					if verifyErr := f.backend.VerifyItemPhaseCheckout(t.Context(), f.info, retainedIssue); verifyErr != nil {
						t.Fatalf("VerifyItemPhaseCheckout() after target-kept conflict resolution error = %v", verifyErr)
					}
				}
				if tc.resolveConflictAndVerify {
					for step := 0; step < 5; step++ {
						active, pErr := rebaseInProgress(t.Context(), f.info.Path)
						if pErr != nil {
							t.Fatalf("rebaseInProgress: %v", pErr)
						}
						if !active {
							break
						}
						writeCheckpointFile(t, f.info.Path, "feature.txt", fmt.Sprintf("resolved on current base step %d\n", step))
						runGit(t, f.info.Path, "add", "feature.txt")
						_, _ = runGitAt(t.Context(), f.info.Path, "-c", "commit.gpgsign=false", "-c", "core.editor=true", "rebase", "--continue")
					}
					if active, pErr := rebaseInProgress(t.Context(), f.info.Path); pErr != nil || active {
						t.Fatalf("expected conflicting rebase to finish, active=%t err=%v", active, pErr)
					}
					headBeforeTree := strings.TrimSpace(runGit(t, f.info.Path, "rev-parse", headBefore+"^{tree}"))
					retainedIssue := issue
					retainedIssue.RetainPhaseCheckout = true
					retainedIssue.PhaseSource = &tracker.NativePhaseReceipt{
						Branch:  f.info.Branch,
						HeadSHA: headBefore,
						TreeSHA: headBeforeTree,
					}
					if verifyErr := f.backend.VerifyItemPhaseCheckout(t.Context(), f.info, retainedIssue); verifyErr != nil {
						t.Fatalf("VerifyItemPhaseCheckout() after completed conflicting rebase error = %v", verifyErr)
					}
				}
				return
			}

			if tc.wantRebased {
				if headAfter == headBefore {
					t.Fatalf("expected rebase to advance HEAD beyond %s", headBefore)
				}
				if _, ancErr := runGitAt(t.Context(), f.info.Path, "merge-base", "--is-ancestor", currentBase, headAfter); ancErr != nil {
					t.Fatalf("rebased HEAD %s does not descend from current base %s: %v", headAfter, currentBase, ancErr)
				}
				if tc.advanceAfterPausedCleanRebase {
					if active, pErr := rebaseInProgress(t.Context(), f.info.Path); pErr != nil || active {
						t.Fatalf("clean rebase after paused rebase left rebaseInProgress=(%t, %v), want false", active, pErr)
					}
					if got := readFile(t, filepath.Join(f.info.Path, "target-b.txt")); got != "target b content\n" {
						t.Fatalf("clean rebase after paused rebase missing target B content: %q", got)
					}
					if got := runGit(t, f.info.Path, "show", "HEAD:feature.txt"); got != "item work\n" {
						t.Fatalf("clean rebase after paused rebase HEAD:feature.txt = %q, want %q", got, "item work\n")
					}
					if tc.advanceAfterPausedDeleted {
						if _, statErr := os.Stat(filepath.Join(f.info.Path, "feature.txt")); !os.IsNotExist(statErr) {
							t.Fatalf("clean rebase after paused rebase restored deleted feature.txt, stat err = %v", statErr)
						}
					} else if got := readFile(t, filepath.Join(f.info.Path, "feature.txt")); got != "upstream conflict\n" {
						t.Fatalf("clean rebase after paused rebase lost saved unstaged resolution matching paused HEAD: got %q, want %q", got, "upstream conflict\n")
					}
				} else if got := readFile(t, filepath.Join(f.info.Path, "feature.txt")); got != "item work\n" {
					t.Fatalf("rebased worktree lost item work: %q", got)
				}
				if tc.mergeCommitOnlyFile {
					if got := readFile(t, filepath.Join(f.info.Path, "side.txt")); got != "side branch work\n" {
						t.Fatalf("rebased merge checkpoint lost side work: %q", got)
					}
					if got := readFile(t, filepath.Join(f.info.Path, "merge-only.txt")); got != "merge resolution file\n" {
						t.Fatalf("rebased merge checkpoint lost merge-only file: %q", got)
					}
				}
				if !tc.advanceAfterPausedCleanRebase {
					if got := readFile(t, filepath.Join(f.info.Path, "gate-update.txt")); got != "new gate script\n" {
						t.Fatalf("rebased worktree missing current base update: %q", got)
					}
				}
				if tc.dirtyStaged {
					if got := runGit(t, f.info.Path, "show", ":staged-pending.txt"); got != "pending staged edit\n" {
						t.Fatalf("rebased index lost staged edit: %q", got)
					}
					if got := readFile(t, filepath.Join(f.info.Path, "staged-pending.txt")); got != "pending staged edit\n" {
						t.Fatalf("rebased worktree lost staged edit bytes: %q", got)
					}
				}
				if tc.dirtyUnstaged {
					if got := readFile(t, filepath.Join(f.info.Path, "README.md")); got != "pending unstaged edit\n" {
						t.Fatalf("rebased worktree lost unstaged edit: %q", got)
					}
				}
				if tc.dirtySameFileStagedAndUnstaged {
					if got := runGit(t, f.info.Path, "show", ":README.md"); got != "same-file staged edit\n" {
						t.Fatalf("rebased index lost same-file staged edit: %q", got)
					}
					if got := readFile(t, filepath.Join(f.info.Path, "README.md")); got != "same-file unstaged edit\n" {
						t.Fatalf("rebased worktree lost same-file unstaged edit: %q", got)
					}
				}
				if tc.dirtyUnstagedTargetChmod {
					if got := readFile(t, filepath.Join(f.info.Path, "README.md")); got != "pending unstaged edit\n" {
						t.Fatalf("rebased worktree lost unstaged edit: %q", got)
					}
					stat, statErr := os.Lstat(filepath.Join(f.info.Path, "README.md"))
					if statErr != nil {
						t.Fatalf("stat README.md: %v", statErr)
					}
					if stat.Mode().Perm()&0o111 == 0 {
						t.Fatalf("rebased worktree lost target executable mode on README.md: mode=%o", stat.Mode().Perm())
					}
				}
				if tc.dirtyStagedDeleteReplaced {
					if got := strings.TrimSpace(runGit(t, f.info.Path, "diff", "--cached", "--name-status", "--", "README.md")); got != "D\tREADME.md" {
						t.Fatalf("rebased index lost staged deletion: %q", got)
					}
					if got := readFile(t, filepath.Join(f.info.Path, "README.md")); got != "untracked replacement bytes\n" {
						t.Fatalf("rebased worktree lost replacement bytes: %q", got)
					}
					status := runGit(t, f.info.Path, "status", "--porcelain=v1", "--", "README.md")
					if !strings.Contains(status, "D  README.md\n") || !strings.Contains(status, "?? README.md\n") {
						t.Fatalf("rebased status = %q, want both staged deletion and untracked replacement", status)
					}
				}
				return
			}

			if tc.wantFastForwarded {
				if headAfter != currentBase {
					t.Fatalf("fast-forwarded HEAD = %s, want %s", headAfter, currentBase)
				}
				if got := readFile(t, filepath.Join(f.info.Path, "gate-update.txt")); got != "new gate script\n" {
					t.Fatalf("fast-forwarded worktree missing current base update: %q", got)
				}
				if tc.dirtyUnstaged {
					if got := readFile(t, filepath.Join(f.info.Path, "README.md")); got != "pending unstaged edit\n" {
						t.Fatalf("fast-forwarded worktree lost unstaged edit: %q", got)
					}
				}
				return
			}

			if headAfter != headBefore {
				t.Fatalf("unexpected HEAD change: got %s, want %s", headAfter, headBefore)
			}
		})
	}
}

func TestFinalizeNativeWorkFirstAttemptMergeConflictCheck(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		removeRemote bool
		advanceFile  string
		advanceBody  string
		wantConflict bool
	}{
		{
			name:        "clean first attempt ahead of base succeeds",
			advanceFile: "disjoint.txt",
			advanceBody: "remote disjoint change\n",
		},
		{
			name:         "conflicting first attempt returns conflict incomplete",
			advanceFile:  "feature.txt",
			advanceBody:  "remote conflicting change\n",
			wantConflict: true,
		},
		{
			name:         "first attempt without remote degrades cleanly",
			removeRemote: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newLandingFixture(t)
			if tc.removeRemote {
				runGit(t, f.info.Path, "remote", "remove", "origin")
			}
			if tc.advanceFile != "" {
				writeCheckpointFile(t, f.source, tc.advanceFile, tc.advanceBody)
				runGit(t, f.source, "add", tc.advanceFile)
				runGit(t, f.source, "commit", "-m", "advance base")
				runGit(t, f.source, "push", "origin", "main")
			}
			issue := f.issue
			issue.NativeRework = false
			issue.NoChangeNeeded = false

			base, err := f.backend.FinalizeNativeWork(t.Context(), f.info, issue, func(context.Context) error { return nil })
			if tc.wantConflict {
				var incomplete *SourceFinalizationIncomplete
				if !errors.As(err, &incomplete) || incomplete.Status != MergePrepareStatusConflict {
					t.Fatalf("FinalizeNativeWork() = (%q, %v), want conflict SourceFinalizationIncomplete", base, err)
				}
				return
			}
			if err != nil || base != "" {
				t.Fatalf("FinalizeNativeWork() = (%q, %v), want (\"\", nil)", base, err)
			}
		})
	}
}

func TestFinalizeNativeWorkNoChangeAheadOfBase(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		noChangeNeeded bool
		wantIncomplete bool
	}{
		{name: "no-change with commits ahead returns SourceFinalizationIncomplete", noChangeNeeded: true, wantIncomplete: true},
		{name: "normal completion with commits ahead succeeds", noChangeNeeded: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newLandingFixture(t)
			issue := f.issue
			issue.NativeRework = true
			issue.NoChangeNeeded = tc.noChangeNeeded

			base, err := f.backend.FinalizeNativeWork(t.Context(), f.info, issue, func(context.Context) error { return nil })
			if tc.wantIncomplete {
				var incomplete *SourceFinalizationIncomplete
				if !errors.As(err, &incomplete) || !incomplete.NoChangeAhead || incomplete.BaseRef != "main" {
					t.Fatalf("FinalizeNativeWork() = (%q, %v), want NoChangeAhead SourceFinalizationIncomplete for main", base, err)
				}
				if !errors.Is(err, ErrMergeResolutionInvalid) {
					t.Fatalf("FinalizeNativeWork() err = %v, want ErrMergeResolutionInvalid", err)
				}
				if err.Error() != "no-change completion has commits ahead of base" {
					t.Fatalf("FinalizeNativeWork() err.Error() = %q", err.Error())
				}
				return
			}
			if err != nil || base == "" {
				t.Fatalf("FinalizeNativeWork() = (%q, %v), want non-empty base and nil error", base, err)
			}
		})
	}
}

func encodeUTF16LE(s string) []byte {
	out := make([]byte, len(s)*2)
	for i := range len(s) {
		out[i*2] = s[i]
		out[i*2+1] = 0
	}
	return out
}

func waitForWorktreeLockWaiter(ctx context.Context, path string, want int, early func() error) error {
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		worktreeOperationLocks.Lock()
		entry := worktreeOperationLocks.byPath[worktreeOperationKey(path)]
		refs := 0
		if entry != nil {
			refs = entry.refs
		}
		worktreeOperationLocks.Unlock()
		if refs >= want {
			return nil
		}
		if err := early(); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for worktree lock waiter: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}
