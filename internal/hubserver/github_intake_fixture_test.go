package hubserver

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const githubBatchMaintenanceLimit = 100

type testGitHubBatchRecord struct {
	tracker.GitHubBatch
	RequireAdminKey  bool                           `json:"require_admin_key,omitempty"`
	Issuer           *hubscope.OperatorChatIdentity `json:"issuer,omitempty"`
	FallbackRunnerID string                         `json:"fallback_runner_id,omitempty"`
}

func linkedSourceNumber(source string) int {
	_, _, number, err := tracker.ParseGitHubIssueURL(source)
	if err != nil {
		return 0
	}
	return number
}

func testLoadGitHubBatchState(ctx context.Context, s *Service, scope hubscope.NativeScope) (*testGitHubBatchRecord, error) {
	if s.config.TenantRepository == nil {
		return nil, hubapi.ErrPostgresFeatureUnavailable
	}
	var row projectstore.IntakeBatch
	err := s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := s.authorizeAccessScope(ctx, r, scope, false); err != nil {
			return err
		}
		var err error
		reader, ok := r.(projectstore.IntakeBatchReader)
		if !ok {
			return hubapi.ErrPostgresFeatureUnavailable
		}
		row, err = reader.ProjectIntakeBatch(ctx, scope.Project)
		return err
	})
	if err != nil {
		return nil, err
	}
	raw, err := eventstore.NewContent(s.runDetailStore()).Receipt(ctx, row.Payload)
	if err != nil {
		return nil, err
	}
	var batch testGitHubBatchRecord
	if err := json.Unmarshal(raw, &batch); err != nil {
		return nil, err
	}
	return &batch, nil
}

func testPrepareGitHubBatchRecord(ctx context.Context, s *Service, scope hubscope.NativeScope, batch *tracker.GitHubBatch) (projectstore.IntakeBatch, error) {
	record := testGitHubBatchRecord{GitHubBatch: *batch}
	if scope.GitHubIntakeRevision != nil {
		record.RequireAdminKey = scope.GitHubIntakeRevision.RequireAdminKey
		record.Issuer = scope.GitHubIntakeRevision.Issuer
		record.FallbackRunnerID = scope.GitHubIntakeRevision.FallbackRunner
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return projectstore.IntakeBatch{}, err
	}
	payload, err := eventstore.NewContent(s.runDetailStore()).PrepareReceipt(ctx, eventstore.Receipt{OrganizationID: scope.Organization}, raw)
	return projectstore.IntakeBatch{ProjectID: scope.Project, ID: batch.ID, Revision: batch.Revision, Status: batch.Status, HubOwned: batch.HubOwned, Payload: payload}, err
}

func testSaveGitHubBatchRecord(ctx context.Context, s *Service, scope hubscope.NativeScope, batch *tracker.GitHubBatch) error {
	expected := batch.Revision
	batch.Revision++
	row, err := testPrepareGitHubBatchRecord(ctx, s, scope, batch)
	if err != nil {
		return err
	}
	return s.config.TenantRepository.WriteTenant(ctx, scope.Organization, corestore.Background, func(w tenantstore.Writer) error {
		if err := s.authorizeAccessScope(ctx, w, scope, true); err != nil {
			return err
		}
		writer, ok := w.(projectstore.IntakeBatchWriter)
		if !ok {
			return hubapi.ErrPostgresFeatureUnavailable
		}
		return writer.SaveProjectIntakeBatch(ctx, row, expected)
	})
}

func testBindGitHubBatchIssuer(ctx context.Context, s *Service, scope hubscope.NativeScope, record *testGitHubBatchRecord) (hubscope.NativeScope, error) {
	if record.Issuer == nil || !record.Issuer.Valid() || record.Issuer.OrganizationID != string(scope.Organization) || record.RequestedBy == nil {
		return scope, &hubapi.NativeError{Code: "intake_authority_unavailable", Message: "Confirm the intake with current operator authority before continuing", Status: http.StatusConflict, PublicMessage: true}
	}
	authority, err := s.resolveOperatorChatAuthority(ctx, record.Issuer.Identity, record.Issuer.Origin)
	if err != nil {
		return scope, err
	}
	required := apikey.ScopeWrite
	if record.RequireAdminKey {
		required = apikey.ScopeAdmin
	}
	if err := authority.Check(ctx, operatortool.Requirement{Scope: required, OrganizationID: string(scope.Organization), ProjectID: string(scope.Project)}); err != nil {
		return scope, err
	}
	issuer, err := (hubProjectExecutor{s}).projectScope(authority.BindContext(ctx))
	if err != nil {
		return scope, err
	}
	issuer.Project = scope.Project
	issuer.RequireHostedAdmin = record.RequireAdminKey
	scope.GitHubIntakeRevision = &hubscope.GitHubIntakeRevision{BatchID: record.ID, Revision: record.Revision, Issuer: record.Issuer, Authority: &issuer, FallbackRunner: record.FallbackRunnerID, RequireAdminKey: record.RequireAdminKey}
	scope.SourceActor = record.RequestedBy
	return scope, nil
}

func gitHubWebhookRecordFixture(t *testing.T) (*Service, *time.Time, map[tracker.ProjectID]tracker.NativeWorkItemID) {
	t.Helper()
	repository := projectRecordPostgres(t)
	now := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	service := &Service{localOrganization: "org", notifications: newNotificationBroker(), database: &database{now: clock, hostedOrganization: "org"}, config: (Config{TenantRepository: repository, AccessRepository: repository, RunDetails: &memoryRunDetails{}, Clock: clock}).Normalized()}
	seedPostgresHubAdmin(t, repository, service, nativeOrganization{ID: "org", Name: "Example", Slug: "example"})
	items := make(map[tracker.ProjectID]tracker.NativeWorkItemID)
	for _, project := range []tracker.ProjectID{"first", "second"} {
		if err := repository.WriteTenant(t.Context(), "org", corestore.Serving, func(w tenantstore.Writer) error {
			record, err := w.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: "org", ID: project, Name: string(project), Profile: "native"}, States: hubrecords.NativeTriageStates(nativeFixtureStates())})
			if err != nil {
				return err
			}
			record.Settings.Repository, record.Settings.Intake = "example-org/example-project", "manual"
			_, err = w.UpdateProjectRecord(t.Context(), record)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		scope, err := service.gitHubIntegrationScope(t.Context(), "org", project)
		if err != nil {
			t.Fatal(err)
		}
		page, err := (gitHubLifecycleImporter{}).FetchImportPage(t.Context(), GitHubImportRequest{Repository: scope.IntegrationRepository, IssueNumber: 1, Stage: "issue"})
		if err != nil {
			t.Fatal(err)
		}
		snapshot := linkedSnapshotFromSource(*page.Issue, now.Add(-time.Hour))
		issue, err := service.importGitHubSnapshotRecord(t.Context(), scope, "seed:"+string(project), tracker.GitHubIssuePreview{URL: page.Issue.URL, Number: 1}, snapshot, "Triage", nil)
		if err != nil {
			t.Fatal(err)
		}
		items[project] = issue.WorkItemID
	}
	return service, &now, items
}
