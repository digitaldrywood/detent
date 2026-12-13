package workspace

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/internal/model"
	"github.com/digitaldrywood/detent/internal/workspace/reviewcommand"
)

var ErrMergeResolutionInvalid = model.ErrMergeResolutionInvalid

func (l *LocalGit) PrepareMerge(
	ctx context.Context,
	info Info,
	issue Issue,
	opts MergePrepareOptions,
) (MergePrepareResult, error) {
	normalized, err := l.normalizeInfo(info, issue)
	if err != nil {
		return MergePrepareResult{}, err
	}
	if opts.VerifyResolution {
		return l.prepareResolvedMerge(ctx, normalized, issue, opts)
	}
	release, err := l.acquireSourceOperation(ctx)
	if err != nil {
		return MergePrepareResult{}, fmt.Errorf("wait for source repository operation: %w", err)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	remote := strings.TrimSpace(opts.Remote)
	if remote == "" {
		remote = defaultGitRemote
	}
	targetBranch := strings.TrimSpace(opts.TargetBranch)
	if targetBranch == "" {
		targetBranch, err = remoteDefaultBranch(ctx, normalized.Path, remote)
		if err != nil {
			return MergePrepareResult{}, fmt.Errorf("resolve remote default branch: %w", err)
		}
	}
	targetRef := remote + "/" + targetBranch
	fetchRefspec := "+refs/heads/" + targetBranch + ":refs/remotes/" + targetRef

	if _, err := runGitAt(ctx, normalized.Path, "fetch", remote, fetchRefspec); err != nil {
		return MergePrepareResult{}, errors.Join(
			fmt.Errorf("git fetch %s %s: %w", remote, fetchRefspec, err),
			abortRebaseIfInProgress(ctx, normalized.Path),
		)
	}
	branch := strings.TrimSpace(normalized.PublishBranch())
	if branch == "" {
		return MergePrepareResult{}, errors.New("workspace branch is required for merge fast-path push")
	}
	remoteHead, remoteBranchExists, err := remoteBranchHead(ctx, normalized.Path, remote, branch)
	if err != nil {
		return MergePrepareResult{}, errors.Join(
			fmt.Errorf("inspect remote branch %s/%s: %w", remote, branch, err),
			abortRebaseIfInProgress(ctx, normalized.Path),
		)
	}
	localHead, err := readGitAt(ctx, normalized.Path, "rev-parse", "HEAD")
	if err != nil {
		return MergePrepareResult{}, errors.Join(
			fmt.Errorf("inspect local branch head: %w", err),
			abortRebaseIfInProgress(ctx, normalized.Path),
		)
	}
	if remoteBranchExists {
		if err := mergeRemoteAncestor(ctx, normalized.Path, remote, remoteHead, strings.TrimSpace(localHead)); err != nil {
			if errors.Is(err, ErrMergeResolutionInvalid) {
				return rejectMergeHistory(ctx, normalized.Path, remoteHead, err)
			}
			return MergePrepareResult{}, err
		}
	}
	if remoteBranchExists && strings.TrimSpace(localHead) != remoteHead && strings.TrimSpace(opts.ExpectedRemoteHead) != "" {
		if _, err := runGitAt(ctx, normalized.Path, "merge-base", "--is-ancestor", targetRef, strings.TrimSpace(localHead)); err != nil {
			var commandErr *CommandError
			if errors.As(err, &commandErr) && commandErr.ExitCode == 1 {
				return MergePrepareResult{Status: MergePrepareStatusConflict, Message: "unpublished local head requires merge-fallback resolution of the current target"}, nil
			}
			return MergePrepareResult{}, fmt.Errorf("inspect unpublished head target ancestry: %w", err)
		}
		release()
		release = nil
		opts.VerifyResolution = true
		return l.prepareResolvedMerge(ctx, normalized, issue, opts)
	}
	originalHead := strings.TrimSpace(localHead)
	if _, err := l.runCommit(ctx, normalized.Path, nil, "rebase", targetRef); err != nil {
		conflicts, conflictErr := readGitAt(ctx, normalized.Path, "diff", "--name-only", "--diff-filter=U", "-z")
		var conflictPaths []string
		if conflictErr == nil && conflicts != "" {
			conflictPaths = strings.Split(strings.TrimSuffix(conflicts, "\x00"), "\x00")
		}
		abortErr := abortRebaseIfInProgress(ctx, normalized.Path)
		if abortErr != nil {
			return MergePrepareResult{}, errors.Join(
				fmt.Errorf("git rebase %s: %w", targetRef, err),
				abortErr,
			)
		}
		subjects, subjectErr := mergeTargetCommitSubjects(ctx, normalized.Path, originalHead, targetRef, conflictPaths)
		if subjectErr != nil {
			subjects = nil
		}
		return MergePrepareResult{
			TargetCommitSubjects: subjects,
			ConflictPaths:        conflictPaths,
			Status:               MergePrepareStatusConflict,
			Message:              commandErrorOutput(err),
		}, nil
	}

	diffStat, err := l.DiffStat(ctx, normalized, issue)
	if err != nil {
		return MergePrepareResult{}, errors.Join(
			fmt.Errorf("workspace diff stat after rebase: %w", err),
			abortRebaseIfInProgress(ctx, normalized.Path),
		)
	}
	if !diffStat.IsEmpty() {
		return MergePrepareResult{Status: MergePrepareStatusDirty, DiffStat: diffStat}, nil
	}

	localHead, err = readGitAt(ctx, normalized.Path, "rev-parse", "HEAD")
	if err != nil {
		return MergePrepareResult{}, fmt.Errorf("inspect rebased head: %w", err)
	}
	localHead = strings.TrimSpace(localHead)
	validated := false
	if opts.ValidateHead && strings.TrimSpace(opts.ValidationCommand) != "" {
		// The gate can run for many minutes; other workspaces of this source
		// repository must not wait on it.
		release()
		release = nil
		if err := l.validateMergeResolution(ctx, normalized, issue, opts.ValidationCommand); err != nil {
			if ctx.Err() != nil {
				return MergePrepareResult{}, err
			}
			return l.restoreAfterFailedGate(ctx, normalized, originalHead, err)
		}
		release, err = l.acquireSourceOperation(ctx)
		if err != nil {
			return MergePrepareResult{}, fmt.Errorf("wait for source repository operation: %w", err)
		}
		current, err := readGitAt(ctx, normalized.Path, "rev-parse", "HEAD")
		if err != nil {
			return MergePrepareResult{}, fmt.Errorf("inspect validated head: %w", err)
		}
		after, err := l.DiffStat(ctx, normalized, issue)
		if err != nil {
			return MergePrepareResult{}, fmt.Errorf("workspace diff stat after gate: %w", err)
		}
		if strings.TrimSpace(current) != localHead || !after.IsEmpty() {
			return MergePrepareResult{}, fmt.Errorf("%w: workspace changed while the gate ran", ErrMergeResolutionInvalid)
		}
		validated = true
	}
	headChanged := !remoteBranchExists || !strings.EqualFold(localHead, strings.TrimSpace(remoteHead))
	pushArgs := []string{"push"}
	if remoteBranchExists {
		pushArgs = append(pushArgs, "--force-with-lease=refs/heads/"+branch+":"+remoteHead)
	}
	pushArgs = append(pushArgs, remote, localHead+":refs/heads/"+branch)
	if _, err := runGitAt(ctx, normalized.Path, pushArgs...); err != nil {
		return MergePrepareResult{}, errors.Join(
			fmt.Errorf("git %s: %w", strings.Join(pushArgs, " "), err),
			abortRebaseIfInProgress(ctx, normalized.Path),
		)
	}
	return MergePrepareResult{Status: MergePrepareStatusClean, DiffStat: diffStat, HeadChanged: headChanged, HeadSHA: localHead, Validated: validated}, nil
}

// restoreAfterFailedGate puts the branch back on its published head after the
// configured gate failed on the rebased one, and reports a conflict so the
// merge-fallback turn resolves the integration and the validated push path
// re-runs the gate before anything is published.
func (l *LocalGit) restoreAfterFailedGate(ctx context.Context, info Info, originalHead string, gateErr error) (MergePrepareResult, error) {
	release, err := l.acquireSourceOperation(ctx)
	if err != nil {
		return MergePrepareResult{}, errors.Join(gateErr, fmt.Errorf("wait for source repository operation: %w", err))
	}
	defer release()
	if _, err := runGitAt(ctx, info.Path, "reset", "--keep", originalHead); err != nil {
		return MergePrepareResult{}, errors.Join(gateErr, fmt.Errorf("restore published head after gate failure: %w", err))
	}
	return MergePrepareResult{
		Status:  MergePrepareStatusConflict,
		Message: "The configured gate failed on the branch rebased onto the current target:\n" + gateErr.Error(),
	}, nil
}

func abortRebaseIfInProgress(ctx context.Context, workspacePath string) error {
	inProgress, err := rebaseInProgress(ctx, workspacePath)
	if err != nil {
		return err
	}
	if !inProgress {
		return nil
	}
	if _, err := runGitAt(ctx, workspacePath, "rebase", "--abort"); err != nil {
		return fmt.Errorf("git rebase --abort: %w", err)
	}
	return nil
}

func rebaseInProgress(ctx context.Context, workspacePath string) (bool, error) {
	return gitexec.RebaseInProgress(ctx, workspacePath)
}

func (l *LocalGit) prepareResolvedMerge(ctx context.Context, info Info, issue Issue, opts MergePrepareOptions) (MergePrepareResult, error) {
	remote := strings.TrimSpace(opts.Remote)
	if remote == "" {
		remote = defaultGitRemote
	}
	target := strings.TrimSpace(opts.TargetBranch)
	if target == "" {
		var err error
		target, err = remoteDefaultBranch(ctx, info.Path, remote)
		if err != nil {
			return MergePrepareResult{}, err
		}
	}
	head, base, remoteHead, err := l.resolvedMergeHeads(ctx, info, issue, remote, target)
	if err != nil {
		return MergePrepareResult{}, err
	}
	if remoteHead != strings.TrimSpace(opts.ExpectedRemoteHead) && remoteHead != head {
		return MergePrepareResult{}, fmt.Errorf("%w: remote branch changed before merge-fallback validation", ErrMergeResolutionInvalid)
	}
	if err := mergeRemoteAncestor(ctx, info.Path, remote, remoteHead, head); err != nil {
		if errors.Is(err, ErrMergeResolutionInvalid) {
			return rejectMergeHistory(ctx, info.Path, remoteHead, err)
		}
		return MergePrepareResult{}, err
	}
	if err := l.validateMergeResolution(ctx, info, issue, opts.ValidationCommand); err != nil {
		return MergePrepareResult{}, err
	}
	currentHead, currentBase, currentRemote, err := l.resolvedMergeHeads(ctx, info, issue, remote, target)
	if err != nil {
		return MergePrepareResult{}, err
	}
	if currentHead != head || currentBase != base || currentRemote != remoteHead {
		return MergePrepareResult{}, fmt.Errorf("%w: local head, target base, or remote branch changed during merge-fallback validation", ErrMergeResolutionInvalid)
	}
	if _, err := runGitAt(ctx, info.Path, "push", remote, head+":refs/heads/"+info.PublishBranch()); err != nil {
		return MergePrepareResult{}, fmt.Errorf("push validated merge resolution: %w", err)
	}
	return MergePrepareResult{Status: MergePrepareStatusClean, HeadSHA: head, HeadChanged: remoteHead != head, Validated: strings.TrimSpace(opts.ValidationCommand) != ""}, nil
}

func (l *LocalGit) resolvedMergeHeads(ctx context.Context, info Info, issue Issue, remote, target string) (string, string, string, error) {
	release, err := l.acquireSourceOperation(ctx)
	if err != nil {
		return "", "", "", err
	}
	defer release()
	branch, err := readGitAt(ctx, info.Path, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return "", "", "", err
	}
	if strings.TrimSpace(info.Branch) == "" || strings.TrimSpace(branch) != info.Branch {
		return "", "", "", fmt.Errorf("%w: merge resolution is not on the owned workspace branch", ErrMergeResolutionInvalid)
	}
	inProgress, err := rebaseInProgress(ctx, info.Path)
	if err != nil {
		return "", "", "", err
	}
	if inProgress {
		return "", "", "", fmt.Errorf("%w: merge resolution still has a rebase in progress", ErrMergeResolutionInvalid)
	}
	diff, err := l.DiffStat(ctx, info, issue)
	if err != nil {
		return "", "", "", err
	}
	if !diff.IsEmpty() {
		return "", "", "", fmt.Errorf("%w: merge resolution workspace is not source-clean", ErrMergeResolutionInvalid)
	}
	ref := "refs/remotes/" + remote + "/" + target
	if _, err := runGitAt(ctx, info.Path, "fetch", remote, "+refs/heads/"+target+":"+ref); err != nil {
		return "", "", "", err
	}
	base, err := readGitAt(ctx, info.Path, "rev-parse", ref)
	if err != nil {
		return "", "", "", err
	}
	head, err := readGitAt(ctx, info.Path, "rev-parse", "HEAD")
	if err != nil {
		return "", "", "", err
	}
	if _, err := runGitAt(ctx, info.Path, "merge-base", "--is-ancestor", strings.TrimSpace(base), strings.TrimSpace(head)); err != nil {
		var commandErr *CommandError
		if errors.As(err, &commandErr) && commandErr.ExitCode == 1 {
			err = errors.Join(ErrMergeResolutionInvalid, err)
		}
		return "", "", "", fmt.Errorf("merge resolution does not contain the current target branch: %w", err)
	}
	remoteHead, exists, err := remoteBranchHead(ctx, info.Path, remote, info.PublishBranch())
	if err != nil {
		return "", "", "", err
	}
	if !exists {
		return "", "", "", fmt.Errorf("%w: merge resolution remote branch is missing", ErrMergeResolutionInvalid)
	}
	return strings.TrimSpace(head), strings.TrimSpace(base), remoteHead, nil
}

func (l *LocalGit) validateMergeResolution(ctx context.Context, info Info, issue Issue, command string) error {
	if strings.TrimSpace(command) == "" {
		return nil
	}
	result, err := l.runValidationCommand(ctx, info, issue, command)
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		return newValidationError(ValidationStageMergeFallbackVerification, result, fmt.Errorf("exit status %d", result.ExitCode))
	}
	return nil
}

