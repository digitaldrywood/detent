package hubserver

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/actionstore"
	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubcontent"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/pgtransport"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

func (f workspaceFixture) read(t *testing.T, id string) workspacesession.Session {
	t.Helper()
	response := f.get(t, f.token, id)
	requireNativeStatus(t, response, http.StatusOK)
	var session workspacesession.Session
	decodeHubResponse(t, response, &session)
	return session
}

func (f *workspaceRunnerFixture) setRequires(t *testing.T, id string, requires []string) {
	t.Helper()
	if _, err := hostedPostgresAdmin(t, f.service).ExecContext(t.Context(),
		`UPDATE workspace_sessions SET requires = $4 WHERE organization_id=$1 AND project_id=$2 AND id = $3`, f.project.OrganizationID, f.project.ID, id, requires); err != nil {
		t.Fatal(err)
	}
}

// TestWorkspaceRequestWithNoRunnerFailsWithTheReasonOnTheResource walks the
// no_runner deadline through the sweep and out to the reader.
//
// decideDeadline already has the timing as a table, but a person watching a
// Files panel does not read decideDeadline: they read the resource, and the
// surface turns its reason into the sentence that says why the wait ended. The
// value of this test is the trip from the deadline to that field -- a
// transition the sweep never applied, or applied without carrying the reason,
// would leave the panel waiting on a state that never changes, which is the
// defect this whole change is about.
func TestWorkspaceRequestWithNoRunnerFailsWithTheReasonOnTheResource(t *testing.T) {
	t.Parallel()
	clock := &leaseTestClock{value: time.Now().UTC().Truncate(time.Microsecond)}
	f := newWorkspaceFixture(t, &WorkspaceConfig{Enabled: true, RequestTimeout: time.Minute}, clock.Now)
	opened := f.opened(t, f.token, map[string]any{
		"work_item_id": string(f.issue.WorkItemID),
		"requires":     []string{workspacesession.CapabilityFiles},
	})
	if opened.State != workspacesession.StateRequested {
		t.Fatalf("a new workspace = %#v, want requested", opened)
	}

	clock.Advance(time.Minute)
	f.service.workspaces.sweep(t.Context())

	failed := f.read(t, opened.ID)
	if failed.State != workspacesession.StateFailed || failed.Reason != workspacesession.ReasonNoRunner {
		t.Fatalf("workspace after the request timeout = state %q reason %q, want failed no_runner", failed.State, failed.Reason)
	}
	if failed.RunnerID != "" {
		t.Fatalf("a workspace no runner claimed reports runner %q", failed.RunnerID)
	}
}

