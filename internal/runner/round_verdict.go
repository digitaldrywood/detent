package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/progresscheck"
	"github.com/digitaldrywood/detent/internal/runner/phaserecovery"
	"github.com/digitaldrywood/detent/internal/runner/runworkspace"
	"github.com/digitaldrywood/detent/internal/runtimeoutput"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

var errNativeLandingSetup = errors.New("native landing setup is unavailable")

type RoundVerdictExecution interface {
	LatestRoundVerdict(context.Context) (*progresscheck.RoundVerdict, error)
	RecordRoundVerdict(context.Context, progresscheck.RoundInput) error
}

func (r *Runner) recordRound(ctx context.Context, req RunRequest, backend workspace.Backend, info workspace.Info, issue workspace.Issue, phase, feedback string, result RunResult, runErr error) error {
	execution, ok := req.Execution.(RoundVerdictExecution)
	if !req.phaseReceipts || !ok {
		return nil
	}
	bounded, cancel := r.completionContext(ctx)
	defer cancel()
	err := req.verifyPhaseAuthority(bounded)
	if err == nil {
		var input progresscheck.RoundInput
		_, input, err = r.assessRound(bounded, req, backend, info, issue, phase, feedback, result, runErr)
		if err == nil {
			err = execution.RecordRoundVerdict(bounded, input)
		}
	}
	if errors.Is(err, ErrExecutionAuthorityUnavailable) || cooperativeStopError(err) {
		return err
	}
	if err != nil {
		r.logWorkerEventLevel(slog.LevelWarn, req.Issue, "worker_round_evidence_unavailable", "phase", phase, "error", err)
	}
	return nil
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
		r.logWorkerEventLevel(slog.LevelWarn, req.Issue, "worker_phase_authority_unavailable", "phase", phase, "provider_timeout", timeout, "error", err)
		if StopProviderSupervision(req.Execution, err) || cooperativeStopError(err) || errors.Is(err, ErrExecutionAuthorityUnavailable) || errors.Is(err, ErrWorkerProcessReap) {
			return err
		}
		return deadlines.Wait(ctx, retryDelay)
	}
}

func isFailedRecoveryAttempt(attempt tracker.NativeAttempt) bool {
	if attempt.TerminalFailure != nil {
		return true
	}
	outcome := strings.ToLower(strings.TrimSpace(attempt.Outcome))
	if outcome == "failed" || outcome == "interrupted" {
		return true
	}
	if outcome == "succeeded" {
		return false
	}
	status := strings.ToLower(strings.TrimSpace(attempt.Status))
	return status == "failed" || status == "interrupted"
}

func (s *runnerRun) seedDeadlinesFromRecovery(tree string) {
	if s.deadlinesSeeded {
		return
	}
	s.deadlinesSeeded = true
	if s.req.Execution == nil {
		return
	}
	tree = strings.TrimSpace(tree)
	if tree == "" {
		return
	}
	recovery := s.req.Execution.Recovery()
	if len(recovery.Attempts) == 0 {
		return
	}
	priorAttempts := 0
	for _, attempt := range slices.Backward(recovery.Attempts) {
		if attempt.Current {
			continue
		}
		if !isFailedRecoveryAttempt(attempt) {
			break
		}
		if attempt.Checkpoint == nil || strings.TrimSpace(attempt.Checkpoint.TreeSHA) != tree {
			break
		}
		priorAttempts++
	}
	if priorAttempts > 0 {
		s.deadlines.SeedSource(tree, priorAttempts)
	}
}

func (s *runnerRun) waitForSourceCorrection(ctx context.Context) error {
	if !s.req.phaseReceipts {
		return nil
	}
	source, ok := s.runWorkspace.(interface {
		ItemPhaseHead(context.Context, workspace.Info, workspace.Issue) (string, string, error)
	})
	if !ok {
		return errors.New("source correction requires a Git source")
	}
	_, tree, err := source.ItemPhaseHead(ctx, s.info, s.workspaceIssue)
	if err != nil {
		return err
	}
	s.seedDeadlinesFromRecovery(tree)
	if err := s.deadlines.WaitForSource(ctx, tree, s.retryDelay); err != nil {
		return err
	}
	return s.req.verifyPhaseAuthority(ctx)
}

