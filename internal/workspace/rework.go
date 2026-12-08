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
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
)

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
	status, err := runGitAtWithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "status", "--porcelain=v1", "-z", "--untracked-files=normal", "--ignore-submodules=none")
	return status != "", err
}

func reworkHasUnstagedChanges(ctx context.Context, path string) (bool, error) {
	unstaged, err := runGitAtWithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "diff", "--ignore-submodules=none", "--name-only", "-z")
	if err != nil || unstaged != "" {
		return unstaged != "", err
	}
	untracked, err := runGitAtWithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "ls-files", "--others", "--exclude-standard", "-z")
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

func (l *LocalGit) prepareRework(ctx context.Context, info Info, issue Issue, opts MergePrepareOptions, validate func(context.Context) error) (res MergePrepareResult, retErr error) {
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
	if paused {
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
				ConflictPaths: conflicts,
				Message:       "Resolve the rebase conflicts and complete or abort the rebase: " + strings.Join(conflicts, ", "),
			}, nil
		}
		return MergePrepareResult{
			Status:  MergePrepareStatusDirty,
			BaseSHA: base,
			Message: "A rebase is in progress in this worktree. Complete or abort the rebase before finishing.",
		}, nil
	}
	dirty, err := reworkWorktreeDirty(ctx, info.Path)
	if err != nil {
		return MergePrepareResult{}, err
	}
	headOut, err := runGitAt(ctx, info.Path, "rev-parse", "HEAD")
	if err != nil {
		return MergePrepareResult{}, err
	}
	head := strings.TrimSpace(headOut)
	origHead := head
	var dirtySnap dirtyWorktreeSnapshot
	defer func() {
		if cleanupErr := dirtySnap.cleanup(); cleanupErr != nil {
			retErr = errors.Join(retErr, cleanupErr)
		}
	}()
	if dirty {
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
			diff, diffErr := gitDiffStat(ctx, info.Path, true)
			if diffErr != nil {
				return MergePrepareResult{}, diffErr
			}
			return MergePrepareResult{Status: MergePrepareStatusDirty, BaseSHA: base, HeadSHA: head, DiffStat: diff}, nil
		}
		dirtySnap, err = captureDirtyWorktreeSnapshot(ctx, info.Path, head)
		if err != nil {
			return MergePrepareResult{}, err
		}
		if dirtySnap.hasTracked() {
			if _, err := runGitAt(ctx, info.Path, "-c", "core.hooksPath="+os.DevNull, "reset", "--hard", head); err != nil {
				return MergePrepareResult{}, err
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
						if dirtySnap.hasTracked() {
							ffErr = errors.Join(ffErr, restoreDirtyWorktreeSnapshot(ctx, info.Path, dirtySnap))
						}
						return MergePrepareResult{}, fmt.Errorf("fast-forward rework branch to current base: %w", withCommandOutput(ffErr))
					}
					headOut, err := runGitAt(ctx, info.Path, "rev-parse", "HEAD")
					if err != nil {
						if dirtySnap.hasTracked() {
							err = errors.Join(err, restoreDirtyWorktreeSnapshot(ctx, info.Path, dirtySnap))
						}
						return MergePrepareResult{}, err
					}
					head = strings.TrimSpace(headOut)
				}
				if dirtySnap.hasTracked() {
					conflicts, conflicted, replayErr := replayDirtyWorktreeSnapshot(ctx, info.Path, dirtySnap)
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
							HeadSHA:       dirtySnap.origHead,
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
					if dirtySnap.hasTracked() {
						baseAncErr = errors.Join(baseAncErr, restoreDirtyWorktreeSnapshot(ctx, info.Path, dirtySnap))
					}
					return MergePrepareResult{}, fmt.Errorf("verify rework base ancestry: %w", baseAncErr)
				}
				if _, rebaseErr := l.runCommit(ctx, info.Path, nil, "-c", "core.hooksPath="+os.DevNull, "rebase", base); rebaseErr != nil {
					active, stateErr := rebaseInProgress(ctx, info.Path)
					if stateErr != nil {
						if dirtySnap.hasTracked() {
							stateErr = errors.Join(stateErr, restoreDirtyWorktreeSnapshot(ctx, info.Path, dirtySnap))
						}
						return MergePrepareResult{}, errors.Join(rebaseErr, stateErr)
					}
					if !active {
						if dirtySnap.hasTracked() {
							rebaseErr = errors.Join(rebaseErr, restoreDirtyWorktreeSnapshot(ctx, info.Path, dirtySnap))
						}
						return MergePrepareResult{}, rebaseErr
					}
					conflicts, cErr := reworkConflictPaths(ctx, info.Path)
					abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
					_, abortErr := runGitAt(abortCtx, info.Path, "rebase", "--abort")
					cancel()
					if abortErr != nil {
						return MergePrepareResult{}, errors.Join(rebaseErr, abortErr)
					}
					if dirtySnap.hasTracked() {
						if restoreErr := restoreDirtyWorktreeSnapshot(ctx, info.Path, dirtySnap); restoreErr != nil {
							return MergePrepareResult{}, errors.Join(rebaseErr, restoreErr)
						}
					}
					if cErr != nil {
						return MergePrepareResult{}, errors.Join(rebaseErr, cErr)
					}
					if err := recordWorktreeReworkBase(ctx, info.Path, opts.TargetBranch, targetBranch, base); err != nil {
						return MergePrepareResult{}, err
					}
					msg := "Rebasing onto the required current target base conflicts; integrate the fetched target base and resolve conflicts."
					if len(conflicts) != 0 {
						msg = "Rebasing onto the required current target base conflicts: " + strings.Join(conflicts, ", ")
					}
					return MergePrepareResult{
						Status:        MergePrepareStatusConflict,
						BaseSHA:       base,
						HeadSHA:       head,
						ConflictPaths: conflicts,
						Message:       msg,
					}, nil
				}
				rebasedOut, err := runGitAt(ctx, info.Path, "rev-parse", "HEAD")
				if err != nil {
					if dirtySnap.hasTracked() {
						err = errors.Join(err, restoreDirtyWorktreeSnapshot(ctx, info.Path, dirtySnap))
					}
					return MergePrepareResult{}, err
				}
				head = strings.TrimSpace(rebasedOut)
				if dirtySnap.hasTracked() {
					conflicts, conflicted, replayErr := replayDirtyWorktreeSnapshot(ctx, info.Path, dirtySnap)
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
							HeadSHA:       dirtySnap.origHead,
							ConflictPaths: conflicts,
							Message:       "Rebasing onto the required current target base conflicts: " + strings.Join(conflicts, ", "),
						}, nil
					}
				}
				if err := recordWorktreePhaseRebase(ctx, info.Path, origHead, head, issue); err != nil {
					return MergePrepareResult{}, err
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

type deletedWorktreeShadow struct {
	relPath    string
	mode       os.FileMode
	isSymlink  bool
	linkTarget string
	backupPath string
}

type dirtyWorktreeSnapshot struct {
	origHead       string
	origTree       string
	stagedTree     string
	stagedCommit   string
	unstagedTree   string
	unstagedCommit string
	shadowDir      string
	deletedShadows []deletedWorktreeShadow
}

func (s dirtyWorktreeSnapshot) hasTracked() bool {
	return s.stagedCommit != "" || s.unstagedCommit != ""
}

func (s dirtyWorktreeSnapshot) cleanup() error {
	if s.shadowDir == "" {
		return nil
	}
	if err := os.RemoveAll(s.shadowDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func captureDirtyWorktreeSnapshot(ctx context.Context, path, origHead string) (snap dirtyWorktreeSnapshot, retErr error) {
	defer func() {
		if retErr != nil {
			if cleanupErr := snap.cleanup(); cleanupErr != nil {
				retErr = errors.Join(retErr, cleanupErr)
			}
			snap = dirtyWorktreeSnapshot{}
		}
	}()
	staged, err := runGitAtWithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "diff", "--cached", "--ignore-submodules=none", "--name-only", "-z")
	if err != nil {
		return dirtyWorktreeSnapshot{}, err
	}
	unstaged, err := runGitAtWithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "diff", "--ignore-submodules=none", "--name-only", "-z")
	if err != nil {
		return dirtyWorktreeSnapshot{}, err
	}
	if staged == "" && unstaged == "" {
		return dirtyWorktreeSnapshot{origHead: origHead}, nil
	}
	origTreeOut, err := runGitAt(ctx, path, "rev-parse", "--verify", origHead+"^{tree}")
	if err != nil {
		return dirtyWorktreeSnapshot{}, err
	}
	snap = dirtyWorktreeSnapshot{
		origHead: origHead,
		origTree: strings.TrimSpace(origTreeOut),
	}
	parent := origHead
	indexTree := snap.origTree
	if staged != "" {
		shadowDir, shadows, err := captureDeletedWorktreeShadows(ctx, path)
		if err != nil {
			return dirtyWorktreeSnapshot{}, err
		}
		snap.shadowDir = shadowDir
		snap.deletedShadows = shadows
		treeOut, err := runGitAt(ctx, path, "write-tree")
		if err != nil {
			return dirtyWorktreeSnapshot{}, err
		}
		snap.stagedTree = strings.TrimSpace(treeOut)
		commitOut, err := runGitAt(ctx, path, "-c", "user.name=Detent", "-c", "user.email=detent@local", "-c", "commit.gpgsign=false", "commit-tree", snap.stagedTree, "-p", parent, "-m", "detent temporary staged work")
		if err != nil {
			return dirtyWorktreeSnapshot{}, err
		}
		snap.stagedCommit = strings.TrimSpace(commitOut)
		parent = snap.stagedCommit
		indexTree = snap.stagedTree
	}
	if unstaged != "" {
		tmpIndexFile, err := os.CreateTemp("", "detent-rework-index-*")
		if err != nil {
			return dirtyWorktreeSnapshot{}, err
		}
		tmpIndexPath := tmpIndexFile.Name()
		defer func() {
			if removeErr := os.Remove(tmpIndexPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				retErr = errors.Join(retErr, removeErr)
				snap = dirtyWorktreeSnapshot{}
			}
		}()
		if err := tmpIndexFile.Close(); err != nil {
			return dirtyWorktreeSnapshot{}, err
		}
		if err := os.Remove(tmpIndexPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return dirtyWorktreeSnapshot{}, err
		}
		env := []string{"GIT_INDEX_FILE=" + tmpIndexPath}
		if _, err := runGitAtWithEnv(ctx, path, env, "read-tree", indexTree); err != nil {
			return dirtyWorktreeSnapshot{}, err
		}
		if _, err := runGitAtWithEnv(ctx, path, env, "add", "-u"); err != nil {
			return dirtyWorktreeSnapshot{}, err
		}
		treeOut, err := runGitAtWithEnv(ctx, path, env, "write-tree")
		if err != nil {
			return dirtyWorktreeSnapshot{}, err
		}
		snap.unstagedTree = strings.TrimSpace(treeOut)
		commitOut, err := runGitAt(ctx, path, "-c", "user.name=Detent", "-c", "user.email=detent@local", "-c", "commit.gpgsign=false", "commit-tree", snap.unstagedTree, "-p", parent, "-m", "detent temporary unstaged work")
		if err != nil {
			return dirtyWorktreeSnapshot{}, err
		}
		snap.unstagedCommit = strings.TrimSpace(commitOut)
	}
	return snap, nil
}

func captureDeletedWorktreeShadows(ctx context.Context, path string) (shadowDir string, shadows []deletedWorktreeShadow, retErr error) {
	defer func() {
		if retErr != nil && shadowDir != "" {
			if removeErr := os.RemoveAll(shadowDir); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				retErr = errors.Join(retErr, removeErr)
			}
			shadowDir = ""
			shadows = nil
		}
	}()
	deleted, err := runGitAtWithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "diff", "--cached", "--no-renames", "--diff-filter=D", "--ignore-submodules=none", "--name-only", "-z")
	if err != nil || deleted == "" {
		return "", nil, err
	}
	for rel := range strings.SplitSeq(strings.TrimSuffix(deleted, "\x00"), "\x00") {
		if rel == "" {
			continue
		}
		fullPath := filepath.Join(path, filepath.FromSlash(rel))
		info, err := os.Lstat(fullPath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", nil, &ReworkPreparationError{Reason: ReworkPreparationDirtyWorktree, Err: fmt.Errorf("staged deletion %s conflicts with working tree path: %w", rel, err)}
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(fullPath)
			if err != nil {
				return "", nil, err
			}
			shadows = append(shadows, deletedWorktreeShadow{relPath: rel, isSymlink: true, linkTarget: target})
			continue
		}
		if !info.Mode().IsRegular() {
			return "", nil, &ReworkPreparationError{Reason: ReworkPreparationDirtyWorktree, Err: fmt.Errorf("staged deletion %s is shadowed by non-regular working tree entry", rel)}
		}
		if shadowDir == "" {
			shadowDir, err = os.MkdirTemp("", "detent-rework-shadow-*")
			if err != nil {
				return "", nil, err
			}
		}
		backupPath, err := copyFileToTemp(fullPath, shadowDir)
		if err != nil {
			return "", nil, err
		}
		shadows = append(shadows, deletedWorktreeShadow{relPath: rel, mode: info.Mode().Perm(), backupPath: backupPath})
	}
	return shadowDir, shadows, nil
}

