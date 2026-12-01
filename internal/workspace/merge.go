package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/validationcmd"
)

var ErrMergeResolutionInvalid = errors.New("merge resolution is invalid")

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
	localHead, err := runGitAt(ctx, normalized.Path, "rev-parse", "HEAD")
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
		conflicts, conflictErr := runGitAt(ctx, normalized.Path, "diff", "--name-only", "--diff-filter=U", "-z")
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

	localHead, err = runGitAt(ctx, normalized.Path, "rev-parse", "HEAD")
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
		current, err := runGitAt(ctx, normalized.Path, "rev-parse", "HEAD")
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
	for _, gitPath := range []string{"rebase-merge", "rebase-apply"} {
		path, err := gitPathFor(ctx, workspacePath, gitPath)
		if err != nil {
			return false, err
		}
		if _, err := os.Stat(path); err == nil {
			return true, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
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
	prHead := strings.TrimSpace(opts.ExpectedRemoteHead)
	if prHead == "" {
		prHead = remoteHead
	}
	findings, err := missingMergeGoDeclarations(ctx, info.Path, head, base, prHead, opts.IssueDescription)
	if err != nil {
		return MergePrepareResult{}, err
	}
	if len(findings) > 0 {
		return MergePrepareResult{Status: MergePrepareStatusConflict, Message: "merge resolution removes unexplained Go declarations", Findings: findings}, nil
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
	branch, err := runGitAt(ctx, info.Path, "symbolic-ref", "--short", "HEAD")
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
	base, err := runGitAt(ctx, info.Path, "rev-parse", ref)
	if err != nil {
		return "", "", "", err
	}
	head, err := runGitAt(ctx, info.Path, "rev-parse", "HEAD")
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

func (l *LocalGit) runValidationCommand(ctx context.Context, info Info, issue Issue, command string) (result gate.CommandResult, resultErr error) {
	result.Command = command
	result.ExitCode = -1
	owner := ValidationProcessOwnerFromContext(ctx)
	native := issue.AttemptWorkspace.Key() != "" || AttemptWorkspaceFromContext(ctx).Key() != ""
	if owner == nil && native {
		return result, errors.New("native host validation requires a fenced session owner")
	}
	selection, paged := ctx.Value(reviewOutputRangeKey{}).(ReviewOutputRange)
	if paged && (selection.Offset < 0 || selection.Length < 1 || selection.Length > ReviewSourcePageBytes) {
		return result, errors.New("invalid review output range")
	}
	cache, pinRoot := toolcache.WorkerBuildCache(ctx), os.Getenv(toolcache.PinScratchRootEnvironment)
	cacheNamespace := os.Getenv(toolcache.BuildCacheNamespaceEnvironment)
	isolateCache := cache != "" || cacheNamespace != "" || pinRoot != ""
	isolateCommand := isolateCache && issue.hookOwner == nil
	if isolateCache {
		root, err := PrepareExecutionScratchRoot()
		if err != nil {
			return result, err
		}
		if pinRoot != "" && pinRoot != root {
			return result, errors.New("validation requires the runner execution scratch root")
		}
		pinRoot = root
	}
	scratch, err := prepareWorkerScratch(ctx, info.Path, pinRoot)
	if err != nil {
		return result, err
	}
	var process ValidationProcess
	var startedCommand bool
	var groupCleanupErr error
	defer func() {
		if owner := issue.hookOwner; owner != nil {
			status := gate.CommandResult{ExitCode: result.ExitCode, StartedAt: result.StartedAt, FinishedAt: result.FinishedAt, DurationNS: result.DurationNS}
			owner.OnExit(func(cleanup context.Context) error {
				if groupCleanupErr != nil {
					return groupCleanupErr
				}
				if err := CleanupWorkerScratch(cleanup, info.Path, scratch); err != nil {
					return err
				}
				if process != nil {
					return process.Finished(cleanup, status, nil)
				}
				return nil
			})
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), failedWorkspacePreservationTimeout)
		defer cancel()
		cleanupErr := groupCleanupErr
		if startedCommand && (process != nil || toolcache.WorkerBuildCache(ctx) != "") {
			_, err := ReapWorkerArtifactPathProcesses(cleanupCtx, info.Path, scratch, procgroup.DefaultTerminationGrace)
			cleanupErr = errors.Join(cleanupErr, err)
		}
		if cleanupErr == nil {
			cleanupErr = CleanupWorkerScratch(cleanupCtx, info.Path, scratch)
		}
		resultErr = errors.Join(resultErr, cleanupErr)
		if process != nil {
			resultErr = errors.Join(resultErr, process.Finished(cleanupCtx, result, cleanupErr))
		}
	}()
	if owner != nil {
		process, err = owner(ctx, info, issue, scratch)
		if err != nil {
			return result, fmt.Errorf("reserve host validation process: %w", err)
		}
	}
	if process == nil && native {
		return result, errors.New("native validation has no fenced session")
	}
	commandScratch := scratch
	if isolateCache {
		commandScratch, err = PrepareIsolatedScratchVolume(ctx, pinRoot, scratch)
		if err != nil {
			return result, err
		}
	}
	variables, err := toolcache.ValidationEnvironment(ctx, commandScratch)
	if err != nil {
		return result, err
	}
	commandInfo := info
	privateSource := isolateCommand && (runtime.GOOS == "linux" || runtime.GOOS == "darwin")
	if privateSource {
		var release func() error
		ctx, release, err = validationcmd.ReserveValidationScratch(ctx, pinRoot)
		if err != nil {
			return result, err
		}
		defer func() { resultErr = errors.Join(resultErr, release()) }()
		commandInfo.Path, err = validationcmd.PreparePrivateSource(ctx, info.Path, commandScratch, issue.PullRequestHeadSHA, issue.BaseRef, issue.ProgressBaseRef)
	} else if issue.IsolateReviewCommands {
		commandInfo.Path, err = validationcmd.PrepareIsolatedSource(ctx, info.Path, commandScratch, issue.PullRequestHeadSHA)
	}
	if err != nil {
		return result, err
	}
	cmd := commandshell.Command(ctx, command, l.hooks.Shell)
	cmd.Dir = commandInfo.Path
	inherited := os.Environ()
	if isolateCache {
		inherited = validationcmd.RestrictedEnvironment(inherited, commandScratch)
	}
	cmd.Env = workspaceCommandEnvironment(inherited, commandInfo, issue, l.hooks.StripGitHubTokens)
	l.applyValidationGoBudget(ctx, cmd)
	cmd.WaitDelay = workspaceCommandWaitDelay
	if len(variables) > 0 {
		procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: variables})
	}
	if issue.IsolateReviewCommands {
		procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: map[string]string{"GIT_ALLOW_PROTOCOL": ""}})
		if privateSource {
			ctx = validationcmd.WithReviewSource(ctx)
			procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: map[string]string{"GIT_OPTIONAL_LOCKS": "0"}})
		}
	}
	procgroup.SetTempDir(cmd, commandScratch)
	if isolateCache {
		validationcmd.PrepareBuildCacheEnvironment(cmd, commandScratch, cache != "")
	}
	if !paged && !isolateCache {
		if session := l.startGoTestReceipts(ctx, cmd, commandInfo.Path, scratch); session != nil {
			defer func() { l.finishGoTestReceipts(ctx, session, &result) }()
		}
	}
	procgroup.Configure(ctx, cmd)
	inputs := validationInputs(cmd)
	result.Evidence = inputs.Evidence(ctx, command)
	if !result.Evidence.Environment.Known() {
		result.Evidence = inputs.Environment(ctx)
	}
	pinScratch := variables[toolcache.PinScratchEnvironment]
	bindPins := pinScratch != "" && (runtime.GOOS == "darwin" || runtime.GOOS == "linux")
	if isolateCommand {
		readOnly := []string{cmd.Path}
		if l.sourceRoot != "" && !issue.IsolateReviewCommands && !privateSource {
			common, err := gitCommonDir(ctx, l.sourceRoot)
			if err != nil {
				return result, fmt.Errorf("resolve validation Git directory: %w", err)
			}
			readOnly = append(readOnly, common)
		}
		if program := variables["GOCACHEPROG"]; cache != "" {
			executable, ok := toolcache.ManagedProgramExecutable(program)
			if !ok {
				return result, errors.New("invalid managed validation cache program")
			}
			readOnly = append(readOnly, executable)
		}
		moduleCache := os.Getenv("GOMODCACHE")
		if moduleCache == "" {
			paths, err := toolcache.Resolve(ctx)
			if err != nil {
				return result, fmt.Errorf("resolve validation Go caches: %w", err)
			}
			moduleCache = paths.Modules
		}
		var pinMaintenance string
		if bindPins {
			pinMaintenance, err = os.Executable()
			if err != nil {
				return result, fmt.Errorf("resolve validation pin maintenance executable: %w", err)
			}
			if runtime.GOOS == "linux" {
				readOnly = append(readOnly, pinMaintenance)
				toolcache.WrapValidationPinMaintenance(cmd, pinMaintenance)
			}
		}
		closeSandbox, err := validationcmd.IsolateBuildCache(ctx, cmd, cache, cacheNamespace, pinRoot, moduleCache, commandScratch, readOnly...)
		if err != nil {
			return result, err
		}
		defer func() { resultErr = errors.Join(resultErr, closeSandbox()) }()
		if bindPins && runtime.GOOS == "darwin" {
			toolcache.WrapValidationPinMaintenance(cmd, pinMaintenance)
		}
	}
	l.logger.Info("validating workspace", "workspace_path", info.Path, "command", command)
	started := time.Now()
	result.StartedAt = started.UTC()
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	source := reviewOutputCapture{Selection: selection}
	diagnostics := reviewOutputCapture{Selection: ReviewOutputRange{Length: 4 * 1024}}
	if paged {
		cmd.Stdout, cmd.Stderr = &source, &diagnostics
	}
	issue.hookOwner.ConfigureCommand(cmd)
	launchCtx := ctx
	var identity procgroup.Identity
	if process != nil || bindPins {
		launchCtx = procgroup.WithStartAcknowledgement(ctx, func(observed procgroup.Identity) error {
			identity = observed
			if bindPins {
				if err := toolcache.BindValidationPinOwner(pinScratch, observed); err != nil {
					return fmt.Errorf("bind validation cache pins: %w", err)
				}
			}
			if process != nil {
				return process.Started(ctx, observed)
			}
			return nil
		})
	}
	if err := procgroup.StartAuthorized(launchCtx, cmd); err != nil {
		groupCleanupErr = procgroup.StartRollbackCleanup(err)
		return result, fmt.Errorf("start validation command: %w", err)
	}
	startedCommand = true
	result.Execution = "executed"
	if process != nil && issue.hookOwner == nil {
		err, groupCleanupErr = procgroup.WaitOwned(ctx, cmd, identity)
	} else {
		err = procgroup.Wait(cmd)
	}
	if issue.hookOwner != nil && errors.Is(err, exec.ErrWaitDelay) && ctx.Err() == nil {
		err = nil
	}
	result.FinishedAt = time.Now().UTC()
	result.DurationNS = time.Since(started).Nanoseconds()
	result.Output = tracker.RedactGateOutput(output.String())
	if paged {
		if err == nil {
			result.Output, result.OutputTruncated = source.Result()
			if diagnostics.Total > 0 {
				result.Output += "\n[git diagnostics]\n" + string(diagnostics.Page)
			}
		} else {
			result.Output = string(source.Page) + string(diagnostics.Page)
			result.OutputTruncated = source.Total > int64(len(source.Page))
		}
		result.OutputTruncated = result.OutputTruncated || diagnostics.Total > int64(len(diagnostics.Page))
	}
	result.Evidence.Checks = gate.CheckObservations(result.Output)
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if issue.IsolateReviewCommands && (!privateSource || runtime.GOOS != "linux") {
		unchanged, err := validationcmd.IsolatedSourceUnchanged(ctx, commandInfo.Path, issue.PullRequestHeadSHA)
		if err != nil {
			return result, err
		}
		if !unchanged {
			result.ExitCode = 1
			result.Output += "\nValidation command modified the reviewed source."
			return result, nil
		}
	}
	if err != nil {
		var exited *exec.ExitError
		if errors.As(err, &exited) && exited.Exited() {
			result.ExitCode = exited.ExitCode()
			return result, nil
		}
		return result, fmt.Errorf("validation command failed: %w: %s", err, result.Output)
	}
	result.ExitCode = 0
	return result, nil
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
