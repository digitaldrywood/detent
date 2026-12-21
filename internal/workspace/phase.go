package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/phasegit"
)

const (
	worktreePhaseRebaseToRef = "refs/worktree/detent-phase-rebase/to"
)

var ErrItemPhaseSource = errors.New("item phase source requires recovery")

func (l *LocalGit) PushItemPhase(ctx context.Context, info Info, issue Issue, authorize func(context.Context) error) (string, string, string, error) {
	info, err := l.normalizeInfo(info, issue)
	if err != nil {
		return "", "", "", err
	}
	releaseWorktree, err := acquireWorktreeOperation(ctx, info.Path)
	if err != nil {
		return "", "", "", err
	}
	defer releaseWorktree()
	ctx = withHeldWorktreeOperation(ctx, info.Path)
	paused, pausedErr := rebaseInProgress(ctx, info.Path)
	if pausedErr != nil {
		return "", "", "", pausedErr
	}
	if paused {
		return "", "", "", refuse(LandRefusalHeadMoved, "cannot publish an item phase while a rebase is in progress")
	}
	repository := gitexec.PublicationRepository(ctx, "", issue.PublicationRepository)
	expected := info.PhaseRemoteHead
	if issue.ExpectedPhaseRemoteHead != "" {
		expected = &issue.ExpectedPhaseRemoteHead
	}
	return phasegit.Push(ctx, info.Path, l.sourceRoot, info.PublishBranch(), repository, expected, authorize, func(ctx context.Context) error {
		if err := verifyPublicationRemote(ctx, info.Path, defaultGitRemote, repository); err != nil {
			return phasePublicationDestinationError{err}
		}
		return nil
	}, func() error {
		return refuse(LandRefusalHeadMoved, "the item branch changed during phase publication")
	})
}

func (l *LocalGit) ItemPhaseHead(ctx context.Context, info Info, issue Issue) (string, string, error) {
	info, err := l.normalizeInfo(info, issue)
	if err != nil {
		return "", "", err
	}
	if !worktreeOperationHeld(ctx, info.Path) {
		releaseWorktree, err := acquireWorktreeOperation(ctx, info.Path)
		if err != nil {
			return "", "", err
		}
		defer releaseWorktree()
	}
	return phasegit.Head(ctx, info.Path)
}

func (l *LocalGit) VerifyItemPhaseCheckout(ctx context.Context, info Info, issue Issue) error {
	info, err := l.normalizeInfo(info, issue)
	if err != nil {
		return err
	}
	releaseWorktree, err := acquireWorktreeOperation(ctx, info.Path)
	if err != nil {
		return err
	}
	defer releaseWorktree()
	if issue.RetainPhaseCheckout && !info.Created {
		return l.verifyRetainedItemPhaseCheckout(ctx, info, issue)
	}
	source := itemPhaseCheckoutSource(info, issue.PhaseSource)
	if source.HeadSHA == "" {
		return ErrItemPhaseSource
	}
	if l.autoBranch {
		ref, err := gitexec.ReadPublicationSource(ctx, info.Path, "symbolic-ref", "--quiet", "HEAD")
		if err != nil || strings.TrimSpace(ref) != "refs/heads/"+info.Branch {
			return errors.Join(errors.New("checkout is no longer on the assigned item branch"), err)
		}
	}
	return phasegit.VerifyCleanCheckout(ctx, info.Path, l.sourceRoot, source.HeadSHA, source.TreeSHA)
}

func itemPhaseCheckoutSource(info Info, receipt *tracker.NativePhaseReceipt) PhaseSource {
	if info.RecoveredPhase.HeadSHA != "" {
		return info.RecoveredPhase
	}
	if receipt == nil {
		return PhaseSource{}
	}
	return PhaseSource{Branch: receipt.Branch, HeadSHA: receipt.HeadSHA, TreeSHA: receipt.TreeSHA}
}

