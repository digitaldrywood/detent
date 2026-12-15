package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/changesource"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
)

var (
	ErrChangeSourceUnavailable = errors.New("exact Change source is unavailable")
	ErrInvalidChangeSource     = changesource.ErrInvalidSource
)

func (l *LocalGit) AdvanceDiffBase(ctx context.Context, info Info, issue Issue, base, head string) string {
	targetBranch := strings.TrimSpace(issue.ProgressBaseRef)
	if issue.ReleaseDelivery != nil && strings.TrimSpace(issue.ReleaseDelivery.BaseRef) != "" {
		targetBranch = strings.TrimSpace(issue.ReleaseDelivery.BaseRef)
	}
	return advanceDiffBase(ctx, info.Path, base, targetBranch, head, func(fetchCtx context.Context, remoteHead string) error {
		release, err := l.acquireSourceOperation(fetchCtx)
		if err != nil {
			return err
		}
		defer release()
		_, err = l.runGit(fetchCtx, "fetch", "--no-tags", "--no-write-fetch-head", defaultGitRemote, remoteHead)
		return err
	})
}

func (l *LocalGit) CaptureRecoveryChangeSource(ctx context.Context, issue Issue, base, head string) (tracker.ChangeSourceCapture, error) {
	if issue.AttemptWorkspace.Key() == "" {
		return tracker.ChangeSourceCapture{}, ErrMissingWorkspace
	}
	info, err := l.Existing(issue)
	if err != nil {
		return tracker.ChangeSourceCapture{}, err
	}
	if !l.isSourceWorktree(ctx, info.Path) {
		return tracker.ChangeSourceCapture{}, ErrLocalCheckpointChanged
	}
	return CaptureChangeSource(ctx, info.Path, base, head)
}

func (l *LocalGit) importWorkspaceChangeSource(ctx context.Context, issue Issue) error {
	source := issue.Source
	if source.PushedPhase == nil {
		release, err := l.acquireSourceOperation(ctx)
		if err != nil {
			return err
		}
		defer release()
		return l.importChangeSource(ctx, source)
	}
	version := source.Version
	if !validLandingHead(version.BaseSHA) || version.HeadSHA != source.PushedPhase.HeadSHA || version.PolicyID != source.PushedPhase.PolicyID || version.Repository != RepositoryURL(ctx, l.sourceRoot) {
		return refuse(LandRefusalMissingHead, "the pushed phase does not match the selected Change source")
	}
	itemIssue := issue
	itemIssue.Landing = nil
	itemIssue.ReviewVersionID = ""
	itemInfo, err := l.infoForIssue(itemIssue)
	if err != nil {
		return err
	}
	phase := source.PushedPhase
	if err := l.fetchItemPhase(ctx, itemInfo, itemIssue, PhaseSource{Branch: phase.Branch, HeadSHA: phase.HeadSHA, TreeSHA: phase.TreeSHA}); err != nil {
		return err
	}
	if version.Source != nil {
		digest, err := changeSourceDiff(ctx, l.sourceRoot, version.BaseSHA, version.HeadSHA)
		if err != nil || digest != version.Source.DiffSHA256 {
			return errors.Join(errors.New("pushed Change source diff differs from the immutable version"), err)
		}
	}
	return nil
}