type ValidationProcess interface {
	Started(context.Context, procgroup.Identity) error
	Finished(context.Context, gate.CommandResult, error) error
}

type validationProcessOwnerKey struct{}
type ValidationProcessOwner func(context.Context, Info, Issue, string) (ValidationProcess, error)

func WithValidationProcessOwner(ctx context.Context, owner ValidationProcessOwner) context.Context {
	return context.WithValue(ctx, validationProcessOwnerKey{}, owner)
}

func ValidationProcessOwnerFromContext(ctx context.Context) ValidationProcessOwner {
	if ctx == nil {
		return nil
	}
	owner, ok := ctx.Value(validationProcessOwnerKey{}).(ValidationProcessOwner)
	if !ok {
		return nil
	}
	return owner
}

func WithAttemptWorkspace(ctx context.Context, attempt AttemptWorkspace) context.Context {
	if attempt == (AttemptWorkspace{}) {
		return ctx
	}
	ctx = context.WithValue(ctx, attemptWorkspaceContextKey{}, attempt)
	return commandshell.WithCommandStarter(ctx, startAttemptCommand)
}

func startAttemptCommand(ctx context.Context, cmd *exec.Cmd) (func() error, error) {
	if gitexec.IsLocalGitCommand(cmd) {
		gitexec.ApplyLocalIsolation(cmd)
		return procgroup.StartOwned(ctx, cmd)
	}
	if attempt := AttemptWorkspaceFromContext(ctx); attempt != (AttemptWorkspace{}) && attempt.Key() == "" {
		return nil, errors.New("native command requires an exact attempt")
	}
	owner := ValidationProcessOwnerFromContext(ctx)
	if owner == nil {
		return nil, errors.New("native command requires a fenced session owner")
	}
	process, err := owner(ctx, Info{Path: cmd.Dir}, Issue{}, "")
	if err != nil {
		return nil, err
	}
	if process == nil {
		return nil, errors.New("native command has no fenced session")
	}
	procgroup.Configure(ctx, cmd)
	var identity procgroup.Identity
	launch := procgroup.WithStartAcknowledgement(ctx, func(observed procgroup.Identity) error {
		identity = observed
		return process.Started(ctx, observed)
	})
	if err := procgroup.StartAuthorized(launch, cmd); err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), failedWorkspacePreservationTimeout)
		defer cancel()
		return nil, errors.Join(err, process.Finished(cleanup, gate.CommandResult{ExitCode: -1}, procgroup.StartRollbackCleanup(err)))
	}
	return func() error {
		runErr, cleanupErr := procgroup.WaitOwned(ctx, cmd, identity)
		if errors.Is(runErr, exec.ErrWaitDelay) && ctx.Err() == nil {
			runErr = nil
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), failedWorkspacePreservationTimeout)
		defer cancel()
		code := 0
		if runErr != nil {
			code = -1
		}
		return errors.Join(runErr, cleanupErr, process.Finished(cleanup, gate.CommandResult{ExitCode: code}, cleanupErr))
	}, nil
}

