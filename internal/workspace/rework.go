package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/reworkdirty"
)

const worktreeReworkPendingRef = reworkdirty.PendingRef

type ReworkPreparationReason string

const (
	ReworkPreparationFailed           ReworkPreparationReason = "preparation_failed"
	ReworkPreparationDirtyWorktree    ReworkPreparationReason = "dirty_worktree"
	ReworkPreparationRebaseInProgress ReworkPreparationReason = "rebase_in_progress"
	ReworkPreparationSigningFailed    ReworkPreparationReason = "signing_failed"
	ReworkPreparationFetchFailed      ReworkPreparationReason = "fetch_failed"
	ReworkPreparationGitFailed        ReworkPreparationReason = "git_failed"
)

type ReworkPreparationError struct {
	Reason ReworkPreparationReason
	Err    error
}

func (e *ReworkPreparationError) Error() string {
	return "rework preparation failed: " + string(e.Reason)
}

func (e *ReworkPreparationError) Unwrap() error {
	return e.Err
}

func reworkPreparationError(err error) error {
	if err == nil {
		return nil
	}
	var preparationErr *ReworkPreparationError
	if errors.As(err, &preparationErr) {
		return err
	}
	reason := ReworkPreparationFailed
	if errors.Is(err, reworkdirty.ErrDirtyWorktree) {
		reason = ReworkPreparationDirtyWorktree
	}
	var commandErr *CommandError
	if errors.As(err, &commandErr) {
		reason = ReworkPreparationGitFailed
		output := commandErr.Output
		switch {
		case strings.Contains(output, "cannot rebase: You have unstaged changes"), strings.Contains(output, "Your index contains uncommitted changes"), strings.Contains(output, "you have staged changes in your working tree"):
			reason = ReworkPreparationDirtyWorktree
		case strings.Contains(output, commitSigningFailureMarker), strings.Contains(output, "gpg failed to sign the data"), strings.Contains(output, "signing failed:"):
			reason = ReworkPreparationSigningFailed
		case strings.Contains(output, "already a rebase-merge directory"), strings.Contains(output, "already a rebase-apply directory"), strings.Contains(output, "It looks like 'git am' is in progress"):
			reason = ReworkPreparationRebaseInProgress
		}
	}
	return &ReworkPreparationError{Reason: reason, Err: err}
}

func reworkWorktreeDirty(ctx context.Context, path string) (bool, error) {
	status, err := readGitAtWithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "status", "--porcelain=v1", "-z", "--untracked-files=normal", "--ignore-submodules=none")
	return status != "", err
}

func reworkHasUnstagedChanges(ctx context.Context, path string) (bool, error) {
	unstaged, err := readGitAtWithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "diff", "--ignore-submodules=none", "--name-only", "-z")
	if err != nil || unstaged != "" {
		return unstaged != "", err
	}
	untracked, err := readGitAtWithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "ls-files", "--others", "--exclude-standard", "-z")
	return untracked != "", err
}

func (l *LocalGit) PrepareRework(ctx context.Context, info Info, issue Issue, opts MergePrepareOptions, validate func(context.Context) error) (result MergePrepareResult, err error) {
	defer func() { err = reworkPreparationError(err) }()
	info, err = l.normalizeInfo(info, issue)
	if err != nil {
		return MergePrepareResult{}, err
	}
	releaseWorktree, err := acquireWorktreeOperation(ctx, info.Path)
	if err != nil {
		return MergePrepareResult{}, err
	}
	defer releaseWorktree()
	return l.prepareRework(ctx, info, issue, opts, validate)
}