func (l *LocalGit) importChangeSource(ctx context.Context, source *ChangeSource) (err error) {
	version := source.Version
	if !validLandingHead(version.HeadSHA) || !validLandingHead(version.BaseSHA) || version.Repository == "" || RepositoryURL(ctx, l.sourceRoot) != version.Repository {
		return refuse(LandRefusalMissingHead, "the retained Change source does not match the authorized repository")
	}
	if len(source.Bundle) == 0 {
		for _, sha := range []string{version.HeadSHA, version.BaseSHA} {
			if _, err := l.runGit(ctx, "cat-file", "-e", sha+"^{commit}"); err == nil {
				continue
			}
			remote, err := gitexec.RunRemoteFetch(ctx, l.sourceRoot, "remote", "get-url", defaultGitRemote)
			if err != nil {
				return fmt.Errorf("resolve Change source remote: %w", err)
			}
			if err := gitexec.VerifyRemoteFetchDestination(ctx, l.sourceRoot, strings.TrimSuffix(remote, "\n")); err != nil {
				return err
			}
			if _, err := gitexec.RunRemoteFetch(ctx, l.sourceRoot, remoteGitArgs("-c", "fetch.fsckObjects=true", "fetch", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", defaultGitRemote, sha)...); err != nil {
				if gitexec.RemoteObjectMissing(err) {
					return ErrChangeSourceUnavailable
				}
				return fmt.Errorf("fetch exact Change source: %w", err)
			}
			if _, err := l.runGit(ctx, "cat-file", "-e", sha+"^{commit}"); err != nil {
				return errors.Join(ErrChangeSourceUnavailable, fmt.Errorf("verify exact Change source: %w", err))
			}
		}
		if version.Source != nil {
			digest, err := changeSourceDiff(ctx, l.sourceRoot, version.BaseSHA, version.HeadSHA)
			if err != nil || digest != version.Source.DiffSHA256 {
				return errors.Join(errors.New("recovered Change source diff differs from the immutable version"), err)
			}
		}
		source.VerifiedGit = true
		return nil
	}
	if version.Source == nil {
		return errors.New("the retained Change bundle has no immutable source metadata")
	}
	if err := version.Source.Validate(version.BaseSHA, version.HeadSHA, source.Bundle); err != nil {
		return err
	}
	if _, err := l.runGit(ctx, "cat-file", "-e", version.BaseSHA+"^{commit}"); err != nil {
		if _, err := l.runGit(ctx, "fetch", "--no-tags", "--no-write-fetch-head", defaultGitRemote, version.BaseSHA); err != nil {
			return fmt.Errorf("retrieve retained source base: %w", err)
		}
	}
	scratch, err := changeSourceScratch()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratch)) }()
	path := filepath.Join(scratch, "source.bundle")
	if err := os.WriteFile(path, source.Bundle, 0o600); err != nil {
		return err
	}
	if err := verifyChangeBundle(ctx, l.sourceRoot, path); err != nil {
		return err
	}
	if _, err := l.runGit(ctx, "-c", "fetch.fsckObjects=true", "bundle", "unbundle", path); err != nil {
		return err
	}
	digest, err := changeSourceDiff(ctx, l.sourceRoot, version.BaseSHA, version.HeadSHA)
	if err != nil || digest != version.Source.DiffSHA256 {
		return errors.Join(errors.New("recovered Change source diff differs from the immutable version"), err)
	}
	return nil
}

