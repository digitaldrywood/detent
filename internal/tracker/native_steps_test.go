package tracker

import (
	"testing"
	"time"
)

func TestNativeStepValidationReceiptMatching(t *testing.T) {
	t.Parallel()

	const (
		headA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		headB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	baseRecovery := func() NativeRecovery {
		return NativeRecovery{
			Lease: NativeLease{PolicyID: "pol_1"},
			Issue: NativeIssue{
				Title: "Example issue",
				Body:  "## Acceptance Criteria\n- Criterion A\n",
			},
			Change: &NativeChangeReference{ChangeID: "chg_1", VersionID: "ver_1", HeadSHA: headA},
			ChangeDetail: &ChangeDetail{
				Change: ChangeRequest{ID: "chg_1", CurrentVersion: "ver_1"},
			},
		}
	}

	recorded := NativeStepReceipt{
		Step:        "validation",
		PolicyID:    "pol_1",
		ReviewState: NativeStepReviewStateFor("validation", baseRecovery()),
		ReviewEpoch: 1,
		Source:      NativeCheckpoint{HeadSHA: headA, TreeSHA: "1111111111111111111111111111111111111111", WorkspaceDigest: "fp-a"},
	}

	tests := []struct {
		name               string
		mutateRecovery     func(*NativeRecovery)
		mutateBinding      func(*NativeStepReceipt)
		wantValidationHit  bool
		wantAgentTurnMatch bool
	}{
		{
			name: "unstructured human issue comment retains validation receipt but invalidates agent turn",
			mutateRecovery: func(r *NativeRecovery) {
				r.Discussion = []NativeComment{{
					ID:        "cmt_1",
					Actor:     Actor{Kind: "human", PrincipalID: "user_1"},
					Body:      "Thanks for taking care of this!",
					CreatedAt: now,
					UpdatedAt: now,
				}}
			},
			wantValidationHit:  true,
			wantAgentTurnMatch: false,
		},
		{
			name: "unstructured human change comment retains validation receipt but invalidates agent turn",
			mutateRecovery: func(r *NativeRecovery) {
				r.ChangeDetail.Discussion = []ChangeDiscussion{{
					ID:        "chg_cmt_1",
					VersionID: "ver_1",
					Actor:     Actor{Kind: "human", PrincipalID: "user_1"},
					Body:      "Looks good, appreciate the quick turnaround!",
					CreatedAt: now,
				}}
			},
			wantValidationHit:  true,
			wantAgentTurnMatch: false,
		},
		{
			name: "edited acceptance criteria invalidates validation receipt",
			mutateRecovery: func(r *NativeRecovery) {
				r.Issue.Body = "## Acceptance Criteria\n- Criterion A\n- Criterion B\n"
			},
			wantValidationHit:  false,
			wantAgentTurnMatch: false,
		},
		{
			name: "typed changes_requested review invalidates validation receipt",
			mutateRecovery: func(r *NativeRecovery) {
				r.ChangeDetail.Reviews = []ChangeReview{{
					ID:        "rev_1",
					VersionID: "ver_1",
					Decision:  "changes_requested",
					CreatedAt: now,
				}}
			},
			wantValidationHit:  false,
			wantAgentTurnMatch: false,
		},
		{
			name: "policy change invalidates validation receipt",
			mutateBinding: func(b *NativeStepReceipt) {
				b.PolicyID = "pol_2"
			},
			wantValidationHit:  false,
			wantAgentTurnMatch: true,
		},
		{
			name: "source head change invalidates validation receipt",
			mutateBinding: func(b *NativeStepReceipt) {
				b.Source.HeadSHA = headB
			},
			wantValidationHit:  false,
			wantAgentTurnMatch: true,
		},
		{
			name: "source workspace digest change invalidates validation receipt",
			mutateBinding: func(b *NativeStepReceipt) {
				b.Source.WorkspaceDigest = "fp-b"
			},
			wantValidationHit:  false,
			wantAgentTurnMatch: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			current := baseRecovery()
			if tc.mutateRecovery != nil {
				tc.mutateRecovery(&current)
			}
			binding := NativeStepReceipt{
				Step:        "validation",
				PolicyID:    current.Lease.PolicyID,
				ReviewState: NativeStepReviewStateFor("validation", current),
				ReviewEpoch: 1,
				Source:      NativeCheckpoint{HeadSHA: headA, TreeSHA: "1111111111111111111111111111111111111111", WorkspaceDigest: "fp-a"},
			}
			if tc.mutateBinding != nil {
				tc.mutateBinding(&binding)
			}
			if got := recorded.Matches(binding); got != tc.wantValidationHit {
				t.Fatalf("validation receipt.Matches() = %v, want %v", got, tc.wantValidationHit)
			}
			agentTurnMatches := NativeStepReviewStateFor("agent_turn", current) == NativeStepReviewStateFor("agent_turn", baseRecovery())
			if agentTurnMatches != tc.wantAgentTurnMatch {
				t.Fatalf("agent_turn review state match = %v, want %v", agentTurnMatches, tc.wantAgentTurnMatch)
			}
		})
	}
}