func (l *LocalGit) prepareRework(ctx context.Context, info Info, issue Issue, opts MergePrepareOptions, validate func(context.Context) error) (MergePrepareResult, error) {
	paused, err := l.verifyReworkBranch(ctx, info, issue)
	if err != nil {
		if active, stateErr := rebaseInProgress(ctx, info.Path); stateErr == nil && active {
			return MergePrepareResult{}, &ReworkPreparationError{Reason: ReworkPreparationRebaseInProgress, Err: err}
		}
		return MergePrepareResult{}, err
	}
	if validate == nil {
		return MergePrepareResult{}, errors.New("native completion authority is unavailable")
	}
	if err := validate(ctx); err != nil {
		return MergePrepareResult{}, err
	}
	base, targetBranch, err := l.resolveReworkTargetBase(ctx, info.Path, issue, opts)
	if err != nil {
		return MergePrepareResult{}, err
	}
	dirtySnap, hasPending, err := reworkdirty.LoadPending(ctx, info.Path)
	if err != nil {
		return MergePrepareResult{}, err
	}
	if paused {
		abortPaused := hasPending
		if !abortPaused && issue.RequireCurrentBase && !issue.NoChangeNeeded && gitexec.ValidHead(base) {
			if _, ancErr := runGitAt(ctx, info.Path, "merge-base", "--is-ancestor", base, "HEAD"); ancErr != nil {
				var commandErr *CommandError
				if !errors.As(ancErr, &commandErr) || commandErr.ExitCode != 1 {
					return MergePrepareResult{}, fmt.Errorf("verify paused rework base ancestry: %w", ancErr)
				}
				abortPaused = true
			}
		}
		if abortPaused {
			if !hasPending {
				branchHeadOut, bhErr := runGitAt(ctx, info.Path, "rev-parse", "--verify", "refs/heads/"+info.Branch+"^{commit}")
				if bhErr != nil {
					return MergePrepareResult{}, fmt.Errorf("resolve paused rework branch head: %w", bhErr)
				}
				pausedHeadOut, phErr := runGitAt(ctx, info.Path, "rev-parse", "--verify", "HEAD^{commit}")
				if phErr != nil {
					return MergePrepareResult{}, fmt.Errorf("resolve paused rework head: %w", phErr)
				}
				branchHead := strings.TrimSpace(branchHeadOut)
				pausedHead := strings.TrimSpace(pausedHeadOut)
				collisions, collErr := dirtyWorktreeResetCollisions(ctx, info.Path, branchHead, base)
				if collErr != nil {
					return MergePrepareResult{}, fmt.Errorf("check paused rework collisions: %w", collErr)
				}
				captured, capErr := reworkdirty.CapturePausedRebase(ctx, info.Path, branchHead, pausedHead, collisions)
				if capErr != nil {
					return MergePrepareResult{}, capErr
				}
				if captured.HasPending() {
					if err := reworkdirty.PersistPending(ctx, info.Path, &captured); err != nil {
						return MergePrepareResult{}, err
					}
					dirtySnap = captured
					hasPending = true
				}
				if len(collisions) != 0 {
					if err := reworkdirty.RemoveUntracked(ctx, info.Path, dirtySnap, collisions); err != nil {
						return MergePrepareResult{}, err
					}
				}
			} else if dirtySnap.HasUntracked() {
				if err := reworkdirty.RemoveUntracked(ctx, info.Path, dirtySnap, nil); err != nil {
					return MergePrepareResult{}, err
				}
			}
			abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			_, abortErr := runGitAt(abortCtx, info.Path, "rebase", "--abort")
			cancel()
			if abortErr != nil {
				return MergePrepareResult{}, abortErr
			}
			paused = false
		}
	}
	if paused {
		if err := recordWorktreeReworkBase(ctx, info.Path, opts.TargetBranch, targetBranch, base); err != nil {
			return MergePrepareResult{}, err
		}
		pausedHead := ""
		if headOut, headErr := runGitAt(ctx, info.Path, "rev-parse", "HEAD"); headErr == nil {
			pausedHead = strings.TrimSpace(headOut)
		}
		conflicts, cErr := reworkConflictPaths(ctx, info.Path)
		if cErr != nil {
			return MergePrepareResult{}, cErr
		}
		if len(conflicts) != 0 {
			return MergePrepareResult{
				Status:        MergePrepareStatusConflict,
				BaseSHA:       base,
				HeadSHA:       pausedHead,
				ConflictPaths: conflicts,
				Message:       "Resolve the rebase conflicts and complete or abort the rebase: " + strings.Join(conflicts, ", "),
			}, nil
		}
		return MergePrepareResult{
			Status:  MergePrepareStatusDirty,
			BaseSHA: base,
			HeadSHA: pausedHead,
			Message: "A rebase is in progress in this worktree. Complete or abort the rebase before finishing.",
		}, nil
	}
	dirty, err := reworkWorktreeDirty(ctx, info.Path)
	if err != nil {
		return MergePrepareResult{}, err
	}
	headOut, err := readGitAt(ctx, info.Path, "rev-parse", "HEAD")
	if err != nil {
		return MergePrepareResult{}, err
	}
	head := strings.TrimSpace(headOut)
	if hasPending {
		if !issue.RequireCurrentBase || issue.NoChangeNeeded || !gitexec.ValidHead(base) {
			if err := reworkdirty.Restore(ctx, info.Path, dirtySnap); err != nil {
				return MergePrepareResult{}, err
			}
			dirtySnap = reworkdirty.Snapshot{}
			hasPending = false
			headOut, err = runGitAt(ctx, info.Path, "rev-parse", "HEAD")
			if err != nil {
				return MergePrepareResult{}, err
			}
			head = strings.TrimSpace(headOut)
			dirty, err = reworkWorktreeDirty(ctx, info.Path)
			if err != nil {
				return MergePrepareResult{}, err
			}
		} else {
			dirty = true
			if err := reworkdirty.RemoveUntracked(ctx, info.Path, dirtySnap, nil); err != nil {
				return MergePrepareResult{}, err
			}
			if _, err := runGitAt(ctx, info.Path, "-c", "core.hooksPath="+os.DevNull, "reset", "--hard", head); err != nil {
				return MergePrepareResult{}, err
			}
		}
	}
	if !hasPending && dirty {
		needsBaseUpdate := false
		if issue.RequireCurrentBase && !issue.NoChangeNeeded && gitexec.ValidHead(base) && head != base {
			if _, baseAncErr := runGitAt(ctx, info.Path, "merge-base", "--is-ancestor", base, head); baseAncErr != nil {
				var commandErr *CommandError
				if !errors.As(baseAncErr, &commandErr) || commandErr.ExitCode != 1 {
					return MergePrepareResult{}, fmt.Errorf("verify rework base ancestry: %w", baseAncErr)
				}
				needsBaseUpdate = true
			}
		}
		if !needsBaseUpdate {
			if err := recordWorktreeReworkBase(ctx, info.Path, opts.TargetBranch, targetBranch, base); err != nil {
				return MergePrepareResult{}, err
			}
			conflicts, cErr := reworkConflictPaths(ctx, info.Path)
			if cErr != nil {
				return MergePrepareResult{}, cErr
			}
			if len(conflicts) != 0 {
				return MergePrepareResult{
					Status:        MergePrepareStatusConflict,
					BaseSHA:       base,
					HeadSHA:       head,
					ConflictPaths: conflicts,
					Message:       "Rebasing onto the required current target base conflicts: " + strings.Join(conflicts, ", "),
				}, nil
			}
			diff, diffErr := gitDiffStat(ctx, info.Path, true)
			if diffErr != nil {
				return MergePrepareResult{}, diffErr
			}
			return MergePrepareResult{Status: MergePrepareStatusDirty, BaseSHA: base, HeadSHA: head, DiffStat: diff}, nil
		}
		collisions, err := dirtyWorktreeResetCollisions(ctx, info.Path, head, base)
		if err != nil {
			return MergePrepareResult{}, fmt.Errorf("check dirty rework collisions: %w", err)
		}
		dirtySnap, err = reworkdirty.CaptureWithUntracked(ctx, info.Path, head, collisions)
		if err != nil {
			return MergePrepareResult{}, err
		}
		if dirtySnap.HasPending() {
			if err := reworkdirty.PersistPending(ctx, info.Path, &dirtySnap); err != nil {
				return MergePrepareResult{}, err
			}
		}
		if len(collisions) != 0 {
			if err := reworkdirty.RemoveUntracked(ctx, info.Path, dirtySnap, collisions); err != nil {
				return MergePrepareResult{}, err
			}
		}
		if dirtySnap.HasPending() || len(collisions) != 0 {
			if _, err := runGitAt(ctx, info.Path, "-c", "core.hooksPath="+os.DevNull, "reset", "--hard", head); err != nil {
				return MergePrepareResult{}, err
			}
			if l.reworkAfterResetHook != nil {
				if err := l.reworkAfterResetHook(ctx); err != nil {
					return MergePrepareResult{}, err
				}
			}
		}
	}
	if !issue.NoChangeNeeded && gitexec.ValidHead(base) {
		delivered := head == base
		if !delivered {
			_, ancErr := runGitAt(ctx, info.Path, "merge-base", "--is-ancestor", head, base)
			delivered = ancErr == nil
		}
		if delivered {
			if issue.RequireCurrentBase {
				if head != base {
					if _, ffErr := runGitAt(ctx, info.Path, "-c", "core.hooksPath="+os.DevNull, "merge", "--ff-only", base); ffErr != nil {
						if dirtySnap.HasPending() {
							ffErr = errors.Join(ffErr, reworkdirty.Restore(ctx, info.Path, dirtySnap))
						}
						return MergePrepareResult{}, fmt.Errorf("fast-forward rework branch to current base: %w", withCommandOutput(ffErr))
					}
					headOut, err := runGitAt(ctx, info.Path, "rev-parse", "HEAD")
					if err != nil {
						if dirtySnap.HasPending() {
							err = errors.Join(err, reworkdirty.Restore(ctx, info.Path, dirtySnap))
						}
						return MergePrepareResult{}, err
					}
					head = strings.TrimSpace(headOut)
					if l.reworkAfterRebaseHook != nil {
						if err := l.reworkAfterRebaseHook(ctx); err != nil {
							return MergePrepareResult{}, err
						}
					}
				}
				if dirtySnap.HasPending() {
					conflicts, conflicted, replayErr := reworkdirty.Replay(ctx, info.Path, head, dirtySnap)
					if replayErr != nil {
						return MergePrepareResult{}, replayErr
					}
					if conflicted {
						if err := recordWorktreeReworkBase(ctx, info.Path, opts.TargetBranch, targetBranch, base); err != nil {
							return MergePrepareResult{}, err
						}
						return MergePrepareResult{
							Status:        MergePrepareStatusConflict,
							BaseSHA:       base,
							HeadSHA:       head,
							ConflictPaths: conflicts,
							Message:       "Rebasing onto the required current target base conflicts: " + strings.Join(conflicts, ", "),
						}, nil
					}
				}
				if err := recordWorktreeReworkBase(ctx, info.Path, opts.TargetBranch, targetBranch, base); err != nil {
					return MergePrepareResult{}, err
				}
				if dirty {
					stillDirty, err := reworkWorktreeDirty(ctx, info.Path)
					if err != nil {
						return MergePrepareResult{}, err
					}
					if stillDirty {
						diff, diffErr := gitDiffStat(ctx, info.Path, true)
						if diffErr != nil {
							return MergePrepareResult{}, diffErr
						}
						return MergePrepareResult{Status: MergePrepareStatusDirty, BaseSHA: base, HeadSHA: head, DiffStat: diff}, nil
					}
				}
				return MergePrepareResult{Status: MergePrepareStatusClean, BaseSHA: base, HeadSHA: head}, nil
			}
			preservedBase := ""
			if issue.Source != nil && gitexec.ValidHead(issue.Source.Version.BaseSHA) {
				preservedBase = issue.Source.Version.BaseSHA
				if err := recordWorktreeReworkBase(ctx, info.Path, opts.TargetBranch, targetBranch, preservedBase); err != nil {
					return MergePrepareResult{}, err
				}
			}
			return MergePrepareResult{Status: MergePrepareStatusClean, BaseSHA: preservedBase, HeadSHA: head}, nil
		}
		if issue.RequireCurrentBase {
			if _, baseAncErr := runGitAt(ctx, info.Path, "merge-base", "--is-ancestor", base, head); baseAncErr != nil {
				var commandErr *CommandError
				if !errors.As(baseAncErr, &commandErr) || commandErr.ExitCode != 1 {
					if dirtySnap.HasPending() {
						baseAncErr = errors.Join(baseAncErr, reworkdirty.Restore(ctx, info.Path, dirtySnap))
					}
					return MergePrepareResult{}, fmt.Errorf("verify rework base ancestry: %w", baseAncErr)
				}
				mergesOut, mergeListErr := runGitAt(ctx, info.Path, "rev-list", "--merges", "--max-count=1", base+".."+head)
				if mergeListErr != nil {
					if dirtySnap.HasPending() {
						mergeListErr = errors.Join(mergeListErr, reworkdirty.Restore(ctx, info.Path, dirtySnap))
					}
					return MergePrepareResult{}, fmt.Errorf("inspect rework merge history: %w", mergeListErr)
				}
				if strings.TrimSpace(mergesOut) != "" {
					rebasedHead, conflicts, conflicted, integrateErr := l.integrateMergeCheckpointOntoBase(ctx, info.Path, info.Branch, base, head, true)
					if integrateErr != nil {
						if dirtySnap.HasPending() {
							integrateErr = errors.Join(integrateErr, reworkdirty.Restore(ctx, info.Path, dirtySnap))
						}
						return MergePrepareResult{}, integrateErr
					}
					if conflicted {
						if dirtySnap.HasPending() {
							if rebasedHead != "" {
								replayedConflicts, replayErr := reworkdirty.ReplayOntoPausedRebase(ctx, info.Path, dirtySnap)
								if replayErr != nil {
									abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
									_, abortErr := runGitAt(abortCtx, info.Path, "rebase", "--abort")
									cancel()
									restoreErr := reworkdirty.Restore(ctx, info.Path, dirtySnap)
									return MergePrepareResult{}, errors.Join(replayErr, abortErr, restoreErr)
								}
								conflicts = replayedConflicts
							} else {
								if restoreErr := reworkdirty.Restore(ctx, info.Path, dirtySnap); restoreErr != nil {
									return MergePrepareResult{}, restoreErr
								}
							}
						}
						if err := recordWorktreeReworkBase(ctx, info.Path, opts.TargetBranch, targetBranch, base); err != nil {
							return MergePrepareResult{}, err
						}
						if rebasedHead != "" && len(conflicts) == 0 {
							return MergePrepareResult{
								Status:  MergePrepareStatusDirty,
								BaseSHA: base,
								HeadSHA: rebasedHead,
								Message: "A rebase is in progress in this worktree. Complete or abort the rebase before finishing.",
							}, nil
						}
						conflictHead := head
						msg := "Rebasing onto the required current target base conflicts; integrate the fetched target base and resolve conflicts."
						if rebasedHead != "" {
							conflictHead = rebasedHead
							msg = "Rebasing onto the required current target base conflicts; resolve the rebase conflicts and complete the rebase."
						}
						if len(conflicts) != 0 {
							msg = "Rebasing onto the required current target base conflicts: " + strings.Join(conflicts, ", ")
						}
						return MergePrepareResult{
							Status:        MergePrepareStatusConflict,
							BaseSHA:       base,
							HeadSHA:       conflictHead,
							ConflictPaths: conflicts,
							Message:       msg,
						}, nil
					}
					head = rebasedHead
				} else {
					if _, rebaseErr := l.runCommit(ctx, info.Path, nil, "-c", "core.hooksPath="+os.DevNull, "rebase", "--reapply-cherry-picks", base); rebaseErr != nil {
						active, stateErr := rebaseInProgress(ctx, info.Path)
						if stateErr != nil {
							if dirtySnap.HasPending() {
								stateErr = errors.Join(stateErr, reworkdirty.Restore(ctx, info.Path, dirtySnap))
							}
							return MergePrepareResult{}, errors.Join(rebaseErr, stateErr)
						}
						if !active {
							if dirtySnap.HasPending() {
								rebaseErr = errors.Join(rebaseErr, reworkdirty.Restore(ctx, info.Path, dirtySnap))
							}
							return MergePrepareResult{}, rebaseErr
						}
						var conflicts []string
						var cErr error
						if dirtySnap.HasPending() {
							conflicts, cErr = reworkdirty.ReplayOntoPausedRebase(ctx, info.Path, dirtySnap)
							if cErr != nil {
								abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
								_, abortErr := runGitAt(abortCtx, info.Path, "rebase", "--abort")
								cancel()
								restoreErr := reworkdirty.Restore(ctx, info.Path, dirtySnap)
								return MergePrepareResult{}, errors.Join(rebaseErr, cErr, abortErr, restoreErr)
							}
						} else {
							conflicts, cErr = reworkConflictPaths(ctx, info.Path)
							if cErr != nil {
								return MergePrepareResult{}, errors.Join(rebaseErr, cErr)
							}
						}
						if err := recordWorktreeReworkBase(ctx, info.Path, opts.TargetBranch, targetBranch, base); err != nil {
							return MergePrepareResult{}, err
						}
						conflictHead := head
						if curHeadOut, headErr := runGitAt(ctx, info.Path, "rev-parse", "HEAD"); headErr == nil {
							conflictHead = strings.TrimSpace(curHeadOut)
						}
						if len(conflicts) == 0 {
							return MergePrepareResult{
								Status:  MergePrepareStatusDirty,
								BaseSHA: base,
								HeadSHA: conflictHead,
								Message: "A rebase is in progress in this worktree. Complete or abort the rebase before finishing.",
							}, nil
						}
						msg := "Rebasing onto the required current target base conflicts: " + strings.Join(conflicts, ", ")
						return MergePrepareResult{
							Status:        MergePrepareStatusConflict,
							BaseSHA:       base,
							HeadSHA:       conflictHead,
							ConflictPaths: conflicts,
							Message:       msg,
						}, nil
					}
					rebasedOut, err := runGitAt(ctx, info.Path, "rev-parse", "HEAD")
					if err != nil {
						if dirtySnap.HasPending() {
							err = errors.Join(err, reworkdirty.Restore(ctx, info.Path, dirtySnap))
						}
						return MergePrepareResult{}, err
					}
					head = strings.TrimSpace(rebasedOut)
				}
				if err := recordWorktreePhaseRebase(ctx, info.Path, head); err != nil {
					return MergePrepareResult{}, err
				}
				if l.reworkAfterRebaseHook != nil {
					if err := l.reworkAfterRebaseHook(ctx); err != nil {
						return MergePrepareResult{}, err
					}
				}
			}
			if dirtySnap.HasPending() {
				conflicts, conflicted, replayErr := reworkdirty.Replay(ctx, info.Path, head, dirtySnap)
				if replayErr != nil {
					return MergePrepareResult{}, replayErr
				}
				if conflicted {
					if err := recordWorktreeReworkBase(ctx, info.Path, opts.TargetBranch, targetBranch, base); err != nil {
						return MergePrepareResult{}, err
					}
					return MergePrepareResult{
						Status:        MergePrepareStatusConflict,
						BaseSHA:       base,
						HeadSHA:       head,
						ConflictPaths: conflicts,
						Message:       "Rebasing onto the required current target base conflicts: " + strings.Join(conflicts, ", "),
					}, nil
				}
			}
		}
	}
	if err := recordWorktreeReworkBase(ctx, info.Path, opts.TargetBranch, targetBranch, base); err != nil {
		return MergePrepareResult{}, err
	}
	if dirty {
		stillDirty, err := reworkWorktreeDirty(ctx, info.Path)
		if err != nil {
			return MergePrepareResult{}, err
		}
		if stillDirty {
			diff, diffErr := gitDiffStat(ctx, info.Path, true)
			if diffErr != nil {
				return MergePrepareResult{}, diffErr
			}
			return MergePrepareResult{Status: MergePrepareStatusDirty, BaseSHA: base, HeadSHA: head, DiffStat: diff}, nil
		}
	}
	return MergePrepareResult{Status: MergePrepareStatusClean, BaseSHA: base, HeadSHA: head}, nil
}

