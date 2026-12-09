package workspace

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/tracker"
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
		name                      string
		requireCurrentBase        bool
		advanceBase               bool
		itemCommit                bool
		mergeCommitOnlyFile       bool
		dirtyStaged               bool
		dirtyUnstaged             bool
		dirtyStagedDeleteReplaced bool
		dirtyFileReplacedByDir    bool
		dirtyConflict             bool
		untrackedTargetCollision  bool
		patchIDEquivalentConflict bool
		interruptAfterReset       bool
		interruptAfterRebase      bool
		conflict                  bool
		staleFence                bool
		wantStatus                MergePrepareStatus
		wantRebased               bool
		wantFastForwarded         bool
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
			name:                "stale base with conflicting merge checkpoint reports conflict and preserves head",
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
			name:               "stale base with conflicting uncommitted edit restores edit and reports conflict",
			requireCurrentBase: true,
			advanceBase:        true,
			dirtyConflict:      true,
			conflict:           true,
			wantStatus:         MergePrepareStatusConflict,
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
			name:               "stale base with conflict leaves paused rebase on current base and reports conflict",
			requireCurrentBase: true,
			advanceBase:        true,
			itemCommit:         true,
			conflict:           true,
			wantStatus:         MergePrepareStatusConflict,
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
			oldBase := strings.TrimSpace(runGit(t, f.remote, "rev-parse", "refs/heads/main"))

			if tc.itemCommit {
				itemContent := "item work\n"
				if tc.patchIDEquivalentConflict {
					runGit(t, f.info.Path, "reset", "--hard", oldBase)
					itemContent = "return \"two words\"\n"
				}
				writeCheckpointFile(t, f.info.Path, "feature.txt", itemContent)
				runGit(t, f.info.Path, "add", "feature.txt")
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
				writeCheckpointFile(t, f.info.Path, "README.md", "conflicting local edit\n")
			}
			if tc.untrackedTargetCollision {
				writeCheckpointFile(t, f.info.Path, "target-tracked.txt", "local untracked bytes\n")
			}

			currentBase := oldBase
			if tc.advanceBase {
				if tc.dirtyConflict {
					writeCheckpointFile(t, f.source, "README.md", "upstream conflicting readme\n")
					runGit(t, f.source, "add", "README.md")
					runGit(t, f.source, "commit", "-m", "upstream conflict readme")
				} else if tc.untrackedTargetCollision {
					writeCheckpointFile(t, f.source, "target-tracked.txt", "upstream tracked bytes\n")
					runGit(t, f.source, "add", "target-tracked.txt")
					runGit(t, f.source, "commit", "-m", "upstream tracks local untracked path")
				} else if tc.patchIDEquivalentConflict {
					writeCheckpointFile(t, f.source, "feature.txt", "return \"twowords\"\n")
					runGit(t, f.source, "add", "feature.txt")
					runGit(t, f.source, "commit", "-m", "upstream patch-id equivalent literal")
				} else if tc.conflict && !tc.dirtyFileReplacedByDir {
					writeCheckpointFile(t, f.source, "feature.txt", "upstream conflict\n")
					runGit(t, f.source, "add", "feature.txt")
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

			if tc.interruptAfterReset || tc.interruptAfterRebase {
				if tc.interruptAfterReset {
					f.backend.reworkAfterResetHook = func(context.Context) error {
						f.backend.reworkAfterResetHook = nil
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
				linearRebaseConflict := tc.itemCommit && !tc.mergeCommitOnlyFile && !tc.dirtyConflict && !tc.untrackedTargetCollision && !tc.dirtyFileReplacedByDir
				paused, pErr := rebaseInProgress(t.Context(), f.info.Path)
				if pErr != nil || paused != linearRebaseConflict {
					t.Fatalf("conflict rebaseInProgress = (%t, %v), want %t", paused, pErr, linearRebaseConflict)
				}
				wantConflictPath := "feature.txt"
				if tc.dirtyConflict || tc.dirtyFileReplacedByDir {
					wantConflictPath = "README.md"
				} else if tc.untrackedTargetCollision {
					wantConflictPath = "target-tracked.txt"
				}
				if len(result.ConflictPaths) == 0 || result.ConflictPaths[0] != wantConflictPath {
					t.Fatalf("ConflictPaths = %v, want [%s]", result.ConflictPaths, wantConflictPath)
				}
				if linearRebaseConflict {
					if _, ancErr := runGitAt(t.Context(), f.info.Path, "merge-base", "--is-ancestor", currentBase, headAfter); ancErr != nil {
						t.Fatalf("linear rebase conflict HEAD %s does not descend from current base %s: %v", headAfter, currentBase, ancErr)
					}
					if branchHead := strings.TrimSpace(runGit(t, f.info.Path, "rev-parse", "refs/heads/"+f.info.Branch)); branchHead != headBefore {
						t.Fatalf("linear rebase conflict mutated branch ref from %s to %s", headBefore, branchHead)
					}
				} else if headAfter != headBefore {
					t.Fatalf("conflict changed HEAD from %s to %s", headBefore, headAfter)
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
					if got := readFile(t, filepath.Join(f.info.Path, "README.md", "new-work.txt")); got != "uncommitted directory file bytes\n" {
						t.Fatalf("tracked file replaced by directory lost new file bytes: %q", got)
					}
					return
				}
				if tc.mergeCommitOnlyFile {
					if got := readFile(t, filepath.Join(f.info.Path, "merge-only.txt")); got != "merge resolution file\n" {
						t.Fatalf("merge conflict lost merge-only file: %q", got)
					}
				}
				if tc.untrackedTargetCollision {
					if got := readFile(t, filepath.Join(f.info.Path, "target-tracked.txt")); got != "local untracked bytes\n" {
						t.Fatalf("untracked target collision overwrote local bytes: %q", got)
					}
					return
				}
				if tc.dirtyConflict {
					if got := readFile(t, filepath.Join(f.info.Path, "README.md")); got != "conflicting local edit\n" {
						t.Fatalf("dirty conflict lost pending edit: %q", got)
					}
					return
				}
				_, finalizeErr := f.backend.FinalizeNativeWork(t.Context(), f.info, issue, validate)
				var incomplete *SourceFinalizationIncomplete
				if !errors.As(finalizeErr, &incomplete) || incomplete.Status != MergePrepareStatusConflict {
					t.Fatalf("FinalizeNativeWork() on stale required base err = %v, want conflict incomplete", finalizeErr)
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
				if got := readFile(t, filepath.Join(f.info.Path, "feature.txt")); got != "item work\n" {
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
				if got := readFile(t, filepath.Join(f.info.Path, "gate-update.txt")); got != "new gate script\n" {
					t.Fatalf("rebased worktree missing current base update: %q", got)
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