const ReviewSourcePageBytes = reviewcommand.SourcePageBytes

type ReviewOutputRange = reviewcommand.OutputRange

func WithReviewOutputRange(ctx context.Context, selection ReviewOutputRange) context.Context {
	return reviewcommand.WithOutputRange(ctx, selection)
}

func WithReviewOutputActivityObserver(ctx context.Context, observe func()) context.Context {
	return reviewcommand.WithOutputActivityObserver(ctx, observe)
}

func WithReviewExitActivityObserver(ctx context.Context, observe func()) context.Context {
	return reviewcommand.WithExitActivityObserver(ctx, observe)
}

type ReviewCommandRunner interface {
	RunReviewCommand(context.Context, Info, Issue, string) (gate.CommandResult, error)
}

type ReviewSourceReader interface {
	ReadReviewSource(context.Context, Info, Issue, string, []string, ReviewOutputRange) (gate.CommandResult, error)
}

type NoChangeReviewPreparer interface {
	PrepareNoChangeReview(context.Context, Info, Issue, string) (Info, Issue, func() error, error)
}

func AttributeCommandFailure(result *gate.CommandResult, base string, reproduction gate.CommandResult, err error) {
	reviewcommand.AttributeCommandFailure(result, base, reproduction, err)
}

func (l *LocalGit) reviewRunner(ctx context.Context, issue Issue) *reviewcommand.Runner {
	var reserve func(context.Context, Info, string) (reviewcommand.Process, error)
	if owner := ValidationProcessOwnerFromContext(ctx); owner != nil {
		reserve = func(ctx context.Context, info Info, scratch string) (reviewcommand.Process, error) {
			return owner(ctx, info, issue, scratch)
		}
	}
	return &reviewcommand.Runner{
		Root:                   l.root,
		SourceRoot:             l.sourceRoot,
		Shell:                  l.hooks.Shell,
		Logger:                 l.logger,
		PreservationTimeout:    failedWorkspacePreservationTimeout,
		NormalizeInfo:          func(info Info) (Info, error) { return l.normalizeInfo(info, issue) },
		Head:                   func(ctx context.Context, info Info) (string, error) { return l.Head(ctx, info, issue) },
		AcquireSourceOperation: l.acquireSourceOperation,
		RemoveLandingWorktree:  l.removeLandingWorktree,
		HookEnv:                func(info Info) []string { return hookEnv(info, issue, l.hooks.StripGitHubTokens) },
		CommandEnv: func(inherited []string, info Info) []string {
			return workspaceCommandEnvironment(inherited, info, issue, l.hooks.StripGitHubTokens)
		},
		ReserveProcess:        reserve,
		RetireProcess:         l.retireProcess,
		PrepareExecutionRoot:  PrepareExecutionScratchRoot,
		PrepareWorkerScratch:  prepareWorkerScratch,
		CleanupWorkerScratch:  CleanupWorkerScratch,
		ReapScratchProcesses:  ReapWorkerArtifactPathProcesses,
		PrepareIsolatedVolume: PrepareIsolatedScratchVolume,
		GitCommonDir:          gitCommonDir,
		StartGoTestReceipts:   l.startGoTestReceipts,
		FinishGoTestReceipts:  l.finishGoTestReceipts,
	}
}