func (l *LocalGit) integrateMergeCheckpointOntoBase(ctx context.Context, path, branch, base, head string, leavePausedConflict bool) (string, []string, bool, error) {
	out, err := runGitAt(ctx, path, "merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", base, head)
	if err != nil {
		var commandErr *CommandError
		if errors.As(err, &commandErr) && commandErr.ExitCode == 1 {
			conflicts := parseMergeTreeConflictPaths(commandErr.Output)
			if !leavePausedConflict {
				return "", conflicts, true, nil
			}
			return l.pauseMergeCheckpointConflictOnBase(ctx, path, branch, base, head, conflicts)
		}
		return "", nil, false, fmt.Errorf("compute merge-preserving rework tree: %w", err)
	}
	mergedTree := strings.TrimSpace(strings.SplitN(out, "\x00", 2)[0])
	if !gitexec.ValidHead(mergedTree) {
		return "", nil, false, fmt.Errorf("invalid merge-preserving rework tree: %q", mergedTree)
	}
	baseTreeOut, err := runGitAt(ctx, path, "rev-parse", "--verify", base+"^{tree}")
	if err != nil {
		return "", nil, false, err
	}
	baseTree := strings.TrimSpace(baseTreeOut)
	collisions, err := untrackedTreeCollisionPaths(ctx, path, baseTree, mergedTree)
	if err != nil {
		return "", nil, false, fmt.Errorf("check untracked rework collisions: %w", err)
	}
	if len(collisions) != 0 {
		return "", collisions, true, nil
	}
	targetCommit := base
	if mergedTree != baseTree {
		msgOut, err := runGitAt(ctx, path, "log", "-1", "--format=%B", head)
		if err != nil {
			return "", nil, false, err
		}
		msg := strings.TrimSpace(msgOut)
		if msg == "" {
			msg = "rework: integrate checkpoint onto current base"
		}
		commitOut, err := l.runCommit(ctx, path, nil, "commit-tree", mergedTree, "-p", base, "-m", msg)
		if err != nil {
			return "", nil, false, err
		}
		targetCommit = strings.TrimSpace(commitOut)
		if !gitexec.ValidHead(targetCommit) {
			return "", nil, false, fmt.Errorf("invalid merge-preserving rework commit: %q", targetCommit)
		}
	}
	if l.reworkBeforeBranchUpdateHook != nil {
		if err := l.reworkBeforeBranchUpdateHook(ctx); err != nil {
			return "", nil, false, err
		}
	}
	if _, err := runGitAt(ctx, path, "-c", "core.hooksPath="+os.DevNull, "reset", "--hard", targetCommit); err != nil {
		return "", nil, false, err
	}
	return targetCommit, nil, false, nil
}

