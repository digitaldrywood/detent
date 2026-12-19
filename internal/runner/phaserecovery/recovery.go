package phaserecovery

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/changerequest"
	"github.com/digitaldrywood/detent/internal/failureattribution"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/runner/prompt"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workpad"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func MustImplement(recovery tracker.NativeRecovery, since time.Time, repairResume, landingNeedsWork, criteriaChanged bool) bool {
	if landingNeedsWork || criteriaChanged {
		return true
	}
	if recoveryOmitsFeedback(recovery.Read) {
		return true
	}
	if hasHumanCommentAfter(recovery, since) {
		return true
	}
	return reviewRequiresImplementation(recovery, repairResume)
}

func recoveryOmitsFeedback(read *tracker.NativeRecoveryRead) bool {
	if read == nil {
		return false
	}
	for _, key := range []string{"discussion", "change_detail.discussion", "change_detail.reviews"} {
		if slices.Contains(read.Omitted, key) {
			return true
		}
	}
	return false
}

func reviewRequiresImplementation(recovery tracker.NativeRecovery, repairResume bool) bool {
	detail := recovery.ChangeDetail
	if detail == nil {
		return false
	}
	if detail.Summary.Status == "stale_policy" {
		return true
	}
	if detail.Summary.NativeReview == "changes_requested" {
		return true
	}
	return len(OutstandingRejections(recovery, repairResume)) > 0
}

func OutstandingRejections(recovery tracker.NativeRecovery, repairResume bool) []*tracker.ChangeReview {
	detail := recovery.ChangeDetail
	if detail == nil || detail.Change.CurrentVersion == "" {
		return nil
	}
	var implReview, validatorReview, securityReview *tracker.ChangeReview
	genericByPrincipal := make(map[string]*tracker.ChangeReview)
	var principalOrder []string
	for i := range detail.Reviews {
		review := &detail.Reviews[i]
		if review.VersionID != detail.Change.CurrentVersion {
			continue
		}
		switch {
		case review.ImplementationReview != nil:
			implReview = review
		case review.Validator != nil:
			validatorReview = review
		case review.SecurityAudit != nil:
			securityReview = review
		default:
			if review.Decision == "commented" {
				continue
			}
			key := review.Actor.PrincipalID
			if _, seen := genericByPrincipal[key]; !seen {
				principalOrder = append(principalOrder, key)
			}
			genericByPrincipal[key] = review
		}
	}
	candidates := make([]*tracker.ChangeReview, 0, 3+len(principalOrder))
	candidates = append(candidates, validatorReview, implReview, securityReview)
	for _, key := range principalOrder {
		candidates = append(candidates, genericByPrincipal[key])
	}
	var rejected []*tracker.ChangeReview
	for _, review := range candidates {
		if !reviewRejected(review) {
			continue
		}
		if repairResume && len(review.RepairDependencies) > 0 && len(review.IndependentFailures()) > 0 &&
			tracker.RepairDependenciesReady(recovery.Issue, review.RepairDependencies) {
			continue
		}
		rejected = append(rejected, review)
	}
	return rejected
}

func reviewRejected(review *tracker.ChangeReview) bool {
	if review == nil {
		return false
	}
	switch {
	case review.ImplementationReview != nil:
		return review.ImplementationReview.Verdict == gate.ValidatorVerdictRework || review.Decision == "changes_requested"
	case review.Validator != nil:
		return review.Validator.Verdict == gate.ValidatorVerdictRework || review.Decision == "changes_requested"
	case review.SecurityAudit != nil:
		return review.SecurityAudit.Verdict != "pass" || review.Decision == "changes_requested"
	default:
		return review.Decision == "changes_requested"
	}
}

func hasHumanCommentAfter(recovery tracker.NativeRecovery, since time.Time) bool {
	for _, comment := range recovery.Discussion {
		if comment.Deleted {
			continue
		}
		human := comment.Actor.Kind == "human" || comment.EditedBy != nil && comment.EditedBy.Kind == "human"
		if !human {
			continue
		}
		if since.IsZero() || comment.CreatedAt.After(since) || comment.UpdatedAt.After(since) {
			return true
		}
	}
	if recovery.ChangeDetail != nil {
		for _, comment := range recovery.ChangeDetail.Discussion {
			if comment.Actor.Kind != "human" {
				continue
			}
			if since.IsZero() || comment.CreatedAt.After(since) {
				return true
			}
		}
	}
	return false
}

