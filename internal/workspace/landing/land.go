package landing

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/forgeavailability"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/gitdiff"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/hookproc"
	"github.com/digitaldrywood/detent/internal/workspace/internal/model"
	"github.com/digitaldrywood/detent/internal/workspace/internal/workpath"
)

var errSourceDeltaNotIncorporated = errors.New("the current integration base does not incorporate the published source delta")

// Lander lands a reviewed head on the repository's base branch with plain
// git: fetch the base, verify the head, combine the two per the merge
// method, push. Nothing here talks to a forge API; a base branch a forge
// protects refuses the push, and that refusal is reported, never worked
// around.
type Lander interface {
	LandChange(context.Context, model.Info, Issue, LandOptions) (LandResult, error)
}

type LandingWorkspaceCleaner interface {
	CleanupLanding(context.Context, model.Info, Issue) error
}

func (h *Host) CleanupLanding(ctx context.Context, info model.Info, issue Issue) error {
	if issue.Landing == nil || issue.RetainedLanding && (!issue.Terminal || !validLandingHead(issue.LandedHeadSHA) || issue.LandedHeadSHA != issue.Landing.HeadSHA) {
		return nil
	}
	normalized, err := h.NormalizeInfo(info)
	if err != nil {
		return err
	}
	expected, err := h.WorkspacePathForIssue(normalized.Key)
	if err != nil || normalized.Path != expected {
		return errors.Join(err, fmt.Errorf("landing cleanup path differs from the prepared workspace: %s", normalized.Path))
	}
	if issue.RetainedLanding {
		release, err := h.AcquireSourceOperation(ctx)
		if err != nil {
			return err
		}
		defer release()
		return h.CleanupWorkspace(ctx, normalized)
	}
	if err := PreserveLandingRecord(ctx, normalized.Path); err != nil {
		return err
	}
	stagingErr := h.RemoveLandingWorktree(ctx, h.SourceRoot, filepath.Join(h.Root, "landing-"+normalized.Key))
	if err := h.RemoveLandingWorktree(ctx, h.SourceRoot, normalized.Path); err != nil {
		return errors.Join(stagingErr, err)
	}
	h.Uses.SetSetupFailed(normalized.Path, false)
	return errors.Join(stagingErr, h.RemoveOwnershipRecord(normalized.Path), hookproc.ClearWorkspaceSetupPending(h.Root, normalized.Path))
}

type GitHubPRLander interface {
	LandChangeViaGitHub(context.Context, model.Info, Issue, LandOptions) (LandResult, error)
}

type IntegrationVerifier interface {
	VerifyIntegratedChange(context.Context, model.Info, Issue, LandOptions, string, string) (LandResult, error)
}

type GitHubRESTClient interface {
	REST(context.Context, string, string, any, any) error
	GraphQL(context.Context, string, map[string]any, any) error
}

type LandOptions struct {
	NoChangeNeeded        bool
	PreserveSourceHistory bool
	ChangeID              string
	ReviewDispositions    []tracker.ReviewDisposition
	ExpectedBaseSHA       string
	SourceBaseSHA         string
	SecurityAuditRequired bool
	SecurityAudit         func(context.Context, gitdiff.FileDiffs) (*tracker.SecurityAuditReview, error) `json:"-"`
	Native                bool
	Validation            *gate.CommandResult
	LandingMode           string
	Authorize             func(context.Context) error                                    `json:"-"`
	PublicationEffect     func(context.Context, string, string, GitHubPublication) error `json:"-"`
	ValidationCommand     string
	RequiredStatusChecks  []string
	CITriggerLabel        string
	CITriggerLabelStagger time.Duration
	PreviousCI            *tracker.NativeLandingCIReceipt
	SourceIssues          []tracker.ExternalReference
	GitHubClient          GitHubRESTClient
	External              *tracker.ChangeExternalReference
	ExternalHeadSHA       string
	PublicationPushes     []GitHubPublicationPush
	// UnresolvedEffect reports a prior publication write of HeadSHA whose
	// outcome is unknown. Publication repeats it only when the branch holds
	// HeadSHA, the recorded PR head or nothing.
	UnresolvedEffect        bool
	ExpectedPublicationHead string
	// HeadSHA is the reviewed commit. It must be the worktree branch's head:
	// a branch that moved past its review is not landed.
	HeadSHA string
	// Method is squash, merge or rebase, from the approved policy.
	Method string
	// Message is the squash or merge commit's message.
	Message string
	// TargetBranch is the base branch; empty means the remote's default.
	TargetBranch          string
	Remote                string
	Repository            string
	PublicationRepository string
	// PushAttemptBranch also publishes the reviewed head under the worktree
	// branch's name, so the landed history stays reachable by that name. It
	// is best effort: a remote that refuses it does not fail the landing.
	PushAttemptBranch bool
}

type LandResult struct {
	Incorporation       *tracker.LandingIncorporation   `json:"incorporation,omitempty"`
	SecurityAudit       *tracker.SecurityAuditReview    `json:"security_audit,omitempty"`
	Pipeline            []gate.PipelineTiming           `json:"pipeline,omitempty"`
	PipelineDropped     int                             `json:"pipeline_dropped,omitempty"`
	Path                string                          `json:"path,omitempty"`
	Packages            []string                        `json:"packages,omitempty"`
	CI                  *tracker.NativeLandingCIReceipt `json:"ci,omitempty"`
	Gate                gate.CommandResult              `json:"gate,omitzero"`
	Rebased             bool                            `json:"rebased,omitempty"`
	MergeSHA            string
	BaseRef             string
	BaseBefore          string
	Method              string
	AttemptBranchPushed bool
}

// Landing refusal kinds, each a reason a person acts on.
const (
	LandRefusalHeadMoved     = "head_moved"
	LandRefusalMissingHead   = "missing_head"
	LandRefusalConflict      = "conflict"
	LandRefusalNothing       = "nothing_to_land"
	LandRefusalProtected     = "base_protected"
	LandRefusalBaseMoved     = "base_moved"
	LandRefusalChecksPending = "checks_pending"
	LandRefusalChecksFailed  = "checks_failed"
	LandRefusalHook          = "hook_declined"
	LandRefusalSecurityAudit = "security_audit_findings"
)

// LandRefusal is a landing the repository or its history did not allow. It is
// not an infrastructure failure: retrying the same landing gives the same
// answer until something changes, so the reason is reported on the change.
type LandRefusal struct {
	ConflictFiles []string
	Kind          string
	Reason        string
	BaseSHA       string
	TargetBranch  string
}

