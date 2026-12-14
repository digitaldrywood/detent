package hubserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/claimapi"
	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type stalePreviewRepository struct {
	tenantstore.Repository
}

func (r stalePreviewRepository) ReadTenant(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, read func(tenantstore.Reader) error) error {
	return r.Repository.ReadTenant(ctx, organization, workload, func(reader tenantstore.Reader) error {
		return read(stalePreviewReader{Reader: reader})
	})
}

func (r stalePreviewRepository) ReadTenantSnapshot(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, read func(tenantstore.Reader) error) error {
	return r.Repository.(tenantstore.SnapshotRepository).ReadTenantSnapshot(ctx, org, workload, func(reader tenantstore.Reader) error {
		return read(stalePreviewReader{Reader: reader})
	})
}

type stalePreviewReader struct {
	tenantstore.Reader
}

func (r stalePreviewReader) CandidatePage(ctx context.Context, query claimstore.CandidateQuery) (claimstore.CandidatePage, error) {
	page, err := r.Reader.CandidatePage(ctx, query)
	if err == nil && len(page.Items) > 0 {
		page.Items[0].Revision++
	}
	return page, err
}

func (r stalePreviewReader) ClaimAuditDispositionRows(ctx context.Context, project tracker.ProjectID, ids []int64) (map[int64][]eventstore.AuditDisposition, error) {
	return r.Reader.(tenantstore.ClaimAuditDispositionRowsReader).ClaimAuditDispositionRows(ctx, project, ids)
}

func (r stalePreviewReader) ClaimChangeRows(ctx context.Context, project tracker.ProjectID, ids []string) (map[string]tenantstore.BoardChangeRows, error) {
	return r.Reader.(tenantstore.ClaimChangeRowsReader).ClaimChangeRows(ctx, project, ids)
}

func (r stalePreviewReader) ClaimPreviewPlanRows(ctx context.Context, project tracker.ProjectID, candidates []claimstore.Candidate) ([]tenantstore.ClaimPreviewPlanRow, error) {
	reader, ok := r.Reader.(tenantstore.ClaimPreviewPlanRowsReader)
	if !ok {
		return nil, corestore.ErrNotFound
	}
	return reader.ClaimPreviewPlanRows(ctx, project, candidates)
}

