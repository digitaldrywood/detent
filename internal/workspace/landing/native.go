package landing

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/gitdiff"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/internal/model"
)

func (h *Host) landNativeChange(ctx context.Context, info model.Info, issue Issue, opts LandOptions) (LandResult, error) {
	info, err := h.NormalizeInfo(info)
	if err != nil {
		return LandResult{}, err
	}
	remote := opts.Remote
	if remote == "" {
		remote = defaultGitRemote
	}
	destination := ""
	if opts.PublicationRepository != "" || opts.Repository != "" {
		destination, err = landingPublicationRepository(ctx, info.Path, remote, opts)
		if err != nil {
			return LandResult{}, err
		}
	}
	target := opts.TargetBranch
	if target == "" {
		if destination != "" {
			target, err = gitexec.PublicationDefaultBranch(ctx, destination)
		} else {
			target, err = gitexec.RemoteDefaultBranch(ctx, info.Path, remote)
		}
		if err != nil {
			return LandResult{}, err
		}
	}
	method := opts.Method
	if method == "" {
		method = "squash"
	}
	if method != "squash" && method != "merge" && method != "rebase" {
		return LandResult{}, fmt.Errorf("unsupported merge method %q", method)
	}
	baseRef := "refs/remotes/" + remote + "/" + target
	staging := filepath.Join(h.Root, "landing-"+info.Key)
	if err := h.RemoveLandingWorktree(ctx, h.SourceRoot, staging); err != nil {
		return LandResult{}, err
	}
	release, err := h.AcquireSourceOperation(ctx)
	if err != nil {
		return LandResult{}, err
	}
	unlock := func() {
		if release != nil {
			release()
			release = nil
		}
	}
	defer unlock()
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
	var rejectedBase string
	var rejectedPush error
	const maxPushRaceRetries = 4
	pushRaceRetries := 0
	for {
		if _, err := runGitAt(ctx, info.Path, "fetch", remote, "+refs/heads/"+target+":"+baseRef); err != nil {
			return LandResult{}, err
		}
		base, err := runGitAt(ctx, info.Path, "rev-parse", baseRef)
		if err != nil {
			return LandResult{}, err
		}
		base = strings.TrimSpace(base)
		if rejectedPush != nil && base == rejectedBase {
			return LandResult{}, rejectedPush
		}
		if opts.Authorize != nil {
			if err := opts.Authorize(ctx); err != nil {
				return LandResult{}, err
			}
		}
		if err := h.VerifyLandingWorktree(ctx, info, issue, opts); err != nil {
			return LandResult{}, err
		}
		if kept, ok := keptLanding(ctx, info.Path, opts.HeadSHA, baseRef); ok && (!opts.SecurityAuditRequired || kept.SecurityAudit != nil) {
			return kept, nil
		}
		head, err := runGitAt(ctx, info.Path, "rev-parse", "HEAD")
		if err != nil || strings.TrimSpace(head) != opts.HeadSHA {
			return LandResult{}, errors.Join(err, Refuse(LandRefusalHeadMoved, "the worktree no longer identifies the reviewed head"))
		}
		if err := verifyLandingValidation(ctx, info.Path, opts); err != nil {
			return LandResult{}, err
		}
		delivered, err := deliveredLanding(ctx, info.Path, opts, base, target, method)
		if err != nil {
			return LandResult{}, err
		}
		if delivered.MergeSHA != "" {
			if opts.SecurityAuditRequired {
				delivered.BaseBefore = opts.SourceBaseSHA
				auditHead := delivered.MergeSHA
				if delivered.Incorporation != nil {
					auditHead = delivered.Incorporation.SourceHeadSHA
				}
				unlock()
				delivered.SecurityAudit, err = h.auditDeliveredLanding(ctx, info, delivered.BaseBefore, auditHead, opts)
				if err != nil {
					delivered.MergeSHA = ""
					return delivered, err
				}
			}
			return delivered, RecordLanding(ctx, info, opts.HeadSHA, delivered)
		}
		if rejectedPush == nil {
			_, err = runGitAt(ctx, info.Path, "worktree", "add", "--detach", staging, base)
			if err == nil {
				stagingCreated = true
				stagingBase = base
				stagingExpectedHead = base
				if h.RecordOwnership != nil {
					err = h.RecordOwnership(ctx, staging)
				}
			}
		} else {
			_, err = runGitAt(ctx, staging, "reset", "--hard", base)
			if err == nil {
				stagingBase = base
				stagingExpectedHead = base
			}
		}
		if err != nil {
			return LandResult{}, err
		}
		result, err := h.integrateNativeChange(ctx, info, issue, opts, staging, base, target, method, &stagingExpectedHead)
		if err != nil {
			return result, err
		}
		if opts.Authorize != nil {
			if err := opts.Authorize(ctx); err != nil {
				result.MergeSHA = ""
				return result, err
			}
		}
		lease := "--force-with-lease=refs/heads/" + target + ":" + base
		refspec := result.MergeSHA + ":refs/heads/" + target
		if destination != "" {
			err = gitexec.PushPublication(ctx, staging, destination, refspec, lease)
		} else {
			_, err = runGitAt(ctx, staging, "push", lease, remote, refspec)
		}
		if err != nil {
			err = reconcileLandingPush(ctx, staging, remote, destination, target, base, result.MergeSHA, err)
		}
		if err == nil {
			return result, RecordLanding(ctx, info, opts.HeadSHA, result)
		}
		pushErr := err
		var moved *LandRefusal
		if pushRaceRetries < maxPushRaceRetries && errors.As(pushErr, &moved) && moved.Kind == LandRefusalBaseMoved {
			rejectedBase, rejectedPush = base, pushErr
			pushRaceRetries++
			continue
		}
		result.MergeSHA = ""
		return result, pushErr
	}
}