func (r *LandRefusal) Error() string {
	return r.Kind + ": " + r.Reason
}

func Refuse(kind, reason string) error {
	return &LandRefusal{Kind: kind, Reason: reason}
}

func (h *Host) CreateLandingWorktree(ctx context.Context, info model.Info, issue Issue) (model.Info, bool, error) {
	unlockCreate := h.LockCreate()
	defer unlockCreate()
	release, err := h.AcquireSourceOperation(ctx)
	if err != nil {
		return info, false, err
	}
	unlock := func() {
		if release != nil {
			release()
			release = nil
		}
	}
	defer unlock()
	opts := *issue.Landing
	if opts.Repository == "" || h.RepositoryURL(ctx, h.SourceRoot) != opts.Repository {
		return info, false, Refuse(LandRefusalProtected, "the reviewed repository differs from the runner's authorized source")
	}
	if !validLandingHead(opts.HeadSHA) {
		return info, false, Refuse(LandRefusalMissingHead, "landing requires an immutable commit identity")
	}
	if err := h.EnsurePrivateDirs(h.Root, filepath.Dir(info.Path)); err != nil {
		return info, false, err
	}
	if opts.External != nil {
		base := opts.TargetBranch
		if base == "" {
			base, err = gitexec.RemoteDefaultBranch(ctx, h.SourceRoot, defaultGitRemote)
			if err != nil {
				return info, false, err
			}
		}
		pull, err := readExternalLandingPull(ctx, opts.GitHubClient, opts.Repository, opts.External, opts.HeadSHA, base)
		if err != nil {
			return info, false, err
		}
		info.ReviewBranch = pull.Head.Ref
		if _, err := h.RunGit(ctx, "check-ref-format", "--branch", info.ReviewBranch); err != nil || strings.HasPrefix(info.ReviewBranch, "-") {
			return info, false, Refuse(LandRefusalProtected, "the external pull request branch is invalid")
		}
		issue.PullRequestNumber = pull.Number
		issue.PullRequestHeadSHA = opts.HeadSHA
		issue.PullRequestBranch = info.ReviewBranch
	}
	exists, isDir, err := workpath.PathExists(info.Path)
	if err != nil {
		return info, false, err
	}
	if exists {
		if !isDir || !h.IsSourceWorktree(ctx, info.Path) {
			return info, false, Refuse(LandRefusalProtected, "the landing workspace is not owned by the authorized source")
		}
		if err := h.VerifyReviewTree(ctx, info); err != nil {
			return info, false, Refuse(LandRefusalHeadMoved, err.Error())
		}
		matches, _, err := h.WorkspaceOnExpectedBranch(ctx, info.Path, info.Branch)
		if err != nil {
			return info, false, err
		}
		head, err := h.Head(ctx, info)
		if err != nil {
			return info, false, err
		}
		if !matches || strings.TrimSpace(head) != opts.HeadSHA {
			return info, false, Refuse(LandRefusalHeadMoved, "the existing landing workspace differs from the reviewed branch or head")
		}
		return info, false, nil
	}
	if scope, _ := h.SplitCheckoutIssueKey(info.Key); scope == "" && info.Branch != "" {
		if err := h.ReleaseBranchHolders(ctx, info.Branch, info.Path); err != nil {
			return info, false, err
		}
	}
	if opts.External != nil {
		if _, err := h.FetchReviewHead(ctx, h.SourceRoot, info.ReviewBranch, issue); err != nil {
			return info, false, err
		}
	} else if _, err := h.RunGit(ctx, "cat-file", "-e", opts.HeadSHA+"^{commit}"); err != nil {
		if _, err := h.RunGit(ctx, "fetch", "--no-tags", "--no-write-fetch-head", defaultGitRemote, opts.HeadSHA); err != nil {
			if gitexec.RemoteObjectMissing(err) {
				return info, false, Refuse(LandRefusalHeadMoved, "the reviewed commit is unavailable in the authorized source")
			}
			return info, false, fmt.Errorf("hydrate reviewed landing head: %w", err)
		}
	}
	if _, err := h.RunGit(ctx, "cat-file", "-e", opts.HeadSHA+"^{commit}"); err != nil {
		return info, false, Refuse(LandRefusalMissingHead, "the reviewed commit is unavailable in the authorized source")
	}
	args := []string{"worktree", "add"}
	if info.Branch == "" {
		args = append(args, "--detach", info.Path, opts.HeadSHA)
	} else {
		exists, err := h.BranchExists(ctx, info.Branch)
		if err != nil {
			return info, false, err
		}
		if exists {
			head, err := h.RunGit(ctx, "rev-parse", "refs/heads/"+info.Branch)
			if err != nil {
				return info, false, err
			}
			if strings.TrimSpace(head) != opts.HeadSHA {
				return info, false, Refuse(LandRefusalHeadMoved, "the local landing branch differs from the reviewed head")
			}
			args = append(args, info.Path, info.Branch)
		} else {
			args = append(args, "-b", info.Branch, info.Path, opts.HeadSHA)
		}
	}
	prepared := false
	defer func() {
		if !prepared {
			unlock()
			if err := h.RemoveLandingWorktree(context.WithoutCancel(ctx), h.SourceRoot, info.Path); err != nil {
				h.Logger.Warn("landing worktree left behind", "path", info.Path, "error", err)
			}
		}
	}()
	if err := hookproc.MarkWorkspaceSetupPending(h.Root, info.Path, h.AfterCreateHook); err != nil {
		return info, false, err
	}
	if err := h.AddWorktreeWithPrune(ctx, func() error {
		_, err := h.RunGit(ctx, args...)
		return err
	}); err != nil {
		return info, false, h.WorktreeCreationError(err)
	}
	if h.RecordOwnership != nil {
		if err := h.RecordOwnership(ctx, info.Path); err != nil {
			return info, false, err
		}
	}
	prepared = true
	return info, true, nil
}

func (h *Host) VerifyLandingWorktree(ctx context.Context, info model.Info, issue Issue, opts LandOptions) error {
	if err := h.ValidateCreatedWorktree(ctx, info.Path); err != nil {
		return Refuse(LandRefusalProtected, "the landing workspace is not owned by the authorized source")
	}
	if opts.Repository != "" && (h.RepositoryURL(ctx, h.SourceRoot) != opts.Repository || h.RepositoryURL(ctx, info.Path) != opts.Repository) {
		return Refuse(LandRefusalProtected, "the landing source differs from the reviewed repository")
	}
	if err := h.VerifyReviewTree(ctx, info); err != nil {
		return Refuse(LandRefusalHeadMoved, err.Error())
	}
	matches, _, err := h.WorkspaceOnExpectedBranch(ctx, info.Path, info.Branch)
	if err != nil {
		return err
	}
	if !matches {
		return Refuse(LandRefusalHeadMoved, "the landing workspace changed branches after preparation")
	}
	return nil
}

