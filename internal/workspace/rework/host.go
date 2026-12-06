package rework

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/internal/model"
)

type PreparationReason string

const (
	PreparationFailed           PreparationReason = "preparation_failed"
	PreparationDirtyWorktree    PreparationReason = "dirty_worktree"
	PreparationRebaseInProgress PreparationReason = "rebase_in_progress"
	PreparationSigningFailed    PreparationReason = "signing_failed"
	PreparationFetchFailed      PreparationReason = "fetch_failed"
	PreparationGitFailed        PreparationReason = "git_failed"
)

type PreparationError struct {
	Reason PreparationReason
	Err    error
}

func (e *PreparationError) Error() string {
	return "rework preparation failed: " + string(e.Reason)
}

func (e *PreparationError) Unwrap() error {
	return e.Err
}

type SourceFinalizationIncomplete struct {
	Status model.MergePrepareStatus
}

func (e *SourceFinalizationIncomplete) Error() string {
	if e.Status == model.MergePrepareStatusConflict {
		return "source finalization has unresolved rebase conflicts"
	}
	return "source finalization has uncommitted changes"
}

func (*SourceFinalizationIncomplete) Unwrap() error { return model.ErrMergeResolutionInvalid }

type Options struct {
	Remote       string
	TargetBranch string
}

type Result struct {
	ConflictPaths []string
	BaseSHA       string
	HeadSHA       string
	Status        model.MergePrepareStatus
	Message       string
}

type RecoveryHead struct {
	HeadSHA              string
	WorkspaceFingerprint string
}

type Issue struct {
	Identifier             string
	ProgressBaseRef        string
	PublicationRepository  string
	NativeRework           bool
	NoChangeNeeded         bool
	HasReleaseDelivery     bool
	ReleaseDeliveryBaseSHA string
	HasSource              bool
	SourceVersionBaseSHA   string
	SourceVersionHeadSHA   string
	HasCheckpoint          bool
}

type Host struct {
	SigningFailureMarker string

	NormalizeInfo                func(info model.Info) (model.Info, error)
	InfoForIssue                 func() (model.Info, error)
	ValidateCreatedWorktree      func(ctx context.Context, path string) error
	AcquireWorktreeOperation     func(ctx context.Context, path string) (func(), error)
	RunCommit                    func(ctx context.Context, path string, env []string, args ...string) (string, error)
	RecoveryState                func(ctx context.Context, info model.Info) (RecoveryHead, error)
	CaptureDiffStat              func(ctx context.Context, path string, includeIndex bool) (string, error)
	WorkspaceRecoveryFingerprint func(parts ...string) string
	EnsureHeadRefDirs            func(ctx context.Context, path string) error
	RefuseProtected              func(reason string) error
	FetchAndBindCheckpoint       func(ctx context.Context, info model.Info) (isTransaction bool, matches func(context.Context, string) bool, err error)
	FetchCheckpointForRestore    func(ctx context.Context) (treeSHA string, isTransaction bool, matches func(context.Context, string) bool, err error)
}

func ClassifyPreparationError(err error, signingFailureMarker string) error {
	if err == nil {
		return nil
	}
	var preparationErr *PreparationError
	if errors.As(err, &preparationErr) {
		return err
	}
	reason := PreparationFailed
	var commandErr *gitexec.CommandError
	if errors.As(err, &commandErr) {
		reason = PreparationGitFailed
		output := commandErr.Output
		switch {
		case strings.Contains(output, "cannot rebase: You have unstaged changes"), strings.Contains(output, "Your index contains uncommitted changes"), strings.Contains(output, "you have staged changes in your working tree"):
			reason = PreparationDirtyWorktree
		case (signingFailureMarker != "" && strings.Contains(output, signingFailureMarker)), strings.Contains(output, "gpg failed to sign the data"), strings.Contains(output, "signing failed:"):
			reason = PreparationSigningFailed
		case strings.Contains(output, "already a rebase-merge directory"), strings.Contains(output, "already a rebase-apply directory"), strings.Contains(output, "It looks like 'git am' is in progress"):
			reason = PreparationRebaseInProgress
		}
	}
	return &PreparationError{Reason: reason, Err: err}
}

func WorktreeDirty(ctx context.Context, path string) (bool, error) {
	status, err := gitexec.WithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "status", "--porcelain=v1", "-z", "--untracked-files=normal", "--ignore-submodules=none")
	return status != "", err
}

func reworkHasUnstagedChanges(ctx context.Context, path string) (bool, error) {
	unstaged, err := gitexec.WithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "diff", "--ignore-submodules=none", "--name-only", "-z")
	if err != nil || unstaged != "" {
		return unstaged != "", err
	}
	untracked, err := gitexec.WithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "ls-files", "--others", "--exclude-standard", "-z")
	return untracked != "", err
}

func RecordBase(ctx context.Context, path, requestedTarget, resolvedTarget, base string) error {
	if !gitexec.ValidHead(base) {
		return nil
	}
	targetRef := model.WorktreeReworkBranchRef(resolvedTarget)
	if _, err := gitexec.Run(ctx, path, "-c", "core.hooksPath="+os.DevNull, "update-ref", "--no-deref", targetRef, base); err != nil {
		return fmt.Errorf("record verified rework base: %w", err)
	}
	if strings.TrimSpace(requestedTarget) == "" && targetRef != model.WorktreeReworkDefaultRef {
		if _, err := gitexec.Run(ctx, path, "-c", "core.hooksPath="+os.DevNull, "symbolic-ref", model.WorktreeReworkDefaultRef, targetRef); err != nil {
			return fmt.Errorf("record verified rework target: %w", err)
		}
	}
	return nil
}

