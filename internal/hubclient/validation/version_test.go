package validation

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type retainedVersionReader struct {
	detail   tracker.ChangeDetail
	recovery tracker.NativeRecovery
	runtime  tracker.NativeRuntimeEvidence
}

func (r retainedVersionReader) RuntimeChange(context.Context, tracker.NativeWorkItemID, string) (tracker.ChangeDetail, error) {
	return r.detail, nil
}
func (r retainedVersionReader) Recovery(context.Context, tracker.NativeWorkItemID) (tracker.NativeRecovery, error) {
	return r.recovery, nil
}
func (r retainedVersionReader) ValidatorEvidence(context.Context, tracker.NativeWorkItemID, string) (tracker.NativeRuntimeEvidence, error) {
	return r.runtime, nil
}

type retainedVersionAuthority struct{ capture *tracker.ChangeSourceCapture }

func (a retainedVersionAuthority) Retain(context.Context, tracker.AttemptDiffRequest) error {
	return nil
}
func (a retainedVersionAuthority) Retained() *tracker.ChangeSourceCapture { return a.capture }
func (retainedVersionAuthority) SetDiscussion([]tracker.NativeComment)    {}
func (retainedVersionAuthority) ApplyAuditHumanAction(*tracker.SecurityAuditReview) {
}

func TestAuditRequiresCompleteRetainedPatch(t *testing.T) {
	for _, test := range []struct {
		name     string
		patch    string
		empty    bool
		disabled bool
		refused  bool
	}{
		{name: "complete changed source", patch: "diff --git a/example b/example"},
		{name: "incomplete changed source", refused: true},
		{name: "verified empty source", empty: true},
		{name: "disabled audit does not read patch", disabled: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := tracker.ChangeSource{BaseSHA: strings.Repeat("a", 40), HeadSHA: strings.Repeat("b", 40), DiffSHA256: strings.Repeat("c", 64)}
			if test.empty {
				source.DiffSHA256 = tracker.ChangeSourceDigest(nil)
			}
			version := tracker.ChangeVersion{ID: "version", ChangeVersionInput: tracker.ChangeVersionInput{BaseSHA: source.BaseSHA, HeadSHA: source.HeadSHA, PolicyID: "policy", Source: &source}, Policy: policy.Descriptor{Gates: policy.Gates{SecurityAudit: !test.disabled}}}
			data := tracker.NativeRunData{AttemptID: "attempt", LeaseID: "lease", FencingToken: 1, PolicyID: "policy"}
			reader := retainedVersionReader{
				detail:  tracker.ChangeDetail{Change: tracker.ChangeRequest{ID: "change", CurrentVersion: version.ID}, Versions: []tracker.ChangeVersion{version}},
				runtime: tracker.NativeRuntimeEvidence{Issue: tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: "org", ProjectID: "project", WorkItemID: "item"}}, Attempt: &tracker.NativeAttempt{NativeRunData: data}},
			}
			authority := retainedVersionAuthority{capture: &tracker.ChangeSourceCapture{Source: source, Patch: test.patch}}
			state := VersionState{Change: &runner.NativeChange{ChangeID: "change", VersionID: version.ID}, Diff: &tracker.AttemptDiffRequest{BaseSHA: source.BaseSHA, HeadSHA: source.HeadSHA}, Data: data, Lease: tracker.NativeLease{ID: "lease", FencingToken: 1, WorkItemID: "item"}, Organization: "org", Project: "project", SourceRequired: true}
			input, err := PrepareVersion(t.Context(), reader, authority, state, "security_audit")
			if (err != nil) != test.refused || test.refused && input.Diff != nil {
				t.Fatalf("audit source completeness: diff=%+v error=%v, want refusal %t", input.Diff, err, test.refused)
			}
			if !test.disabled && !test.refused && (input.Diff == nil || input.Diff.Patch != test.patch) {
				t.Fatal("audit lost its complete retained source")
			}
		})
	}
}

