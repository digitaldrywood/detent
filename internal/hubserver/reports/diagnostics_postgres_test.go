package reports

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/diagnosticstore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type diagnosticsPostgresFixture struct {
	repository   *postgres.Repository
	admin        *sql.DB
	details      *hubtest.Details
	service      *Service
	project      tracker.ProjectID
	owner        hubtest.SeededMember
	organization tracker.OrganizationID
	now          time.Time
}

func diagnosticsPostgresFixtures(t *testing.T) []diagnosticsPostgresFixture {
	t.Helper()
	admin := hubtest.Database(t)
	now := time.Date(2026, time.November, 3, 12, 0, 0, 0, time.UTC)
	repository := hubtest.RepositoryOn(t, admin, hubtest.WithMaxConnections(4), hubtest.WithClock(func() time.Time { return now }))
	fixtures := []diagnosticsPostgresFixture{}
	for _, organization := range []tracker.OrganizationID{"org_first", "org_second"} {
		details := hubtest.NewDetails()
		hubtest.Organization(t, repository, hubtest.OrganizationOptions{ID: organization, Now: now})
		project := hubtest.Project(t, repository, organization, hubtest.ProjectOptions{Name: "Diagnostics project"})
		owner := hubtest.Member(t, repository, organization, hubtest.MemberOptions{Role: "owner", Projects: []tracker.ProjectID{project.ID}, Now: now})
		org := organization
		service := New(Deps{
			TenantRepository: repository,
			Clock:            func() time.Time { return now },
			Organization:     func() tracker.OrganizationID { return org },
			RunDetailStore:   func() attachment.DetailStore { return details },
		})
		fixtures = append(fixtures, diagnosticsPostgresFixture{
			repository:   repository,
			admin:        admin,
			details:      details,
			service:      service,
			project:      project.ID,
			owner:        owner,
			organization: organization,
			now:          now,
		})
	}
	return fixtures
}

