package landing

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type stubReader struct {
	detail tracker.ChangeDetail
	err    error
}

func (s stubReader) CurrentChange(context.Context, tracker.NativeWorkItemID) (tracker.ChangeDetail, error) {
	return s.detail, s.err
}

type stubWriter struct {
	gotItem    tracker.NativeWorkItemID
	gotChange  string
	gotVersion string
	gotReq     tracker.LandChangeVersion
	err        error
}

func (s *stubWriter) LandChangeVersion(_ context.Context, item tracker.NativeWorkItemID, changeID, versionID string, req tracker.LandChangeVersion) (tracker.ChangeRequest, error) {
	s.gotItem, s.gotChange, s.gotVersion, s.gotReq = item, changeID, versionID, req
	return tracker.ChangeRequest{ID: changeID}, s.err
}

func TestTarget(t *testing.T) {
	t.Parallel()
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	validDetail := func() tracker.ChangeDetail {
		return tracker.ChangeDetail{
			Change: tracker.ChangeRequest{
				ID:             "chg_1",
				CurrentVersion: "ver_1",
				Title:          "Fix landing",
			},
			Summary: tracker.ChangeSummary{Status: "reviewed"},
			Versions: []tracker.ChangeVersion{
				{
					ID:     "ver_1",
					Number: 1,
					ChangeVersionInput: tracker.ChangeVersionInput{
						Repository: "owner/repo",
						BaseSHA:    baseSHA,
						HeadSHA:    headSHA,
					},
					Policy: policy.Descriptor{Gates: policy.Gates{MergeMethod: "rebase", SecurityAudit: true}},
				},
			},
			Reviews: []tracker.ChangeReview{
				{ID: "rev_1", VersionID: "ver_1", Decision: "approved", SecurityAudit: &tracker.SecurityAuditReview{Verdict: "pass", SessionID: 1}},
			},
		}
	}

	t.Run("builds reviewed target with security audit and release delivery", func(t *testing.T) {
		t.Parallel()
		delivery := &tracker.ReleaseDelivery{
			ChangeID:  "chg_1",
			VersionID: "ver_1",
			ReleasePickInput: tracker.ReleasePickInput{
				HeadSHA:        headSHA,
				BaseSHA:        baseSHA,
				Repository:     "owner/repo",
				BaseRef:        "release/v1.0",
				SourceMergeSHA: strings.Repeat("c", 40),
			},
		}
		got, err := Target(t.Context(), stubReader{detail: validDetail()}, "item_1", delivery)
		if err != nil {
			t.Fatalf("Target() error = %v", err)
		}
		if got.Method != "rebase" || !got.GitHubPullRequest || got.BaseRef != "release/v1.0" || got.ApprovedSecurityAudit == nil {
			t.Fatalf("Target() = %+v", got)
		}
	})

	t.Run("rejects missing change, unreviewed status, already landed, and mismatched release delivery", func(t *testing.T) {
		t.Parallel()
		unreviewed := validDetail()
		unreviewed.Summary.Status = "pending_review"
		landed := validDetail()
		landed.Change.Landed = &tracker.ChangeLanding{VersionID: "ver_1", MergeSHA: strings.Repeat("f", 40)}

		cases := []struct {
			name     string
			detail   tracker.ChangeDetail
			delivery *tracker.ReleaseDelivery
			pending  bool
		}{
			{name: "no change", detail: tracker.ChangeDetail{}},
			{name: "unreviewed", detail: unreviewed, pending: true},
			{name: "already landed", detail: landed},
			{name: "release delivery mismatch", detail: validDetail(), delivery: &tracker.ReleaseDelivery{ChangeID: "chg_other"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				got, err := Target(t.Context(), stubReader{detail: tc.detail}, "item_1", tc.delivery)
				if !errors.Is(err, runner.ErrLandingNotReviewed) {
					t.Fatalf("Target() error = %v, want ErrLandingNotReviewed", err)
				}
				if got.ReviewPending != tc.pending {
					t.Fatalf("ReviewPending = %v, want %v", got.ReviewPending, tc.pending)
				}
			})
		}
	})
}

func TestRecord(t *testing.T) {
	t.Parallel()
	lease := tracker.NativeLease{ID: "lease_1", WorkItemID: "item_1", FencingToken: 9}
	if err := Record(t.Context(), &stubWriter{}, lease, "att_1", runner.NativeLanding{Landed: false}); err == nil {
		t.Fatal("expected error for unlanded receipt")
	}
	writer := &stubWriter{}
	err := Record(t.Context(), writer, lease, "att_1", runner.NativeLanding{
		Landed:    true,
		ChangeID:  "chg_1",
		VersionID: "ver_1",
		MergeSHA:  strings.Repeat("e", 40),
		BaseRef:   "develop",
		Method:    "squash",
	})
	if err != nil {
		t.Fatalf("Record() error = %v", err)
	}
	if writer.gotItem != "item_1" || writer.gotChange != "chg_1" || writer.gotVersion != "ver_1" || writer.gotReq.IdempotencyKey != "att_1:landing" || writer.gotReq.FencingToken != 9 {
		t.Fatalf("unexpected write: %+v", writer)
	}
}