func copyFileToTemp(srcPath, dir string) (dstPath string, retErr error) {
	src, err := os.Open(srcPath)
	if err != nil {
		return "", err
	}
	defer func() {
		retErr = errors.Join(retErr, src.Close())
	}()
	dst, err := os.CreateTemp(dir, "shadow-*")
	if err != nil {
		return "", err
	}
	dstPath = dst.Name()
	if _, err := io.Copy(dst, src); err != nil {
		return "", errors.Join(err, dst.Close())
	}
	if err := dst.Close(); err != nil {
		return "", err
	}
	return dstPath, nil
}

func restoreDeletedWorktreeShadows(path string, shadows []deletedWorktreeShadow) error {
	for _, shadow := range shadows {
		fullPath := filepath.Join(path, filepath.FromSlash(shadow.relPath))
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
			return err
		}
		if err := os.Remove(fullPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if shadow.isSymlink {
			if err := os.Symlink(shadow.linkTarget, fullPath); err != nil {
				return err
			}
			continue
		}
		if err := copyFileWithMode(shadow.backupPath, fullPath, shadow.mode); err != nil {
			return err
		}
	}
	return nil
}

func copyFileWithMode(srcPath, dstPath string, mode os.FileMode) (retErr error) {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer func() {
		retErr = errors.Join(retErr, src.Close())
	}()
	dst, err := os.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		return errors.Join(err, dst.Close())
	}
	if err := dst.Close(); err != nil {
		return err
	}
	return os.Chmod(dstPath, mode)
}

