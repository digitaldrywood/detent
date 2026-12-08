package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/phasegit"
)

const (
	worktreePhaseRebaseFromRef = "refs/worktree/detent-phase-rebase/from"
	worktreePhaseRebaseToRef   = "refs/worktree/detent-phase-rebase/to"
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
	if receiptHead != "" {
		if err := verifyRetainedPhaseAncestry(ctx, info.Path, receiptHead, head, issue.RequireCurrentBase); err != nil {
			return err
		}
	}
	if published != "" && published != receiptHead && (!issue.RequireCurrentBase || receiptHead == "") {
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
	if from, to, ok := readWorktreePhaseRebase(ctx, path); ok {
		if verifyPublishedChangeAncestry(ctx, path, target, from) == nil &&
			verifyPublishedChangeAncestry(ctx, path, to, head) == nil {
			return nil
		}
	}
	if rebasedCommitsPreserved(ctx, path, target, head) {
		return nil
	}
	return err
}

func recordWorktreePhaseRebase(ctx context.Context, path, origHead, rebasedHead string, issue Issue) error {
	if !gitexec.ValidHead(origHead) || !gitexec.ValidHead(rebasedHead) || origHead == rebasedHead {
		return nil
	}
	from := origHead
	if existingFrom, existingTo, ok := readWorktreePhaseRebase(ctx, path); ok {
		target := ""
		if issue.PhaseSource != nil {
			target = issue.PhaseSource.HeadSHA
		}
		if target == "" {
			target = issue.PublishedChangeHeadSHA
		}
		if (target == "" || verifyPublishedChangeAncestry(ctx, path, target, origHead) != nil) &&
			verifyPublishedChangeAncestry(ctx, path, existingTo, origHead) == nil {
			from = existingFrom
		}
	}
	if _, err := runGitAt(ctx, path, "-c", "core.hooksPath="+os.DevNull, "update-ref", "--no-deref", worktreePhaseRebaseFromRef, from); err != nil {
		return fmt.Errorf("record phase rebase source: %w", err)
	}
	if _, err := runGitAt(ctx, path, "-c", "core.hooksPath="+os.DevNull, "update-ref", "--no-deref", worktreePhaseRebaseToRef, rebasedHead); err != nil {
		return fmt.Errorf("record phase rebase head: %w", err)
	}
	return nil
}

func readWorktreePhaseRebase(ctx context.Context, path string) (string, string, bool) {
	fromOut, err := gitexec.ReadPublicationSource(ctx, path, "rev-parse", "--verify", "--quiet", worktreePhaseRebaseFromRef+"^{commit}")
	if err != nil {
		return "", "", false
	}
	toOut, err := gitexec.ReadPublicationSource(ctx, path, "rev-parse", "--verify", "--quiet", worktreePhaseRebaseToRef+"^{commit}")
	if err != nil {
		return "", "", false
	}
	from, to := strings.TrimSpace(fromOut), strings.TrimSpace(toOut)
	if !gitexec.ValidHead(from) || !gitexec.ValidHead(to) {
		return "", "", false
	}
	return from, to, true
}

func rebasedCommitsPreserved(ctx context.Context, path, target, head string) bool {
	if !gitexec.ValidHead(target) || !gitexec.ValidHead(head) {
		return false
	}
	output, err := gitexec.ReadPublicationSource(ctx, path, "cherry", head, target)
	if err != nil {
		return false
	}
	sawEquivalent := false
	for line := range strings.SplitSeq(output, "\n") {
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "- ") {
			return false
		}
		sawEquivalent = true
	}
	return sawEquivalent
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