func (h *Host) LandChange(ctx context.Context, info model.Info, issue Issue, opts LandOptions) (LandResult, error) {
	if opts.Native {
		return h.landNativeChange(ctx, info, issue, opts)
	}
	normalized, err := h.NormalizeInfo(info)
	if err != nil {
		return LandResult{}, err
	}
	head := strings.TrimSpace(opts.HeadSHA)
	if head == "" {
		return LandResult{}, errors.New("landing requires the reviewed head")
	}
	method := strings.TrimSpace(opts.Method)
	if method == "" {
		method = "squash"
	}
	if method != "squash" && method != "merge" && method != "rebase" {
		return LandResult{}, fmt.Errorf("unsupported merge method %q", method)
	}
	release, err := h.AcquireSourceOperation(ctx)
	if err != nil {
		return LandResult{}, fmt.Errorf("wait for source repository operation: %w", err)
	}
	unlock := func() {
		if release != nil {
			release()
			release = nil
		}
	}
	defer unlock()
	if opts.Authorize != nil {
		if err := opts.Authorize(ctx); err != nil {
			return LandResult{}, err
		}
	}
	if err := h.VerifyLandingWorktree(ctx, normalized, issue, opts); err != nil {
		return LandResult{}, err
	}

	remote := strings.TrimSpace(opts.Remote)
	if remote == "" {
		remote = defaultGitRemote
	}
	target := strings.TrimSpace(opts.TargetBranch)
	if target == "" {
		if target, err = gitexec.RemoteDefaultBranch(ctx, normalized.Path, remote); err != nil {
			return LandResult{}, fmt.Errorf("resolve remote default branch: %w", err)
		}
	}
	localHead, err := runGitAt(ctx, normalized.Path, "rev-parse", "HEAD")
	if err != nil {
		return LandResult{}, fmt.Errorf("inspect worktree head: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(localHead), head) {
		if _, err := runGitAt(ctx, normalized.Path, "cat-file", "-e", head+"^{commit}"); err != nil {
			return LandResult{}, Refuse(LandRefusalMissingHead, "the reviewed head "+head+" is not in the runner's checkout; the run that produced it is gone")
		}
		return LandResult{}, Refuse(LandRefusalHeadMoved, "the worktree moved to "+strings.TrimSpace(localHead)+" after "+head+" was reviewed; review the current head")
	}
	targetRef := "refs/remotes/" + remote + "/" + target
	if _, err := runGitAt(ctx, normalized.Path, "fetch", remote, "+refs/heads/"+target+":"+targetRef); err != nil {
		return LandResult{}, fmt.Errorf("git fetch %s %s: %w", remote, target, err)
	}
	targetHead, err := runGitAt(ctx, normalized.Path, "rev-parse", targetRef)
	if err != nil {
		return LandResult{}, fmt.Errorf("inspect fetched base: %w", err)
	}
	targetHead = strings.TrimSpace(targetHead)
	if kept, ok := keptLanding(ctx, normalized.Path, head, targetRef); ok {
		return kept, nil
	}
	if delivered, err := deliveredLanding(ctx, normalized.Path, opts, targetHead, target, method); err != nil || delivered.MergeSHA != "" {
		return delivered, err
	}

	staging := filepath.Join(h.Root, "landing-"+normalized.Key)
	stagingCreated := false
	stagingBase := ""
	stagingExpectedHead := ""
	defer func() {
		cleanupCtx := context.WithoutCancel(ctx)
		unlock()
		if stagingCreated && stagingBase != "" {
			h.detachCleanStagingWorktree(cleanupCtx, staging, stagingBase, stagingExpectedHead)
		}
		if err := h.RemoveLandingWorktree(cleanupCtx, h.SourceRoot, staging); err != nil {
			h.Logger.Warn("landing worktree left behind", "path", staging, "error", err)
		}
	}()
	unlock()
	if err := h.RemoveLandingWorktree(context.WithoutCancel(ctx), h.SourceRoot, staging); err != nil {
		return LandResult{}, err
	}
	release, err = h.AcquireSourceOperation(ctx)
	if err != nil {
		return LandResult{}, fmt.Errorf("wait for source repository operation: %w", err)
	}
	if _, err := runGitAt(ctx, normalized.Path, "worktree", "add", "--detach", staging, targetHead); err != nil {
		return LandResult{}, fmt.Errorf("add landing worktree: %w", err)
	}
	stagingCreated = true
	stagingBase = targetHead
	stagingExpectedHead = targetHead
	if h.RecordOwnership != nil {
		if err := h.RecordOwnership(ctx, staging); err != nil {
			return LandResult{}, err
		}
	}

	mergeSHA, err := h.combine(ctx, staging, method, head, targetHead, opts.Message)
	if err == nil {
		stagingExpectedHead = mergeSHA
	}
	rebased := false
	var refusal *LandRefusal
	if errors.As(err, &refusal) && refusal.Kind == LandRefusalConflict {
		if _, err := runGitAt(ctx, normalized.Path, "fetch", remote, "+refs/heads/"+target+":"+targetRef); err != nil {
			return LandResult{}, fmt.Errorf("refresh conflicted landing base: %w", err)
		}
		currentBase, refreshErr := runGitAt(ctx, normalized.Path, "rev-parse", targetRef)
		if refreshErr != nil {
			return LandResult{}, refreshErr
		}
		targetHead = strings.TrimSpace(currentBase)
		if _, err := runGitAt(ctx, staging, "reset", "--hard", targetHead); err != nil {
			return LandResult{}, err
		}
		stagingBase = targetHead
		stagingExpectedHead = targetHead
		rebased = true
		mergeSHA, err = h.combine(ctx, staging, method, head, targetHead, opts.Message)
		if err == nil {
			stagingExpectedHead = mergeSHA
		}
	}
	if err != nil {
		return LandResult{Rebased: rebased}, err
	}
	var validation gate.CommandResult
	validationInfo := normalized
	validationInfo.Path = staging
	validation, err = h.validateLanding(ctx, validationInfo, issue, opts.ValidationCommand, mergeSHA, targetHead)
	if err != nil {
		return LandResult{Rebased: rebased, Gate: validation, BaseBefore: targetHead}, err
	}

	if opts.Authorize != nil {
		if err := opts.Authorize(ctx); err != nil {
			return LandResult{}, err
		}
	}
	pushArgs := []string{"push", "--force-with-lease=refs/heads/" + target + ":" + targetHead, remote, mergeSHA + ":refs/heads/" + target}
	if _, err := runGitAt(ctx, staging, pushArgs...); err != nil {
		if err := reconcileLandingPush(ctx, staging, remote, "", target, targetHead, mergeSHA, err); err != nil {
			return LandResult{Rebased: rebased, Gate: validation, BaseBefore: targetHead}, err
		}
	}

	result := LandResult{Gate: validation, MergeSHA: mergeSHA, BaseRef: target, BaseBefore: targetHead, Method: method, Rebased: rebased}
	if branch := normalized.PublishBranch(); opts.PushAttemptBranch && branch != "" {
		if _, err := runGitAt(ctx, normalized.Path, "push", remote, head+":refs/heads/"+branch); err == nil {
			result.AttemptBranchPushed = true
		} else if h.Logger != nil {
			h.Logger.Warn("landed head not published under its branch name", "branch", normalized.Branch, "error", err)
		}
	}
	return result, nil
}

func deliveredLanding(ctx context.Context, path string, opts LandOptions, base, target, method string) (result LandResult, resultErr error) {
	defer func() {
		var refusal *LandRefusal
		if errors.As(resultErr, &refusal) && refusal.Kind == LandRefusalNothing {
			refusal.BaseSHA, refusal.TargetBranch = base, target
		}
	}()
	merge := ""
	var incorporation *tracker.LandingIncorporation
	if _, err := runGitAt(ctx, path, "merge-base", "--is-ancestor", opts.HeadSHA, base); err == nil {
		merge = opts.HeadSHA
	} else {
		var command *gitexec.CommandError
		if !errors.As(err, &command) || command.ExitCode != 1 {
			return LandResult{}, fmt.Errorf("verify delivered head ancestry: %w", err)
		}
	}
	if merge == "" && opts.ChangeID != "" {
		pattern := "^Change Request " + regexp.QuoteMeta(opts.ChangeID) + ", round [0-9]+, head " + regexp.QuoteMeta(opts.HeadSHA) + "\\.$"
		output, err := runGitAt(ctx, path, "log", "-1", "--format=%H", "--extended-regexp", "--grep="+pattern, base, "--")
		if err != nil {
			return LandResult{}, fmt.Errorf("verify delivered Change trailer: %w", err)
		}
		merge = strings.TrimSpace(output)
	}
	if merge == "" {
		if !validLandingHead(opts.SourceBaseSHA) {
			return LandResult{}, nil
		}
		if _, err := runGitAt(ctx, path, "cat-file", "-e", opts.SourceBaseSHA+"^{commit}"); err != nil {
			return LandResult{}, nil
		}
		proof, err := incorporatedSourceDelta(ctx, path, opts.SourceBaseSHA, base, opts.HeadSHA)
		var refusal *LandRefusal
		if errors.Is(err, errSourceDeltaNotIncorporated) || errors.As(err, &refusal) && refusal.Kind == LandRefusalConflict {
			return LandResult{}, nil
		}
		if err != nil {
			return LandResult{}, err
		}
		merge = base
		incorporation = proof
	}
	return LandResult{Incorporation: incorporation, MergeSHA: merge, BaseRef: target, BaseBefore: base, Method: method}, nil
}

const noChangeAncestryDepth = "256"

func VerifyNoChangeBase(ctx context.Context, repository, target, reviewedBase string) (LandResult, error) {
	if repository == "" || target == "" || !validLandingHead(reviewedBase) {
		return LandResult{}, Refuse(LandRefusalMissingHead, "no-change verification requires the reviewed repository, branch and base")
	}
	base, exists, err := gitexec.RemoteBranchHead(ctx, "", repository, target)
	if err != nil {
		return LandResult{}, err
	}
	if !exists {
		return LandResult{}, Refuse(LandRefusalMissingHead, "the integration branch is unavailable")
	}
	if base == reviewedBase {
		return LandResult{BaseBefore: reviewedBase, BaseRef: target}, nil
	}
	ancestor, currentBase, err := remoteBranchContainsCommit(ctx, repository, target, reviewedBase)
	if err != nil {
		return LandResult{}, err
	}
	if !ancestor {
		return LandResult{}, &LandRefusal{Kind: LandRefusalBaseMoved, BaseSHA: currentBase, TargetBranch: target, Reason: "the no-change verification base advanced; verify acceptance on the current base"}
	}
	return LandResult{BaseBefore: reviewedBase, BaseRef: target}, nil
}

func remoteBranchContainsCommit(ctx context.Context, repository, target, reviewedBase string) (ancestor bool, currentBase string, err error) {
	scratch, err := changeSourceScratch()
	if err != nil {
		return false, "", err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratch)) }()
	if err := gitexec.InitScratch(ctx, scratch, "--bare"); err != nil {
		return false, "", fmt.Errorf("initialize no-change base check: %w", err)
	}
	if _, err := runGitAt(ctx, scratch, "remote", "add", defaultGitRemote, "--", repository); err != nil {
		return false, "", fmt.Errorf("configure no-change base remote: %w", err)
	}
	ref := "refs/heads/" + target
	if _, err := runGitAt(ctx, scratch, gitexec.RemoteArgs("fetch", "--no-tags", "--no-write-fetch-head", "--depth="+noChangeAncestryDepth, "--filter=tree:0", defaultGitRemote, ref+":"+ref)...); err != nil {
		return false, "", fmt.Errorf("fetch no-change base ancestry: %w", err)
	}
	headOut, err := runGitAt(ctx, scratch, "rev-parse", ref)
	if err != nil {
		return false, "", fmt.Errorf("resolve no-change base head: %w", err)
	}
	currentBase = strings.TrimSpace(headOut)
	if currentBase == reviewedBase {
		return true, currentBase, nil
	}
	commits, err := runGitAt(ctx, scratch, "rev-list", ref)
	if err != nil {
		return false, "", fmt.Errorf("list no-change base ancestry: %w", err)
	}
	for line := range strings.Lines(commits) {
		if strings.TrimSpace(line) == reviewedBase {
			return true, currentBase, nil
		}
	}
	return false, currentBase, nil
}

