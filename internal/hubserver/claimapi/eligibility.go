package claimapi

import (
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

type CandidateEligibilityInput struct {
	Plan                     hubrecords.NativeClaimPlan
	Contract                 ContractEvaluation
	Requirements             *policy.Requirements
	RunnerID                 string
	MachineID                string
	RunnerTags               []string
	LandingRequired          bool
	LandingReadyKnown        bool
	LandingReady             bool
	LandingCapacityChecked   bool
	LandingCapacityAvailable bool
	LandingCapacityUnknown   bool
	LocalChecks              runnerauth.LocalChecks
	SelectedBackend          string
	ProviderRequirement      *providercapacity.Requirement
	ProviderReports          []providercapacity.Report
	ProviderOutages          []providercapacity.Outage
	Now                      time.Time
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
	if input.Plan.Replay == nil {
		backend := input.SelectedBackend
		if backend == "" && input.ProviderRequirement != nil {
			backend = input.ProviderRequirement.Backend
		}
		if backend != "" && input.LocalChecks.BackendSignedOut(backend) {
			return CandidateEligibilityDecision{ReasonCode: "provider_incompatible", Reason: "Runner reported that the selected backend is not signed in"}
		}
		if input.ProviderRequirement != nil && len(input.ProviderReports) > 0 {
			if decision, ok := evaluateProviderReportEligibility(*input.ProviderRequirement, input.ProviderReports, input.ProviderOutages, input.Now); !ok {
				return decision
			}
		}
	}
	if input.LandingCapacityChecked && !input.LandingCapacityAvailable {
		if input.LandingCapacityUnknown {
			return CandidateEligibilityDecision{ReasonCode: "landing_capacity_unknown", Reason: "Project landing capacity cannot be determined without the incoming ceiling"}
		}
		return CandidateEligibilityDecision{ReasonCode: "landing_capacity", Reason: "Project landing capacity is full"}
	}
	return CandidateEligibilityDecision{Eligible: true}
}
