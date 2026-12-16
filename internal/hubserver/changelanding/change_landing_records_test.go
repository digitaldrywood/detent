package changelanding

import (
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestValidateChangeLandingSecurityAudit(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	mergeSHA := strings.Repeat("c", 40)
	advancedBaseSHA := strings.Repeat("d", 40)
	diffDigest := strings.Repeat("1", 64)
	otherDigest := strings.Repeat("2", 64)
	scope := hubscope.NativeScope{Project: "prj_example"}

	version := tracker.ChangeVersion{ID: "ver_1"}
	version.Repository = "example-org/example-project"
	version.BaseSHA = baseSHA
	version.HeadSHA = headSHA
	version.Source = &tracker.ChangeSource{BaseSHA: baseSHA, HeadSHA: headSHA, DiffSHA256: diffDigest}
	version.Policy.Gates.SecurityAudit = true

	makeAudit := func(landing bool, auditBase, auditHead, digest, verdict string) tracker.SecurityAuditReview {
		run := securityaudit.Run{
			ID:                 42,
			InvocationID:       "audit-inv",
			ProjectID:          string(scope.Project),
			Repository:         version.Repository,
			BaseSHA:            auditBase,
			HeadSHA:            auditHead,
			ReviewerVersion:    securityaudit.ReviewerVersion,
			ReviewerDigest:     securityaudit.ReviewerDigest(),
			AuthenticationMode: "api_key",
			ExitStatus:         securityaudit.ExitStatusSuccess,
			OutputDigest:       securityaudit.OutputDigest("pass"),
			OutputBytes:        4,
			Verdict:            verdict,
			Summary:            "No findings",
			WorkerPID:          1,
			WorkerPGID:         1,
			WorkerStartedAt:    now,
			StartedAt:          now,
			CompletedAt:        now,
		}
		securityaudit.NormalizeAttribution(&run)
		return tracker.SecurityAuditReview{
			VersionID:  version.ID,
			Landing:    landing,
			SessionID:  42,
			DiffDigest: digest,
			Verdict:    verdict,
			Run:        run,
		}
	}

	preLandingApproved := makeAudit(false, baseSHA, headSHA, diffDigest, "pass")
	landingApproved := makeAudit(true, advancedBaseSHA, mergeSHA, otherDigest, "pass")

	tests := []struct {
		name      string
		reviews   []tracker.ChangeReview
		request   tracker.LandChangeVersion
		auditHead string
		wantErr   bool
	}{
		{
			name:    "clean push accepts approved pre-landing audit with matching diff digest",
			reviews: []tracker.ChangeReview{{VersionID: version.ID, Decision: "approved", SecurityAudit: &preLandingApproved}},
			request: tracker.LandChangeVersion{
				MergeSHA: mergeSHA,
				Rebased:  false,
				Receipt: &tracker.NativeLandingReceipt{
					BaseSHA:       advancedBaseSHA,
					HeadSHA:       headSHA,
					MergeSHA:      mergeSHA,
					Path:          "clean_push",
					DiffDigest:    diffDigest,
					SecurityAudit: &preLandingApproved,
				},
			},
			auditHead: mergeSHA,
			wantErr:   false,
		},
		{
			name:    "clean push accepts approved pre-landing audit when base and head match exactly",
			reviews: []tracker.ChangeReview{{VersionID: version.ID, Decision: "approved", SecurityAudit: &preLandingApproved}},
			request: tracker.LandChangeVersion{
				MergeSHA: headSHA,
				Rebased:  false,
				Receipt: &tracker.NativeLandingReceipt{
					BaseSHA:       baseSHA,
					HeadSHA:       headSHA,
					MergeSHA:      headSHA,
					Path:          "clean_push",
					SecurityAudit: &preLandingApproved,
				},
			},
			auditHead: headSHA,
			wantErr:   false,
		},
		{
			name:    "trivial rebase_push accepts approved pre-landing audit with matching diff digest",
			reviews: []tracker.ChangeReview{{VersionID: version.ID, Decision: "approved", SecurityAudit: &preLandingApproved}},
			request: tracker.LandChangeVersion{
				MergeSHA: mergeSHA,
				Rebased:  true,
				Receipt: &tracker.NativeLandingReceipt{
					BaseSHA:       baseSHA,
					HeadSHA:       headSHA,
					MergeSHA:      mergeSHA,
					Rebased:       true,
					Path:          "rebase_push",
					DiffDigest:    diffDigest,
					SecurityAudit: &preLandingApproved,
				},
			},
			auditHead: mergeSHA,
			wantErr:   false,
		},
		{
			name:    "non-trivial rebase rejects pre-landing audit",
			reviews: []tracker.ChangeReview{{VersionID: version.ID, Decision: "approved", SecurityAudit: &preLandingApproved}},
			request: tracker.LandChangeVersion{
				MergeSHA: mergeSHA,
				Rebased:  true,
				Receipt: &tracker.NativeLandingReceipt{
					BaseSHA:       advancedBaseSHA,
					HeadSHA:       headSHA,
					MergeSHA:      mergeSHA,
					Rebased:       true,
					Path:          "rebase_short_validation",
					DiffDigest:    diffDigest,
					SecurityAudit: &preLandingApproved,
				},
			},
			auditHead: mergeSHA,
			wantErr:   true,
		},
		{
			name:    "clean push rejects mismatched integrated diff digest",
			reviews: []tracker.ChangeReview{{VersionID: version.ID, Decision: "approved", SecurityAudit: &preLandingApproved}},
			request: tracker.LandChangeVersion{
				MergeSHA: mergeSHA,
				Rebased:  false,
				Receipt: &tracker.NativeLandingReceipt{
					BaseSHA:       advancedBaseSHA,
					HeadSHA:       headSHA,
					MergeSHA:      mergeSHA,
					Path:          "clean_push",
					DiffDigest:    otherDigest,
					SecurityAudit: &preLandingApproved,
				},
			},
			auditHead: mergeSHA,
			wantErr:   true,
		},
		{
			name:    "clean push rejects unrecorded pre-landing audit",
			reviews: nil,
			request: tracker.LandChangeVersion{
				MergeSHA: mergeSHA,
				Rebased:  false,
				Receipt: &tracker.NativeLandingReceipt{
					BaseSHA:       baseSHA,
					HeadSHA:       headSHA,
					MergeSHA:      mergeSHA,
					Path:          "clean_push",
					DiffDigest:    diffDigest,
					SecurityAudit: &preLandingApproved,
				},
			},
			auditHead: mergeSHA,
			wantErr:   true,
		},
		{
			name:    "clean push rejects non-approved pre-landing audit review",
			reviews: []tracker.ChangeReview{{VersionID: version.ID, Decision: "changes_requested", SecurityAudit: &preLandingApproved}},
			request: tracker.LandChangeVersion{
				MergeSHA: mergeSHA,
				Rebased:  false,
				Receipt: &tracker.NativeLandingReceipt{
					BaseSHA:       baseSHA,
					HeadSHA:       headSHA,
					MergeSHA:      mergeSHA,
					Path:          "clean_push",
					DiffDigest:    diffDigest,
					SecurityAudit: &preLandingApproved,
				},
			},
			auditHead: mergeSHA,
			wantErr:   true,
		},
		{
			name:    "rebased landing accepts recorded approved landing audit",
			reviews: []tracker.ChangeReview{{VersionID: version.ID, Decision: "approved", SecurityAudit: &landingApproved}},
			request: tracker.LandChangeVersion{
				MergeSHA: mergeSHA,
				Rebased:  true,
				Receipt: &tracker.NativeLandingReceipt{
					BaseSHA:       advancedBaseSHA,
					HeadSHA:       headSHA,
					MergeSHA:      mergeSHA,
					Rebased:       true,
					Path:          "rebase_short_validation",
					SecurityAudit: &landingApproved,
				},
			},
			auditHead: mergeSHA,
			wantErr:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			detail := tracker.ChangeDetail{Reviews: tt.reviews}
			err := validateChangeLandingSecurityAudit(t.Context(), detail, scope, version, tt.request, false, tt.auditHead)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateChangeLandingSecurityAudit() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