func restoreDirtyWorktreeSnapshot(ctx context.Context, path string, snap dirtyWorktreeSnapshot) error {
	restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if _, err := runGitAt(restoreCtx, path, "-c", "core.hooksPath="+os.DevNull, "reset", "--hard", snap.origHead); err != nil {
		return err
	}
	if snap.unstagedTree != "" {
		if _, err := runGitAt(restoreCtx, path, "read-tree", "--reset", "-u", snap.unstagedTree); err != nil {
			return err
		}
		targetIndex := snap.origTree
		if snap.stagedTree != "" {
			targetIndex = snap.stagedTree
		}
		if _, err := runGitAt(restoreCtx, path, "read-tree", targetIndex); err != nil {
			return err
		}
		return restoreDeletedWorktreeShadows(path, snap.deletedShadows)
	}
	if snap.stagedTree != "" {
		if _, err := runGitAt(restoreCtx, path, "read-tree", "--reset", "-u", snap.stagedTree); err != nil {
			return err
		}
	}
	return restoreDeletedWorktreeShadows(path, snap.deletedShadows)
}

func replayDirtyWorktreeSnapshot(ctx context.Context, path string, snap dirtyWorktreeSnapshot) ([]string, bool, error) {
	if snap.stagedCommit != "" {
		if _, err := runGitAt(ctx, path, "-c", "core.hooksPath="+os.DevNull, "-c", "user.name=Detent", "-c", "user.email=detent@local", "-c", "commit.gpgsign=false", "cherry-pick", "--no-commit", snap.stagedCommit); err != nil {
			conflicts, cErr := reworkConflictPaths(ctx, path)
			restoreErr := restoreDirtyWorktreeSnapshot(ctx, path, snap)
			if restoreErr != nil {
				return nil, false, errors.Join(err, restoreErr)
			}
			if cErr != nil {
				return nil, false, errors.Join(err, cErr)
			}
			if len(conflicts) != 0 {
				return conflicts, true, nil
			}
			return nil, false, err
		}
	}
	if snap.unstagedCommit != "" {
		indexTreeOut, err := runGitAt(ctx, path, "write-tree")
		if err != nil {
			restoreErr := restoreDirtyWorktreeSnapshot(ctx, path, snap)
			return nil, false, errors.Join(err, restoreErr)
		}
		indexTree := strings.TrimSpace(indexTreeOut)
		if _, err := runGitAt(ctx, path, "-c", "core.hooksPath="+os.DevNull, "-c", "user.name=Detent", "-c", "user.email=detent@local", "-c", "commit.gpgsign=false", "cherry-pick", "--no-commit", snap.unstagedCommit); err != nil {
			conflicts, cErr := reworkConflictPaths(ctx, path)
			restoreErr := restoreDirtyWorktreeSnapshot(ctx, path, snap)
			if restoreErr != nil {
				return nil, false, errors.Join(err, restoreErr)
			}
			if cErr != nil {
				return nil, false, errors.Join(err, cErr)
			}
			if len(conflicts) != 0 {
				return conflicts, true, nil
			}
			return nil, false, err
		}
		if _, err := runGitAt(ctx, path, "read-tree", indexTree); err != nil {
			restoreErr := restoreDirtyWorktreeSnapshot(ctx, path, snap)
			return nil, false, errors.Join(err, restoreErr)
		}
	}
	if err := restoreDeletedWorktreeShadows(path, snap.deletedShadows); err != nil {
		restoreErr := restoreDirtyWorktreeSnapshot(ctx, path, snap)
		return nil, false, errors.Join(err, restoreErr)
	}
	return nil, false, nil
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
	Status MergePrepareStatus
}

