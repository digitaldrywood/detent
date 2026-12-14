package hubserver

import (
	"context"
	"encoding/json"
	"fmt"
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
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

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
	payload, err := eventstore.NewContent(s.RunDetailStore()).PrepareReceipt(ctx, eventstore.Receipt{OrganizationID: scope.Organization}, raw)
	return projectstore.IntakeBatch{ProjectID: scope.Project, ID: batch.ID, Revision: batch.Revision, Status: batch.Status, HubOwned: batch.HubOwned, Payload: payload}, err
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
		scope, err := service.githubImportService().IntegrationScope(t.Context(), "org", project)
		if err != nil {
			t.Fatal(err)
		}
		page, err := (gitHubLifecycleImporter{}).FetchImportPage(t.Context(), GitHubImportRequest{Repository: scope.IntegrationRepository, IssueNumber: 1, Stage: "issue"})
		if err != nil {
			t.Fatal(err)
		}
		snapshot := linkedSnapshotFromSource(*page.Issue, now.Add(-time.Hour))
		issue, err := service.githubImportService().ImportSnapshotRecord(t.Context(), scope, "seed:"+string(project), tracker.GitHubIssuePreview{URL: page.Issue.URL, Number: 1}, snapshot, "Triage", nil)
		if err != nil {
			t.Fatal(err)
		}
		items[project] = issue.WorkItemID
	}
	return service, &now, items
}

type batchFixture struct {
	nativeFixture
	runner   runnerFixture
	details  *memoryRunDetails
	batch    *tracker.GitHubBatch
	sequence int
	clock    *leaseTestClock
}

func newBatchFixture(t *testing.T) *batchFixture {
	t.Helper()
	clock := &leaseTestClock{value: time.Now().UTC().Truncate(time.Microsecond)}
	details := &memoryRunDetails{}
	service := newPostgresNativeService(t, Config{RunDetails: details, Clock: clock.Now})
	f := newNativeFixture(t, service, "", "Example batch")
	if err := f.service.stopGitHubWebhookMaintenance(); err != nil {
		t.Fatal(err)
	}
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
		project, err := writer.ProjectRecord(t.Context(), f.project.ID)
		if err != nil {
			return err
		}
		project.Settings.RepositoryEnabled = true
		project.Settings.Repository, project.Settings.CheckoutRepository, project.Settings.Intake = "example-org/example-project", "example-org/example-project", "manual"
		project.States = hubrecords.NativeTriageStates(append(project.States, tracker.NativeState{Name: "Backlog", OperatorOnly: true, Transitions: []string{"Todo"}}, tracker.NativeState{Name: "Blocked", Transitions: []string{"Todo", "Backlog"}}))
		_, err = writer.UpdateProjectRecord(t.Context(), project)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	runner := prepareRunner(t, f, runnerauth.Read, runnerauth.Heartbeat)
	runner.enroll(t)
	fixture := &batchFixture{nativeFixture: f, runner: runner, details: details, clock: clock}
	fixture.heartbeat(t)
	return fixture
}

func (f *batchFixture) scope(t *testing.T) hubscope.NativeScope {
	t.Helper()
	credential, _, err := f.service.authenticateTenantAPIHash(t.Context(), f.project.OrganizationID, apikey.HashToken(f.token), "", "")
	if err != nil {
		t.Fatal(err)
	}
	return hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID, Credential: credential}
}

func (f *batchFixture) refresh(t *testing.T) {
	t.Helper()
	batch, err := f.service.githubImportService().LoadBatchRecord(t.Context(), f.scope(t))
	if err != nil {
		t.Fatal(err)
	}
	f.batch = batch
}

func (f *batchFixture) command(t *testing.T, request tracker.GitHubBatchCommand, status int) {
	t.Helper()
	f.sequence++
	request.IdempotencyKey = fmt.Sprint("command-", f.sequence)
	if f.batch != nil {
		request.Revision = f.batch.Revision
	}
	response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/onboarding/issue-intake", testHubAdminToken, request)
	requireNativeStatus(t, response, status)
	if status == http.StatusOK {
		var view githubBatchView
		decodeHubResponse(t, response, &view)
		f.batch = view.Batch
	}
}