func (l *LocalGit) verifyRetainedItemPhaseCheckout(ctx context.Context, info Info, issue Issue) error {
	if _, err := l.verifyReworkBranch(ctx, info, issue); err != nil {
		return err
	}
	published := issue.PublishedChangeHeadSHA
	receiptHead := ""
	if issue.PhaseSource != nil {
		receiptHead = issue.PhaseSource.HeadSHA
	}
	if published == "" && receiptHead == "" {
		return nil
	}
	headOut, err := gitexec.ReadPublicationSource(ctx, info.Path, "rev-parse", "--verify", "refs/heads/"+info.Branch+"^{commit}")
	if err != nil {
		return err
	}
	head := strings.TrimSpace(headOut)
	if receiptHead != "" && published != "" && receiptHead != published {
		if verifyPublishedChangeAncestry(ctx, info.Path, published, receiptHead) == nil {
			return verifyRetainedPhaseAncestry(ctx, info.Path, info.Branch, receiptHead, head, issue.RequireCurrentBase)
		}
		if verifyPublishedChangeAncestry(ctx, info.Path, receiptHead, published) == nil {
			return verifyRetainedPhaseAncestry(ctx, info.Path, info.Branch, published, head, issue.RequireCurrentBase)
		}
		if err := verifyRetainedPhaseAncestry(ctx, info.Path, info.Branch, receiptHead, head, issue.RequireCurrentBase); err != nil {
			return err
		}
		return verifyRetainedPhaseAncestry(ctx, info.Path, info.Branch, published, head, issue.RequireCurrentBase)
	}
	if receiptHead != "" {
		if err := verifyRetainedPhaseAncestry(ctx, info.Path, info.Branch, receiptHead, head, issue.RequireCurrentBase); err != nil {
			return err
		}
	}
	if published != "" && published != receiptHead {
		if err := verifyRetainedPhaseAncestry(ctx, info.Path, info.Branch, published, head, issue.RequireCurrentBase); err != nil {
			return err
		}
	}
	return nil
}

func verifyRetainedPhaseAncestry(ctx context.Context, path, branch, target, head string, requireCurrentBase bool) error {
	err := verifyPublishedChangeAncestry(ctx, path, target, head)
	if err == nil || !requireCurrentBase {
		return err
	}
	if rebasedTreePreserved(ctx, path, target, head) {
		return nil
	}
	if resolvedConflictingRebasePreserved(ctx, path, branch, target, head) {
		return nil
	}
	return err
}

func recordWorktreePhaseRebase(ctx context.Context, path, rebasedHead string) error {
	if !gitexec.ValidHead(rebasedHead) {
		return nil
	}
	if _, err := runGitAt(ctx, path, "-c", "core.hooksPath="+os.DevNull, "update-ref", "--no-deref", worktreePhaseRebaseToRef, rebasedHead); err != nil {
		return fmt.Errorf("record phase rebase head: %w", err)
	}
	return nil
}

func readWorktreePhaseRebaseTo(ctx context.Context, path string) (string, bool) {
	toOut, err := gitexec.ReadPublicationSource(ctx, path, "rev-parse", "--verify", "--quiet", worktreePhaseRebaseToRef+"^{commit}")
	if err != nil {
		return "", false
	}
	to := strings.TrimSpace(toOut)
	if !gitexec.ValidHead(to) {
		return "", false
	}
	return to, true
}

