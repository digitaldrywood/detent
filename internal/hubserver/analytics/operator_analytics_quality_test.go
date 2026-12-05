package analytics

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver/changerules"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/reportdata"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestAnalyticsQualityEvidencePopulationOrder(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	f := newAnalyticsTestFixture(t, now, nil, nil)
	scope := f.scope()
	content := eventstore.NewContent(f.details)
	for index, name := range []string{"first", "second"} {
		issue := hubtest.SeedAnalyticsWorkItem(t, f.repo, f.details, scope.Organization, scope.Project, "quality-"+name, index+1, name, testContractBody, "Todo", now.Add(-time.Hour))
		change, version := hubtest.SeedAnalyticsChange(t, f.repo, f.details, scope.Organization, scope.Project, issue.WorkItemID, "change-"+name, now.Add(-time.Hour), nil)
		for number := 1; number <= reportdata.MaxAnalyticsPopulation+2; number++ {
			review := tracker.ChangeReview{ID: fmt.Sprintf("%s-%d", name, number), VersionID: version.ID, Decision: "changes_requested", Actor: tracker.Actor{Kind: "human", PrincipalID: "example"}, CreatedAt: now.Add(-time.Duration(number) * time.Second)}
			row, err := content.PrepareEvidence(t.Context(), eventstore.Evidence{OrganizationID: scope.Organization, ChangeID: change.ID, Kind: "review", Sequence: int64(number*2 - 1 + index)}, hubtest.HistoryJSON(t, review))
			if err != nil {
				t.Fatal(err)
			}
			if err := f.repo.WriteTenant(t.Context(), scope.Organization, corestore.Serving, func(w tenantstore.Writer) error { _, err := w.AppendEvidence(t.Context(), row); return err }); err != nil {
				t.Fatal(err)
			}
		}
	}
	w := operatortool.AnalyticsWindow{From: now.Add(-time.Hour), To: now, Bucket: time.Hour}
	token := ""
	for _, test := range []struct {
		offset, count int
		first, last   string
		partial       bool
	}{
		{0, 1000, "first-1", "second-500", true},
		{1000, 1000, "first-501", "second-1000", true},
		{2000, 4, "first-1001", "second-1002", true},
	} {
		t.Run(fmt.Sprintf("offset-%d", test.offset), func(t *testing.T) {
			ctx, paging, err := PagingContext(t.Context(), token)
			if err != nil {
				t.Fatal(err)
			}
			inputs, err := f.service.ReadQualityInputs(ctx, scope, w)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, event := range inputs.Events {
				if event.Kind == "changes_requested" {
					ids = append(ids, event.ID)
				}
			}
			if len(ids) != test.count || inputs.Partial != test.partial {
				t.Fatalf("evidence count=%d partial=%v", len(ids), inputs.Partial)
			}
			if ids[0] != test.first || ids[len(ids)-1] != test.last {
				t.Fatalf("evidence page begins %s and ends %s", ids[0], ids[len(ids)-1])
			}
			token = paging.Next["quality_evidence"]
			if (token != "") != (test.offset < 2000) {
				t.Fatalf("evidence continuation=%v", paging.Next)
			}
		})
	}
}