func reviewCommandRequest(ctx context.Context, issue Issue) reviewcommand.Request {
	var hookOwner reviewcommand.HookOwner
	if issue.hookOwner != nil {
		hookOwner = issue.hookOwner
	}
	return reviewcommand.Request{
		HeadSHA:               issue.PullRequestHeadSHA,
		BaseRef:               issue.BaseRef,
		ProgressBaseRef:       issue.ProgressBaseRef,
		NativeRework:          issue.NativeRework,
		IsolateReviewCommands: issue.IsolateReviewCommands,
		NativeAttempt:         issue.AttemptWorkspace.Key() != "" || AttemptWorkspaceFromContext(ctx).Key() != "",
		HookOwner:             hookOwner,
	}
}

func (l *LocalGit) PrepareNoChangeReview(ctx context.Context, info Info, issue Issue, expected string) (Info, Issue, func() error, error) {
	reviewInfo, basePath, cleanup, err := l.reviewRunner(ctx, issue).PrepareNoChangeReview(ctx, info, expected)
	if err != nil {
		return Info{}, Issue{}, cleanup, err
	}
	reviewIssue := issue
	if basePath != "" {
		reviewIssue.preparedValidationPath = basePath
	}
	return reviewInfo, reviewIssue, cleanup, nil
}