func (h *Host) VerifyIntegratedChange(ctx context.Context, info model.Info, issue Issue, opts LandOptions, sourceBase, integratedBase string) (LandResult, error) {
	normalized, err := h.NormalizeInfo(info)
	if err != nil {
		return LandResult{}, err
	}
	if opts.Repository == "" {
		return LandResult{}, Refuse(LandRefusalProtected, "integration requires the published repository identity")
	}
	if !validLandingHead(sourceBase) || !validLandingHead(opts.HeadSHA) || !validLandingHead(integratedBase) || sourceBase == opts.HeadSHA && !opts.NoChangeNeeded || opts.NoChangeNeeded && (sourceBase != opts.HeadSHA || sourceBase != integratedBase) {
		return LandResult{}, Refuse(LandRefusalNothing, "integration requires the published source delta and final base")
	}
	release, err := h.AcquireSourceOperation(ctx)
	if err != nil {
		return LandResult{}, err
	}
	defer release()
	if err := h.VerifyLandingWorktree(ctx, normalized, issue, opts); err != nil {
		return LandResult{}, err
	}
	head, err := runGitAt(ctx, normalized.Path, "rev-parse", "HEAD")
	if err != nil || strings.TrimSpace(head) != integratedBase {
		return LandResult{}, Refuse(LandRefusalHeadMoved, "the final checkpoint differs from the integration base")
	}
	remote := strings.TrimSpace(opts.Remote)
	if remote == "" {
		remote = defaultGitRemote
	}
	target := strings.TrimSpace(opts.TargetBranch)
	if target == "" {
		target, err = gitexec.RemoteDefaultBranch(ctx, normalized.Path, remote)
		if err != nil {
			return LandResult{}, err
		}
	}
	base, exists, err := gitexec.RemoteBranchHead(ctx, normalized.Path, remote, target)
	if err != nil {
		return LandResult{}, err
	}
	if !exists {
		return LandResult{}, Refuse(LandRefusalMissingHead, "the integration branch is unavailable")
	}
	if _, err := runGitAt(ctx, normalized.Path, "fetch", "--no-tags", "--no-write-fetch-head", remote, base); err != nil {
		return LandResult{}, err
	}
	if opts.NoChangeNeeded {
		if base != sourceBase {
			if _, err := runGitAt(ctx, normalized.Path, "merge-base", "--is-ancestor", sourceBase, base); err != nil {
				var command *gitexec.CommandError
				if errors.As(err, &command) && command.ExitCode == 1 {
					return LandResult{}, &LandRefusal{Kind: LandRefusalBaseMoved, BaseSHA: base, TargetBranch: target, Reason: "the no-change verification base advanced; verify acceptance on the current base"}
				}
				return LandResult{}, fmt.Errorf("verify no-change base ancestry: %w", err)
			}
		}
		return LandResult{BaseBefore: sourceBase, BaseRef: target}, nil
	}
	ancestries := [][2]string{{sourceBase, integratedBase}, {sourceBase, opts.HeadSHA}}
	if integratedBase != opts.HeadSHA {
		ancestries = append(ancestries, [2]string{integratedBase, base})
	}
	for _, ancestry := range ancestries {
		if _, err := runGitAt(ctx, normalized.Path, "merge-base", "--is-ancestor", ancestry[0], ancestry[1]); err != nil {
			return LandResult{}, Refuse(LandRefusalHeadMoved, "the published source and final base do not identify the integration branch")
		}
	}
	_, err = incorporatedSourceDelta(ctx, normalized.Path, sourceBase, base, opts.HeadSHA)
	if errors.Is(err, errSourceDeltaNotIncorporated) {
		return LandResult{}, Refuse(LandRefusalNothing, err.Error())
	}
	if err != nil {
		return LandResult{}, err
	}
	return LandResult{MergeSHA: base, BaseRef: target, BaseBefore: base, Method: opts.Method}, nil
}