func currentVersionCreatedAt(recovery tracker.NativeRecovery) time.Time {
	detail := recovery.ChangeDetail
	if detail == nil || detail.Change.CurrentVersion == "" {
		return time.Time{}
	}
	for _, v := range detail.Versions {
		if v.ID == detail.Change.CurrentVersion {
			return v.CreatedAt
		}
	}
	return time.Time{}
}

func ReviewAttempt(recovery tracker.NativeRecovery, command string, landingNeedsWork func() bool, completed func(string) bool) *tracker.NativeAttempt {
	detail := recovery.ChangeDetail
	repairResume := detail != nil && tracker.RepairDependenciesReady(recovery.Issue, changerequest.IndependentRepairDependencies(*detail))
	if detail == nil || recovery.Change == nil || detail.Change.ID != recovery.Change.ChangeID || detail.Change.CurrentVersion != recovery.Change.VersionID || detail.Change.CurrentLanding() != nil || detail.Summary.Status == "stale_policy" || detail.Summary.NativeReview == "changes_requested" && !repairResume || landingNeedsWork() {
		return nil
	}
	var current *tracker.ChangeVersion
	for i := range detail.Versions {
		if detail.Versions[i].ID == detail.Change.CurrentVersion {
			current = &detail.Versions[i]
			break
		}
	}
	if current == nil || current.HeadSHA != recovery.Change.HeadSHA || current.Policy.ID != current.PolicyID || current.Policy.Gates.AutomatedReview != gate.AutomatedReviewRequired && !repairResume || current.Source == nil || current.RunID == "" || current.AttemptID == "" {
		return nil
	}
	if command != "" && current.Validation != nil && (current.Validation.Command != command || current.Validation.ExitCode != 0 || current.Validation.HeadSHA != current.HeadSHA || current.Validation.TreeSHA == "") {
		return nil
	}
	if !repairResume {
		for i := len(recovery.Attempts) - 1; i >= 0; i-- {
			attempt := recovery.Attempts[i]
			if attempt.Runtime != nil && attempt.Runtime.Validation != nil && attempt.Runtime.Validation.HeadSHA == current.HeadSHA && attempt.Runtime.Validation.ExitCode != 0 {
				return nil
			}
		}
	}
	var sourceReview, acceptanceReview *gate.ValidatorResult
	newerHumanFeedback := prompt.NativeReviewDiscussionForVersion(recovery.Discussion, detail.Discussion, current.ID).HumanFeedbackSince(current.CreatedAt)
	sourceReviewIndex, acceptanceReviewIndex := -1, -1
	for i := len(detail.Reviews) - 1; i >= 0; i-- {
		review := detail.Reviews[i]
		if review.VersionID != current.ID {
			continue
		}
		if acceptanceReview == nil && review.Validator != nil {
			acceptanceReview, acceptanceReviewIndex = review.Validator, i
		}
		if sourceReview == nil && review.ImplementationReview != nil {
			sourceReview, sourceReviewIndex = review.ImplementationReview, i
			newerHumanFeedback = prompt.NativeReviewDiscussionForVersion(recovery.Discussion, detail.Discussion, current.ID).HumanFeedbackSince(review.CreatedAt)
		}
		if sourceReview != nil && acceptanceReview != nil {
			break
		}
	}
	if repairResume && newerHumanFeedback {
		return nil
	}
	if !repairResume && (sourceReview != nil && sourceReview.Verdict != gate.ValidatorVerdictPass && sourceReview.Verdict != gate.ValidatorVerdictWait || acceptanceReview != nil && acceptanceReview.Verdict != gate.ValidatorVerdictPass && acceptanceReview.Verdict != gate.ValidatorVerdictWait) {
		return nil
	}
	if !repairResume && sourceReview != nil && sourceReview.Verdict == gate.ValidatorVerdictPass && acceptanceReview != nil && acceptanceReview.Verdict == gate.ValidatorVerdictPass && acceptanceReviewIndex > sourceReviewIndex && !newerHumanFeedback {
		return nil
	}
	var source *tracker.NativeAttempt
	finalizationObserved, finalizationPending := false, false
	for i := len(recovery.Attempts) - 1; i >= 0; i-- {
		attempt := &recovery.Attempts[i]
		if finalization := attempt.Finalization; !finalizationObserved && finalization != nil && attempt.PolicyID == current.PolicyID && finalization.ChangeID == current.ChangeID && finalization.VersionID == current.ID && finalization.HeadSHA == current.HeadSHA {
			finalizationObserved = true
			finalizationPending = finalization.Changed && !finalization.Reviewed && finalization.Error == "" && finalization.VersionError == "" && (attempt.Status == "interrupted" || attempt.Status == "failed" || attempt.Status == "cancelled")
		}
		if attempt.Checkpoint != nil && (attempt.Checkpoint.UncertainForgeEffect() || attempt.Checkpoint.HeadSHA != "" && attempt.Checkpoint.HeadSHA != current.HeadSHA || attempt.Checkpoint.WorktreeState == "dirty") {
			return nil
		}
		disposition := attempt.Disposition
		if disposition != nil && (disposition.Status != workpad.StatusComplete || disposition.Blockers || disposition.HumanAction) {
			return nil
		}
		if attempt.AttemptID == current.AttemptID && attempt.RunID == current.RunID {
			source = attempt
			break
		}
	}
	if source == nil || source.PolicyID != current.PolicyID || source.Disposition == nil || source.CompletionBody == "" || source.Status != "succeeded" && source.Status != "failed" && source.Status != "interrupted" && source.Status != "cancelled" {
		return nil
	}
	if !completed(source.CompletionBody) {
		return nil
	}
	if !repairResume && !current.Policy.Gates.Validator && sourceReview != nil && sourceReview.Verdict == gate.ValidatorVerdictPass && !finalizationPending && !newerHumanFeedback {
		return nil
	}
	return source
}

