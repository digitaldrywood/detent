package rework

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/digitaldrywood/detent/internal/workspace/internal/model"
)

func (h *Host) Prepare(ctx context.Context, info model.Info, issue Issue, opts Options, validate func(context.Context) error) (result Result, err error) {
	defer func() { err = h.Git.ClassifyPreparationError(err, h.SigningFailureMarker) }()
	info, err = h.NormalizeInfo(info)
	if err != nil {
		return Result{}, err
	}
	releaseWorktree, err := h.AcquireWorktreeOperation(ctx, info.Path)
	if err != nil {
		return Result{}, err
	}
	defer releaseWorktree()
	return h.prepare(ctx, info, issue, opts, validate)
}

func (h *Host) VerifyRecovery(ctx context.Context, info model.Info, issue Issue, sourceHead, sourceDigest string, observed RecoveryHead) (verified bool, err error) {
	info, err = h.NormalizeInfo(info)
	if err != nil {
		return false, err
	}
	paused, err := h.VerifyBranch(ctx, info)
	if err != nil || !paused {
		return false, err
	}
	var onto string
	for _, kind := range []string{"rebase-merge", "rebase-apply"} {
		ontoPath, pathErr := h.Git.PathFor(ctx, info.Path, kind+"/onto")
		if pathErr != nil {
			return false, pathErr
		}
		raw, readErr := readRegularGitFile(ontoPath)
		if errors.Is(readErr, os.ErrNotExist) {
			continue
		}
		if readErr != nil {
			return false, readErr
		}
		onto = strings.TrimSpace(string(raw))
		break
	}
	if onto == "" || !h.Git.ValidHead(onto) {
		return false, nil
	}
	remoteBase, _, fetchErr := h.ResolveTargetBase(ctx, info.Path, issue, Options{TargetBranch: issue.ProgressBaseRef})
	if fetchErr != nil {
		return false, fetchErr
	}
	if ancErr := h.Git.VerifyPublicationAncestry(ctx, info.Path, onto, remoteBase); ancErr != nil {
		if exitCode, _, ok := h.Git.commandError(ancErr); ok && exitCode == 1 {
			return false, nil
		}
		return false, ancErr
	}

	if issue.HasCheckpoint {
		isTransaction, matches, err := h.FetchAndBindCheckpoint(ctx, info)
		if err != nil {
			return false, err
		}
		if isTransaction {
			current, err := h.RecoveryState(ctx, info)
			if err != nil {
				return false, err
			}
			return current.HeadSHA == observed.HeadSHA && current.WorkspaceFingerprint == observed.WorkspaceFingerprint && matches(ctx, info.Path), nil
		}
	}
	if sourceHead == "" || sourceDigest != h.WorkspaceRecoveryFingerprint(sourceHead, "") {
		return false, nil
	}
	branchHead, err := h.Git.Run(ctx, info.Path, "rev-parse", "refs/heads/"+info.Branch)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(branchHead) != sourceHead {
		return false, nil
	}
	dir, err := h.Git.PathFor(ctx, info.Path, "rebase-merge")
	if err != nil {
		return false, err
	}
	if _, statErr := os.Stat(filepath.Join(dir, "onto")); errors.Is(statErr, os.ErrNotExist) {
		return false, nil
	} else if statErr != nil {
		return false, statErr
	}
	scratch, err := os.MkdirTemp("", "detent-rework-verification-*")
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratch)) }()
	replay := filepath.Join(scratch, "source")
	if _, err := h.Git.Run(ctx, info.Path, "-c", "core.hooksPath="+os.DevNull, "clone", "--shared", "--no-checkout", "--", info.Path, replay); err != nil {
		return false, err
	}
	if _, err := h.Git.Run(ctx, replay, "-c", "core.hooksPath="+os.DevNull, "checkout", "-B", info.Branch, sourceHead); err != nil {
		return false, err
	}
	stat, err := h.CaptureDiffStat(ctx, replay, true)
	if err != nil {
		return false, err
	}
	if h.WorkspaceRecoveryFingerprint(sourceHead, stat.Fingerprint) != sourceDigest {
		return false, nil
	}
	_, rebaseErr := h.RunCommit(ctx, replay, nil, "-c", "core.hooksPath="+os.DevNull, "-c", "rerere.enabled=false", "rebase", "--no-update-refs", "--no-autostash", "--no-rebase-merges", onto)
	prepared, err := h.reworkRebaseResult(ctx, replay, rebaseErr)
	if err != nil || prepared.Status != model.MergePrepareStatusConflict {
		return false, err
	}
	head, err := h.Git.Run(ctx, replay, "rev-parse", "HEAD")
	if err != nil {
		return false, err
	}
	stat, err = h.CaptureDiffStat(ctx, replay, true)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(head) != observed.HeadSHA || h.WorkspaceRecoveryFingerprint(strings.TrimSpace(head), stat.Fingerprint) != observed.WorkspaceFingerprint {
		return false, nil
	}
	replayDir, err := h.Git.PathFor(ctx, replay, "rebase-merge")
	if err != nil {
		return false, err
	}
	for _, name := range []string{"head-name", "orig-head", "onto", "stopped-sha", "done", "git-rebase-todo", "autostash", "strategy", "strategy_opts", "rewritten-list", "msgnum", "end", "message", "author-script"} {
		actual, err := readRegularGitFile(filepath.Join(dir, name))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		expected, err := readRegularGitFile(filepath.Join(replayDir, name))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		if strings.TrimSpace(string(actual)) != strings.TrimSpace(string(expected)) {
			return false, nil
		}
	}
	actualIndex, err := h.Git.Run(ctx, info.Path, "ls-files", "--stage", "-v", "-z")
	if err != nil {
		return false, err
	}
	expectedIndex, err := h.Git.Run(ctx, replay, "ls-files", "--stage", "-v", "-z")
	if err != nil {
		return false, err
	}
	if actualIndex != expectedIndex {
		return false, nil
	}
	paused, err = h.VerifyBranch(ctx, info)
	if err != nil || !paused {
		return false, err
	}
	current, err := h.RecoveryState(ctx, info)
	if err != nil {
		return false, err
	}
	return current.HeadSHA == observed.HeadSHA && current.WorkspaceFingerprint == observed.WorkspaceFingerprint, nil
}