func (l *LocalGit) ReviewCommandEnvironment(ctx context.Context, info Info, issue Issue, validation string) gate.CheckEnvironment {
	return l.ReviewCommandEvidence(ctx, info, issue, validation).Environment
}

func (l *LocalGit) ReviewCommandEvidence(ctx context.Context, info Info, issue Issue, validation string) *gate.CommandEvidence {
	ctx = WithAttemptWorkspace(ctx, issue.AttemptWorkspace)
	return l.reviewRunner(ctx, issue).Evidence(ctx, info, validation)
}

func (l *LocalGit) RunReviewCommand(ctx context.Context, info Info, issue Issue, command string) (gate.CommandResult, error) {
	ctx = WithAttemptWorkspace(ctx, issue.AttemptWorkspace)
	return l.reviewRunner(ctx, issue).RunReview(ctx, info, reviewCommandRequest(ctx, issue), command)
}

func (l *LocalGit) ReadReviewSource(ctx context.Context, info Info, issue Issue, command string, gitArgs []string, selection ReviewOutputRange) (gate.CommandResult, error) {
	ctx = WithAttemptWorkspace(ctx, issue.AttemptWorkspace)
	return l.reviewRunner(ctx, issue).ReadSource(ctx, info, reviewCommandRequest(ctx, issue), command, gitArgs, selection)
}