func incorporatedSourceDelta(ctx context.Context, path, sourceBase, base, head string) (*tracker.LandingIncorporation, error) {
	delta, err := runGitAt(ctx, path, "diff", "--no-ext-diff", "--no-textconv", "--name-only", sourceBase, head)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(delta) == "" {
		return nil, Refuse(LandRefusalNothing, "the published source has no deliverable to verify")
	}
	merged, err := runGitAt(ctx, path, "merge-tree", "--write-tree", "--merge-base="+sourceBase, base, head)
	if err != nil {
		return nil, Refuse(LandRefusalConflict, "the published source delta is not proven incorporated on the current integration base")
	}
	tree, err := runGitAt(ctx, path, "rev-parse", base+"^{tree}")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(merged) != strings.TrimSpace(tree) {
		return nil, errSourceDeltaNotIncorporated
	}
	objects, err := captureIncorporationObjects(ctx, path, sourceBase, head, base)
	if err != nil {
		return nil, err
	}
	return &tracker.LandingIncorporation{Objects: objects, SourceBaseSHA: sourceBase, SourceHeadSHA: head, TargetHeadSHA: base, TargetTreeSHA: strings.TrimSpace(tree), MergeTreeSHA: strings.TrimSpace(merged)}, nil
}

func (h *Host) detachCleanStagingWorktree(ctx context.Context, staging, base, expectedHead string) {
	base = strings.TrimSpace(base)
	expectedHead = strings.TrimSpace(expectedHead)
	if base == "" || !validLandingHead(expectedHead) {
		return
	}
	if h.VerifyOwnedLandingWorktree != nil {
		if err := h.VerifyOwnedLandingWorktree(ctx, staging); err != nil {
			return
		}
	} else {
		registered, err := h.landingWorktreeRegistered(ctx, staging)
		if err != nil || !registered {
			return
		}
		if h.IsSourceWorktree != nil && !h.IsSourceWorktree(ctx, staging) {
			return
		}
		sourceCommonDir, err := gitCommonDir(ctx, h.SourceRoot)
		if err != nil {
			return
		}
		if _, err := matchingLandingAdminName(sourceCommonDir, staging); err != nil {
			return
		}
	}
	if _, err := runGitAt(ctx, staging, "symbolic-ref", "-q", "HEAD"); err == nil {
		return
	}
	currentHead, err := runGitAt(ctx, staging, "rev-parse", "--verify", "HEAD")
	if err != nil || !strings.EqualFold(strings.TrimSpace(currentHead), expectedHead) {
		return
	}
	status, err := runGitAt(ctx, staging, "status", "--porcelain")
	if err != nil || strings.TrimSpace(status) != "" {
		return
	}
	if _, err := runGitAt(ctx, staging, "checkout", "--no-overwrite-ignore", "--detach", base); err != nil {
		if h.Logger != nil {
			h.Logger.Warn("landing worktree detach reset failed", "path", staging, "error", err)
		}
		return
	}
	if _, err := runGitAt(ctx, staging, "clean", "-fdX"); err != nil && h.Logger != nil {
		h.Logger.Warn("landing worktree ignored file cleanup failed", "path", staging, "error", err)
	}
}

