package phaserecovery

import (
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/failureattribution"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestMustImplementAndTurnResume(t *testing.T) {
	t.Parallel()
	baseTime := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	head := "1111111111111111111111111111111111111111"
	policyID := "pol-1"

	baseRecovery := func() tracker.NativeRecovery {
		r := tracker.NativeRecovery{
			Lease: tracker.NativeLease{PolicyID: policyID},
			Attempts: []tracker.NativeAttempt{
				{
					NativeRunData: tracker.NativeRunData{
						AttemptID: "att-1",
						Steps: []tracker.NativeStepReceipt{
							{
								Step:           "agent_turn",
								PolicyID:       policyID,
								CompletedAt:    baseTime,
								CompletionBody: "done",
								Source:         tracker.NativeCheckpoint{HeadSHA: head, WorkspaceDigest: "digest-1"},
							},
						},
					},
					Status:    "interrupted",
					UpdatedAt: baseTime,
				},
			},
			ChangeDetail: &tracker.ChangeDetail{
				Change: tracker.ChangeRequest{ID: "chg-1", CurrentVersion: "ver-1"},
				Versions: []tracker.ChangeVersion{
					{ID: "ver-1", ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: head}, CreatedAt: baseTime},
				},
			},
		}
		r.Attempts[0].Steps[0].ReviewState = tracker.NativeStepReviewState(r)
		r.Attempts[0].Steps[0].ReviewEpoch = tracker.NativeStepReviewEpoch(r)
		return r
	}

	phase := tracker.NativePhaseReceipt{AttemptID: "att-1", HeadSHA: head, PolicyID: policyID}
	completed := func(body string) bool { return body == "done" }

	tests := []struct {
		name            string
		mutate          func(*tracker.NativeRecovery)
		criteriaChanged bool
		wantMustImpl    bool
		wantTurnResume  bool
		wantPhaseResume bool
	}{
		{
			name:            "crash between push and finish resumes without reimplementing",
			mutate:          func(*tracker.NativeRecovery) {},
			wantMustImpl:    false,
			wantTurnResume:  true,
			wantPhaseResume: true,
		},
		{
			name: "human comment after attempt schedules implementation on same SHA",
			mutate: func(r *tracker.NativeRecovery) {
				r.Discussion = []tracker.NativeComment{
					{
						Actor:     tracker.Actor{Kind: "human", PrincipalID: "user-1"},
						Body:      "Please handle empty input too.",
						CreatedAt: baseTime.Add(time.Minute),
					},
				}
			},
			wantMustImpl:    true,
			wantTurnResume:  false,
			wantPhaseResume: false,
		},
		{
			name: "rejected review on unchanged SHA schedules implementation",
			mutate: func(r *tracker.NativeRecovery) {
				r.ChangeDetail.Reviews = []tracker.ChangeReview{
					{
						VersionID: "ver-1",
						Decision:  "changes_requested",
						Validator: &gate.ValidatorResult{Verdict: gate.ValidatorVerdictRework},
					},
				}
			},
			wantMustImpl:    true,
			wantTurnResume:  false,
			wantPhaseResume: false,
		},
		{
			name:            "changed criteria on unchanged SHA schedules implementation",
			mutate:          func(*tracker.NativeRecovery) {},
			criteriaChanged: true,
			wantMustImpl:    true,
			wantTurnResume:  true,
			wantPhaseResume: true,
		},
		{
			name: "rejection superseded by later pass of same kind does not force implementation",
			mutate: func(r *tracker.NativeRecovery) {
				r.ChangeDetail.Reviews = []tracker.ChangeReview{
					{
						VersionID: "ver-1",
						Decision:  "changes_requested",
						Validator: &gate.ValidatorResult{Verdict: gate.ValidatorVerdictRework},
					},
					{
						VersionID: "ver-1",
						Decision:  "approved",
						Validator: &gate.ValidatorResult{Verdict: gate.ValidatorVerdictPass},
					},
				}
				r.Attempts[0].Steps[0].ReviewState = tracker.NativeStepReviewState(*r)
				r.Attempts[0].Steps[0].ReviewEpoch = tracker.NativeStepReviewEpoch(*r)
			},
			wantMustImpl:    false,
			wantTurnResume:  true,
			wantPhaseResume: true,
		},
		{
			name: "historical security audit rejection does not force implementation",
			mutate: func(r *tracker.NativeRecovery) {
				r.ChangeDetail.Reviews = []tracker.ChangeReview{
					{
						VersionID:     "ver-1",
						Decision:      "changes_requested",
						SecurityAudit: &tracker.SecurityAuditReview{Verdict: "rework"},
					},
				}
				r.Attempts[0].Steps[0].ReviewState = tracker.NativeStepReviewState(*r)
				r.Attempts[0].Steps[0].ReviewEpoch = tracker.NativeStepReviewEpoch(*r)
			},
			wantMustImpl:    false,
			wantTurnResume:  true,
			wantPhaseResume: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			recovery := baseRecovery()
			tt.mutate(&recovery)
			if got := MustImplement(recovery, baseTime, false, false, tt.criteriaChanged); got != tt.wantMustImpl {
				t.Fatalf("MustImplement() = %v, want %v", got, tt.wantMustImpl)
			}
			turn := TurnAttempt(recovery, false, false, completed)
			if (turn != nil) != tt.wantTurnResume {
				t.Fatalf("TurnAttempt() != nil is %v, want %v", turn != nil, tt.wantTurnResume)
			}
			phaseTurn := PhaseTurnAttempt(recovery, phase, completed)
			if (phaseTurn != nil) != tt.wantPhaseResume {
				t.Fatalf("PhaseTurnAttempt() != nil is %v, want %v", phaseTurn != nil, tt.wantPhaseResume)
			}
		})
	}
}