func (h *Host) integrateNativeChange(ctx context.Context, info model.Info, issue Issue, opts LandOptions, staging, base, target, method string, expectedHead *string) (LandResult, error) {
	integrationStarted := time.Now()
	merged, err := h.combine(ctx, staging, method, opts.HeadSHA, base, opts.Message)
	if err == nil && expectedHead != nil {
		*expectedHead = merged
	}
	result := LandResult{BaseBefore: base, BaseRef: target, Method: method, Path: "clean_push"}
	if receipt := opts.Validation; receipt != nil && opts.ValidationCommand != "" {
		result.Pipeline = append(result.Pipeline, receipt.Reused("landing_validation", time.Now().UTC()).PipelineTiming("landing_validation"))
	}
	if method == "rebase" {
		outcome := "clean"
		if err != nil {
			outcome = "conflict"
		}
		result.Pipeline = append(result.Pipeline, gate.Interval("rebase", integrationStarted, time.Now(), outcome))
	}
	var conflict *LandRefusal
	if errors.As(err, &conflict) && conflict.Kind == LandRefusalConflict {
		rebaseStarted := time.Now()
		merged, err = h.rebaseLanding(ctx, staging, opts.HeadSHA, base, opts.Message, expectedHead)
		outcome := "clean"
		if err != nil {
			outcome = "conflict"
			result.Path = ""
		} else {
			result.Path = "rebase_short_validation"
		}
		result.Pipeline = append(result.Pipeline, gate.Interval("rebase", rebaseStarted, time.Now(), outcome))
		result.Rebased = true
	}
	if method == "rebase" && err == nil {
		result.Rebased, result.Path = true, "rebase_short_validation"
	}
	if result.Rebased && err == nil {
		trivial, trivialErr := isTrivialLandingRebase(ctx, staging, opts.HeadSHA, merged)
		if trivialErr == nil && trivial {
			result.Path = "rebase_push"
		} else {
			info.Path = staging
			result.Gate, err = h.validateLanding(ctx, info, issue, opts.ValidationCommand, merged, base)
			if !result.Gate.StartedAt.IsZero() {
				result.Gate.TimingStage = "landing_validation"
				result.Pipeline = append(result.Pipeline, result.Gate.PipelineTiming("landing_validation"))
			}
		}
	}
	if err == nil && opts.SecurityAuditRequired {
		result.SecurityAudit, err = h.auditIntegratedLanding(ctx, staging, base, merged, opts)
	}
	if err == nil {
		result.MergeSHA = merged
	}
	return result, err
}

func verifyLandingValidation(ctx context.Context, path string, options LandOptions) error {
	if options.ValidationCommand == "" {
		return nil
	}
	receipt := options.Validation
	if !ValidationCoversHead(receipt, options.ValidationCommand, options.HeadSHA) {
		return Refuse(LandRefusalHeadMoved, "the reviewed head has no successful validation receipt for the approved command")
	}
	tree, err := runGitAt(ctx, path, "rev-parse", options.HeadSHA+"^{tree}")
	if err != nil {
		return err
	}
	if receipt.TreeSHA != strings.TrimSpace(tree) {
		return Refuse(LandRefusalHeadMoved, "the validation receipt does not cover the reviewed tree")
	}
	return nil
}

func ValidationCoversHead(receipt *gate.CommandResult, command, head string) bool {
	return receipt != nil && receipt.Command == command && receipt.HeadSHA == head && receipt.ExitCode == 0 && receipt.DurationNS > 0
}