func (r *Runner) assessRound(ctx context.Context, req RunRequest, backend workspace.Backend, info workspace.Info, issue workspace.Issue, phase, feedback string, result RunResult, runErr error) (progresscheck.RoundAssessment, progresscheck.RoundInput, error) {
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
	workflow, _, _, _ := r.runtimeSnapshot()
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
			findings = change.SecurityAudit.Run.RepairEvidence()
		}
		if review := change.ImplementationReview; review != nil {
			phase = "implementation_review"
			findings = review.Summary
			criteria = review.CriteriaEvidence
		}
		if validation := change.Validator; validation != nil {
			phase = "acceptance"
			findings = strings.TrimSpace(validation.Summary + "\n" + strings.Join(validation.NotVerified, "\n"))
			criteria = validation.CriteriaEvidence
		}
		if runErr == nil && completedSourceDisposition(result.FinalMessage) {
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
		result.NativeLanding == nil && implementMode && phase == "implement" {
		if signal, ok := phaserecovery.CompletionSignalFromMessage(result.FinalMessage); ok && signal.Invalid == nil && signal.Status == "blocked" && strings.TrimSpace(signal.HumanAction) != "" {
			human, _ := runtimeoutput.Diagnostic(signal.HumanAction, 1024)
			fallback = progresscheck.RoundAssessment{Action: progresscheck.RoundHumanAction, HumanAction: human}
		}
	}
	if providerBoundary != "" {
		findings = strings.TrimSpace(findings + "\nProvider round outcome: " + providerBoundary)
		fallback = progresscheck.RoundAssessment{Action: progresscheck.RoundContinue, NextPhase: phase}
	}

	var criteriaRevision string
	if contract, contractErr := workflow.Config.PolicyIssueContract(); contractErr == nil {
		if rev, revErr := progresscheck.CriteriaRevision(contract.AcceptanceCriteria(req.Issue.Description)); revErr == nil {
			criteriaRevision = rev
		}
	}
	if fallback.Action != progresscheck.RoundHumanAction {
		fallback.Reason = strings.TrimSpace(strings.Join([]string{completion, providerBoundary, feedback, findings}, "\n"))
	}
	return progresscheck.RoundEvidenceInput(progresscheck.RoundEvidence{
		Phase: phase, Head: head, Tree: tree, Signature: signature,
		Criteria: criteria, CriteriaRevision: criteriaRevision, ProviderError: runErr,
	}, fallback)
}

func humanDirection(discussion []tracker.NativeComment) string {
	var notes []string
	var size int
	for _, comment := range slices.Backward(discussion) {
		humanAuthor := comment.Actor.Kind == "human" && comment.Actor.PrincipalID != ""
		humanEditor := comment.EditedBy != nil && comment.EditedBy.Kind == "human" && comment.EditedBy.PrincipalID != ""
		if comment.Deleted || !humanAuthor && !humanEditor {
			continue
		}
		note, _ := runtimeoutput.Diagnostic(comment.Body, 2<<10)
		if note != "" {
			notes = append(notes, note)
			size += len(note)
		}
		if size >= 8<<10 {
			break
		}
	}
	return strings.Join(notes, "\n\n")
}

func priorAttemptEvidence(recovery tracker.NativeRecovery, head string) string {
	history := formatAttemptHistory(recovery.Attempts)
	if key, ids := progresscheck.RepeatedSetupRefusals(recovery, head); len(ids) >= 2 {
		history = fmt.Sprintf("Repeated fenced pre-start or review-setup refusal (%s) across %d distinct attempts (%s).\n%s", key, len(ids), strings.Join(ids, ", "), history)
	}
	return strings.TrimSpace(history)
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
			line += " head=" + attempt.Finalization.HeadSHA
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