func (l *LocalGit) pauseMergeCheckpointConflictOnBase(ctx context.Context, path, branch, base, head string, conflicts []string) (string, []string, bool, error) {
	baseTreeOut, err := runGitAt(ctx, path, "rev-parse", "--verify", base+"^{tree}")
	if err != nil {
		return "", nil, false, err
	}
	baseTree := strings.TrimSpace(baseTreeOut)
	headTreeOut, err := runGitAt(ctx, path, "rev-parse", "--verify", head+"^{tree}")
	if err != nil {
		return "", nil, false, err
	}
	headTree := strings.TrimSpace(headTreeOut)
	collisions, err := untrackedTreeCollisionPaths(ctx, path, baseTree, headTree)
	if err != nil {
		return "", nil, false, fmt.Errorf("check untracked rework collisions: %w", err)
	}
	if len(collisions) != 0 {
		return "", collisions, true, nil
	}
	mergeBaseOut, err := runGitAt(ctx, path, "merge-base", base, head)
	if err != nil {
		return "", nil, false, fmt.Errorf("resolve merge checkpoint base: %w", err)
	}
	mergeBase := strings.TrimSpace(mergeBaseOut)
	if !gitexec.ValidHead(mergeBase) {
		return "", nil, false, fmt.Errorf("invalid merge checkpoint base: %q", mergeBase)
	}
	msgOut, err := runGitAt(ctx, path, "log", "-1", "--format=%B", head)
	if err != nil {
		return "", nil, false, err
	}
	msg := strings.TrimSpace(msgOut)
	if msg == "" {
		msg = "rework: integrate checkpoint onto current base"
	}
	squashedOut, err := runGitAt(ctx, path, "-c", "user.name=Detent", "-c", "user.email=detent@local", "-c", "commit.gpgsign=false", "commit-tree", headTree, "-p", mergeBase, "-m", msg)
	if err != nil {
		return "", nil, false, fmt.Errorf("prepare merge checkpoint conflict commit: %w", err)
	}
	squashed := strings.TrimSpace(squashedOut)
	if _, err := runGitAt(ctx, path, "-c", "core.hooksPath="+os.DevNull, "reset", "--soft", squashed); err != nil {
		return "", nil, false, err
	}
	restoreBranch := func(primary error) error {
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if active, stateErr := rebaseInProgress(rbCtx, path); stateErr == nil && active {
			if _, abortErr := runGitAt(rbCtx, path, "rebase", "--abort"); abortErr != nil {
				primary = errors.Join(primary, abortErr)
			}
		}
		if _, rbErr := runGitAt(rbCtx, path, "-c", "core.hooksPath="+os.DevNull, "update-ref", "--no-deref", "refs/heads/"+branch, head); rbErr != nil {
			primary = errors.Join(primary, rbErr)
		}
		return primary
	}
	if _, rebaseErr := l.runCommit(ctx, path, nil, "-c", "core.hooksPath="+os.DevNull, "rebase", "--reapply-cherry-picks", "--onto", base, mergeBase); rebaseErr != nil {
		active, stateErr := rebaseInProgress(ctx, path)
		if stateErr != nil {
			return "", nil, false, restoreBranch(errors.Join(rebaseErr, stateErr))
		}
		if !active {
			return "", nil, false, restoreBranch(rebaseErr)
		}
		if _, refErr := runGitAt(ctx, path, "-c", "core.hooksPath="+os.DevNull, "update-ref", "--no-deref", "refs/heads/"+branch, head); refErr != nil {
			return "", nil, false, restoreBranch(errors.Join(rebaseErr, refErr))
		}
		if origErr := restorePausedRebaseOrigHead(ctx, path, head); origErr != nil {
			return "", nil, false, restoreBranch(errors.Join(rebaseErr, origErr))
		}
		activeConflicts, cErr := reworkConflictPaths(ctx, path)
		if cErr != nil {
			return "", nil, false, restoreBranch(errors.Join(rebaseErr, cErr))
		}
		if len(activeConflicts) != 0 {
			conflicts = activeConflicts
		}
		curHeadOut, headErr := runGitAt(ctx, path, "rev-parse", "HEAD")
		if headErr != nil {
			return "", nil, false, restoreBranch(errors.Join(rebaseErr, headErr))
		}
		return strings.TrimSpace(curHeadOut), conflicts, true, nil
	}
	rebasedOut, err := runGitAt(ctx, path, "rev-parse", "HEAD")
	if err != nil {
		return "", nil, false, err
	}
	return strings.TrimSpace(rebasedOut), nil, false, nil
}