func diagnosticsFixtureSnapshot(t *testing.T, f diagnosticsPostgresFixture, project tracker.ProjectID, w operatortool.AnalyticsWindow) diagnosticstore.Snapshot {
	t.Helper()
	var snapshot diagnosticstore.Snapshot
	if err := f.repository.ReadTenantSnapshot(t.Context(), f.organization, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		snapshot, err = r.(diagnosticstore.Reader).DiagnosticsSnapshot(t.Context(), []tracker.ProjectID{project}, w.From, w.To, w.To, "")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestDiagnosticsReportsPartialPopulationAndScopesProjects(t *testing.T) {
	t.Parallel()
	for _, f := range diagnosticsPostgresFixtures(t) {
		t.Run(string(f.organization), func(t *testing.T) {
			now := f.now.UTC().Truncate(time.Hour)
			w := operatortool.AnalyticsWindow{From: now.Add(-24 * time.Hour), To: now, Bucket: time.Hour}
			history := map[tracker.OrganizationID]int{"org_first": 4 * MaxAnalyticsPopulation, "org_second": 40 * MaxAnalyticsPopulation}[f.organization]
			for _, project := range []tracker.ProjectID{f.project, "prj_diagnostics_other"} {
				data := tracker.NativeRunData{Outcome: "failed", Runtime: &tracker.NativeRuntimeObservation{Landing: &tracker.NativeLandingReceipt{RefusalKind: "conflict"}}}
				hubtest.SeedDiagnosticAttempts(t.Context(), t, f.repository, f.admin, f.details, f.organization, project, tracker.NativeWorkItemID(string(project)+"-diagnostic-source"), string(project)+"-recent", 4*MaxAnalyticsPopulation, MaxAnalyticsPopulation, now.Add(-2*time.Hour), now.Add(-time.Hour), data)
				hubtest.SeedDiagnosticAttempts(t.Context(), t, f.repository, f.admin, f.details, f.organization, project, tracker.NativeWorkItemID(string(project)+"-historical-source"), string(project)+"-old", history, 0, now.Add(-2400*time.Hour), now.Add(-2400*time.Hour), data)
			}
			if _, err := f.admin.ExecContext(t.Context(), `INSERT INTO attempt_usage(organization_id,project_id,attempt_id,period,provider,model,input,cached_input,output,cost_estimate,currency,updated_at) SELECT a.organization_id,i.project_id,a.id,a.updated_at+n*interval '1 microsecond','provider','model',1,0,1,1,'USD',a.updated_at FROM native_attempts a JOIN issues i ON i.organization_id=a.organization_id AND i.id=a.issue_id CROSS JOIN generate_series(1,12)n WHERE a.organization_id=$1`, f.organization); err != nil {
				t.Fatal(err)
			}
			if _, err := f.admin.ExecContext(t.Context(), `UPDATE native_attempts SET status='running' WHERE organization_id=$1 AND id=$2`, f.organization, string(f.project)+"-recent-attempt-1"); err != nil {
				t.Fatal(err)
			}
			credential := hubapi.APICredential{
				Hosted: &auth.HostedIdentity{
					Subject:        f.owner.Member.UserID,
					OrganizationID: string(f.organization),
				},
				HostedRole: f.owner.Member.Role,
			}
			report, err := f.service.ReadDiagnosticsTenant(t.Context(), credential, w, f.project)
			if err != nil {
				t.Fatal(err)
			}
			if report.Coverage[1].Observed == nil || *report.Coverage[1].Observed != MaxAnalyticsPopulation || !report.Partial || len(report.Refused) != 1 || report.Refused[0].Reason != "conflict" || report.Refused[0].Count != MaxAnalyticsPopulation {
				t.Fatalf("bounded diagnostics population: %+v", report)
			}
			if _, err := f.service.ReadDiagnosticsTenant(t.Context(), credential, w, "prj_foreign"); err != operatortool.ErrAccessDenied {
				t.Fatalf("unreadable diagnostic project error=%v", err)
			}
		})
	}
}

func TestDiagnosticsRefusalPageByteParity(t *testing.T) {
	t.Parallel()
	for _, f := range diagnosticsPostgresFixtures(t) {
		t.Run(string(f.organization), func(t *testing.T) {
			now := f.now.UTC().Truncate(time.Hour)
			w := operatortool.AnalyticsWindow{From: now.Add(-24 * time.Hour), To: now, Bucket: time.Hour}
			signatures := make([]NativeFailureSignature, 0, 51)
			for i := range 50 {
				example := fmt.Sprintf("failure %c%c ", 'g'+i/20, 'g'+i%20) + strings.Repeat("z", 501)
				signatures = append(signatures, NativeFailureSignature{Signature: example[:256], Example: example[:512], Class: "attempt", Count: 1, WorkItems: []string{fmt.Sprintf("item-%d", i)}, WorkItemsCount: 1, FirstSeen: now.Add(-time.Hour), LastSeen: now.Add(-time.Hour), Cost: 123456789.125, Tokens: 999999999999, SlotMinutes: 60})
			}
			signatures = append(signatures, NativeFailureSignature{Signature: "landing refused: conflict", Example: "landing refused: conflict", Class: "merge", Count: 1, WorkItems: []string{"conflict-item"}, WorkItemsCount: 1, FirstSeen: now.Add(-time.Hour), LastSeen: now.Add(-time.Hour), Cost: 123456789.125, Tokens: 999999999999, SlotMinutes: 60})
			size := 2
			for _, signature := range signatures {
				raw, err := json.Marshal(signature)
				if err != nil {
					t.Fatal(err)
				}
				size += len(raw) + 1
			}
			padding := operatortool.WorkListPageBytes + 1 - size
			if padding < 0 {
				t.Fatalf("fixture already exceeds byte limit: %d", size)
			}
			for i := range 50 {
				signatures[i].WorkItems[0] += strings.Repeat("z", padding/50)
				if i < padding%50 {
					signatures[i].WorkItems[0] += "z"
				}
			}
			for i, signature := range signatures {
				data := tracker.NativeRunData{Outcome: "failed", TerminalFailure: &tracker.NativeTerminalFailure{Error: signature.Example}}
				if signature.Class == "merge" {
					data = tracker.NativeRunData{Outcome: "failed", Runtime: &tracker.NativeRuntimeObservation{Landing: &tracker.NativeLandingReceipt{RefusalKind: "conflict"}}}
				}
				prefix := fmt.Sprintf("boundary-%d", i)
				hubtest.SeedDiagnosticAttempts(t.Context(), t, f.repository, f.admin, f.details, f.organization, f.project, tracker.NativeWorkItemID(signature.WorkItems[0]), prefix, 1, 1, now.Add(-2*time.Hour), signature.LastSeen, data)
				if _, err := f.admin.ExecContext(t.Context(), `UPDATE native_attempts SET updated_at=$3 WHERE organization_id=$1 AND id=$2`, f.organization, prefix+"-attempt-1", signature.LastSeen); err != nil {
					t.Fatal(err)
				}
				if _, err := f.admin.ExecContext(t.Context(), `INSERT INTO attempt_usage(organization_id,project_id,attempt_id,period,provider,model,input,cached_input,output,cost_estimate,currency,updated_at) VALUES($1,$2,$3,$4,'provider','model',$5,0,0,$6,'USD',$4)`, f.organization, f.project, prefix+"-attempt-1", signature.LastSeen, signature.Tokens, signature.Cost); err != nil {
					t.Fatal(err)
				}
			}
			snapshot := diagnosticsFixtureSnapshot(t, f, f.project, w)
			values := make(map[string]tracker.NativeRunData)
			content := eventstore.NewContent(f.details)
			for _, attempt := range snapshot.AttemptRecords {
				event, err := content.Event(t.Context(), attempt.Event)
				if err != nil {
					t.Fatal(err)
				}
				if event.Data.Run == nil {
					t.Fatal("typed attempt lost payload")
				}
				values[attempt.ID] = *event.Data.Run
			}
			failures := DiagnosticNativeFailures(snapshot, values, w)
			actual := GroupNativeFailures(failures)
			if !reflect.DeepEqual(actual, signatures) {
				t.Fatal("typed PostgreSQL failures lost full signatures, cost, tokens, timing or identity")
			}
			for _, test := range []struct {
				name                       string
				offset, limit, count, trim int
			}{{"byte clipped before refusal", 0, 100, 50, 0}, {"exact byte limit includes refusal", 0, 100, 51, 1}, {"below byte limit includes refusal", 0, 100, 51, 2}, {"row clipped before refusal", 0, 50, 50, 0}, {"refusal on next page", 50, 100, 1, 0}} {
				t.Run(test.name, func(t *testing.T) {
					expected := append([]NativeFailureSignature(nil), signatures...)
					first := signatures[0].WorkItems[0]
					expected[0].WorkItems = []string{first[:len(first)-test.trim]}
					input := append([]NativeFailureSignature(nil), actual...)
					input[0].WorkItems = []string{actual[0].WorkItems[0][:len(actual[0].WorkItems[0])-test.trim]}
					got := NativeFailureSignaturePage(input, test.offset, test.limit)
					want := NativeFailureSignaturePage(expected, test.offset, test.limit)
					if len(got.Items) != test.count || !reflect.DeepEqual(got, want) {
						t.Fatalf("failure page differs from existing byte/row pagination: count=%d want=%d", len(got.Items), test.count)
					}
					if snapshot.Partial {
						t.Fatal("byte or row pagination changed population partial")
					}
				})
			}
		})
	}
}