func ReviewMatches(recovery tracker.NativeRecovery, local *workspace.RecoveryState, current *workspace.ChangeSource) bool {
	if current == nil || local == nil || recovery.Change == nil || recovery.ChangeDetail == nil || local.HeadSHA != current.Version.HeadSHA || len(local.TrackedPaths) != 0 || len(local.UntrackedPaths) != 0 {
		return false
	}
	version := current.Version
	if *recovery.Change != (tracker.NativeChangeReference{ChangeID: version.ChangeID, VersionID: version.ID, HeadSHA: version.HeadSHA}) || version.Policy.ID != version.PolicyID {
		return false
	}
	for _, published := range recovery.ChangeDetail.Versions {
		if published.ID == version.ID {
			if published.HeadSHA != version.HeadSHA || published.BaseSHA != version.BaseSHA || published.Repository != version.Repository || published.AttemptID != version.AttemptID || published.RunID != version.RunID || published.PolicyID != version.PolicyID {
				return false
			}
			if phase := current.PushedPhase; phase != nil {
				return phase.HeadSHA == version.HeadSHA && phase.TreeSHA == local.DiffStat.TreeSHA && phase.PolicyID == version.PolicyID && local.DiffStat.IsEmpty()
			}
			return current.VerifiedGit || version.Source != nil && version.Source.Validate(version.BaseSHA, version.HeadSHA, current.Bundle) == nil
		}
	}
	return false
}

func TurnAttempt(recovery tracker.NativeRecovery, repairResume, landingNeedsWork bool, completed func(string) bool) *tracker.NativeAttempt {
	if landingNeedsWork || reviewRequiresImplementation(recovery, repairResume) {
		return nil
	}
	if detail := recovery.ChangeDetail; detail != nil && detail.Change.CurrentLanding() != nil {
		return nil
	}
	state := tracker.NativeStepReviewState(recovery)
	for i := len(recovery.Attempts) - 1; i >= 0; i-- {
		attempt := &recovery.Attempts[i]
		if attempt.Status == "succeeded" && !repairResume {
			return nil
		}
		if attempt.Runtime != nil && attempt.Runtime.Validation != nil && attempt.Runtime.Validation.ExitCode != 0 && !repairResume {
			return nil
		}
		for _, receipt := range attempt.Steps {
			if receipt.Step != "agent_turn" {
				continue
			}
			since := receipt.CompletedAt
			if since.IsZero() {
				since = currentVersionCreatedAt(recovery)
			}
			if MustImplement(recovery, since, repairResume, landingNeedsWork, false) {
				return nil
			}
			if receipt.PolicyID != recovery.Lease.PolicyID || receipt.ReviewState != state || receipt.ReviewEpoch != tracker.NativeStepReviewEpoch(recovery) && !repairResume {
				return nil
			}
			if !completed(receipt.CompletionBody) {
				return nil
			}
			copy := *attempt
			copy.CompletionBody = receipt.CompletionBody
			copy.Checkpoint = &receipt.Source
			return &copy
		}
	}
	return nil
}