func (l *LocalGit) RunBaseCommand(ctx context.Context, info Info, issue Issue, base, command string) (gate.CommandResult, error) {
	issue.PullRequestHeadSHA = base
	return l.reviewRunner(ctx, issue).RunBase(ctx, info, reviewCommandRequest(ctx, issue), base, command)
}

func (l *LocalGit) runValidationCommand(ctx context.Context, info Info, issue Issue, command string) (gate.CommandResult, error) {
	return l.reviewRunner(ctx, issue).RunValidation(ctx, info, reviewCommandRequest(ctx, issue), command)
}

// mergeRemoteAncestor applies the checkpoint path's no-dropped-commits rule.
// Fetch the observed SHA so a remote advance absent from local objects is checked.
// The normal push rejects a later divergent remote change.
func mergeRemoteAncestor(ctx context.Context, path, remote, remoteHead, head string) error {
	if _, err := runGitAt(ctx, path, "fetch", remote, remoteHead); err != nil {
		return fmt.Errorf("fetch remote branch head: %w", err)
	}
	if _, err := runGitAt(ctx, path, "merge-base", "--is-ancestor", remoteHead, head); err != nil {
		var commandErr *CommandError
		if errors.As(err, &commandErr) && commandErr.ExitCode == 1 {
			return fmt.Errorf("%w: remote branch advanced; retain local work for reconciliation", ErrMergeResolutionInvalid)
		}
		return fmt.Errorf("inspect remote branch ancestry: %w", err)
	}
	return nil
}