func restorePausedRebaseOrigHead(ctx context.Context, path, head string) error {
	for _, kind := range []string{"rebase-merge", "rebase-apply"} {
		dir, err := gitPathFor(ctx, path, kind)
		if err != nil {
			return err
		}
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, "orig-head"), []byte(head+"\n"), 0o600)
	}
	return errors.New("paused rebase state directory missing")
}

func parseMergeTreeConflictPaths(output string) []string {
	parts := strings.Split(output, "\x00")
	if len(parts) <= 1 {
		return nil
	}
	seen := make(map[string]struct{})
	var paths []string
	for _, entry := range parts[1:] {
		if entry == "" {
			break
		}
		if _, ok := seen[entry]; ok {
			continue
		}
		seen[entry] = struct{}{}
		paths = append(paths, entry)
	}
	return paths
}

func untrackedTreeCollisionPaths(ctx context.Context, path string, trees ...string) ([]string, error) {
	untrackedOut, err := runGitAtWithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil || untrackedOut == "" {
		return nil, err
	}
	untrackedSet := make(map[string]struct{})
	untrackedDirs := make(map[string]struct{})
	for entry := range strings.SplitSeq(strings.TrimSuffix(untrackedOut, "\x00"), "\x00") {
		entry = strings.TrimSuffix(entry, "/")
		if entry == "" {
			continue
		}
		untrackedSet[entry] = struct{}{}
		for dir := entry; ; {
			slash := strings.LastIndexByte(dir, '/')
			if slash <= 0 {
				break
			}
			dir = dir[:slash]
			untrackedDirs[dir] = struct{}{}
		}
	}
	if len(untrackedSet) == 0 {
		return nil, nil
	}
	seenTrees := make(map[string]struct{}, len(trees))
	collisionSet := make(map[string]struct{})
	for _, tree := range trees {
		if !gitexec.ValidHead(tree) {
			continue
		}
		if _, ok := seenTrees[tree]; ok {
			continue
		}
		seenTrees[tree] = struct{}{}
		trackedOut, err := runGitAt(ctx, path, "ls-tree", "-r", "--name-only", "-z", tree)
		if err != nil {
			return nil, err
		}
		for tracked := range strings.SplitSeq(strings.TrimSuffix(trackedOut, "\x00"), "\x00") {
			if tracked == "" {
				continue
			}
			if _, ok := untrackedSet[tracked]; ok {
				collisionSet[tracked] = struct{}{}
				continue
			}
			if _, ok := untrackedDirs[tracked]; ok {
				collisionSet[tracked] = struct{}{}
				continue
			}
			for dir := tracked; ; {
				slash := strings.LastIndexByte(dir, '/')
				if slash <= 0 {
					break
				}
				dir = dir[:slash]
				if _, ok := untrackedSet[dir]; ok {
					collisionSet[dir] = struct{}{}
					break
				}
			}
		}
	}
	if len(collisionSet) == 0 {
		return nil, nil
	}
	collisions := make([]string, 0, len(collisionSet))
	for p := range collisionSet {
		collisions = append(collisions, p)
	}
	slices.Sort(collisions)
	return collisions, nil
}

