package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runner/agentselect"
	"github.com/digitaldrywood/detent/internal/runner/runworkspace"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

const autoPassSecurityAuditSummary = "No security-relevant source files changed"

func (execution SecurityAuditExecution) auditRun(snapshot securityaudit.Snapshot) securityaudit.Run {
	run := securityaudit.Run{
		Verification:       execution.Verification,
		Checks:             snapshot.Checks,
		ID:                 execution.SessionID,
		InvocationID:       execution.InvocationID,
		ProjectID:          snapshot.ProjectID,
		IssueID:            snapshot.IssueID,
		Identifier:         snapshot.Identifier,
		IssueURL:           snapshot.IssueURL,
		Repository:         snapshot.Repository,
		PRNumber:           snapshot.PRNumber,
		BaseSHA:            snapshot.BaseSHA,
		HeadSHA:            snapshot.HeadSHA,
		ReviewerVersion:    securityaudit.ReviewerVersion,
		ReviewerDigest:     securityaudit.ReviewerDigest(),
		AuthenticationMode: execution.AuthenticationMode,
		WorkerPID:          execution.WorkerProcess.PID,
		WorkerPGID:         execution.WorkerProcess.GroupID,
		WorkerStartedAt:    execution.WorkerProcess.StartedAt,
		ProviderThreadID:   execution.ProviderThreadID,
		ProviderSessionID:  execution.ProviderSessionID,
		ExitStatus:         securityaudit.ExitStatusSuccess,
		OutputDigest:       securityaudit.OutputDigest(execution.Output),
		OutputBytes:        len(execution.Output),
		Verdict:            execution.Result.Verdict,
		Summary:            execution.Result.Summary,
		Findings:           execution.Result.Findings,
		Attempt:            1,
		StartedAt:          execution.StartedAt,
		CompletedAt:        execution.CompletedAt,
		RecordedAt:         execution.CompletedAt,
	}
	securityaudit.NormalizeAttribution(&run)
	return run
}

func (r *Runner) auditNativeChange(ctx context.Context, req RunRequest) (approved bool, err error) {
	approved, _, _, publish, cleanup, err := r.evaluateNativeSecurityAudit(ctx, ctx, req, false)
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil {
		return false, err
	}
	if publish != nil {
		if err := publish(ctx); err != nil {
			return false, err
		}
	}
	return approved, nil
}

