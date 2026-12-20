package claimapi

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runner/runworkspace"
	"github.com/digitaldrywood/detent/internal/selector"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type candidatePhaseInput struct {
	receipts          []tracker.NativePhaseReceipt
	comments          []corestore.Comment
	commentVersions   []eventstore.CollaborationVersion
	discussionOmitted bool
}

func (d Deps) providerIdentityResolver(ctx context.Context, scope hubscope.NativeScope, project projectstore.Record, descriptor policy.Descriptor) (*runner.BoardIdentityResolver, bool, error) {
	workflow, err := hubrecords.ProjectPolicyWorkflow(ctx, string(scope.Organization)+"/"+string(scope.Project), descriptor)
	if err != nil {
		return nil, false, err
	}
	workflow.Config.Plan.Enabled = descriptor.Gates.PlanEnabled
	configured := descriptor.Configuration != nil
	if d.ProjectModel != nil {
		selection, err := d.ProjectModel(ctx, project.Settings)
		if err != nil {
			return nil, false, err
		}
		workflow.Config.Agents.ModelSelection = selection.Effective
		configured = configured || selection.Configured
	}
	resolver, err := runner.NewBoardIdentityResolver(workflow.Config, selector.Context{})
	if err != nil {
		return nil, false, err
	}
	return resolver, configured, nil
}

func nextUnreceiptedRole(plan hubrecords.NativeClaimPlan, receipts []tracker.NativePhaseReceipt, reviewState string, reviewStateKnown bool, landing bool) (string, bool) {
	if landing {
		return runner.RoleMerge, false
	}
	issue := connector.Issue{Title: plan.Issue.Title, Description: plan.Issue.Body, Labels: plan.Issue.Labels, State: plan.Issue.State}
	implementRole := runworkspace.RunRole(runner.RunModeImplement, issue)
	if len(receipts) == 0 {
		if plan.Descriptor.Gates.PlanEnabled && plan.ChangeRecord.ID == "" {
			return runner.RolePlan, false
		}
		return implementRole, false
	}
	pinned := receipts[0]
	if tracker.IsPlanPhase(pinned.Phase) {
		if plan.Descriptor.Gates.PlanEnabled && (pinned.PolicyID != plan.Policy.PolicyID || pinned.Phase == "plan_draft" || pinned.Phase == "plan_review") {
			return runner.RolePlan, false
		}
		return implementRole, false
	}
	if !reviewStateKnown || pinned.HeadSHA == "" || pinned.TreeSHA == "" || plan.Policy.PolicyID != "" && pinned.PolicyID != plan.Policy.PolicyID {
		return implementRole, false
	}
	policyID := cmp.Or(plan.Policy.PolicyID, pinned.PolicyID)
	hasPhase := func(phase, input string) bool {
		expected := tracker.PhaseInputDigest(phase, pinned.HeadSHA, pinned.TreeSHA, policyID, reviewState, input)
		return slices.ContainsFunc(receipts, func(r tracker.NativePhaseReceipt) bool {
			return r.Phase == phase &&
				r.Branch == pinned.Branch &&
				r.HeadSHA == pinned.HeadSHA &&
				r.TreeSHA == pinned.TreeSHA &&
				(plan.Policy.PolicyID == "" || r.PolicyID == plan.Policy.PolicyID) &&
				r.InputDigest != "" &&
				r.InputDigest == expected
		})
	}
	if !hasPhase("implement", "") {
		return implementRole, false
	}
	if hubapi.StringsEqualFold(plan.Candidate.State, "Rework") && plan.ChangeVersion.HeadSHA == pinned.HeadSHA {
		return implementRole, false
	}
	if plan.ChangeFacts != nil && plan.ChangeVersion.ID != "" && plan.ChangeVersion.HeadSHA == pinned.HeadSHA {
		if slices.ContainsFunc(plan.ChangeFacts.Evidence, func(e eventstore.Evidence) bool {
			return e.Kind == "review" && e.VersionID != nil && *e.VersionID == plan.ChangeVersion.ID && e.Decision == "changes_requested"
		}) {
			return implementRole, false
		}
	}
	hasApprovedReview := func(reviewKind string) bool {
		if plan.ChangeFacts == nil || plan.ChangeVersion.ID == "" || plan.ChangeVersion.HeadSHA != pinned.HeadSHA {
			return false
		}
		return slices.ContainsFunc(plan.ChangeFacts.Evidence, func(e eventstore.Evidence) bool {
			return e.Kind == "review" &&
				e.VersionID != nil &&
				*e.VersionID == plan.ChangeVersion.ID &&
				e.ReviewKind == reviewKind &&
				!e.ReviewLanding &&
				e.Decision == "approved"
		})
	}
	version := ""
	if plan.ChangeVersion.ID != "" && plan.ChangeVersion.HeadSHA == pinned.HeadSHA {
		version = plan.ChangeVersion.ID
	}
	if plan.Descriptor.Gates.SecurityAudit && !hasPhase("security_audit", "") && !hasApprovedReview("security_audit") {
		return runner.RoleSecurityAudit, true
	}
	if plan.Descriptor.Gates.AutomatedReview == gate.AutomatedReviewRequired && !hasPhase("implementation_review", version) && !hasApprovedReview("implementation") {
		return runner.RoleReview, true
	}
	if plan.Descriptor.Gates.Validator && !hasPhase("acceptance", version) && !hasApprovedReview("validator") {
		return runner.RoleValidator, true
	}
	return implementRole, false
}