func dirtyWorktreeResetCollisions(ctx context.Context, path, head, base string) ([]string, error) {
	headTreeOut, err := runGitAt(ctx, path, "rev-parse", "--verify", head+"^{tree}")
	if err != nil {
		return nil, err
	}
	trees := []string{strings.TrimSpace(headTreeOut)}
	if gitexec.ValidHead(base) && base != head {
		baseTreeOut, err := runGitAt(ctx, path, "rev-parse", "--verify", base+"^{tree}")
		if err != nil {
			return nil, err
		}
		trees = append(trees, strings.TrimSpace(baseTreeOut))
	}

	stagedDeleted := make(map[string]struct{})
	deletedOut, err := runGitAtWithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "diff", "--cached", "--no-renames", "--diff-filter=D", "--ignore-submodules=none", "--name-only", "-z")
	if err != nil {
		return nil, err
	}
	for rel := range strings.SplitSeq(strings.TrimSuffix(deletedOut, "\x00"), "\x00") {
		if rel != "" {
			stagedDeleted[rel] = struct{}{}
		}
	}

	collisionSet := make(map[string]struct{})
	untrackedCollisions, err := untrackedTreeCollisionPaths(ctx, path, trees...)
	if err != nil {
		return nil, err
	}
	for _, rel := range untrackedCollisions {
		if _, isStagedDeleted := stagedDeleted[rel]; isStagedDeleted {
			info, lstatErr := os.Lstat(filepath.Join(path, filepath.FromSlash(rel)))
			if lstatErr == nil && (info.Mode()&os.ModeSymlink != 0 || info.Mode().IsRegular()) {
				continue
			}
		}
		collisionSet[rel] = struct{}{}
	}

	for _, args := range [][]string{
		{"diff", "--no-renames", "--diff-filter=D", "--ignore-submodules=none", "--name-only", "-z"},
		{"diff", "--cached", "--no-renames", "--diff-filter=D", "--ignore-submodules=none", "--name-only", "-z"},
	} {
		out, err := runGitAtWithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, args...)
		if err != nil {
			return nil, err
		}
		for rel := range strings.SplitSeq(strings.TrimSuffix(out, "\x00"), "\x00") {
			if rel == "" {
				continue
			}
			info, lstatErr := os.Lstat(filepath.Join(path, filepath.FromSlash(rel)))
			if errors.Is(lstatErr, os.ErrNotExist) {
				continue
			}
			if lstatErr != nil || info.IsDir() || (info.Mode()&os.ModeSymlink == 0 && !info.Mode().IsRegular()) {
				collisionSet[rel] = struct{}{}
			}
		}
	}

	if len(collisionSet) == 0 {
		return nil, nil
	}
	collisions := make([]string, 0, len(collisionSet))
	for rel := range collisionSet {
		collisions = append(collisions, rel)
	}
	slices.Sort(collisions)
	return collisions, nil
}

func recordWorktreeReworkBase(ctx context.Context, path, requestedTarget, resolvedTarget, base string) error {
	if !gitexec.ValidHead(base) {
		return nil
	}
	targetRef := worktreeReworkBranchRef(resolvedTarget)
	if _, err := runGitAt(ctx, path, "-c", "core.hooksPath="+os.DevNull, "update-ref", "--no-deref", targetRef, base); err != nil {
		return fmt.Errorf("record verified rework base: %w", err)
	}
	if strings.TrimSpace(requestedTarget) == "" && targetRef != worktreeReworkDefaultRef {
		if _, err := runGitAt(ctx, path, "-c", "core.hooksPath="+os.DevNull, "symbolic-ref", worktreeReworkDefaultRef, targetRef); err != nil {
			return fmt.Errorf("record verified rework target: %w", err)
		}
	}
	return nil
}

func (l *LocalGit) resolveReworkFetchRepository(ctx context.Context, path, remote string, issue Issue) (string, error) {
	if configured := strings.TrimSpace(issue.PublicationRepository); configured != "" {
		repository := gitexec.PublicationRepository(ctx, "", configured)
		if repository == "" {
			return "", refuse(LandRefusalProtected, "the configured project publication repository cannot be resolved")
		}
		verifiedURL, err := gitexec.VerifyPublicationRemoteFetchURL(ctx, path, remote, repository)
		if err != nil {
			return "", refuse(LandRefusalProtected, err.Error())
		}
		return verifiedURL, nil
	}
	rawURL, err := gitexec.RunRemoteFetch(ctx, path, "remote", "get-url", remote)
	if err != nil {
		return "", &ReworkPreparationError{Reason: ReworkPreparationFetchFailed, Err: err}
	}
	fetchRepo := strings.TrimSuffix(rawURL, "\n")
	if err := gitexec.VerifyRemoteFetchDestination(ctx, path, fetchRepo); err != nil {
		return "", refuse(LandRefusalProtected, err.Error())
	}
	return fetchRepo, nil
}