func TestValidatorVersionReusesApprovedAcceptanceWhenAuditPending(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	source := tracker.ChangeSource{BaseSHA: strings.Repeat("a", 40), HeadSHA: strings.Repeat("b", 40), DiffSHA256: strings.Repeat("c", 64)}
	version := tracker.ChangeVersion{
		ID: "version",
		ChangeVersionInput: tracker.ChangeVersionInput{
			BaseSHA: source.BaseSHA, HeadSHA: source.HeadSHA, PolicyID: "policy", Source: &source,
		},
		Policy: policy.Descriptor{Gates: policy.Gates{
			AutomatedReview: gate.AutomatedReviewRequired,
			Validator:       true,
			SecurityAudit:   true,
		}},
	}
	approvedValidator := tracker.ChangeReview{
		ID:        "rev_val_1",
		VersionID: version.ID,
		Decision:  "approved",
		CreatedAt: t0,
		Validator: &gate.ValidatorResult{Submitted: true, Verdict: gate.ValidatorVerdictPass, VersionID: version.ID, HeadSHA: source.HeadSHA},
	}
	for _, tc := range []struct {
		name           string
		summaryStatus  string
		reviews        []tracker.ChangeReview
		humanCommentAt *time.Time
		wantSkip       bool
	}{
		{
			name:          "approved acceptance skipped while security audit pending",
			summaryStatus: "pending",
			reviews:       []tracker.ChangeReview{approvedValidator},
			wantSkip:      true,
		},
		{
			name:          "stale policy still runs validator",
			summaryStatus: "stale_policy",
			reviews:       []tracker.ChangeReview{approvedValidator},
			wantSkip:      false,
		},
		{
			name:          "later rework review invalidates earlier acceptance approval",
			summaryStatus: "pending",
			reviews: []tracker.ChangeReview{
				approvedValidator,
				{
					ID:        "rev_val_2",
					VersionID: version.ID,
					Decision:  "changes_requested",
					CreatedAt: t0.Add(time.Minute),
					Validator: &gate.ValidatorResult{Submitted: true, Verdict: gate.ValidatorVerdictRework, VersionID: version.ID, HeadSHA: source.HeadSHA},
				},
			},
			wantSkip: false,
		},
		{
			name:           "human feedback after acceptance approval reruns validator",
			summaryStatus:  "pending",
			reviews:        []tracker.ChangeReview{approvedValidator},
			humanCommentAt: func() *time.Time { at := t0.Add(time.Minute); return &at }(),
			wantSkip:       false,
		},
		{
			name:           "human feedback after acceptance approval on reviewed change reruns validator",
			summaryStatus:  "reviewed",
			reviews:        []tracker.ChangeReview{approvedValidator},
			humanCommentAt: func() *time.Time { at := t0.Add(time.Minute); return &at }(),
			wantSkip:       false,
		},
		{
			name:          "newer implementation review invalidates earlier acceptance approval",
			summaryStatus: "pending",
			reviews: []tracker.ChangeReview{
				approvedValidator,
				{
					ID:                   "rev_impl_2",
					VersionID:            version.ID,
					Decision:             "approved",
					CreatedAt:            t0.Add(time.Minute),
					ImplementationReview: &gate.ValidatorResult{Submitted: true, Verdict: gate.ValidatorVerdictPass, VersionID: version.ID, HeadSHA: source.HeadSHA},
				},
			},
			wantSkip: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			data := tracker.NativeRunData{AttemptID: "attempt", LeaseID: "lease", FencingToken: 1, PolicyID: "policy"}
			var discussion []tracker.NativeComment
			if tc.humanCommentAt != nil {
				discussion = []tracker.NativeComment{{
					ID:        "comment_1",
					Actor:     tracker.Actor{Kind: "human", PrincipalID: "user_1"},
					Body:      "Please re-check edge case",
					CreatedAt: *tc.humanCommentAt,
					UpdatedAt: *tc.humanCommentAt,
				}}
			}
			reader := retainedVersionReader{
				detail: tracker.ChangeDetail{
					Change:   tracker.ChangeRequest{ID: "change", CurrentVersion: version.ID},
					Versions: []tracker.ChangeVersion{version},
					Reviews:  tc.reviews,
					Summary:  tracker.ChangeSummary{Status: tc.summaryStatus, SecurityAudit: "pending"},
				},
				recovery: tracker.NativeRecovery{Discussion: discussion},
				runtime:  tracker.NativeRuntimeEvidence{Issue: tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: "org", ProjectID: "project", WorkItemID: "item"}}, Attempt: &tracker.NativeAttempt{NativeRunData: data}},
			}
			authority := retainedVersionAuthority{capture: &tracker.ChangeSourceCapture{Source: source, Patch: "diff --git a/a b/a"}}
			state := VersionState{
				Change: &runner.NativeChange{ChangeID: "change", VersionID: version.ID},
				Diff:   &tracker.AttemptDiffRequest{BaseSHA: source.BaseSHA, HeadSHA: source.HeadSHA},
				Data:   data, Lease: tracker.NativeLease{ID: "lease", FencingToken: 1, WorkItemID: "item"},
				Organization: "org", Project: "project", SourceRequired: true,
			}
			input, err := PrepareVersion(t.Context(), reader, authority, state, "validator")
			if err != nil {
				t.Fatalf("PrepareVersion(validator) error = %v", err)
			}
			if gotSkip := input.Version == nil; gotSkip != tc.wantSkip {
				t.Fatalf("PrepareVersion(validator) skipped=%t, want %t", gotSkip, tc.wantSkip)
			}
		})
	}
}