func rebasedTreePreserved(ctx context.Context, path, target, head string) bool {
	if !gitexec.ValidHead(target) || !gitexec.ValidHead(head) {
		return false
	}
	candidates := []string{head}
	if to, ok := readWorktreePhaseRebaseTo(ctx, path); ok && to != head && verifyPublishedChangeAncestry(ctx, path, to, head) == nil {
		candidates = append(candidates, to)
	}
	recordedBases := recordedWorktreeReworkBases(ctx, path)
	for _, rebased := range candidates {
		rebasedTreeOut, err := gitexec.ReadPublicationSource(ctx, path, "rev-parse", "--verify", rebased+"^{tree}")
		if err != nil {
			continue
		}
		rebasedTree := strings.TrimSpace(rebasedTreeOut)
		if !gitexec.ValidHead(rebasedTree) {
			continue
		}
		bases := make([]string, 0, len(recordedBases)+1)
		seen := make(map[string]struct{}, len(recordedBases)+1)
		addBase := func(sha string) {
			if !gitexec.ValidHead(sha) {
				return
			}
			if _, ok := seen[sha]; ok {
				return
			}
			seen[sha] = struct{}{}
			bases = append(bases, sha)
		}
		for _, base := range recordedBases {
			addBase(base)
		}
		if parentOut, err := gitexec.ReadPublicationSource(ctx, path, "rev-parse", "--verify", "--quiet", rebased+"^^{commit}"); err == nil {
			addBase(strings.TrimSpace(parentOut))
		}
		if mergeBaseOut, err := gitexec.ReadPublicationSource(ctx, path, "merge-base", target, rebased); err == nil {
			mergeBase := strings.TrimSpace(mergeBaseOut)
			if gitexec.ValidHead(mergeBase) {
				if countOut, err := gitexec.ReadPublicationSource(ctx, path, "rev-list", "--count", mergeBase+".."+target); err == nil {
					if count, err := strconv.Atoi(strings.TrimSpace(countOut)); err == nil && count > 1 {
						if ancestorOut, err := gitexec.ReadPublicationSource(ctx, path, "rev-parse", "--verify", "--quiet", fmt.Sprintf("%s~%d^{commit}", rebased, count)); err == nil {
							addBase(strings.TrimSpace(ancestorOut))
						}
					}
				}
			}
		}
		for _, base := range bases {
			if verifyPublishedChangeAncestry(ctx, path, base, rebased) != nil {
				continue
			}
			if verifyPublishedChangeAncestry(ctx, path, target, base) == nil {
				continue
			}
			mergedOut, err := runGitAt(ctx, path, "merge-tree", "--write-tree", base, target)
			if err != nil {
				continue
			}
			mergedTree := strings.TrimSpace(strings.SplitN(mergedOut, "\n", 2)[0])
			if mergedTree != "" && mergedTree == rebasedTree {
				return true
			}
		}
	}
	return false
}

type branchReflogEntry struct {
	sha     string
	subject string
}

func resolvedConflictingRebasePreserved(ctx context.Context, path, branch, target, head string) bool {
	if branch == "" || !gitexec.ValidHead(target) || !gitexec.ValidHead(head) {
		return false
	}
	recordedBases := recordedWorktreeReworkBases(ctx, path)
	if len(recordedBases) == 0 {
		return false
	}
	entries := readBranchReflog(ctx, path, branch)
	if len(entries) < 2 {
		return false
	}
	finishPrefix := "rebase (finish): refs/heads/" + branch + " onto "
	visited := make(map[string]struct{}, len(entries))
	cur := head
	for {
		if verifyPublishedChangeAncestry(ctx, path, target, cur) == nil {
			return true
		}
		if _, seen := visited[cur]; seen {
			return false
		}
		visited[cur] = struct{}{}
		nextCur := ""
		for i := range len(entries) - 1 {
			onto, ok := strings.CutPrefix(entries[i].subject, finishPrefix)
			if !ok {
				continue
			}
			onto = strings.TrimSpace(onto)
			if !gitexec.ValidHead(onto) || !isRecordedReworkBaseOrAncestor(ctx, path, onto, recordedBases) {
				continue
			}
			newSHA := entries[i].sha
			oldSHA := entries[i+1].sha
			if !gitexec.ValidHead(newSHA) || !gitexec.ValidHead(oldSHA) || newSHA == oldSHA || newSHA == onto {
				continue
			}
			if verifyPublishedChangeAncestry(ctx, path, newSHA, cur) != nil {
				continue
			}
			if verifyPublishedChangeAncestry(ctx, path, onto, newSHA) != nil {
				continue
			}
			if verifyPublishedChangeAncestry(ctx, path, target, onto) == nil {
				continue
			}
			mergedTree, conflicted, ok := mergeTreeConflict(ctx, path, onto, oldSHA)
			if !ok || !resolvedConflictingRebaseTreePreserved(ctx, path, onto, newSHA, mergedTree, conflicted) {
				continue
			}
			if verifyPublishedChangeAncestry(ctx, path, target, oldSHA) == nil || rebasedTreePreserved(ctx, path, target, oldSHA) {
				return true
			}
			nextCur = oldSHA
			break
		}
		if nextCur == "" {
			return false
		}
		cur = nextCur
	}
}