func (h *Host) rebaseLanding(ctx context.Context, path, head, base, message string, expectedHead *string) (string, error) {
	fork, err := runGitAt(ctx, path, "merge-base", head, base)
	if err != nil {
		return "", err
	}
	if _, err := runGitAt(ctx, path, "checkout", "--detach", head); err != nil {
		return "", err
	}
	if expectedHead != nil {
		*expectedHead = head
	}
	if _, err := h.RunCommit(ctx, path, nil, "rebase", "--onto", base, strings.TrimSpace(fork)); err != nil {
		files, filesErr := runGitAt(ctx, path, "diff", "--name-only", "--diff-filter=U", "-z")
		refusal := &LandRefusal{Kind: LandRefusalConflict, Reason: "rebasing the reviewed head conflicts: " + commandErrorOutput(err), ConflictFiles: nonemptyLandingPaths(files)}
		return "", abandon(refusal, errors.Join(filesErr, gitErr(ctx, path, "rebase", "--abort")))
	}
	rebased, err := runGitAt(ctx, path, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	if expectedHead != nil {
		*expectedHead = strings.TrimSpace(rebased)
	}
	if _, err := runGitAt(ctx, path, "reset", "--hard", base); err != nil {
		return "", err
	}
	if expectedHead != nil {
		*expectedHead = base
	}
	merged, err := h.combine(ctx, path, "squash", strings.TrimSpace(rebased), base, message)
	if err == nil && expectedHead != nil {
		*expectedHead = merged
	}
	return merged, err
}

func isTrivialLandingRebase(ctx context.Context, path, head, merged string) (bool, error) {
	headTree, err := runGitAt(ctx, path, "rev-parse", head+"^{tree}")
	if err != nil {
		return false, err
	}
	mergedTree, err := runGitAt(ctx, path, "rev-parse", merged+"^{tree}")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(headTree) == strings.TrimSpace(mergedTree), nil
}

func nonemptyLandingPaths(value string) []string {
	paths := []string{}
	for _, path := range strings.Split(value, "\x00") {
		if path != "" {
			paths = append(paths, path)
		}
	}
	return paths
}

func (h *Host) auditDeliveredLanding(ctx context.Context, info model.Info, base, head string, opts LandOptions) (*tracker.SecurityAuditReview, error) {
	if !validLandingHead(base) || base == head {
		return nil, errors.New("landing security audit requires the reviewed source base")
	}
	path := filepath.Join(h.Root, "landing-audit-"+info.Key)
	if err := h.RemoveLandingWorktree(ctx, h.SourceRoot, path); err != nil {
		return nil, err
	}
	release, err := h.AcquireSourceOperation(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := runGitAt(ctx, info.Path, "worktree", "add", "--detach", path, head); err != nil {
		release()
		return nil, err
	}
	if h.RecordOwnership != nil {
		if err := h.RecordOwnership(ctx, path); err != nil {
			release()
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			if removeErr := h.RemoveLandingWorktree(cleanup, h.SourceRoot, path); removeErr != nil {
				h.Logger.Warn("landing audit worktree left behind", "path", path, "error", removeErr)
			}
			return nil, err
		}
	}
	release()
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := h.RemoveLandingWorktree(cleanup, h.SourceRoot, path); err != nil {
			h.Logger.Warn("landing audit worktree left behind", "path", path, "error", err)
		}
	}()
	return h.auditIntegratedLanding(ctx, path, base, head, opts)
}

func (h *Host) auditIntegratedLanding(ctx context.Context, path, base, head string, opts LandOptions) (*tracker.SecurityAuditReview, error) {
	if opts.SecurityAudit == nil {
		return nil, errors.New("landing security audit producer is unavailable")
	}
	if _, err := runGitAt(ctx, path, "diff", "--quiet", head, "--"); err != nil {
		return nil, fmt.Errorf("landing security audit requires the integrated source tree: %w", err)
	}
	diff, err := gitdiff.FileDiffsFrom(ctx, path, base, tracker.MaxChangeDiffBytes)
	if err != nil {
		return nil, err
	}
	if diff.Truncated {
		return nil, errors.New("landing security audit diff exceeds the source capture limit")
	}
	for _, file := range diff.Files {
		if file.Patch == "" {
			return nil, errors.New("landing security audit source patch is incomplete")
		}
	}
	if diff.BaseSHA != base || diff.HeadSHA != head {
		return nil, errors.New("landing security audit diff differs from the integrated change")
	}
	diff.WorkspacePath = path
	audit, err := opts.SecurityAudit(ctx, diff)
	if err != nil {
		return nil, err
	}
	if audit == nil {
		return nil, errors.New("landing security audit evidence is unavailable")
	}
	run := audit.Run
	evaluation := securityaudit.Evaluate(run, nil, securityaudit.Key{ProjectID: run.ProjectID, Repository: opts.Repository, PRNumber: run.PRNumber, BaseSHA: base, HeadSHA: head}, "", []string{"none"})
	if !evaluation.Allowed {
		return nil, errors.New("landing security audit evidence differs from the integrated change")
	}
	if audit.Verdict != "pass" {
		return audit, h.NewValidationError(h.ValidationStageLanding, gate.CommandResult{}, fmt.Errorf("security audit requires %s", audit.Verdict))
	}
	return audit, nil
}
