package reviewevidence

import (
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestAcceptedSecurityAudit(t *testing.T) {
	t.Parallel()
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	diffDigest := strings.Repeat("c", 64)
	version := tracker.ChangeVersion{
		ID: "ver_1",
		ChangeVersionInput: tracker.ChangeVersionInput{
			Repository: "owner/repo",
			BaseSHA:    baseSHA,
			HeadSHA:    headSHA,
		},
	}
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	validAudit := func() *tracker.SecurityAuditReview {
		return &tracker.SecurityAuditReview{
			DiffDigest: diffDigest,
			Verdict:    "pass",
			SessionID:  42,
			Run: securityaudit.Run{
				ID:                 42,
				ProjectID:          "prj_1",
				IssueID:            "item_1",
				Repository:         "owner/repo",
				BaseSHA:            baseSHA,
				HeadSHA:            headSHA,
				Verdict:            "pass",
				ExitStatus:         securityaudit.ExitStatusSuccess,
				InvocationID:       "inv_1",
				StartedAt:          now,
				CompletedAt:        now,
				Summary:            "clean",
				AuthenticationMode: "api_key",
				WorkerPID:          100,
				WorkerPGID:         100,
				WorkerStartedAt:    now,
				OutputBytes:        128,
				OutputDigest:       strings.Repeat("e", 64),
				ReviewerVersion:    securityaudit.ReviewerVersion,
				ReviewerDigest:     securityaudit.ReviewerDigest(),
			},
		}
	}
	baseDetail := tracker.ChangeDetail{
		Change: tracker.ChangeRequest{
			ID:         "chg_1",
			ProjectID:  "prj_1",
			WorkItemID: "item_1",
		},
	}

	tests := []struct {
		name    string
		reviews []tracker.ChangeReview
		wantID  string
	}{
		{
			name: "accepts valid runner pass review",
			reviews: []tracker.ChangeReview{
				{ID: "rev_1", VersionID: "ver_1", Actor: tracker.Actor{Kind: "runner"}, Decision: "approved", SecurityAudit: validAudit()},
			},
			wantID: "rev_1",
		},
		{
			name: "changes_requested invalidates earlier approval",
			reviews: []tracker.ChangeReview{
				{ID: "rev_1", VersionID: "ver_1", Actor: tracker.Actor{Kind: "runner"}, Decision: "approved", SecurityAudit: validAudit()},
				{ID: "rev_2", VersionID: "ver_1", Actor: tracker.Actor{Kind: "runner"}, Decision: "changes_requested", SecurityAudit: validAudit()},
			},
		},
		{
			name: "rejects non-runner actor and landing audit",
			reviews: []tracker.ChangeReview{
				{ID: "rev_human", VersionID: "ver_1", Actor: tracker.Actor{Kind: "human"}, Decision: "approved", SecurityAudit: validAudit()},
				{ID: "rev_landing", VersionID: "ver_1", Actor: tracker.Actor{Kind: "runner"}, Decision: "approved", SecurityAudit: func() *tracker.SecurityAuditReview { a := validAudit(); a.Landing = true; return a }()},
			},
		},
		{
			name: "rejects mismatched session id and bad digest",
			reviews: []tracker.ChangeReview{
				{ID: "rev_bad_session", VersionID: "ver_1", Actor: tracker.Actor{Kind: "runner"}, Decision: "approved", SecurityAudit: func() *tracker.SecurityAuditReview { a := validAudit(); a.SessionID = 99; return a }()},
				{ID: "rev_bad_digest", VersionID: "ver_1", Actor: tracker.Actor{Kind: "runner"}, Decision: "approved", SecurityAudit: func() *tracker.SecurityAuditReview { a := validAudit(); a.DiffDigest = "short"; return a }()},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			detail := baseDetail
			detail.Reviews = tt.reviews
			got := AcceptedSecurityAudit(detail, version)
			if tt.wantID == "" {
				if got != nil {
					t.Fatalf("AcceptedSecurityAudit() = %+v, want nil", got)
				}
				return
			}
			if got == nil || got.ReviewID != tt.wantID || got.ChangeID != "chg_1" || got.VersionID != "ver_1" {
				t.Fatalf("AcceptedSecurityAudit() = %+v, want review %q", got, tt.wantID)
			}
		})
	}
}
