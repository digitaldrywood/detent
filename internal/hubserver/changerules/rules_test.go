package changerules_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver/changerules"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workflowmetrics"
)

func TestReviewInstructionsStayWithinTheCommentLimit(t *testing.T) {
	t.Parallel()
	change := tracker.ChangeRequest{ID: "change_1"}
	review := tracker.ChangeReview{VersionID: "version_1", Body: strings.Repeat("é", 40<<10)}
	body := changerules.ReviewInstructions(change, review)
	if len(body) > changerules.MaxCommentBytes || !utf8.ValidString(body) || !strings.HasPrefix(body, "Changes requested on Change Request change_1 (version version_1).\n\n") {
		t.Fatalf("instructions = %d bytes, valid = %t", len(body), utf8.ValidString(body))
	}
	if short := changerules.ReviewInstructions(change, tracker.ChangeReview{Body: " Move it. "}); short != "Changes requested on Change Request change_1.\n\nMove it." {
		t.Fatalf("short instructions = %q", short)
	}
}

func TestValidateValidatorReviewEvidenceImplementationReviewOrder(t *testing.T) {
	t.Parallel()

	const (
		versionID = "ver_1"
		repo      = "example-org/example-project"
		baseSHA   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		headSHA   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		diffSHA   = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		machineID = tracker.MachineID("machine_1")
		fencing   = tracker.FencingToken(1)
	)

	scope := hubscope.NativeScope{
		Project:    "proj_1",
		Credential: hubapi.APICredential{Scope: hubapi.APIScopeWorker},
	}
	change := tracker.ChangeRequest{
		ID:             "chg_1",
		WorkItemID:     "item_1",
		CurrentVersion: versionID,
	}
	version := tracker.ChangeVersion{
		ID: versionID,
		ChangeVersionInput: tracker.ChangeVersionInput{
			AttemptID:  "att_1",
			Repository: repo,
			BaseSHA:    baseSHA,
			HeadSHA:    headSHA,
			Source:     &tracker.ChangeSource{DiffSHA256: diffSHA},
		},
		Policy: (policy.Descriptor{
			SourceRevision: baseSHA,
			SourceDigest:   policy.Digest([]byte("source")),
			ConfigDigest:   policy.Digest([]byte("config")),
			Gates: policy.Gates{
				Kind:            "command",
				PlanReview:      "human",
				PlanStopDigest:  policy.Digest([]byte("Plan Review")),
				AutomatedReview: gate.AutomatedReviewRequired,
				Validator:       true,
				MergeMethod:     "squash",
			},
		}).WithID(),
	}
	baseEvidence := changerules.ValidatorReviewEvidence{
		Issue:         tracker.NativeIssue{Body: "Summary"},
		SourceSession: 10,
		SourceMachine: string(machineID),
		Current: tracker.NativeRunData{
			AttemptID:    "att_1",
			MachineID:    machineID,
			FencingToken: fencing,
			Identity:     &tracker.NativeExecutionIdentity{Role: "code"},
			Runtime:      &tracker.NativeRuntimeObservation{Activity: &workflowmetrics.ActivityProfile{SessionID: 10}},
		},
	}

	tests := []struct {
		name            string
		verdict         string
		decision        string
		hasPassedReview bool
		wantRejectField string
	}{
		{
			name:            "pass requires passing implementation review",
			verdict:         gate.ValidatorVerdictPass,
			decision:        "approved",
			hasPassedReview: false,
			wantRejectField: "implementation_review",
		},
		{
			name:            "rework is accepted before implementation review",
			verdict:         gate.ValidatorVerdictRework,
			decision:        "changes_requested",
			hasPassedReview: false,
		},
		{
			name:            "wait is accepted before implementation review",
			verdict:         gate.ValidatorVerdictWait,
			decision:        "commented",
			hasPassedReview: false,
		},
		{
			name:            "pass is accepted after passing implementation review",
			verdict:         gate.ValidatorVerdictPass,
			decision:        "approved",
			hasPassedReview: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			evidence := baseEvidence
			if tc.hasPassedReview {
				evidence.Reviews = []tracker.ChangeReview{{
					Decision:         "approved",
					SessionMachineID: machineID,
					ImplementationReview: &gate.ValidatorResult{
						SessionID: 20,
						Verdict:   gate.ValidatorVerdictPass,
					},
				}}
			}
			req := tracker.ReviewChange{
				Mutation: tracker.Mutation{FencingToken: fencing},
				Decision: tc.decision,
				Validator: &gate.ValidatorResult{
					VersionID:  versionID,
					SessionID:  30,
					Submitted:  true,
					Repository: repo,
					BaseSHA:    baseSHA,
					HeadSHA:    headSHA,
					DiffDigest: diffSHA,
					Score:      1,
					Verdict:    tc.verdict,
				},
			}
			var rejectedCategory, rejectedField string
			gotMachine, err := changerules.ValidateValidatorReviewEvidence(scope, change, version, req, evidence, func(err error, category, field string) error {
				rejectedCategory = category
				rejectedField = field
				return err
			})
			if tc.wantRejectField != "" {
				if err == nil {
					t.Fatalf("ValidateValidatorReviewEvidence() = (%q, nil), want error for field %q", gotMachine, tc.wantRejectField)
				}
				if rejectedCategory != "acceptance_validation" || rejectedField != tc.wantRejectField {
					t.Fatalf("rejection = (%q, %q), want (%q, %q)", rejectedCategory, rejectedField, "acceptance_validation", tc.wantRejectField)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateValidatorReviewEvidence() error = %v, want nil", err)
			}
			if gotMachine != machineID {
				t.Fatalf("machine = %q, want %q", gotMachine, machineID)
			}
		})
	}
}

