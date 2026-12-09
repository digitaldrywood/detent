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
			return verifyRetainedPhaseAncestry(ctx, info.Path, receiptHead, head, issue.RequireCurrentBase)
		}
		if verifyPublishedChangeAncestry(ctx, info.Path, receiptHead, published) == nil {
			return verifyRetainedPhaseAncestry(ctx, info.Path, published, head, issue.RequireCurrentBase)
		}
		if err := verifyRetainedPhaseAncestry(ctx, info.Path, receiptHead, head, issue.RequireCurrentBase); err != nil {
			return err
		}
		return verifyRetainedPhaseAncestry(ctx, info.Path, published, head, issue.RequireCurrentBase)
	}
	if receiptHead != "" {
		if err := verifyRetainedPhaseAncestry(ctx, info.Path, receiptHead, head, issue.RequireCurrentBase); err != nil {
			return err
		}
	}
	if published != "" && published != receiptHead {
		if err := verifyRetainedPhaseAncestry(ctx, info.Path, published, head, issue.RequireCurrentBase); err != nil {
			return err
		}
	}
	return nil
}

func verifyRetainedPhaseAncestry(ctx context.Context, path, target, head string, requireCurrentBase bool) error {
	err := verifyPublishedChangeAncestry(ctx, path, target, head)
	if err == nil || !requireCurrentBase {
		return err
	}
	if rebasedTreePreserved(ctx, path, target, head) {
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
			return errors.Join(ErrItemPhaseSource, refuse(LandRefusalHeadMoved, "published item branch differs from the published Change"))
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
