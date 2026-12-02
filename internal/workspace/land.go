package workspace

import (
	"context"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/landing"
)

type Lander interface {
	LandChange(context.Context, Info, Issue, LandOptions) (LandResult, error)
}

type LandingWorkspaceCleaner interface {
	CleanupLanding(context.Context, Info, Issue) error
}

type GitHubPRLander interface {
	LandChangeViaGitHub(context.Context, Info, Issue, LandOptions) (LandResult, error)
}

type IntegrationVerifier interface {
	VerifyIntegratedChange(context.Context, Info, Issue, LandOptions, string, string) (LandResult, error)
}

type LandingConflictResolver interface {
	InspectLandingConflict(context.Context, Info, Issue, LandOptions) (string, bool, error)
	ResolveLandingConflict(context.Context, Info, Issue, LandOptions, func(context.Context, string, []string) error) (LandingResolution, error)
}

type (
	GitHubRESTClient          = landing.GitHubRESTClient
	LandOptions               = landing.LandOptions
	LandResult                = landing.LandResult
	LandRefusal               = landing.LandRefusal
	GitHubPublication         = landing.GitHubPublication
	GitHubPublicationPush     = landing.GitHubPublicationPush
	LandingResolution         = landing.LandingResolution
	ReviewConversation        = landing.ReviewConversation
	ReviewConversationComment = landing.ReviewConversationComment
)

const (
	LandRefusalHeadMoved            = landing.LandRefusalHeadMoved
	LandRefusalMissingHead          = landing.LandRefusalMissingHead
	LandRefusalConflict             = landing.LandRefusalConflict
	LandRefusalNothing              = landing.LandRefusalNothing
	LandRefusalProtected            = landing.LandRefusalProtected
	LandRefusalBaseMoved            = landing.LandRefusalBaseMoved
	ReviewConversationsRefusalText  = landing.ReviewConversationsRefusalText
	ReviewConversationsResolvedText = landing.ReviewConversationsResolvedText
	landingConflictOpenFlags        = landing.ConflictOpenFlags
)

var ErrLandingConflictUnresolved = landing.ErrLandingConflictUnresolved

func issueForLanding(issue Issue) landing.Issue {
	return landing.Issue{
		Landing:            issue.Landing,
		RetainedLanding:    issue.RetainedLanding,
		Terminal:           issue.Terminal,
		LandedHeadSHA:      issue.LandedHeadSHA,
		PullRequestHeadSHA: issue.PullRequestHeadSHA,
		PullRequestBranch:  issue.PullRequestBranch,
		PullRequestNumber:  issue.PullRequestNumber,
	}
}

func (l *LocalGit) landingHost(issue Issue) *landing.Host {
	return &landing.Host{
		Root:                   l.root,
		SourceRoot:             l.sourceRoot,
		Logger:                 l.logger,
		AfterCreateHook:        l.hooks.AfterCreate,
		BeforeRunHook:          l.hooks.BeforeRun,
		Uses:                   l.uses,
		ValidationStageLanding: ValidationStageLanding,
		NormalizeInfo: func(info Info) (Info, error) {
			return l.normalizeInfo(info, issue)
		},
		AcquireSourceOperation: l.acquireSourceOperation,
		LockCreate: func() func() {
			l.createMu.Lock()
			return l.createMu.Unlock
		},
		Head: func(ctx context.Context, info Info) (string, error) {
			return l.Head(ctx, info, issue)
		},
		VerifyReviewTree: func(ctx context.Context, info Info) error {
			return l.VerifyReviewTree(ctx, info, issue)
		},
		FetchReviewHead: func(ctx context.Context, path, fallbackBranch string, review landing.Issue) (string, error) {
			reviewIssue := issue
			reviewIssue.PullRequestNumber = review.PullRequestNumber
			reviewIssue.PullRequestHeadSHA = review.PullRequestHeadSHA
			reviewIssue.PullRequestBranch = review.PullRequestBranch
			return fetchReviewHead(ctx, path, fallbackBranch, reviewIssue)
		},
		RunGit:    l.runGit,
		RunCommit: l.runCommit,
		RunBaseCommand: func(ctx context.Context, info Info, head, base, command string) (gate.CommandResult, error) {
			validationIssue := issue
			validationIssue.preparedValidationPath = info.Path
			validationIssue.PullRequestHeadSHA = head
			return l.RunBaseCommand(ctx, info, validationIssue, base, command)
		},
		RunReviewCommand: func(ctx context.Context, info Info, head, command string) (gate.CommandResult, error) {
			validationIssue := issue
			validationIssue.preparedValidationPath = info.Path
			validationIssue.PullRequestHeadSHA = head
			return l.RunReviewCommand(ctx, info, validationIssue, command)
		},
		ExecuteHook: func(ctx context.Context, name, command string, info Info) error {
			return l.executeHook(ctx, name, command, info, issue)
		},
		IsGitWorkspace:            l.isGitWorkspace,
		IsSourceWorktree:          l.isSourceWorktree,
		WorkspaceOnExpectedBranch: l.workspaceOnExpectedBranch,
		BranchExists:              l.branchExists,
		ReleaseBranchHolders:      l.releaseBranchHolders,
		AddWorktreeWithPrune:      l.addWorktreeWithPrune,
		ValidateCreatedWorktree:   l.validateCreatedWorktree,
		WorkspacePathForIssue: func(key string) (string, error) {
			return l.workspacePathForIssue(issue, key)
		},
		CleanupWorkspace: func(ctx context.Context, info Info) error {
			_, err := l.cleanupWorkspace(ctx, info, issue)
			return err
		},
		RemoveOwnershipRecord:   l.removeOwnershipRecord,
		RemoveWorkspacePath:     removeWorkspacePath,
		EnsurePrivateDirs:       ensurePrivateDirectories,
		SplitCheckoutIssueKey:   splitCheckoutIssueKey,
		RepositoryURL:           RepositoryURL,
		AttributeCommandFailure: AttributeCommandFailure,
		NewValidationError: func(stage string, result gate.CommandResult, err error) error {
			return newValidationError(stage, result, err)
		},
		WorktreeCreationError: func(err error) error {
			return &worktreeCreationError{err: err}
		},
	}
}