func isResumedReviewRole(role string) bool {
	return role == runner.RoleSecurityAudit || role == runner.RoleReview || role == runner.RoleValidator
}

func resolveNextProviderRequirement(
	resolver *runner.BoardIdentityResolver,
	configured bool,
	plan hubrecords.NativeClaimPlan,
	request tracker.NativeClaim,
	receipts []tracker.NativePhaseReceipt,
	reviewState string,
	reviewStateKnown bool,
	landing bool,
	requireConfigured bool,
) (providercapacity.Requirement, bool, bool) {
	role, resumedFromReceipt := nextUnreceiptedRole(plan, receipts, reviewState, reviewStateKnown, landing)
	candidate := nativeClaimProviderCandidate(request, plan.Item.NativeID)
	candidateMatches := candidate != nil && int64(candidate.Revision) == plan.Item.Revision && candidate.Requirement.Validate() == nil
	resolveForRole := func(targetRole string) (providercapacity.Requirement, bool) {
		if resolver == nil {
			return providercapacity.Requirement{}, false
		}
		issue := connector.Issue{Title: plan.Issue.Title, Description: plan.Issue.Body, Labels: plan.Issue.Labels, State: plan.Issue.State}
		identity, err := resolver.IdentityForRole(issue, targetRole)
		if err != nil {
			return providercapacity.Requirement{}, false
		}
		req := providercapacity.Requirement{
			Role:    identity.Role,
			Backend: cmp.Or(identity.BackendID, identity.BackendKind),
			Model:   cmp.Or(identity.RequestedModel.Value, "provider_default"),
		}
		if req.Validate() != nil {
			return providercapacity.Requirement{}, false
		}
		return req, true
	}
	if resumedFromReceipt {
		if configured || !requireConfigured {
			if req, ok := resolveForRole(role); ok {
				return req, true, true
			}
		}
		if candidateMatches && candidate.Requirement.Role == role {
			return candidate.Requirement, true, true
		}
		if candidateMatches {
			return candidate.Requirement, true, false
		}
		return providercapacity.Requirement{}, false, true
	}
	if candidateMatches && (!configured || !isResumedReviewRole(candidate.Requirement.Role)) {
		return candidate.Requirement, true, false
	}
	if requireConfigured && !configured {
		return providercapacity.Requirement{}, false, false
	}
	req, ok := resolveForRole(role)
	return req, ok, false
}

