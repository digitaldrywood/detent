package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/progresscheck"
	"github.com/digitaldrywood/detent/internal/runner/phaserecovery"
	"github.com/digitaldrywood/detent/internal/runner/runworkspace"
	"github.com/digitaldrywood/detent/internal/runtimeoutput"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workpad"
	"github.com/digitaldrywood/detent/internal/workspace"
)

var errNativeLandingSetup = errors.New("native landing setup is unavailable")

type RoundVerdictExecution interface {
	LatestRoundVerdict(context.Context) (*progresscheck.RoundVerdict, error)
	RecordRoundVerdict(context.Context, progresscheck.RoundInput) error
}

func (r *Runner) decideRound(ctx context.Context, req RunRequest, backend workspace.Backend, info workspace.Info, issue workspace.Issue, phase, feedback string, result RunResult, runErr error, canReimplement bool, retry func(error) error) (progresscheck.RoundAssessment, error) {
	if !req.phaseReceipts {
		return progresscheck.RoundAssessment{}, nil
	}
	execution, ok := req.Execution.(RoundVerdictExecution)
	if !ok {
		return progresscheck.RoundAssessment{}, errors.New("round verdict owner is unavailable")
	}
	authority, ok := req.Execution.(PhaseReceiptExecution)
	if !ok {
		return progresscheck.RoundAssessment{}, errors.New("phase receipt authority is unavailable")
	}
	roundCtx, roundCancel := context.WithTimeout(ctx, progresscheck.MaxRoundDuration)
	defer roundCancel()
	if retry == nil && runworkspace.NormalizeRunMode(req.Mode) == RunModeImplement {
		workflow, _, _, _ := r.runtimeSnapshot()
		retry = r.roundRetry(roundCtx, req, phase, nil, &progresscheck.RoundDeadlines{}, roundRetryDelay(workflow.Config.Agent.MaxRetryBackoffMS))
	}
	return progresscheck.RunRound(roundCtx, retry, authority.VerifyPhaseAuthority, execution.RecordRoundVerdict, func(ctx context.Context) (progresscheck.RoundAssessment, progresscheck.RoundInput, error) {
		return r.assessRound(ctx, execution, req, backend, info, issue, phase, feedback, result, runErr, canReimplement)
	})
}

func roundRetryDelay(maxBackoffMS int) func(int) time.Duration {
	ceiling := durationFromMillis(maxBackoffMS)
	if ceiling <= 0 {
		ceiling = defaultSupervisorMaxRetryBackoff
	}
	return func(attempt int) time.Duration {
		return JitteredFailureRetryDelay(failureRetryDelay(attempt, defaultSupervisorFailureRetryBaseDelay, ceiling))
	}
}

func (r *Runner) roundRetry(ctx context.Context, req RunRequest, phase string, timeout *sessiontimeout.Error, deadlines *progresscheck.RoundDeadlines, retryDelay func(int) time.Duration) func(error) error {
	return func(err error) error {
		r.logWorkerEventLevel(slog.LevelWarn, req.Issue, "worker_round_judge_instance_failure", "phase", phase, "provider_timeout", timeout, "error", err)
		if StopProviderSupervision(req.Execution, err) || cooperativeStopError(err) || errors.Is(err, ErrExecutionAuthorityUnavailable) || errors.Is(err, ErrWorkerProcessReap) {
			return err
		}
		return deadlines.Wait(ctx, retryDelay)
	}
}

func (r *Runner) waitForSourceCorrection(ctx context.Context, req RunRequest, deadlines *progresscheck.RoundDeadlines, assessment progresscheck.RoundAssessment, retryDelay func(int) time.Duration) error {
	if assessment.Action != progresscheck.RoundContinue || assessment.NextPhase != RunModeImplement {
		return errors.New("round did not authorize a source correction")
	}
	if err := deadlines.WaitForSource(ctx, assessment.SourceTree, retryDelay); err != nil {
		return err
	}
	authority, ok := req.Execution.(PhaseReceiptExecution)
	if !ok {
		return errors.New("phase receipt authority is unavailable")
	}
	return authority.VerifyPhaseAuthority(ctx)
}