func TestValidateValidatorReviewEvidencePostImplementRoles(t *testing.T) {
	t.Parallel()

	const (
		machineID = tracker.MachineID("machine_1")
		versionID = "ver_1"
		repo      = "example-org/example-project"
		baseSHA   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		headSHA   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		diffSHA   = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
		fencing   = tracker.FencingToken(7)
	)
	scope := hubscope.NativeScope{
		Organization: "org_1",
		Project:      "prj_1",
		Credential:   hubapi.APICredential{Scope: hubapi.APIScopeWorker},
	}
	change := tracker.ChangeRequest{ID: "chg_1", WorkItemID: "wi_1", CurrentVersion: versionID}
	version := tracker.ChangeVersion{
		ID: versionID,
		ChangeVersionInput: tracker.ChangeVersionInput{
			AttemptID:  "att_impl",
			Repository: repo,
			BaseSHA:    baseSHA,
			HeadSHA:    headSHA,
			Source:     &tracker.ChangeSource{DiffSHA256: diffSHA},
		},
		Policy: (policy.Descriptor{
			SourceRevision: baseSHA,
			SourceDigest:   policy.Digest([]byte("source")),
			ConfigDigest:   policy.Digest([]byte("config")),
			Gates: policy.Gates{
				Kind:            "command",
				PlanReview:      "human",
				PlanStopDigest:  policy.Digest([]byte("Plan Review")),
				AutomatedReview: gate.AutomatedReviewRequired,
				Validator:       true,
				MergeMethod:     "squash",
			},
		}).WithID(),
	}

	for _, tc := range []struct {
		name                 string
		attemptRole          string
		implementationReview bool
		currentSession       int64
		wantErr              bool
	}{
		{name: "review_role_submits_implementation_review", attemptRole: "review", implementationReview: true, currentSession: 15},
		{name: "security_audit_role_submits_implementation_review", attemptRole: "security_audit", implementationReview: true, currentSession: 15},
		{name: "validator_role_submits_validator_review", attemptRole: "validator", implementationReview: false, currentSession: 15},
		{name: "plan_role_rejected", attemptRole: "plan", implementationReview: true, currentSession: 15, wantErr: true},
		{name: "merge_role_rejected", attemptRole: "merge", implementationReview: true, currentSession: 15, wantErr: true},
		{name: "same_session_rejected", attemptRole: "review", implementationReview: true, currentSession: 30, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			evidence := changerules.ValidatorReviewEvidence{
				Issue:         tracker.NativeIssue{Body: "Summary"},
				SourceSession: 10,
				SourceMachine: string(machineID),
				Current: tracker.NativeRunData{
					AttemptID:    "att_resumed",
					MachineID:    machineID,
					FencingToken: fencing,
					Identity:     &tracker.NativeExecutionIdentity{Role: tc.attemptRole},
					Runtime:      &tracker.NativeRuntimeObservation{Activity: &workflowmetrics.ActivityProfile{SessionID: tc.currentSession}},
				},
			}
			result := &gate.ValidatorResult{
				VersionID:  versionID,
				SessionID:  30,
				Submitted:  true,
				Repository: repo,
				BaseSHA:    baseSHA,
				HeadSHA:    headSHA,
				DiffDigest: diffSHA,
				Score:      1,
				Verdict:    gate.ValidatorVerdictPass,
			}
			req := tracker.ReviewChange{
				Mutation: tracker.Mutation{FencingToken: fencing},
				Decision: "approved",
			}
			if tc.implementationReview {
				req.ImplementationReview = result
			} else {
				req.Validator = result
				evidence.Reviews = []tracker.ChangeReview{{
					Decision:         "approved",
					SessionMachineID: machineID,
					ImplementationReview: &gate.ValidatorResult{
						SessionID: 20,
						Verdict:   gate.ValidatorVerdictPass,
					},
				}}
			}
			gotMachine, err := changerules.ValidateValidatorReviewEvidence(scope, change, version, req, evidence, func(err error, _, _ string) error {
				return err
			})
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ValidateValidatorReviewEvidence(role=%q) = (%q, nil), want error", tc.attemptRole, gotMachine)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateValidatorReviewEvidence(role=%q) error = %v, want nil", tc.attemptRole, err)
			}
			if gotMachine != machineID {
				t.Fatalf("machine = %q, want %q", gotMachine, machineID)
			}
		})
	}
}