func (l *LocalGit) CleanupLanding(ctx context.Context, info Info, issue Issue) error {
	return l.landingHost(issue).CleanupLanding(ctx, info, issueForLanding(issue))
}

func (l *LocalGit) LandChange(ctx context.Context, info Info, issue Issue, opts LandOptions) (LandResult, error) {
	return l.landingHost(issue).LandChange(ctx, info, issueForLanding(issue), opts)
}

func (l *LocalGit) VerifyIntegratedChange(ctx context.Context, info Info, issue Issue, opts LandOptions, head, base string) (LandResult, error) {
	return l.landingHost(issue).VerifyIntegratedChange(ctx, info, issueForLanding(issue), opts, head, base)
}

func (l *LocalGit) PrepareGitHubPublication(ctx context.Context, info Info, issue Issue, opts LandOptions) (GitHubPublication, error) {
	return l.landingHost(issue).PrepareGitHubPublication(ctx, info, issueForLanding(issue), opts)
}

func (l *LocalGit) GitHubPublicationIdentity(ctx context.Context, info Info, issue Issue, opts LandOptions) (GitHubPublication, error) {
	return l.landingHost(issue).GitHubPublicationIdentity(ctx, info, issueForLanding(issue), opts)
}

func (l *LocalGit) LandChangeViaGitHub(ctx context.Context, info Info, issue Issue, opts LandOptions) (LandResult, error) {
	return l.landingHost(issue).LandChangeViaGitHub(ctx, info, issueForLanding(issue), opts)
}

func (l *LocalGit) InspectLandingConflict(ctx context.Context, info Info, issue Issue, opts LandOptions) (string, bool, error) {
	return l.landingHost(issue).InspectLandingConflict(ctx, info, issueForLanding(issue), opts)
}

func (l *LocalGit) ResolveLandingConflict(ctx context.Context, info Info, issue Issue, opts LandOptions, resolve func(context.Context, string, []string) error) (LandingResolution, error) {
	return l.landingHost(issue).ResolveLandingConflict(ctx, info, issueForLanding(issue), opts, resolve)
}

func (l *LocalGit) createLandingWorktree(ctx context.Context, info Info, issue Issue) (Info, bool, error) {
	return l.landingHost(issue).CreateLandingWorktree(ctx, info, issueForLanding(issue))
}

func (l *LocalGit) verifyLandingWorktree(ctx context.Context, info Info, issue Issue, opts LandOptions) error {
	return l.landingHost(issue).VerifyLandingWorktree(ctx, info, issueForLanding(issue), opts)
}

func (l *LocalGit) removeLandingWorktree(ctx context.Context, sourceRoot, staging string) error {
	return l.landingHost(Issue{}).RemoveLandingWorktree(ctx, sourceRoot, staging)
}

func VerifyNoChangeBase(ctx context.Context, repository, target, reviewedBase string) (LandResult, error) {
	return landing.VerifyNoChangeBase(ctx, repository, target, reviewedBase)
}

func RecordLanding(ctx context.Context, info Info, head string, result LandResult) error {
	return landing.RecordLanding(ctx, info, head, result)
}

func ForgetLanding(ctx context.Context, info Info) error {
	return landing.ForgetLanding(ctx, info)
}

func GitHubLandingMergeabilityRefusal(method, path string, err error) bool {
	return landing.GitHubLandingMergeabilityRefusal(method, path, err)
}

func ValidationCoversHead(receipt *gate.CommandResult, command, head string) bool {
	return landing.ValidationCoversHead(receipt, command, head)
}

func ReviewConversationsResolved(detail string) bool {
	return landing.ReviewConversationsResolved(detail)
}

func ReviewConversationsRefusal(reason string) bool {
	return landing.ReviewConversationsRefusal(reason)
}

func ReadReviewConversations(ctx context.Context, client GitHubRESTClient, opts LandOptions) ([]ReviewConversation, error) {
	return landing.ReadReviewConversations(ctx, client, opts)
}

func ResolveReviewConversation(ctx context.Context, client GitHubRESTClient, opts LandOptions, threadID, disposition, evidence string) error {
	return landing.ResolveReviewConversation(ctx, client, opts, threadID, disposition, evidence)
}

func VerifyLandingIncorporation(ctx context.Context, proof tracker.LandingIncorporation, pack []byte) error {
	return landing.VerifyLandingIncorporation(ctx, proof, pack)
}

func refuse(kind, reason string) error {
	return landing.Refuse(kind, reason)
}

func githubLandingRepository(repository string) (string, string, bool) {
	return landing.GitHubLandingRepository(repository)
}

func isLandingWorkspacePath(path string) bool {
	return landing.IsLandingWorkspacePath(path)
}

func preserveLandingRecord(ctx context.Context, workspacePath string) error {
	return landing.PreserveLandingRecord(ctx, workspacePath)
}