func (r *Runner) evaluateNativeSecurityAudit(ctx, publishCtx context.Context, req RunRequest, deferPublish bool) (approved bool, version *tracker.ChangeVersion, auditReview *tracker.SecurityAuditReview, publish func(context.Context) error, cleanup func(), err error) {
	defer func() {
		if err != nil {
			if isSiblingEvaluationCanceled(ctx, err) {
				err = errSiblingEvaluationCanceled
				return
			}
			err = fmt.Errorf("%w: security audit: %w", ErrValidatorInfrastructure, failedStep("security_audit", err))
		}
	}()

	workflow, runtime, _, _ := r.runtimeSnapshot()
	cfg := gateSecurityAuditConfig(workflow.Config)
	if !cfg.Enabled {
		return true, nil, nil, nil, nil, nil
	}
	execution, ok := req.Execution.(NativeSecurityAuditExecution)
	if !ok {
		return false, nil, nil, nil, nil, errors.New("native security audit producer is unavailable")
	}
	if err := r.observeRuntimePhase(ctx, req.Execution, req.WorkAttemptID, req.Generation, "security_audit", r.now()); errors.Is(err, ErrExecutionAuthorityUnavailable) {
		return false, nil, nil, nil, nil, err
	} else if err != nil && r.logger != nil {
		r.logger.Warn("native runtime observation unavailable", "issue_id", req.Issue.ID, "error", err)
	}
	input, err := execution.SecurityAuditVersion(ctx)
	if err != nil || input.Version == nil {
		return err == nil, nil, nil, nil, nil, err
	}
	selection, _, backendConfig, routeErr := agentselect.SelectBackendForRole(runtime.backendSet(), req.Issue, runworkspace.SelectorContext(req.SelectorContext, workflow), RoleSecurityAudit)
	if routeErr != nil {
		return false, nil, nil, nil, nil, routeErr
	}
	expectedModel := agentselect.EffectiveModel("", selection.Model, agentselect.DefaultModelForSelection(runtime.router, RoleSecurityAudit, selection))
	selectionIssue := req.Issue
	selectionIssue.Description = ""
	if configured := agentselect.ConfiguredSelection(agentselect.ConfiguredRequest{Issue: selectionIssue, BaseModel: expectedModel, Role: RoleSecurityAudit, Config: workflow.Config, BackendConfig: backendConfig}); configured.Err == nil && configured.Model != "" {
		expectedModel = configured.Model
	}
	if input.Diff == nil || input.Version.BaseSHA != input.Diff.BaseSHA || input.Version.HeadSHA != input.Diff.HeadSHA || input.Version.Repository != input.Diff.Repository {
		return false, nil, nil, nil, nil, errors.New("security audit diff differs from the immutable version")
	}
	binding, err := validationStepBinding(req.Execution, input, "security_audit")
	if err != nil {
		return false, nil, nil, nil, nil, err
	}
	previous, err := r.loadStep(ctx, req.Execution, binding)
	if err != nil {
		return false, nil, nil, nil, nil, failedStep("security_audit", err)
	}
	publishAudit := func(review tracker.SecurityAuditReview, observeFinalizing bool) func(context.Context) error {
		return func(pubCtx context.Context) error {
			if observeFinalizing {
				if err := r.observeFinalizingPhase(pubCtx, req); err != nil {
					return fmt.Errorf("%w: security audit: %w", ErrValidatorInfrastructure, failedStep("security_audit", failedStep("security_audit_publication", err)))
				}
			}
			if err := execution.RecordSecurityAudit(pubCtx, review); err != nil {
				return fmt.Errorf("%w: security audit: %w", ErrValidatorInfrastructure, failedStep("security_audit", failedStep("security_audit_publication", err)))
			}
			return nil
		}
	}
	requireObserved := agentselect.HasExplicitStageSelection(workflow.Config.EffectiveModelSelection(), RoleSecurityAudit)
	if previous.Step != "" && previous.SecurityAudit != nil && agentselect.VerifyStageExecutionIdentity(RoleSecurityAudit, selection.BackendID, backendConfig.Kind, expectedModel, previous.SecurityAudit.Identity, requireObserved) == nil {
		copied := *previous.SecurityAudit
		return previous.SecurityAudit.Verdict == "pass", input.Version, &copied, publishAudit(copied, true), nil, nil
	}
	filteredPatch := securityaudit.FilterAuditableDiff(input.Diff.Patch)
	filteredDiff := *input.Diff
	filteredDiff.Patch = filteredPatch
	snapshot, err := connector.SecurityAuditSnapshot(string(req.Execution.Recovery().Issue.ProjectID), noChangeReviewIssue(req.Issue, input.NoChange), filteredDiff)
	if err != nil {
		return false, nil, nil, nil, nil, err
	}
	if input.Diff.Patch != "" && filteredPatch == "" {
		review, err := r.autoPassSecurityAudit(ctx, req, snapshot, input.Version.ID, input.Diff.Digest, false)
		if err != nil {
			return false, nil, nil, nil, nil, err
		}
		binding.CompletedAt, binding.SecurityAudit = review.Run.CompletedAt, &review
		if err := r.recordStep(publishCtx, req.Execution, binding); err != nil {
			return false, nil, nil, nil, nil, err
		}
		return true, input.Version, &review, publishAudit(review, false), nil, nil
	}

	commands := make([]gate.CommandResult, 0, len(input.Commands)+1)
	if input.Version.Validation != nil {
		commands = append(commands, *input.Version.Validation)
	}
	commands = append(commands, input.Commands...)
	latest := make(map[string]int, len(commands))
	for i, command := range commands {
		latest[command.Command] = i
	}
	for i, command := range commands {
		if latest[command.Command] != i || command.ExitCode == 0 || command.BaseReproduction == nil {
			continue
		}
		snapshot.Checks = append(snapshot.Checks, securityaudit.CheckComparison{Head: gate.CommandObservation(command), Base: *command.BaseReproduction})
	}
	var publisher ValidationEvidenceExecution
	if evidence, ok := req.Execution.(ValidationEvidenceExecution); ok {
		publisher = evidence
	}
	var workspacePath string
	if req.retainedReview != nil && strings.TrimSpace(req.retainedReview.info.Path) != "" {
		if heads, ok := req.retainedReview.backend.(workspace.HeadProvider); ok {
			if head, headErr := heads.Head(ctx, req.retainedReview.info, req.retainedReview.issue); headErr == nil && strings.TrimSpace(head) == input.Version.HeadSHA {
				workspacePath = strings.TrimSpace(req.retainedReview.info.Path)
			}
		}
	}
	var (
		retainedWorkspace string
		retainedExec      SecurityAuditExecution
		removeOnce        sync.Once
		keepForDiagnostic bool
	)
	auditReq := SecurityAuditRequest{
		usageExecution:  req.Execution,
		workAttemptID:   req.WorkAttemptID,
		generation:      req.Generation,
		Issue:           req.Issue,
		Snapshot:        snapshot,
		WorkspacePath:   workspacePath,
		StartedAt:       r.now(),
		SelectorContext: req.SelectorContext,
		OnUsageUpdate:   req.OnUsageUpdate,
		evidence:        publisher,
	}
	if deferPublish {
		auditReq.retainWorkspaceOnSuccess = func(dir string) {
			retainedWorkspace = dir
		}
	}
	auditReq.complete = func(_ context.Context, audit SecurityAuditExecution) error {
		if err := agentselect.VerifyStageExecutionIdentity(RoleSecurityAudit, selection.BackendID, backendConfig.Kind, expectedModel, audit.RuntimeIdentity, requireObserved); err != nil {
			return err
		}
		run := audit.auditRun(snapshot)
		review := tracker.SecurityAuditReview{VersionID: input.Version.ID, Identity: audit.RuntimeIdentity, SessionID: audit.SessionID, DiffDigest: input.Diff.Digest, Run: run}
		dispositions, err := r.nativeAuditDispositions(publishCtx, run.ID)
		if err != nil {
			return err
		}
		evaluation := securityaudit.Evaluate(run, dispositions, securityaudit.Key{ProjectID: snapshot.ProjectID, Repository: run.Repository, PRNumber: run.PRNumber, BaseSHA: input.Version.BaseSHA, HeadSHA: input.Version.HeadSHA}, securityaudit.ServiceIdentity(snapshot.ProjectID), cfg.BlockOn)
		if !evaluation.Allowed && evaluation.Reason != securityaudit.ReasonUnresolvedFindings {
			return fmt.Errorf("security audit evidence is incomplete: %s", evaluation.Diagnostic())
		}
		review.Verdict = "pass"
		if !evaluation.Allowed {
			review.Verdict = "rework"
		}
		binding.CompletedAt, binding.SecurityAudit = r.now(), &review
		if err := r.observeFinalizingPhase(publishCtx, req); err != nil {
			return err
		}
		if err := r.recordStep(publishCtx, req.Execution, binding); err != nil {
			return err
		}
		if !deferPublish {
			if err := r.observeFinalizingPhase(publishCtx, req); err != nil {
				return failedStep("security_audit_publication", err)
			}
			if err := execution.RecordSecurityAudit(publishCtx, review); err != nil {
				return failedStep("security_audit_publication", err)
			}
		}
		approved = evaluation.Allowed
		copied := review
		auditReview = &copied
		retainedExec = audit
		return nil
	}
	_, err = r.Audit(ctx, auditReq)
	if err == nil && deferPublish && auditReview != nil {
		copied := *auditReview
		cleanup = func() {
			removeOnce.Do(func() {
				if keepForDiagnostic || retainedWorkspace == "" {
					return
				}
				if err := os.RemoveAll(retainedWorkspace); err != nil && r.logger != nil {
					r.logger.Warn("remove security audit workspace failed", "error", err)
				}
			})
		}
		publish = func(pubCtx context.Context) error {
			defer cleanup()
			var pubErr error
			if phaseErr := r.observeFinalizingPhase(pubCtx, req); phaseErr != nil {
				pubErr = failedStep("security_audit_publication", phaseErr)
			} else if recErr := execution.RecordSecurityAudit(pubCtx, copied); recErr != nil {
				pubErr = failedStep("security_audit_publication", recErr)
			}
			if pubErr != nil {
				if retainedWorkspace != "" {
					if diagErr := r.publishSecurityAuditDiagnostic(pubCtx, auditReq, retainedExec, retainedWorkspace, pubErr); diagErr != nil {
						keepForDiagnostic = true
						pubErr = errors.Join(pubErr, fmt.Errorf("security audit diagnostics retained at %s: %w", retainedWorkspace, diagErr))
					}
				}
				return fmt.Errorf("%w: security audit: %w", ErrValidatorInfrastructure, failedStep("security_audit", pubErr))
			}
			return nil
		}
	}
	return approved, input.Version, auditReview, publish, cleanup, err
}