func (h *Host) RemoveLandingWorktree(ctx context.Context, workspacePath, staging string) error {
	if h.RemoveOwnedLandingWorktree != nil {
		return h.RemoveOwnedLandingWorktree(ctx, workspacePath, staging)
	}
	if err := h.Uses.CheckWorkspaceSetupRemoval(h.Root, staging); err != nil {
		return err
	}
	if err := h.Uses.Stop(ctx, staging); err != nil {
		return err
	}
	checkoutInfo, statErr := os.Lstat(staging)
	checkoutExists := statErr == nil
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	registered, err := h.landingWorktreeRegistered(ctx, staging)
	if err != nil {
		return err
	}
	if !registered {
		if checkoutExists {
			return fmt.Errorf("refusing to remove unregistered landing workspace: %s", staging)
		}
		if h.RemoveOwnershipRecord != nil {
			return h.RemoveOwnershipRecord(staging)
		}
		return nil
	}
	if h.IsGitWorkspace(ctx, staging) && !h.IsSourceWorktree(ctx, staging) {
		return fmt.Errorf("refusing to remove landing workspace not managed by source: %s", staging)
	}
	sourceCommonDir, err := gitCommonDir(ctx, h.SourceRoot)
	if err != nil {
		return err
	}
	adminName, err := matchingLandingAdminName(sourceCommonDir, staging)
	if err != nil {
		return err
	}
	if _, err := runGitAt(ctx, workspacePath, "worktree", "remove", "--force", staging); err != nil {
		if h.Logger != nil {
			h.Logger.Warn("landing worktree not removed by git", "path", staging, "error", err)
		}
		if _, verifyErr := verifyMatchingLandingAdminDir(sourceCommonDir, adminName, staging); verifyErr != nil {
			return errors.Join(err, verifyErr)
		}
		if checkoutExists {
			currentInfo, curStatErr := os.Lstat(staging)
			if curStatErr == nil {
				if !os.SameFile(checkoutInfo, currentInfo) {
					return errors.Join(err, fmt.Errorf("refusing to remove replaced landing workspace: %s", staging))
				}
				currentAdmin, adminErr := matchingLandingAdminName(sourceCommonDir, staging)
				if adminErr != nil || currentAdmin != adminName {
					return errors.Join(err, fmt.Errorf("refusing to remove landing workspace with changed git identity: %s", staging))
				}
				if cleanupErr := h.RemoveWorkspacePath(h.Root, staging); cleanupErr != nil {
					return errors.Join(err, cleanupErr)
				}
			} else if !errors.Is(curStatErr, os.ErrNotExist) {
				return errors.Join(err, curStatErr)
			}
		}
		if regErr := removeMatchingLandingAdminDir(sourceCommonDir, adminName, staging); regErr != nil {
			return errors.Join(err, regErr)
		}
	}
	registered, err = h.landingWorktreeRegistered(ctx, staging)
	if err != nil {
		return err
	}
	if registered {
		return fmt.Errorf("landing worktree registration remains: %s", staging)
	}
	if currentInfo, curStatErr := os.Lstat(staging); curStatErr == nil {
		if !checkoutExists || !os.SameFile(checkoutInfo, currentInfo) {
			return fmt.Errorf("refusing to remove replaced landing workspace: %s", staging)
		}
		if err := h.RemoveWorkspacePath(h.Root, staging); err != nil {
			return err
		}
	} else if !errors.Is(curStatErr, os.ErrNotExist) {
		return curStatErr
	}
	if h.RemoveOwnershipRecord != nil {
		return h.RemoveOwnershipRecord(staging)
	}
	return nil
}

func matchingLandingAdminName(sourceCommonDir, staging string) (string, error) {
	gitFile := filepath.Join(filepath.Clean(staging), ".git")
	info, err := os.Lstat(gitFile)
	if err != nil {
		return "", fmt.Errorf("inspect landing .git: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("landing .git is not a linked worktree file: %s", staging)
	}
	data, err := os.ReadFile(gitFile)
	if err != nil {
		return "", fmt.Errorf("read landing .git: %w", err)
	}
	raw, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
	if !ok || strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("landing .git has invalid gitdir pointer: %s", staging)
	}
	target := strings.TrimSpace(raw)
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Clean(staging), target)
	}
	worktreesDir := filepath.Join(filepath.Clean(sourceCommonDir), "worktrees")
	if resolved, err := filepath.EvalSymlinks(worktreesDir); err == nil {
		worktreesDir = resolved
	}
	targetDir := filepath.Dir(filepath.Clean(target))
	if resolved, err := filepath.EvalSymlinks(targetDir); err == nil {
		targetDir = resolved
	}
	if filepath.Clean(targetDir) != filepath.Clean(worktreesDir) {
		return "", fmt.Errorf("landing .git does not belong to source worktrees: %s", staging)
	}
	adminName := filepath.Base(filepath.Clean(target))
	if adminName == "" || adminName == "." || adminName == ".." {
		return "", fmt.Errorf("landing .git has invalid admin name: %s", staging)
	}
	return adminName, nil
}

func verifyMatchingLandingAdminDirInRoot(adminRoot *os.Root, adminName, staging string) (bool, error) {
	if _, err := adminRoot.Lstat(adminName); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("inspect landing worktree registration %s: %w", adminName, err)
	}
	if _, lockErr := adminRoot.Lstat(filepath.Join(adminName, "locked")); lockErr == nil {
		return true, fmt.Errorf("landing worktree registration %s is locked", adminName)
	} else if !errors.Is(lockErr, os.ErrNotExist) {
		return true, fmt.Errorf("inspect landing worktree lock %s: %w", adminName, lockErr)
	}
	gitdirBytes, err := adminRoot.ReadFile(filepath.Join(adminName, "gitdir"))
	if err != nil {
		return true, fmt.Errorf("read landing worktree registration %s gitdir: %w", adminName, err)
	}
	recorded := filepath.Clean(strings.TrimSpace(string(gitdirBytes)))
	want := filepath.Join(filepath.Clean(staging), ".git")
	if resolved, err := filepath.EvalSymlinks(filepath.Dir(recorded)); err == nil {
		recorded = filepath.Join(resolved, filepath.Base(recorded))
	}
	if resolved, err := filepath.EvalSymlinks(filepath.Dir(want)); err == nil {
		want = filepath.Join(resolved, filepath.Base(want))
	}
	if filepath.Clean(recorded) != filepath.Clean(want) {
		return true, fmt.Errorf("landing worktree registration %s does not match %s", adminName, staging)
	}
	return true, nil
}

