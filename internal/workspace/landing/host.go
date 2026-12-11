package landing

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/hookproc"
	"github.com/digitaldrywood/detent/internal/workspace/internal/model"
)

const (
	autoBranchPrefix          = "detent/"
	defaultGitRemote          = gitexec.DefaultRemote
	workspaceCommandWaitDelay = gitexec.WaitDelay
)

type Issue struct {
	Landing            *LandOptions
	RetainedLanding    bool
	Terminal           bool
	LandedHeadSHA      string
	PullRequestHeadSHA string
	PullRequestBranch  string
	PullRequestNumber  int
}

type Host struct {
	Root                   string
	SourceRoot             string
	Logger                 *slog.Logger
	AfterCreateHook        string
	BeforeRunHook          string
	Uses                   *hookproc.Registry
	ValidationStageLanding string

	NormalizeInfo              func(info model.Info) (model.Info, error)
	AcquireSourceOperation     func(ctx context.Context) (func(), error)
	LockCreate                 func() func()
	Head                       func(ctx context.Context, info model.Info) (string, error)
	VerifyReviewTree           func(ctx context.Context, info model.Info) error
	FetchReviewHead            func(ctx context.Context, path, fallbackBranch string, issue Issue) (string, error)
	RunGit                     func(ctx context.Context, args ...string) (string, error)
	RunCommit                  func(ctx context.Context, path string, env []string, args ...string) (string, error)
	RunBaseCommand             func(ctx context.Context, info model.Info, head, base, command string) (gate.CommandResult, error)
	RunReviewCommand           func(ctx context.Context, info model.Info, head, command string) (gate.CommandResult, error)
	ExecuteHook                func(ctx context.Context, name, command string, info model.Info) error
	IsGitWorkspace             func(ctx context.Context, path string) bool
	IsSourceWorktree           func(ctx context.Context, path string) bool
	WorkspaceOnExpectedBranch  func(ctx context.Context, path, branch string) (bool, string, error)
	BranchExists               func(ctx context.Context, branch string) (bool, error)
	ReleaseBranchHolders       func(ctx context.Context, branch, targetPath string) error
	AddWorktreeWithPrune       func(ctx context.Context, add func() error) error
	ValidateCreatedWorktree    func(ctx context.Context, path string) error
	WorkspacePathForIssue      func(key string) (string, error)
	CleanupWorkspace           func(ctx context.Context, info model.Info) error
	RecordOwnership            func(ctx context.Context, path string) error
	RemoveOwnershipRecord      func(path string) error
	VerifyOwnedLandingWorktree func(ctx context.Context, staging string) error
	RemoveOwnedLandingWorktree func(ctx context.Context, workspacePath, staging string) error
	RemoveWorkspacePath        func(root, path string) error
	EnsurePrivateDirs          func(base, path string) error
	SplitCheckoutIssueKey      func(key string) (string, string)
	RepositoryURL              func(ctx context.Context, path string) string
	AttributeCommandFailure    func(result *gate.CommandResult, base string, reproduction gate.CommandResult, err error)
	NewValidationError         func(stage string, result gate.CommandResult, err error) error
	WorktreeCreationError      func(err error) error
}

func runGitAt(ctx context.Context, dir string, args ...string) (string, error) {
	return gitexec.Run(ctx, dir, args...)
}

func runGitAtWithInput(ctx context.Context, dir string, env []string, output bool, input string, args ...string) (string, error) {
	return gitexec.WithInput(ctx, dir, env, output, input, args...)
}

func commandErrorOutput(err error) string  { return gitexec.ErrorOutput(err) }
func validLandingHead(head string) bool    { return gitexec.ValidHead(head) }
func changeSourceScratch() (string, error) { return gitexec.Scratch() }

func (opts LandOptions) publicationRepository(ctx context.Context) string {
	return gitexec.PublicationRepository(ctx, "", cmp.Or(opts.PublicationRepository, opts.Repository))
}

func landingPublicationRepository(ctx context.Context, path, remote string, opts LandOptions) (string, error) {
	repository := opts.publicationRepository(ctx)
	if err := gitexec.VerifyPublicationRemote(ctx, path, remote, repository); err != nil {
		return repository, Refuse(LandRefusalProtected, err.Error())
	}
	return repository, nil
}

func gitCommonDir(ctx context.Context, dir string) (string, error) {
	output, err := gitexec.WithEnvCapture(ctx, dir, nil, true, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	commonDir := strings.TrimSpace(output)
	if commonDir == "" {
		return "", errors.New("git common dir is empty")
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(dir, commonDir)
	}
	return filepath.Clean(commonDir), nil
}
