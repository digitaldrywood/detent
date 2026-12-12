package claimapi

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/providercapacity"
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

type fullCapacityFakeRepo struct {
	tenantstore.Repository
	writer tenantstore.Writer
}

func (f fullCapacityFakeRepo) WriteTenant(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Writer) error) error {
	return fn(f.writer)
}

type fullCapacityFakeWriter struct {
	tenantstore.Writer
	identity      runnerstore.Identity
	machine       leasestore.Machine
	usage         claimstore.CapacityUsage
	graphLockCall int
}

func (w *fullCapacityFakeWriter) RunnerIdentityByCredential(context.Context, string) (runnerstore.Identity, error) {
	return w.identity, nil
}

func (w *fullCapacityFakeWriter) RunnerBackendIsolation(context.Context, string) (isolation.Report, error) {
	return isolation.Report{"codex": {isolation.NativeTrusted}}, nil
}

func (w *fullCapacityFakeWriter) RunnerProjectAuthorized(context.Context, string, tracker.ProjectID, time.Time) (bool, error) {
	return true, nil
}

func (w *fullCapacityFakeWriter) Machine(context.Context, string) (leasestore.Machine, error) {
	return w.machine, nil
}

func (w *fullCapacityFakeWriter) ClaimCapacityUsage(context.Context, string, string, tracker.ProjectID, time.Time) (claimstore.CapacityUsage, error) {
	return w.usage, nil
}

func (w *fullCapacityFakeWriter) LockRelationshipGraph(context.Context) error {
	w.graphLockCall++
	return errors.New("unexpected relationship graph lock on full capacity poll")
}

func TestClaimFullCapacityShortCircuitsBeforeRelationshipLock(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	org := tracker.OrganizationID("org_full")
	project := tracker.ProjectID("prj_full")
	identity := runnerstore.Identity{
		OrganizationID:   org,
		TokenID:          "tok_1",
		RunnerID:         "runner_1",
		MachineID:        "machine_1",
		State:            "active",
		ExpiresAt:        now.Add(time.Hour),
		LastHeartbeatAt:  now,
		Operations:       []string{runnerauth.Claim},
		CapacityLimit:    2,
		ReportedCapacity: 2,
		IsolationTier:    isolation.NativeTrusted,
		CapacityConfig:   &runnerauth.CapacityConfig{LocalLimit: 2, ClientLimit: 2, RuntimeLimit: 2, ObservedAt: now},
	}
	writer := &fullCapacityFakeWriter{
		identity: identity,
		machine:  leasestore.Machine{ID: "machine_1", Capacity: 2},
		usage:    claimstore.CapacityUsage{Host: 2, Runner: 2, Project: 2},
	}
	details := &memoryClaimDetails{objects: map[string][]byte{}}
	deps := Deps{
		Repository: fullCapacityFakeRepo{writer: writer},
		Now:        func() time.Time { return now },
		Logger:     slog.New(slog.DiscardHandler),
		DetailsFor: func(context.Context) attachment.DetailStore { return details },
		AuthorizeAccess: func(context.Context, accessstore.Reader, hubscope.NativeScope, bool) error {
			return nil
		},
		EvaluateContract: func(hubrecords.NativeClaimPlan) (ContractEvaluation, error) {
			return ContractEvaluation{Allowed: true}, nil
		},
		ValidateRunnerVersion: func(string) error { return nil },
	}
	scope := hubscope.NativeScope{
		Organization: org,
		Project:      project,
	}
	scope.Credential.ID = "tok_1"
	scope.Credential.Runner.RunnerID = "runner_1"
	scope.Credential.Runner.MachineID = "machine_1"
	plan := hubrecords.NativeClaimPlan{
		Candidate: claimstore.Candidate{WorkItemID: "wi_1", State: "Todo"},
		Item:      corestore.WorkItem{ID: 1, NativeID: "wi_1", Revision: 1},
		Source:    hubrecords.ClaimSourceFacts{Loaded: true},
	}
	_, err := deps.claimNativeIssueTenantWithPlan(t.Context(), scope, tracker.NativeClaim{MachineID: "machine_1"}, time.Minute, now, plan, nil, false)
	if !errors.Is(err, ErrNoClaimableWork) {
		t.Fatalf("claimNativeIssueTenantWithPlan() error = %v, want ErrNoClaimableWork", err)
	}
	if writer.graphLockCall != 0 {
		t.Fatalf("LockRelationshipGraph called %d times on full-capacity poll, want 0", writer.graphLockCall)
	}
}

func TestProviderReportsDispatchEqualEffectiveState(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	base := providercapacity.Report{
		Provider:     "openai",
		Backend:      "codex",
		AccountAlias: "default",
		Models:       []string{"gpt-5"},
		Availability: "available",
		ObservedAt:   now.Add(-10 * time.Second),
	}
	stale := base
	stale.ObservedAt = now.Add(-(providercapacity.MaxAge + 10*time.Second))
	freshLater := base
	freshLater.ObservedAt = now
	if !providerReportsDispatchEqual([]providercapacity.Report{base}, []providercapacity.Report{freshLater}, now) {
		t.Fatal("providerReportsDispatchEqual() returned false for two fresh reports with identical normalized fields")
	}
	if providerReportsDispatchEqual([]providercapacity.Report{stale}, []providercapacity.Report{freshLater}, now) {
		t.Fatal("providerReportsDispatchEqual() ignored stale-to-fresh effective state transition")
	}
}