func (f *batchFixture) heartbeat(t *testing.T) *tracker.GitHubBatchTask {
	t.Helper()
	response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/machines/"+string(f.runner.binding.MachineID)+"/heartbeat", f.runner.redemption.Credential, map[string]any{"version": "test", "capacity": 1, "display_name": "runner", "checkout_repository": "example-org/example-project", "local_checks": runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "passed", ProviderKinds: []string{"codex"}}})
	requireNativeStatus(t, response, http.StatusOK)
	var routing runnerauth.RoutingSnapshot
	decodeHubResponse(t, response, &routing)
	return routing.GitHubIntake
}

func previewIssue(number int, closed bool) tracker.GitHubIssuePreview {
	return tracker.GitHubIssuePreview{Number: number, ID: fmt.Sprint("I_", number), URL: fmt.Sprintf("https://github.com/example-org/example-project/issues/%d", number), Title: fmt.Sprint("Source ", number), Body: "Preview", Closed: closed, Labels: []string{"enhancement"}}
}

func batchSnapshot(number int) tracker.GitHubIssueSnapshot {
	snapshot := linkedSnapshot()
	snapshot.URL = previewIssue(number, false).URL
	snapshot.Provenance.ExternalID = previewIssue(number, false).ID
	snapshot.Comments[0].Provenance.ExternalID = fmt.Sprint("C_", number)
	return snapshot
}

func testGitHubBatchIssuer(t *testing.T, service *Service, organization tracker.OrganizationID, project tracker.ProjectID) hubscope.NativeScope {
	t.Helper()
	credential, _, err := service.authenticateTenantAPIHash(t.Context(), organization, apikey.HashToken(testHubAdminToken), "", "")
	if err != nil {
		t.Fatal(err)
	}
	scope := hubscope.NativeScope{Organization: organization, Project: project, Credential: credential}
	issuer := hubscope.OperatorChatIdentity{Identity: hubscope.OperatorIdentity(credential, string(organization))}
	authority := scope
	scope.GitHubIntakeRevision = &hubscope.GitHubIntakeRevision{Issuer: &issuer, Authority: &authority}
	return scope
}

func testLoadGitHubBatchState(ctx context.Context, s *Service, scope hubscope.NativeScope) (*testGitHubBatchRecord, error) {
	if s.config.TenantRepository == nil {
		return nil, hubapi.ErrPostgresFeatureUnavailable
	}
	var row projectstore.IntakeBatch
	err := s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := s.AuthorizeAccessScope(ctx, r, scope, false); err != nil {
			return err
		}
		reader, ok := r.(projectstore.IntakeBatchReader)
		if !ok {
			return hubapi.ErrPostgresFeatureUnavailable
		}
		var err error
		row, err = reader.ProjectIntakeBatch(ctx, scope.Project)
		return err
	})
	if err != nil {
		return nil, err
	}
	raw, err := eventstore.NewContent(s.RunDetailStore()).Receipt(ctx, row.Payload)
	if err != nil {
		return nil, err
	}
	var batch testGitHubBatchRecord
	if err := json.Unmarshal(raw, &batch); err != nil {
		return nil, err
	}
	batch.ID, batch.Revision, batch.Status, batch.HubOwned = row.ID, row.Revision, row.Status, row.HubOwned
	return &batch, nil
}

func testBindGitHubBatchIssuer(ctx context.Context, s *Service, scope hubscope.NativeScope, record *testGitHubBatchRecord) (hubscope.NativeScope, error) {
	if record.Issuer == nil || !record.Issuer.Valid() || record.Issuer.OrganizationID != string(scope.Organization) || record.RequestedBy == nil {
		return scope, &hubapi.NativeError{Code: "intake_authority_unavailable", Message: "Confirm the intake with current operator authority before continuing", Status: http.StatusConflict, PublicMessage: true}
	}
	authority, err := s.ResolveOperatorChatAuthority(ctx, record.Issuer.Identity, record.Issuer.Origin)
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