func (e *SourceFinalizationIncomplete) Error() string {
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
	if validate == nil {
		return "", errors.New("native completion authority is unavailable")
	}
	if err := validate(ctx); err != nil {
		return "", err
	}
	headBefore, err := runGitAt(ctx, info.Path, "rev-parse", "--verify", "HEAD")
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
	staged, err := runGitAt(ctx, info.Path, "diff", "--cached", "--ignore-submodules=none", "--name-only", "-z")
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
		branchNow, branchErr := runGitAt(ctx, info.Path, "symbolic-ref", "HEAD")
		if branchErr != nil || strings.TrimSpace(branchNow) != "refs/heads/"+info.Branch {
			return "", fmt.Errorf("%w: finalized branch changed before commit", ErrMergeResolutionInvalid)
		}
		headNow, headErr := runGitAt(ctx, info.Path, "rev-parse", "--verify", "HEAD")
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
		return "", verifyFinalizedWorktree(ctx, info.Path)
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
		headNow, headErr := runGitAt(ctx, info.Path, "rev-parse", "--verify", "HEAD")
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
					return "", fmt.Errorf("%w: no-change completion has commits ahead of base", ErrMergeResolutionInvalid)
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
				mergeBase, mbErr := runGitAt(ctx, info.Path, "merge-base", base, headSHA)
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
		branch, err := runGitAt(ctx, info.Path, "symbolic-ref", "HEAD")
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
	output, err := runGitAtWithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "diff", "--name-only", "--diff-filter=U", "-z")
	if err != nil {
		return nil, err
	}
	if output == "" {
		return nil, nil
	}
	return strings.Split(strings.TrimSuffix(output, "\x00"), "\x00"), nil
}
