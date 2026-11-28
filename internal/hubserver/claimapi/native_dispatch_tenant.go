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

func VerdictContinues(nextStep, disposition *string) bool {
	return nextStep != nil && *nextStep != "" && (disposition == nil || *disposition == "")
}

func NativeClaimDispatchSatisfied(plan hubrecords.NativeClaimPlan) bool {
	if !NativeClaimAnswerRequired(plan) || plan.LatestAttempt.ClaimDisposition == nil || *plan.LatestAttempt.ClaimDisposition == "progress" {
		return false
	}
	if *plan.LatestAttempt.ClaimDisposition != "" {
		return true
	}
	return plan.Item.DispatchRequestedAt != nil && !VerdictContinues(plan.LatestAttempt.VerdictNextStep, plan.LatestAttempt.VerdictDisposition)
}