func (r *Runner) auditNativeLanding(ctx context.Context, req RunRequest, target NativeLandingTarget, files workspace.FileDiffs) (review *tracker.SecurityAuditReview, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("%w: landing security audit: %w", ErrValidatorInfrastructure, failedStep("security_audit", err))
		}
	}()
	execution, ok := req.Execution.(NativeSecurityAuditExecution)
	if !ok {
		return nil, errors.New("native landing security audit producer is unavailable")
	}
	workflow, _, _, _ := r.runtimeSnapshot()
	cfg := gateSecurityAuditConfig(workflow.Config)
	raw, err := json.Marshal(files.Files)
	if err != nil {
		return nil, err
	}
	diff := connector.ValidationDiff{Repository: target.Repository, BaseSHA: files.BaseSHA, HeadSHA: files.HeadSHA, Digest: policy.Digest(raw)}
	var patch strings.Builder
	for _, file := range files.Files {
		diff.Files = append(diff.Files, file.Path)
		patch.WriteString(file.Patch)
	}
	originalPatch := patch.String()
	filteredPatch := securityaudit.FilterAuditableDiff(originalPatch)
	diff.Patch = filteredPatch
	issue := req.Issue
	issue.PullRequest = nil
	snapshot, err := connector.SecurityAuditSnapshot(string(req.Execution.Recovery().Issue.ProjectID), issue, diff)
	if err != nil {
		return nil, err
	}
	snapshot.DiffTruncated = snapshot.DiffTruncated || files.Truncated
	if !files.Truncated && originalPatch != "" && filteredPatch == "" {
		result, err := r.autoPassSecurityAudit(ctx, req, snapshot, target.VersionID, diff.Digest, true)
		if err != nil {
			return nil, err
		}
		if err := execution.RecordSecurityAudit(ctx, result); err != nil {
			return nil, err
		}
		return &result, nil
	}

	var publisher ValidationEvidenceExecution
	if evidence, ok := req.Execution.(ValidationEvidenceExecution); ok {
		publisher = evidence
	}
	_, err = r.Audit(ctx, SecurityAuditRequest{landing: true, usageExecution: req.Execution, workAttemptID: req.WorkAttemptID, generation: req.Generation, Issue: issue, Snapshot: snapshot, WorkspacePath: strings.TrimSpace(files.WorkspacePath), StartedAt: r.now(), SelectorContext: req.SelectorContext, OnUsageUpdate: req.OnUsageUpdate, evidence: publisher,
		complete: func(ctx context.Context, audit SecurityAuditExecution) error {
			if err := agentselect.VerifyStageExecutionIdentity(RoleSecurityAudit, "", "", "", audit.RuntimeIdentity, agentselect.HasExplicitStageSelection(workflow.Config.EffectiveModelSelection(), RoleSecurityAudit)); err != nil {
				return err
			}
			run := audit.auditRun(snapshot)
			dispositions, err := r.nativeAuditDispositions(ctx, run.ID)
			if err != nil {
				return err
			}
			evaluation := securityaudit.Evaluate(run, dispositions, securityaudit.Key{ProjectID: snapshot.ProjectID, Repository: target.Repository, BaseSHA: files.BaseSHA, HeadSHA: files.HeadSHA}, securityaudit.ServiceIdentity(snapshot.ProjectID), cfg.BlockOn)
			if !evaluation.Allowed && evaluation.Reason != securityaudit.ReasonUnresolvedFindings {
				return fmt.Errorf("landing security audit evidence is incomplete: %s", evaluation.Diagnostic())
			}
			result := &tracker.SecurityAuditReview{VersionID: target.VersionID, Landing: true, Identity: audit.RuntimeIdentity, SessionID: audit.SessionID, DiffDigest: diff.Digest, Run: run, Verdict: "pass"}
			if !evaluation.Allowed {
				result.Verdict = "rework"
			}
			if err := r.observeFinalizingPhase(ctx, req); err != nil {
				return err
			}
			if err := execution.RecordSecurityAudit(ctx, *result); err != nil {
				return err
			}
			if evaluation.Allowed {
				if err := r.observeRuntimePhase(ctx, req.Execution, req.WorkAttemptID, req.Generation, "merging", r.now()); errors.Is(err, ErrExecutionAuthorityUnavailable) {
					return err
				} else if err != nil && r.logger != nil {
					r.logger.Warn("native runtime observation unavailable", "issue_id", req.Issue.ID, "error", err)
				}
			}
			review = result
			return nil
		}})
	return review, err
}