// Every deadline of the workspace session contract that no request would ever reach on its own.
// decideDeadline is pure, so the whole timing contract is a table rather than
// a set of tests that sleep.
func TestWorkspaceLifecycleUsesConfiguredTenant(t *testing.T) {
	t.Parallel()
	base := newDefaultNativeFixture(t, Config{})
	clock := &leaseTestClock{value: base.service.config.Clock().UTC().Truncate(time.Microsecond)}
	fixtures := []nativeFixture{base, newNativeFixture(t, base.service, base.project.OrganizationID+"_second", "Second project")}
	services := make([]*workspaceService, 0, 2)
	for _, fixture := range fixtures {
		subject := fixture.create(t, "lifecycle-subject")
		server := &Service{config: Config{TenantRepository: base.service.config.TenantRepository, Hosted: &hostedplans.HostedConfig{OrganizationID: string(fixture.project.OrganizationID)}, Logger: discardLogger(), Clock: clock.Now}}
		service := newWorkspaceService(server, WorkspaceConfig{Enabled: true})
		if server.accessOrganization() != fixture.project.OrganizationID {
			t.Fatalf("configured tenant resolved to %q", server.accessOrganization())
		}
		services = append(services, service)
		for index := 1; index <= 2; index++ {
			now := clock.Now()
			if err := base.service.config.TenantRepository.WriteTenant(t.Context(), fixture.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
				_, err := w.(postgres.WorkspaceWriter).CreateWorkspaceSession(t.Context(), postgres.WorkspaceCreate{OrganizationID: fixture.project.OrganizationID, ProjectID: fixture.project.ID, ID: fmt.Sprintf("ws_%032x", index), SubjectWorkItemID: string(subject.WorkItemID), Requires: []string{"files"}, IdleTimeoutSeconds: 60, ExpiresAt: now.Add(time.Hour), RequestedExpiresAt: now.Add(time.Minute), CreatedBy: "example", CreatedAt: now})
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	clock.Advance(time.Minute)
	for selected, service := range services {
		records, err := service.dueWorkspaces(t.Context(), clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		if len(records) != 2 {
			t.Fatalf("tenant %d sweep rows=%d", selected, len(records))
		}
		for _, record := range records {
			if record.OrganizationID != fixtures[selected].project.OrganizationID {
				t.Fatalf("sweep crossed tenant boundary: %+v", record)
			}
			moved, changed, err := service.applyDeadline(t.Context(), record, clock.Now())
			if err != nil {
				t.Fatal(err)
			}
			if !changed || moved.State != workspacesession.StateFailed || moved.Reason != workspacesession.ReasonNoRunner {
				t.Fatalf("tenant deadline did not execute: changed=%t row=%+v", changed, moved)
			}
		}
		for tenant, fixture := range fixtures {
			if err := base.service.config.TenantRepository.ReadTenant(t.Context(), fixture.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
				rows, err := r.(postgres.WorkspaceReader).WorkspaceSessions(t.Context(), fixture.project.ID, "", 10)
				if err != nil {
					return err
				}
				if len(rows) != 2 {
					t.Fatalf("tenant %d rows=%d", tenant, len(rows))
				}
				want := workspacesession.StateRequested
				if tenant <= selected {
					want = workspacesession.StateFailed
				}
				for _, row := range rows {
					if row.State != want {
						t.Fatalf("sweep %d mutated tenant %d: state=%q want=%q", selected, tenant, row.State, want)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

type workspaceClaimChangeRepository struct {
	tenantstore.Repository
	before func()
}

func (r *workspaceClaimChangeRepository) WriteRunnerCommand(ctx context.Context, organization tracker.OrganizationID, credential, runner string, write func(context.Context, tenantstore.Writer) error) error {
	if r.before != nil {
		before := r.before
		r.before = nil
		before()
	}
	return r.Repository.(interface {
		WriteRunnerCommand(context.Context, tracker.OrganizationID, string, string, func(context.Context, tenantstore.Writer) error) error
	}).WriteRunnerCommand(ctx, organization, credential, runner, write)
}

func (r *workspaceClaimChangeRepository) ReadTenantSnapshot(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, read func(tenantstore.Reader) error) error {
	return r.Repository.(tenantstore.SnapshotRepository).ReadTenantSnapshot(ctx, organization, workload, read)
}

type workspaceClaimSourceFailureRepository struct {
	*workspaceClaimChangeRepository
	wrap func(tenantstore.Reader) tenantstore.Reader
}

func (r workspaceClaimSourceFailureRepository) ReadTenant(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, read func(tenantstore.Reader) error) error {
	return r.Repository.ReadTenant(ctx, organization, workload, func(reader tenantstore.Reader) error { return read(r.wrap(reader)) })
}

type workspaceClaimSourceFailureReader struct {
	tenantstore.Reader
	postgres.WorkspaceReader
	source  string
	attempt string
	subject tracker.NativeWorkItemID
	lease   string
	failure error
}

func (r workspaceClaimSourceFailureReader) IsWorkspaceWorkItem(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID) (bool, error) {
	return r.Reader.IsWorkspaceWorkItem(ctx, project, item)
}

func (r workspaceClaimSourceFailureReader) Attempt(ctx context.Context, id string) (leasestore.Attempt, error) {
	if r.source == "attempt" && id == r.attempt {
		return leasestore.Attempt{}, r.failure
	}
	return r.Reader.Attempt(ctx, id)
}

func (r workspaceClaimSourceFailureReader) WorkItem(ctx context.Context, project tracker.ProjectID, id tracker.NativeWorkItemID) (corestore.WorkItem, error) {
	if r.source == "subject" && id == r.subject {
		return corestore.WorkItem{}, r.failure
	}
	return r.Reader.WorkItem(ctx, project, id)
}

func (r workspaceClaimSourceFailureReader) Lease(ctx context.Context, id string) (leasestore.Lease, error) {
	if r.source == "lease" && id == r.lease {
		return leasestore.Lease{}, r.failure
	}
	return r.Reader.Lease(ctx, id)
}

func (r workspaceClaimSourceFailureReader) RunnerForLease(ctx context.Context, id string) (runnerstore.Identity, error) {
	if r.source == "attempt_runner" && id == r.lease {
		return runnerstore.Identity{}, r.failure
	}
	return r.Reader.RunnerForLease(ctx, id)
}

func TestWorkspaceClaimableWhitebox(t *testing.T) {
	t.Parallel()
	surfaces := []string{workspacesession.CapabilityFiles, workspacesession.CapabilityDiff}
	for _, test := range []struct {
		name         string
		requires     []string
		capabilities workspacesession.Capabilities
		retained     string
	}{
		{
			name: "a changed capability report is rechecked at commit", requires: surfaces,
			capabilities: workspacesession.Capabilities{Files: true},
		},
		{
			name: "a changed retained attempt is rechecked at commit", requires: surfaces,
			capabilities: workspaceTestCapabilities, retained: "runner_two",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := workspaceRunnerFixtureOn(t, newWorkspaceFixture(t, &WorkspaceConfig{Enabled: true, PersonMaxOpen: 50, PlanMaxOpen: 50, RetainAfterRun: defaultWorkspaceRetainAfterRun}))
			admin := hostedPostgresAdmin(t, f.service)
			heartbeat := func(capabilities workspacesession.Capabilities, isolation string) {
				t.Helper()
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/machines/"+string(f.runner.binding.MachineID)+"/heartbeat", f.runner.redemption.Credential, map[string]any{
					"display_name": "Runner", "capacity": 8, "version": minimumSupportedRunnerVersion, "backend_isolation": f.runner.redemption.BackendIsolation,
					"workspace_capabilities": capabilities, "workspace_isolation": isolation,
					"capacity_configuration": runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 8, ClientLimit: 8, RuntimeLimit: 8, Manageable: true, ObservedAt: f.service.config.Clock()},
				}), http.StatusOK)
			}
			heartbeat(workspacesession.Capabilities{Files: true, Diff: true, Exec: true}, workspacesession.IsolationContainer)
			session := f.opened(t, f.token, map[string]any{"work_item_id": string(f.issue.WorkItemID)})
			item := f.item(t, session.ID)
			f.setRequires(t, session.ID, test.requires)
			isolation := workspacesession.IsolationContainer
			heartbeat(workspaceTestCapabilities, isolation)
			attempt := ""
			if test.retained != "" {
				owner := prepareRunner(t, f.nativeFixture, runnerauth.Read, runnerauth.Collaborate, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
				owner.enroll(t)
				lease := nativeAttemptFixtureLease(t, owner, f.issue, hubapi.NewID("retained-session"))
				start := nativeStartedEvent(lease)
				start.IdempotencyKey = hubapi.NewID("start")
				attempt = start.Data.AttemptID
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(f.issue.WorkItemID)+"/events", owner.redemption.Credential, start), http.StatusOK)
			}
			request := tracker.NativeClaim{PolicyID: f.policy, WorkItemID: tracker.NativeWorkItemID(item), MachineID: f.runner.binding.MachineID, SessionID: hubapi.NewID("workspace-claim"), TTLSeconds: 600, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeWorkspaceCapability}}
			preview := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims/preview", f.runner.redemption.Credential, tracker.NativeCapacityPreview{NativeClaim: request})
			requireNativeStatus(t, preview, http.StatusOK)
			var page tracker.NativeCapacityPage
			decodeHubResponse(t, preview, &page)
			if !slices.ContainsFunc(page.Items, func(value tracker.NativeIssue) bool { return value.WorkItemID == tracker.NativeWorkItemID(item) }) {
				t.Fatal("workspace preview did not list candidate before race")
			}
			changed := false
			original := f.service.config.TenantRepository
			f.service.config.TenantRepository = &workspaceClaimChangeRepository{Repository: original, before: func() {
				if attempt != "" {
					if _, err := admin.ExecContext(t.Context(), "UPDATE workspace_sessions SET attempt_id=$4 WHERE organization_id=$1 AND project_id=$2 AND id=$3", f.project.OrganizationID, f.project.ID, session.ID, attempt); err != nil {
						t.Fatal(err)
					}
				} else if err := original.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					return w.ReplaceRunnerWorkspaceReport(t.Context(), f.runner.binding.RunnerID, test.capabilities, isolation)
				}); err != nil {
					t.Fatal(err)
				}
				changed = true
			}}
			defer func() { f.service.config.TenantRepository = original }()
			response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", f.runner.redemption.Credential, request)
			requireNativeStatus(t, response, http.StatusConflict)
			if !changed {
				t.Fatal("workspace claim did not reach the intervening write")
			}
			if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
				row, err := r.WorkItem(t.Context(), f.project.ID, tracker.NativeWorkItemID(item))
				if err != nil {
					return err
				}
				_, err = r.ActiveLeaseForIssue(t.Context(), row.ID)
				if !errors.Is(err, corestore.ErrNotFound) {
					t.Fatalf("refused workspace acquired a lease: %v", err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}

	for _, test := range []struct {
		name, source string
		failure      error
		wantHealthy  bool
	}{
		{name: "missing attempt does not block the lane", source: "attempt", failure: corestore.ErrNotFound, wantHealthy: true},
		{name: "missing subject does not block the lane", source: "subject", failure: corestore.ErrNotFound, wantHealthy: true},
		{name: "missing lease does not block the lane", source: "lease", failure: corestore.ErrNotFound, wantHealthy: true},
		{name: "missing retained runner does not block the lane", source: "attempt_runner", failure: corestore.ErrNotFound, wantHealthy: true},
		{name: "backend failures remain errors", source: "attempt", failure: errors.New("example backend failure")},
		{name: "authorization failures remain errors", source: "subject", failure: accessstore.ErrDenied},
		{name: "tenant corruption remains an error", source: "attempt", failure: corestore.ErrTenantMismatch},
		{name: "fence corruption remains an error", source: "lease", failure: corestore.ErrRevisionConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newWorkspaceRunnerFixture(t)
			admin := hostedPostgresAdmin(t, f.service)
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/machines/"+string(f.runner.binding.MachineID)+"/heartbeat", f.runner.redemption.Credential, map[string]any{"display_name": "Runner", "capacity": 8, "version": minimumSupportedRunnerVersion, "backend_isolation": f.runner.redemption.BackendIsolation, "workspace_capabilities": workspacesession.Capabilities{Files: true, Diff: true, Exec: true}, "workspace_isolation": workspacesession.IsolationContainer, "capacity_configuration": runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 8, ClientLimit: 8, RuntimeLimit: 8, Manageable: true, ObservedAt: f.service.config.Clock()}}), http.StatusOK)
			bad := f.opened(t, f.token, map[string]any{"work_item_id": string(f.issue.WorkItemID)})
			other := f.create(t, "Healthy workspace subject")
			good := f.opened(t, f.token, map[string]any{"work_item_id": string(other.WorkItemID)})
			badItem, goodItem := f.item(t, bad.ID), f.item(t, good.ID)
			lease := nativeAttemptFixtureLease(t, f.runner, f.issue, hubapi.NewID("source-session"))
			start := nativeStartedEvent(lease)
			start.IdempotencyKey = hubapi.NewID("source-start")
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(f.issue.WorkItemID)+"/events", f.runner.redemption.Credential, start), http.StatusOK)
			attachedAttempt := start.Data.AttemptID
			if test.wantHealthy && test.source == "attempt" {
				attachedAttempt = hubapi.NewID("missing-attempt")
			}
			if test.wantHealthy && test.source == "attempt_runner" {
				if _, err := admin.ExecContext(t.Context(), "DELETE FROM runner_lease_assignments WHERE organization_id=$1 AND lease_id=$2", f.project.OrganizationID, string(lease.ID)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := admin.ExecContext(t.Context(), "UPDATE workspace_sessions SET attempt_id=$4 WHERE organization_id=$1 AND project_id=$2 AND id=$3", f.project.OrganizationID, f.project.ID, bad.ID, attachedAttempt); err != nil {
				t.Fatal(err)
			}
			original := f.service.config.TenantRepository
			if err := original.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
				for index, id := range []string{badItem, goodItem} {
					entry, err := w.QueueEntry(t.Context(), f.project.ID, tracker.NativeWorkItemID(id), string(f.project.ID))
					if err != nil {
						return err
					}
					entry.Priority, entry.Rank = new(int64(0)), fmt.Sprintf("%04d", index)
					if err := w.PutQueueEntry(t.Context(), entry); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			failureSource := test.source
			if test.wantHealthy && (test.source == "attempt" || test.source == "attempt_runner") {
				failureSource = ""
			}
			f.service.config.TenantRepository = workspaceClaimSourceFailureRepository{workspaceClaimChangeRepository: &workspaceClaimChangeRepository{Repository: original}, wrap: func(r tenantstore.Reader) tenantstore.Reader {
				return workspaceClaimSourceFailureReader{Reader: r, WorkspaceReader: r.(postgres.WorkspaceReader), source: failureSource, attempt: start.Data.AttemptID, subject: f.issue.WorkItemID, lease: string(lease.ID), failure: test.failure}
			}}
			defer func() { f.service.config.TenantRepository = original }()
			credential, status, err := f.service.authenticateTenantAPIHash(t.Context(), f.project.OrganizationID, apikey.HashToken(f.runner.redemption.Credential), "", "")
			if err != nil || status != http.StatusOK {
				t.Fatalf("authenticate claim runner status=%d error=%v", status, err)
			}
			scope := hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID, Credential: credential}
			if !test.wantHealthy {
				err := f.service.config.TenantRepository.ReadTenant(t.Context(), scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
					_, err := f.service.nativeWorkspaceClaimAllowed(t.Context(), r, scope, tracker.NativeWorkItemID(badItem), f.service.config.Clock())
					return err
				})
				if !errors.Is(err, test.failure) {
					t.Fatalf("workspace failure became a candidate refusal: %v want %v", err, test.failure)
				}
				return
			}
			request := tracker.NativeClaim{PolicyID: f.policy, MachineID: f.runner.binding.MachineID, SessionID: hubapi.NewID("lane"), TTLSeconds: 600, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeWorkspaceCapability}, LabelInclude: []string{workspaceItemLabel}}
			preview := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims/preview", f.runner.redemption.Credential, tracker.NativeCapacityPreview{NativeClaim: request, Limit: 100})
			requireNativeStatus(t, preview, http.StatusOK)
			var page tracker.NativeCapacityPage
			decodeHubResponse(t, preview, &page)
			if len(page.Items) != 1 || page.Items[0].WorkItemID != tracker.NativeWorkItemID(goodItem) {
				t.Fatalf("one missing workspace source blocked preview: %+v", page)
			}
			response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", f.runner.redemption.Credential, request)
			requireNativeStatus(t, response, http.StatusOK)
			var claimed tracker.NativeLease
			decodeHubResponse(t, response, &claimed)
			if claimed.WorkItemID != tracker.NativeWorkItemID(goodItem) {
				t.Fatalf("workspace lane claimed=%s want=%s", claimed.WorkItemID, goodItem)
			}
			if err := original.ReadTenant(t.Context(), scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
				if cursor, err := r.SelectionCursor(t.Context(), f.runner.binding.RunnerID, scope.Project); !errors.Is(err, corestore.ErrNotFound) {
					t.Fatalf("hot-path claim wrote selection cursor: %+v err=%v", cursor, err)
				}
				row, err := r.WorkItem(t.Context(), scope.Project, tracker.NativeWorkItemID(badItem))
				if err != nil {
					return err
				}
				_, err = r.ActiveLeaseForIssue(t.Context(), row.ID)
				if !errors.Is(err, corestore.ErrNotFound) {
					t.Fatalf("unavailable workspace acquired lease: %v", err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}

}

// terminalFrameOf builds one person-originated terminal frame.
func terminalFrameOf(t *testing.T, kind, stream string, payload any) workspacesession.Frame {
	t.Helper()
	encoded, err := workspacesession.Encode(payload)
	if err != nil {
		t.Fatal(err)
	}
	return workspacesession.Frame{
		Channel: workspacesession.ChannelTerminal, Stream: stream, Type: kind, Payload: encoded,
	}
}

// terminalOutputFrame is a runner's output span, base64 as the terminal contract
// requires: a PTY's bytes are text interleaved with escape sequences, and a
// span cut at a frame boundary routinely ends inside one.
func terminalOutputFrame(t *testing.T, stream, data string) workspacesession.Frame {
	t.Helper()
	return terminalFrameOf(t, workspacesession.TypeTerminalOutput, stream, workspacesession.TerminalOutput{
		Data: base64.StdEncoding.EncodeToString([]byte(data)), Encoding: workspacesession.EncodingBase64,
	})
}

// readTerminalRecordingsForTest reads the workspace's recordings, optionally
// narrowed to one stream.
func readTerminalRecordingsForTest(t *testing.T, f *relayFixture, stream string) []terminalRecordingRecord {
	t.Helper()
	credential, _, err := f.service.authenticateTenantAPIHash(t.Context(), f.project.OrganizationID, apikey.HashToken(f.token), "", "")
	if err != nil {
		t.Fatal(err)
	}
	scope := hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID, Credential: credential}
	rows, err := f.service.readRecordings(t.Context(), scope, f.workspace, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	matched := []terminalRecordingRecord{}
	for _, row := range rows {
		if stream != "" && row.StreamID != stream {
			continue
		}
		recording, err := f.service.readRecording(t.Context(), scope, f.workspace, row.ID)
		if err != nil {
			t.Fatal(err)
		}
		matched = append(matched, recording)
	}
	return matched
}

// resumeFrame is a person's resume for one stream.
func resumeFrame(t *testing.T, channel, stream string, lastSeq int64) workspacesession.Frame {
	t.Helper()
	payload, err := workspacesession.Encode(workspacesession.ResumePayload{Stream: stream, LastSeq: lastSeq})
	if err != nil {
		t.Fatal(err)
	}
	return workspacesession.Frame{Channel: channel, Type: workspacesession.TypeResume, Payload: payload}
}

// TestWorkspaceRelayResumesATerminalWithinTheWindow is the relay protocol's resume
// applied to the one stream it was written for. A PTY survives its connection
// dropping for sixty seconds, so a person who comes back inside the window
// finds the same shell with the output they missed.
func TestWorkspaceRelayResumesATerminalWithinTheWindow(t *testing.T) {
	t.Parallel()
	f := newRelayFixture(t, withTerminal)
	runner := f.dialRunner(t)
	person := f.dialPerson(t)

	person.send(terminalOpenFrame())
	stream := runner.receive().Stream
	runner.send(terminalOutputFrame(t, stream, "before the drop"))
	if answer := person.receive(); answer.Stream != stream {
		t.Fatalf("output answered %+v", answer)
	}
	_ = person.socket.Close(websocket.StatusNormalClosure, "tab closed")
	waitFor(t, func() bool { return f.service.workspaces.relay.detachedCount(f.workspace) == 1 })

	// Inside the window the stream is parked rather than gone, and the runner
	// was never told to close it: its PTY is still there.
	f.advanceServing(t, workspacesession.ResumeWindow-time.Second)
	resumed := f.dialPerson(t)
	resumed.send(resumeFrame(t, workspacesession.ChannelTerminal, stream, 0))
	answer := resumed.receive()
	if answer.Type != workspacesession.TypeResumed || answer.Stream != stream {
		t.Fatalf("resume answered %+v, want the same stream back", answer)
	}
	// The replay is what the person missed, which for a terminal is the screen
	// they were looking at.
	replayed := resumed.receive()
	if replayed.Type != workspacesession.TypeTerminalOutput {
		t.Fatalf("replay = %+v, want the missed output", replayed)
	}
	// And the shell is still writable: an input on the resumed stream reaches
	// the same runner stream it did before.
	resumed.send(terminalFrameOf(t, workspacesession.TypeTerminalInput, stream,
		workspacesession.TerminalInput{Data: "still here\n"}))
	forwarded := runner.receive()
	if forwarded.Type != workspacesession.TypeTerminalInput || forwarded.Stream != stream {
		t.Fatalf("input after a resume forwarded as %+v", forwarded)
	}
}

// TestWorkspaceRelayLosesATerminalAfterTheWindow is the other half: past sixty
// seconds the stream is swept, the runner is told to close it, and a resume is
// refused. That close is what kills the PTY on the runner.
func TestWorkspaceRelayLosesATerminalAfterTheWindow(t *testing.T) {
	t.Parallel()
	f := newRelayFixture(t, withTerminal)
	runner := f.dialRunner(t)
	person := f.dialPerson(t)

	person.send(terminalOpenFrame())
	stream := runner.receive().Stream
	_ = person.socket.Close(websocket.StatusNormalClosure, "tab closed")
	waitFor(t, func() bool { return f.service.workspaces.relay.detachedCount(f.workspace) == 1 })

	f.advanceServing(t, workspacesession.ResumeWindow+time.Second)
	f.service.workspaces.relay.sweep(t.Context(), f.at())

	closed := runner.receive()
	if closed.Type != workspacesession.TypeClose || closed.Stream != stream {
		t.Fatalf("the sweep told the runner %+v, want a close on %q", closed, stream)
	}
	resumed := f.dialPerson(t)
	resumed.send(resumeFrame(t, workspacesession.ChannelTerminal, stream, 0))
	if payload := errorPayload(t, resumed.receive()); payload.Code != workspacesession.CodeResumeFailed {
		t.Fatalf("a resume past the window answered %+v, want resume_failed", payload)
	}
}

func TestWorkspaceRelayTerminalRecordingTeardownCorrection(t *testing.T) {
	t.Parallel()
	f := newRelayFixture(t, withTerminal)
	runner := f.dialRunner(t)
	person := f.dialPerson(t)
	person.send(terminalOpenFrame())
	stream := runner.receive().Stream
	person.send(workspacesession.Frame{Channel: workspacesession.ChannelTerminal, Stream: stream, Type: workspacesession.TypeClose})
	person.receive()
	recordings := readTerminalRecordingsForTest(t, f, stream)
	if len(recordings) != 1 {
		t.Fatalf("recordings = %d, want 1", len(recordings))
	}
	recording := recordings[0]
	t.Run("longer second teardown corrects the recording", func(t *testing.T) {
		readUsage := func() int64 {
			t.Helper()
			var used int64
			if err := f.service.AccessRead(t.Context(), f.project.OrganizationID, func(reader tenantstore.Reader) error {
				var err error
				used, err = reader.CollaborationBytes(t.Context())
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return used
		}
		initialUsage := readUsage()
		state := &terminalStreamState{ID: hubapi.NewID("termrec"), WorkspaceID: f.workspace, OrganizationID: string(f.project.OrganizationID), ProjectID: string(f.project.ID), RelaySessionID: recording.RelaySessionID, StreamID: recording.StreamID + "-correction", PrincipalID: recording.PrincipalID, Subject: recording.Subject, Isolation: recording.Isolation, SupportReason: recording.SupportReason, StartedAt: recording.StartedAt, Cols: recording.Cols, Rows: recording.Rows, Recording: workspacesession.NewRecording(recording.Cols, recording.Rows, recording.StartedAt)}
		state.Recording.Append(workspacesession.AsciicastOutput, "first output", recording.StartedAt)
		shorter := workspacesession.NewRecording(recording.Cols, recording.Rows, recording.StartedAt)
		shorter.Append(workspacesession.AsciicastOutput, "first output", recording.StartedAt)
		f.service.workspaces.finishTerminalRecording(t.Context(), state)
		state.Recording.Append(workspacesession.AsciicastOutput, "second output", recording.StartedAt.Add(time.Microsecond))
		f.service.workspaces.finishTerminalRecording(t.Context(), state)
		corrected := readTerminalRecordingsForTest(t, f, state.StreamID)
		if len(corrected) != 1 || corrected[0].Cast != state.Recording.Cast() || corrected[0].Bytes != int64(len(state.Recording.Cast())) || !strings.Contains(corrected[0].Cast, "second output") {
			t.Fatalf("longer teardown was not retained: %+v", corrected)
		}
		beforeUsage := readUsage()
		state.Recording = shorter
		f.service.workspaces.finishTerminalRecording(t.Context(), state)
		if used := readUsage(); used != beforeUsage {
			t.Fatalf("discarded recording charged bytes: got=%d want=%d", used, beforeUsage)
		}
		again := readTerminalRecordingsForTest(t, f, state.StreamID)
		if !reflect.DeepEqual(again, corrected) {
			t.Fatalf("shorter teardown replaced complete recording: got=%+v want=%+v", again, corrected)
		}
		if err := f.service.AccessRead(t.Context(), f.project.OrganizationID, func(reader tenantstore.Reader) error {
			row, err := reader.(postgres.RelayActionReader).TerminalRecording(t.Context(), f.project.ID, state.ID)
			if err != nil {
				return err
			}
			used, err := reader.CollaborationBytes(t.Context())
			if err != nil {
				return err
			}
			if row.CastBytes <= 0 || used != initialUsage+row.CastBytes {
				t.Fatalf("accepted recording charge=%d want=%d", used, initialUsage+row.CastBytes)
			}
			var count int
			if err := usagePostgresAdmin(t, f.service).QueryRowContext(t.Context(), "SELECT count(*) FROM archive_object_owners WHERE organization_id=$1 AND owner_kind='workspace-terminal-recording' AND owner_id=$2", f.project.OrganizationID, actionstore.ArchiveOwnerID(f.project.ID, state.ID)).Scan(&count); err != nil {
				return err
			}
			if count != 1 {
				t.Fatalf("corrective recording retained stale archive owners=%d want1", count)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

// withTerminal is the fixture option that reports and binds the terminal
// surface as well, and turns workspaces.terminal.enabled on. The terminal is
// the only channel that opens a stream per request (one PTY per open,
// the relay protocol), so it is the only one that can reach the per-connection limit.
func withTerminal(fixture *relayFixture) { fixture.terminal = true }

func withGit(fixture *relayFixture) { fixture.git = true }

// record reads the workspace row the relay fences against, for the checks that
// are tested against the database rather than over a socket.
func (f *relayFixture) record(t *testing.T) workspaceRecord {
	t.Helper()
	var row postgres.WorkspaceSession
	if err := f.service.AccessRead(t.Context(), f.project.OrganizationID, func(reader tenantstore.Reader) error {
		var err error
		row, err = reader.(postgres.WorkspaceReader).WorkspaceSession(t.Context(), f.project.ID, f.workspace)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return relayWorkspaceRecord(row)
}

// advanceServing moves the clock forward with the runner still heartbeating,
// which is what a live runner does while a person's tab is closed. Moving the
// clock alone would let the next maintenance sweep find two missed heartbeats
// and mark the workspace unreachable, closing every connection on it.
func (f *relayFixture) advanceServing(t *testing.T, d time.Duration) {
	t.Helper()
	f.advance(d)
	f.updateWorkspace(t, func(arg *postgres.WorkspaceUpdate) { arg.LastHeartbeatAt = new(f.at()) })
}

func filesListFrame(path string) workspacesession.Frame {
	payload, err := workspacesession.Encode(workspacesession.FilesRequest{Path: path})
	if err != nil {
		panic(err)
	}
	return workspacesession.Frame{Channel: workspacesession.ChannelFiles, Type: workspacesession.TypeFilesList, Payload: payload}
}

// terminalOpenFrame is a person's `open` on the terminal channel. The relay protocol
// gives every open its own PTY, so each one is a stream of its own.
func terminalOpenFrame() workspacesession.Frame {
	payload, err := workspacesession.Encode(map[string]any{"cols": 80, "rows": 24})
	if err != nil {
		panic(err)
	}
	return workspacesession.Frame{Channel: workspacesession.ChannelTerminal, Type: workspacesession.TypeOpen, Payload: payload}
}

// gitFrame is a person's request on the git channel. All three requests share
// one payload shape, so one helper serves status, commit and push.
func gitFrame(requestType, message string) workspacesession.Frame {
	payload, err := workspacesession.Encode(workspacesession.GitRequest{Message: message})
	if err != nil {
		panic(err)
	}
	return workspacesession.Frame{Channel: workspacesession.ChannelGit, Type: requestType, Payload: payload}
}

func TestWorkspaceRelayAcknowledgementReleasesTheReplayBuffer(t *testing.T) {
	t.Parallel()
	f := newRelayFixture(t)
	runner := f.dialRunner(t)
	person := f.dialPerson(t)
	person.send(filesListFrame(""))
	forwarded := runner.receive()

	payload, err := workspacesession.Encode(workspacesession.FilesListed{Path: ""})
	if err != nil {
		t.Fatal(err)
	}
	runner.send(workspacesession.Frame{Channel: workspacesession.ChannelFiles, Stream: forwarded.Stream, Type: workspacesession.TypeFilesListed, Payload: payload})
	answer := person.receive()

	before := f.service.workspaces.relay.memoryUsed()
	if before == 0 {
		t.Fatal("an unacknowledged frame must be buffered for replay")
	}
	ack, err := workspacesession.Encode(workspacesession.AckPayload{Through: answer.Seq})
	if err != nil {
		t.Fatal(err)
	}
	person.send(workspacesession.Frame{Channel: workspacesession.ChannelFiles, Stream: forwarded.Stream, Type: workspacesession.TypeAck, Payload: ack})
	// The ack is processed on the hub's read loop, so the release is observed
	// rather than assumed: a poll here is the only honest way to wait for
	// another goroutine's effect.
	waitFor(t, func() bool { return f.service.workspaces.relay.memoryUsed() < before })
}

func TestWorkspaceRelayResumesAStreamWithinTheWindow(t *testing.T) {
	t.Parallel()
	f := newRelayFixture(t)
	runner := f.dialRunner(t)
	person := f.dialPerson(t)
	person.send(filesListFrame(""))
	forwarded := runner.receive()

	// The runner answers while the person is away, so the frame is buffered
	// for the 60 seconds the relay protocol gives them to come back.
	_ = person.socket.Close(websocket.StatusNormalClosure, "tab closed")
	waitFor(t, func() bool { return f.service.workspaces.relay.detachedCount(f.workspace) == 1 })
	payload, err := workspacesession.Encode(workspacesession.FilesListed{Path: "internal"})
	if err != nil {
		t.Fatal(err)
	}
	runner.send(workspacesession.Frame{Channel: workspacesession.ChannelFiles, Stream: forwarded.Stream, Type: workspacesession.TypeFilesListed, Payload: payload})

	resumed := f.dialPerson(t)
	request, err := workspacesession.Encode(workspacesession.ResumePayload{Stream: forwarded.Stream, LastSeq: 0})
	if err != nil {
		t.Fatal(err)
	}
	resumed.send(workspacesession.Frame{Channel: workspacesession.ChannelFiles, Type: workspacesession.TypeResume, Payload: request})
	if answer := resumed.receive(); answer.Type != workspacesession.TypeResumed {
		t.Fatalf("resume answered %+v", answer)
	}
	replay := resumed.receive()
	if replay.Type != workspacesession.TypeFilesListed || replay.Stream != forwarded.Stream {
		t.Fatalf("replay = %+v, want the buffered answer", replay)
	}
}

func TestWorkspaceRelayRefusesAResumePastTheWindow(t *testing.T) {
	t.Parallel()
	f := newRelayFixture(t)
	runner := f.dialRunner(t)
	person := f.dialPerson(t)
	person.send(filesListFrame(""))
	forwarded := runner.receive()
	_ = person.socket.Close(websocket.StatusNormalClosure, "tab closed")
	waitFor(t, func() bool { return f.service.workspaces.relay.detachedCount(f.workspace) == 1 })

	f.advanceServing(t, workspacesession.ResumeWindow+time.Second)
	resumed := f.dialPerson(t)
	request, err := workspacesession.Encode(workspacesession.ResumePayload{Stream: forwarded.Stream, LastSeq: 0})
	if err != nil {
		t.Fatal(err)
	}
	resumed.send(workspacesession.Frame{Channel: workspacesession.ChannelFiles, Type: workspacesession.TypeResume, Payload: request})
	answer := resumed.receive()
	var payload workspacesession.ErrorPayload
	if err := json.Unmarshal(answer.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Code != workspacesession.CodeResumeFailed {
		t.Fatalf("a resume past the window answered %+v, want resume_failed", payload)
	}
}

func TestWorkspaceRelayFailsARunWhenTheWorkspaceLeaseIsLost(t *testing.T) {
	t.Parallel()
	f := newRelayFixture(t, withExec)
	runner := f.dialRunner(t)
	person := f.dialPerson(t)
	action := f.action(t, "Run tests", "go test ./...")
	run := f.queuedRun(t, action)

	person.send(execRunFrame(run, action))
	forwarded := runner.receive()
	runner.send(execOutputFrame(forwarded.Stream, workspacesession.ExecOutput{Data: "half a build\n"}))
	person.receive()

	// The lease expires, the sweep fails the workspace, and the run goes with
	// it: the process was on a worktree the hub has given up on. The reason
	// separates that from a workspace somebody closed.
	f.advance(workspacesession.LeaseTTL + time.Second)
	f.service.workspaces.sweep(t.Context())
	waitFor(t, func() bool { return f.runRow(t, run).Status == workspacesession.RunFailed })
	failed := f.runRow(t, run)
	if failed.Reason != workspacesession.RunReasonLeaseLost {
		t.Fatalf("run = %#v, want lease_lost", failed)
	}
	if failed.Output != "half a build\n" {
		t.Fatalf("run = %#v, want the output collected so far", failed)
	}
}

// seedHostedMember inserts the rows a hosted person principal is made of: the
// api_tokens principal every member has, the membership row with its role, and
// the project grant. It returns a person connection shaped like the one the
// upgrade builds for that member.
//
// The grant is "", "read" or "write", spelled rather than a boolean because an
// absent grant and a read-only grant are different refusals and a boolean
// cannot say which of the three a case means.
func (f *relayFixture) seedHostedMember(t *testing.T, name, role, grant string) *relayConnection {
	t.Helper()
	now := f.at()
	principal := "hosted_" + name
	subject := "user_" + name
	if err := f.service.accessWrite(t.Context(), f.project.OrganizationID, func(writer tenantstore.Writer) error {
		if err := writer.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: f.project.OrganizationID, ID: principal, Name: principal, Hash: apikey.HashToken(principal + string(f.project.OrganizationID)), Scope: "operator", CreatedAt: now, UpdatedAt: now, NativeOnly: true, Kind: "service", ProjectAccess: "selected"}); err != nil {
			return err
		}
		if err := writer.CreateAccessMember(t.Context(), accessstore.Member{OrganizationID: f.project.OrganizationID, UserID: subject, Email: name + "@example.test", MembershipID: "membership_" + name, Role: role, Active: true, PrincipalID: principal, CreatedAt: now, UpdatedAt: now}); err != nil {
			return err
		}
		if grant != "" {
			return writer.SetAccessProjectGrant(t.Context(), accessstore.ProjectGrant{OrganizationID: f.project.OrganizationID, UserID: subject, ProjectID: f.project.ID, CanWrite: grant == "write"})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return &relayConnection{
		ID: "relayconn_" + name, WorkspaceID: f.workspace, PrincipalID: principal,
		Subject: subject, SessionHash: "session_hash_" + name,
	}
}

// The `write` half of the relay protocol's authority list, which a git commit or push
// and an exec run need.
//
// It is driven through refuseRelayWrite against the fixture's own database rather
// than over a socket, and the reason is the fixture's person: an operator
// token, which the check permits by design because its authority is the token
// the middleware already proved on the upgrade. Reaching the hosted branch
// over a socket would mean a second hub configured as a hosted tenant -- its
// own identity provider, its own project insert, its own runner enrollment and
// its own cookie-authenticated ticket mint -- built to assert one SQL
// predicate. The predicate is what the rule is, so it is asserted directly and
// the socket path is covered by the refusals above.
func TestWorkspaceRelayGitWriteAuthority(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Microsecond)
	service := newClockedPostgresNativeService(t, Config{Clock: func() time.Time { return now }})
	first := newNativeFixture(t, service, "", "First write grant project")
	second := newNativeFixture(t, service, first.project.OrganizationID+"_second", "Second write grant project")
	relay := &workspaceService{server: service, logger: service.config.Logger}
	for _, test := range []struct {
		name         string
		role         string
		grant        string
		manageRunner bool
		token        bool
		readOnly     bool
		inactive     bool
		exec         bool
		frameType    string
		want         string
	}{
		{name: "member with write", role: "member", grant: "write", frameType: workspacesession.TypeGitCommit},
		{name: "inactive member with write", role: "member", grant: "write", inactive: true, frameType: workspacesession.TypeGitCommit, want: workspacesession.CodeForbidden},
		{name: "exec run with write and runner grant", role: "member", grant: "write", manageRunner: true, exec: true},
		{name: "exec run with write without runner grant", role: "member", grant: "write", exec: true, want: workspacesession.CodeForbidden},
		{name: "exec run with read only", role: "member", grant: "read", exec: true, want: workspacesession.CodeForbidden},
		{name: "exec run by a viewer", role: "viewer", grant: "write", manageRunner: true, exec: true, want: workspacesession.CodeForbidden},
		{name: "push with write", role: "member", grant: "write", frameType: workspacesession.TypeGitPush},
		{
			// Read on the project is enough for any stream, so the status the
			// header draws from is answered.
			name: "status with read only", role: "member", grant: "read", frameType: workspacesession.TypeGitStatus,
		},
		{
			name: "commit with read only", role: "member", grant: "read",
			frameType: workspacesession.TypeGitCommit, want: workspacesession.CodeForbidden,
		},
		{
			// requireHostedProject refuses a write to a viewer however
			// generous the grant row is, so a role demotion must not be
			// survivable by holding an old can_write row.
			name: "viewer with write", role: "viewer", grant: "write",
			frameType: workspacesession.TypeGitCommit, want: workspacesession.CodeForbidden,
		},
		{
			name: "member with no grant", role: "member",
			frameType: workspacesession.TypeGitCommit, want: workspacesession.CodeForbidden,
		},
		{
			// The token principal's bypass. It is not a hole: an operator
			// token proved the same write scope at the upgrade, and it has no
			// membership row this check could read.
			name: "operator token", token: true, frameType: workspacesession.TypeGitCommit,
		},
		{
			// Read-only is answered before the grant is read at all: the
			// workspace refuses the write whoever is asking.
			name: "owner on a read-only workspace", role: "owner", grant: "write", readOnly: true,
			frameType: workspacesession.TypeGitCommit, want: workspacesession.CodeReadOnly,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, f := range []nativeFixture{first, second} {
				record := workspaceRecord{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, ReadOnly: test.readOnly}
				connection := &relayConnection{ID: "relayconn_token"}
				if !test.token {
					subject := "user_" + strings.ReplaceAll(test.name, " ", "-")
					principal := "principal_" + subject
					if err := service.accessWrite(t.Context(), record.OrganizationID, func(w tenantstore.Writer) error {
						if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: record.OrganizationID, ID: principal, Name: principal, Hash: apikey.HashToken(string(record.OrganizationID) + principal), Scope: "operator", NativeOnly: true, Kind: "personal", ProjectAccess: "selected", CreatedAt: now, UpdatedAt: now}); err != nil {
							return err
						}
						if err := w.CreateAccessMember(t.Context(), accessstore.Member{OrganizationID: record.OrganizationID, UserID: subject, Email: subject + "@example.test", MembershipID: "membership_" + subject, Role: test.role, Active: !test.inactive, PrincipalID: principal, CreatedAt: now, UpdatedAt: now}); err != nil {
							return err
						}
						if test.grant != "" {
							return w.SetAccessProjectGrant(t.Context(), accessstore.ProjectGrant{OrganizationID: record.OrganizationID, UserID: subject, ProjectID: record.ProjectID, CanWrite: test.grant == "write", ManageRunner: test.manageRunner})
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					connection = &relayConnection{ID: "relayconn_" + subject, Subject: subject, SessionHash: "session_hash_" + subject, HostedRole: test.role}
				}
				frame := gitFrame(test.frameType, "Commit from the authority table")
				if test.exec {
					frame = execRunFrame(hubapi.NewID("actionrun"), workspacesession.Action{ID: hubapi.NewID("action"), Command: "make test"})
				}
				if code := relay.refuseRelayWrite(t.Context(), record, connection, frame); code != test.want {
					t.Fatalf("refuseRelayWrite = %q, want %q", code, test.want)
				}
			}
		})
	}
}

// A frame on another channel is never the git channel's business, whatever its
// type happens to be called. "commit" is a plausible name on a channel that
// has not been written yet, and reading the type without the channel would
// refuse it on a rule that does not apply to it.
func TestWorkspaceRelayGitWriteCheckIgnoresOtherChannels(t *testing.T) {
	t.Parallel()
	f := newRelayFixture(t, withGit)
	f.markReadOnly(t)
	record := f.record(t)
	connection := f.seedHostedMember(t, "other-channel", "member", "read")
	for _, channel := range []string{workspacesession.ChannelFiles, workspacesession.ChannelDiff, workspacesession.ChannelPreview} {
		frame := workspacesession.Frame{Channel: channel, Type: workspacesession.TypeGitCommit}
		if code := f.service.workspaces.refuseRelayWrite(t.Context(), record, connection, frame); code != "" {
			t.Fatalf("the %s channel was refused with %q", channel, code)
		}
	}
}

// The author stamped onto every person-originated frame, which is who a commit
// is made as.
func TestRelayActorStampsTheAuthor(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
	service := newClockedPostgresNativeService(t, Config{Clock: func() time.Time { return now }})
	organizations := []tracker.OrganizationID{tracker.OrganizationID(service.localOrganization), tracker.OrganizationID(service.localOrganization + "_second")}
	for index, organization := range organizations {
		email := "ada.lovelace@example.test"
		if index == 1 {
			email = "other.member@example.test"
		}
		if err := service.accessWrite(t.Context(), organization, func(w tenantstore.Writer) error {
			members := []struct {
				name, subject, email string
				active               bool
			}{
				{name: "ada.lovelace", subject: "user_ada.lovelace", email: email, active: true},
				{name: "inactive", subject: "user_inactive", email: "active.member@example.test", active: index == 1},
				{name: "operator", subject: "operator-relay", email: "named.member@example.test", active: true},
			}
			if index == 1 {
				members = append(members, struct {
					name, subject, email string
					active               bool
				}{name: "support", subject: "support@example.test", email: "support.member@example.test", active: true})
			}
			for _, member := range members {
				principal := "hosted_" + member.name
				if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: organization, ID: principal, Name: principal, Hash: apikey.HashToken(string(organization) + "_" + principal), Fingerprint: principal, Scope: "operator", NativeOnly: true, CreatedAt: now, UpdatedAt: now, ProjectAccess: "selected", Kind: "personal"}); err != nil {
					return err
				}
				if err := w.CreateAccessMember(t.Context(), accessstore.Member{OrganizationID: organization, UserID: member.subject, Email: member.email, MembershipID: "membership_" + member.name, Role: "member", Active: member.active, PrincipalID: principal, CreatedAt: now, UpdatedAt: now}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		name         string
		organization tracker.OrganizationID
		principal    relayPrincipal
		wantName     string
		wantEmail    string
	}{
		{
			name: "hosted member", organization: organizations[0],
			principal: relayPrincipal{
				credential:  hubapi.APICredential{Hosted: &auth.HostedIdentity{Subject: "user_ada.lovelace"}},
				subject:     "user_ada.lovelace",
				principalID: "hosted_ada.lovelace",
			},
			wantName: "Ada Lovelace", wantEmail: "ada.lovelace@example.test",
		},
		{
			name: "same subject in second tenant", organization: organizations[1],
			principal: relayPrincipal{
				credential:  hubapi.APICredential{Hosted: &auth.HostedIdentity{Subject: "user_ada.lovelace"}},
				subject:     "user_ada.lovelace",
				principalID: "hosted_ada.lovelace",
			},
			wantName: "Other Member", wantEmail: "other.member@example.test",
		},
		{
			name: "inactive member", organization: organizations[0],
			principal: relayPrincipal{
				credential:  hubapi.APICredential{Hosted: &auth.HostedIdentity{Subject: "user_inactive"}},
				subject:     "user_inactive",
				principalID: "hosted_inactive",
			},
			wantName: "user_inactive",
		},
		{
			name: "same subject active in second tenant", organization: organizations[1],
			principal: relayPrincipal{
				credential:  hubapi.APICredential{Hosted: &auth.HostedIdentity{Subject: "user_inactive"}},
				subject:     "user_inactive",
				principalID: "hosted_inactive",
			},
			wantName: "Active Member", wantEmail: "active.member@example.test",
		},
		{
			// A support actor holds no membership row, so there is no email to
			// author with and the runner refuses the commit. That is the only
			// correct answer: attributing it to the person being stood in for
			// would put a name in the repository's history that never typed
			// it.
			name: "support actor", organization: organizations[0],
			principal: relayPrincipal{
				credential: hubapi.APICredential{Hosted: &auth.HostedIdentity{
					Subject: "user_ada.lovelace", SupportActor: "support@example.test",
				}},
				subject:       "support@example.test",
				principalID:   "hosted_ada.lovelace",
				supportReason: "customer-request",
			},
			wantName: "support@example.test",
		},
		{
			// An operator token is not a person. It names the credential so a
			// runner's log says which one acted, and authors nothing.
			name: "operator token", organization: organizations[0],
			principal: relayPrincipal{
				credential: hubapi.APICredential{Name: "operator-relay", ID: "tok_1"},
				subject:    "operator-relay", principalID: "tok_1",
			},
			wantName: "operator-relay",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			connection := &relayConnection{ID: "relayconn_actor"}
			actor := service.relayActor(t.Context(), test.organization, connection, test.principal)
			if actor.Name != test.wantName || actor.Email != test.wantEmail {
				t.Fatalf("actor = %+v, want name %q and email %q", actor, test.wantName, test.wantEmail)
			}
			if actor.PrincipalID != test.principal.principalID || actor.Subject != test.principal.subject {
				t.Fatalf("actor = %+v, want the principal's own tuple", actor)
			}
			if actor.ConnectionID != connection.ID {
				t.Fatalf("actor connection = %q, want %q", actor.ConnectionID, connection.ID)
			}
		})
	}
}

func TestWorkspaceRelayRevalidationFencesStoredAuthority(t *testing.T) {
	t.Parallel()
	base := time.Now().UTC().Truncate(time.Microsecond)
	var clock atomic.Int64
	clock.Store(base.UnixNano())
	f := newSharedRouteFixture(t, func(cfg *Config) {
		cfg.Hosted.SharedEntry = nil
		cfg.Hosted.Provider = newHostedSecurityProvider()
		cfg.Clock = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	})
	for caseIndex, test := range []struct {
		name, fault             string
		token                   bool
		localDenied, fullDenied bool
	}{
		{name: "current"},
		{name: "read-only project grant", fault: "read_grant"},
		{name: "inactive member", fault: "member", localDenied: true, fullDenied: true},
		{name: "revoked session", fault: "session", localDenied: true, fullDenied: true},
		{name: "session expiry boundary", fault: "session_expiry", localDenied: true, fullDenied: true},
		{name: "withdrawn grant", fault: "grant", localDenied: true, fullDenied: true},
		{name: "changed principal", fault: "principal", fullDenied: true},
		{name: "changed session", fault: "session_id", fullDenied: true},
		{name: "provider membership revoked", fault: "provider_member", fullDenied: true},
		{name: "provider session revoked", fault: "provider_session", fullDenied: true},
		{name: "terminal workspace", fault: "terminal", localDenied: true, fullDenied: true},
		{name: "workspace no longer bound", fault: "unbound", localDenied: true},
		{name: "released lease", fault: "lease_released", localDenied: true},
		{name: "lease expiry boundary", fault: "lease_expiry", localDenied: true},
		{name: "mismatched fence rejected by owner", fault: "fence"},
		{name: "wrong project", fault: "project", localDenied: true, fullDenied: true},
		{name: "wrong tenant", fault: "organization", localDenied: true, fullDenied: true},
		{name: "current token", token: true},
		{name: "revoked token waits for full refresh", token: true, fault: "token_revoked", fullDenied: true},
		{name: "expired token waits for full refresh", token: true, fault: "token_expiry", fullDenied: true},
		{name: "reporter owns subject", fault: "reporter_own"},
		{name: "reporter legacy subject", fault: "reporter_legacy", fullDenied: true},
		{name: "reporter other subject", fault: "reporter_other", fullDenied: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			clock.Store(base.UnixNano())
			t.Cleanup(func() { clock.Store(base.UnixNano()) })
			type fixture struct {
				server     *Service
				c          echo.Context
				scope      hubscope.NativeScope
				record     workspaceRecord
				connection *relayConnection
				workspace  postgres.WorkspaceSession
				lease      leasestore.Lease
				subject    string
				membership string
				session    string
			}
			var fixtures []fixture
			for _, organization := range []tracker.OrganizationID{"org_startup", "org_other"} {
				server := f.services[string(organization)]
				provider := server.config.Hosted.Provider.(*hostedSecurityProvider)
				suffix := fmt.Sprintf("relay_%02d", caseIndex)
				project := tracker.ProjectID("prj_" + suffix)
				workspaceID := fmt.Sprintf("ws_%032x", caseIndex+1)
				subject := "user_" + suffix
				role := "member"
				if strings.HasPrefix(test.fault, "reporter_") {
					role = "reporter"
				}
				expires := base.Add(7 * 24 * time.Hour)
				if test.fault == "session_expiry" {
					expires = base.Add(time.Hour)
				}
				identity := auth.Identity{Subject: subject, Email: suffix + "@example.test", EmailVerified: true, Hosted: &auth.HostedIdentity{Subject: subject, OrganizationID: server.config.Hosted.WorkOSOrganizationID, SessionID: "session_" + suffix, CreatedAt: base, ExpiresAt: expires}}
				membership, err := provider.CreateMembership(t.Context(), subject, identity.Hosted.OrganizationID, role)
				if err != nil {
					t.Fatal(err)
				}
				provider.mu.Lock()
				provider.sessions[identity.Hosted.SessionID] = *identity.Hosted
				provider.mu.Unlock()
				if err := server.addHostedMember(t.Context(), identity, membership); err != nil {
					t.Fatal(err)
				}
				cookie, _, err := server.hostedSessions.CreateIdentitySession(t.Context(), identity)
				if err != nil {
					t.Fatal(err)
				}
				request := httptest.NewRequest(http.MethodGet, "/relay", nil).WithContext(t.Context())
				request.AddCookie(&http.Cookie{Name: hostedCookie, Value: cookie})
				c := server.echo.NewContext(request, httptest.NewRecorder())
				principal, err := server.relayPrincipal(t.Context(), c)
				if err != nil {
					t.Fatal(err)
				}
				value := fixture{server: server, c: c, subject: subject, membership: membership.ID, session: identity.Hosted.SessionID}
				runner, machine, worker := "runner_"+suffix, "machine_"+suffix, "worker_"+suffix
				tokenID, rawToken := "token_"+suffix, "example-token-"+suffix
				if err := server.config.TenantRepository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
					if _, err := w.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: organization, ID: project, Name: suffix, Slug: strings.ReplaceAll(suffix, "_", "-"), Profile: "native"}, States: nativeFixtureStates()}); err != nil {
						return err
					}
					if err := w.SetAccessProjectGrant(t.Context(), accessstore.ProjectGrant{OrganizationID: organization, UserID: subject, ProjectID: project, CanWrite: test.fault != "read_grant"}); err != nil {
						return err
					}
					if err := w.SetAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: organization, TokenID: principal.principalID, ProjectID: project}); err != nil {
						return err
					}
					for _, credential := range []accessstore.Credential{
						{OrganizationID: organization, ID: worker, Name: worker, Hash: apikey.HashToken(worker), Scope: "worker", NativeOnly: true, Kind: "service", ProjectAccess: "selected", CreatedAt: base, UpdatedAt: base},
						{OrganizationID: organization, ID: tokenID, Name: tokenID, Hash: apikey.HashToken(rawToken), Scope: "operator", NativeOnly: true, Kind: "service", ProjectAccess: "selected", CreatedAt: base, UpdatedAt: base, ExpiresAt: new(base.Add(time.Hour))},
					} {
						if err := w.CreateAccessCredential(t.Context(), credential); err != nil {
							return err
						}
					}
					if err := w.SetAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: organization, TokenID: tokenID, ProjectID: project}); err != nil {
						return err
					}
					if err := w.CreateRunnerEnrollment(t.Context(), runnerstore.Enrollment{OrganizationID: organization, ID: "enrollment_" + suffix, RunnerID: runner, MachineID: tracker.MachineID(machine), TokenHash: apikey.HashToken("enrollment_" + suffix), Scope: "projects", ProjectIDs: []tracker.ProjectID{project}, Operations: []string{runnerauth.Read, runnerauth.Claim}, CreatedAt: base, ExpiresAt: expires, CreatedBy: principal.principalID}); err != nil {
						return err
					}
					if err := w.RedeemRunnerEnrollment(t.Context(), "enrollment_"+suffix, runner, tracker.MachineID(machine), base); err != nil {
						return err
					}
					if err := w.RegisterMachine(t.Context(), leasestore.Machine{OrganizationID: organization, ID: machine, Hostname: "example-host-" + suffix, Capacity: 2}); err != nil {
						return err
					}
					if err := w.CreateRunnerIdentity(t.Context(), runnerstore.Identity{OrganizationID: organization, RunnerID: runner, MachineID: tracker.MachineID(machine), TokenID: worker, EnrollmentID: "enrollment_" + suffix, Scope: "projects", State: "active", Revision: 1, Operations: []string{runnerauth.Read, runnerauth.Claim}, CapacityLimit: 2, ReportedCapacity: 2, ProjectIDs: []tracker.ProjectID{project}, CreatedAt: base, ExpiresAt: expires, LastHeartbeatAt: base}); err != nil {
						return err
					}
					if _, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: organization, ProjectID: project, NativeID: tracker.NativeWorkItemID("wi_subject_" + suffix), Number: 1, Title: "Example subject", ActorKind: new("human"), ActorPrincipalID: new(principal.principalID)}); err != nil {
						return err
					}
					item, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: organization, ProjectID: project, NativeID: tracker.NativeWorkItemID("wi_dispatch_" + suffix), Number: 2, Title: "Example workspace item"})
					if err != nil {
						return err
					}
					owner := w.(postgres.WorkspaceWriter)
					value.workspace, err = owner.CreateWorkspaceSession(t.Context(), postgres.WorkspaceCreate{OrganizationID: organization, ProjectID: project, ID: workspaceID, SubjectWorkItemID: "wi_subject_" + suffix, Ref: "refs/heads/example", Requires: []string{workspacesession.CapabilityFiles}, IdleTimeoutSeconds: 300, ExpiresAt: base.Add(7 * 24 * time.Hour), RequestedExpiresAt: base.Add(time.Hour), CreatedBy: principal.principalID, CreatedAt: base})
					if err != nil {
						return err
					}
					if err := owner.PutWorkspaceItem(t.Context(), claimstore.WorkspaceItem{OrganizationID: organization, ProjectID: project, WorkItemID: item.NativeID, WorkspaceID: workspaceID, CreatedAt: base}); err != nil {
						return err
					}
					value.lease, err = w.Claim(t.Context(), leasestore.Claim{IssueID: item.ID, ExpectedRevision: item.Revision, MachineID: machine, RunnerID: runner, SessionID: "runner_session_" + suffix, LeaseID: "lease_" + suffix, TTL: 48 * time.Hour})
					if err != nil {
						return err
					}
					for _, state := range []string{workspacesession.StateStarting, workspacesession.StateReady} {
						current := value.workspace
						value.workspace, err = owner.UpdateWorkspaceSession(t.Context(), postgres.WorkspaceUpdate{OrganizationID: organization, ProjectID: project, ID: workspaceID, ExpectedRevision: current.Revision, ExpectedRunnerID: current.RunnerID, ExpectedLeaseID: current.LeaseID, ExpectedFencingToken: current.FencingToken, State: state, RunnerID: runner, MachineID: machine, LeaseID: value.lease.LeaseID, FencingToken: value.lease.FencingToken, UpdatedAt: base})
						if err != nil {
							return err
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if test.token {
					credential, _, err := server.authenticateTenantAPIHash(t.Context(), organization, apikey.HashToken(rawToken), "", "")
					if err != nil {
						t.Fatal(err)
					}
					request.Header.Set(echo.HeaderAuthorization, "Bearer "+rawToken)
					c.Set("hub_api_credential", credential)
					principal, err = server.relayPrincipal(t.Context(), c)
					if err != nil {
						t.Fatal(err)
					}
				}
				value.connection = &relayConnection{ID: "connection_" + suffix, WorkspaceID: workspaceID, PrincipalID: principal.principalID, SessionID: principal.sessionID, SessionHash: principal.credential.SessionHash, Subject: subject}
				value.scope = hubscope.NativeScope{Organization: organization, Project: project, Credential: principal.credential}
				value.record = workspaceRecord{ID: workspaceID, OrganizationID: organization, ProjectID: project, SubjectWorkItemID: value.workspace.SubjectWorkItemID, LeaseID: tracker.LeaseID(value.workspace.LeaseID), FencingToken: tracker.FencingToken(value.workspace.FencingToken)}
				fixtures = append(fixtures, value)
			}
			for index := range fixtures {
				value := &fixtures[index]
				relay := &workspaceService{server: value.server}
				if err := relay.revalidatePersonLocally(t.Context(), value.record, value.connection); err != nil {
					t.Fatalf("%s current local authority=%v", value.scope.Organization, err)
				}
				if err := relay.revalidatePerson(t.Context(), value.c, value.scope, value.record, value.connection); err != nil {
					t.Fatalf("%s current full authority=%v", value.scope.Organization, err)
				}
			}
			for index := range fixtures {
				clock.Store(base.UnixNano())
				value := &fixtures[index]
				relay := &workspaceService{server: value.server}
				if err := relay.revalidatePersonLocally(t.Context(), value.record, value.connection); err != nil {
					t.Fatalf("%s unaffected local authority=%v", value.scope.Organization, err)
				}
				if err := relay.revalidatePerson(t.Context(), value.c, value.scope, value.record, value.connection); err != nil {
					t.Fatalf("%s unaffected full authority=%v", value.scope.Organization, err)
				}
				update := func(state string, fencing int64) error {
					return value.server.config.TenantRepository.WriteTenant(t.Context(), value.scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
						current := value.workspace
						updated, err := w.(postgres.WorkspaceWriter).UpdateWorkspaceSession(t.Context(), postgres.WorkspaceUpdate{OrganizationID: current.OrganizationID, ProjectID: current.ProjectID, ID: current.ID, ExpectedRevision: current.Revision, ExpectedRunnerID: current.RunnerID, ExpectedLeaseID: current.LeaseID, ExpectedFencingToken: current.FencingToken, State: state, RunnerID: current.RunnerID, MachineID: current.MachineID, LeaseID: current.LeaseID, FencingToken: fencing, UpdatedAt: base})
						if err == nil {
							value.workspace = updated
						}
						return err
					})
				}
				var err error
				switch test.fault {
				case "member", "session", "grant", "lease_released", "token_revoked", "reporter_legacy", "reporter_other":
					err = value.server.config.TenantRepository.WriteTenant(t.Context(), value.scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
						switch test.fault {
						case "member":
							member, err := w.AccessMember(t.Context(), value.subject)
							if err != nil {
								return err
							}
							member.Active = false
							return w.UpdateAccessMember(t.Context(), member)
						case "session":
							return w.RevokeAccessSession(t.Context(), value.connection.SessionHash, base)
						case "grant":
							return w.DeleteAccessProjectGrant(t.Context(), value.subject, value.scope.Project)
						case "lease_released":
							_, err := w.Release(t.Context(), leasestore.Fence{LeaseID: value.lease.LeaseID, FencingToken: value.lease.FencingToken}, "example")
							return err
						case "token_revoked":
							return w.RevokeAccessCredential(t.Context(), value.connection.PrincipalID, base)
						default:
							item, err := w.WorkItem(t.Context(), value.scope.Project, tracker.NativeWorkItemID(value.record.SubjectWorkItemID))
							if err != nil {
								return err
							}
							item.ActorPrincipalID = nil
							if test.fault == "reporter_other" {
								item.ActorPrincipalID = new("other_principal")
							}
							_, err = w.UpdateWorkItem(t.Context(), item)
							return err
						}
					})
				case "session_expiry", "token_expiry":
					clock.Store(base.Add(time.Hour).UnixNano())
				case "lease_expiry":
					clock.Store(value.lease.ExpiresAt.UnixNano())
				case "principal":
					value.connection.PrincipalID = "other_principal"
				case "session_id":
					value.connection.SessionID = "other_session"
				case "provider_member", "provider_session":
					provider := value.server.config.Hosted.Provider.(*hostedSecurityProvider)
					provider.mu.Lock()
					if test.fault == "provider_session" {
						delete(provider.sessions, value.session)
					} else {
						member := provider.members[value.membership]
						member.Status = "inactive"
						provider.members[value.membership] = member
					}
					provider.mu.Unlock()
				case "terminal":
					for _, state := range []string{workspacesession.StateClosing, workspacesession.StateClosed} {
						if err = update(state, value.workspace.FencingToken); err != nil {
							break
						}
					}
				case "unbound":
					err = update(workspacesession.StateRequested, value.workspace.FencingToken)
				case "fence":
					if err := update(workspacesession.StateReady, value.workspace.FencingToken+1); !errors.Is(err, corestore.ErrRevisionConflict) {
						t.Fatalf("mismatched fence update=%v, want revision conflict", err)
					}
				case "project":
					value.record.ProjectID = "prj_missing"
				case "organization":
					if value.record.OrganizationID == "org_startup" {
						value.record.OrganizationID = "org_other"
					} else {
						value.record.OrganizationID = "org_startup"
					}
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := relay.revalidatePersonLocally(t.Context(), value.record, value.connection); (err != nil) != test.localDenied {
					t.Fatalf("%s local error=%v, want denied=%v", value.scope.Organization, err, test.localDenied)
				}
				if err := relay.revalidatePerson(t.Context(), value.c, value.scope, value.record, value.connection); (err != nil) != test.fullDenied {
					t.Fatalf("%s full error=%v, want denied=%v", value.scope.Organization, err, test.fullDenied)
				}
				if test.fault == "" || test.fault == "terminal" || test.fault == "lease_released" {
					activity := &workspaceService{server: value.server, logger: value.server.config.Logger}
					readWorkspace := func() (postgres.WorkspaceSession, error) {
						var row postgres.WorkspaceSession
						err := value.server.AccessRead(t.Context(), value.scope.Organization, func(r tenantstore.Reader) error {
							var err error
							row, err = r.(postgres.WorkspaceReader).WorkspaceSession(t.Context(), value.scope.Project, value.record.ID)
							return err
						})
						return row, err
					}
					if test.fault == "" {
						clock.Store(base.Add(2 * time.Second).UnixNano())
						if err := value.server.accessWrite(t.Context(), value.scope.Organization, func(w tenantstore.Writer) error {
							current := value.workspace
							_, err := w.(postgres.WorkspaceWriter).UpdateWorkspaceSession(t.Context(), postgres.WorkspaceUpdate{OrganizationID: current.OrganizationID, ProjectID: current.ProjectID, ID: current.ID, ExpectedRevision: current.Revision, ExpectedRunnerID: current.RunnerID, ExpectedLeaseID: current.LeaseID, ExpectedFencingToken: current.FencingToken, State: current.State, Reason: "example-bound", RunnerID: current.RunnerID, MachineID: current.MachineID, LeaseID: current.LeaseID, FencingToken: current.FencingToken, HeadSHA: strings.Repeat("a", 40), Capabilities: []string{"files", "diff"}, Isolation: workspacesession.IsolationContainer, Worktree: "retained", MachineHostname: "example-host", WorktreePath: "/workspace/example", ReadOnly: true, OpenedAt: &base, LastActivityAt: new(base.Add(time.Second)), LastHeartbeatAt: new(base.Add(2 * time.Second)), UpdatedAt: base.Add(2 * time.Second)})
							return err
						}); err != nil {
							t.Fatal(err)
						}
					}
					before, err := readWorkspace()
					if err != nil {
						t.Fatal(err)
					}
					touchedAt := base.Add(time.Minute)
					clock.Store(touchedAt.UnixNano())
					activity.touchWorkspace(t.Context(), value.record)
					after, err := readWorkspace()
					if err != nil {
						t.Fatal(err)
					}
					want := before
					if test.fault == "" {
						want.LastActivityAt = &touchedAt
					}
					if !reflect.DeepEqual(after, want) {
						t.Fatalf("%s activity changed owner metadata or ignored terminal/lease fence: before=%+v after=%+v", value.scope.Organization, before, after)
					}
					if test.fault == "" {
						principal, err := value.server.relayPrincipal(t.Context(), value.c)
						if err != nil {
							t.Fatal(err)
						}
						if err := activity.openRelayAudit(t.Context(), value.record, value.connection, principal); err != nil {
							t.Fatal(err)
						}
						readAudit := func() (postgres.RelaySession, error) {
							var row postgres.RelaySession
							err := value.server.AccessRead(t.Context(), value.scope.Organization, func(r tenantstore.Reader) error {
								rows, err := r.(postgres.RelayActionReader).RelaySessions(t.Context(), postgres.RelaySessionsInput{OrganizationID: value.scope.Organization, ProjectID: value.scope.Project, WorkspaceID: value.record.ID, Limit: 2})
								if err != nil {
									return err
								}
								if len(rows) != 1 {
									return fmt.Errorf("relay audit count=%d, want1", len(rows))
								}
								row = rows[0]
								return nil
							})
							return row, err
						}
						row, err := readAudit()
						if err != nil || row.OrganizationID != value.scope.Organization || row.ProjectID != value.scope.Project || row.WorkspaceID != value.record.ID || row.ID != value.connection.AuditID || row.ConnectionID != value.connection.ID || row.PrincipalID != principal.principalID || row.Subject != principal.subject || row.SupportReason != principal.supportReason || len(row.Channels) != 0 || !row.OpenedAt.Equal(touchedAt) || row.ClosedAt != nil {
							t.Fatalf("scoped opened audit=%+v error=%v", row, err)
						}
						value.connection.CountIn(13)
						value.connection.CountOut(29)
						wrongConnection := &relayConnection{ID: "other_connection", AuditID: value.connection.AuditID}
						activity.closeRelayAudit(t.Context(), value.record, wrongConnection, "wrong_connection")
						foreign := value.record
						if foreign.OrganizationID == "org_startup" {
							foreign.OrganizationID = "org_other"
						} else {
							foreign.OrganizationID = "org_startup"
						}
						activity.closeRelayAudit(t.Context(), foreign, value.connection, "wrong_tenant")
						row, err = readAudit()
						if err != nil || row.ClosedAt != nil || row.BytesIn != 0 || row.BytesOut != 0 || row.CloseReason != "" {
							t.Fatalf("foreign close changed audit=%+v error=%v", row, err)
						}
						activity.closeRelayAudit(t.Context(), value.record, value.connection, "person_closed")
						row, err = readAudit()
						if err != nil || row.ClosedAt == nil || !row.ClosedAt.Equal(touchedAt) || row.BytesIn != 13 || row.BytesOut != 29 || row.CloseReason != "person_closed" {
							t.Fatalf("audit close lost exact bytes/reason/time: %+v error=%v", row, err)
						}
						value.connection.CountIn(7)
						value.connection.CountOut(11)
						clock.Store(touchedAt.Add(time.Second).UnixNano())
						activity.closeRelayAudit(t.Context(), value.record, value.connection, "later_close")
						again, err := readAudit()
						if err != nil || !reflect.DeepEqual(again, row) {
							t.Fatalf("already closed audit changed: before=%+v after=%+v error=%v", row, again, err)
						}
					}
				}
			}
		})
	}
}

// newHostedWorkspaceFixture is the hosted security fixture with workspaces and
// the terminal turned on, so a hosted member's cookie session can reach the
// workspace routes.
func newHostedWorkspaceFixture(t *testing.T) hostedSecurityFixture {
	t.Helper()
	provider := newHostedSecurityProvider()
	service := openTestService(t, Config{
		Workspace: &WorkspaceConfig{Enabled: true, Terminal: WorkspaceTerminalConfig{Enabled: true}},
		Hosted: &hostedplans.HostedConfig{
			OrganizationID:       "org_security",
			WorkOSOrganizationID: "org_provider",
			BootstrapSubject:     "user_owner",
			PublicURL:            "http://127.0.0.1:7777",
			Provider:             provider,
		},
	})
	states := []tracker.NativeState{{Name: "Todo", Dispatchable: true, Transitions: []string{"Done"}}, {Name: "Done", Terminal: true, Transitions: []string{"Todo"}}}
	project := tracker.ProjectID("prj_security")
	if err := service.accessWrite(t.Context(), tracker.OrganizationID(service.config.Hosted.OrganizationID), func(writer tenantstore.Writer) error {
		_, err := writer.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: tracker.OrganizationID(service.config.Hosted.OrganizationID), ID: project, Name: "Example workspace project", Profile: "native"}, States: states})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return hostedSecurityFixture{service: service, provider: provider, project: project, base: "/api/v2/organizations/org_security/projects/" + string(project)}
}

// A relay ticket is a read: the relay upgrade checks project read, and the
// surfaces that write are refused per frame. So a read-only member and a
// viewer can mint one and still cannot commit, push or open a terminal.
func TestWorkspaceRelayTicketNeedsOnlyRead(t *testing.T) {
	t.Parallel()
	f := newHostedWorkspaceFixture(t)
	writer := f.user(t, "writer", "member", "writer@example.test", "write", "")
	issue := f.seedIssue(t, 1)
	response := f.request(t, writer, http.MethodPost, f.base+"/workspaces", map[string]any{
		"idempotency_key": hubapi.NewID("wsk"), "work_item_id": string(issue),
	})
	requireNativeStatus(t, response, http.StatusCreated)
	var session workspacesession.Session
	decodeHubResponse(t, response, &session)
	var stored postgres.WorkspaceSession
	if err := f.service.AccessRead(t.Context(), tracker.OrganizationID(f.service.config.Hosted.OrganizationID), func(reader tenantstore.Reader) error {
		var err error
		stored, err = reader.(postgres.WorkspaceReader).WorkspaceSession(t.Context(), f.project, session.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	record := relayWorkspaceRecord(stored)
	record.Capabilities = &workspacesession.Capabilities{Files: true, Diff: true, Terminal: true, Git: true}
	tests := []struct {
		name         string
		role         string
		grant        string
		wantMint     int
		wantWriteRef string
	}{
		{name: "viewer with read", role: "viewer", grant: "read", wantMint: http.StatusCreated, wantWriteRef: workspacesession.CodeForbidden},
		{name: "member with read", role: "member", grant: "read", wantMint: http.StatusCreated, wantWriteRef: workspacesession.CodeForbidden},
		{name: "member with write", role: "member", grant: "write", wantMint: http.StatusCreated},
		{name: "member with no grant", role: "member", wantMint: http.StatusNotFound, wantWriteRef: workspacesession.CodeForbidden},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			name := strings.ReplaceAll(test.name, " ", "-")
			user := f.user(t, name, test.role, name+"@example.test", test.grant, "")
			minted := f.request(t, user, http.MethodPost, f.base+"/workspaces/"+session.ID+"/relay-tickets", nil)
			if minted.Code != test.wantMint {
				t.Fatalf("mint status = %d, want %d: %s", minted.Code, test.wantMint, minted.Body.String())
			}
			connection := &relayConnection{
				ID: "relayconn_" + name, WorkspaceID: session.ID, Subject: user.identity.Subject,
				SessionHash: "session_hash_" + name, HostedRole: test.role,
			}
			if code := f.service.workspaces.refuseRelayWrite(t.Context(), record, connection, gitFrame(workspacesession.TypeGitCommit, "commit")); code != test.wantWriteRef {
				t.Fatalf("git commit refusal = %q, want %q", code, test.wantWriteRef)
			}
			if code := f.service.workspaces.refuseRelayWrite(t.Context(), record, connection, gitFrame(workspacesession.TypeGitStatus, "")); code != "" {
				t.Fatalf("git status refusal = %q, want none", code)
			}
			if code := f.service.workspaces.refuseTerminal(t.Context(), record, connection, terminalOpenFrame()); code != workspacesession.CodeForbidden {
				t.Fatalf("terminal refusal = %q, want forbidden (no runner grant)", code)
			}
		})
	}
}

// A connection checks its workspace before the upgrade and joins the relay
// after it, and the workspace can end in between. committed() only closes the
// connections already attached, so the re-check after attaching is what tells
// a late joiner its workspace is over instead of leaving it waiting.
func TestWorkspaceRelayClosesAConnectionThatJoinedAfterTheWorkspaceEnded(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		state    string
		runner   bool
		wantCode string
	}{
		{name: "person on a closed workspace", state: workspacesession.StateClosed, wantCode: workspacesession.CodeWorkspaceClosed},
		{name: "person on a failed workspace", state: workspacesession.StateFailed, wantCode: workspacesession.CodeWorkspaceClosed},
		{name: "runner on a closed workspace", state: workspacesession.StateClosed, runner: true, wantCode: workspacesession.CodeWorkspaceClosed},
		{name: "runner on an unreachable workspace", state: workspacesession.StateUnreachable, runner: true, wantCode: workspacesession.CodeStaleExecution},
		{name: "runner on a re-requested workspace", state: workspacesession.StateRequested, runner: true, wantCode: workspacesession.CodeStaleExecution},
		{name: "person on an unreachable workspace stays", state: workspacesession.StateUnreachable},
		{name: "person on a ready workspace stays", state: workspacesession.StateReady},
		{name: "runner on a ready workspace stays", state: workspacesession.StateReady, runner: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newRelayFixture(t)
			if current := f.record(t); current.State != test.state {
				if !workspacesession.Transition(current.State, test.state) {
					f.updateWorkspace(t, func(arg *postgres.WorkspaceUpdate) { arg.State = workspacesession.StateClosing })
				}
				f.updateWorkspace(t, func(arg *postgres.WorkspaceUpdate) { arg.State = test.state })
			}
			connection := &relayConnection{
				ID: hubapi.NewID("relayconn"), WorkspaceID: f.workspace, Runner: test.runner, Scope: f.service.authInput(hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID}),
				Out: make(chan relayOutbound, relayWriteQueue), Done: make(chan struct{}),
			}
			relay := f.service.workspaces.relay
			if test.runner {
				if _, err := relay.attachRunner(connection); err != nil {
					t.Fatal(err)
				}
			} else if err := relay.attachPerson(connection); err != nil {
				t.Fatal(err)
			}
			f.service.workspaces.closeIfEndedSinceUpgrade(t.Context(), connection)
			select {
			case item := <-connection.Out:
				if test.wantCode == "" {
					t.Fatalf("a connection to a %s workspace was sent %+v", test.state, item)
				}
				if item.Final != test.wantCode {
					t.Fatalf("closed with %q, want %q", item.Final, test.wantCode)
				}
			default:
				if test.wantCode != "" {
					t.Fatalf("a connection that joined a %s workspace was left open", test.state)
				}
			}
		})
	}
}

func TestWorkspaceRelayBeginExecRunRequiresTheServingRunner(t *testing.T) {
	t.Parallel()
	t.Run("PostgreSQL runtime owner preserves claim and output", func(t *testing.T) {
		fixture := newPostgresRelayRuntimeFixture(t, false)
		for _, v := range fixture.tenants {
			command, err := fixture.server.RunDetailStore().StoreDetail(t.Context(), string(v.record.OrganizationID), []byte("printf example"))
			if err != nil {
				t.Fatal(err)
			}
			if err := fixture.server.accessWrite(t.Context(), v.record.OrganizationID, func(writer tenantstore.Writer) error {
				owner := writer.(postgres.RelayActionWriter)
				if err := owner.CreateProjectAction(t.Context(), actionstore.Record{Action: workspacesession.Action{ID: "action_relay", OrganizationID: string(v.record.OrganizationID), ProjectID: string(v.record.ProjectID), Name: "Example", CreatedBy: "fixture", Revision: 1, CreatedAt: fixture.service.now(), UpdatedAt: fixture.service.now()}, Command: command}); err != nil {
					return err
				}
				_, err := owner.CreateActionRun(t.Context(), postgres.CreateActionRunInput{OrganizationID: v.record.OrganizationID, ProjectID: v.record.ProjectID, ID: "actionrun_relay", ActionID: "action_relay", WorkspaceID: v.record.ID, CreatedBy: "fixture", CreatedAt: fixture.service.now()})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			person := &relayConnection{ID: "relayconn_" + string(v.record.OrganizationID), WorkspaceID: v.record.ID, Out: make(chan relayOutbound, relayWriteQueue), Done: make(chan struct{})}
			stream := &relayStream{ID: person.ID + ":1", Channel: workspacesession.ChannelExec, ConnectionID: person.ID}
			if _, err := fixture.service.relay.attachRunner(v.runner); err != nil {
				t.Fatal(err)
			}
			if err := fixture.service.relay.attachPerson(person); err != nil {
				t.Fatal(err)
			}
			fixture.service.relay.Room(v.record.ID).Streams[stream.ID] = stream
			frame := execRunFrame("actionrun_relay", workspacesession.Action{ID: "action_relay", Command: "printf example"})
			if code := fixture.service.startExecRun(t.Context(), person, v.runner, v.record, stream, frame); code != "" {
				t.Fatalf("start refusal=%s", code)
			}
			if code := fixture.service.startExecRun(t.Context(), person, v.runner, v.record, stream, frame); code != workspacesession.CodeAlreadyRunning {
				t.Fatalf("duplicate refusal=%s", code)
			}
			fixture.service.recordExecFrame(t.Context(), v.runner, stream, execOutputFrame(stream.ID, workspacesession.ExecOutput{Data: "example output"}))
			fixture.service.recordExecFrame(t.Context(), v.runner, stream, execExitedFrame(stream.ID, 0))
			var row postgres.ActionRun
			if err := fixture.server.AccessRead(t.Context(), v.record.OrganizationID, func(reader tenantstore.Reader) error {
				var err error
				row, err = reader.(postgres.RelayActionReader).ActionRun(t.Context(), postgres.ActionRunInput{OrganizationID: v.record.OrganizationID, ProjectID: v.record.ProjectID, ID: "actionrun_relay"})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if row.Status != "succeeded" || row.ClaimedBy != stream.ID || row.Revision != 3 || row.OutputSequence != 1 || row.OutputObjectKey == nil || row.OutputContentBytes != int64(len("example output")) {
				t.Fatalf("real runtime receipt=%+v", row)
			}
			ref := attachment.ArchiveReference{Key: *row.OutputObjectKey, SHA256: row.OutputSha256, CompressedSize: row.OutputBytes, UncompressedSize: row.OutputContentBytes, Codec: "gzip", SchemaVersion: 1, Kind: "archive", Retention: attachment.ArchiveRetention}
			stored, err := hubcontent.ReadChangeContent(fixture.server.ContentContext(t.Context()), string(v.record.OrganizationID), ref)
			if err != nil || string(stored) != "example output" {
				t.Fatalf("stored runtime output=%q error=%v", stored, err)
			}
			fixture.service.recordExecFrame(t.Context(), v.runner, stream, execExitedFrame(stream.ID, 7))
			if err := fixture.server.AccessRead(t.Context(), v.record.OrganizationID, func(reader tenantstore.Reader) error {
				got, err := reader.(postgres.RelayActionReader).ActionRun(t.Context(), postgres.ActionRunInput{OrganizationID: v.record.OrganizationID, ProjectID: v.record.ProjectID, ID: "actionrun_relay"})
				if err == nil && !reflect.DeepEqual(got, row) {
					t.Fatalf("late exit overwrote first terminal response: got=%+v want=%+v", got, row)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := fixture.server.AccessRead(t.Context(), v.record.OrganizationID, func(reader tenantstore.Reader) error {
				object, err := reader.ArchiveObjectByReference(t.Context(), ref)
				if err != nil {
					return err
				}
				var count int
				if err := fixture.admin.QueryRowContext(t.Context(), `SELECT count(*) FROM archive_object_owners WHERE organization_id=$1 AND archive_id=$2 AND owner_kind='project-action-run-output' AND owner_id=$3`, v.record.OrganizationID, object.ID, actionstore.ArchiveOwnerID(v.record.ProjectID, row.ID)).Scan(&count); err != nil {
					return err
				}
				if count != 1 {
					t.Fatalf("runtime output owner count=%d want1", count)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := fixture.server.accessWrite(t.Context(), v.record.OrganizationID, func(writer tenantstore.Writer) error {
				_, err := writer.(postgres.RelayActionWriter).CreateActionRun(t.Context(), postgres.CreateActionRunInput{OrganizationID: v.record.OrganizationID, ProjectID: v.record.ProjectID, ID: "actionrun_recovery_exit", ActionID: "action_relay", WorkspaceID: v.record.ID, CreatedBy: "fixture", CreatedAt: fixture.service.now()})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			recoveryStream := &relayStream{ID: person.ID + ":3", Channel: workspacesession.ChannelExec, ConnectionID: person.ID}
			fixture.service.relay.Room(v.record.ID).Streams[recoveryStream.ID] = recoveryStream
			if code := fixture.service.startExecRun(t.Context(), person, v.runner, v.record, recoveryStream, execRunFrame("actionrun_recovery_exit", workspacesession.Action{ID: "action_relay", Command: "printf example"})); code != "" {
				t.Fatalf("recovery-exit setup refusal=%s", code)
			}
			if err := fixture.server.accessWrite(t.Context(), v.record.OrganizationID, func(writer tenantstore.Writer) error {
				owner := writer.(postgres.WorkspaceWriter)
				row, err := owner.WorkspaceSession(t.Context(), v.record.ProjectID, v.record.ID)
				if err != nil {
					return err
				}
				_, err = owner.UpdateWorkspaceSession(t.Context(), postgres.WorkspaceUpdate{OrganizationID: row.OrganizationID, ProjectID: row.ProjectID, ID: row.ID, ExpectedRevision: row.Revision, ExpectedRunnerID: row.RunnerID, ExpectedLeaseID: row.LeaseID, ExpectedFencingToken: row.FencingToken, State: workspacesession.StateRequested, Reason: workspacesession.ReasonHubRestarted, UpdatedAt: fixture.service.now()})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			fixture.service.recordExecFrame(t.Context(), v.runner, recoveryStream, execOutputFrame(recoveryStream.ID, workspacesession.ExecOutput{Data: "retained during recovery"}))
			fixture.service.recordExecFrame(t.Context(), v.runner, recoveryStream, execExitedFrame(recoveryStream.ID, 17))
			if err := fixture.server.AccessRead(t.Context(), v.record.OrganizationID, func(reader tenantstore.Reader) error {
				got, err := reader.(postgres.RelayActionReader).ActionRun(t.Context(), postgres.ActionRunInput{OrganizationID: v.record.OrganizationID, ProjectID: v.record.ProjectID, ID: "actionrun_recovery_exit"})
				if err == nil && (got.Status != "failed" || !got.ExitCode.Valid || got.ExitCode.Int32 != 17 || got.Reason != "" || got.LeaseID != v.lease.LeaseID || got.OutputContentBytes != int64(len("retained during recovery"))) {
					t.Fatalf("cleared workspace binding lost actual exit facts=%+v", got)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := fixture.server.accessWrite(t.Context(), v.record.OrganizationID, func(writer tenantstore.Writer) error {
				owner := writer.(postgres.WorkspaceWriter)
				for _, state := range []string{workspacesession.StateStarting, workspacesession.StateReady} {
					row, err := owner.WorkspaceSession(t.Context(), v.record.ProjectID, v.record.ID)
					if err != nil {
						return err
					}
					if _, err := owner.UpdateWorkspaceSession(t.Context(), postgres.WorkspaceUpdate{OrganizationID: row.OrganizationID, ProjectID: row.ProjectID, ID: row.ID, ExpectedRevision: row.Revision, ExpectedRunnerID: row.RunnerID, ExpectedLeaseID: row.LeaseID, ExpectedFencingToken: row.FencingToken, State: state, RunnerID: v.record.RunnerID, MachineID: string(v.record.MachineID), LeaseID: string(v.record.LeaseID), FencingToken: int64(v.record.FencingToken), Capabilities: []string{"files", "exec"}, UpdatedAt: fixture.service.now()}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := fixture.server.accessWrite(t.Context(), v.record.OrganizationID, func(writer tenantstore.Writer) error {
				_, err := writer.(postgres.RelayActionWriter).CreateActionRun(t.Context(), postgres.CreateActionRunInput{OrganizationID: v.record.OrganizationID, ProjectID: v.record.ProjectID, ID: "actionrun_removed", ActionID: "action_relay", WorkspaceID: v.record.ID, CreatedBy: "fixture", CreatedAt: fixture.service.now()})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			removedStream := &relayStream{ID: person.ID + ":2", Channel: workspacesession.ChannelExec, ConnectionID: person.ID}
			fixture.service.relay.Room(v.record.ID).Streams[removedStream.ID] = removedStream
			if code := fixture.service.startExecRun(t.Context(), person, v.runner, v.record, removedStream, execRunFrame("actionrun_removed", workspacesession.Action{ID: "action_relay", Command: "printf example"})); code != "" {
				t.Fatalf("removed-run setup refusal=%s", code)
			}
			fixture.service.recordExecFrame(t.Context(), v.runner, removedStream, execOutputFrame(removedStream.ID, workspacesession.ExecOutput{Data: "retained after removal"}))
			if err := fixture.server.accessWrite(t.Context(), v.record.OrganizationID, func(writer tenantstore.Writer) error {
				return writer.RemoveRunnerIdentity(t.Context(), v.record.RunnerID, fixture.service.now())
			}); err != nil {
				t.Fatal(err)
			}
			fixture.service.recordExecFrame(t.Context(), v.runner, removedStream, execExitedFrame(removedStream.ID, 0))
			if err := fixture.server.AccessRead(t.Context(), v.record.OrganizationID, func(reader tenantstore.Reader) error {
				got, err := reader.(postgres.RelayActionReader).ActionRun(t.Context(), postgres.ActionRunInput{OrganizationID: v.record.OrganizationID, ProjectID: v.record.ProjectID, ID: "actionrun_removed"})
				if err == nil && (got.Status != "failed" || got.Reason != "stream_closed" || got.ExitCode.Valid || got.OutputContentBytes != int64(len("retained after removal"))) {
					t.Fatalf("removed runner lost failure/output=%+v", got)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}

		}
	})

	t.Run("configured tenants maintain only their bounded relay work", func(t *testing.T) {
		fixture := newPostgresRelayRuntimeFixture(t, true)
		repository := fixture.server.config.TenantRepository.(*postgres.Repository)
		hosted := *fixture.server.config.Hosted
		hosted.OrganizationID = "org_first_second"
		hosted.WorkOSOrganizationID = "provider_org_first_second"
		hosted.BootstrapSubject = "user_org_first_second"
		second := openPostgresHubTestService(t, repository, Config{Hosted: &hosted, SecretKeys: fixture.server.config.SecretKeys, RunDetails: fixture.server.config.RunDetails, Clock: fixture.server.config.Clock})
		secondService := newWorkspaceService(second, WorkspaceConfig{Enabled: true})
		t.Cleanup(func() { secondService.relay.stop(t.Context()) })
		services := []*workspaceService{fixture.service, secondService}
		for index, value := range fixture.tenants {
			if services[index].server.appOrganizationID() != string(value.record.OrganizationID) {
				t.Fatalf("configured maintenance organization=%s want=%s", services[index].server.appOrganizationID(), value.record.OrganizationID)
			}
			command, err := fixture.server.RunDetailStore().StoreDetail(t.Context(), string(value.record.OrganizationID), []byte("printf maintenance"))
			if err != nil {
				t.Fatal(err)
			}
			if err := fixture.server.accessWrite(t.Context(), value.record.OrganizationID, func(writer tenantstore.Writer) error {
				owner := writer.(postgres.RelayActionWriter)
				now := fixture.service.now()
				if err := owner.CreateProjectAction(t.Context(), actionstore.Record{Action: workspacesession.Action{ID: "action_maintenance", OrganizationID: string(value.record.OrganizationID), ProjectID: string(value.record.ProjectID), Name: "Example maintenance", CreatedBy: "fixture", Revision: 1, CreatedAt: now, UpdatedAt: now}, Command: command}); err != nil {
					return err
				}
				for number := range actionRunDispatchBatch + 1 {
					if _, err := owner.CreateActionRun(t.Context(), postgres.CreateActionRunInput{OrganizationID: value.record.OrganizationID, ProjectID: value.record.ProjectID, ID: fmt.Sprintf("actionrun_%03d", number), ActionID: "action_maintenance", WorkspaceID: value.record.ID, CreatedBy: "fixture", CreatedAt: now.Add(-2 * actionRunDispatchGrace)}); err != nil {
						return err
					}
				}
				for number := range hubmaintenance.ItemLimit + 1 {
					if _, err := owner.CreateRelayTicket(t.Context(), postgres.CreateRelayTicketInput{OrganizationID: value.record.OrganizationID, ProjectID: value.record.ProjectID, Digest: fmt.Sprintf("ticket_%03d", number), WorkspaceID: value.record.ID, SessionID: "session_example", PrincipalID: value.workerScope.Credential.ID, Subject: "example-subject", CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(-30 * time.Second)}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := services[index].relay.attachRunner(value.runner); err != nil {
				t.Fatal(err)
			}
		}
		assertCounts := func(tenant int, queued, running, failed, tickets int) {
			t.Helper()
			value := fixture.tenants[tenant]
			if err := fixture.server.AccessRead(t.Context(), value.record.OrganizationID, func(reader tenantstore.Reader) error {
				owner := reader.(postgres.RelayActionReader)
				rows, err := owner.RecentActionRuns(t.Context(), value.record.ProjectID, "action_maintenance", nil, actionRunDispatchBatch+1)
				if err != nil {
					return err
				}
				counts := map[string]int{}
				for _, row := range rows {
					counts[row.Status]++
					if row.Status == "failed" && (row.Reason != workspacesession.RunReasonWorkspaceEnd || row.FinishedAt == nil) {
						t.Fatalf("maintenance lost terminal receipt: %+v", row)
					}
				}
				if len(rows) != actionRunDispatchBatch+1 || counts["queued"] != queued || counts["running"] != running || counts["failed"] != failed {
					t.Fatalf("%s run statuses=%v want queued/running/failed=%d/%d/%d", value.record.OrganizationID, counts, queued, running, failed)
				}
				page, err := owner.RelayTicketPage(t.Context(), "", hubmaintenance.ItemLimit)
				if err != nil {
					return err
				}
				if len(page) != min(tickets, hubmaintenance.ItemLimit) {
					t.Fatalf("%s ticket page count=%d want%d", value.record.OrganizationID, len(page), min(tickets, hubmaintenance.ItemLimit))
				}
				var count int
				if err := fixture.admin.QueryRowContext(t.Context(), "SELECT count(*) FROM workspace_relay_tickets WHERE organization_id=$1 AND project_id=$2", value.record.OrganizationID, value.record.ProjectID).Scan(&count); err != nil {
					return err
				}
				if count != tickets {
					t.Fatalf("%s ticket total=%d want%d", value.record.OrganizationID, count, tickets)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		for index, service := range services {
			service.dispatchQueuedActionRuns(t.Context())
			if err := service.sweepRelayTickets(t.Context(), service.now()); err != nil {
				t.Fatal(err)
			}
			for tenant := range services {
				if tenant <= index {
					assertCounts(tenant, 1, actionRunDispatchBatch, 0, 1)
				} else {
					assertCounts(tenant, actionRunDispatchBatch+1, 0, 0, hubmaintenance.ItemLimit+1)
				}
			}
		}
		for index, value := range fixture.tenants {
			if err := fixture.server.accessWrite(t.Context(), value.record.OrganizationID, func(writer tenantstore.Writer) error {
				owner := writer.(postgres.WorkspaceWriter)
				row, err := owner.WorkspaceSession(t.Context(), value.record.ProjectID, value.record.ID)
				if err != nil {
					return err
				}
				for _, state := range []string{workspacesession.StateClosing, workspacesession.StateClosed} {
					row, err = owner.UpdateWorkspaceSession(t.Context(), postgres.WorkspaceUpdate{OrganizationID: row.OrganizationID, ProjectID: row.ProjectID, ID: row.ID, ExpectedRevision: row.Revision, ExpectedRunnerID: row.RunnerID, ExpectedLeaseID: row.LeaseID, ExpectedFencingToken: row.FencingToken, State: state, Reason: "closed", RunnerID: row.RunnerID, MachineID: row.MachineID, LeaseID: row.LeaseID, FencingToken: row.FencingToken, UpdatedAt: services[index].now()})
					if err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			services[index].sweepActionRuns(t.Context())
			if err := services[index].sweepRelayTickets(t.Context(), services[index].now()); err != nil {
				t.Fatal(err)
			}
			for tenant := range services {
				if tenant <= index {
					assertCounts(tenant, 0, 0, actionRunDispatchBatch+1, 0)
				} else {
					assertCounts(tenant, 1, actionRunDispatchBatch, 0, 1)
				}
			}
		}
	})

}

type postgresRelayRuntimeTenant struct {
	fixture     nativeFixture
	workerScope hubscope.NativeScope
	record      workspaceRecord
	runner      *relayConnection
	lease       leasestore.Lease
}

type postgresRelayRuntimeFixture struct {
	server  *Service
	admin   *sql.DB
	service *workspaceService
	clock   *atomic.Int64
	tenants []postgresRelayRuntimeTenant
}

func newPostgresRelayRuntimeFixture(t *testing.T, hosted bool) postgresRelayRuntimeFixture {
	t.Helper()
	base := time.Now().UTC().Truncate(time.Microsecond)
	clock := new(atomic.Int64)
	clock.Store(base.UnixNano())
	cfg := Config{RunDetails: &memoryRunDetails{}, Clock: func() time.Time { return time.Unix(0, clock.Load()).UTC() }}
	if hosted {
		cfg.Hosted = &hostedplans.HostedConfig{OrganizationID: "org_first", WorkOSOrganizationID: "provider_org_first", BootstrapSubject: "user_org_first", PublicURL: "http://127.0.0.1:7777", Provider: newHostedSecurityProvider()}
	}
	server := newClockedPostgresNativeService(t, cfg)
	admin := usagePostgresAdmin(t, server)
	connection := startupConnection(t, admin, "detent_runtime_v2", "")
	config, err := connection.PoolConfig()
	if err != nil {
		t.Fatal(err)
	}
	pgtransport.Configure(config)
	config.MaxConns = 3
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	repository, err := postgres.NewRepository(t.Context(), pool, postgres.PoolConfig{MaxConnections: 3, ServingConnections: 1, BackgroundConnections: 1})
	if err != nil {
		pool.Close()
		t.Fatal(err)
	}
	originalTenant, originalAccess, originalPostgres := server.config.TenantRepository, server.config.AccessRepository, server.database.postgres
	t.Cleanup(func() {
		server.config.TenantRepository, server.config.AccessRepository, server.database.postgres = originalTenant, originalAccess, originalPostgres
		if err := repository.Close(); err != nil {
			t.Error(err)
		}
	})
	server.config.TenantRepository, server.config.AccessRepository, server.database.postgres = repository, repository, repository
	service := newWorkspaceService(server, WorkspaceConfig{Enabled: true})
	originalWorkspace := server.workspaces
	server.workspaces = service
	t.Cleanup(func() { service.relay.stop(t.Context()); server.workspaces = originalWorkspace })
	result := postgresRelayRuntimeFixture{server: server, admin: admin, service: service, clock: clock}
	for index, organization := range []tracker.OrganizationID{"org_first", "org_first_second"} {
		if hosted {
			selectPostgresHubTestOrganization(server, organization)
		}
		f := newNativeFixture(t, server, organization, "Example relay")
		binding := runnerauth.NewBinding()
		runner, machine, worker := binding.RunnerID, string(binding.MachineID), "worker_relay"
		workerToken := "example-worker-" + string(organization)
		expires := base.Add(time.Hour)
		var session postgres.WorkspaceSession
		var lease leasestore.Lease
		if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
			if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: organization, ID: worker, Name: "Example runner", Hash: apikey.HashToken(workerToken), Scope: "worker", NativeOnly: true, Kind: "service", ProjectAccess: "selected", CreatedAt: base, UpdatedAt: base, ExpiresAt: &expires}); err != nil {
				return err
			}
			if err := w.SetAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: organization, TokenID: worker, ProjectID: f.project.ID}); err != nil {
				return err
			}
			if err := w.CreateRunnerEnrollment(t.Context(), runnerstore.Enrollment{OrganizationID: organization, ID: "enrollment_relay", RunnerID: runner, MachineID: tracker.MachineID(machine), TokenHash: apikey.HashToken("enrollment-" + string(organization)), Scope: "projects", ProjectIDs: []tracker.ProjectID{f.project.ID}, Operations: []string{runnerauth.Read, runnerauth.Claim}, CreatedAt: base, ExpiresAt: expires, CreatedBy: "fixture"}); err != nil {
				return err
			}
			if err := w.RedeemRunnerEnrollment(t.Context(), "enrollment_relay", runner, tracker.MachineID(machine), base); err != nil {
				return err
			}
			if err := w.RegisterMachine(t.Context(), leasestore.Machine{OrganizationID: organization, ID: machine, Hostname: "example-host", Capacity: 2}); err != nil {
				return err
			}
			if err := w.CreateRunnerIdentity(t.Context(), runnerstore.Identity{OrganizationID: organization, RunnerID: runner, MachineID: tracker.MachineID(machine), TokenID: worker, EnrollmentID: "enrollment_relay", Scope: "projects", State: "active", Revision: 1, Operations: []string{runnerauth.Read, runnerauth.Claim}, CapacityLimit: 2, ReportedCapacity: 2, ProjectIDs: []tracker.ProjectID{f.project.ID}, CreatedAt: base, ExpiresAt: expires, LastHeartbeatAt: base}); err != nil {
				return err
			}
			if _, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: organization, ProjectID: f.project.ID, NativeID: "wi_relay_subject", Number: 1, Title: "Example subject"}); err != nil {
				return err
			}
			item, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: organization, ProjectID: f.project.ID, NativeID: "wi_relay_dispatch", Number: 2, Title: "Example workspace item"})
			if err != nil {
				return err
			}
			owner := w.(postgres.WorkspaceWriter)
			session, err = owner.CreateWorkspaceSession(t.Context(), postgres.WorkspaceCreate{OrganizationID: organization, ProjectID: f.project.ID, ID: fmt.Sprintf("ws_%032x", index+1), SubjectWorkItemID: "wi_relay_subject", Ref: "refs/heads/example", Requires: []string{"files", "exec"}, IdleTimeoutSeconds: 300, ExpiresAt: expires, RequestedExpiresAt: expires, CreatedBy: "fixture", CreatedAt: base})
			if err != nil {
				return err
			}
			if err := owner.PutWorkspaceItem(t.Context(), claimstore.WorkspaceItem{OrganizationID: organization, ProjectID: f.project.ID, WorkItemID: item.NativeID, WorkspaceID: session.ID, CreatedAt: base}); err != nil {
				return err
			}
			lease, err = w.Claim(t.Context(), leasestore.Claim{IssueID: item.ID, ExpectedRevision: item.Revision, MachineID: machine, RunnerID: runner, SessionID: "session_relay", LeaseID: "lease_relay", TTL: time.Hour})
			if err != nil {
				return err
			}

			for _, state := range []string{"starting", "ready"} {
				session, err = owner.UpdateWorkspaceSession(t.Context(), postgres.WorkspaceUpdate{OrganizationID: organization, ProjectID: f.project.ID, ID: session.ID, ExpectedRevision: session.Revision, ExpectedRunnerID: session.RunnerID, ExpectedLeaseID: session.LeaseID, ExpectedFencingToken: session.FencingToken, State: state, RunnerID: runner, MachineID: machine, LeaseID: lease.LeaseID, FencingToken: lease.FencingToken, Capabilities: []string{"files", "exec"}, UpdatedAt: base})
				if err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		credential, _, err := server.authenticateTenantAPIHash(t.Context(), organization, apikey.HashToken(workerToken), "", "")
		if err != nil {
			t.Fatal(err)
		}
		scope := hubscope.NativeScope{Organization: organization, Project: f.project.ID, Credential: credential}
		record := relayWorkspaceRecord(session)
		connection := &relayConnection{ID: "relayrunner_" + string(organization), WorkspaceID: session.ID, Runner: true, Scope: server.authInput(scope), Owner: record.owner(), PrincipalID: worker, SessionID: lease.LeaseID, Out: make(chan relayOutbound, relayWriteQueue), Done: make(chan struct{})}
		result.tenants = append(result.tenants, postgresRelayRuntimeTenant{fixture: f, workerScope: scope, record: record, runner: connection, lease: lease})
	}
	if hosted {
		selectPostgresHubTestOrganization(server, "org_first")
	}
	return result
}
