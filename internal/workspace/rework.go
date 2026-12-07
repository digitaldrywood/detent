package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/rework"
)

type (
	ReworkPreparationReason      = rework.PreparationReason
	ReworkPreparationError       = rework.PreparationError
	SourceFinalizationIncomplete = rework.SourceFinalizationIncomplete
)

const (
	ReworkPreparationFailed           = rework.PreparationFailed
	ReworkPreparationDirtyWorktree    = rework.PreparationDirtyWorktree
	ReworkPreparationRebaseInProgress = rework.PreparationRebaseInProgress
	ReworkPreparationSigningFailed    = rework.PreparationSigningFailed
	ReworkPreparationFetchFailed      = rework.PreparationFetchFailed
	ReworkPreparationGitFailed        = rework.PreparationGitFailed
)

func reworkGit() rework.Git {
	return rework.Git{
		DefaultRemote: gitexec.DefaultRemote,
		CommandError: func(err error) (int, string, bool) {
			var commandErr *gitexec.CommandError
			if !errors.As(err, &commandErr) {
				return 0, "", false
			}
			return commandErr.ExitCode, commandErr.Output, true
		},
		ValidHead:                         gitexec.ValidHead,
		Run:                               gitexec.Run,
		WithEnv:                           gitexec.WithEnv,
		RunRemoteFetch:                    gitexec.RunRemoteFetch,
		ReadPublicationSource:             gitexec.ReadPublicationSource,
		PathFor:                           gitexec.PathFor,
		RebaseInProgress:                  gitexec.RebaseInProgress,
		VerifyPublicationAncestry:         gitexec.VerifyPublicationAncestry,
		VerifyPublicationAncestryComplete: gitexec.VerifyPublicationAncestryComplete,
		PublicationRepository:             gitexec.PublicationRepository,
		VerifyPublicationRemoteFetchURL:   gitexec.VerifyPublicationRemoteFetchURL,
		VerifyRemoteFetchDestination:      gitexec.VerifyRemoteFetchDestination,
		ReadRemoteRefs:                    gitexec.ReadRemoteRefs,
		IsolatedRemoteDefaultBranch:       gitexec.IsolatedRemoteDefaultBranch,
		FetchRemoteBranch:                 gitexec.FetchRemoteBranch,
		IsolatedReplayWritePaths:          gitexec.IsolatedReplayWritePaths,
		IsolatedApplyTree:                 gitexec.IsolatedApplyTree,
		IsolatedMergeTree:                 gitexec.IsolatedMergeTree,
		IsolatedMergeTreeIndex:            gitexec.IsolatedMergeTreeIndex,
	}
}

func reworkPreparationError(err error) error {
	return reworkGit().ClassifyPreparationError(err, commitSigningFailureMarker)
}

func recordWorktreeReworkBase(ctx context.Context, path, requestedTarget, resolvedTarget, base string) error {
	return reworkGit().RecordBase(ctx, path, requestedTarget, resolvedTarget, base)
}

func gitIndexChecksum(ctx context.Context, path string) (string, error) {
	return reworkGit().IndexChecksum(ctx, path)
}

func reworkConflictPaths(ctx context.Context, path string) ([]string, error) {
	return reworkGit().ConflictPaths(ctx, path)
}

func reworkWorktreeDirty(ctx context.Context, path string) (bool, error) {
	return reworkGit().WorktreeDirty(ctx, path)
}

func issueForRework(issue Issue) rework.Issue {
	out := rework.Issue{
		Identifier:            issue.Identifier,
		ProgressBaseRef:       issue.ProgressBaseRef,
		PublicationRepository: issue.PublicationRepository,
		NativeRework:          issue.NativeRework,
		NoChangeNeeded:        issue.NoChangeNeeded,
		HasCheckpoint:         issue.Checkpoint != nil,
	}
	if issue.ReleaseDelivery != nil {
		out.HasReleaseDelivery = true
		out.ReleaseDeliveryBaseSHA = issue.ReleaseDelivery.BaseSHA
	}
	if issue.Source != nil {
		out.HasSource = true
		out.SourceVersionBaseSHA = issue.Source.Version.BaseSHA
		out.SourceVersionHeadSHA = issue.Source.Version.HeadSHA
	}
	return out
}