func TestNativeClaimRequiresReportedProviderSelection(t *testing.T) {
	t.Parallel()
	f := newDefaultNativeFixture(t, Config{})
	for _, selected := range []bool{false, true} {
		t.Run(fmt.Sprintf("selected_%t", selected), func(t *testing.T) {
			issue := f.create(t, fmt.Sprintf("Provider selection %t", selected))
			worker := f.worker(t, fmt.Sprintf("Example runner %t", selected))
			credential, status, err := f.service.authenticateTenantAPIHash(t.Context(), f.project.OrganizationID, apikey.HashToken(worker), "", "")
			if err != nil || status != http.StatusOK {
				t.Fatalf("runner authentication=%d %v", status, err)
			}
			reportRunnerCapacity(t, f.service, f.base, worker, credential.Runner.MachineID, "Example runner", isolation.Report{"codex": {isolation.NativeTrusted, isolation.Sandbox}}, 1)
			report := providercapacity.Report{Provider: "example-provider", Backend: "codex", AccountAlias: credential.Runner.RunnerID, Billing: "subscription", Models: []string{"example-model"}, MaxConcurrent: 1, Availability: "exhausted", ObservedAt: f.service.config.Clock()}
			if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
				return w.ReplaceRunnerProviderReports(t.Context(), credential.Runner.RunnerID, []providercapacity.Report{report})
			}); err != nil {
				t.Fatal(err)
			}
			claim := tracker.NativeClaim{PolicyID: hubTestPolicy().ID, WorkItemID: issue.WorkItemID, MachineID: credential.Runner.MachineID, SessionID: fmt.Sprintf("provider-selection-%t", selected), TTLSeconds: 90, ProtocolMajor: tracker.NativeProtocolMajor, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability}}
			want := http.StatusConflict
			if selected {
				want = http.StatusOK
				claim.Capabilities = append(claim.Capabilities, tracker.NativeProviderCapacityCapability)
				claim.ProviderCandidates = []tracker.NativeCapacityCandidate{{WorkItemID: issue.WorkItemID, Revision: issue.Revision, Requirement: providercapacity.Requirement{Role: "code", Backend: report.Backend, Model: report.Models[0]}}}
			}
			response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", worker, claim)
			requireNativeStatus(t, response, want)
			if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
				item, err := r.WorkItem(t.Context(), f.project.ID, issue.WorkItemID)
				if err != nil {
					return err
				}
				lease, err := r.ActiveLeaseForIssue(t.Context(), item.ID)
				if !selected {
					if !errors.Is(err, corestore.ErrNotFound) {
						t.Fatalf("unselected provider acquired lease=%+v error=%v", lease, err)
					}
					return nil
				}
				if err != nil {
					return err
				}
				reservation, err := r.ProviderReservation(t.Context(), tracker.LeaseID(lease.LeaseID))
				if err == nil && reservation.Reservation.Report.AccountAlias != report.AccountAlias {
					t.Fatalf("selected provider reservation=%+v", reservation)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestNativeClaimUsesHeartbeatTimeAtWriteValidation(t *testing.T) {
	t.Parallel()
	repository := projectRecordPostgres(t)
	clock := &leaseTestClock{value: time.Now().UTC().Truncate(time.Microsecond)}
	service := openPostgresHubTestService(t, repository, Config{
		RunDetails: &memoryRunDetails{}, Clock: clock.Now,
		SecretKeys: secretTestKeys(t, "1", "1"),
	})
	service.config.NativeRunEvents = tenantNativeRunEventParticipant{service: service}
	organization, err := service.createNativeOrganizationFor(t.Context(), "Example organization")
	if err != nil {
		t.Fatal(err)
	}
	seedPostgresHubAdmin(t, repository, service, organization)
	projectPath := "/api/v2/organizations/" + string(organization.ID) + "/projects"
	projectResponse := performHubAPIRequest(t, service, http.MethodPost, projectPath, testHubAdminToken, map[string]any{"idempotency_key": "heartbeat-race-project", "name": "Example project", "grant_access": true, "states": nativeFixtureStates()})
	requireNativeStatus(t, projectResponse, http.StatusCreated)
	var project tracker.NativeProject
	decodeHubResponse(t, projectResponse, &project)
	descriptor := hubTestPolicy()
	policyRevision, err := eventstore.NewContent(service.config.RunDetails).PrepareProjectPolicy(t.Context(), organization.ID, descriptor)
	if err != nil {
		t.Fatal(err)
	}
	policyRevision.ProjectID = project.ID
	policyRevision.ApprovedBy = "test_hub_admin"
	policyRevision.ApprovedAt = clock.Now().UTC()
	if err := repository.WriteTenant(t.Context(), organization.ID, corestore.Serving, func(w tenantstore.Writer) error {
		return w.ApproveProjectPolicy(t.Context(), policyRevision, "")
	}); err != nil {
		t.Fatal(err)
	}
	itemsPath := projectPath + "/" + string(project.ID) + "/work-items"
	issueResponse := performHubAPIRequest(t, service, http.MethodPost, itemsPath, testHubAdminToken, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "heartbeat-race-issue"}, Title: "Example issue", Body: workItemRecordBody, State: "Todo"})
	requireNativeStatus(t, issueResponse, http.StatusOK)
	var issue tracker.NativeIssue
	decodeHubResponse(t, issueResponse, &issue)
	startedAt := clock.Now().UTC()
	const runnerID = "runner_00000000000000000000000000000001"
	const machineID = "machine_00000000000000000000000000000001"
	const credentialID = "credential_heartbeat_race"
	const enrollmentID = "enrollment_heartbeat_race"
	const secret = "example_runner_heartbeat_race_secret"
	tokenHash := apikey.HashToken(secret)
	expires := startedAt.Add(time.Hour)
	if err := repository.WriteTenant(t.Context(), organization.ID, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: organization.ID, ID: credentialID, Name: "Example runner", Hash: tokenHash, Fingerprint: hubapi.TokenFingerprint(tokenHash), Scope: "worker", NativeOnly: true, CreatedAt: startedAt, UpdatedAt: startedAt, ExpiresAt: &expires, ProjectAccess: "selected", Kind: "service"}); err != nil {
			return err
		}
		if err := w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: organization.ID, TokenID: credentialID, ProjectID: project.ID}); err != nil {
			return err
		}
		if err := w.CreateRunnerEnrollment(t.Context(), runnerstore.Enrollment{OrganizationID: organization.ID, ID: enrollmentID, RunnerID: runnerID, MachineID: machineID, TokenHash: apikey.HashToken("example_enrollment_secret"), Scope: "projects", ProjectIDs: []tracker.ProjectID{project.ID}, Operations: []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat}, CreatedAt: startedAt, ExpiresAt: expires, CreatedBy: "example-admin"}); err != nil {
			return err
		}
		if err := w.RedeemRunnerEnrollment(t.Context(), enrollmentID, runnerID, machineID, startedAt); err != nil {
			return err
		}
		if err := w.RegisterMachine(t.Context(), leasestore.Machine{OrganizationID: organization.ID, ID: machineID, Hostname: "example-host", Capacity: 1, Version: "example"}); err != nil {
			return err
		}
		if err := w.CreateRunnerIdentity(t.Context(), runnerstore.Identity{OrganizationID: organization.ID, RunnerID: runnerID, MachineID: machineID, TokenID: credentialID, EnrollmentID: enrollmentID, Scope: "projects", State: "active", Operations: []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat}, DisplayName: "Example runner", CapacityLimit: 1, ReportedCapacity: 1, ProjectIDs: []tracker.ProjectID{project.ID}, Availability: runnerstore.Availability{Timezone: "UTC", Windows: []string{"Mon-Sun 00:00-24:00"}}, CreatedAt: startedAt, ExpiresAt: expires, LastHeartbeatAt: startedAt}); err != nil {
			return err
		}
		if err := w.ReplaceRunnerBackendIsolation(t.Context(), runnerID, isolation.Report{"codex": {isolation.NativeTrusted, isolation.Sandbox}}); err != nil {
			return err
		}
		return w.UpdateRunnerCapacityConfig(t.Context(), runnerID, runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 1, ClientLimit: 1, RuntimeLimit: 1, Manageable: true, ObservedAt: startedAt})
	}); err != nil {
		t.Fatal(err)
	}
	scope := hubscope.NativeScope{Organization: organization.ID, Project: project.ID, Credential: hubapi.APICredential{ID: credentialID, Hash: tokenHash, Scope: hubapi.APIScopeWorker, Runner: runnerauth.Identity{Binding: runnerauth.Binding{RunnerID: runnerID, MachineID: machineID}, OrganizationID: organization.ID}}}
	request := tracker.NativeClaim{PolicyID: descriptor.ID, WorkItemID: issue.WorkItemID, MachineID: machineID, SessionID: "heartbeat-race-session", TTLSeconds: 300, ProtocolMajor: tracker.NativeProtocolMajor, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability}}
	plan, err := service.readNativeClaimPlan(t.Context(), scope, request, startedAt)
	if err != nil || !nativeClaimIssueContractAllowed(plan) {
		t.Fatalf("read claim plan: error=%v", err)
	}
	clock.Advance(time.Second)
	heartbeatPath := "/api/v2/organizations/" + string(organization.ID) + "/projects/" + string(project.ID) + "/machines/" + machineID + "/heartbeat"
	heartbeatResponse := performHubAPIRequest(t, service, http.MethodPost, heartbeatPath, secret, map[string]any{"display_name": "Example host", "capacity": 1, "version": "example", "os": "darwin", "architecture": "arm64", "protocol_major": tracker.NativeProtocolMajor, "backend_isolation": isolation.Report{"codex": {isolation.NativeTrusted, isolation.Sandbox}}})
	requireNativeStatus(t, heartbeatResponse, http.StatusOK)
	var identity runnerstore.Identity
	if err := repository.ReadTenant(t.Context(), organization.ID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		identity, err = r.RunnerIdentityByCredential(t.Context(), credentialID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !identity.LastHeartbeatAt.After(startedAt) || !identity.LastHeartbeatAt.Before(clock.Now().Add(runnerauth.HeartbeatTimeout)) {
		t.Fatalf("heartbeat timestamp did not advance within the valid window: %s", identity.LastHeartbeatAt)
	}
	lease, err := service.claimNativeIssueTenantWithPlan(t.Context(), scope, request, 5*time.Minute, startedAt, plan, nil)
	if err != nil {
		t.Fatalf("claim rejected a fresh identity after heartbeat advanced during planning: %v", err)
	}
	if lease.LeaseID == "" {
		t.Fatal("claim returned an empty lease ID")
	}
	future := identity
	future.LastHeartbeatAt = clock.Now().Add(time.Second)
	if runnerIdentityCanClaim(future, scope, machineID, clock.Now()) {
		t.Fatal("claim accepted a heartbeat timestamp from the future")
	}
	expired := identity
	expired.LastHeartbeatAt = clock.Now().Add(-runnerauth.HeartbeatTimeout - time.Second)
	if runnerIdentityCanClaim(expired, scope, machineID, clock.Now()) {
		t.Fatal("claim accepted an expired heartbeat")
	}
	disabled := identity
	disabled.State = "disabled"
	otherCredential := disabled
	otherCredential.TokenID = "credential_other"
	draining := identity
	draining.State = "draining"
	expiredEnrollment := expired
	expiredEnrollment.ExpiresAt = clock.Now().Add(-time.Second)
	removed := expired
	removed.RemovedAt = new(clock.Now().Add(-time.Second))
	otherMachine := expired
	otherMachine.MachineID = "machine_other"
	withoutClaim := expired
	withoutClaim.Operations = []string{runnerauth.Read, runnerauth.Heartbeat}
	staleOtherCredential := expired
	staleOtherCredential.TokenID = "credential_other"
	for _, test := range []struct {
		name     string
		identity runnerstore.Identity
		code     string
	}{
		{"active", identity, ""},
		{"disabled", disabled, "runner_disabled"},
		{"disabled other credential", otherCredential, "machine_not_found"},
		{"draining", draining, "runner_draining"},
		{"expired heartbeat", expired, "runner_offline"},
		{"heartbeat from the future", future, "runner_offline"},
		{"stale heartbeat on expired enrollment", expiredEnrollment, "machine_not_found"},
		{"stale heartbeat on removed runner", removed, "machine_not_found"},
		{"stale heartbeat on another machine", otherMachine, "machine_not_found"},
		{"stale heartbeat without claim operation", withoutClaim, "machine_not_found"},
		{"stale heartbeat on another credential", staleOtherCredential, "machine_not_found"},
	} {
		err := runnerIdentityClaimRefusal(test.identity, scope, machineID, clock.Now())
		var refusal *hubapi.NativeError
		switch {
		case test.code == "" && err != nil:
			t.Fatalf("%s refusal = %v, want none", test.name, err)
		case test.code == "machine_not_found" && !errors.Is(err, tracker.ErrMachineNotFound):
			t.Fatalf("%s refusal = %v, want machine not found", test.name, err)
		case (test.code == "runner_disabled" || test.code == "runner_draining" || test.code == "runner_offline") && (!errors.As(err, &refusal) || refusal.Code != test.code || refusal.Status != http.StatusConflict):
			t.Fatalf("%s refusal = %v, want 409 %s", test.name, err, test.code)
		}
	}
}

func TestNativeClaimTenantPersistsProviderReservationAtomicallyAndReplaysIt(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(logs.String())
		}
	})
	repository, admin := projectRecordPostgresWithAdmin(t, 3)
	clock := &leaseTestClock{value: time.Now().UTC().Truncate(time.Microsecond)}
	participant := &nativeRunEventParticipantFixture{}
	details := &memoryRunDetails{}
	service := openPostgresHubTestService(t, repository, Config{
		RunDetails: details, Clock: clock.Now,
		NativeRunEvents: participant, SecretKeys: secretTestKeys(t, "1", "1"), Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	})
	organization, err := service.createNativeOrganizationFor(t.Context(), "Example organization")
	if err != nil {
		t.Fatal(err)
	}
	seedPostgresHubAdmin(t, repository, service, organization)
	projectPath := "/api/v2/organizations/" + string(organization.ID) + "/projects"
	projectResponse := performHubAPIRequest(t, service, http.MethodPost, projectPath, testHubAdminToken, map[string]any{"idempotency_key": "project", "name": "Example project", "grant_access": true, "states": nativeFixtureStates()})
	requireNativeStatus(t, projectResponse, http.StatusCreated)
	var project tracker.NativeProject
	decodeHubResponse(t, projectResponse, &project)
	descriptor := hubTestPolicy()
	runDetails := service.config.RunDetails
	policyRevision, err := eventstore.NewContent(runDetails).PrepareProjectPolicy(t.Context(), organization.ID, descriptor)
	if err != nil {
		t.Fatal(err)
	}
	policyRevision.ProjectID = project.ID
	policyRevision.ApprovedBy = "test_hub_admin"
	policyRevision.ApprovedAt = service.config.Clock().UTC()
	if err := repository.WriteTenant(t.Context(), organization.ID, corestore.Serving, func(w tenantstore.Writer) error {
		return w.ApproveProjectPolicy(t.Context(), policyRevision, "")
	}); err != nil {
		t.Fatal(err)
	}
	itemsPath := projectPath + "/" + string(project.ID) + "/work-items"
	now := service.config.Clock().UTC()
	service.localOrganization = string(organization.ID)
	items := make([]tracker.NativeIssue, 0, 2)
	for _, idempotencyKey := range []string{"issue-first", "issue-second"} {
		response := performHubAPIRequest(t, service, http.MethodPost, itemsPath, testHubAdminToken, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: idempotencyKey}, Title: "Example issue", Body: workItemRecordBody, State: "Todo"})
		requireNativeStatus(t, response, http.StatusOK)
		var issue tracker.NativeIssue
		decodeHubResponse(t, response, &issue)
		items = append(items, issue)
	}
	changeResponse := performHubAPIRequest(t, service, http.MethodPost, itemsPath+"/"+string(items[0].WorkItemID)+"/changes", testHubAdminToken, tracker.CreateChange{
		Mutation: tracker.Mutation{IdempotencyKey: "shared-change"}, Title: "Shared example change",
		LinkedIssues: []tracker.NativeWorkItemID{items[1].WorkItemID},
	})
	requireNativeStatus(t, changeResponse, http.StatusOK)
	var sharedChange tracker.ChangeRequest
	decodeHubResponse(t, changeResponse, &sharedChange)
	changePath := itemsPath + "/" + string(items[0].WorkItemID) + "/changes/" + sharedChange.ID
	for _, item := range items {
		if err := service.refreshBoardRecord(t.Context(), organization.ID, viewstore.BoardCandidate{ProjectID: project.ID, WorkItemID: item.WorkItemID}, now); err != nil {
			t.Fatal(err)
		}
	}
	draftScope := hubscope.NativeScope{Organization: organization.ID, Project: project.ID, Credential: hubapi.APICredential{ID: "test_hub_admin", Hash: apikey.HashToken(testHubAdminToken), Scope: hubapi.APIScopeAdmin}}
	draftPage, err := service.readBoardRecords(t.Context(), draftScope, url.Values{"limit": {"200"}, "include": {"board"}})
	if err != nil || len(draftPage.Cards) != 2 {
		t.Fatalf("draft board cards=%d error=%v", len(draftPage.Cards), err)
	}
	for _, card := range draftPage.Cards {
		if card.Change == nil || card.Change.Status != "draft" {
			t.Fatalf("draft change status=%+v", card.Change)
		}
	}
	firstInput := changeTestInput()
	firstSource := changeTestSource(t, &firstInput)
	firstVersionResponse := performHubAPIRequest(t, service, http.MethodPost, changePath+"/versions", testHubAdminToken, tracker.PublishChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: "shared-version-first"}, ChangeVersionInput: firstInput, SourceBundle: firstSource})
	requireNativeStatus(t, firstVersionResponse, http.StatusOK)
	var firstVersion tracker.ChangeVersion
	decodeHubResponse(t, firstVersionResponse, &firstVersion)
	secondInput := changeTestInput()
	secondInput.HeadSHA = strings.Repeat("d", 40)
	secondSource := changeTestSource(t, &secondInput, []byte("second version source\n"))
	secondVersionResponse := performHubAPIRequest(t, service, http.MethodPost, changePath+"/versions", testHubAdminToken, tracker.PublishChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: "shared-version-second"}, ExpectedVersionID: firstVersion.ID, ChangeVersionInput: secondInput, SourceBundle: secondSource})
	requireNativeStatus(t, secondVersionResponse, http.StatusOK)
	var secondVersion tracker.ChangeVersion
	decodeHubResponse(t, secondVersionResponse, &secondVersion)
	if err := repository.ReadTenant(t.Context(), organization.ID, corestore.Serving, func(reader tenantstore.Reader) error {
		batchReader, ok := reader.(tenantstore.ClaimPreviewPlanRowsReader)
		if !ok {
			return corestore.ErrNotFound
		}
		batchCandidates := make([]claimstore.Candidate, 0, len(items))
		for _, issue := range items {
			item, err := reader.WorkItemByNativeID(t.Context(), issue.WorkItemID)
			if err != nil {
				return err
			}
			batchCandidates = append(batchCandidates, claimstore.Candidate{OrganizationID: item.OrganizationID, ProjectID: item.ProjectID, WorkItemID: item.NativeID, ID: item.ID, Revision: item.Revision, State: hubapi.ValueOrEmpty(item.WorkflowStateName)})
		}
		rows, err := batchReader.ClaimPreviewPlanRows(t.Context(), project.ID, batchCandidates)
		if err != nil {
			return err
		}
		if len(rows) != 2 || rows[0].Change == nil || rows[1].Change == nil || rows[0].Change.ID != sharedChange.ID || rows[1].Change.ID != sharedChange.ID {
			return fmt.Errorf("linked change was not mapped to both candidate items")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	binding := runnerauth.NewBinding()
	secret := "example_runner_secret"
	tokenHash := apikey.HashToken(secret)
	expires := now.Add(time.Hour)
	report := providercapacity.Report{Provider: "example-provider", Backend: "example-backend", AccountAlias: "example-account", SharedAccountAlias: "shared-account", Billing: "subscription", Models: []string{"example-model"}, MaxConcurrent: 1, Availability: "exhausted", ObservedAt: now}
	if err := repository.WriteTenant(t.Context(), organization.ID, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: organization.ID, ID: "credential_runner", Name: "Example runner", Hash: tokenHash, Fingerprint: hubapi.TokenFingerprint(tokenHash), Scope: "worker", NativeOnly: true, CreatedAt: now, UpdatedAt: now, ExpiresAt: &expires, ProjectAccess: "selected", Kind: "service"}); err != nil {
			return err
		}
		if err := w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: organization.ID, TokenID: "credential_runner", ProjectID: project.ID}); err != nil {
			return err
		}
		if err := w.CreateRunnerEnrollment(t.Context(), runnerstore.Enrollment{OrganizationID: organization.ID, ID: "enrollment_runner", RunnerID: binding.RunnerID, MachineID: binding.MachineID, TokenHash: apikey.HashToken("example_enrollment_secret"), Scope: "projects", ProjectIDs: []tracker.ProjectID{project.ID}, Operations: []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events}, CreatedAt: now, ExpiresAt: expires, CreatedBy: "example-admin"}); err != nil {
			return err
		}
		if err := w.RedeemRunnerEnrollment(t.Context(), "enrollment_runner", binding.RunnerID, binding.MachineID, now); err != nil {
			return err
		}
		if err := w.RegisterMachine(t.Context(), leasestore.Machine{OrganizationID: organization.ID, ID: string(binding.MachineID), Hostname: "example-host", Capacity: 2, Version: "example"}); err != nil {
			return err
		}
		if err := w.CreateRunnerIdentity(t.Context(), runnerstore.Identity{OrganizationID: organization.ID, RunnerID: binding.RunnerID, MachineID: binding.MachineID, TokenID: "credential_runner", EnrollmentID: "enrollment_runner", Scope: "projects", State: "active", Operations: []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events}, CapacityLimit: 2, ReportedCapacity: 2, ProjectIDs: []tracker.ProjectID{project.ID}, Availability: runnerstore.Availability{Timezone: "UTC", Windows: []string{"Mon-Sun 00:00-24:00"}}, CreatedAt: now, ExpiresAt: expires, LastHeartbeatAt: now}); err != nil {
			return err
		}
		if err := w.UpdateRunnerCapacityConfig(t.Context(), binding.RunnerID, runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 2, ClientLimit: 2, RuntimeLimit: 2, Manageable: true, ObservedAt: now}); err != nil {
			return err
		}
		if err := w.ReplaceRunnerBackendIsolation(t.Context(), binding.RunnerID, isolation.Report{"codex": {isolation.NativeTrusted, isolation.Sandbox}, "example-backend": {isolation.NativeTrusted, isolation.Sandbox}}); err != nil {
			return err
		}
		return w.ReplaceRunnerProviderReports(t.Context(), binding.RunnerID, []providercapacity.Report{report})
	}); err != nil {
		t.Fatal(err)
	}
	base := projectPath + "/" + string(project.ID)
	requirement := providercapacity.Requirement{Role: "code", Backend: report.Backend, Model: report.Models[0]}
	request := tracker.NativeClaim{LandingCapacity: 1, PolicyID: descriptor.ID, WorkItemID: items[0].WorkItemID, MachineID: binding.MachineID, SessionID: "session_first", TTLSeconds: 300, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability}, ProviderCandidates: []tracker.NativeCapacityCandidate{{WorkItemID: items[0].WorkItemID, Revision: items[0].Revision, Requirement: requirement}}}
	scope := hubscope.NativeScope{Organization: organization.ID, Project: project.ID, Credential: hubapi.APICredential{ID: "credential_runner", Hash: tokenHash, Scope: hubapi.APIScopeWorker, Runner: runnerauth.Identity{Binding: binding, OrganizationID: organization.ID}}}
	plan, err := service.readNativeClaimPlan(t.Context(), scope, request, now)
	if err != nil || !nativeClaimIssueContractAllowed(plan) {
		t.Fatalf("read claim plan = %+v, error %v", plan, err)
	}
	staleEvidenceSequence := plan.ChangeRecord
	staleEvidenceSequence.EvidenceSequence++
	if sameNativeClaimChangeRecord(plan.ChangeRecord, staleEvidenceSequence) {
		t.Fatal("claim writer fence accepted a changed evidence sequence")
	}
	if err := repository.ReadTenant(t.Context(), organization.ID, corestore.Serving, func(reader tenantstore.Reader) error {
		var err error
		plan.ChangePolicy, err = readCurrentChangePolicyRows(t.Context(), reader, scope)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var oldVersionRow eventstore.Version
	if err := repository.ReadTenant(t.Context(), organization.ID, corestore.Serving, func(reader tenantstore.Reader) error {
		var err error
		oldVersionRow, err = reader.Version(t.Context(), sharedChange.ID, firstVersion.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	withMissingDetail := func(key string, run func() error) error {
		details.mu.Lock()
		payload := bytes.Clone(details.data[key])
		delete(details.data, key)
		details.mu.Unlock()
		err := run()
		details.mu.Lock()
		details.data[key] = payload
		details.mu.Unlock()
		return err
	}
	mergePlan := plan
	mergePlan.Candidate.State = "Merging"
	mergePlans := []hubrecords.NativeClaimPlan{mergePlan}
	if err := repository.ReadTenantSnapshot(t.Context(), organization.ID, corestore.Serving, func(r tenantstore.Reader) error { return readNativeClaimChangeFacts(t.Context(), r, scope, mergePlans) }); err != nil {
		t.Fatal(err)
	}
	mergePlan = mergePlans[0]
	if err := withMissingDetail(oldVersionRow.PayloadObjectKey, func() error {
		_, err := service.hydrateNativeClaimPlan(t.Context(), scope, request, now, mergePlan, &descriptor)
		return err
	}); err != nil {
		t.Fatalf("claim hydration read missing historical version payload: %v", err)
	}
	if err := withMissingDetail(plan.ChangeVersion.PayloadObjectKey, func() error {
		hydrated, err := service.hydrateNativeClaimPlan(t.Context(), scope, request, now, mergePlan, &descriptor)
		if hydrated.ChangeReady || hydrated.LandingRequired || hydrated.Recovery != nil && hydrated.Recovery.State == "Merging" {
			t.Fatal("missing current version payload permitted landing")
		}
		return err
	}); err != nil {
		t.Fatalf("missing current version prevented reevaluation: %v", err)
	}
	for _, item := range items {
		if err := service.refreshBoardRecord(t.Context(), organization.ID, viewstore.BoardCandidate{ProjectID: project.ID, WorkItemID: item.WorkItemID}, now); err != nil {
			t.Fatal(err)
		}
	}
	baselineBoard, err := service.readBoardRecords(t.Context(), scope, url.Values{"limit": {"200"}, "include": {"board"}})
	if err != nil || len(baselineBoard.Cards) != 2 {
		t.Fatalf("baseline board: cards=%d error=%v", len(baselineBoard.Cards), err)
	}
	fullDetail, err := service.selectedChangeDetail(t.Context(), scope, string(items[0].WorkItemID), sharedChange.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, card := range baselineBoard.Cards {
		if card.Change == nil || card.Change.Status != fullDetail.Summary.Status {
			t.Fatalf("current board summary differs from full history: %+v vs %+v", card.Change, fullDetail.Summary)
		}
	}
	if err := withMissingDetail(oldVersionRow.PayloadObjectKey, func() error {
		for _, item := range items {
			if err := service.refreshBoardRecord(t.Context(), organization.ID, viewstore.BoardCandidate{ProjectID: project.ID, WorkItemID: item.WorkItemID}, now); err != nil {
				return err
			}
		}
		currentBoard, err := service.readBoardRecords(t.Context(), scope, url.Values{"limit": {"200"}, "include": {"board"}})
		if err != nil {
			return err
		}
		if len(currentBoard.Cards) != 2 {
			return fmt.Errorf("current board cards=%d", len(currentBoard.Cards))
		}
		for index, card := range currentBoard.Cards {
			if card.Issue.WorkItemID != baselineBoard.Cards[index].Issue.WorkItemID || card.Change == nil || card.Change.Status != baselineBoard.Cards[index].Change.Status {
				return fmt.Errorf("board list changed order or current status at %d", index)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("board list read missing historical payload: %v", err)
	}
	projected := map[tracker.NativeWorkItemID]viewstore.BoardRecord{}
	if err := repository.ReadTenant(t.Context(), organization.ID, corestore.Serving, func(reader tenantstore.Reader) error {
		for _, item := range items {
			row, err := reader.BoardItem(t.Context(), project.ID, item.WorkItemID)
			if err != nil {
				return err
			}
			projected[item.WorkItemID] = row
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := withMissingDetail(plan.ChangeVersion.PayloadObjectKey, func() error {
		for _, item := range items {
			if err := service.refreshBoardRecord(t.Context(), organization.ID, viewstore.BoardCandidate{ProjectID: project.ID, WorkItemID: item.WorkItemID}, now.Add(time.Second)); !errors.Is(err, artifact.ErrMissing) {
				return fmt.Errorf("board refresh did not refuse missing current version for %s: %v", item.WorkItemID, err)
			}
		}
		return repository.ReadTenant(t.Context(), organization.ID, corestore.Serving, func(reader tenantstore.Reader) error {
			for _, item := range items {
				row, err := reader.BoardItem(t.Context(), project.ID, item.WorkItemID)
				if err != nil {
					return err
				}
				if !reflect.DeepEqual(row, projected[item.WorkItemID]) {
					return fmt.Errorf("refused refresh changed last good projection for %s", item.WorkItemID)
				}
			}
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	claimPath := base + "/claims"
	batchDetails := &boardDetailBatchCounter{DetailStore: service.config.RunDetails}
	service.config.RunDetails = batchDetails
	previewClaim := request
	previewClaim.WorkItemID = ""
	previewClaim.SessionID = ""
	previewClaim.ProviderCandidates = nil
	sharedPreviewResponse := performHubAPIRequest(t, service, http.MethodPost, claimPath+"/preview", secret, tracker.NativeCapacityPreview{NativeClaim: previewClaim, Limit: 2})
	requireNativeStatus(t, sharedPreviewResponse, http.StatusOK)
	if batchDetails.batches.Load() != 1 || batchDetails.scalar.Load() != 0 {
		t.Fatalf("preview allocation lookups: batch=%d scalar=%d", batchDetails.batches.Load(), batchDetails.scalar.Load())
	}
	var sharedPreview tracker.NativeCapacityPage
	decodeHubResponse(t, sharedPreviewResponse, &sharedPreview)
	if len(sharedPreview.Items) != 2 || !slices.Contains([]tracker.NativeWorkItemID{items[0].WorkItemID, items[1].WorkItemID}, sharedPreview.Items[0].WorkItemID) || !slices.Contains([]tracker.NativeWorkItemID{items[0].WorkItemID, items[1].WorkItemID}, sharedPreview.Items[1].WorkItemID) || sharedPreview.Items[0].WorkItemID == sharedPreview.Items[1].WorkItemID {
		t.Fatalf("two-candidate preview order = %+v", sharedPreview.Items)
	}
	if err := withMissingDetail(plan.Version.PayloadObjectKey, func() error {
		response := performHubAPIRequest(t, service, http.MethodPost, claimPath+"/preview", secret, tracker.NativeCapacityPreview{NativeClaim: previewClaim, Limit: 2})
		if response.Code != http.StatusOK {
			return fmt.Errorf("missing item body failed the page: %d", response.Code)
		}
		var page tracker.NativeCapacityPage
		if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil {
			return err
		}
		if len(page.Items) != 1 || page.Items[0].WorkItemID != items[1].WorkItemID || page.Next == 0 {
			return fmt.Errorf("missing item body lost healthy neighbor or cursor: %+v", page)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sharedPreviewResponse = performHubAPIRequest(t, service, http.MethodPost, claimPath+"/preview", secret, tracker.NativeCapacityPreview{NativeClaim: previewClaim, Limit: 1})
	requireNativeStatus(t, sharedPreviewResponse, http.StatusOK)
	var singlePreview tracker.NativeCapacityPage
	decodeHubResponse(t, sharedPreviewResponse, &singlePreview)
	if len(singlePreview.Items) != 1 || singlePreview.Items[0].WorkItemID != sharedPreview.Items[0].WorkItemID {
		t.Fatalf("single-candidate preview changed first result: one=%+v two=%+v", singlePreview.Items, sharedPreview.Items)
	}
	t.Run("preview_cutover_github_source_key_without_linked_row", func(t *testing.T) {
		if _, err := admin.ExecContext(t.Context(), "UPDATE issues SET native_source_key='github:https://github.com/example-org/example-project/issues/1' WHERE organization_id=$1 AND native_id=$2", organization.ID, items[0].WorkItemID); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			deadline, _ := t.Deadline()
			ctx, cancel := context.WithDeadline(context.WithoutCancel(t.Context()), deadline)
			defer cancel()
			if _, err := admin.ExecContext(ctx, "UPDATE issues SET native_source_key=NULL WHERE organization_id=$1 AND native_id=$2", organization.ID, items[0].WorkItemID); err != nil {
				t.Error(err)
			}
		})
		response := performHubAPIRequest(t, service, http.MethodPost, claimPath+"/preview", secret, tracker.NativeCapacityPreview{NativeClaim: previewClaim, Limit: 2})
		requireNativeStatus(t, response, http.StatusOK)
		var page tracker.NativeCapacityPage
		decodeHubResponse(t, response, &page)
		if len(page.Items) != 2 {
			t.Fatalf("cutover imported issue skipped from preview: %+v", page)
		}
	})
	seedMissingLinkedSource := func(ctx context.Context, targetItems []tracker.NativeIssue, revisionOffset int64) error {
		content := eventstore.NewContent(service.RunDetailStore())
		for index, item := range targetItems {
			var version eventstore.CollaborationVersion
			if err := repository.ReadTenant(ctx, organization.ID, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				version, err = r.CollaborationVersion(ctx, string(item.WorkItemID), int64(item.Revision))
				return err
			}); err != nil {
				return err
			}
			raw, err := content.CollaborationVersion(ctx, version)
			if err != nil {
				return err
			}
			var decoded tracker.NativeIssue
			if err := json.Unmarshal(raw, &decoded); err != nil {
				return err
			}
			nextRevision := int64(item.Revision) + revisionOffset
			decoded.Revision = tracker.Revision(nextRevision)
			decoded.LinkedSource = &tracker.LinkedIssueSource{URL: fmt.Sprintf("https://github.com/example-org/example-project/issues/%d", index+1), Status: "pending"}
			updatedRaw, err := json.Marshal(decoded)
			if err != nil {
				return err
			}
			updated, err := content.PrepareCollaborationVersion(ctx, eventstore.CollaborationVersion{OrganizationID: version.OrganizationID, ProjectID: version.ProjectID, WorkItemID: version.WorkItemID, RecordID: version.RecordID, Revision: nextRevision}, updatedRaw)
			if err != nil {
				return err
			}
			if err := repository.WriteTenant(ctx, organization.ID, corestore.Serving, func(w tenantstore.Writer) error {
				_, err := w.CreateCollaborationVersion(ctx, updated)
				return err
			}); err != nil {
				return err
			}
			if _, err := admin.ExecContext(ctx, "UPDATE issues SET revision=$1 WHERE organization_id=$2 AND native_id=$3", nextRevision, organization.ID, item.WorkItemID); err != nil {
				return err
			}
		}
		return nil
	}
	restoreIssueRevisions := func(ctx context.Context, targetItems []tracker.NativeIssue) error {
		for _, item := range targetItems {
			if _, err := admin.ExecContext(ctx, "UPDATE issues SET revision=$1 WHERE organization_id=$2 AND native_id=$3", item.Revision, organization.ID, item.WorkItemID); err != nil {
				return err
			}
		}
		return nil
	}
	for _, test := range []struct {
		name           string
		breakFn        func(context.Context) error
		restoreFn      func(context.Context) error
		wantItems      int
		wantIncomplete bool
	}{
		{"linked_source", func(ctx context.Context) error { return seedMissingLinkedSource(ctx, items[:1], 50) }, func(ctx context.Context) error { return restoreIssueRevisions(ctx, items[:1]) }, 2, false},
		{"all_linked_sources", func(ctx context.Context) error { return seedMissingLinkedSource(ctx, items[:2], 51) }, func(ctx context.Context) error { return restoreIssueRevisions(ctx, items[:2]) }, 2, false},
		{"item_version", func(ctx context.Context) error {
			_, err := admin.ExecContext(ctx, "UPDATE issues SET revision=revision+100 WHERE organization_id=$1 AND native_id=$2", organization.ID, items[0].WorkItemID)
			return err
		}, func(ctx context.Context) error {
			_, err := admin.ExecContext(ctx, "UPDATE issues SET revision=revision-100 WHERE organization_id=$1 AND native_id=$2", organization.ID, items[0].WorkItemID)
			return err
		}, 1, true},
		{"all_item_versions", func(ctx context.Context) error {
			_, err := admin.ExecContext(ctx, "UPDATE issues SET revision=revision+100 WHERE organization_id=$1 AND project_id=(SELECT project_id FROM issues WHERE organization_id=$1 AND native_id=$2)", organization.ID, items[0].WorkItemID)
			return err
		}, func(ctx context.Context) error {
			_, err := admin.ExecContext(ctx, "UPDATE issues SET revision=revision-100 WHERE organization_id=$1 AND project_id=(SELECT project_id FROM issues WHERE organization_id=$1 AND native_id=$2)", organization.ID, items[0].WorkItemID)
			return err
		}, 0, true},
	} {
		t.Run("preview_missing_"+test.name, func(t *testing.T) {
			if err := test.breakFn(t.Context()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				deadline, _ := t.Deadline()
				ctx, cancel := context.WithDeadline(context.WithoutCancel(t.Context()), deadline)
				defer cancel()
				if err := test.restoreFn(ctx); err != nil {
					t.Error(err)
				}
			})
			for _, sessionID := range []string{"", "example-preview-session"} {
				claim := previewClaim
				claim.SessionID = sessionID
				logs.Reset()
				response := performHubAPIRequest(t, service, http.MethodPost, claimPath+"/preview", secret, tracker.NativeCapacityPreview{NativeClaim: claim, Limit: 2})
				requireNativeStatus(t, response, http.StatusOK)
				var page tracker.NativeCapacityPage
				decodeHubResponse(t, response, &page)
				if len(page.Items) != test.wantItems || test.wantItems == 1 && page.Items[0].WorkItemID != items[1].WorkItemID || page.Next == 0 {
					t.Fatalf("incomplete candidate affected valid results or cursor: %+v", page)
				}
				if test.wantIncomplete {
					if !strings.Contains(logs.String(), "skip incomplete preview candidate") || !strings.Contains(logs.String(), string(items[0].WorkItemID)) {
						t.Fatalf("missing candidate diagnostic: %s", logs.String())
					}
				} else {
					for _, item := range page.Items {
						if item.LinkedSource != nil {
							t.Fatalf("missing linked_issue_sources row left LinkedSource populated on %s: %+v", item.WorkItemID, item.LinkedSource)
						}
					}
				}
			}
			plan, err := service.readNativeClaimPlan(t.Context(), scope, request, now)
			if test.wantIncomplete {
				if !errors.Is(err, corestore.ErrNotFound) {
					t.Fatalf("claim plan accepted missing related data: %v", err)
				}
			} else if err != nil {
				t.Fatalf("claim plan rejected missing optional linked source: %v", err)
			} else if plan.Linked != nil || plan.Issue.LinkedSource != nil {
				t.Fatalf("claim plan kept stale linked source: linked=%+v issue=%+v", plan.Linked, plan.Issue.LinkedSource)
			}
		})
	}
	service.config.TenantRepository = stalePreviewRepository{Repository: repository}
	stalePreviewResponse := performHubAPIRequest(t, service, http.MethodPost, claimPath+"/preview", secret, tracker.NativeCapacityPreview{NativeClaim: previewClaim, Limit: 2})
	requireNativeStatus(t, stalePreviewResponse, http.StatusOK)
	var stalePreview tracker.NativeCapacityPage
	decodeHubResponse(t, stalePreviewResponse, &stalePreview)
	if len(stalePreview.Items) != 1 || stalePreview.Items[0].WorkItemID != sharedPreview.Items[1].WorkItemID {
		t.Fatalf("preview did not skip stale first candidate: %+v", stalePreview.Items)
	}
	service.config.TenantRepository = repository
	previewResponse := performHubAPIRequest(t, service, http.MethodPost, claimPath+"/preview", secret, tracker.NativeCapacityPreview{NativeClaim: request, Limit: 1})
	requireNativeStatus(t, previewResponse, http.StatusOK)
	var preview tracker.NativeCapacityPage
	decodeHubResponse(t, previewResponse, &preview)
	if len(preview.Items) != 1 || preview.Items[0].WorkItemID != items[0].WorkItemID {
		t.Fatalf("typed preview returned candidates %+v", preview.Items)
	}
	pagedClaim := request
	pagedClaim.WorkItemID = ""
	pagedClaim.ProviderCandidates = nil
	pagedClaim.Capabilities = []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability}
	pagedRequest := tracker.NativeCapacityPreview{NativeClaim: pagedClaim, Limit: 1}
	firstPageResponse := performHubAPIRequest(t, service, http.MethodPost, claimPath+"/preview", secret, pagedRequest)
	requireNativeStatus(t, firstPageResponse, http.StatusOK)
	var firstPage tracker.NativeCapacityPage
	decodeHubResponse(t, firstPageResponse, &firstPage)
	if len(firstPage.Items) != 1 || firstPage.Next <= 0 {
		t.Fatalf("first typed preview page = %+v", firstPage)
	}
	pagedRequest.After = firstPage.Next
	secondPageResponse := performHubAPIRequest(t, service, http.MethodPost, claimPath+"/preview", secret, pagedRequest)
	requireNativeStatus(t, secondPageResponse, http.StatusOK)
	var secondPage tracker.NativeCapacityPage
	decodeHubResponse(t, secondPageResponse, &secondPage)
	if len(secondPage.Items) != 1 || secondPage.Items[0].WorkItemID == firstPage.Items[0].WorkItemID {
		t.Fatalf("second typed preview page = %+v after %+v", secondPage, firstPage)
	}
	t.Run("policy changed after hydration leaves no claim effects", func(t *testing.T) {
		captured, err := service.readNativeClaimPlan(t.Context(), scope, request, clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		changed := descriptor
		changed.SourceRevision = strings.Repeat("e", 40)
		changed = changed.WithID()
		approveHubTestPolicy(t, service, base+"/policy", changed)
		t.Cleanup(func() { approveHubTestPolicy(t, service, base+"/policy", descriptor) })
		cursor := claimstore.SelectionCursor{OrganizationID: organization.ID, RunnerID: binding.RunnerID, ProjectID: project.ID, SourceRevision: "rejected-source", Position: claimstore.CandidateCursor{WorkItemID: items[0].WorkItemID}}
		if _, err := service.claimNativeIssueTenantWithPlan(t.Context(), scope, request, 5*time.Minute, clock.Now(), captured, &cursor); !errors.Is(err, corestore.ErrRevisionConflict) {
			t.Fatalf("stale policy claim error=%v", err)
		}
		if err := repository.ReadTenant(t.Context(), organization.ID, corestore.Serving, func(r tenantstore.Reader) error {
			if _, err := r.ActiveLeaseForIssue(t.Context(), captured.Item.ID); !errors.Is(err, corestore.ErrNotFound) {
				return fmt.Errorf("rejected claim lease: %v", err)
			}
			if _, err := r.BillingMonthlyAdmission(t.Context(), tracker.WorkItemID(captured.Item.ID)); !errors.Is(err, corestore.ErrNotFound) {
				return fmt.Errorf("rejected claim billing admission: %v", err)
			}
			if _, err := r.SelectionCursor(t.Context(), binding.RunnerID, project.ID); !errors.Is(err, corestore.ErrNotFound) {
				return fmt.Errorf("rejected claim cursor: %v", err)
			}
			usage, err := r.ClaimCapacityUsage(t.Context(), string(binding.MachineID), binding.RunnerID, project.ID, clock.Now())
			if err != nil || usage != (claimstore.CapacityUsage{}) {
				return fmt.Errorf("rejected claim capacity=%+v: %v", usage, err)
			}
			used, err := r.ProviderReservationUsage(t.Context(), report, binding.RunnerID, "", clock.Now())
			if err != nil || used != 0 {
				return fmt.Errorf("rejected claim provider reservations=%d: %v", used, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("concurrent session claims retain one reservation", func(t *testing.T) {
		const contenders = 8
		captured, err := service.readNativeClaimPlan(t.Context(), scope, request, clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		type result struct {
			lease leasestore.Lease
			err   error
		}
		start := make(chan struct{})
		results := make(chan result, contenders)
		var workers sync.WaitGroup
		for range contenders {
			workers.Go(func() {
				<-start
				lease, err := service.claimNativeIssueTenantWithPlan(t.Context(), scope, request, 5*time.Minute, clock.Now(), captured, nil)
				results <- result{lease: lease, err: err}
			})
		}
		close(start)
		workers.Wait()
		close(results)
		var first leasestore.Lease
		for result := range results {
			if result.err != nil {
				t.Fatalf("concurrent session claim: %v", result.err)
			}
			if first.LeaseID == "" {
				first = result.lease
			}
			if result.lease.LeaseID != first.LeaseID || result.lease.FencingToken != first.FencingToken {
				t.Fatalf("concurrent replay changed authority: first=%+v replay=%+v", first, result.lease)
			}
		}
		if err := repository.ReadTenant(t.Context(), organization.ID, corestore.Serving, func(r tenantstore.Reader) error {
			usage, err := r.ClaimCapacityUsage(t.Context(), string(binding.MachineID), binding.RunnerID, project.ID, clock.Now())
			if err != nil || usage != (claimstore.CapacityUsage{Host: 1, Runner: 1, Project: 1}) {
				return fmt.Errorf("concurrent claim capacity=%+v: %v", usage, err)
			}
			used, err := r.ProviderReservationUsage(t.Context(), report, binding.RunnerID, "", clock.Now())
			if err != nil || used != 1 {
				return fmt.Errorf("concurrent provider reservations=%d: %v", used, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
	response := performHubAPIRequest(t, service, http.MethodPost, claimPath, secret, request)
	requireNativeStatus(t, response, http.StatusOK)
	var lease tracker.NativeLease
	decodeHubResponse(t, response, &lease)
	if lease.ProviderReservation == nil || lease.ProviderReservation.Requirement != requirement || lease.ProviderReservation.Report.SharedAccountAlias != report.SharedAccountAlias {
		t.Fatalf("claim provider reservation=%+v", lease.ProviderReservation)
	}
	replay := performHubAPIRequest(t, service, http.MethodPost, claimPath, secret, request)
	requireNativeStatus(t, replay, http.StatusOK)
	var replayed tracker.NativeLease
	decodeHubResponse(t, replay, &replayed)
	if replayed.ID != lease.ID || replayed.ProviderReservation == nil || replayed.ProviderReservation.Requirement != lease.ProviderReservation.Requirement || replayed.ProviderReservation.Report.AccountAlias != lease.ProviderReservation.Report.AccountAlias || replayed.ProviderReservation.Report.SharedAccountAlias != lease.ProviderReservation.Report.SharedAccountAlias {
		t.Fatalf("claim replay changed lease/reservation: first=%+v replay=%+v", lease, replayed)
	}
	service.config.NativeRunEvents = tenantNativeRunEventParticipant{service: service}
	eventPath := base + "/work-items/" + string(items[0].WorkItemID) + "/events"
	started := tracker.NativeRunEvent{
		Mutation: tracker.Mutation{IdempotencyKey: "native-run-start"}, Type: "run.started", SchemaVersion: 1,
		Data: tracker.NativeRunData{AttemptID: hubapi.NewID("attempt"), RunID: hubapi.NewID("run"), LeaseID: lease.ID, FencingToken: lease.FencingToken, PolicyID: descriptor.ID, Sequence: 1,
			Identity: &tracker.NativeExecutionIdentity{Role: requirement.Role, Backend: requirement.Backend, Model: requirement.Model}},
	}
	startedAt := clock.value.Truncate(time.Second).Add(123456789 * time.Nanosecond)
	service.config.Version = "2.0.0"
	started.Data.Runtime = &tracker.NativeRuntimeObservation{Phase: "implementation", WorkerLaunch: &tracker.NativeWorkerLaunch{
		PID: 123, ProcessStart: startedAt, ExecutionVersion: "1.1.0", ExecutionCommit: strings.Repeat("a", 40), ExecutionSHA256: strings.Repeat("b", 64), ControlVersion: "1.0.0", PolicyID: descriptor.ID, Protocol: 1, SelectedAt: startedAt,
	}}
	started.OccurredAt = startedAt
	clock.value = startedAt.Add(2 * time.Second)
	finishedAt := clock.value
	finished := started
	finished.IdempotencyKey = "native-run-finish"
	finished.Type = "run.finished"
	finished.OccurredAt = time.Time{}
	finished.Data.Sequence = 2
	finished.Data.Outcome = "succeeded"
	finished.Data.Usage = []tracker.NativeUsage{{Provider: "codex", Model: "example-model", Input: 10, Output: 3, BillingMode: "metered", CostEstimate: 0.01}}
	finished.PriorEvents = []tracker.NativeRunEvent{started}
	finishResponse := performHubAPIRequest(t, service, http.MethodPost, eventPath, secret, finished)
	requireNativeStatus(t, finishResponse, http.StatusOK)
	var startedAttempt leasestore.Attempt
	if err := repository.ReadTenant(t.Context(), organization.ID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		startedAttempt, err = r.Attempt(t.Context(), string(started.Data.AttemptID))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var terminalAttempt leasestore.Attempt
	if err := repository.ReadTenant(t.Context(), organization.ID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		terminalAttempt, err = r.Attempt(t.Context(), string(started.Data.AttemptID))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if terminalAttempt.Status != "succeeded" || terminalAttempt.Sequence != 2 || !terminalAttempt.StartedAt.Equal(startedAt) || !startedAttempt.StartedAt.Equal(startedAt) {
		t.Fatalf("finished attempt = %+v, started %+v", terminalAttempt, startedAttempt)
	}
	corrected := finished
	corrected.IdempotencyKey = "native-run-usage-correction"
	corrected.Data.Sequence = 3
	corrected.Data.Usage = append([]tracker.NativeUsage(nil), finished.Data.Usage...)
	corrected.Data.Usage[0].Input = 14
	corrected.PriorEvents = nil
	clock.value = finishedAt.Add(time.Minute)
	service.config.Version = "2.1.0"
	correctionResponse := performHubAPIRequest(t, service, http.MethodPost, eventPath, secret, corrected)
	requireNativeStatus(t, correctionResponse, http.StatusOK)
	var correctedAttempt leasestore.Attempt
	var costRevision billingstore.CostRevision
	if err := repository.ReadTenant(t.Context(), organization.ID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		correctedAttempt, err = r.Attempt(t.Context(), string(started.Data.AttemptID))
		if err != nil {
			return err
		}
		costRevision, err = r.BillingCostRevision(t.Context(), billingstore.CostSource{Provider: "codex", ProviderAccount: "runner", SourceID: string(started.Data.AttemptID) + ":example-model", From: terminalAttempt.StartedAt, To: finishedAt})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if correctedAttempt.Status != "succeeded" || correctedAttempt.Sequence != 3 || !correctedAttempt.UpdatedAt.Equal(terminalAttempt.UpdatedAt) || correctedAttempt.PayloadObjectKey == terminalAttempt.PayloadObjectKey || costRevision.Revision != 3 {
		t.Fatalf("usage correction changed attempt lifecycle or missed cost receipt: before=%+v after=%+v cost=%+v", terminalAttempt, correctedAttempt, costRevision)
	}
	correctedData, err := service.readNativeAttemptTenant(t.Context(), scope, string(items[0].WorkItemID), started.Data.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	if correctedData.Runtime == nil || correctedData.Runtime.WorkerLaunch == nil || correctedData.Runtime.WorkerLaunch.HubVersion != "2.0.0" || correctedData.Runtime.WorkerLaunch.ExecutionVersion != "1.1.0" {
		t.Fatalf("usage correction lost execution versions: %+v", correctedData.Runtime)
	}
	blockedResponse := performHubAPIRequest(t, service, http.MethodPost, itemsPath, testHubAdminToken, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "issue-blocked"}, Title: "Example ineligible issue", Body: "detent:no-dispatch", State: "Todo"})
	requireNativeStatus(t, blockedResponse, http.StatusOK)
	var blockedIssue tracker.NativeIssue
	decodeHubResponse(t, blockedResponse, &blockedIssue)
	blockedItems := make([]tracker.NativeIssue, 100)
	blockedItems[0] = blockedIssue
	for index := 1; index < len(blockedItems); index++ {
		response := performHubAPIRequest(t, service, http.MethodPost, itemsPath, testHubAdminToken, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: fmt.Sprintf("issue-blocked-%03d", index)}, Title: "Example ineligible issue", Body: "detent:no-dispatch", State: "Todo"})
		requireNativeStatus(t, response, http.StatusOK)
		decodeHubResponse(t, response, &blockedItems[index])
	}
	priority := int64(0)
	if err := repository.WriteTenant(t.Context(), organization.ID, corestore.Serving, func(w tenantstore.Writer) error {
		for index, blocked := range blockedItems {
			if err := w.PutQueueEntry(t.Context(), claimstore.QueueEntry{OrganizationID: organization.ID, ProjectID: project.ID, WorkItemID: blocked.WorkItemID, Scope: string(project.ID), State: "Todo", Rank: fmt.Sprintf("blocked-%03d", index), Priority: &priority, CreatedAt: now, UpdatedAt: now}); err != nil {
				return err
			}
		}
		return w.ReplaceRunnerProviderReports(t.Context(), binding.RunnerID, nil)
	}); err != nil {
		t.Fatal(err)
	}
	unqualifiedRequest := tracker.NativeClaim{PolicyID: descriptor.ID, MachineID: binding.MachineID, SessionID: "session_unqualified", TTLSeconds: 300, ProtocolMajor: tracker.NativeProtocolMajor, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability}}
	unqualified, err := service.claimNativeIssueTenant(t.Context(), scope, unqualifiedRequest, 5*time.Minute)
	if err != nil {
		t.Fatalf("unqualified claim did not advance past the first 100 ineligible candidates: %v", err)
	}
	var expectedIssueID int64
	if err := repository.ReadTenant(t.Context(), organization.ID, corestore.Serving, func(r tenantstore.Reader) error {
		item, err := r.WorkItem(t.Context(), project.ID, items[1].WorkItemID)
		if err != nil {
			return err
		}
		expectedIssueID = item.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if unqualified.IssueID != expectedIssueID {
		t.Fatalf("unqualified claim selected issue %d, want eligible item after the first 100 candidates %d", unqualified.IssueID, expectedIssueID)
	}
	wrapRequest := unqualifiedRequest
	wrapRequest.SessionID = "session_wrap"
	if _, err := service.claimNativeIssueTenant(t.Context(), scope, wrapRequest, 5*time.Minute); !errors.Is(err, ErrNoClaimableWork) {
		t.Fatalf("claim after exhausting eligible candidates error=%v, want no claimable work", err)
	}
	if err := repository.ReadTenant(t.Context(), organization.ID, corestore.Serving, func(r tenantstore.Reader) error {
		if _, err := r.SelectionCursor(t.Context(), binding.RunnerID, project.ID); !errors.Is(err, corestore.ErrNotFound) {
			return fmt.Errorf("claim scan persisted selection cursor unexpectedly: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cursor := claimstore.SelectionCursor{
		OrganizationID: organization.ID,
		RunnerID:       binding.RunnerID,
		ProjectID:      project.ID,
		SourceRevision: strings.Repeat("a", 64),
		Position:       claimstore.CandidateCursor{WorkItemID: items[1].WorkItemID, SourceRevision: 1, Created: now},
	}
	if err := repository.WriteTenant(t.Context(), organization.ID, corestore.Serving, func(w tenantstore.Writer) error {
		written, err := w.PutSelectionCursor(t.Context(), cursor, 0)
		if err != nil || !written {
			return fmt.Errorf("seed selection cursor written=%v err=%v", written, err)
		}
		cursor, err = w.SelectionCursor(t.Context(), binding.RunnerID, project.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	results := make(chan bool, 2)
	errorsFound := make(chan error, 2)
	start := make(chan struct{})
	ready := make(chan struct{}, 2)
	for index := range 2 {
		candidate := cursor
		candidate.Position.Rank += fmt.Sprintf("-cas-%d", index)
		go func(selection claimstore.SelectionCursor) {
			ready <- struct{}{}
			<-start
			var written bool
			err := repository.WriteTenant(t.Context(), organization.ID, corestore.Serving, func(w tenantstore.Writer) error {
				var err error
				written, err = w.PutSelectionCursor(t.Context(), selection, selection.Revision)
				return err
			})
			if err != nil {
				errorsFound <- err
				return
			}
			results <- written
		}(candidate)
	}
	<-ready
	<-ready
	close(start)
	twins := 0
	for range 2 {
		select {
		case err := <-errorsFound:
			t.Fatalf("concurrent cursor compare-and-swap: %v", err)
		case written := <-results:
			if written {
				twins++
			}
		}
	}
	if twins != 1 {
		t.Fatalf("concurrent cursor compare-and-swap winners=%d, want exactly one", twins)
	}
	secondProject := projectstore.Record{Core: corestore.Project{OrganizationID: organization.ID, ID: "prj_cursor_second", Name: "Cursor example", Profile: "native"}, States: []tracker.NativeState{{Name: "Todo", Dispatchable: true}}}
	if err := repository.WriteTenant(t.Context(), organization.ID, corestore.Serving, func(w tenantstore.Writer) error {
		if _, err := w.CreateProjectRecord(t.Context(), secondProject); err != nil {
			return err
		}
		second := claimstore.SelectionCursor{OrganizationID: organization.ID, RunnerID: binding.RunnerID, ProjectID: secondProject.Core.ID, SourceRevision: strings.Repeat("c", 64)}
		written, err := w.PutSelectionCursor(t.Context(), second, 0)
		if err != nil {
			return err
		}
		if !written {
			return errors.New("second project selection cursor was not created")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := repository.ReadTenant(t.Context(), organization.ID, corestore.Serving, func(r tenantstore.Reader) error {
		first, err := r.SelectionCursor(t.Context(), binding.RunnerID, project.ID)
		if err != nil {
			return err
		}
		second, err := r.SelectionCursor(t.Context(), binding.RunnerID, secondProject.Core.ID)
		if err != nil {
			return err
		}
		if first.ProjectID == second.ProjectID || first.Revision == 0 || second.Revision != 1 {
			return fmt.Errorf("project selection cursors were not independent: first=%+v second=%+v", first, second)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := repository.WriteTenant(t.Context(), organization.ID, corestore.Serving, func(w tenantstore.Writer) error {
		if _, err := w.Release(t.Context(), leasestore.Fence{LeaseID: unqualified.LeaseID, FencingToken: int64(unqualified.FencingToken)}, "test_release"); err != nil {
			return err
		}
		return w.ReplaceRunnerProviderReports(t.Context(), binding.RunnerID, []providercapacity.Report{report})
	}); err != nil {
		t.Fatal(err)
	}
	waitResponse := performHubAPIRequest(t, service, http.MethodGet, claimPath+"/wait", secret, nil)
	requireNativeStatus(t, waitResponse, http.StatusOK)
	second := request
	second.WorkItemID = items[1].WorkItemID
	second.SessionID = "session_second"
	second.ProviderCandidates = nil
	second.Capabilities = []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability}
	requireNativeStatus(t, performHubAPIRequest(t, service, http.MethodPost, claimPath, secret, second), http.StatusConflict)
	if err := repository.ReadTenant(t.Context(), organization.ID, corestore.Serving, func(r tenantstore.Reader) error {
		item, err := r.WorkItem(t.Context(), project.ID, items[1].WorkItemID)
		if err != nil {
			return err
		}
		if _, err := r.ActiveLeaseForIssue(t.Context(), item.ID); !errors.Is(err, corestore.ErrNotFound) {
			t.Fatalf("provider refusal left active issue lease, result error=%v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := repository.ReadTenant(t.Context(), organization.ID, corestore.Serving, func(r tenantstore.Reader) error {
		stored, err := r.ProviderReservation(t.Context(), tracker.LeaseID(lease.ID))
		if err != nil {
			return err
		}
		if stored.Reservation.Requirement != requirement || stored.Reservation.Report.AccountAlias != report.AccountAlias {
			t.Fatalf("stored provider reservation=%+v", stored)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestNativeClaimPendingLandingRequiresLatestMatchingVersionReceipt(t *testing.T) {
	t.Parallel()
	base := hubrecords.NativeClaimPlan{
		ChangeRecord:        eventstore.Change{ID: "change_example", CurrentVersionID: new("version_example")},
		ChangeVersion:       eventstore.Version{ID: "version_example", HeadSHA: "head_example"},
		Item:                corestore.WorkItem{Revision: 4, DispatchGeneration: 2},
		LatestAttempt:       leasestore.Attempt{WorkItemRevision: 4, DispatchGeneration: 2},
		LatestAttemptFound:  true,
		LatestRunEventFound: true,
		LatestRunEvent:      eventstore.Event{LandingWaiting: true, LandingChangeID: "change_example", LandingVersionID: "version_example", LandingHeadSHA: "head_example"},
	}
	for _, test := range []struct {
		name   string
		mutate func(*hubrecords.NativeClaimPlan)
		want   bool
	}{
		{name: "exact current landing receipt", want: true},
		{name: "not waiting", mutate: func(plan *hubrecords.NativeClaimPlan) { plan.LatestRunEvent.LandingWaiting = false }},
		{name: "different change", mutate: func(plan *hubrecords.NativeClaimPlan) { plan.LatestRunEvent.LandingChangeID = "change_other" }},
		{name: "different version", mutate: func(plan *hubrecords.NativeClaimPlan) { plan.LatestRunEvent.LandingVersionID = "version_other" }},
		{name: "different head", mutate: func(plan *hubrecords.NativeClaimPlan) { plan.LatestRunEvent.LandingHeadSHA = "head_other" }},
		{name: "historical version", mutate: func(plan *hubrecords.NativeClaimPlan) { plan.ChangeRecord.CurrentVersionID = new("version_new") }},
		{name: "missing attempt", mutate: func(plan *hubrecords.NativeClaimPlan) { plan.LatestAttemptFound = false }},
		{name: "missing event", mutate: func(plan *hubrecords.NativeClaimPlan) { plan.LatestRunEventFound = false }},
		{name: "item revision advanced after the attempt", mutate: func(plan *hubrecords.NativeClaimPlan) { plan.Item.Revision++ }},
		{name: "dispatch generation advanced after the attempt", mutate: func(plan *hubrecords.NativeClaimPlan) { plan.Item.DispatchGeneration++ }},
		{name: "item revision and dispatch generation advanced after the attempt", mutate: func(plan *hubrecords.NativeClaimPlan) {
			plan.Item.Revision++
			plan.Item.DispatchGeneration++
		}},
		{name: "rework", mutate: func(plan *hubrecords.NativeClaimPlan) { plan.Candidate.State = "Rework" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan := base
			currentVersion := *base.ChangeRecord.CurrentVersionID
			plan.ChangeRecord.CurrentVersionID = &currentVersion
			if test.mutate != nil {
				test.mutate(&plan)
			}
			if got := nativeClaimPendingLanding(plan); got != test.want {
				t.Fatalf("pending landing = %t, want %t", got, test.want)
			}
		})
	}
}

func TestNativeClaimLandingCapacityRequired(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		state     string
		pending   bool
		github    *bool
		want      bool
		wantError bool
	}{
		{name: "coding"},
		{name: "native merge", state: "Merging", github: new(false)},
		{name: "GitHub merge", state: "Merging", github: new(true), want: true},
		{name: "pending native merge", state: "In Progress", pending: true, github: new(false)},
		{name: "pending GitHub merge", state: "In Progress", pending: true, github: new(true), want: true},
		{name: "unknown merge policy", state: "Merging", wantError: true},
		{name: "unknown pending policy", pending: true, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan := hubrecords.NativeClaimPlan{Candidate: claimstore.Candidate{State: test.state}, LandingPending: test.pending}
			plan.ChangePolicyRevision.GitHubPullRequest = test.github
			got, err := nativeClaimLandingCapacityRequired(plan)
			if got != test.want || (err != nil) != test.wantError {
				t.Fatalf("landing capacity required=%t error=%v, want %t error=%t", got, err, test.want, test.wantError)
			}
		})
	}
}

func TestTenantClaimUsesConcurrencyNotSubscriptionQuotaState(t *testing.T) {
	t.Parallel()
	repository := projectRecordPostgres(t)
	organization := tracker.OrganizationID("org_provider_claim")
	project := tracker.ProjectID("prj_provider_claim")
	now := time.Date(2026, time.November, 1, 22, 0, 0, 0, time.UTC)
	secret := "example_runner_secret"
	tokenHash := apikey.HashToken(secret)
	report := providercapacity.Report{
		Provider: "example-provider", Backend: "example-backend", AccountAlias: "example-account", SharedAccountAlias: "shared-account",
		Billing: "subscription", Models: []string{"example-model"}, MaxConcurrent: 1, Availability: "available", ObservedAt: now,
	}
	requirement := providercapacity.Requirement{Role: "code", Backend: report.Backend, Model: report.Models[0]}
	var active leasestore.Lease
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.CreateAccessOrganization(t.Context(), accessstore.Organization{OrganizationID: organization, Name: "Example organization", Slug: "example", Local: true, CreatedAt: now}); err != nil {
			return err
		}
		if err := w.CreateAccessTenant(t.Context(), accessstore.Tenant{OrganizationID: organization, ProviderID: "provider_example"}); err != nil {
			return err
		}
		expires := now.Add(time.Hour)
		if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: organization, ID: "credential_runner", Name: "Example runner", Hash: tokenHash, Fingerprint: hubapi.TokenFingerprint(tokenHash), Scope: "worker", ProjectAccess: "selected", Kind: "service", CreatedAt: now.Add(-time.Minute), UpdatedAt: now, ExpiresAt: &expires}); err != nil {
			return err
		}
		if _, err := w.CreateProject(t.Context(), corestore.Project{OrganizationID: organization, ID: project, Name: "Example project", Profile: "native", CreatedAt: now}); err != nil {
			return err
		}
		for index, id := range []tracker.NativeWorkItemID{"wi_active", "wi_candidate"} {
			if _, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: organization, ProjectID: project, NativeID: id, Number: int64(index + 1), Title: "Example issue", CreatedAt: now, NativeCreatedAt: now}); err != nil {
				return err
			}
		}
		if err := w.CreateRunnerEnrollment(t.Context(), runnerstore.Enrollment{OrganizationID: organization, ID: "enrollment_runner", RunnerID: "runner_example", MachineID: "machine_example", TokenHash: apikey.HashToken("example_enrollment_secret"), Scope: "organization", Operations: []string{runnerauth.Claim}, CreatedAt: now, ExpiresAt: expires, CreatedBy: "example-admin"}); err != nil {
			return err
		}
		if err := w.RegisterMachine(t.Context(), leasestore.Machine{OrganizationID: organization, ID: "machine_example", Hostname: "example-host", Capacity: 2, Version: "example"}); err != nil {
			return err
		}
		identity := runnerstore.Identity{OrganizationID: organization, RunnerID: "runner_example", MachineID: "machine_example", TokenID: "credential_runner", EnrollmentID: "enrollment_runner", Scope: "organization", State: "active", Operations: []string{runnerauth.Claim}, CapacityLimit: 2, ReportedCapacity: 2, CreatedAt: now, ExpiresAt: expires, LastHeartbeatAt: now}
		if err := w.CreateRunnerIdentity(t.Context(), identity); err != nil {
			return err
		}
		if err := w.ReplaceRunnerProviderReports(t.Context(), identity.RunnerID, []providercapacity.Report{report}); err != nil {
			return err
		}
		item, err := w.WorkItem(t.Context(), project, "wi_active")
		if err != nil {
			return err
		}
		active, err = w.Claim(t.Context(), leasestore.Claim{IssueID: item.ID, ExpectedRevision: item.Revision, MachineID: "machine_example", SessionID: "session_active", LeaseID: "lease_active", TTL: time.Hour})
		if err != nil {
			return err
		}
		if err := w.AssignRunnerLease(t.Context(), runnerstore.LeaseAssignment{OrganizationID: organization, LeaseID: active.LeaseID, RunnerID: identity.RunnerID, AssignedAt: now}); err != nil {
			return err
		}
		return w.CreateProviderReservation(t.Context(), claimstore.ProviderReservation{OrganizationID: organization, LeaseID: tracker.LeaseID(active.LeaseID), Reservation: providercapacity.Reservation{Requirement: requirement, Report: report, Reason: "Current provider account capacity is available"}})
	}); err != nil {
		t.Fatal(err)
	}
	request := tracker.NativeClaim{ProviderCandidates: []tracker.NativeCapacityCandidate{{WorkItemID: "wi_candidate", Revision: 1, Requirement: requirement}}}
	selectReservation := func() (providercapacity.Reservation, error) {
		var selected providercapacity.Reservation
		err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
			identity, err := w.RunnerIdentity(t.Context(), "runner_example")
			if err != nil {
				return err
			}
			selected, err = claimapi.SelectTenantProviderReservation(t.Context(), w, identity, project, request, "wi_candidate", now)
			return err
		})
		return selected, err
	}
	if _, err := selectReservation(); !isProviderWait(err) {
		t.Fatalf("selection with a full shared account returned error %v", err)
	}
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.Release(t.Context(), leasestore.Fence{LeaseID: active.LeaseID, FencingToken: active.FencingToken}, "released")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	stale := report
	stale.ObservedAt = now.Add(-3 * providercapacity.MaxAge)
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		return w.ReplaceRunnerProviderReports(t.Context(), "runner_example", []providercapacity.Report{stale})
	}); err != nil {
		t.Fatal(err)
	}
	if selected, err := selectReservation(); err != nil || selected.Requirement != requirement {
		t.Fatalf("selection with stale subscription evidence = %+v, error %v", selected, err)
	}
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		return w.ReplaceRunnerProviderReports(t.Context(), "runner_example", []providercapacity.Report{report})
	}); err != nil {
		t.Fatal(err)
	}
	selected, err := selectReservation()
	if err != nil || selected.Requirement != requirement || selected.Report.SharedAccountAlias != report.SharedAccountAlias {
		t.Fatalf("selection after active reservation release = %+v, error %v", selected, err)
	}
	for _, availability := range []string{"unknown", "exhausted"} {
		t.Run(availability, func(t *testing.T) {
			current := report
			current.Availability = availability
			if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
				return w.ReplaceRunnerProviderReports(t.Context(), "runner_example", []providercapacity.Report{current})
			}); err != nil {
				t.Fatal(err)
			}
			selected, err := selectReservation()
			if err != nil || selected.Requirement != requirement {
				t.Fatalf("selection with %s subscription evidence = %+v, error %v", availability, selected, err)
			}
		})
	}
}

func TestNativeClaimContractRefusalDoesNotFailCandidateScan(t *testing.T) {
	t.Parallel()
	t.Run("compatible claim keeps current source and runner authority", func(t *testing.T) {
		f, runner, ids, descriptor := newRetainedWorkListFixture(t)
		response := performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/work-items/"+string(ids[2]), testHubAdminToken, nil)
		requireNativeStatus(t, response, http.StatusOK)
		var issue tracker.NativeIssue
		decodeHubResponse(t, response, &issue)
		request := providerClaim(runner, issue, "compatible-source")
		request.Assignees = []string{"worker-a"}
		preview := tracker.NativeCapacityPreview{NativeClaim: request, Limit: 10}
		preview.SessionID = ""
		response = performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims/preview", runner.redemption.Credential, preview)
		requireNativeStatus(t, response, http.StatusOK)
		var candidates tracker.NativeCapacityPage
		decodeHubResponse(t, response, &candidates)
		if !slices.ContainsFunc(candidates.Items, func(item tracker.NativeIssue) bool { return item.WorkItemID == ids[2] }) {
			t.Fatalf("compatible preview omitted selected item: %+v", candidates)
		}
		credential, status, err := f.service.authenticateTenantAPIHash(t.Context(), f.project.OrganizationID, apikey.HashToken(runner.redemption.Credential), "", "")
		if err != nil || status != http.StatusOK {
			t.Fatalf("authenticate compatible runner: status=%d error=%v", status, err)
		}
		scope := hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID, Credential: credential}
		plan, err := f.service.readNativeClaimPlan(t.Context(), scope, request, f.service.config.Clock())
		if err != nil {
			t.Fatal(err)
		}
		setIntegration := func(enabled bool, repository string) {
			t.Helper()
			if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
				record, err := w.ProjectRecord(t.Context(), f.project.ID)
				if err != nil {
					return err
				}
				record.Settings.RepositoryEnabled, record.Settings.Repository = enabled, repository
				_, err = w.UpdateProjectRecord(t.Context(), record)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		setIntegration(false, "example-org/example-project")
		if _, err := f.service.claimNativeIssueTenantWithPlan(t.Context(), scope, request, 90*time.Second, f.service.config.Clock(), plan, nil); !errors.Is(err, ErrNoClaimableWork) {
			t.Fatalf("stale compatible settings allowed claim: %v", err)
		}
		for _, test := range []struct {
			enabled    bool
			repository string
		}{{false, "example-org/example-project"}, {true, "example-org/another-project"}} {
			setIntegration(test.enabled, test.repository)
			response = performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", runner.redemption.Credential, request)
			requireNativeStatus(t, response, http.StatusConflict)
			var refused hubapi.NativeError
			decodeHubResponse(t, response, &refused)
			if refused.Code != "no_claimable_work" {
				t.Fatalf("incompatible current repository allowed claim: %+v", refused)
			}
		}
		setIntegration(true, "example-org/example-project")
		other := newNativeFixture(t, f.service, f.project.OrganizationID, "Unrelated runner scope")
		outsider := prepareRunner(t, other, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
		outsider.enroll(t)
		foreign := request
		foreign.MachineID = outsider.binding.MachineID
		foreign.SessionID = "unauthorized-compatible"
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", outsider.redemption.Credential, foreign), http.StatusNotFound)
		changed := descriptor
		changed.Gates.HumanReview = !changed.Gates.HumanReview
		changed = changed.WithID()
		approveHubTestPolicy(t, f.service, f.base+"/policy", changed)
		response = performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", runner.redemption.Credential, request)
		requireNativeStatus(t, response, http.StatusConflict)
		var refused hubapi.NativeError
		decodeHubResponse(t, response, &refused)
		if refused.Code != "policy_mismatch" {
			t.Fatalf("stale compatible policy refusal=%+v", refused)
		}
		approveHubTestPolicy(t, f.service, f.base+"/policy", descriptor)
		response = performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", runner.redemption.Credential, request)
		requireNativeStatus(t, response, http.StatusOK)
		var lease tracker.NativeLease
		decodeHubResponse(t, response, &lease)
		if lease.WorkItemID != ids[2] || lease.MachineID != runner.binding.MachineID || lease.PolicyID != descriptor.ID || lease.FencingToken <= 0 {
			t.Fatalf("compatible lease=%+v", lease)
		}
		replay := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", runner.redemption.Credential, request)
		requireNativeStatus(t, replay, http.StatusOK)
		var held tracker.NativeLease
		decodeHubResponse(t, replay, &held)
		if held.ID != lease.ID || held.FencingToken != lease.FencingToken {
			t.Fatalf("compatible claim replay changed owner: %+v", held)
		}
		if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
			binding, err := r.LeasePolicy(t.Context(), lease.ID)
			if err == nil && (binding.PolicyID != descriptor.ID || binding.ProjectID != f.project.ID) {
				return fmt.Errorf("compatible lease policy=%+v", binding)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/leases/"+string(lease.ID)+"/release", runner.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), http.StatusNoContent)
	})
	repository := projectRecordPostgres(t)
	clock := &leaseTestClock{value: time.Now().UTC().Truncate(time.Microsecond)}
	var logs bytes.Buffer
	service := openPostgresHubTestService(t, repository, Config{
		RunDetails: &memoryRunDetails{}, Clock: clock.Now, SecretKeys: secretTestKeys(t, "1", "1"),
		Logger: slog.New(slog.NewJSONHandler(&logs, nil)),
	})
	service.config.NativeRunEvents = tenantNativeRunEventParticipant{service: service}
	for fixtureIndex, name := range []string{"Example organization one", "Example organization two"} {
		t.Run(name, func(t *testing.T) {
			organization, err := service.createNativeOrganizationFor(t.Context(), name)
			if err != nil {
				t.Fatal(err)
			}
			seedPostgresHubAdmin(t, repository, service, organization)
			projectPath := "/api/v2/organizations/" + string(organization.ID) + "/projects"
			projectResponse := performHubAPIRequest(t, service, http.MethodPost, projectPath, testHubAdminToken, map[string]any{"idempotency_key": "contract-scan-project", "name": "Example project", "grant_access": true, "states": nativeFixtureStates()})
			requireNativeStatus(t, projectResponse, http.StatusCreated)
			var project tracker.NativeProject
			decodeHubResponse(t, projectResponse, &project)
			descriptor := hubTestPolicy()
			policyRevision, err := eventstore.NewContent(service.config.RunDetails).PrepareProjectPolicy(t.Context(), organization.ID, descriptor)
			if err != nil {
				t.Fatal(err)
			}
			policyRevision.ProjectID = project.ID
			policyRevision.ApprovedBy = "test_hub_admin"
			policyRevision.ApprovedAt = clock.Now().UTC()
			if err := repository.WriteTenant(t.Context(), organization.ID, corestore.Serving, func(w tenantstore.Writer) error {
				return w.ApproveProjectPolicy(t.Context(), policyRevision, "")
			}); err != nil {
				t.Fatal(err)
			}
			itemsPath := projectPath + "/" + string(project.ID) + "/work-items"
			issueResponse := performHubAPIRequest(t, service, http.MethodPost, itemsPath, testHubAdminToken, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "contract-scan-issue"}, Title: "Example issue", Body: "Missing required sections\n\n<!-- detent:no-dispatch -->", State: "Todo"})
			requireNativeStatus(t, issueResponse, http.StatusOK)
			var issue tracker.NativeIssue
			decodeHubResponse(t, issueResponse, &issue)
			startedAt := clock.Now().UTC()
			runnerID := "runner_contract_scan_" + string(organization.ID)
			machineID := tracker.MachineID("machine_contract_scan_" + string(organization.ID))
			credentialID := "credential_contract_scan_" + string(organization.ID)
			enrollmentID := "enrollment_contract_scan_" + string(organization.ID)
			secret := "example_runner_contract_scan_secret_" + string(organization.ID)
			tokenHash := apikey.HashToken(secret)
			expires := startedAt.Add(time.Hour)
			if err := repository.WriteTenant(t.Context(), organization.ID, corestore.Serving, func(w tenantstore.Writer) error {
				if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: organization.ID, ID: credentialID, Name: "Example runner", Hash: tokenHash, Fingerprint: hubapi.TokenFingerprint(tokenHash), Scope: "worker", NativeOnly: true, CreatedAt: startedAt, UpdatedAt: startedAt, ExpiresAt: &expires, ProjectAccess: "selected", Kind: "service"}); err != nil {
					return err
				}
				if err := w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: organization.ID, TokenID: credentialID, ProjectID: project.ID}); err != nil {
					return err
				}
				if err := w.CreateRunnerEnrollment(t.Context(), runnerstore.Enrollment{OrganizationID: organization.ID, ID: enrollmentID, RunnerID: runnerID, MachineID: machineID, TokenHash: apikey.HashToken("example_enrollment_secret"), Scope: "projects", ProjectIDs: []tracker.ProjectID{project.ID}, Operations: []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat}, CreatedAt: startedAt, ExpiresAt: expires, CreatedBy: "example-admin"}); err != nil {
					return err
				}
				if err := w.RedeemRunnerEnrollment(t.Context(), enrollmentID, runnerID, machineID, startedAt); err != nil {
					return err
				}
				if err := w.RegisterMachine(t.Context(), leasestore.Machine{OrganizationID: organization.ID, ID: string(machineID), Hostname: "example-host", Capacity: 1, Version: "example"}); err != nil {
					return err
				}
				if err := w.CreateRunnerIdentity(t.Context(), runnerstore.Identity{OrganizationID: organization.ID, RunnerID: runnerID, MachineID: machineID, TokenID: credentialID, EnrollmentID: enrollmentID, Scope: "projects", State: "active", Operations: []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat}, DisplayName: "Example runner", CapacityLimit: 1, ReportedCapacity: 1, ProjectIDs: []tracker.ProjectID{project.ID}, Availability: runnerstore.Availability{Timezone: "UTC", Windows: []string{"Mon-Sun 00:00-24:00"}}, CreatedAt: startedAt, ExpiresAt: expires, LastHeartbeatAt: startedAt}); err != nil {
					return err
				}
				if err := w.ReplaceRunnerBackendIsolation(t.Context(), runnerID, isolation.Report{"codex": {isolation.NativeTrusted, isolation.Sandbox}}); err != nil {
					return err
				}
				return w.UpdateRunnerCapacityConfig(t.Context(), runnerID, runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 1, ClientLimit: 1, RuntimeLimit: 1, Manageable: true, ObservedAt: startedAt})
			}); err != nil {
				t.Fatal(err)
			}
			scope := hubscope.NativeScope{Organization: organization.ID, Project: project.ID, Credential: hubapi.APICredential{ID: credentialID, Hash: tokenHash, Scope: hubapi.APIScopeWorker, Runner: runnerauth.Identity{Binding: runnerauth.Binding{RunnerID: runnerID, MachineID: machineID}, OrganizationID: organization.ID}}}
			request := tracker.NativeClaim{PolicyID: descriptor.ID, WorkItemID: issue.WorkItemID, MachineID: machineID, SessionID: "contract-scan-session", TTLSeconds: 300, ProtocolMajor: tracker.NativeProtocolMajor, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability}}

			targeted := request
			_, err = service.claimNativeIssueTenant(t.Context(), scope, targeted, 5*time.Minute)
			if !errors.Is(err, ErrNoClaimableWork) {
				t.Fatalf("targeted no-dispatch claim error = %v, want no claimable work", err)
			}
			refused := httptest.NewRecorder()
			if err := service.NativeAPIError(echo.New().NewContext(httptest.NewRequest(http.MethodPost, itemsPath, nil), refused), err); err != nil {
				t.Fatal(err)
			}
			requireNativeError(t, refused, http.StatusConflict, "no_claimable_work")
			if err := repository.ReadTenant(t.Context(), organization.ID, corestore.Serving, func(r tenantstore.Reader) error {
				row, err := r.WorkItem(t.Context(), project.ID, issue.WorkItemID)
				if err != nil {
					return err
				}
				if lease, err := r.ActiveLeaseForIssue(t.Context(), row.ID); !errors.Is(err, corestore.ErrNotFound) {
					return fmt.Errorf("refused targeted claim left a lease %+v: %w", lease, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			for index := 1; index < []int{2, 50}[fixtureIndex]; index++ {
				response := performHubAPIRequest(t, service, http.MethodPost, itemsPath, testHubAdminToken, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: fmt.Sprintf("refused-%d", index)}, Title: "Example refused issue", Body: "Missing required sections\n\n<!-- detent:no-dispatch -->", State: "Todo"})
				requireNativeStatus(t, response, http.StatusOK)
			}
			request.WorkItemID = ""
			logs.Reset()
			_, err = service.claimNativeIssueTenant(t.Context(), scope, request, 5*time.Minute)
			if !errors.Is(err, ErrNoClaimableWork) {
				t.Errorf("invalid-only scan error = %v, want no claimable work", err)
			}
			for _, field := range []string{string(organization.ID), string(project.ID), string(issue.WorkItemID), `"runner_id":"[redacted]"`, "issue_contract_unsatisfied"} {
				if !strings.Contains(logs.String(), field) {
					t.Errorf("refusal evidence missing %q: %s", field, logs.String())
				}
			}
			validResponse := performHubAPIRequest(t, service, http.MethodPost, itemsPath, testHubAdminToken, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "valid-issue"}, Title: "Example valid issue", Body: workItemRecordBody, State: "Todo"})
			requireNativeStatus(t, validResponse, http.StatusOK)
			var valid tracker.NativeIssue
			decodeHubResponse(t, validResponse, &valid)
			request.WorkflowStates = []string{"Todo"}
			lease, err := service.claimNativeIssueTenant(t.Context(), scope, request, 5*time.Minute)
			if err != nil {
				t.Fatalf("mixed scan: %v", err)
			}
			if err := repository.ReadTenant(t.Context(), organization.ID, corestore.Serving, func(r tenantstore.Reader) error {
				item, err := r.WorkItem(t.Context(), project.ID, valid.WorkItemID)
				if err != nil {
					return err
				}
				if lease.IssueID != item.ID {
					t.Errorf("claimed issue %d, want valid issue %d", lease.IssueID, item.ID)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestNativeClaimPreviewUsesCurrentBlockers(t *testing.T) {
	t.Parallel()
	service := newPostgresNativeService(t, Config{})
	type candidate struct {
		fixture nativeFixture
		runner  runnerFixture
		issue   tracker.NativeIssue
		blocker tracker.NativeIssue
	}
	makeCandidate := func(organization tracker.OrganizationID) candidate {
		t.Helper()
		f := newNativeFixture(t, service, organization, "Example project")
		runner := prepareRunnerForScope(t, f, "projects", runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
		runner.enroll(t)
		runner.reportCapacity(t)
		approveHubTestPolicy(t, service, f.base+"/policy", hubTestPolicy())
		issue := f.create(t, "Dependent")
		blocker := f.create(t, "Prerequisite")
		request := tracker.DependencyMutation{Mutation: tracker.Mutation{IdempotencyKey: "add-blocker"}, ExpectedRevision: issue.Revision, RelatedWorkItemID: blocker.WorkItemID, Operation: "add"}
		response := performHubAPIRequest(t, service, http.MethodPost, f.base+"/work-items/"+string(issue.WorkItemID)+"/dependencies", f.token, request)
		requireNativeStatus(t, response, http.StatusOK)
		issue = readWorkItem(t, f, issue.WorkItemID, "")
		if issue.DependencyReady || len(issue.Blockers) != 1 || issue.Blockers[0].State != "Todo" {
			t.Fatalf("fixture dependency facts = %+v, ready = %t", issue.Blockers, issue.DependencyReady)
		}
		issue.Revision++
		storeClaimPreviewRevision(t, f, issue, historyTestJSON(t, issue))
		return candidate{fixture: f, runner: runner, issue: issue, blocker: blocker}
	}
	first := makeCandidate("org_first")
	second := makeCandidate("org_first_second")
	claim := func(c candidate) tracker.NativeClaim {
		return tracker.NativeClaim{PolicyID: hubTestPolicy().ID, WorkItemID: c.issue.WorkItemID, MachineID: c.runner.binding.MachineID, SessionID: "work", TTLSeconds: 90, ProtocolMajor: tracker.NativeProtocolMajor, Capabilities: []string{"native_issues", "scoped_collaboration"}}
	}
	checkPreview := func(c candidate, ready bool) {
		t.Helper()
		request := tracker.NativeCapacityPreview{NativeClaim: claim(c)}
		request.SessionID = ""
		response := performHubAPIRequest(t, service, http.MethodPost, c.fixture.base+"/claims/preview", c.runner.redemption.Credential, request)
		requireNativeStatus(t, response, http.StatusOK)
		var page tracker.NativeCapacityPage
		decodeHubResponse(t, response, &page)
		index := slices.IndexFunc(page.Items, func(issue tracker.NativeIssue) bool { return issue.WorkItemID == c.issue.WorkItemID })
		if !ready {
			if index >= 0 {
				t.Fatalf("preview included blocked dependent %s", c.issue.WorkItemID)
			}
			return
		}
		if index < 0 {
			t.Fatalf("preview omitted ready dependent %s", c.issue.WorkItemID)
		}
		got := page.Items[index]
		if got.Revision != c.issue.Revision {
			t.Fatalf("dependent revision = %d, want %d", got.Revision, c.issue.Revision)
		}
		if !got.DependencyReady || len(got.Blockers) != 0 || len(got.Dependencies) != 0 {
			t.Fatalf("ready preview returned %d blockers and %d dependencies", len(got.Blockers), len(got.Dependencies))
		}
	}
	moveBlocker := func(c *candidate, state string) {
		t.Helper()
		request := tracker.Transition{Mutation: tracker.Mutation{IdempotencyKey: "prerequisite-" + state}, ExpectedRevision: c.blocker.Revision, State: state, Reason: "user_requested"}
		response := performHubAPIRequest(t, service, http.MethodPost, c.fixture.base+"/work-items/"+string(c.blocker.WorkItemID)+"/workflow", c.fixture.token, request)
		requireNativeStatus(t, response, http.StatusOK)
		c.blocker = readWorkItem(t, c.fixture, c.blocker.WorkItemID, "")
	}

	checkPreview(first, false)
	checkPreview(second, false)
	moveBlocker(&first, "Done")
	checkPreview(first, true)
	checkPreview(second, false)
	moveBlocker(&second, "Done")
	checkPreview(second, true)

	request := claim(first)
	response := performHubAPIRequest(t, service, http.MethodPost, first.fixture.base+"/claims", first.runner.redemption.Credential, request)
	requireNativeStatus(t, response, http.StatusOK)
	var lease tracker.NativeLease
	decodeHubResponse(t, response, &lease)
	if lease.WorkItemID != first.issue.WorkItemID {
		t.Fatalf("claimed %s, want %s", lease.WorkItemID, first.issue.WorkItemID)
	}
	if lease.NativeClaimDependencyFacts == nil || !lease.DependencyReady || len(lease.Blockers) != 0 {
		t.Fatalf("ready lease dependency facts = %+v", lease.NativeClaimDependencyFacts)
	}
	requireNativeStatus(t, performHubAPIRequest(t, service, http.MethodPost, first.fixture.base+"/leases/"+string(lease.ID)+"/release", first.runner.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "cancelled"}), http.StatusNoContent)

	moveBlocker(&first, "Todo")
	checkPreview(first, false)
	checkPreview(second, true)
	request.SessionID = "reopened"
	response = performHubAPIRequest(t, service, http.MethodPost, first.fixture.base+"/claims", first.runner.redemption.Credential, request)
	requireNativeError(t, response, http.StatusConflict, "no_claimable_work")
}

func TestNativeClaimPreviewOmitsPrivateHistoricalRelationships(t *testing.T) {
	t.Parallel()
	f := newNativeFixture(t, nil, "", "Example project")
	private := newNativeFixture(t, f.service, f.project.OrganizationID, "Private example project")
	dependent := private.create(t, "Private dependent")
	related := private.create(t, "Private related item")
	runner := prepareRunnerForScope(t, f, "projects", runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	runner.enroll(t)
	runner.reportCapacity(t)
	credential := runner.redemption.Credential
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodGet, private.base+"/work-items/"+string(dependent.WorkItemID), credential, nil), http.StatusNotFound)
	approveHubTestPolicy(t, f.service, f.base+"/policy", hubTestPolicy())

	issue := f.create(t, "Example candidate")
	issue.Revision++
	issue.Dependents = []tracker.NativeDependency{{ID: dependent.WorkItemID, ProjectID: private.project.ID, Title: dependent.Title}}
	issue.Related = []tracker.NativeDependency{{ID: related.WorkItemID, ProjectID: private.project.ID, Title: related.Title}}
	issue.BlockedReason = tracker.DependencyReason{Text: "Private blocked reason", Basis: "private basis", CurrentBasis: "private current basis", Revision: 1}
	issue.UnblocksReason = tracker.DependencyReason{Text: "Private unblocks reason", Basis: "private basis", CurrentBasis: "private current basis", Revision: 2}
	issue.OmittedFields = []string{"change_sequence", "dependents"}
	historical := historyTestJSON(t, issue)
	storeClaimPreviewRevision(t, f, issue, historical)

	request := tracker.NativeCapacityPreview{NativeClaim: tracker.NativeClaim{PolicyID: hubTestPolicy().ID, MachineID: runner.binding.MachineID}}
	response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims/preview", credential, request)
	requireNativeStatus(t, response, http.StatusOK)
	var page tracker.NativeCapacityPage
	decodeHubResponse(t, response, &page)
	if len(page.Items) != 1 || page.Items[0].WorkItemID != issue.WorkItemID || page.Items[0].Revision != issue.Revision {
		t.Fatalf("preview did not return the historical candidate revision: %+v", page.Items)
	}
	got := page.Items[0]
	if len(got.Dependents) != 0 || len(got.Related) != 0 || got.BlockedReason != (tracker.DependencyReason{}) || got.UnblocksReason != (tracker.DependencyReason{}) {
		t.Fatal("preview returned private historical relationship fields")
	}
	slices.Sort(got.OmittedFields)
	wantOmitted := []string{"blocked_reason", "change_sequence", "dependents", "related", "unblocks_reason"}
	if !slices.Equal(got.OmittedFields, wantOmitted) {
		t.Fatalf("omitted_fields = %v, want %v", got.OmittedFields, wantOmitted)
	}
	for _, privateValue := range []string{string(private.project.ID), string(dependent.WorkItemID), string(related.WorkItemID), dependent.Title, related.Title, issue.BlockedReason.Text, issue.UnblocksReason.Text} {
		if strings.Contains(response.Body.String(), privateValue) {
			t.Fatal("preview body contained a private historical relationship value")
		}
	}
	var version eventstore.CollaborationVersion
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		version, err = r.CollaborationVersion(t.Context(), string(issue.WorkItemID), int64(issue.Revision))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	stored, err := eventstore.NewContent(f.service.RunDetailStore()).CollaborationVersion(t.Context(), version)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, historical) {
		t.Fatal("preview changed the stored revision payload")
	}
}

func storeClaimPreviewRevision(t *testing.T, f nativeFixture, issue tracker.NativeIssue, raw []byte) {
	t.Helper()
	version, err := eventstore.NewContent(f.service.RunDetailStore()).PrepareCollaborationVersion(t.Context(), eventstore.CollaborationVersion{
		OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, WorkItemID: issue.WorkItemID, RecordID: string(issue.WorkItemID), Revision: int64(issue.Revision),
	}, raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		row, err := w.WorkItem(t.Context(), f.project.ID, issue.WorkItemID)
		if err != nil {
			return err
		}
		if _, err := w.UpdateWorkItem(t.Context(), row); err != nil {
			return err
		}
		_, err = w.CreateCollaborationVersion(t.Context(), version)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

type providerLockHookRepository struct {
	*postgres.Repository
	beforeLock func(runnerstore.ProviderAccountKey) error
}

func (r *providerLockHookRepository) WriteRunnerCommand(ctx context.Context, organization tracker.OrganizationID, credentialID, runnerID string, write func(context.Context, tenantstore.Writer) error) error {
	return r.Repository.WriteRunnerCommand(ctx, organization, credentialID, runnerID, func(ctx context.Context, w tenantstore.Writer) error {
		return write(ctx, &providerLockHookWriter{
			Writer:                    w,
			ProviderDeclarationWriter: w.(runnerstore.ProviderDeclarationWriter),
			CheckpointAttemptReader:   w.(leasestore.CheckpointAttemptReader),
			SpriteReader:              w.(postgres.SpriteReader),
			beforeLock:                r.beforeLock,
		})
	})
}

type providerLockHookWriter struct {
	tenantstore.Writer
	runnerstore.ProviderDeclarationWriter
	leasestore.CheckpointAttemptReader
	postgres.SpriteReader
	beforeLock func(runnerstore.ProviderAccountKey) error
}

func (w *providerLockHookWriter) LockRunnerProviderAccount(ctx context.Context, key runnerstore.ProviderAccountKey, now time.Time) (runnerstore.ProviderAccountCapacity, error) {
	if w.beforeLock != nil {
		if err := w.beforeLock(key); err != nil {
			return runnerstore.ProviderAccountCapacity{}, err
		}
	}
	return w.Writer.LockRunnerProviderAccount(ctx, key, now)
}

func TestNativeClaimEmptyToSharedProviderTransitionRefusesStaleClaim(t *testing.T) {
	t.Parallel()
	f := newNativeFixture(t, nil, "", "Empty to shared transition")
	service := f.service
	now := service.config.Clock()

	enroll := func(name string, report providercapacity.Report) runnerFixture {
		t.Helper()
		r := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
		r.redemption.Hostname = name
		r.redemption.Capacity = 2
		r.enroll(t)
		publishCapacity(t, f, r, report)
		return r
	}

	runnerA := enroll("runner-a", providercapacity.Report{
		Provider: "openai", Backend: "codex", AccountAlias: "acct-a", SharedAccountAlias: "shared-pool",
		MaxConcurrent: 1, Availability: "available", ObservedAt: now, Models: []string{"test-model", "provider_default"},
	})
	runnerB := enroll("runner-b", providercapacity.Report{
		Provider: "openai", Backend: "codex", AccountAlias: "acct-b", SharedAccountAlias: "",
		MaxConcurrent: 1, Availability: "available", ObservedAt: now, Models: []string{"test-model", "provider_default"},
	})

	issue1 := f.create(t, "alpha-1")
	issue2 := f.create(t, "alpha-2")

	claimA := performHubAPIRequest(t, service, http.MethodPost, f.base+"/claims", runnerA.redemption.Credential, providerClaim(runnerA, issue1, "alpha-1"))
	requireNativeStatus(t, claimA, http.StatusOK)

	declPath := "/api/v2/organizations/" + string(f.project.OrganizationID) + "/provider-capacity"
	originalRepo := service.config.TenantRepository.(*postgres.Repository)
	var transitioned atomic.Bool
	service.config.TenantRepository = &providerLockHookRepository{
		Repository: originalRepo,
		beforeLock: func(key runnerstore.ProviderAccountKey) error {
			if key.RunnerID != runnerB.binding.RunnerID || key.SharedAccountAlias != "" {
				return nil
			}
			if !transitioned.CompareAndSwap(false, true) {
				return nil
			}
			resp := performHubAPIRequest(t, service, http.MethodPut, declPath, testHubAdminToken, runnerfleet.ProviderCapacityDeclarationSet{
				Declarations: []providercapacity.Declaration{{
					Provider:           "openai",
					Backend:            "codex",
					SharedAccountAlias: "shared-pool",
					MaxConcurrent:      1,
				}},
			})
			if resp.Code != http.StatusOK {
				return fmt.Errorf("PUT provider-capacity status = %d body = %s", resp.Code, resp.Body.String())
			}
			return nil
		},
	}
	t.Cleanup(func() { service.config.TenantRepository = originalRepo })

	staleResp := performHubAPIRequest(t, service, http.MethodPost, f.base+"/claims", runnerB.redemption.Credential, providerClaim(runnerB, issue2, "alpha-2"))
	service.config.TenantRepository = originalRepo

	if !transitioned.Load() {
		t.Fatalf("expected empty-to-shared declaration transition hook to fire before account lock (status=%d body=%s)", staleResp.Code, staleResp.Body.String())
	}
	requireNativeStatus(t, staleResp, http.StatusConflict)
	var staleErr hubapi.NativeError
	decodeHubResponse(t, staleResp, &staleErr)
	if staleErr.Code != "provider_incompatible" {
		t.Fatalf("stale empty-to-shared claim error = %+v, want provider_incompatible", staleErr)
	}

	var hasLease bool
	if err := originalRepo.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		hasLease, err = r.RunnerHasActiveLease(t.Context(), runnerB.binding.RunnerID, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if hasLease {
		t.Fatal("runnerB received an active lease despite empty-to-shared transition into a full pool")
	}

	retryResp := performHubAPIRequest(t, service, http.MethodPost, f.base+"/claims", runnerB.redemption.Credential, providerClaim(runnerB, issue2, "alpha-2"))
	requireNativeStatus(t, retryResp, http.StatusConflict)
	var retryErr hubapi.NativeError
	decodeHubResponse(t, retryResp, &retryErr)
	if retryErr.Code != "provider_capacity" {
		t.Fatalf("post-transition claim error = %+v, want provider_capacity", retryErr)
	}
}