func (l *LocalGit) resolveRemoteHeadTarget(ctx context.Context, path, remote string, issue Issue) (string, string, error) {
	if remote == "" {
		remote = defaultGitRemote
	}
	fetchRepo, err := l.resolveReworkFetchRepository(ctx, path, remote, issue)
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

func (l *LocalGit) resolveReworkTargetBase(ctx context.Context, path string, issue Issue, opts MergePrepareOptions) (string, string, error) {
	if issue.ReleaseDelivery != nil {
		return issue.ReleaseDelivery.BaseSHA, strings.TrimSpace(opts.TargetBranch), nil
	}
	remote := strings.TrimSpace(opts.Remote)
	if remote == "" {
		remote = defaultGitRemote
	}
	fetchRepo, err := l.resolveReworkFetchRepository(ctx, path, remote, issue)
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
		return "", "", &ReworkPreparationError{Reason: ReworkPreparationFetchFailed, Err: err}
	}
	return base, target, nil
}

func openRegularGitFile(path string) (file *os.File, info os.FileInfo, err error) {
	dir, name := filepath.Dir(path), filepath.Base(path)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		err = errors.Join(err, root.Close())
	}()
	linfo, err := root.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !linfo.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: git metadata file is not regular", ErrMergeResolutionInvalid)
	}
	file, err = os.OpenFile(path, os.O_RDONLY|landingConflictOpenFlags, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err = file.Stat()
	if err != nil {
		return nil, nil, errors.Join(err, file.Close())
	}
	if !info.Mode().IsRegular() || !os.SameFile(linfo, info) {
		return nil, nil, errors.Join(fmt.Errorf("%w: git metadata file is not regular", ErrMergeResolutionInvalid), file.Close())
	}
	return file, info, nil
}

func readRegularGitFile(path string) (data []byte, err error) {
	file, _, err := openRegularGitFile(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, file.Close())
	}()
	return io.ReadAll(file)
}

func gitIndexChecksum(ctx context.Context, path string) (checksum string, err error) {
	indexPath, err := gitPathFor(ctx, path, "index")
	if err != nil {
		return "", err
	}
	file, _, err := openRegularGitFile(indexPath)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer func() {
		err = errors.Join(err, file.Close())
	}()
	h := sha256.New()
	if _, err := io.CopyBuffer(h, file, make([]byte, 32*1024)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type SourceFinalizationIncomplete struct {
	Status        MergePrepareStatus
	NoChangeAhead bool
	BaseRef       string
}

func (e *SourceFinalizationIncomplete) Error() string {
	if e.NoChangeAhead {
		return "no-change completion has commits ahead of base"
	}
	if e.Status == MergePrepareStatusConflict {
		return "source finalization has unresolved rebase conflicts"
	}
	return "source finalization has uncommitted changes"
}

func (*SourceFinalizationIncomplete) Unwrap() error { return ErrMergeResolutionInvalid }

func verifyFinalizedWorktree(ctx context.Context, path string) error {
	dirty, err := reworkWorktreeDirty(ctx, path)
	if err != nil {
		return err
	}
	if dirty {
		return &SourceFinalizationIncomplete{Status: MergePrepareStatusDirty}
	}
	return nil
}

func (l *LocalGit) FinalizeNativeWork(ctx context.Context, info Info, issue Issue, validate func(context.Context) error) (string, error) {
	info, err := l.normalizeInfo(info, issue)
	if err != nil {
		return "", err
	}
	releaseWorktree, err := acquireWorktreeOperation(ctx, info.Path)
	if err != nil {
		return "", err
	}
	defer releaseWorktree()
	paused, err := l.verifyReworkBranch(ctx, info, issue)
	if err != nil {
		return "", err
	}
	if paused {
		return "", &SourceFinalizationIncomplete{Status: MergePrepareStatusConflict}
	}
	conflicts, err := reworkConflictPaths(ctx, info.Path)
	if err != nil {
		return "", err
	}
	if len(conflicts) != 0 {
		return "", &SourceFinalizationIncomplete{Status: MergePrepareStatusConflict}
	}
	if validate == nil {
		return "", errors.New("native completion authority is unavailable")
	}
	if err := validate(ctx); err != nil {
		return "", err
	}
	headBefore, err := readGitAt(ctx, info.Path, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return "", err
	}
	headBefore = strings.TrimSpace(headBefore)
	indexBefore, err := gitIndexChecksum(ctx, info.Path)
	if err != nil {
		return "", err
	}
	unstaged, err := reworkHasUnstagedChanges(ctx, info.Path)
	if err != nil {
		return "", err
	}
	if unstaged {
		return "", &SourceFinalizationIncomplete{Status: MergePrepareStatusDirty}
	}
	staged, err := readGitAt(ctx, info.Path, "diff", "--cached", "--ignore-submodules=none", "--name-only", "-z")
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
		branchNow, branchErr := readGitAt(ctx, info.Path, "symbolic-ref", "HEAD")
		if branchErr != nil || strings.TrimSpace(branchNow) != "refs/heads/"+info.Branch {
			return "", fmt.Errorf("%w: finalized branch changed before commit", ErrMergeResolutionInvalid)
		}
		headNow, headErr := readGitAt(ctx, info.Path, "rev-parse", "--verify", "HEAD")
		if headErr != nil {
			return "", headErr
		}
		indexNow, indexErr := gitIndexChecksum(ctx, info.Path)
		if indexErr != nil {
			return "", indexErr
		}
		if strings.TrimSpace(headNow) != headBefore || indexNow != indexBefore {
			return "", fmt.Errorf("%w: finalized checkout changed before commit", ErrMergeResolutionInvalid)
		}
		unstagedNow, unstagedErr := reworkHasUnstagedChanges(ctx, info.Path)
		if unstagedErr != nil {
			return "", unstagedErr
		}
		if unstagedNow {
			return "", &SourceFinalizationIncomplete{Status: MergePrepareStatusDirty}
		}
		if _, commitErr := l.runCommit(ctx, info.Path, nil, "-c", "core.hooksPath="+os.DevNull, "commit", "-m", "fix: complete "+issue.Identifier); commitErr != nil {
			return "", commitErr
		}
	}
	if !issue.NativeRework && !issue.NoChangeNeeded {
		if err := verifyFinalizedWorktree(ctx, info.Path); err != nil {
			return "", err
		}
		return "", l.checkFirstAttemptMergeConflict(ctx, info.Path, issue)
	}
	if err := validate(ctx); err != nil {
		return "", err
	}
	base, targetBranch, err := l.resolveReworkTargetBase(ctx, info.Path, issue, MergePrepareOptions{TargetBranch: issue.ProgressBaseRef})
	if err != nil {
		return "", err
	}
	if err := verifyFinalizedWorktree(ctx, info.Path); err != nil {
		return "", err
	}
	if gitexec.ValidHead(base) {
		headNow, headErr := readGitAt(ctx, info.Path, "rev-parse", "--verify", "HEAD")
		if headErr != nil {
			return "", headErr
		}
		headSHA := strings.TrimSpace(headNow)
		if issue.NoChangeNeeded {
			if headSHA != base {
				if _, ffAncErr := runGitAt(ctx, info.Path, "merge-base", "--is-ancestor", headSHA, base); ffAncErr == nil {
					if _, ffErr := runGitAt(ctx, info.Path, "merge", "--ff-only", base); ffErr != nil {
						return "", fmt.Errorf("fast-forward finalized branch to current base: %w", withCommandOutput(ffErr))
					}
				} else {
					var commandErr *CommandError
					if errors.As(ffAncErr, &commandErr) && commandErr.ExitCode == 1 {
						baseRef := strings.TrimSpace(targetBranch)
						if baseRef == "" {
							baseRef = base
						}
						return "", &SourceFinalizationIncomplete{NoChangeAhead: true, BaseRef: baseRef}
					}
					return "", fmt.Errorf("verify finalized base ancestry: %w", ffAncErr)
				}
			}
			if err := recordWorktreeReworkBase(ctx, info.Path, issue.ProgressBaseRef, targetBranch, base); err != nil {
				return "", err
			}
			return base, nil
		}
		delivered := headSHA == base
		if !delivered {
			_, ffAncErr := runGitAt(ctx, info.Path, "merge-base", "--is-ancestor", headSHA, base)
			delivered = ffAncErr == nil
		}
		if delivered {
			if issue.RequireCurrentBase && headSHA != base {
				return "", &SourceFinalizationIncomplete{Status: MergePrepareStatusConflict}
			}
			if issue.Source != nil && gitexec.ValidHead(issue.Source.Version.BaseSHA) {
				preservedBase := issue.Source.Version.BaseSHA
				if err := recordWorktreeReworkBase(ctx, info.Path, issue.ProgressBaseRef, targetBranch, preservedBase); err != nil {
					return "", err
				}
				return preservedBase, nil
			}
			return "", nil
		}
		if _, ancErr := runGitAt(ctx, info.Path, "merge-base", "--is-ancestor", base, headSHA); ancErr != nil {
			var commandErr *CommandError
			if errors.As(ancErr, &commandErr) && commandErr.ExitCode == 1 {
				if issue.RequireCurrentBase {
					return "", &SourceFinalizationIncomplete{Status: MergePrepareStatusConflict}
				}
				if _, mtErr := runGitAt(ctx, info.Path, "merge-tree", "--write-tree", base, headSHA); mtErr != nil {
					var mtCommandErr *CommandError
					if errors.As(mtErr, &mtCommandErr) && mtCommandErr.ExitCode == 1 {
						return "", &SourceFinalizationIncomplete{Status: MergePrepareStatusConflict}
					}
					return "", fmt.Errorf("check finalized merge conflict: %w", mtErr)
				}
				mergeBase, mbErr := readGitAt(ctx, info.Path, "merge-base", base, headSHA)
				if mbErr != nil {
					return "", fmt.Errorf("resolve finalized merge base: %w", mbErr)
				}
				if actualBase := strings.TrimSpace(mergeBase); gitexec.ValidHead(actualBase) {
					if err := recordWorktreeReworkBase(ctx, info.Path, issue.ProgressBaseRef, targetBranch, actualBase); err != nil {
						return "", err
					}
					return actualBase, nil
				}
				return "", &SourceFinalizationIncomplete{Status: MergePrepareStatusConflict}
			}
			return "", fmt.Errorf("verify finalized base ancestry: %w", ancErr)
		}
	}
	if err := recordWorktreeReworkBase(ctx, info.Path, issue.ProgressBaseRef, targetBranch, base); err != nil {
		return "", err
	}
	return base, nil
}

func (l *LocalGit) checkFirstAttemptMergeConflict(ctx context.Context, path string, issue Issue) error {
	base, _, err := l.resolveReworkTargetBase(ctx, path, issue, MergePrepareOptions{TargetBranch: issue.ProgressBaseRef})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return nil
	}
	if !gitexec.ValidHead(base) {
		return nil
	}
	headNow, err := readGitAt(ctx, path, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return err
	}
	headSHA := strings.TrimSpace(headNow)
	if headSHA == base {
		return nil
	}
	if _, err := runGitAt(ctx, path, "merge-base", "--is-ancestor", headSHA, base); err == nil {
		return nil
	}
	if _, ancErr := runGitAt(ctx, path, "merge-base", "--is-ancestor", base, headSHA); ancErr != nil {
		var commandErr *CommandError
		if errors.As(ancErr, &commandErr) && commandErr.ExitCode == 1 {
			if _, mtErr := runGitAt(ctx, path, "merge-tree", "--write-tree", base, headSHA); mtErr != nil {
				var mtCommandErr *CommandError
				if errors.As(mtErr, &mtCommandErr) && mtCommandErr.ExitCode == 1 {
					return &SourceFinalizationIncomplete{Status: MergePrepareStatusConflict}
				}
				return fmt.Errorf("check finalized merge conflict: %w", mtErr)
			}
			return nil
		}
		return fmt.Errorf("verify finalized base ancestry: %w", ancErr)
	}
	return nil
}