func (l *LocalGit) reworkHost(issue Issue, capturedDiff *DiffStat) *rework.Host {
	return &rework.Host{
		Git:                  reworkGit(),
		SigningFailureMarker: commitSigningFailureMarker,
		NormalizeInfo: func(info Info) (Info, error) {
			return l.normalizeInfo(info, issue)
		},
		InfoForIssue: func() (Info, error) {
			return l.infoForIssue(issue)
		},
		ValidateCreatedWorktree:  l.validateCreatedWorktree,
		AcquireWorktreeOperation: acquireWorktreeOperation,
		RunCommit:                l.runCommit,
		RecoveryState: func(ctx context.Context, info Info) (rework.RecoveryHead, error) {
			state, err := l.RecoveryState(ctx, info, issue)
			if err != nil {
				return rework.RecoveryHead{}, err
			}
			return rework.RecoveryHead{
				HeadSHA:              state.HeadSHA,
				WorkspaceFingerprint: state.WorkspaceFingerprint,
			}, nil
		},
		CaptureDiffStat: func(ctx context.Context, path string, includeIndex bool) (string, error) {
			stat, err := gitDiffStat(ctx, path, includeIndex)
			if err != nil {
				return "", err
			}
			if capturedDiff != nil {
				*capturedDiff = stat
			}
			return stat.Fingerprint, nil
		},
		WorkspaceRecoveryFingerprint: workspaceRecoveryFingerprint,
		EnsureHeadRefDirs: func(ctx context.Context, path string) error {
			metadata, err := inspectGitMetadata(ctx, path)
			if err != nil {
				return err
			}
			for _, prefix := range []string{"", "logs"} {
				parent := filepath.Dir(filepath.Join(metadata.commonDir, prefix, filepath.FromSlash(metadata.headRef)))
				if err := os.MkdirAll(parent, 0o755); err != nil {
					return err
				}
			}
			return nil
		},
		RefuseProtected: func(reason string) error {
			return refuse(LandRefusalProtected, reason)
		},
		FetchAndBindCheckpoint: func(ctx context.Context, info Info) (bool, func(context.Context, string) bool, error) {
			cp := *issue.Checkpoint
			if err := l.fetchCheckpointRef(ctx, &cp); err != nil {
				return false, nil, err
			}
			if err := l.bindCheckpointBranch(issue, info, &cp); err != nil {
				return false, nil, err
			}
			return cp.Transaction != nil, func(ctx context.Context, path string) bool {
				return checkpointMatches(ctx, path, &cp)
			}, nil
		},
		FetchCheckpointForRestore: func(ctx context.Context) (string, bool, func(context.Context, string) bool, error) {
			cp := *issue.Checkpoint
			if err := l.fetchCheckpointRef(ctx, &cp); err != nil {
				return "", false, nil, err
			}
			return cp.TreeSHA, cp.Transaction != nil, func(ctx context.Context, path string) bool {
				return checkpointMatches(ctx, path, &cp)
			}, nil
		},
	}
}

func (l *LocalGit) PrepareRework(ctx context.Context, info Info, issue Issue, opts MergePrepareOptions, validate func(context.Context) error) (MergePrepareResult, error) {
	var dirtyDiff DiffStat
	res, err := l.reworkHost(issue, &dirtyDiff).Prepare(ctx, info, issueForRework(issue), rework.Options{
		Remote:       opts.Remote,
		TargetBranch: opts.TargetBranch,
	}, validate)
	if err != nil {
		return MergePrepareResult{}, err
	}
	out := MergePrepareResult{
		ConflictPaths: res.ConflictPaths,
		BaseSHA:       res.BaseSHA,
		HeadSHA:       res.HeadSHA,
		Status:        res.Status,
		Message:       res.Message,
	}
	if res.Status == MergePrepareStatusDirty {
		out.DiffStat = dirtyDiff
	}
	return out, nil
}

func (l *LocalGit) VerifyReworkRecovery(ctx context.Context, info Info, issue Issue, sourceHead, sourceDigest string, observed RecoveryState) (bool, error) {
	return l.reworkHost(issue, nil).VerifyRecovery(ctx, info, issueForRework(issue), sourceHead, sourceDigest, rework.RecoveryHead{
		HeadSHA:              observed.HeadSHA,
		WorkspaceFingerprint: observed.WorkspaceFingerprint,
	})
}

func (l *LocalGit) FinalizeNativeWork(ctx context.Context, info Info, issue Issue, validate func(context.Context) error) (string, error) {
	return l.reworkHost(issue, nil).FinalizeNativeWork(ctx, info, issueForRework(issue), validate)
}

func (l *LocalGit) verifyReworkBranch(ctx context.Context, info Info, issue Issue) (bool, error) {
	return l.reworkHost(issue, nil).VerifyBranch(ctx, info)
}

func (l *LocalGit) resolveRemoteHeadTarget(ctx context.Context, path, remote string, issue Issue) (string, string, error) {
	return l.reworkHost(issue, nil).ResolveRemoteHeadTarget(ctx, path, remote, issueForRework(issue))
}

func (l *LocalGit) resolveReworkTargetBase(ctx context.Context, path string, issue Issue, opts MergePrepareOptions) (string, string, error) {
	return l.reworkHost(issue, nil).ResolveTargetBase(ctx, path, issueForRework(issue), rework.Options{
		Remote:       opts.Remote,
		TargetBranch: opts.TargetBranch,
	})
}

func (l *LocalGit) verifyPausedRebaseState(ctx context.Context, path string, issue Issue, opts MergePrepareOptions) error {
	return l.reworkHost(issue, nil).VerifyPausedRebaseState(ctx, path, issueForRework(issue), rework.Options{
		Remote:       opts.Remote,
		TargetBranch: opts.TargetBranch,
	})
}