func PhaseTurnAttempt(recovery tracker.NativeRecovery, phase tracker.NativePhaseReceipt, completed func(string) bool) *tracker.NativeAttempt {
	landingNeedsWork := (CurrentBaseRework(recovery) && !PhaseAfterCurrentBaseRefusal(recovery, phase)) || NativeReviewConversationRefusal(recovery) != ""
	if landingNeedsWork || reviewRequiresImplementation(recovery, false) {
		return nil
	}
	for i := len(recovery.Attempts) - 1; i >= 0; i-- {
		attempt := recovery.Attempts[i]
		if attempt.AttemptID != phase.AttemptID {
			continue
		}
		if attempt.Status == "succeeded" {
			return nil
		}
		for _, receipt := range attempt.Steps {
			if receipt.Step != "agent_turn" || receipt.PolicyID != recovery.Lease.PolicyID || receipt.Source.HeadSHA != phase.HeadSHA ||
				receipt.ReviewState != tracker.NativeStepReviewState(recovery) || receipt.ReviewEpoch != tracker.NativeStepReviewEpoch(recovery) {
				continue
			}
			since := receipt.CompletedAt
			if since.IsZero() {
				since = currentVersionCreatedAt(recovery)
			}
			if MustImplement(recovery, since, false, landingNeedsWork, false) {
				return nil
			}
			if !completed(receipt.CompletionBody) {
				return nil
			}
			attempt.CompletionBody = receipt.CompletionBody
			attempt.Checkpoint = &receipt.Source
			return &attempt
		}
	}
	return nil
}

func TurnMatches(attempt *tracker.NativeAttempt, local *workspace.RecoveryState) bool {
	return attempt != nil && attempt.Checkpoint != nil && local != nil && attempt.Checkpoint.HeadSHA != "" &&
		attempt.Checkpoint.HeadSHA == local.HeadSHA && attempt.Checkpoint.WorkspaceDigest != "" && attempt.Checkpoint.WorkspaceDigest == local.WorkspaceFingerprint
}

func Checkpoint(recovery tracker.NativeRecovery, current *workspace.ChangeSource) *workspace.CheckpointRef {
	if recovery.SourceVersionID != "" {
		return nil
	}
	previous := recovery.SourceAttempt()
	if previous == nil || !previous.Checkpoint.GitRef() || previous.Checkpoint.UncertainForgeEffect() {
		return nil
	}
	if current != nil && current.Version.AttemptID != "" && current.Version.AttemptID != previous.AttemptID {
		source, version := -1, -1
		for i, attempt := range recovery.Attempts {
			switch attempt.AttemptID {
			case previous.AttemptID:
				source = i
			case current.Version.AttemptID:
				version = i
			}
		}
		if version > source {
			return nil
		}
	}
	checkpoint := previous.Checkpoint
	return &workspace.CheckpointRef{Ref: checkpoint.Ref, CommitSHA: checkpoint.CommitSHA, BaseSHA: checkpoint.BaseSHA, HeadSHA: checkpoint.HeadSHA, TreeSHA: checkpoint.TreeSHA}
}

func ReworkFindings(version, head string, audit *tracker.SecurityAuditReview, reviews ...*gate.ValidatorResult) string {
	var findings []string
	for _, result := range reviews {
		if result != nil && result.Verdict == gate.ValidatorVerdictRework && result.VersionID == version && result.HeadSHA == head {
			body, err := json.Marshal(result)
			if err == nil {
				findings = append(findings, string(body))
			}
		}
	}
	if audit != nil && (audit.Verdict == "rework" || audit.Verdict == "wait") && audit.VersionID == version && audit.Run.HeadSHA == head {
		evidence := audit.Run.RepairEvidence()
		if evidence == "" {
			evidence = "The current audit requested another review without supplying findings. Recheck the current change and record the evidence."
		}
		findings = append(findings, evidence)
	}
	return strings.Join(findings, "\n\n")
}