func (h *Host) prepare(ctx context.Context, info model.Info, issue Issue, opts Options, validate func(context.Context) error) (Result, error) {
	var rebaseSnapshotBefore rebaseSnapshot
	if active, activeErr := h.Git.RebaseInProgress(ctx, info.Path); activeErr == nil && active {
		snap, snapErr := h.Git.pausedRebaseSnapshot(ctx, info.Path)
		if snapErr != nil {
			return Result{}, snapErr
		}
		rebaseSnapshotBefore = snap
	}
	paused, err := h.VerifyBranch(ctx, info)
	if err != nil {
		if active, stateErr := h.Git.RebaseInProgress(ctx, info.Path); stateErr == nil && active {
			return Result{}, &PreparationError{Reason: PreparationRebaseInProgress, Err: err}
		}
		return Result{}, err
	}
	if validate == nil {
		return Result{}, errors.New("native completion authority is unavailable")
	}
	var expectedHead string
	if !paused {
		headInit, headInitErr := h.Git.ReadPublicationSource(ctx, info.Path, "rev-parse", "--verify", "HEAD^{commit}")
		if headInitErr != nil {
			return Result{}, headInitErr
		}
		expectedHead = strings.TrimSpace(headInit)
	}
	if err := validate(ctx); err != nil {
		return Result{}, err
	}
	var base string
	var targetBranch string
	if paused {
		prepared, err := h.reworkRebaseResult(ctx, info.Path, nil)
		if err != nil {
			return Result{}, err
		}
		pausedState, err := h.verifyPausedRebaseState(ctx, info.Path, issue, opts)
		if err != nil {
			return Result{}, err
		}
		onto := pausedState.onto
		resolvedTarget := pausedState.resolvedTarget
		activeCommit := pausedState.activeCommit
		canSkipEmptyApply := pausedState.canSkipEmpty
		rescheduledPick := pausedState.rescheduledPick
		pendingCommits := pausedState.pendingCommits
		prepared.BaseSHA = onto
		base = pausedState.targetBase
		targetBranch = resolvedTarget
		if prepared.Status == model.MergePrepareStatusConflict {
			if err := validate(ctx); err != nil {
				return Result{}, err
			}
			stillPaused, pausedErr := h.Git.RebaseInProgress(ctx, info.Path)
			if pausedErr != nil {
				return Result{}, pausedErr
			}
			if !stillPaused {
				return Result{}, fmt.Errorf("%w: paused rebase ended before base recording", model.ErrMergeResolutionInvalid)
			}
			snapAfter, snapAfterErr := h.Git.pausedRebaseSnapshot(ctx, info.Path)
			if snapAfterErr != nil {
				return Result{}, snapAfterErr
			}
			if snapAfter != rebaseSnapshotBefore {
				return Result{}, fmt.Errorf("%w: paused rebase state changed before base recording", model.ErrMergeResolutionInvalid)
			}
			conflictsAfter, cAfterErr := h.Git.ConflictPaths(ctx, info.Path)
			if cAfterErr != nil {
				return Result{}, cAfterErr
			}
			if !slices.Equal(conflictsAfter, prepared.ConflictPaths) {
				return Result{}, fmt.Errorf("%w: paused rebase conflict paths changed before base recording", model.ErrMergeResolutionInvalid)
			}
			if refErr := h.Git.RecordBase(ctx, info.Path, opts.TargetBranch, resolvedTarget, onto); refErr != nil {
				return Result{}, refErr
			}
			return prepared, nil
		}
		unstaged, err := h.Git.hasUnstagedChanges(ctx, info.Path)
		if err != nil {
			return Result{}, err
		}
		if unstaged {
			if err := validate(ctx); err != nil {
				return Result{}, err
			}
			stillPaused, pausedErr := h.Git.RebaseInProgress(ctx, info.Path)
			if pausedErr != nil {
				return Result{}, pausedErr
			}
			if !stillPaused {
				return Result{}, fmt.Errorf("%w: paused rebase ended before base recording", model.ErrMergeResolutionInvalid)
			}
			snapAfter, snapAfterErr := h.Git.pausedRebaseSnapshot(ctx, info.Path)
			if snapAfterErr != nil {
				return Result{}, snapAfterErr
			}
			if snapAfter != rebaseSnapshotBefore {
				return Result{}, fmt.Errorf("%w: paused rebase state changed before base recording", model.ErrMergeResolutionInvalid)
			}
			unstagedAfter, uAfterErr := h.Git.hasUnstagedChanges(ctx, info.Path)
			if uAfterErr != nil {
				return Result{}, uAfterErr
			}
			if !unstagedAfter {
				return Result{}, fmt.Errorf("%w: paused rebase dirty state changed before base recording", model.ErrMergeResolutionInvalid)
			}
			if refErr := h.Git.RecordBase(ctx, info.Path, opts.TargetBranch, resolvedTarget, onto); refErr != nil {
				return Result{}, refErr
			}
			prepared.Status = model.MergePrepareStatusDirty
			return prepared, nil
		}
		stagedBeforeCheck, sBeforeErr := h.Git.Run(ctx, info.Path, "diff", "--cached", "--ignore-submodules=none", "--name-only", "-z")
		if sBeforeErr != nil {
			return Result{}, sBeforeErr
		}
		if activeCommit != "" && (!rescheduledPick || stagedBeforeCheck != "") {
			headNow, headErr := h.Git.ReadPublicationSource(ctx, info.Path, "rev-parse", "--verify", "HEAD^{commit}")
			if headErr != nil {
				return Result{}, headErr
			}
			if rescheduledPick {
				if err := h.Git.verifyStagedExactReplayTree(ctx, info.Path, strings.TrimSpace(headNow), activeCommit); err != nil {
					return Result{}, err
				}
			} else if err := h.Git.verifyStagedConflictResolution(ctx, info.Path, strings.TrimSpace(headNow), activeCommit); err != nil {
				return Result{}, err
			}
		}
		rebaseSnapshotNow, snapErr := h.Git.pausedRebaseSnapshot(ctx, info.Path)
		if snapErr != nil {
			return Result{}, snapErr
		}
		if rebaseSnapshotNow != rebaseSnapshotBefore {
			return Result{}, fmt.Errorf("%w: paused rebase state changed before continuation", model.ErrMergeResolutionInvalid)
		}
		stagedNow, sErr := h.Git.Run(ctx, info.Path, "diff", "--cached", "--ignore-submodules=none", "--name-only", "-z")
		if sErr != nil {
			return Result{}, sErr
		}
		if stagedNow == "" && !canSkipEmptyApply && !rescheduledPick {
			return Result{}, fmt.Errorf("%w: paused rebase resolution drops non-conflicted changes", model.ErrMergeResolutionInvalid)
		}
		if err := validate(ctx); err != nil {
			return Result{}, err
		}
		rebaseSnapshotAfterValidate, snapAfterErr := h.Git.pausedRebaseSnapshot(ctx, info.Path)
		if snapAfterErr != nil {
			return Result{}, snapAfterErr
		}
		if rebaseSnapshotAfterValidate != rebaseSnapshotBefore {
			return Result{}, fmt.Errorf("%w: paused rebase state changed before continuation", model.ErrMergeResolutionInvalid)
		}
		unstagedBeforeContinue, uBeforeErr := h.Git.hasUnstagedChanges(ctx, info.Path)
		if uBeforeErr != nil {
			return Result{}, uBeforeErr
		}
		if unstagedBeforeContinue {
			return Result{}, fmt.Errorf("%w: paused rebase working tree changed before continuation", model.ErrMergeResolutionInvalid)
		}
		if refErr := h.Git.RecordBase(ctx, info.Path, opts.TargetBranch, resolvedTarget, onto); refErr != nil {
			return Result{}, refErr
		}
		if rescheduledPick {
			var stagedAddedPaths []string
			if stagedNow != "" {
				deletedRaw, delErr := h.Git.Run(ctx, info.Path, "diff", "--cached", "--no-renames", "--diff-filter=D", "--ignore-submodules=none", "--name-only", "-z")
				if delErr != nil {
					return Result{}, delErr
				}
				var deletedPaths []string
				for _, name := range strings.Split(strings.TrimSuffix(deletedRaw, "\x00"), "\x00") {
					if name != "" {
						deletedPaths = append(deletedPaths, name)
					}
				}
				addedRaw, addErr := h.Git.Run(ctx, info.Path, "diff", "--cached", "--no-renames", "--diff-filter=A", "--ignore-submodules=none", "--name-only", "-z")
				if addErr != nil {
					return Result{}, addErr
				}
				for _, name := range strings.Split(strings.TrimSuffix(addedRaw, "\x00"), "\x00") {
					if name != "" {
						stagedAddedPaths = append(stagedAddedPaths, name)
					}
				}
				if len(deletedPaths) > 0 && hasUntrackedResetObstruction(info.Path, deletedPaths, stagedAddedPaths) {
					return Result{}, fmt.Errorf("%w: paused rebase rescheduled pick reset would overwrite an untracked file", model.ErrMergeResolutionInvalid)
				}
			}
			var pendingAddedPaths []string
			if len(pendingCommits) > 0 {
				headForReplay, hReplayErr := h.Git.ReadPublicationSource(ctx, info.Path, "rev-parse", "--verify", "HEAD^{commit}")
				if hReplayErr != nil {
					return Result{}, hReplayErr
				}
				var replayErr error
				pendingAddedPaths, replayErr = h.Git.IsolatedReplayWritePaths(ctx, info.Path, strings.TrimSpace(headForReplay), pendingCommits)
				if replayErr != nil {
					return Result{}, replayErr
				}
			}
			if len(pendingAddedPaths) > 0 {
				seenLookup := make(map[string]struct{}, len(pendingAddedPaths))
				lookupPaths := make([]string, 0, len(pendingAddedPaths))
				for _, name := range pendingAddedPaths {
					for idx := strings.IndexByte(name, '/'); idx >= 0; {
						prefix := name[:idx]
						if _, seen := seenLookup[prefix]; !seen {
							seenLookup[prefix] = struct{}{}
							lookupPaths = append(lookupPaths, prefix)
						}
						next := strings.IndexByte(name[idx+1:], '/')
						if next < 0 {
							break
						}
						idx += 1 + next
					}
					if _, seen := seenLookup[name]; !seen {
						seenLookup[name] = struct{}{}
						lookupPaths = append(lookupPaths, name)
					}
				}
				lsArgs := append([]string{"--literal-pathspecs", "ls-tree", "-r", "-z", "--name-only", "HEAD", "--"}, lookupPaths...)
				headTrackedRaw, hErr := h.Git.ReadPublicationSource(ctx, info.Path, lsArgs...)
				if hErr != nil {
					return Result{}, hErr
				}
				trackedExisting := append([]string(nil), stagedAddedPaths...)
				for _, name := range strings.Split(strings.TrimSuffix(headTrackedRaw, "\x00"), "\x00") {
					if name != "" {
						trackedExisting = append(trackedExisting, name)
					}
				}
				if hasUntrackedResetObstruction(info.Path, pendingAddedPaths, trackedExisting) {
					return Result{}, fmt.Errorf("%w: paused rebase rescheduled pick would overwrite an untracked file", model.ErrMergeResolutionInvalid)
				}
			}
			if stagedNow != "" {
				if _, resetErr := h.Git.Run(ctx, info.Path, "reset", "--hard", "HEAD"); resetErr != nil {
					return Result{}, resetErr
				}
			}
		}
		continueArgs := []string{"-c", "rerere.enabled=false"}
		if rescheduledPick {
			continueArgs = append(continueArgs,
				"-c", "merge.directoryRenames=conflict",
				"-c", "merge.renames=true",
				"-c", "merge.renameLimit=0",
				"-c", "diff.renames=true",
				"-c", "diff.renameLimit=0",
			)
		}
		continueArgs = append(continueArgs, "rebase", "--continue")
		replayOut, replayErr := h.RunCommit(ctx, info.Path, []string{"LC_ALL=C"}, continueArgs...)
		if _, replayCmdOut, ok := h.Git.commandError(replayErr); ok && (strings.Contains(replayOut, "No changes - did you forget to use 'git add'?") || strings.Contains(replayCmdOut, "No changes - did you forget to use 'git add'?") || strings.Contains(replayCmdOut, `run "git rebase --skip"`)) {
			if conflicts, cErr := h.Git.ConflictPaths(ctx, info.Path); cErr == nil && len(conflicts) == 0 {
				if staged, sErr := h.Git.Run(ctx, info.Path, "diff", "--cached", "--ignore-submodules=none", "--name-only", "-z"); sErr == nil && staged == "" {
					if !canSkipEmptyApply {
						return Result{}, fmt.Errorf("%w: paused apply rebase active commit has non-conflicted changes", model.ErrMergeResolutionInvalid)
					}
					if err := validate(ctx); err != nil {
						return Result{}, err
					}
					skipSnapAfter, snapSkipAfterErr := h.Git.pausedRebaseSnapshot(ctx, info.Path)
					if snapSkipAfterErr != nil {
						return Result{}, snapSkipAfterErr
					}
					if skipSnapAfter.meta != rebaseSnapshotBefore.meta {
						return Result{}, fmt.Errorf("%w: paused rebase state changed before skip", model.ErrMergeResolutionInvalid)
					}
					conflictsAfter, cAfterErr := h.Git.ConflictPaths(ctx, info.Path)
					if cAfterErr != nil {
						return Result{}, cAfterErr
					}
					if len(conflictsAfter) > 0 {
						return Result{}, fmt.Errorf("%w: paused rebase conflicts changed before skip", model.ErrMergeResolutionInvalid)
					}
					stagedAfter, sAfterErr := h.Git.Run(ctx, info.Path, "diff", "--cached", "--ignore-submodules=none", "--name-only", "-z")
					if sAfterErr != nil {
						return Result{}, sAfterErr
					}
					if stagedAfter != "" {
						return Result{}, fmt.Errorf("%w: paused rebase staged changes changed before skip", model.ErrMergeResolutionInvalid)
					}
					unstagedAfter, uAfterErr := h.Git.hasUnstagedChanges(ctx, info.Path)
					if uAfterErr != nil {
						return Result{}, uAfterErr
					}
					if unstagedAfter {
						return Result{}, fmt.Errorf("%w: paused rebase working tree changed before skip", model.ErrMergeResolutionInvalid)
					}
					_, replayErr = h.RunCommit(ctx, info.Path, []string{"LC_ALL=C"}, "-c", "rerere.enabled=false", "rebase", "--skip")
				}
			}
		}
		replayed, err := h.reworkRebaseResult(ctx, info.Path, replayErr)
		if err != nil {
			return Result{}, err
		}
		if _, replayCmdOut, ok := h.Git.commandError(replayErr); replayed.Status == model.MergePrepareStatusDirty && ok && strings.Contains(replayCmdOut, "you have staged changes in your working tree") {
			if err := validate(ctx); err != nil {
				return Result{}, err
			}
			_, commitErr := h.RunCommit(ctx, info.Path, nil, "-c", "core.hooksPath="+os.DevNull, "commit", "-m", "fix: complete "+issue.Identifier)
			if commitErr != nil {
				return Result{}, commitErr
			}
			if err := validate(ctx); err != nil {
				return Result{}, err
			}
			_, replayErr = h.RunCommit(ctx, info.Path, []string{"LC_ALL=C"}, "-c", "rerere.enabled=false", "rebase", "--continue")
			replayed, err = h.reworkRebaseResult(ctx, info.Path, replayErr)
			if err != nil {
				return Result{}, err
			}
		}
		if replayed.Status != model.MergePrepareStatusClean {
			replayed.BaseSHA = prepared.BaseSHA
			return replayed, nil
		}
		paused, err = h.VerifyBranch(ctx, info)
		if err != nil {
			return Result{}, err
		}
		if paused {
			return Result{}, fmt.Errorf("%w: rebase is still paused", model.ErrMergeResolutionInvalid)
		}
		expectedHead = replayed.HeadSHA
	}
	if err := h.EnsureHeadRefDirs(ctx, info.Path); err != nil {
		return Result{}, err
	}
	dirty, err := h.Git.WorktreeDirty(ctx, info.Path)
	if err != nil {
		return Result{}, err
	}
	if dirty {
		diff, err := h.CaptureDiffStat(ctx, info.Path, true)
		if err != nil {
			return Result{}, err
		}
		if !issue.HasCheckpoint {
			return Result{Status: model.MergePrepareStatusDirty, DiffStat: diff}, nil
		}
		treeSHA, isTransaction, matches, err := h.FetchCheckpointForRestore(ctx)
		if err != nil {
			return Result{}, err
		}
		headBefore, err := h.Git.Run(ctx, info.Path, "rev-parse", "--verify", "HEAD")
		if err != nil {
			return Result{}, err
		}
		headBefore = strings.TrimSpace(headBefore)
		indexBefore, err := h.Git.IndexChecksum(ctx, info.Path)
		if err != nil {
			return Result{}, err
		}
		if isTransaction || !matches(ctx, info.Path) {
			return Result{Status: model.MergePrepareStatusDirty, DiffStat: diff}, nil
		}
		staged, err := h.Git.Run(ctx, info.Path, "diff", "--cached", "--raw", "HEAD")
		if err != nil {
			return Result{}, err
		}
		if staged != "" {
			staged, err = h.Git.Run(ctx, info.Path, "diff", "--cached", "--raw", treeSHA)
			if err != nil {
				return Result{}, err
			}
			if staged != "" {
				return Result{Status: model.MergePrepareStatusDirty, DiffStat: diff}, nil
			}
		}
		if err := validate(ctx); err != nil {
			return Result{}, err
		}
		branchNow, branchErr := h.Git.Run(ctx, info.Path, "symbolic-ref", "HEAD")
		if branchErr != nil || strings.TrimSpace(branchNow) != "refs/heads/"+info.Branch {
			return Result{}, fmt.Errorf("%w: rework branch changed", model.ErrMergeResolutionInvalid)
		}
		headNow, err := h.Git.Run(ctx, info.Path, "rev-parse", "--verify", "HEAD")
		if err != nil {
			return Result{}, err
		}
		indexNow, err := h.Git.IndexChecksum(ctx, info.Path)
		if err != nil {
			return Result{}, err
		}
		if strings.TrimSpace(headNow) != headBefore || indexNow != indexBefore {
			return Result{Status: model.MergePrepareStatusDirty, DiffStat: diff}, nil
		}
		if _, err := h.Git.Run(ctx, info.Path, "read-tree", treeSHA); err != nil {
			return Result{}, fmt.Errorf("stage restored rework checkpoint: %w", err)
		}
		if _, err := h.RunCommit(ctx, info.Path, nil, "-c", "core.hooksPath="+os.DevNull, "commit", "-m", "fix: restore "+issue.Identifier+" checkpoint"); err != nil {
			return Result{}, fmt.Errorf("commit restored rework checkpoint: %w", err)
		}
		restoredHead, restoredHeadErr := h.Git.ReadPublicationSource(ctx, info.Path, "rev-parse", "--verify", "HEAD^{commit}")
		if restoredHeadErr != nil {
			return Result{}, restoredHeadErr
		}
		expectedHead = strings.TrimSpace(restoredHead)
		dirty, err := h.Git.WorktreeDirty(ctx, info.Path)
		if err != nil {
			return Result{}, err
		}
		if dirty {
			return Result{Status: model.MergePrepareStatusDirty, DiffStat: diff}, nil
		}
	}
	if base == "" {
		base, targetBranch, err = h.ResolveTargetBase(ctx, info.Path, issue, opts)
		if err != nil {
			return Result{}, err
		}
	}
	if err := validate(ctx); err != nil {
		return Result{}, err
	}
	if issue.HasSource {
		head, err := h.Git.Run(ctx, info.Path, "rev-parse", "HEAD")
		if err != nil {
			return Result{}, err
		}
		head = strings.TrimSpace(head)
		if expectedHead != "" && head != expectedHead {
			return Result{}, fmt.Errorf("%w: rework head changed during verification", model.ErrMergeResolutionInvalid)
		}
		_, sourceErr := h.Git.Run(ctx, info.Path, "merge-base", "--is-ancestor", issue.SourceVersionHeadSHA, head)
		if sourceErr != nil {
			if exitCode, _, ok := h.Git.commandError(sourceErr); !ok || exitCode != 1 {
				return Result{}, fmt.Errorf("verify retained rework ancestry: %w", sourceErr)
			}
		}
		alreadyRebasedToBase := false
		if head != issue.SourceVersionHeadSHA {
			for _, ref := range []string{model.WorktreeReworkBranchRef(opts.TargetBranch), model.WorktreeReworkBranchRef(targetBranch), model.WorktreeReworkPendingRef} {
				if rawBase, recErr := h.Git.ReadPublicationSource(ctx, info.Path, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); recErr == nil && strings.TrimSpace(rawBase) == head {
					alreadyRebasedToBase = true
					break
				}
			}
		}
		if sourceErr == nil && !alreadyRebasedToBase {
			merged, err := h.Git.Run(ctx, info.Path, "merge-tree", "--write-tree", "--merge-base="+issue.SourceVersionBaseSHA, base, head)
			if err != nil {
				if exitCode, _, ok := h.Git.commandError(err); !ok || exitCode != 1 {
					return Result{}, fmt.Errorf("compare retained rework source: %w", err)
				}
			} else {
				tree, err := h.Git.Run(ctx, info.Path, "rev-parse", base+"^{tree}")
				if err != nil {
					return Result{}, err
				}
				if strings.TrimSpace(merged) == strings.TrimSpace(tree) {
					if err := validate(ctx); err != nil {
						return Result{}, err
					}
					branchNow, branchErr := h.Git.Run(ctx, info.Path, "symbolic-ref", "HEAD")
					if branchErr != nil || strings.TrimSpace(branchNow) != "refs/heads/"+info.Branch {
						return Result{}, fmt.Errorf("%w: rework branch changed", model.ErrMergeResolutionInvalid)
					}
					headNow, headErr := h.Git.Run(ctx, info.Path, "rev-parse", "--verify", "HEAD")
					if headErr != nil {
						return Result{}, headErr
					}
					if strings.TrimSpace(headNow) != head {
						return Result{}, fmt.Errorf("%w: rework head changed during verification", model.ErrMergeResolutionInvalid)
					}
					if base != head {
						if refErr := h.Git.RecordBase(ctx, info.Path, opts.TargetBranch, targetBranch, base); refErr != nil {
							return Result{}, refErr
						}
					}
					dirtyNow, dirtyErr := h.Git.WorktreeDirty(ctx, info.Path)
					if dirtyErr != nil {
						return Result{}, dirtyErr
					}
					if dirtyNow {
						diff, diffErr := h.CaptureDiffStat(ctx, info.Path, true)
						if diffErr != nil {
							return Result{}, diffErr
						}
						return Result{Status: model.MergePrepareStatusDirty, BaseSHA: issue.SourceVersionBaseSHA, HeadSHA: head, DiffStat: diff}, nil
					}
					return Result{Status: model.MergePrepareStatusClean, BaseSHA: issue.SourceVersionBaseSHA, HeadSHA: head}, nil
				}
			}
		}
	}
	if err := validate(ctx); err != nil {
		return Result{}, err
	}
	branchNow, branchErr := h.Git.Run(ctx, info.Path, "symbolic-ref", "HEAD")
	if branchErr != nil || strings.TrimSpace(branchNow) != "refs/heads/"+info.Branch {
		return Result{}, fmt.Errorf("%w: rework branch changed", model.ErrMergeResolutionInvalid)
	}
	headBeforeStart, headBeforeStartErr := h.Git.ReadPublicationSource(ctx, info.Path, "rev-parse", "--verify", "HEAD^{commit}")
	if headBeforeStartErr != nil {
		return Result{}, headBeforeStartErr
	}
	if expectedHead != "" && strings.TrimSpace(headBeforeStart) != expectedHead {
		return Result{}, fmt.Errorf("%w: rework head changed before rebase", model.ErrMergeResolutionInvalid)
	}
	if h.Git.ValidHead(base) {
		if prevPending, pErr := h.Git.ReadPublicationSource(ctx, info.Path, "rev-parse", "--verify", "--quiet", model.WorktreeReworkPendingRef+"^{commit}"); pErr == nil {
			if prev := strings.TrimSpace(prevPending); prev != "" && prev == strings.TrimSpace(headBeforeStart) {
				if refErr := h.Git.RecordBase(ctx, info.Path, opts.TargetBranch, targetBranch, prev); refErr != nil {
					return Result{}, refErr
				}
			}
		}
		if _, refErr := h.Git.Run(ctx, info.Path, "-c", "core.hooksPath="+os.DevNull, "update-ref", "--no-deref", model.WorktreeReworkPendingRef, base); refErr != nil {
			return Result{}, fmt.Errorf("record pending rework base: %w", refErr)
		}
	}
	_, rebaseErr := h.RunCommit(ctx, info.Path, []string{"LC_ALL=C"}, "-c", "rerere.enabled=false", "rebase", "--no-update-refs", "--no-autostash", "--no-rebase-merges", base)
	prepared, err := h.reworkRebaseResult(ctx, info.Path, rebaseErr)
	if err == nil && (prepared.Status == model.MergePrepareStatusClean || prepared.Status == model.MergePrepareStatusConflict) {
		var conflictSnapBefore rebaseSnapshot
		if prepared.Status == model.MergePrepareStatusConflict {
			snap, snapErr := h.Git.pausedRebaseSnapshot(ctx, info.Path)
			if snapErr != nil {
				return Result{}, snapErr
			}
			conflictSnapBefore = snap
		}
		if valErr := validate(ctx); valErr != nil {
			return Result{}, valErr
		}
		if prepared.Status == model.MergePrepareStatusClean {
			branchAfter, branchAfterErr := h.Git.Run(ctx, info.Path, "symbolic-ref", "HEAD")
			if branchAfterErr != nil || strings.TrimSpace(branchAfter) != "refs/heads/"+info.Branch {
				return Result{}, fmt.Errorf("%w: rework branch changed after rebase", model.ErrMergeResolutionInvalid)
			}
			headAfter, headAfterErr := h.Git.ReadPublicationSource(ctx, info.Path, "rev-parse", "--verify", "HEAD^{commit}")
			if headAfterErr != nil {
				return Result{}, headAfterErr
			}
			if strings.TrimSpace(headAfter) != prepared.HeadSHA {
				return Result{}, fmt.Errorf("%w: rework head changed after rebase", model.ErrMergeResolutionInvalid)
			}
		}
		if prepared.Status == model.MergePrepareStatusConflict {
			stillPaused, pausedErr := h.Git.RebaseInProgress(ctx, info.Path)
			if pausedErr != nil {
				return Result{}, pausedErr
			}
			if !stillPaused {
				return Result{}, fmt.Errorf("%w: paused rebase ended before base recording", model.ErrMergeResolutionInvalid)
			}
			conflictSnapAfter, snapAfterErr := h.Git.pausedRebaseSnapshot(ctx, info.Path)
			if snapAfterErr != nil {
				return Result{}, snapAfterErr
			}
			if conflictSnapAfter != conflictSnapBefore {
				return Result{}, fmt.Errorf("%w: paused rebase state changed after rebase", model.ErrMergeResolutionInvalid)
			}
			conflictsAfter, cAfterErr := h.Git.ConflictPaths(ctx, info.Path)
			if cAfterErr != nil {
				return Result{}, cAfterErr
			}
			if !slices.Equal(conflictsAfter, prepared.ConflictPaths) {
				return Result{}, fmt.Errorf("%w: paused rebase conflict paths changed after rebase", model.ErrMergeResolutionInvalid)
			}
		}
		if refErr := h.Git.RecordBase(ctx, info.Path, opts.TargetBranch, targetBranch, base); refErr != nil {
			err = refErr
		}
	}
	if err == nil && prepared.Status == model.MergePrepareStatusClean {
		dirtyNow, dirtyErr := h.Git.WorktreeDirty(ctx, info.Path)
		if dirtyErr != nil {
			return Result{}, dirtyErr
		}
		if dirtyNow {
			diff, diffErr := h.CaptureDiffStat(ctx, info.Path, true)
			if diffErr != nil {
				return Result{}, diffErr
			}
			prepared.Status = model.MergePrepareStatusDirty
			prepared.DiffStat = diff
		}
	}
	prepared.BaseSHA = base
	return prepared, err
}