func (r *Runner) autoPassSecurityAudit(ctx context.Context, req RunRequest, snapshot securityaudit.Snapshot, versionID, diffDigest string, landing bool) (tracker.SecurityAuditReview, error) {
	now := r.now().UTC()
	identity := agentidentity.Identity{Role: RoleSecurityAudit}
	sessionID, sessionStarted, err := r.startSession(ctx, RunRequest{Issue: req.Issue, WorkAttemptID: req.WorkAttemptID, StartedAt: now, SelectorContext: req.SelectorContext}, now, identity, store.AgentResumeState{}, "", "")
	if err != nil {
		return tracker.SecurityAuditReview{}, err
	}
	runResult := RunResult{FinalState: FinalStateCompleted, RuntimeIdentity: identity}
	if err := r.finishSession(context.WithoutCancel(ctx), sessionID, sessionStarted, 0, req.Issue, now, now, runResult, "", "", 0, AgentTurnResult{}, 0); err != nil {
		return tracker.SecurityAuditReview{}, err
	}
	output, err := json.Marshal(securityaudit.Result{
		Verdict:  securityaudit.VerdictPass,
		Summary:  autoPassSecurityAuditSummary,
		Findings: []securityaudit.Finding{},
	})
	if err != nil {
		return tracker.SecurityAuditReview{}, err
	}
	run := securityaudit.Run{
		ID:                 sessionID,
		InvocationID:       uuid.NewString(),
		ProjectID:          snapshot.ProjectID,
		IssueID:            snapshot.IssueID,
		Identifier:         snapshot.Identifier,
		IssueURL:           snapshot.IssueURL,
		Repository:         snapshot.Repository,
		PRNumber:           snapshot.PRNumber,
		BaseSHA:            snapshot.BaseSHA,
		HeadSHA:            snapshot.HeadSHA,
		ReviewerVersion:    securityaudit.ReviewerVersion,
		ReviewerDigest:     securityaudit.ReviewerDigest(),
		AuthenticationMode: securityaudit.AuthenticationNotRun,
		ExitStatus:         securityaudit.ExitStatusSuccess,
		OutputDigest:       securityaudit.OutputDigest(string(output)),
		OutputBytes:        len(output),
		Verdict:            securityaudit.VerdictPass,
		Summary:            autoPassSecurityAuditSummary,
		Findings:           nil,
		Attempt:            1,
		StartedAt:          now,
		CompletedAt:        now,
		RecordedAt:         now,
	}
	securityaudit.NormalizeAttribution(&run)
	return tracker.SecurityAuditReview{
		VersionID:  versionID,
		Landing:    landing,
		Identity:   identity,
		SessionID:  sessionID,
		DiffDigest: diffDigest,
		Run:        run,
		Verdict:    "pass",
	}, nil
}

func (r *Runner) nativeAuditDispositions(ctx context.Context, id int64) ([]securityaudit.Disposition, error) {
	owner, ok := r.store.(interface {
		ListSecurityAuditDispositions(context.Context, int64) ([]securityaudit.Disposition, error)
	})
	if !ok || id < 1 {
		return nil, nil
	}
	value, err := owner.ListSecurityAuditDispositions(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("read Hub audit dispositions: %w", err)
	}
	return value, nil
}