func (d Deps) hydratePhaseReviewState(ctx context.Context, plan hubrecords.NativeClaimPlan, input candidatePhaseInput) (string, bool, error) {
	if len(input.receipts) == 0 || tracker.IsPlanPhase(input.receipts[0].Phase) {
		return "", false, nil
	}
	if input.discussionOmitted {
		return "", false, nil
	}
	recovery := tracker.NativeRecovery{Issue: plan.Issue}
	var content *eventstore.Content
	if d.DetailsFor != nil {
		if store := d.DetailsFor(ctx); store != nil {
			content = eventstore.NewContent(store)
		}
	}
	if len(input.comments) > 0 {
		if content == nil {
			return "", false, nil
		}
		discussion := make([]tracker.NativeComment, 0, len(input.comments))
		for _, version := range input.commentVersions {
			raw, err := content.CollaborationVersion(ctx, version)
			if err != nil {
				return "", false, err
			}
			var comment tracker.NativeComment
			if err := json.Unmarshal(raw, &comment); err != nil {
				return "", false, err
			}
			discussion = append(discussion, comment)
		}
		slices.Reverse(discussion)
		recovery.Discussion = discussion
	}
	if plan.ChangeFacts != nil && plan.ChangeVersion.ID != "" {
		var detail tracker.ChangeDetail
		for _, row := range plan.ChangeFacts.Evidence {
			humanDiscussion := row.Kind == "discussion" && row.ActorKind == "human" && (row.VersionID == nil || *row.VersionID == "" || *row.VersionID == plan.ChangeVersion.ID)
			changesRequestedReview := row.Kind == "review" && row.Decision == "changes_requested" && row.VersionID != nil && *row.VersionID == plan.ChangeVersion.ID
			if !humanDiscussion && !changesRequestedReview {
				continue
			}
			if content == nil {
				return "", false, nil
			}
			raw, err := content.Evidence(ctx, row)
			if err != nil {
				return "", false, err
			}
			if humanDiscussion {
				var discussion tracker.ChangeDiscussion
				if err := json.Unmarshal(raw, &discussion); err != nil {
					return "", false, err
				}
				detail.Discussion = append(detail.Discussion, discussion)
			} else {
				var review tracker.ChangeReview
				if err := json.Unmarshal(raw, &review); err != nil {
					return "", false, err
				}
				detail.Reviews = append(detail.Reviews, review)
			}
		}
		recovery.ChangeDetail = &detail
	}
	reviewState := tracker.NativeStepReviewState(recovery)
	if plan.Descriptor.Gates.PlanEnabled {
		policyID := cmp.Or(plan.Policy.PolicyID, input.receipts[0].PolicyID)
		if idx := slices.IndexFunc(input.receipts, func(r tracker.NativePhaseReceipt) bool {
			return r.Phase == "plan" && (policyID == "" || r.PolicyID == policyID)
		}); idx >= 0 {
			reviewState += input.receipts[idx].InputDigest
		}
	}
	return reviewState, true, nil
}

func (d Deps) resolveClaimNextRequirement(
	ctx context.Context,
	r tenantstore.Reader,
	scope hubscope.NativeScope,
	resolver *runner.BoardIdentityResolver,
	configured bool,
	plan hubrecords.NativeClaimPlan,
	request tracker.NativeClaim,
	landing bool,
) (providercapacity.Requirement, bool, bool, error) {
	var input candidatePhaseInput
	if !landing {
		var err error
		input, err = readCandidatePhaseInput(ctx, r, scope.Project, plan.Item.NativeID, plan.Item.ID)
		if err != nil {
			return providercapacity.Requirement{}, false, false, err
		}
	}
	claimPlan := plan
	if len(input.receipts) > 0 && claimPlan.ChangeFacts == nil && claimPlan.ChangeRecord.ID != "" && !tracker.IsPlanPhase(input.receipts[0].Phase) {
		plans := []hubrecords.NativeClaimPlan{claimPlan}
		if err := readNativeClaimChangeFactsForPlans(ctx, r, scope, plans, map[int64]candidatePhaseInput{plan.Item.ID: input}); err != nil {
			return providercapacity.Requirement{}, false, false, err
		}
		claimPlan = plans[0]
	}
	reviewState, reviewStateKnown, err := d.hydratePhaseReviewState(ctx, claimPlan, input)
	if err != nil {
		return providercapacity.Requirement{}, false, false, err
	}
	dueReq, hasDueReq, resumedFromReceipt := resolveNextProviderRequirement(resolver, configured, claimPlan, request, input.receipts, reviewState, reviewStateKnown, landing, true)
	return dueReq, hasDueReq, resumedFromReceipt, nil
}

func evaluateProviderReportEligibility(
	requirement providercapacity.Requirement,
	reports []providercapacity.Report,
	outages []providercapacity.Outage,
	now time.Time,
) (CandidateEligibilityDecision, bool) {
	index := slices.IndexFunc(reports, func(report providercapacity.Report) bool {
		return report.Supports(requirement)
	})
	if index < 0 {
		return CandidateEligibilityDecision{
			ReasonCode: "provider_incompatible",
			Reason:     "Runner does not advertise the selected backend",
		}, false
	}
	selected := reports[index]
	if selected.AccountStateValue() == "signed_out" {
		return CandidateEligibilityDecision{
			ReasonCode: "provider_incompatible",
			Reason:     "Runner reported that the selected backend is not signed in",
		}, false
	}
	if outage, matched := providercapacity.SelectMatchingOutageForReport(outages, selected); matched {
		evaluated := outage.EvaluateProbe(now)
		if !evaluated.ProbeEligible {
			return CandidateEligibilityDecision{
				ReasonCode: "provider_capacity",
				Reason:     evaluated.ProbeExplanation,
			}, false
		}
	}
	return CandidateEligibilityDecision{Eligible: true}, true
}