func (h *Host) FinalizeNativeWork(ctx context.Context, info model.Info, issue Issue, validate func(context.Context) error) (string, error) {
	info, err := h.NormalizeInfo(info)
	if err != nil {
		return "", err
	}
	releaseWorktree, err := h.AcquireWorktreeOperation(ctx, info.Path)
	if err != nil {
		return "", err
	}
	defer releaseWorktree()
	paused, err := h.VerifyBranch(ctx, info)
	if err != nil {
		return "", err
	}
	if validate == nil {
		return "", errors.New("native completion authority is unavailable")
	}
	if err := validate(ctx); err != nil {
		return "", err
	}
	if !paused {
		headBefore, err := h.Git.Run(ctx, info.Path, "rev-parse", "--verify", "HEAD")
		if err != nil {
			return "", err
		}
		headBefore = strings.TrimSpace(headBefore)
		indexBefore, err := h.Git.IndexChecksum(ctx, info.Path)
		if err != nil {
			return "", err
		}
		unstaged, err := h.Git.hasUnstagedChanges(ctx, info.Path)
		if err != nil {
			return "", err
		}
		if unstaged {
			return "", &SourceFinalizationIncomplete{Status: model.MergePrepareStatusDirty}
		}
		staged, err := h.Git.Run(ctx, info.Path, "diff", "--cached", "--ignore-submodules=none", "--name-only", "-z")
		if err != nil {
			return "", err
		}
		if staged != "" && issue.NoChangeNeeded {
			return "", errors.New("no-change completion requires no staged source changes")
		}
		if staged != "" {
			if err := validate(ctx); err != nil {
				return "", err
			}
			branchNow, branchErr := h.Git.Run(ctx, info.Path, "symbolic-ref", "HEAD")
			if branchErr != nil || strings.TrimSpace(branchNow) != "refs/heads/"+info.Branch {
				return "", fmt.Errorf("%w: finalized branch changed before commit", model.ErrMergeResolutionInvalid)
			}
			headNow, headErr := h.Git.Run(ctx, info.Path, "rev-parse", "--verify", "HEAD")
			if headErr != nil {
				return "", headErr
			}
			indexNow, indexErr := h.Git.IndexChecksum(ctx, info.Path)
			if indexErr != nil {
				return "", indexErr
			}
			if strings.TrimSpace(headNow) != headBefore || indexNow != indexBefore {
				return "", fmt.Errorf("%w: finalized checkout changed before commit", model.ErrMergeResolutionInvalid)
			}
			unstagedNow, unstagedErr := h.Git.hasUnstagedChanges(ctx, info.Path)
			if unstagedErr != nil {
				return "", unstagedErr
			}
			if unstagedNow {
				return "", &SourceFinalizationIncomplete{Status: model.MergePrepareStatusDirty}
			}
			_, commitErr := h.RunCommit(ctx, info.Path, nil, "-c", "core.hooksPath="+os.DevNull, "commit", "-m", "fix: complete "+issue.Identifier)
			if commitErr != nil {
				return "", commitErr
			}
		}
	}
	if !issue.NativeRework && !issue.NoChangeNeeded && !paused {
		return "", h.Git.verifyFinalizedWorktree(ctx, info.Path)
	}
	if err := validate(ctx); err != nil {
		return "", err
	}
	prepared, err := h.prepare(ctx, info, issue, Options{TargetBranch: issue.ProgressBaseRef}, validate)
	if err != nil {
		return "", err
	}
	if prepared.Status == model.MergePrepareStatusDirty || prepared.Status == model.MergePrepareStatusConflict {
		return "", &SourceFinalizationIncomplete{Status: prepared.Status}
	}
	if !issue.NoChangeNeeded && issue.HasSource && prepared.HeadSHA == prepared.BaseSHA && prepared.HeadSHA != issue.SourceVersionHeadSHA {
		if err := validate(ctx); err != nil {
			return "", err
		}
		branchNow, branchErr := h.Git.Run(ctx, info.Path, "symbolic-ref", "HEAD")
		if branchErr != nil || strings.TrimSpace(branchNow) != "refs/heads/"+info.Branch {
			return "", fmt.Errorf("%w: finalized branch changed before reconciliation commit", model.ErrMergeResolutionInvalid)
		}
		headNow, headErr := h.Git.Run(ctx, info.Path, "rev-parse", "--verify", "HEAD")
		if headErr != nil {
			return "", headErr
		}
		if strings.TrimSpace(headNow) != prepared.HeadSHA {
			return "", fmt.Errorf("%w: finalized head changed before reconciliation commit", model.ErrMergeResolutionInvalid)
		}
		if err := h.Git.verifyFinalizedWorktree(ctx, info.Path); err != nil {
			return "", err
		}
		_, commitErr := h.RunCommit(ctx, info.Path, nil, "-c", "core.hooksPath="+os.DevNull, "commit", "--allow-empty", "-m", "fix: reconcile "+issue.Identifier)
		if commitErr != nil {
			return "", commitErr
		}
	}
	return prepared.BaseSHA, h.Git.verifyFinalizedWorktree(ctx, info.Path)
}

