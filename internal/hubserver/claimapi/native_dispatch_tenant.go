package claimapi

import (
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
)

func NativeClaimAnswerRequired(plan hubrecords.NativeClaimPlan) bool {
	if identity := plan.LatestAttempt.Identity.Execution; plan.Policy.Compatibility != nil &&
		plan.Policy.Compatibility.PlanEnabled && identity != nil && identity.Role == "plan" {
		return false
	}
	return !hubapi.StringsEqualFold(plan.Candidate.State, "Rework") && plan.LatestAttemptFound && plan.LatestAttempt.Status == "succeeded" && plan.LatestAttempt.WorkItemRevision >= plan.Item.Revision && plan.LatestAttempt.DispatchGeneration >= plan.Item.DispatchGeneration && !plan.LandingPending && !hubapi.StringsEqualFold(plan.Candidate.State, "Merging")
}

func NativeClaimDispatchSatisfied(plan hubrecords.NativeClaimPlan) bool {
	if !NativeClaimAnswerRequired(plan) {
		return false
	}
	latest := plan.LatestAttempt
	if latest.ClaimDisposition == nil {
		return false
	}
	switch *latest.ClaimDisposition {
	case "human_action", "recorded_acceptance":
		return true
	case "":
		return plan.Item.DispatchRequestedAt != nil && latest.VerdictDisposition != nil && *latest.VerdictDisposition == "landed"
	}
	return false
}