func TestAnalyticsQualityEscapeRead(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	f := newAnalyticsTestFixture(t, now, nil, nil)
	scope := f.scope()
	issue := hubtest.SeedAnalyticsWorkItem(t, f.repo, f.details, scope.Organization, scope.Project, "quality-escape", 1, "escape", testContractBody, "Todo", now.Add(-2*time.Hour))
	landing := tracker.ChangeLanding{
		MergeSHA: strings.Repeat("d", 40),
		BaseRef:  "develop",
		LandedAt: now.Add(-time.Hour),
		Quality:  &tracker.LandingQualitySnapshot{IssueBody: "Must accept valid input", Criteria: []string{"Accept valid input"}, Evidence: []gate.CriterionEvidence{}},
	}
	change, version := hubtest.SeedAnalyticsChange(t, f.repo, f.details, scope.Organization, scope.Project, issue.WorkItemID, "change-escape", now.Add(-time.Hour), &landing)
	content := eventstore.NewContent(f.details)
	actor := tracker.Actor{Kind: "human", PrincipalID: "example"}
	escapes := []tracker.QualityEscape{
		{OccurrenceID: strings.Repeat("e", 40), Kind: "revert", ObservedAt: now.Add(-30 * time.Minute), Cause: "missing_criterion", EvidenceReference: "revert_commit", EvidenceQuote: "This reverts commit " + landing.MergeSHA, BasisQuote: "Must accept valid input"},
		{OccurrenceID: strings.Repeat("f", 64), Kind: "scheduled_failure", ObservedAt: now.Add(-20 * time.Minute), Cause: "infrastructure", InstanceID: "github-actions", EvidenceReference: "https://github.com/example/repo/actions/runs/123", EvidenceQuote: "Backend startup failed", BasisQuote: "Backend startup failed"},
	}
	for index, escape := range escapes {
		discussion := tracker.ChangeDiscussion{
			ID:        fmt.Sprintf("disc-%d", index+1),
			VersionID: version.ID,
			Body:      "Assessment",
			Actor:     actor,
			CreatedAt: escape.ObservedAt,
			Escape:    &escape,
		}
		row, err := content.PrepareEvidence(t.Context(), eventstore.Evidence{
			OrganizationID:   scope.Organization,
			ChangeID:         change.ID,
			VersionID:        &version.ID,
			Kind:             "discussion",
			Sequence:         int64(index + 1),
			ActorKind:        actor.Kind,
			ActorPrincipalID: actor.PrincipalID,
			CreatedAt:        escape.ObservedAt,
			ReportEscape: &reportstore.EscapeProjection{
				OccurrenceID:  escape.OccurrenceID,
				Kind:          escape.Kind,
				Cause:         escape.Cause,
				ObservedAt:    escape.ObservedAt,
				InstanceID:    escape.InstanceID,
				HumanOverride: escape.HumanOverride,
			},
		}, hubtest.HistoryJSON(t, discussion))
		if err != nil {
			t.Fatal(err)
		}
		if err := f.repo.WriteTenant(t.Context(), scope.Organization, corestore.Serving, func(w tenantstore.Writer) error { _, err := w.AppendEvidence(t.Context(), row); return err }); err != nil {
			t.Fatal(err)
		}
	}
	w := operatortool.AnalyticsWindow{From: now.Add(-2 * time.Hour), To: now.Add(time.Second), Bucket: time.Hour}
	got, err := f.service.ReadQuality(t.Context(), scope, operatortool.AnalyticsRequest{Limit: 10}, w)
	if err != nil || got.Escapes != 2 || got.LandedVersions != 1 || got.Causes["infrastructure"] != 1 || got.Causes["missing_criterion"] != 1 || got.EscapePercent == nil || *got.EscapePercent != 100 {
		t.Fatalf("quality read = %+v, error = %v", got, err)
	}
}

func TestQualityCauseEvidence(t *testing.T) {
	t.Parallel()
	snapshot := &tracker.LandingQualitySnapshot{IssueBody: "Contract: inputs must be valid", Criteria: []string{"Reject invalid input"}, Evidence: []gate.CriterionEvidence{{Criterion: "Reject invalid input", Kind: gate.EvidenceTest, Reference: "TestInvalidInput", Behavior: "Asserts invalid input rejected"}}}
	for _, tt := range []struct {
		name, cause, criterion, quote string
		missing, valid                bool
	}{
		{"covered criterion and evidence", "validator_miss", "Reject invalid input", "TestInvalidInput", false, true},
		{"invented criterion", "validator_miss", "Reject unknown input", "TestInvalidInput", false, false},
		{"invented evidence", "validator_miss", "Reject invalid input", "TestOther", false, false},
		{"missing criterion grounded in contract", "missing_criterion", "", "inputs must be valid", false, true},
		{"missing criterion cannot name a covered criterion", "missing_criterion", "Reject invalid input", "inputs must be valid", false, false},
		{"missing section is not complete contract", "missing_criterion", "", "inputs must be valid", true, false},
		{"weak contract quoted", "underspecified_issue", "", "inputs must be valid", false, true},
		{"invented contract", "underspecified_issue", "", "Invented contract", false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			copy := *snapshot
			if tt.missing {
				copy.Missing = []string{"Must not break"}
			}
			err := changerules.ValidateQualityBasis(&copy, tracker.QualityEscape{Cause: tt.cause, Criterion: tt.criterion, BasisQuote: tt.quote})
			if (err == nil) != tt.valid {
				t.Fatalf("classification error = %v", err)
			}
		})
	}
}