func (r *Runner) assessRound(ctx context.Context, execution RoundVerdictExecution, req RunRequest, backend workspace.Backend, info workspace.Info, issue workspace.Issue, phase, feedback string, result RunResult, runErr error, canReimplement bool) (progresscheck.RoundAssessment, progresscheck.RoundInput, error) {
	source, ok := backend.(interface {
		ItemPhaseHead(context.Context, workspace.Info, workspace.Issue) (string, string, error)
	})
	if !ok {
		return progresscheck.RoundAssessment{}, progresscheck.RoundInput{}, errors.New("round verdict requires a Git source")
	}
	head, tree, err := source.ItemPhaseHead(ctx, info, issue)
	if err != nil {
		return progresscheck.RoundAssessment{}, progresscheck.RoundInput{}, err
	}
	previous, err := execution.LatestRoundVerdict(ctx)
	if err != nil {
		return progresscheck.RoundAssessment{}, progresscheck.RoundInput{}, fmt.Errorf("read prior round verdict: %w", err)
	}
	workflow, runtime, _, _ := r.runtimeSnapshot()
	var checklist *tracker.ExecutionChecklist
	if owner, ok := req.Execution.(interface {
		ExecutionChecklist(context.Context) (*tracker.ExecutionChecklist, error)
	}); ok && req.phaseReceipts {
		checklist, err = owner.ExecutionChecklist(ctx)
		if err != nil {
			r.logWorkerEventLevel(slog.LevelWarn, req.Issue, "worker_round_checklist_unavailable", "error", err)
		}
		if err != nil || checklist != nil && checklist.Revision != progresscheck.ChecklistRevision(req.Issue.Description, workflow.Config.Policy.ID) {
			checklist = nil
		}
	}
	fallback := progresscheck.RoundAssessment{Action: progresscheck.RoundContinue, NextPhase: "implement"}
	completion := "none"
	var criteria []gate.CriterionEvidence
	var findings string
	hasChangeFailure := false
	staleNoChange := false
	if change := result.NativeChange; change != nil {
		staleNoChange = change.NoChange != nil && change.VersionCode == workspace.LandRefusalBaseMoved
		hasChangeFailure = change.Error != "" || change.VersionError != "" || change.ImplementationReviewError != ""
		if change.VersionError != "" && findings == "" {
			findings = change.VersionError
		}
		if change.SecurityAudit != nil {
			phase = "security_audit"
			findings = change.SecurityAudit.Run.Summary
		}
		if review := change.ImplementationReview; review != nil {
			phase = "implementation_review"
			findings = review.Summary
			criteria = review.CriteriaEvidence
		}
		if validation := change.Validator; validation != nil {
			phase = "acceptance"
			findings = validation.Summary
			criteria = validation.CriteriaEvidence
		}
		if runErr == nil && feedback == "" && completedSourceDisposition(result.FinalMessage) {
			switch {
			case change.NoChangeAccepted(workflow.Config.Gate) && change.NoChange.VerifiedSHA == head:
				phase, completion = "acceptance", "independently verified no-change evidence on the current base"
				fallback = progresscheck.RoundAssessment{Action: progresscheck.RoundDone}
			case change.Changed && change.Reviewed && change.HeadSHA == head:
				fallback.NextPhase = "merge"
			}
		}
	}
	if landing := result.NativeLanding; landing != nil {
		phase = "merge"
		findings = landing.Refusal
		if landing.Landed && runErr == nil && landing.HeadSHA == head {
			completion = "verified landing on the current source"
			fallback = progresscheck.RoundAssessment{Action: progresscheck.RoundDone}
		} else if !landing.RequiresRework() {
			fallback.NextPhase = "merge"
		}
	}
	providerBoundary := progresscheck.ProviderRoundOutcome(runErr, ErrTurnDurationExceeded, ErrSessionDurationExceeded, "")
	signature := ""
	failure := nativeTerminalFailure(runErr, r.now(), result.TurnStartRefused)
	if failure != nil {
		if failure.Stage == "validation" {
			phase = "project_gate"
		}
		if providerBoundary != "" {
			signature = policy.Digest([]byte(phase + "\n" + providerBoundary))
		} else {
			signature = policy.Digest([]byte(strings.Join([]string{phase, failure.ErrorClass, failure.Error}, "\n")))
		}
		if findings == "" {
			findings = failure.Error
		}
	} else if staleNoChange {
		phase = "acceptance"
		signature = policy.Digest([]byte("no-change acceptance\n" + workspace.LandRefusalBaseMoved))
	} else if feedback != "" {
		signature = policy.Digest([]byte(phase + "\n" + findings))
	}
	implementMode := runworkspace.NormalizeRunMode(req.Mode) == RunModeImplement
	if runErr == nil && failure == nil && result.terminalFailure == nil && !hasChangeFailure &&
		result.NativeLanding == nil && implementMode && phase == "implement" && feedback == "" {
		if signal, ok := phaserecovery.CompletionSignalFromMessage(result.FinalMessage); ok && signal.Invalid == nil && signal.Status == "blocked" && strings.TrimSpace(signal.HumanAction) != "" {
			human, _ := runtimeoutput.Diagnostic(signal.HumanAction, 1024)
			fallback = progresscheck.RoundAssessment{Action: progresscheck.RoundHumanAction, HumanAction: human}
		}
	}
	if providerBoundary != "" {
		findings = strings.TrimSpace(findings + "\nProvider round outcome: " + providerBoundary)
		fallback = progresscheck.RoundAssessment{Action: progresscheck.RoundContinue, NextPhase: phase}
	}
	sessionExpired := errors.Is(runErr, ErrSessionDurationExceeded)
	canAskHuman := (runErr == nil || sessionExpired) &&
		result.terminalFailure == nil && !hasChangeFailure &&
		result.NativeLanding == nil && implementMode &&
		phase == "implement" && (feedback == "" || sessionExpired) &&
		fallback.Action != progresscheck.RoundDone
	role := runtime.effectiveRunRole(RunModeImplement)
	selectorCtx := runworkspace.SelectorContext(req.SelectorContext, workflow)
	selection, agent, backendConfig, err := runtime.selectBackendForRole(req.Issue, selectorCtx, role)
	if err == nil && backendConfig.Kind == config.AgentBackendAntigravity {
		if routineSel, routineAgent, routineCfg, routineErr := runtime.selectBackendForRole(req.Issue, selectorCtx, RoleRoutine); routineErr == nil && routineCfg.Kind != config.AgentBackendAntigravity {
			role, selection, agent, backendConfig = RoleRoutine, routineSel, routineAgent, routineCfg
		}
	}
	if err != nil {
		return progresscheck.RoundAssessment{}, progresscheck.RoundInput{}, err
	}
	modelProvider, serviceTier, effort := agentTurnIdentityOptions(backendConfig)
	request := AgentTurnRequest{Model: effectiveModel("", selection.Model, runtime.defaultModelForRole(role)), ModelProvider: modelProvider, ServiceTier: serviceTier, ReasoningEffort: effort, MaxDuration: progresscheck.MaxDuration}
	generate := r.textGenerator(agent, request, req.Execution, backendConfig.Kind, progresscheck.MaxOutputBytes, "Assess the recorded round evidence. Do not call tools or read files.")
	var discussion strings.Builder
	for _, comment := range slices.Backward(req.Execution.Recovery().Discussion) {
		humanAuthor := comment.Actor.Kind == "human" && comment.Actor.PrincipalID != ""
		humanEditor := comment.EditedBy != nil && comment.EditedBy.Kind == "human" && comment.EditedBy.PrincipalID != ""
		if comment.Deleted || !humanAuthor && !humanEditor {
			continue
		}
		note, _ := runtimeoutput.Diagnostic(comment.Body, 2<<10)
		if note != "" {
			discussion.WriteString(note)
			discussion.WriteString("\n\n")
		}
		if discussion.Len() >= 8<<10 {
			break
		}
	}
	attemptHistory := formatAttemptHistory(req.Execution.Recovery().Attempts)
	if key, ids := progresscheck.RepeatedSetupRefusals(req.Execution.Recovery().Attempts, head); len(ids) >= 2 {
		attemptHistory = fmt.Sprintf("Repeated fenced pre-start or review-setup refusal (%s) across %d distinct attempts (%s).\n%s", key, len(ids), strings.Join(ids, ", "), attemptHistory)
	}
	if staleNoChange {
		findings += "\nThis round lost base freshness after no-change verification. A different base SHA or tree does not show progress when the same freshness refusal recurs. Use prior verdicts and attempt history to distinguish an isolated race from repeated non-convergence."
	}
	if previous != nil && signature != "" &&
		(previous.FailureSignature == signature || slices.Contains(previous.RecentFailures, signature)) {
		if staleNoChange {
			if previous.PolicyID == workflow.Config.Policy.ID {
				attemptHistory = "Repeated no-change base freshness refusal.\n" + attemptHistory
			}
		} else if tree != "" && previous.TreeSHA == tree {
			attemptHistory = fmt.Sprintf("Repeated failure signature detected on unchanged source tree %s. Choose continue for transient provider/transport outages, or blocked if the failure is stuck/non-converging.\n%s", tree, attemptHistory)
		}
	}
	return progresscheck.AssessRound(ctx, progresscheck.RoundEvidence{
		Phase: phase, Head: head, Tree: tree, Signature: signature,
		Issue: req.Issue.Description, Findings: findings, Feedback: feedback, Completion: completion,
		HumanDiscussion: discussion.String(), AttemptHistory: attemptHistory, Criteria: criteria, Previous: previous, Checklist: checklist, ProviderBoundary: providerBoundary, ProviderError: runErr,
	}, fallback, canReimplement, canAskHuman, generate)
}

