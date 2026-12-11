package claimapi

import (
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestEvaluateCandidateEligibility(t *testing.T) {
	t.Parallel()
	allowedContract := ContractEvaluation{Allowed: true}
	reqTags := policy.Requirements{RequiredTags: []string{"gpu"}}
	humanAction := "human_action"
	progress := "progress"
	for _, tc := range []struct {
		name           string
		input          CandidateEligibilityInput
		wantEligible   bool
		wantReasonCode string
	}{
		{
			name: "eligible candidate passes",
			input: CandidateEligibilityInput{
				Contract: allowedContract,
			},
			wantEligible: true,
		},
		{
			name: "selector mismatch fails",
			input: CandidateEligibilityInput{
				Contract:     allowedContract,
				Requirements: &reqTags,
				RunnerID:     "runner_1",
				MachineID:    "machine_1",
				RunnerTags:   []string{"cpu"},
			},
			wantReasonCode: "selector_no_match",
		},
		{
			name: "missing claim disposition is isolated instead of 503",
			input: CandidateEligibilityInput{
				Contract: allowedContract,
				Plan: hubrecords.NativeClaimPlan{
					Candidate:          claimstore.Candidate{State: "Todo"},
					Item:               corestore.WorkItem{Revision: 2, DispatchGeneration: 1},
					LatestAttemptFound: true,
					LatestAttempt: leasestore.Attempt{
						Status:             "succeeded",
						WorkItemRevision:   2,
						DispatchGeneration: 1,
						ClaimDisposition:   nil,
					},
				},
			},
			wantReasonCode: "missing_claim_disposition",
		},
		{
			name: "satisfied dispatch is skipped",
			input: CandidateEligibilityInput{
				Contract: allowedContract,
				Plan: hubrecords.NativeClaimPlan{
					Candidate:          claimstore.Candidate{State: "Todo"},
					Item:               corestore.WorkItem{Revision: 2, DispatchGeneration: 1},
					LatestAttemptFound: true,
					LatestAttempt: leasestore.Attempt{
						Status:             "succeeded",
						WorkItemRevision:   2,
						DispatchGeneration: 1,
						ClaimDisposition:   &humanAction,
					},
				},
			},
			wantReasonCode: "no_claimable_work",
		},
		{
			name: "progress disposition remains eligible",
			input: CandidateEligibilityInput{
				Contract: allowedContract,
				Plan: hubrecords.NativeClaimPlan{
					Candidate:          claimstore.Candidate{State: "Todo"},
					Item:               corestore.WorkItem{Revision: 2, DispatchGeneration: 1},
					LatestAttemptFound: true,
					LatestAttempt: leasestore.Attempt{
						Status:             "succeeded",
						WorkItemRevision:   2,
						DispatchGeneration: 1,
						ClaimDisposition:   &progress,
					},
				},
			},
			wantEligible: true,
		},
		{
			name: "unsatisfied issue contract fails",
			input: CandidateEligibilityInput{
				Contract: ContractEvaluation{Allowed: false, ReasonCode: "issue_contract_unsatisfied", Reason: "missing contract"},
			},
			wantReasonCode: "issue_contract_unsatisfied",
		},
		{
			name: "unready landing fails",
			input: CandidateEligibilityInput{
				Contract:        allowedContract,
				LandingRequired: true,
				Plan:            hubrecords.NativeClaimPlan{ChangeReady: false},
			},
			wantReasonCode: "no_claimable_work",
		},
		{
			name: "signed out backend fails",
			input: CandidateEligibilityInput{
				Contract:        allowedContract,
				SelectedBackend: "codex",
				LocalChecks: runnerauth.LocalChecks{
					BackendSignIn: []runnerauth.BackendSignIn{{ID: "codex", Status: runnerauth.BackendSignInFailed}},
				},
			},
			wantReasonCode: "provider_incompatible",
		},
		{
			name: "full landing capacity fails",
			input: CandidateEligibilityInput{
				Contract:                 allowedContract,
				LandingCapacityChecked:   true,
				LandingCapacityAvailable: false,
			},
			wantReasonCode: "landing_capacity",
		},
		{
			name: "unknown landing capacity fails with unknown code",
			input: CandidateEligibilityInput{
				Contract:                 allowedContract,
				LandingCapacityChecked:   true,
				LandingCapacityAvailable: false,
				LandingCapacityUnknown:   true,
			},
			wantReasonCode: "landing_capacity_unknown",
		},
		{
			name: "unavailable legacy source fails",
			input: CandidateEligibilityInput{
				Contract:    allowedContract,
				RunnerID:    "runner_other",
				MachineID:   "machine_other",
				CheckSource: true,
				Source: hubrecords.ClaimSourceFacts{
					Loaded:         true,
					ChangeID:       "chg_1",
					VersionID:      "ver_1",
					VersionMachine: "machine_owner",
					VersionRunner:  "runner_owner",
				},
			},
			wantReasonCode: "source_unavailable",
		},
		{
			name: "durable Hub source allows any runner",
			input: CandidateEligibilityInput{
				Contract:    allowedContract,
				RunnerID:    "runner_other",
				MachineID:   "machine_other",
				CheckSource: true,
				Source: hubrecords.ClaimSourceFacts{
					Loaded:        true,
					ChangeID:      "chg_1",
					VersionID:     "ver_1",
					VersionStored: true,
				},
			},
			wantEligible: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := EvaluateCandidateEligibility(tc.input)
			if got.Eligible != tc.wantEligible || got.ReasonCode != tc.wantReasonCode {
				t.Fatalf("EvaluateCandidateEligibility() = %+v, want eligible=%t code=%q", got, tc.wantEligible, tc.wantReasonCode)
			}
		})
	}
}

func TestCompositeDispatchCursor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                 string
		org, project, runner string
		want                 string
	}{
		{"org only when scoped revisions are zero", "wait_1:3", "wait_1:0", "wait_1:0", "wait_1:3"},
		{"includes scoped project revision", "wait_1:3", "wait_1:2", "wait_1:0", "wait_1:3|p:2|r:0"},
		{"includes scoped runner revision", "wait_1:0", "wait_1:0", "wait_1:5", "wait_1:0|p:0|r:5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := compositeDispatchCursor(tc.org, tc.project, tc.runner); got != tc.want {
				t.Fatalf("compositeDispatchCursor(%q, %q, %q) = %q, want %q", tc.org, tc.project, tc.runner, got, tc.want)
			}
		})
	}
	if ProjectDispatchNotificationKey(tracker.OrganizationID("org_a"), tracker.ProjectID("prj_1")) == ProjectDispatchNotificationKey(tracker.OrganizationID("org_a"), tracker.ProjectID("prj_2")) {
		t.Fatal("distinct projects produced identical dispatch notification keys")
	}
	if RunnerDispatchNotificationKey(tracker.OrganizationID("org_a"), "run_1") == RunnerDispatchNotificationKey(tracker.OrganizationID("org_a"), "run_2") {
		t.Fatal("distinct runners produced identical dispatch notification keys")
	}
}