func verifyMatchingLandingAdminDir(sourceCommonDir, adminName, staging string) (exists bool, returnErr error) {
	worktreesDir := filepath.Join(filepath.Clean(sourceCommonDir), "worktrees")
	adminRoot, err := os.OpenRoot(worktreesDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open worktrees admin dir: %w", err)
	}
	defer func() {
		returnErr = errors.Join(returnErr, adminRoot.Close())
	}()
	return verifyMatchingLandingAdminDirInRoot(adminRoot, adminName, staging)
}

func removeMatchingLandingAdminDir(sourceCommonDir, adminName, staging string) (returnErr error) {
	worktreesDir := filepath.Join(filepath.Clean(sourceCommonDir), "worktrees")
	adminRoot, err := os.OpenRoot(worktreesDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open worktrees admin dir: %w", err)
	}
	defer func() {
		returnErr = errors.Join(returnErr, adminRoot.Close())
	}()
	exists, err := verifyMatchingLandingAdminDirInRoot(adminRoot, adminName, staging)
	if err != nil || !exists {
		return err
	}
	return adminRoot.RemoveAll(adminName)
}

func (h *Host) landingWorktreeRegistered(ctx context.Context, path string) (bool, error) {
	output, err := h.RunGit(ctx, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return false, err
	}
	for _, entry := range strings.Split(output, "\x00\x00") {
		found, locked := false, false
		for _, field := range strings.Split(entry, "\x00") {
			if listed, ok := strings.CutPrefix(field, "worktree "); ok && filepath.Clean(listed) == filepath.Clean(path) {
				found = true
			}
			locked = locked || field == "locked" || strings.HasPrefix(field, "locked ")
		}
		if found {
			if locked {
				return true, fmt.Errorf("landing worktree is locked: %s", path)
			}
			return true, nil
		}
	}
	return false, nil
}

// combine produces the commit the base branch advances to: a squash commit,
// a merge commit, or the head's commits replayed onto the base. It runs in
// the detached landing worktree, so a conflict leaves the source and the
// attempt worktree untouched.
func (h *Host) combine(ctx context.Context, staging, method, head, targetHead, message string) (string, error) {
	if strings.TrimSpace(message) == "" {
		message = "Land " + head
	}
	switch method {
	case "squash":
		if _, err := runGitAt(ctx, staging, "merge", "--squash", head); err != nil {
			return "", abandon(Refuse(LandRefusalConflict, "squashing "+head+" onto the base conflicts: "+commandErrorOutput(err)), gitErr(ctx, staging, "reset", "--merge"))
		}
		status, err := runGitAt(ctx, staging, "status", "--porcelain")
		if err != nil {
			return "", fmt.Errorf("inspect squash result: %w", err)
		}
		if strings.TrimSpace(status) == "" {
			return "", Refuse(LandRefusalNothing, "the base branch already contains everything in "+head)
		}
		if _, err := h.RunCommit(ctx, staging, nil, "commit", "--no-verify", "-m", message); err != nil {
			return "", fmt.Errorf("commit squash: %w", err)
		}
	case "merge":
		if strings.TrimSpace(mustOutput(runGitAt(ctx, staging, "merge-base", "--is-ancestor", head, targetHead))) == "ancestor" {
			return "", Refuse(LandRefusalNothing, "the base branch already contains "+head)
		}
		if _, err := h.RunCommit(ctx, staging, nil, "merge", "--no-ff", "--no-verify", "-m", message, head); err != nil {
			return "", abandon(Refuse(LandRefusalConflict, "merging "+head+" into the base conflicts: "+commandErrorOutput(err)), gitErr(ctx, staging, "merge", "--abort"))
		}
	case "rebase":
		mergeBase, err := runGitAt(ctx, staging, "merge-base", targetHead, head)
		if err != nil {
			return "", fmt.Errorf("inspect merge base: %w", err)
		}
		if strings.TrimSpace(mergeBase) == head {
			return "", Refuse(LandRefusalNothing, "the base branch already contains "+head)
		}
		if _, err := h.RunCommit(ctx, staging, nil, "cherry-pick", strings.TrimSpace(mergeBase)+".."+head); err != nil {
			return "", abandon(Refuse(LandRefusalConflict, "replaying "+head+" onto the base conflicts: "+commandErrorOutput(err)), gitErr(ctx, staging, "cherry-pick", "--abort"))
		}
	}
	sha, err := runGitAt(ctx, staging, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("inspect landed commit: %w", err)
	}
	return strings.TrimSpace(sha), nil
}

// abandon returns the refusal for a combine that conflicted, joined with any
// failure of the abort that put the staging worktree back; the staging
// worktree is removed afterwards either way.
func abandon(refusal error, abortErr error) error {
	if abortErr != nil {
		return errors.Join(refusal, fmt.Errorf("abort after conflict: %w", abortErr))
	}
	return refusal
}

// gitErr runs a git command for its outcome alone.
func gitErr(ctx context.Context, dir string, args ...string) error {
	_, err := runGitAt(ctx, dir, args...)
	return err
}

// mustOutput folds git's ancestor check into a word: "ancestor" when the
// command succeeded, "" for exit 1 (not an ancestor) or any failure.
func mustOutput(_ string, err error) string {
	if err == nil {
		return "ancestor"
	}
	return ""
}

func reconcileLandingPush(ctx context.Context, path, remote, destination, target, base, intended string, pushErr error) error {
	classified := classifyLandingPush(pushErr, target)
	var refusal *LandRefusal
	if ctx.Err() != nil || errors.Is(classified, forgeavailability.ErrUnavailable) ||
		errors.As(classified, &refusal) && refusal.Kind != LandRefusalChecksPending {
		return classified
	}
	var head string
	var err error
	if destination != "" {
		head, _, err = gitexec.PublicationBranchHead(ctx, destination, target)
	} else {
		head, _, err = gitexec.RemoteBranchHead(ctx, path, remote, target)
	}
	switch {
	case err != nil:
		return errors.Join(classified, fmt.Errorf("recheck destination after refused push: %w", err))
	case head == intended:
		return nil
	case head != "" && head != base:
		return errors.Join(&LandRefusal{Kind: LandRefusalBaseMoved, BaseSHA: head, TargetBranch: target, Reason: "the destination changed during the push"}, classified)
	default:
		return classified
	}
}