func (l *LocalGit) prepareChangeSourceWorktree(ctx context.Context, info Info, issue Issue) (bool, error) {
	if issue.Source == nil || issue.Landing != nil {
		return false, nil
	}
	normalized, err := l.normalizeInfo(info, issue)
	if err != nil {
		return false, err
	}
	paused, err := l.verifyReworkBranch(ctx, normalized, issue)
	if err == nil && paused && issue.Source.Transferred {
		return false, refuse(LandRefusalHeadMoved, "the transferred version has unresolved paused-rebase custody; preserve and reconcile the assigned worktree through source recovery before retrying transfer")
	}
	if err != nil || paused {
		return false, err
	}
	progressBase, excludedRemoteRefs, extraPublished, verifiedRemote, baseErr := l.localProgressBaseWithSource(ctx, normalized.Path, issue)
	if baseErr != nil {
		return false, fmt.Errorf("resolve recovery base: %w", baseErr)
	}
	indexBefore, err := gitIndexChecksum(ctx, normalized.Path)
	if err != nil {
		return false, err
	}
	state, err := l.recoveryStateWithBase(ctx, normalized, issue, progressBase, excludedRemoteRefs, extraPublished, verifiedRemote)
	if err != nil {
		return false, err
	}
	restore := issue.Source.Transferred || !issue.NativeRework && issue.Source.PushedPhase != nil && issue.PullRequestHeadSHA == issue.Source.Version.HeadSHA
	if restore && state.HeadSHA == issue.Source.Version.HeadSHA && len(state.TrackedPaths) == 0 && len(state.UntrackedPaths) == 0 {
		return false, nil
	}
	if !restore {
		if state.HeadSHA == issue.Source.Version.HeadSHA || len(state.TrackedPaths) != 0 || len(state.UntrackedPaths) != 0 {
			return false, nil
		}
		previous := issue.Source.Version.Source != nil && slices.Contains(issue.Source.PreviousHeads, state.HeadSHA)
		if state.UnpushedCommits > 0 && !previous {
			return false, nil
		}
		if state.HeadSHA != issue.Source.Version.BaseSHA && !previous {
			if !headIntegratedWithBase(ctx, normalized.Path, progressBase, state.HeadSHA) {
				return false, refuse(LandRefusalHeadMoved, fmt.Sprintf("the existing clean worktree head %s differs from the recorded source base and head of version %s; preserve its current head and reconcile the Change before recovery", state.HeadSHA, issue.Source.Version.ID))
			}
			if gitexec.ValidHead(issue.Source.Version.HeadSHA) && gitexec.ValidHead(state.HeadSHA) {
				isAncestor, ancErr := gitexec.VerifyPublicationAncestryComplete(ctx, normalized.Path, issue.Source.Version.HeadSHA, state.HeadSHA)
				if ancErr != nil {
					return false, fmt.Errorf("verify retained change source ancestry: %w", ancErr)
				}
				if isAncestor {
					return false, nil
				}
			}
		}
	}
	releaseWorktree, err := acquireWorktreeOperation(ctx, normalized.Path)
	if err != nil {
		return false, err
	}
	defer releaseWorktree()
	l.createMu.Lock()
	defer l.createMu.Unlock()
	release, err := l.acquireSourceOperation(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	pausedNow, err := l.verifyReworkBranch(ctx, normalized, issue)
	if err == nil && pausedNow && issue.Source.Transferred {
		return false, refuse(LandRefusalHeadMoved, "the transferred version has unresolved paused-rebase custody; preserve and reconcile the assigned worktree through source recovery before retrying transfer")
	}
	if err != nil || pausedNow {
		return false, err
	}
	headNow, err := readGitAt(ctx, normalized.Path, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return false, err
	}
	indexNow, err := gitIndexChecksum(ctx, normalized.Path)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(headNow) != state.HeadSHA || indexNow != indexBefore {
		return false, refuse(LandRefusalHeadMoved, fmt.Sprintf("the worktree head or index changed during source recovery for version %s; preserve its current state and retry recovery", issue.Source.Version.ID))
	}
	if len(state.TrackedPaths) == 0 && len(state.UntrackedPaths) == 0 {
		dirtyNow, dirtyErr := reworkWorktreeDirty(ctx, normalized.Path)
		if dirtyErr != nil {
			return false, dirtyErr
		}
		if dirtyNow {
			return false, refuse(LandRefusalHeadMoved, fmt.Sprintf("the worktree became dirty during source recovery for version %s; preserve its current state and retry recovery", issue.Source.Version.ID))
		}
	}
	if restore || state.HeadSHA != issue.Source.Version.BaseSHA {
		if err := l.removeWorktreeForce(ctx, info.Path); err != nil {
			if issue.Source.Transferred {
				return false, refuse(LandRefusalHeadMoved, fmt.Sprintf("transferred version %s has unresolved local source custody; reconcile the assigned worktree through source recovery before retrying transfer: %v", issue.Source.Version.ID, err))
			}
			return false, err
		}
		if _, err := l.runGit(ctx, "branch", "-f", info.Branch, issue.Source.Version.HeadSHA); err != nil {
			return false, err
		}
		created, err := l.ensureWorktree(ctx, info.Path, info.Branch, issue.Source.Version.HeadSHA)
		if err != nil {
			return false, l.preserveFailedWorkspace(ctx, info.Path, err)
		}
		if err := l.validateCreatedWorktree(ctx, info.Path); err != nil {
			return false, l.preserveFailedWorkspace(ctx, info.Path, err)
		}
		return created, nil
	}
	_, err = runGitAt(ctx, info.Path, "-c", "core.hooksPath="+os.DevNull, "reset", "--merge", issue.Source.Version.HeadSHA)
	return false, err
}

func headIntegratedWithBase(ctx context.Context, path, base, head string) bool {
	if !validLandingHead(base) {
		return false
	}
	_, err := runGitAt(ctx, path, "merge-base", "--is-ancestor", head, base)
	return err == nil
}

type ChangeSource = changesource.Source

func changeSourceDiff(ctx context.Context, dir, base, head string) (string, error) {
	return changesource.Diff(ctx, dir, base, head)
}
func CaptureChangeSource(ctx context.Context, dir, base, head string) (tracker.ChangeSourceCapture, error) {
	git := func(ctx context.Context, args ...string) (string, error) {
		return gitexec.Run(ctx, dir, args...)
	}
	prepare := func(ctx context.Context) (func(), error) {
		common, err := gitCommonDir(ctx, dir)
		if err != nil {
			return nil, fmt.Errorf("locate object store: %w", err)
		}
		release, err := sourceOperationLockFor(common).Acquire(ctx)
		if err != nil {
			return nil, fmt.Errorf("lock object store: %w", err)
		}
		return release, nil
	}
	git = withBlobRecovery(git, dir, nil, prepare)
	restoreBlobs := func(ctx context.Context, oids []string) error {
		return recoverGitBlobs(ctx, dir, oids, nil, prepare)
	}
	return changesource.CaptureWithBlobRecovery(ctx, dir, base, head, git, restoreBlobs)
}
func VerifyChangeSource(ctx context.Context, source tracker.ChangeSource, bundle []byte) error {
	return changesource.Verify(ctx, source, bundle)
}
func verifyChangeBundle(ctx context.Context, dir, path string) error {
	return changesource.VerifyBundle(ctx, dir, path)
}