func LandingNeedsRework(recovery tracker.NativeRecovery) bool {
	landing := Landing(recovery)
	if landing == nil || landing.Landed {
		return false
	}
	switch landing.RefusalKind {
	case workspace.LandRefusalConflict, workspace.LandRefusalChecksFailed, workspace.LandRefusalHook, workspace.LandRefusalSecurityAudit:
		return true
	case workspace.LandRefusalBaseMoved:
		return landing.BaseSHA != ""
	}
	return landingGateAttributedToBase(landing)
}

func landingReceiptNeedsCurrentBaseRework(recovery tracker.NativeRecovery, landing *tracker.NativeLandingReceipt) bool {
	if landing == nil || landing.Landed {
		return false
	}
	if recovery.Change != nil && (landing.ChangeID != recovery.Change.ChangeID || landing.VersionID != recovery.Change.VersionID || landing.HeadSHA != recovery.Change.HeadSHA) {
		return false
	}
	return landing.RefusalKind == workspace.LandRefusalConflict ||
		landing.RefusalKind == workspace.LandRefusalBaseMoved && landing.BaseSHA != "" ||
		landingGateAttributedToBase(landing)
}

func CurrentBaseRework(recovery tracker.NativeRecovery) bool {
	_, ok := currentBaseRefusalIndex(recovery)
	return ok
}

func PhaseAfterCurrentBaseRefusal(recovery tracker.NativeRecovery, phase tracker.NativePhaseReceipt) bool {
	refusalIdx, ok := currentBaseRefusalIndex(recovery)
	if !ok {
		return true
	}
	if strings.TrimSpace(phase.AttemptID) == "" {
		return false
	}
	for i := len(recovery.Attempts) - 1; i > refusalIdx; i-- {
		if recovery.Attempts[i].AttemptID == phase.AttemptID {
			return true
		}
	}
	return false
}

func currentBaseRefusalIndex(recovery tracker.NativeRecovery) (int, bool) {
	currentChangeAttempt := currentChangeAttemptID(recovery)
	for i := len(recovery.Attempts) - 1; i >= 0; i-- {
		attempt := recovery.Attempts[i]
		if attempt.Status == "running" {
			continue
		}
		if attempt.Runtime != nil && attempt.Runtime.Landing != nil {
			if landingReceiptNeedsCurrentBaseRework(recovery, attempt.Runtime.Landing) {
				return i, true
			}
			return -1, false
		}
		if attempt.Finalization != nil && attempt.Finalization.VersionCode == workspace.LandRefusalBaseMoved {
			return i, true
		}
		if validation := attemptValidation(attempt); validation != nil {
			if (attempt.Runtime == nil || len(attempt.Runtime.RepairDependencies) == 0) && commandAttributedToBase(*validation) {
				return i, true
			}
			return -1, false
		}
		if attemptSupersedesCurrentBaseRework(attempt, currentChangeAttempt) {
			return -1, false
		}
	}
	return -1, false
}

func currentChangeAttemptID(recovery tracker.NativeRecovery) string {
	if recovery.Change == nil || recovery.ChangeDetail == nil {
		return ""
	}
	for i := range recovery.ChangeDetail.Versions {
		if recovery.ChangeDetail.Versions[i].ID == recovery.Change.VersionID {
			return recovery.ChangeDetail.Versions[i].AttemptID
		}
	}
	return ""
}

func attemptValidation(attempt tracker.NativeAttempt) *gate.CommandResult {
	if attempt.Runtime != nil && attempt.Runtime.Validation != nil {
		return attempt.Runtime.Validation
	}
	for i := len(attempt.Steps) - 1; i >= 0; i-- {
		if attempt.Steps[i].Validation != nil {
			return attempt.Steps[i].Validation
		}
	}
	return nil
}