func readBranchReflog(ctx context.Context, path, branch string) []branchReflogEntry {
	out, err := gitexec.ReadPublicationSource(ctx, path, "log", "-g", "--format=%H%x00%gs", "refs/heads/"+branch)
	if err != nil {
		return nil
	}
	var entries []branchReflogEntry
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		sha, subject, ok := strings.Cut(line, "\x00")
		if !ok {
			continue
		}
		sha = strings.TrimSpace(sha)
		if !gitexec.ValidHead(sha) {
			continue
		}
		entries = append(entries, branchReflogEntry{sha: sha, subject: subject})
	}
	return entries
}

func isRecordedReworkBaseOrAncestor(ctx context.Context, path, onto string, recordedBases []string) bool {
	for _, base := range recordedBases {
		if onto == base || verifyPublishedChangeAncestry(ctx, path, onto, base) == nil {
			return true
		}
	}
	return false
}

func mergeTreeConflict(ctx context.Context, path, base, head string) (string, map[string]struct{}, bool) {
	_, err := runGitAt(ctx, path, "merge-tree", "--write-tree", "-z", "--name-only", "--no-messages", base, head)
	if err == nil {
		return "", nil, false
	}
	var commandErr *CommandError
	if !errors.As(err, &commandErr) || commandErr.ExitCode != 1 {
		return "", nil, false
	}
	parts := strings.Split(commandErr.Output, "\x00")
	if len(parts) < 2 {
		return "", nil, false
	}
	mergedTree := strings.TrimSpace(parts[0])
	if !gitexec.ValidHead(mergedTree) {
		return "", nil, false
	}
	conflicted := make(map[string]struct{}, len(parts)-1)
	for _, p := range parts[1:] {
		if p == "" {
			continue
		}
		conflicted[p] = struct{}{}
	}
	if len(conflicted) == 0 {
		return "", nil, false
	}
	return mergedTree, conflicted, true
}

func resolvedConflictingRebaseTreePreserved(ctx context.Context, path, onto, newSHA, mergedTree string, conflicted map[string]struct{}) bool {
	newTreeOut, err := gitexec.ReadPublicationSource(ctx, path, "rev-parse", "--verify", newSHA+"^{tree}")
	if err != nil {
		return false
	}
	newTree := strings.TrimSpace(newTreeOut)
	ontoTreeOut, err := gitexec.ReadPublicationSource(ctx, path, "rev-parse", "--verify", onto+"^{tree}")
	if err != nil {
		return false
	}
	ontoTree := strings.TrimSpace(ontoTreeOut)
	if !gitexec.ValidHead(newTree) || !gitexec.ValidHead(ontoTree) || newTree == ontoTree {
		return false
	}
	mergedDiff, ok := diffTreePaths(ctx, path, mergedTree, newTree)
	if !ok {
		return false
	}
	for _, p := range mergedDiff {
		if _, isConflicted := conflicted[p]; !isConflicted {
			return false
		}
	}
	return true
}

func diffTreePaths(ctx context.Context, path, treeA, treeB string) ([]string, bool) {
	out, err := gitexec.ReadPublicationSource(ctx, path, "diff-tree", "--no-commit-id", "--name-only", "-r", "-z", treeA, treeB)
	if err != nil {
		return nil, false
	}
	var paths []string
	for p := range strings.SplitSeq(out, "\x00") {
		if p == "" {
			continue
		}
		paths = append(paths, p)
	}
	return paths, true
}