func TestMustImplementRepairResumeDoesNotSuppressUnrelatedRejection(t *testing.T) {
	t.Parallel()
	baseTime := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	recovery := tracker.NativeRecovery{
		Issue: tracker.NativeIssue{DependencyReady: true},
		ChangeDetail: &tracker.ChangeDetail{
			Change: tracker.ChangeRequest{ID: "chg-1", CurrentVersion: "ver-1"},
			Versions: []tracker.ChangeVersion{
				{ID: "ver-1", CreatedAt: baseTime},
			},
			Reviews: []tracker.ChangeReview{
				{
					VersionID:          "ver-1",
					Decision:           "changes_requested",
					RepairDependencies: []tracker.NativeWorkItemID{"wi_dep"},
					Validator: &gate.ValidatorResult{
						Verdict: gate.ValidatorVerdictRework,
					},
				},
				{
					VersionID:            "ver-1",
					Decision:             "changes_requested",
					ImplementationReview: &gate.ValidatorResult{Verdict: gate.ValidatorVerdictRework},
				},
			},
		},
	}
	if !MustImplement(recovery, baseTime, true, false, false) {
		t.Fatal("MustImplement() = false, want true when unrelated implementation review rejection remains open")
	}
	summaryOnly := tracker.NativeRecovery{
		Issue: tracker.NativeIssue{DependencyReady: true},
		ChangeDetail: &tracker.ChangeDetail{
			Change:  tracker.ChangeRequest{ID: "chg-1", CurrentVersion: "ver-1"},
			Summary: tracker.ChangeSummary{NativeReview: "changes_requested"},
		},
	}
	if !MustImplement(summaryOnly, baseTime, true, false, false) {
		t.Fatal("MustImplement() = false, want true when summary is changes_requested without proven resolved repair rejection")
	}
	baseSHA := "1111111111111111111111111111111111111111"
	headSHA := "2222222222222222222222222222222222222222"
	diag := "source.go:4:2: independent failure"
	cmd := gate.CommandResult{
		Command:          "check-source",
		HeadSHA:          headSHA,
		ExitCode:         1,
		Output:           diag,
		FinishedAt:       baseTime,
		BaseReproduction: &failureattribution.Observation{Command: "check-source", HeadSHA: baseSHA, ExitCode: 1, Output: diag, Complete: true},
	}
	validatorResult := &gate.ValidatorResult{
		Verdict:  gate.ValidatorVerdictRework,
		BaseSHA:  baseSHA,
		HeadSHA:  headSHA,
		Findings: []gate.Finding{{Severity: "p1", Body: diag, CheckCommand: cmd.Command, CheckDiagnostic: diag}},
		Commands: []gate.CommandResult{cmd},
	}
	gate.NormalizeAttribution(validatorResult)
	resolvedOnly := tracker.NativeRecovery{
		Issue: tracker.NativeIssue{
			DependencyReady: true,
			Blockers:        []tracker.NativeDependency{{ID: "wi_dep", State: "Done", Terminal: true}},
		},
		ChangeDetail: &tracker.ChangeDetail{
			Change: tracker.ChangeRequest{ID: "chg-1", CurrentVersion: "ver-1"},
			Reviews: []tracker.ChangeReview{
				{
					VersionID:          "ver-1",
					Decision:           "changes_requested",
					RepairDependencies: []tracker.NativeWorkItemID{"wi_dep"},
					Validator:          validatorResult,
				},
			},
		},
	}
	if MustImplement(resolvedOnly, baseTime, true, false, false) {
		t.Fatal("MustImplement() = true, want false when only resolved independent validator repair is present")
	}
	combined := resolvedOnly
	detailCopy := *resolvedOnly.ChangeDetail
	detailCopy.Summary.NativeReview = "changes_requested"
	combined.ChangeDetail = &detailCopy
	if !MustImplement(combined, baseTime, true, false, false) {
		t.Fatal("MustImplement() = false, want true when Summary.NativeReview is changes_requested alongside terminal independent validator repair")
	}
}