func attemptSupersedesCurrentBaseRework(attempt tracker.NativeAttempt, currentChangeAttempt string) bool {
	if attempt.Status == "succeeded" {
		return true
	}
	if currentChangeAttempt != "" && attempt.AttemptID == currentChangeAttempt {
		return true
	}
	if attempt.Runtime != nil && attempt.Runtime.Landing != nil {
		return true
	}
	if f := attempt.Finalization; f != nil && (f.Changed || f.VersionID != "" || f.HeadSHA != "" || f.NoChange != nil || f.VersionCode != "") {
		return true
	}
	return false
}

func landingGateAttributedToBase(landing *tracker.NativeLandingReceipt) bool {
	if landing == nil || !landing.GateFailed || landing.Gate == nil {
		return false
	}
	return commandAttributedToBase(*landing.Gate)
}

func commandAttributedToBase(command gate.CommandResult) bool {
	if command.ExitCode == 0 {
		return false
	}
	if command.Attribution == failureattribution.Independent {
		return true
	}
	for _, finding := range command.Findings {
		if finding.Attribution == failureattribution.Independent {
			return true
		}
	}
	if command.BaseReproduction != nil {
		gate.NormalizeCommandAttribution(command.BaseReproduction.HeadSHA, command.HeadSHA, &command)
		return command.Attribution == failureattribution.Independent
	}
	return false
}

func NativeReviewConversationRefusal(recovery tracker.NativeRecovery) string {
	landing := Landing(recovery)
	if recovery.Change == nil || landing == nil || landing.Landed || landing.RefusalKind != workspace.LandRefusalProtected {
		return ""
	}
	for i := len(recovery.History) - 1; i >= 0; i-- {
		event := recovery.History[i]
		if event.Type != "workflow.transitioned" || !strings.EqualFold(strings.TrimSpace(event.Data.FromState), "Merging") {
			continue
		}
		if workspace.ReviewConversationsRefusal(event.Data.ReasonDetail) {
			return strings.TrimSpace(event.Data.ReasonDetail)
		}
		return ""
	}
	return ""
}

func Landing(recovery tracker.NativeRecovery) *tracker.NativeLandingReceipt {
	for i := len(recovery.Attempts) - 1; i >= 0; i-- {
		runtime := recovery.Attempts[i].Runtime
		if runtime == nil || runtime.Landing == nil {
			continue
		}
		landing := runtime.Landing
		if recovery.Change != nil && (landing.ChangeID != recovery.Change.ChangeID || landing.VersionID != recovery.Change.VersionID || landing.HeadSHA != recovery.Change.HeadSHA) {
			return nil
		}
		return landing
	}
	return nil
}

func CompletionSignalFromMessage(message string) (*workpad.Signal, bool) {
	signal, reported := workpad.SignalFromComment(message, "", "")
	if reported && signal != nil && signal.Invalid == nil && hostPublicationOnly(signal) {
		signal.Status, signal.ReasonCode, signal.Blockers = workpad.StatusComplete, "", nil
	}
	return signal, reported
}

func DispositionFromMessage(message string) *tracker.NativeDisposition {
	signal, reported := CompletionSignalFromMessage(message)
	if !reported || signal == nil || signal.Invalid != nil {
		return nil
	}
	return &tracker.NativeDisposition{Status: signal.Status, Blockers: len(signal.Blockers) != 0, HumanAction: signal.HumanAction != "", ReasonCode: signal.ReasonCode, FinalSummary: workpad.FinalSummary(message), BlockerEvidence: signal.Blockers}
}

func ValidateCompletionMessage(message string) error {
	signal, reported := CompletionSignalFromMessage(message)
	if !reported || signal == nil {
		return nil
	}
	return workpad.ValidateCompletionDecision(signal)
}

func hostPublicationOnly(signal *workpad.Signal) bool {
	if signal.Status != workpad.StatusBlocked || signal.HumanAction != "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(signal.ReasonCode)) {
	case "publication_blocked", "awaiting_host_publish":
		return len(signal.Blockers) == 0
	case "host_publication_pending":
		if len(signal.Blockers) == 0 {
			return true
		}
		if len(signal.Blockers) == 1 {
			blocker := signal.Blockers[0]
			return blocker.Ref == "instance:tool" && blocker.Owner == workpad.BlockerOwnerInstance && blocker.Predicate == nil
		}
	}
	return false
}