func recordedWorktreeReworkBases(ctx context.Context, path string) []string {
	out, err := gitexec.ReadPublicationSource(ctx, path, "for-each-ref", "--format=%(objectname)", strings.TrimSuffix(worktreeReworkBasePrefix, "/"))
	if err != nil {
		return nil
	}
	var bases []string
	for line := range strings.SplitSeq(out, "\n") {
		sha := strings.TrimSpace(line)
		if gitexec.ValidHead(sha) {
			bases = append(bases, sha)
		}
	}
	return bases
}

func verifyPublishedChangeAncestry(ctx context.Context, path, published, head string) error {
	if published == "" || published == head {
		return nil
	}
	if err := gitexec.VerifyPublicationAncestry(ctx, path, published, head); err != nil {
		return errors.Join(ErrItemPhaseSource, refuse(LandRefusalHeadMoved, "selected item history does not contain the published Change"), err)
	}
	return nil
}

func validItemPhaseReceipt(info Info, receipt *tracker.NativePhaseReceipt) bool {
	return receipt.Branch == info.PublishBranch() && gitexec.ValidHead(receipt.HeadSHA) && gitexec.ValidHead(receipt.TreeSHA)
}

func (l *LocalGit) observeLegacyChangePhaseRemoteHead(ctx context.Context, info *Info, issue Issue) {
	if issue.Source == nil || issue.Source.Version.HeadSHA == "" || issue.PublicationRepository == "" {
		return
	}
	repository := gitexec.PublicationRepository(ctx, "", issue.PublicationRepository)
	if verifyPublicationRemote(ctx, l.sourceRoot, defaultGitRemote, repository) != nil {
		return
	}
	head, exists, err := gitexec.PublicationBranchHead(ctx, repository, info.PublishBranch())
	if err == nil && exists && head == issue.Source.Version.HeadSHA {
		info.PhaseRemoteHead = &head
	}
}