func readCandidatePhaseInput(ctx context.Context, r tenantstore.Reader, project tracker.ProjectID, nativeID tracker.NativeWorkItemID, issueID int64) (candidatePhaseInput, error) {
	phaseReader, ok := r.(leasestore.PhaseReceiptReader)
	if !ok || issueID <= 0 {
		return candidatePhaseInput{}, nil
	}
	receipts, err := phaseReader.RecentPhaseReceipts(ctx, project, issueID)
	if err != nil {
		return candidatePhaseInput{}, err
	}
	if len(receipts) == 0 {
		return candidatePhaseInput{}, nil
	}
	input := candidatePhaseInput{receipts: receipts}
	if tracker.IsPlanPhase(receipts[0].Phase) {
		return input, nil
	}
	kept := 0
	latestMachine := false
	beforeSequence := int64(1<<63 - 1)
	commentScanComplete := false
	for range ClaimPreparationLimit {
		page, err := r.SelectComments(ctx, project, nativeID, beforeSequence, true, corestore.MaxPageSize)
		if err != nil {
			return candidatePhaseInput{}, err
		}
		for _, comment := range page {
			if comment.ActorKind == "machine" && hubapi.StringValue(comment.ProvenanceProvider) == "progress-check" {
				continue
			}
			isHuman := comment.ActorKind == "human" || hubapi.StringValue(comment.EditedByKind) == "human"
			keep := isHuman || !latestMachine
			if comment.ActorKind != "human" {
				latestMachine = true
			}
			if keep {
				kept++
				if kept == 33 {
					input.discussionOmitted = true
					break
				}
				if isHuman && !comment.Deleted {
					input.comments = append(input.comments, comment)
				}
			}
		}
		if input.discussionOmitted || len(page) < corestore.MaxPageSize {
			commentScanComplete = true
			break
		}
		beforeSequence = page[len(page)-1].Sequence
	}
	if !commentScanComplete {
		input.discussionOmitted = true
	}
	if input.discussionOmitted {
		input.comments = nil
		return input, nil
	}
	if len(input.comments) > 0 {
		input.commentVersions = make([]eventstore.CollaborationVersion, len(input.comments))
		for i, comment := range input.comments {
			input.commentVersions[i], err = r.CollaborationVersion(ctx, comment.ID, comment.Revision)
			if err != nil {
				return candidatePhaseInput{}, err
			}
		}
	}
	return input, nil
}

func readCandidatePhaseInputs(ctx context.Context, r tenantstore.Reader, project tracker.ProjectID, plans []hubrecords.NativeClaimPlan) (map[int64]candidatePhaseInput, error) {
	result := make(map[int64]candidatePhaseInput)
	if _, ok := r.(leasestore.PhaseReceiptReader); !ok {
		return result, nil
	}
	for _, plan := range plans {
		if plan.Replay != nil || plan.Item.ID <= 0 || hubapi.StringsEqualFold(plan.Candidate.State, "Merging") || plan.LandingPending {
			continue
		}
		input, err := readCandidatePhaseInput(ctx, r, project, plan.Item.NativeID, plan.Item.ID)
		if err != nil {
			return nil, err
		}
		if len(input.receipts) > 0 {
			result[plan.Item.ID] = input
		}
	}
	return result, nil
}

func readNativeClaimChangeFactsForPlans(
	ctx context.Context,
	r tenantstore.Reader,
	scope hubscope.NativeScope,
	plans []hubrecords.NativeClaimPlan,
	phaseInputs map[int64]candidatePhaseInput,
) error {
	ids := []string{}
	seen := map[string]bool{}
	for _, plan := range plans {
		if plan.ChangeRecord.ID == "" || plan.ChangeFacts != nil || seen[plan.ChangeRecord.ID] {
			continue
		}
		landing := hubapi.StringsEqualFold(plan.Candidate.State, "Merging") || plan.LandingPending
		receipted := false
		if !landing {
			if input := phaseInputs[plan.Item.ID]; len(input.receipts) > 0 && !tracker.IsPlanPhase(input.receipts[0].Phase) {
				receipted = true
			}
		}
		if landing || receipted {
			seen[plan.ChangeRecord.ID] = true
			ids = append(ids, plan.ChangeRecord.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	reader, ok := r.(tenantstore.ClaimChangeRowsReader)
	if !ok {
		return hubapi.NativeRunEventStorageUnavailable()
	}
	rows, err := reader.ClaimChangeRows(ctx, scope.Project, ids)
	if err != nil {
		return err
	}
	for i := range plans {
		if row, ok := rows[plans[i].ChangeRecord.ID]; ok {
			row.VersionObservations = plans[i].Observations
			plans[i].ChangeFacts = &row
		}
	}
	return nil
}