func classifyLandingPush(err error, target string) error {
	detail := strings.TrimSpace(commandErrorOutput(err))
	output := strings.ToLower(detail)
	reason := "the base branch " + target + " refused the push: " + detail
	refuse := func(kind string) error {
		return fmt.Errorf("%w: %w", &LandRefusal{Kind: kind, TargetBranch: target, Reason: reason}, err)
	}
	switch {
	case strings.Contains(output, "required status check"):
		if strings.Contains(output, "failed") && (strings.Contains(output, "check failed") || strings.Contains(output, "checks failed") || strings.Contains(output, "is failing")) {
			return refuse(LandRefusalChecksFailed)
		}
		return refuse(LandRefusalChecksPending)
	case strings.Contains(output, "changes must be made through a pull request"),
		strings.Contains(output, "changes must be made via a pull request"),
		strings.Contains(output, "direct pushes are prohibited"):
		return refuse(LandRefusalProtected)
	case strings.Contains(output, "fetch first"),
		strings.Contains(output, "non-fast-forward"),
		strings.Contains(output, "stale info"),
		strings.Contains(output, "cannot lock ref"),
		strings.Contains(output, "failed to update ref"):
		return refuse(LandRefusalBaseMoved)
	case strings.Contains(output, "permission denied"),
		strings.Contains(output, "authentication failed"),
		strings.Contains(output, "not allowed to push"),
		strings.Contains(output, "write access to repository not granted"):
		return fmt.Errorf("%w: git push %s: %w", forgeavailability.ErrUnavailable, target, err)
	case strings.Contains(output, "hook declined"), strings.Contains(output, "gh006"),
		strings.Contains(output, "gh013"), strings.Contains(output, "protected branch"),
		strings.Contains(output, "remote rejected"):
		return refuse(LandRefusalHook)
	}
	return fmt.Errorf("git push %s: %w", target, err)
}

// A landing that reached the base branch but whose report to the hub failed
// is kept beside the attempt worktree's git metadata, so the next landing
// run for the same head reports it instead of finding "nothing to land" and
// sending a landed change back to review. The record is the LandResult plus
// the head it landed; it is read only when that head is asked for again and
// its merge commit is still on the base branch.
const landingRecordFile = "detent-landing.json"

type landingRecord struct {
	HeadSHA string     `json:"head_sha"`
	Result  LandResult `json:"result"`
}

func landingRecordPath(ctx context.Context, workspacePath string) (string, error) {
	if IsLandingWorkspacePath(workspacePath) {
		dir, err := gitCommonDir(ctx, workspacePath)
		if err != nil {
			return "", err
		}
		digest := sha256.Sum256([]byte(filepath.Clean(workspacePath)))
		return filepath.Join(dir, fmt.Sprintf("detent-landing-%x.json", digest)), nil
	}
	dir, err := runGitAt(ctx, workspacePath, "rev-parse", "--git-dir")
	if err != nil {
		return "", err
	}
	dir = strings.TrimSpace(dir)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(workspacePath, dir)
	}
	return filepath.Join(dir, landingRecordFile), nil
}

func IsLandingWorkspacePath(path string) bool {
	head := filepath.Dir(path)
	parent := filepath.Dir(head)
	return validLandingHead(filepath.Base(head)) && filepath.Base(parent) == "landing" && filepath.Base(filepath.Dir(parent)) == ".detent"
}

func PreserveLandingRecord(ctx context.Context, path string) error {
	if !IsLandingWorkspacePath(path) {
		return nil
	}
	exists, _, err := workpath.PathExists(path)
	if err != nil || !exists {
		return err
	}
	dir, err := runGitAt(ctx, path, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	legacy := filepath.Join(strings.TrimSpace(dir), landingRecordFile)
	_, err = os.Stat(legacy)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	destination, err := landingRecordPath(ctx, path)
	if err != nil {
		return err
	}
	return os.Rename(legacy, destination)
}

// RecordLanding keeps a landing that reached the base branch, for a report
// that could not be delivered yet.
func RecordLanding(ctx context.Context, info model.Info, head string, result LandResult) error {
	path, err := landingRecordPath(ctx, info.Path)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(landingRecord{HeadSHA: head, Result: result})
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o600)
}

// ForgetLanding removes a kept landing once the hub has it.
func ForgetLanding(ctx context.Context, info model.Info) error {
	path, err := landingRecordPath(ctx, info.Path)
	if err != nil {
		return err
	}
	err = os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// keptLanding returns the kept landing for head when its merge commit is
// still reachable from the fetched base; otherwise nothing, and a stale
// record is forgotten.
func keptLanding(ctx context.Context, workspacePath, head, targetRef string) (LandResult, bool) {
	if err := PreserveLandingRecord(ctx, workspacePath); err != nil {
		return LandResult{}, false
	}
	path, err := landingRecordPath(ctx, workspacePath)
	if err != nil {
		return LandResult{}, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return LandResult{}, false
	}
	var record landingRecord
	if err := json.Unmarshal(raw, &record); err != nil || !strings.EqualFold(record.HeadSHA, head) || record.Result.MergeSHA == "" {
		return LandResult{}, forgetStale(path)
	}
	if _, err := runGitAt(ctx, workspacePath, "merge-base", "--is-ancestor", record.Result.MergeSHA, targetRef); err != nil {
		return LandResult{}, forgetStale(path)
	}
	return record.Result, true
}

// forgetStale removes a kept landing that no longer applies and reports
// that nothing was kept; a record that cannot be removed is still ignored.
func forgetStale(path string) bool {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false
	}
	return false
}

func (h *Host) validateLanding(ctx context.Context, info model.Info, _ Issue, command, head, base string) (gate.CommandResult, error) {
	if strings.TrimSpace(command) == "" {
		return gate.CommandResult{}, nil
	}
	result, err := h.RunReviewCommand(ctx, info, head, command)
	if err != nil {
		if result.Command != "" && ctx.Err() == nil {
			current, headErr := runGitAt(ctx, info.Path, "rev-parse", "HEAD")
			if headErr != nil {
				return result, errors.Join(err, headErr)
			}
			if strings.TrimSpace(current) != head {
				return result, Refuse(LandRefusalHeadMoved, "validation changed the reviewed landing head")
			}
			if treeErr := h.VerifyReviewTree(ctx, info); treeErr != nil {
				return result, Refuse(LandRefusalHeadMoved, "validation left source changes: "+treeErr.Error())
			}
		}
		return result, err
	}
	if result.ExitCode != 0 {
		reproduction, baseErr := h.RunBaseCommand(ctx, info, head, base, command)
		h.AttributeCommandFailure(&result, base, reproduction, baseErr)
		return result, h.NewValidationError(h.ValidationStageLanding, result, fmt.Errorf("exit status %d", result.ExitCode))
	}
	return result, nil
}