// rejectMergeHistory attempts to restore the observed PR head before handing off to Rework.
// --keep refuses to discard uncommitted changes if the workspace is dirty.
func rejectMergeHistory(ctx context.Context, path, remoteHead string, cause error) (MergePrepareResult, error) {
	if err := abortRebaseIfInProgress(ctx, path); err != nil {
		cause = errors.Join(cause, err)
	}
	if _, err := runGitAt(ctx, path, "reset", "--keep", remoteHead); err != nil {
		cause = errors.Join(cause, fmt.Errorf("restore remote PR head: %w: %s", err, commandErrorOutput(err)))
	}
	return MergePrepareResult{Status: MergePrepareStatusConflict, Message: cause.Error()}, nil
}

type ValidationError struct {
	Stage  string             `json:"stage"`
	Result gate.CommandResult `json:"result"`
	Output string             `json:"output"`
	Err    error              `json:"-"`
}

const (
	ValidationStageSourceFinalization        = gate.StageSourceFinalization
	ValidationStageMergeFallbackVerification = gate.StageMergeFallbackVerification
	ValidationStageLanding                   = gate.StageLanding
)

func newValidationError(stage string, result gate.CommandResult, err error) *ValidationError {
	result.Stage = stage
	result = tracker.PublicGateResult(result)
	return &ValidationError{Stage: stage, Result: result, Output: result.Output, Err: err}
}

func (e *ValidationError) Error() string {
	stage := "merge-fallback verification"
	switch e.Stage {
	case ValidationStageSourceFinalization:
		stage = "source finalization"
	case ValidationStageLanding:
		stage = "landing"
	case ValidationStageMergeFallbackVerification:
		stage = "merge-fallback verification"
	}
	return fmt.Sprintf("%s gate failed: %v", stage, e.Err)
}
func (e *ValidationError) Unwrap() error { return e.Err }

const mergeCommitSubjectLimit = 40

func mergeTargetCommitSubjects(ctx context.Context, directory, head, target string, conflicts []string) ([]string, error) {
	if len(conflicts) == 0 {
		return nil, nil
	}
	args := []string{"--literal-pathspecs", "log", "--format=%s", "--max-count=41", head + ".." + target, "--"}
	args = append(args, conflicts...)
	out, err := readGitAt(ctx, directory, args...)
	if err != nil {
		return nil, fmt.Errorf("read merge target commit subjects: %w", err)
	}
	if strings.TrimSpace(out) == "" {
		return nil, nil
	}
	subjects := strings.Split(strings.TrimSpace(out), "\n")
	if len(subjects) > mergeCommitSubjectLimit {
		subjects = append(subjects[:mergeCommitSubjectLimit], "[additional target commits truncated]")
	}
	return subjects, nil
}