func (h *Host) VerifyBranch(ctx context.Context, info model.Info) (bool, error) {
	owned, err := h.InfoForIssue()
	if err != nil {
		return false, err
	}
	if info.Path != owned.Path || info.Branch == "" || info.Branch != owned.Branch {
		return false, fmt.Errorf("%w: rework is not on the assigned workspace branch", model.ErrMergeResolutionInvalid)
	}
	if err := h.ValidateCreatedWorktree(ctx, info.Path); err != nil {
		return false, err
	}
	paused, err := h.Git.RebaseInProgress(ctx, info.Path)
	if err != nil {
		return false, err
	}
	if !paused {
		branch, err := h.Git.Run(ctx, info.Path, "symbolic-ref", "HEAD")
		if err != nil {
			return false, err
		}
		if strings.TrimSpace(branch) != "refs/heads/"+info.Branch {
			return false, fmt.Errorf("%w: rework branch changed", model.ErrMergeResolutionInvalid)
		}
		return false, nil
	}
	if ref, err := h.Git.ReadPublicationSource(ctx, info.Path, "symbolic-ref", "--quiet", "HEAD"); err == nil && strings.TrimSpace(ref) != "" {
		return false, fmt.Errorf("%w: paused rebase HEAD must be detached", model.ErrMergeResolutionInvalid)
	} else if err != nil {
		if exitCode, _, ok := h.Git.commandError(err); !ok || exitCode != 1 {
			return false, err
		}
	}
	for _, kind := range []string{"rebase-merge", "rebase-apply"} {
		dir, err := h.Git.PathFor(ctx, info.Path, kind)
		if err != nil {
			return false, err
		}
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return false, err
		}
		name, err := readRegularGitFile(filepath.Join(dir, "head-name"))
		if err != nil {
			return false, err
		}
		if strings.TrimSpace(string(name)) != "refs/heads/"+info.Branch {
			return false, fmt.Errorf("%w: paused rebase belongs to another branch", model.ErrMergeResolutionInvalid)
		}
		original, err := readRegularGitFile(filepath.Join(dir, "orig-head"))
		if err != nil {
			return false, err
		}
		branchHead, err := h.Git.Run(ctx, info.Path, "rev-parse", "refs/heads/"+info.Branch)
		if err != nil {
			return false, err
		}
		if strings.TrimSpace(branchHead) != strings.TrimSpace(string(original)) {
			return false, fmt.Errorf("%w: assigned branch moved during rebase", model.ErrMergeResolutionInvalid)
		}
		updates, err := readRegularGitFile(filepath.Join(dir, "update-refs"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		if strings.TrimSpace(string(updates)) != "" {
			return false, fmt.Errorf("%w: paused rebase updates additional refs", model.ErrMergeResolutionInvalid)
		}
		autostash, err := readRegularGitFile(filepath.Join(dir, "autostash"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		if strings.TrimSpace(string(autostash)) != "" {
			return false, fmt.Errorf("%w: paused rebase carries autostash changes", model.ErrMergeResolutionInvalid)
		}
		for _, meta := range []string{"strategy", "strategy_opts"} {
			rawMeta, metaErr := readRegularGitFile(filepath.Join(dir, meta))
			if metaErr != nil && !errors.Is(metaErr, os.ErrNotExist) {
				return false, metaErr
			}
			if strings.TrimSpace(string(rawMeta)) != "" {
				return false, fmt.Errorf("%w: paused rebase uses custom merge strategy", model.ErrMergeResolutionInvalid)
			}
		}
		if kind == "rebase-merge" {
			todo, err := readRegularGitFile(filepath.Join(dir, "git-rebase-todo"))
			if err != nil {
				return false, err
			}
			for _, line := range strings.Split(string(todo), "\n") {
				line = strings.TrimSpace(line)
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				fields := strings.Fields(line)
				if len(fields) < 2 || (fields[0] != "pick" && fields[0] != "p") {
					return false, fmt.Errorf("%w: paused rebase contains operations outside source replay", model.ErrMergeResolutionInvalid)
				}
			}
		}
	}
	return true, nil
}