func (l *LocalGit) verifyReworkBranch(ctx context.Context, info Info, issue Issue) (bool, error) {
	owned, err := l.infoForIssue(issue)
	if err != nil {
		return false, err
	}
	if info.Path != owned.Path || info.Branch == "" || info.Branch != owned.Branch {
		return false, fmt.Errorf("%w: rework is not on the assigned workspace branch", ErrMergeResolutionInvalid)
	}
	if err := l.validateCreatedWorktree(ctx, info.Path); err != nil {
		return false, err
	}
	paused, err := rebaseInProgress(ctx, info.Path)
	if err != nil {
		return false, err
	}
	if !paused {
		branch, err := readGitAt(ctx, info.Path, "symbolic-ref", "HEAD")
		if err != nil {
			return false, err
		}
		if strings.TrimSpace(branch) != "refs/heads/"+info.Branch {
			return false, fmt.Errorf("%w: rework branch changed", ErrMergeResolutionInvalid)
		}
		return false, nil
	}
	for _, kind := range []string{"rebase-merge", "rebase-apply"} {
		dir, err := gitPathFor(ctx, info.Path, kind)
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
			return false, fmt.Errorf("%w: paused rebase belongs to another branch", ErrMergeResolutionInvalid)
		}
	}
	return true, nil
}

func reworkConflictPaths(ctx context.Context, path string) ([]string, error) {
	output, err := readGitAtWithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "diff", "--name-only", "--diff-filter=U", "-z")
	if err != nil {
		return nil, err
	}
	if output == "" {
		return nil, nil
	}
	return strings.Split(strings.TrimSuffix(output, "\x00"), "\x00"), nil
}
