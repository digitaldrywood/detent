package claimapi

import (
	"github.com/digitaldrywood/detent/internal/hubserver/claimsource"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

type CandidateEligibilityInput struct {
	Plan                     hubrecords.NativeClaimPlan
	Contract                 ContractEvaluation
	Requirements             *policy.Requirements
	RunnerID                 string
	MachineID                string
	RunnerTags               []string
	Source                   hubrecords.ClaimSourceFacts
	CheckSource              bool
	LandingRequired          bool
	LandingReadyKnown        bool
	LandingReady             bool
	LandingCapacityChecked   bool
	LandingCapacityAvailable bool
	LandingCapacityUnknown   bool
	LocalChecks              runnerauth.LocalChecks
	SelectedBackend          string
	SkipDispositionCheck     bool
}

type CandidateEligibilityDecision struct {
	Eligible   bool
	ReasonCode string
	Reason     string
}

func EvaluateCandidateEligibility(input CandidateEligibilityInput) CandidateEligibilityDecision {
	if input.Requirements != nil {
		if err := input.Requirements.Match(input.RunnerID, input.MachineID, input.RunnerTags); err != nil {
			return CandidateEligibilityDecision{ReasonCode: "selector_no_match", Reason: err.Error()}
		}
	}
	if !input.SkipDispositionCheck && input.Plan.Replay == nil {
		if NativeClaimAnswerRequired(input.Plan) && input.Plan.LatestAttempt.ClaimDisposition == nil {
			return CandidateEligibilityDecision{ReasonCode: "missing_claim_disposition", Reason: "Latest attempt is missing required claim disposition"}
		}
		if NativeClaimDispatchSatisfied(input.Plan) {
			return CandidateEligibilityDecision{ReasonCode: "no_claimable_work", Reason: "Current dispatch is already satisfied"}
		}
	}
	if !input.Contract.Allowed {
		code := input.Contract.ReasonCode
		if code == "" {
			code = "no_claimable_work"
		}
		return CandidateEligibilityDecision{ReasonCode: code, Reason: input.Contract.Reason}
	}
	landing := input.LandingRequired || hubapi.StringsEqualFold(input.Plan.Candidate.State, "Merging") || input.Plan.LandingPending
	if landing {
		ready := input.Plan.ChangeReady
		if input.LandingReadyKnown {
			ready = input.LandingReady
		}
		if !ready {
			return CandidateEligibilityDecision{ReasonCode: "no_claimable_work", Reason: "Current Change version is not ready for native landing"}
		}
	}
	if input.Plan.Replay == nil && input.SelectedBackend != "" && input.LocalChecks.BackendSignedOut(input.SelectedBackend) {
		return CandidateEligibilityDecision{ReasonCode: "provider_incompatible", Reason: "Runner reported that the selected backend is not signed in"}
	}
	if input.LandingCapacityChecked && !input.LandingCapacityAvailable {
		if input.LandingCapacityUnknown {
			return CandidateEligibilityDecision{ReasonCode: "landing_capacity_unknown", Reason: "Project landing capacity cannot be determined without the incoming ceiling"}
		}
		return CandidateEligibilityDecision{ReasonCode: "landing_capacity", Reason: "Project landing capacity is full"}
	}
	if input.CheckSource && input.Source.Loaded {
		if allowed, reason := claimsource.Allowed(input.Source, input.MachineID, input.RunnerID); !allowed {
			return CandidateEligibilityDecision{ReasonCode: "source_unavailable", Reason: reason}
		}
	}
	return CandidateEligibilityDecision{Eligible: true}
}