func TestMustImplementPerPrincipalReviewsAndUndatedReceipt(t *testing.T) {
	t.Parallel()
	baseTime := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	tests := []struct {
		name     string
		recovery tracker.NativeRecovery
		since    time.Time
		want     bool
	}{
		{
			name: "second reviewer approval does not clear first reviewer changes_requested",
			recovery: tracker.NativeRecovery{
				ChangeDetail: &tracker.ChangeDetail{
					Change: tracker.ChangeRequest{ID: "chg-1", CurrentVersion: "ver-1"},
					Summary: tracker.ChangeSummary{
						NativeReview: "changes_requested",
					},
					Reviews: []tracker.ChangeReview{
						{VersionID: "ver-1", Actor: tracker.Actor{PrincipalID: "reviewer-1"}, Decision: "changes_requested"},
						{VersionID: "ver-1", Actor: tracker.Actor{PrincipalID: "reviewer-2"}, Decision: "approved"},
					},
				},
			},
			since: baseTime,
			want:  true,
		},
		{
			name: "second reviewer comment does not clear first reviewer changes_requested",
			recovery: tracker.NativeRecovery{
				ChangeDetail: &tracker.ChangeDetail{
					Change: tracker.ChangeRequest{ID: "chg-1", CurrentVersion: "ver-1"},
					Reviews: []tracker.ChangeReview{
						{VersionID: "ver-1", Actor: tracker.Actor{PrincipalID: "reviewer-1"}, Decision: "changes_requested"},
						{VersionID: "ver-1", Actor: tracker.Actor{PrincipalID: "reviewer-2"}, Decision: "commented"},
					},
				},
			},
			since: baseTime,
			want:  true,
		},
		{
			name: "same reviewer later approval clears their earlier rejection",
			recovery: tracker.NativeRecovery{
				ChangeDetail: &tracker.ChangeDetail{
					Change: tracker.ChangeRequest{ID: "chg-1", CurrentVersion: "ver-1"},
					Reviews: []tracker.ChangeReview{
						{VersionID: "ver-1", Actor: tracker.Actor{PrincipalID: "reviewer-1"}, Decision: "changes_requested"},
						{VersionID: "ver-1", Actor: tracker.Actor{PrincipalID: "reviewer-1"}, Decision: "approved"},
					},
				},
			},
			since: baseTime,
			want:  false,
		},
		{
			name: "undated receipt conservatively invalidates skip when human comment exists",
			recovery: tracker.NativeRecovery{
				Discussion: []tracker.NativeComment{
					{Actor: tracker.Actor{Kind: "human", PrincipalID: "user-1"}, Body: "Clarification", CreatedAt: baseTime},
				},
			},
			since: time.Time{},
			want:  true,
		},
		{
			name:  "undated receipt with no human comments does not force implementation",
			since: time.Time{},
			want:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := MustImplement(tt.recovery, tt.since, false, false, false); got != tt.want {
				t.Fatalf("MustImplement() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCurrentBaseRework(t *testing.T) {
	t.Parallel()
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	diagnostic := "scripts/check-landing.py:12: base gate changed"
	baseObs := &failureattribution.Observation{Command: "make check-landing", HeadSHA: baseSHA, ExitCode: 1, Output: diagnostic, Complete: true}

	for _, tc := range []struct {
		name               string
		recovery           tracker.NativeRecovery
		wantLandingRework  bool
		wantCurrentBaseReq bool
	}{
		{
			name: "ordinary retry without landing or base failure",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{{Status: "failed"}},
			},
		},
		{
			name: "landing conflict requires current base",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{{
					Status: "succeeded",
					NativeRunData: tracker.NativeRunData{
						Runtime: &tracker.NativeRuntimeObservation{
							Landing: &tracker.NativeLandingReceipt{RefusalKind: workspace.LandRefusalConflict},
						},
					},
				}},
			},
			wantLandingRework:  true,
			wantCurrentBaseReq: true,
		},
		{
			name: "landing base_moved with base SHA requires current base",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{{
					Status: "succeeded",
					NativeRunData: tracker.NativeRunData{
						Runtime: &tracker.NativeRuntimeObservation{
							Landing: &tracker.NativeLandingReceipt{RefusalKind: workspace.LandRefusalBaseMoved, BaseSHA: baseSHA},
						},
					},
				}},
			},
			wantLandingRework:  true,
			wantCurrentBaseReq: true,
		},
		{
			name: "landing base_moved without base SHA stays transient",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{{
					Status: "succeeded",
					NativeRunData: tracker.NativeRunData{
						Runtime: &tracker.NativeRuntimeObservation{
							Landing: &tracker.NativeLandingReceipt{RefusalKind: workspace.LandRefusalBaseMoved},
						},
					},
				}},
			},
		},
		{
			name: "landing gate failure attributed to base requires current base",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{{
					Status: "succeeded",
					NativeRunData: tracker.NativeRunData{
						Runtime: &tracker.NativeRuntimeObservation{
							Landing: &tracker.NativeLandingReceipt{
								GateFailed: true,
								Gate: &gate.CommandResult{
									Command:     "make check-landing",
									HeadSHA:     headSHA,
									ExitCode:    1,
									Attribution: failureattribution.Independent,
								},
							},
						},
					},
				}},
			},
			wantLandingRework:  true,
			wantCurrentBaseReq: true,
		},
		{
			name: "landing gate failure classified from base reproduction requires current base",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{{
					Status: "succeeded",
					NativeRunData: tracker.NativeRunData{
						Runtime: &tracker.NativeRuntimeObservation{
							Landing: &tracker.NativeLandingReceipt{
								GateFailed: true,
								Gate: &gate.CommandResult{
									Command:          "make check-landing",
									HeadSHA:          headSHA,
									ExitCode:         1,
									Output:           diagnostic,
									FinishedAt:       time.Unix(200, 0),
									BaseReproduction: baseObs,
								},
							},
						},
					},
				}},
			},
			wantLandingRework:  true,
			wantCurrentBaseReq: true,
		},
		{
			name: "landing gate failure attributed to issue does not require current base",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{{
					Status: "succeeded",
					NativeRunData: tracker.NativeRunData{
						Runtime: &tracker.NativeRuntimeObservation{
							Landing: &tracker.NativeLandingReceipt{
								GateFailed: true,
								Gate: &gate.CommandResult{
									Command:     "make check-landing",
									HeadSHA:     headSHA,
									ExitCode:    1,
									Attribution: failureattribution.Change,
								},
							},
						},
					},
				}},
			},
		},
		{
			name: "intervening failed attempt without newer source preserves landing refusal",
			recovery: tracker.NativeRecovery{
				Change: &tracker.NativeChangeReference{ChangeID: "change_1", VersionID: "version_1", HeadSHA: headSHA},
				Attempts: []tracker.NativeAttempt{
					{
						Status: "succeeded",
						NativeRunData: tracker.NativeRunData{
							AttemptID: "attempt_landing_refusal",
							Runtime: &tracker.NativeRuntimeObservation{
								Landing: &tracker.NativeLandingReceipt{
									ChangeID:   "change_1",
									VersionID:  "version_1",
									HeadSHA:    headSHA,
									GateFailed: true,
									Gate: &gate.CommandResult{
										Command:     "make check-landing",
										HeadSHA:     headSHA,
										ExitCode:    1,
										Attribution: failureattribution.Independent,
									},
								},
							},
						},
					},
					{
						Status: "failed",
						NativeRunData: tracker.NativeRunData{
							AttemptID: "attempt_intervening_fail",
						},
					},
				},
			},
			wantLandingRework:  true,
			wantCurrentBaseReq: true,
		},
		{
			name: "intervening attempt with newer pushed source head preserves current-base verification until target ancestry is checked",
			recovery: tracker.NativeRecovery{
				Change: &tracker.NativeChangeReference{ChangeID: "change_1", VersionID: "version_1", HeadSHA: headSHA},
				Attempts: []tracker.NativeAttempt{
					{
						Status: "succeeded",
						NativeRunData: tracker.NativeRunData{
							AttemptID: "attempt_landing_refusal",
							Runtime: &tracker.NativeRuntimeObservation{
								Landing: &tracker.NativeLandingReceipt{
									ChangeID:   "change_1",
									VersionID:  "version_1",
									HeadSHA:    headSHA,
									GateFailed: true,
									Gate: &gate.CommandResult{
										Command:     "make check-landing",
										HeadSHA:     headSHA,
										ExitCode:    1,
										Attribution: failureattribution.Independent,
									},
								},
							},
						},
					},
					{
						Status: "interrupted",
						NativeRunData: tracker.NativeRunData{
							AttemptID: "attempt_rebased_implement",
							Steps: []tracker.NativeStepReceipt{{
								Step: "agent_turn",
								Source: tracker.NativeCheckpoint{
									HeadSHA: strings.Repeat("c", 40),
								},
							}},
						},
					},
				},
			},
			wantLandingRework:  true,
			wantCurrentBaseReq: true,
		},
		{
			name: "finalization base_moved requires current base",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{{
					Status: "succeeded",
					NativeRunData: tracker.NativeRunData{
						Finalization: &tracker.NativeFinalization{
							VersionCode: workspace.LandRefusalBaseMoved,
						},
					},
				}},
			},
			wantCurrentBaseReq: true,
		},
		{
			name: "intervening failed attempt without newer source preserves finalization base_moved",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{
					{
						Status: "succeeded",
						NativeRunData: tracker.NativeRunData{
							AttemptID: "attempt_base_moved",
							Finalization: &tracker.NativeFinalization{
								HeadSHA:     headSHA,
								VersionCode: workspace.LandRefusalBaseMoved,
							},
						},
					},
					{
						Status: "failed",
						NativeRunData: tracker.NativeRunData{
							AttemptID: "attempt_intervening_fail",
							Finalization: &tracker.NativeFinalization{
								Settled:      true,
								VersionError: "the run's final attempt diff is unavailable",
							},
						},
					},
				},
			},
			wantCurrentBaseReq: true,
		},
		{
			name: "intervening failed attempt on same source head preserves finalization base_moved",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{
					{
						Status: "succeeded",
						NativeRunData: tracker.NativeRunData{
							AttemptID: "attempt_base_moved",
							Finalization: &tracker.NativeFinalization{
								HeadSHA:     headSHA,
								VersionCode: workspace.LandRefusalBaseMoved,
							},
						},
					},
					{
						Status:     "failed",
						Checkpoint: &tracker.NativeCheckpoint{HeadSHA: headSHA},
						NativeRunData: tracker.NativeRunData{
							AttemptID: "attempt_same_head_fail",
						},
					},
				},
			},
			wantCurrentBaseReq: true,
		},
		{
			name: "intervening failed attempt with distinct checkpoint commit on same source head preserves finalization base_moved",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{
					{
						Status: "succeeded",
						NativeRunData: tracker.NativeRunData{
							AttemptID: "attempt_base_moved",
							Finalization: &tracker.NativeFinalization{
								HeadSHA:     headSHA,
								VersionCode: workspace.LandRefusalBaseMoved,
							},
						},
					},
					{
						Status: "failed",
						Checkpoint: &tracker.NativeCheckpoint{
							Storage:   "git_ref",
							Ref:       tracker.CheckpointRefPrefix + "work",
							HeadSHA:   headSHA,
							CommitSHA: strings.Repeat("d", 40),
							BaseSHA:   strings.Repeat("a", 40),
							TreeSHA:   strings.Repeat("e", 40),
						},
						NativeRunData: tracker.NativeRunData{
							AttemptID: "attempt_same_head_checkpoint_fail",
							Steps: []tracker.NativeStepReceipt{{
								Step: "agent_turn",
								Source: tracker.NativeCheckpoint{
									HeadSHA:   headSHA,
									CommitSHA: strings.Repeat("d", 40),
								},
							}},
						},
					},
				},
			},
			wantCurrentBaseReq: true,
		},
		{
			name: "intervening failed attempt with newer source head preserves finalization base_moved",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{
					{
						Status: "succeeded",
						NativeRunData: tracker.NativeRunData{
							AttemptID: "attempt_base_moved",
							Finalization: &tracker.NativeFinalization{
								HeadSHA:     headSHA,
								VersionCode: workspace.LandRefusalBaseMoved,
							},
						},
					},
					{
						Status:     "failed",
						Checkpoint: &tracker.NativeCheckpoint{HeadSHA: strings.Repeat("c", 40)},
						NativeRunData: tracker.NativeRunData{
							AttemptID: "attempt_newer_head_fail",
						},
					},
				},
			},
			wantCurrentBaseReq: true,
		},
		{
			name: "intervening authoritative outcome supersedes finalization base_moved",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{
					{
						Status: "succeeded",
						NativeRunData: tracker.NativeRunData{
							AttemptID: "attempt_base_moved",
							Finalization: &tracker.NativeFinalization{
								HeadSHA:     headSHA,
								VersionCode: workspace.LandRefusalBaseMoved,
							},
						},
					},
					{
						Status: "succeeded",
						NativeRunData: tracker.NativeRunData{
							AttemptID: "attempt_succeeded",
						},
					},
					{
						Status: "failed",
						NativeRunData: tracker.NativeRunData{
							AttemptID: "attempt_later_fail",
						},
					},
				},
			},
		},
		{
			name: "validation gate failure attributed to base without repair dependencies requires current base",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{{
					Status: "failed",
					NativeRunData: tracker.NativeRunData{
						Runtime: &tracker.NativeRuntimeObservation{
							Validation: &gate.CommandResult{
								Command:     "make check-landing",
								HeadSHA:     headSHA,
								ExitCode:    1,
								Attribution: failureattribution.Independent,
							},
						},
					},
				}},
			},
			wantCurrentBaseReq: true,
		},
		{
			name: "persisted audit-only landing refusal does not require rework",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{{
					Status: "failed",
					NativeRunData: tracker.NativeRunData{
						Runtime: &tracker.NativeRuntimeObservation{
							Landing: &tracker.NativeLandingReceipt{
								ChangeID:    "change_1",
								VersionID:   "version_1",
								HeadSHA:     headSHA,
								RefusalKind: workspace.LandRefusalSecurityAudit,
								Refusal:     "security audit findings",
							},
						},
					},
				}},
			},
		},
		{
			name: "validation gate failure with repair dependencies preserves independent gate resume",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{{
					Status: "failed",
					NativeRunData: tracker.NativeRunData{
						Runtime: &tracker.NativeRuntimeObservation{
							RepairDependencies: []tracker.NativeWorkItemID{"wi_repair"},
							Validation: &gate.CommandResult{
								Command:     "make check-landing",
								HeadSHA:     headSHA,
								ExitCode:    1,
								Attribution: failureattribution.Independent,
							},
						},
					},
				}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := LandingNeedsRework(tc.recovery); got != tc.wantLandingRework {
				t.Fatalf("LandingNeedsRework() = %t, want %t", got, tc.wantLandingRework)
			}
			if got := CurrentBaseRework(tc.recovery); got != tc.wantCurrentBaseReq {
				t.Fatalf("CurrentBaseRework() = %t, want %t", got, tc.wantCurrentBaseReq)
			}
		})
	}
}