func (h *Host) resolveFetchRepository(ctx context.Context, path, remote string, issue Issue) (string, error) {
	if configured := strings.TrimSpace(issue.PublicationRepository); configured != "" {
		repository := gitexec.PublicationRepository(ctx, "", configured)
		if repository == "" {
			return "", h.RefuseProtected("the configured project publication repository cannot be resolved")
		}
		verifiedURL, err := gitexec.VerifyPublicationRemoteFetchURL(ctx, path, remote, repository)
		if err != nil {
			return "", h.RefuseProtected(err.Error())
		}
		return verifiedURL, nil
	}
	rawURL, err := gitexec.RunRemoteFetch(ctx, path, "remote", "get-url", remote)
	if err != nil {
		return "", &PreparationError{Reason: PreparationFetchFailed, Err: err}
	}
	fetchRepo := strings.TrimSuffix(rawURL, "\n")
	if err := gitexec.VerifyRemoteFetchDestination(ctx, path, fetchRepo); err != nil {
		return "", h.RefuseProtected(err.Error())
	}
	return fetchRepo, nil
}

func (h *Host) ResolveRemoteHeadTarget(ctx context.Context, path, remote string, issue Issue) (string, string, error) {
	if remote == "" {
		remote = gitexec.DefaultRemote
	}
	fetchRepo, err := h.resolveFetchRepository(ctx, path, remote, issue)
	if err != nil {
		return "", "", err
	}
	output, err := gitexec.ReadRemoteRefs(ctx, path, fetchRepo, true, "HEAD")
	if err != nil {
		return "", "", err
	}
	var headSHA string
	var branch string
	for line := range strings.SplitSeq(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "ref:" && fields[2] == "HEAD" && strings.HasPrefix(fields[1], "refs/heads/") {
			branch = strings.TrimPrefix(fields[1], "refs/heads/")
			continue
		}
		if len(fields) >= 2 && fields[1] == "HEAD" && gitexec.ValidHead(fields[0]) {
			headSHA = fields[0]
		}
	}
	return headSHA, branch, nil
}

func (h *Host) ResolveTargetBase(ctx context.Context, path string, issue Issue, opts Options) (string, string, error) {
	if issue.HasReleaseDelivery {
		return issue.ReleaseDeliveryBaseSHA, strings.TrimSpace(opts.TargetBranch), nil
	}
	remote := strings.TrimSpace(opts.Remote)
	if remote == "" {
		remote = gitexec.DefaultRemote
	}
	fetchRepo, err := h.resolveFetchRepository(ctx, path, remote, issue)
	if err != nil {
		return "", "", err
	}
	target := strings.TrimSpace(opts.TargetBranch)
	if target == "" {
		target, err = gitexec.IsolatedRemoteDefaultBranch(ctx, path, fetchRepo)
		if err != nil {
			return "", "", err
		}
	}
	base, err := gitexec.FetchRemoteBranch(ctx, path, remote, fetchRepo, target)
	if err != nil {
		return "", "", &PreparationError{Reason: PreparationFetchFailed, Err: err}
	}
	return base, target, nil
}

func verifyFinalizedWorktree(ctx context.Context, path string) error {
	dirty, err := WorktreeDirty(ctx, path)
	if err != nil {
		return err
	}
	if dirty {
		return &SourceFinalizationIncomplete{Status: model.MergePrepareStatusDirty}
	}
	return nil
}

func ConflictPaths(ctx context.Context, path string) ([]string, error) {
	output, err := gitexec.WithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "diff", "--name-only", "--diff-filter=U", "-z")
	if err != nil {
		return nil, err
	}
	if output == "" {
		return nil, nil
	}
	return strings.Split(strings.TrimSuffix(output, "\x00"), "\x00"), nil
}

func (h *Host) reworkRebaseResult(ctx context.Context, path string, rebaseErr error) (Result, error) {
	conflicts, err := ConflictPaths(ctx, path)
	if err != nil {
		return Result{}, errors.Join(rebaseErr, err)
	}
	if len(conflicts) != 0 {
		return Result{Status: model.MergePrepareStatusConflict, ConflictPaths: conflicts, Message: "Resolve and stage the paused rebase source conflicts: " + strings.Join(conflicts, ", ")}, nil
	}
	if rebaseErr != nil {
		classified := ClassifyPreparationError(rebaseErr, h.SigningFailureMarker)
		var preparationErr *PreparationError
		if errors.As(classified, &preparationErr) && preparationErr.Reason == PreparationDirtyWorktree {
			return Result{Status: model.MergePrepareStatusDirty, Message: "Preserve the retained source changes and finish the rebase."}, nil
		}
		return Result{}, classified
	}
	head, err := gitexec.Run(ctx, path, "rev-parse", "HEAD")
	if err != nil {
		return Result{}, err
	}
	return Result{Status: model.MergePrepareStatusClean, HeadSHA: strings.TrimSpace(head)}, nil
}