func (l *LocalGit) recoverItemPhaseBranch(ctx context.Context, info *Info, issue Issue) error {
	branch := info.PublishBranch()
	repository := gitexec.PublicationRepository(ctx, "", issue.PublicationRepository)
	if err := verifyPublicationRemote(ctx, l.sourceRoot, defaultGitRemote, repository); err != nil {
		return phasePublicationDestinationError{err}
	}
	head, exists, err := gitexec.PublicationBranchHead(ctx, repository, branch)
	if err != nil {
		return fmt.Errorf("read published item branch: %w", err)
	}
	receipt := issue.PhaseSource
	if !exists && receipt == nil {
		if issue.PublishedChangeHeadSHA != "" {
			return errors.Join(ErrItemPhaseSource, refuse(LandRefusalHeadMoved, "published Change has no item branch"))
		}
		info.PhaseRemoteHead = &head
		return nil
	}
	if !exists || !gitexec.ValidHead(head) || receipt != nil && !validItemPhaseReceipt(*info, receipt) {
		return fmt.Errorf("%w: published item branch differs from its latest phase receipt", ErrItemPhaseSource)
	}
	release, err := l.acquireSourceOperation(ctx)
	if err != nil {
		return err
	}
	defer release()
	ref := "refs/heads/" + branch
	if _, err := l.runGit(ctx, remoteGitArgs("fetch", "--no-tags", "--no-recurse-submodules", defaultGitRemote, ref)...); err != nil {
		return fmt.Errorf("fetch published item branch: %w", withCommandOutput(err))
	}
	fetched, err := gitexec.ReadPublicationSource(ctx, l.sourceRoot, "-c", "advice.graftFileDeprecated=false", "rev-parse", "--verify", "FETCH_HEAD^{commit}")
	if err != nil {
		return err
	}
	if strings.TrimSpace(fetched) != head {
		return fmt.Errorf("%w: published item branch changed during fetch", ErrItemPhaseSource)
	}
	if receipt != nil && head == receipt.HeadSHA {
		tree, err := l.itemPhaseTree(ctx, head)
		if err != nil || tree != receipt.TreeSHA {
			return errors.Join(fmt.Errorf("%w: published item tree differs from its latest phase receipt", ErrItemPhaseSource), err)
		}
		info.PhaseRemoteHead = &head
		return nil
	}
	if issue.PublishedChangeHeadSHA != "" {
		if head != issue.PublishedChangeHeadSHA {
			if err := gitexec.VerifyPublicationAncestry(ctx, l.sourceRoot, issue.PublishedChangeHeadSHA, head); err != nil {
				return errors.Join(ErrItemPhaseSource, refuse(LandRefusalHeadMoved, "published item branch differs from the published Change"), err)
			}
			if receipt != nil {
				if receipt.HeadSHA != issue.PublishedChangeHeadSHA {
					if err := gitexec.VerifyPublicationAncestry(ctx, l.sourceRoot, receipt.HeadSHA, head); err != nil {
						return errors.Join(ErrItemPhaseSource, refuse(LandRefusalHeadMoved, "published item branch diverged from its latest phase receipt"), err)
					}
				}
				tree, err := l.itemPhaseTree(ctx, receipt.HeadSHA)
				if err != nil || tree != receipt.TreeSHA {
					return errors.Join(fmt.Errorf("%w: published item tree differs from its latest phase receipt", ErrItemPhaseSource), err)
				}
			}
		}
	} else {
		var ancestor string
		if receipt != nil {
			ancestor = receipt.HeadSHA
		} else {
			base := issue.BaseRef
			if base == "" {
				base, err = l.newBranchBaseRef(ctx)
				if err != nil {
					return err
				}
			}
			ancestor, err = l.resolveWorktreeStartHead(ctx, base)
			if err != nil {
				return err
			}
		}
		if head != ancestor {
			if err := gitexec.VerifyPublicationAncestry(ctx, l.sourceRoot, ancestor, head); err != nil {
				reason := "published item branch diverged from its latest phase receipt"
				if receipt == nil {
					reason = "published item branch does not match the item base or recorded phase"
				}
				return errors.Join(ErrItemPhaseSource, refuse(LandRefusalHeadMoved, reason), err)
			}
		}
		if receipt != nil {
			tree, err := l.itemPhaseTree(ctx, ancestor)
			if err != nil || tree != receipt.TreeSHA {
				return errors.Join(fmt.Errorf("%w: published item tree differs from its latest phase receipt", ErrItemPhaseSource), err)
			}
		}
	}
	info.PhaseRemoteHead = &head
	tree, err := l.itemPhaseTree(ctx, head)
	if err != nil {
		return err
	}
	info.RecoveredPhase = PhaseSource{Branch: branch, HeadSHA: head, TreeSHA: tree}
	return nil
}

func (l *LocalGit) itemPhaseTree(ctx context.Context, head string) (string, error) {
	tree, err := gitexec.ReadPublicationSource(ctx, l.sourceRoot, "-c", "advice.graftFileDeprecated=false", "rev-parse", head+"^{tree}")
	if err != nil {
		return "", fmt.Errorf("read published phase tree: %w", err)
	}
	return strings.TrimSpace(tree), nil
}

func (l *LocalGit) fetchItemPhase(ctx context.Context, info Info, issue Issue, source PhaseSource) error {
	return phasegit.Fetch(ctx, info.PublishBranch(), source, func(ctx context.Context) string {
		return RepositoryURL(ctx, l.sourceRoot)
	}, issue.PullRequestRepository, l.acquireSourceOperation, l.runGit)
}

type phasePublicationDestinationError struct{ error }

func (err phasePublicationDestinationError) Unwrap() error { return err.error }

func (phasePublicationDestinationError) FailureAttribution() tracker.FailureAttribution {
	return tracker.FailureAttribution{Outcome: "instance", Reason: "phase publication destination differs from the configured project repository"}
}