func formatAttemptHistory(attempts []tracker.NativeAttempt) string {
	var history strings.Builder
	const maxEntries = 10
	count := 0
	seen := make(map[string]bool, len(attempts))
	for _, attempt := range slices.Backward(attempts) {
		if count >= maxEntries || history.Len() >= 8<<10 {
			break
		}
		if attempt.AttemptID != "" {
			if seen[attempt.AttemptID] {
				continue
			}
			seen[attempt.AttemptID] = true
		}
		line := fmt.Sprintf("- attempt=%s status=%s outcome=%s", attempt.AttemptID, attempt.Status, attempt.Outcome)
		if attempt.MachineID != "" {
			line += fmt.Sprintf(" machine=%s", attempt.MachineID)
		}
		if attempt.Checkpoint != nil && attempt.Checkpoint.TreeSHA != "" {
			line += fmt.Sprintf(" head=%s tree=%s", attempt.Checkpoint.HeadSHA, attempt.Checkpoint.TreeSHA)
		} else if attempt.Finalization != nil && attempt.Finalization.HeadSHA != "" {
			line += fmt.Sprintf(" head=%s", attempt.Finalization.HeadSHA)
		}
		if attempt.TerminalFailure != nil && (attempt.TerminalFailure.Stage != "" || attempt.TerminalFailure.Error != "") {
			detail, _ := runtimeoutput.Diagnostic(attempt.TerminalFailure.Error, 256)
			line += fmt.Sprintf(" failure_stage=%s failure_class=%s error=%q", attempt.TerminalFailure.Stage, attempt.TerminalFailure.ErrorClass, detail)
		}
		if final := attempt.Finalization; final != nil && final.NoChange != nil && final.VersionCode == workspace.LandRefusalBaseMoved {
			line += " no-change acceptance refused because the integration base moved"
		}
		history.WriteString(line)
		history.WriteByte('\n')
		count++
	}
	return history.String()
}

func applyRoundHumanAction(result *RunResult, v progresscheck.RoundAssessment) {
	switch v.Action {
	case progresscheck.RoundHumanAction:
		result.FinalMessage = workpad.BlockedDetail(result.FinalMessage, v.HumanAction)
	case progresscheck.RoundBlocked:
		result.FinalMessage = workpad.BlockedDetail(result.FinalMessage, v.Reason)
	}
}
