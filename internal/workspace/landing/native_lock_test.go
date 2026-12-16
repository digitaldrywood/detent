package landing

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/gitdiff"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
	"github.com/digitaldrywood/detent/internal/workspace/internal/model"
)

func TestNativeLandingSourceOperationLockNarrowed(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	remote := filepath.Join(tmp, "remote.git")
	source := filepath.Join(tmp, "source")
	root := filepath.Join(tmp, "workspaces")
	if err := os.MkdirAll(remote, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(source, 0o700); err != nil {
		t.Fatal(err)
	}
	gitfixture.Git(t, remote, "init", "--bare")
	gitfixture.Git(t, source, "init", "-b", "main")
	gitfixture.Git(t, source, "remote", "add", "origin", remote)
	gitfixture.Git(t, source, "config", "user.name", "Test")
	gitfixture.Git(t, source, "config", "user.email", "test@example.com")
	gitfixture.WriteFile(t, source, "README.md", "initial\n")
	gitfixture.Git(t, source, "add", "README.md")
	gitfixture.Git(t, source, "commit", "-m", "initial")
	gitfixture.Git(t, source, "push", "-u", "origin", "main")
	gitfixture.Git(t, remote, "symbolic-ref", "HEAD", "refs/heads/main")
	sourceBase := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))

	wtPath := filepath.Join(root, "dd-lock")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	gitfixture.Git(t, source, "worktree", "add", "-b", "detent/dd-lock", wtPath, sourceBase)
	gitfixture.WriteFile(t, wtPath, "feature.txt", "feature\n")
	gitfixture.Git(t, wtPath, "add", "feature.txt")
	gitfixture.Git(t, wtPath, "commit", "-m", "feature")
	head := strings.TrimSpace(gitfixture.Git(t, wtPath, "rev-parse", "HEAD"))
	tree := strings.TrimSpace(gitfixture.Git(t, wtPath, "rev-parse", "HEAD^{tree}"))

	gitfixture.WriteFile(t, source, "other.txt", "other\n")
	gitfixture.Git(t, source, "add", "other.txt")
	gitfixture.Git(t, source, "commit", "-m", "advance main")
	gitfixture.Git(t, source, "push", "origin", "main")

	pushStarted := filepath.Join(tmp, "push-started")
	pushContinue := filepath.Join(tmp, "push-continue")
	hookScript := "#!/bin/sh\ntouch '" + pushStarted + "'\nwhile [ ! -f '" + pushContinue + "' ]; do :; done\n"
	if err := os.WriteFile(filepath.Join(remote, "hooks", "pre-receive"), []byte(hookScript), 0o700); err != nil {
		t.Fatal(err)
	}

	var lockHeld atomic.Int32
	var acquireCount atomic.Int32
	var authorizeChecked atomic.Int32
	var validateChecked atomic.Int32
	var auditChecked atomic.Int32
	var pushChecked atomic.Bool

	host := &Host{
		Root:                   root,
		SourceRoot:             source,
		Logger:                 slog.New(slog.NewTextHandler(io.Discard, nil)),
		ValidationStageLanding: "landing",
		NormalizeInfo: func(info model.Info) (model.Info, error) {
			return info, nil
		},
		AcquireSourceOperation: func(ctx context.Context) (func(), error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			acquireCount.Add(1)
			lockHeld.Add(1)
			var released atomic.Bool
			return func() {
				if released.CompareAndSwap(false, true) {
					lockHeld.Add(-1)
				}
			}, nil
		},
		ValidateCreatedWorktree: func(context.Context, string) error { return nil },
		RepositoryURL:           func(context.Context, string) string { return remote },
		VerifyReviewTree:        func(context.Context, model.Info) error { return nil },
		WorkspaceOnExpectedBranch: func(context.Context, string, string) (bool, string, error) {
			return true, "detent/dd-lock", nil
		},
		RunGit: func(ctx context.Context, args ...string) (string, error) {
			return gitexec.Run(ctx, source, args...)
		},
		RunCommit: func(ctx context.Context, path string, env []string, args ...string) (string, error) {
			return gitexec.WithEnv(ctx, path, env, args...)
		},
		RunReviewCommand: func(ctx context.Context, _ model.Info, headSHA, command string) (gate.CommandResult, error) {
			if lockHeld.Load() != 0 {
				t.Error("AcquireSourceOperation held during validateLanding")
			}
			validateChecked.Add(1)
			return gate.CommandResult{Command: command, HeadSHA: headSHA, ExitCode: 0, DurationNS: int64(time.Millisecond)}, nil
		},
		IsGitWorkspace:   func(context.Context, string) bool { return true },
		IsSourceWorktree: func(context.Context, string) bool { return true },
		RemoveWorkspacePath: func(_, path string) error {
			return os.RemoveAll(path)
		},
	}

	probeCtx, cancelProbe := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, err := os.Stat(pushStarted); err == nil {
				if lockHeld.Load() != 0 {
					t.Error("AcquireSourceOperation held during git push")
				}
				pushChecked.Store(true)
				_ = os.WriteFile(pushContinue, []byte("ok\n"), 0o600)
				return
			}
			select {
			case <-probeCtx.Done():
				_ = os.WriteFile(pushContinue, []byte("abort\n"), 0o600)
				return
			default:
			}
		}
	}()
	defer func() {
		cancelProbe()
		_ = os.WriteFile(pushContinue, []byte("done\n"), 0o600)
		<-done
	}()

	now := time.Now().UTC()
	info := model.Info{Path: wtPath, Key: "dd-lock", Branch: "detent/dd-lock"}
	opts := LandOptions{
		Native:                true,
		HeadSHA:               head,
		SourceBaseSHA:         sourceBase,
		Method:                "rebase",
		TargetBranch:          "main",
		Message:               "Land feature",
		Repository:            remote,
		ValidationCommand:     "true",
		Validation:            &gate.CommandResult{Command: "true", HeadSHA: head, TreeSHA: tree, DurationNS: int64(time.Second)},
		SecurityAuditRequired: true,
		Authorize: func(context.Context) error {
			if lockHeld.Load() != 0 {
				t.Error("AcquireSourceOperation held during Authorize")
			}
			authorizeChecked.Add(1)
			return nil
		},
		SecurityAudit: func(_ context.Context, diff gitdiff.FileDiffs) (*tracker.SecurityAuditReview, error) {
			if lockHeld.Load() != 0 {
				t.Error("AcquireSourceOperation held during auditIntegratedLanding")
			}
			auditChecked.Add(1)
			return &tracker.SecurityAuditReview{
				Landing: true,
				Verdict: "pass",
				Run: securityaudit.Run{
					ID:                 1,
					InvocationID:       "lock-test-audit",
					ProjectID:          "project",
					Repository:         remote,
					BaseSHA:            diff.BaseSHA,
					HeadSHA:            diff.HeadSHA,
					ReviewerVersion:    securityaudit.ReviewerVersion,
					ReviewerDigest:     securityaudit.ReviewerDigest(),
					AuthenticationMode: "api_key",
					ExitStatus:         securityaudit.ExitStatusSuccess,
					OutputDigest:       securityaudit.OutputDigest("pass"),
					OutputBytes:        4,
					Verdict:            "pass",
					Summary:            "No findings",
					WorkerPID:          1,
					WorkerPGID:         1,
					WorkerStartedAt:    now,
					StartedAt:          now,
					CompletedAt:        now,
				},
			}, nil
		},
	}

	result, err := host.landNativeChange(t.Context(), info, Issue{}, opts)
	if err != nil {
		t.Fatalf("landNativeChange failed: %v", err)
	}
	if result.MergeSHA == "" {
		t.Fatal("expected non-empty MergeSHA")
	}
	if acquireCount.Load() == 0 {
		t.Fatal("expected AcquireSourceOperation to be acquired for local git metadata mutations")
	}
	if lockHeld.Load() != 0 {
		t.Fatalf("AcquireSourceOperation leaked: lockHeld=%d", lockHeld.Load())
	}
	if authorizeChecked.Load() < 2 {
		t.Fatalf("expected Authorize to be checked at least twice, got %d", authorizeChecked.Load())
	}
	if validateChecked.Load() != 1 {
		t.Fatalf("expected validateLanding to be checked once, got %d", validateChecked.Load())
	}
	if auditChecked.Load() != 1 {
		t.Fatalf("expected auditIntegratedLanding to be checked once, got %d", auditChecked.Load())
	}
	if !pushChecked.Load() {
		t.Fatal("expected pre-push hook to verify lock was released during git push")
	}
}
