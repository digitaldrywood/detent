package projectops

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

func TestActionRunHelpers(t *testing.T) {
	t.Parallel()
	if got := actionRunOutputPath(ActionRunRecord{OrganizationID: "org1", ProjectID: "prj1", ActionID: "act1", ID: "run1", OutputBytes: 0}); got != "" {
		t.Fatalf("empty output path = %q, want empty", got)
	}
	if got := actionRunOutputPath(ActionRunRecord{OrganizationID: "org1", ProjectID: "prj1", ActionID: "act1", ID: "run1", OutputBytes: 42}); got != "/api/v2/organizations/org1/projects/prj1/actions/act1/runs/run1/output" {
		t.Fatalf("output path = %q", got)
	}
	if got := ActionRunReasonFor(workspacesession.ReasonLeaseLost); got != workspacesession.RunReasonLeaseLost {
		t.Fatalf("lease lost reason = %q", got)
	}
	if got := ActionRunReasonFor("closed"); got != workspacesession.RunReasonWorkspaceEnd {
		t.Fatalf("default reason = %q", got)
	}
	if !ValidActionRunReason(workspacesession.RunReasonKilled) || ValidActionRunReason("unknown") {
		t.Fatal("ValidActionRunReason mismatch")
	}
	for _, tc := range []struct {
		from, to string
		want     bool
	}{
		{workspacesession.RunQueued, workspacesession.RunRunning, true},
		{workspacesession.RunQueued, workspacesession.RunFailed, true},
		{workspacesession.RunRunning, workspacesession.RunRunning, true},
		{workspacesession.RunRunning, workspacesession.RunSucceeded, true},
		{workspacesession.RunRunning, workspacesession.RunQueued, false},
		{workspacesession.RunSucceeded, workspacesession.RunFailed, false},
	} {
		if got := ForwardRunStatus(tc.from, tc.to); got != tc.want {
			t.Errorf("ForwardRunStatus(%q, %q) = %v, want %v", tc.from, tc.to, got, tc.want)
		}
	}
}

func TestPruneExpiredProjectDiagnosticsAndDigest(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	diag := &runnerauth.ProjectDiagnostics{
		ObservedAt: now,
		Records: []runnerauth.DiagnosticAttempt{
			{OperationPending: false, LeaseExpiresAt: now.Add(-time.Minute), Membership: []string{"durable_active"}},
			{OperationPending: true, LeaseExpiresAt: now.Add(-time.Minute), Membership: []string{"durable_active"}},
			{OperationPending: false, LeaseExpiresAt: now.Add(time.Minute), Membership: []string{"durable_active"}},
		},
	}
	if !PruneExpiredProjectDiagnostics(diag, now) {
		t.Fatal("expected expired diagnostic record to be pruned")
	}
	if len(diag.Records) != 2 {
		t.Fatalf("remaining diagnostic records = %d, want 2", len(diag.Records))
	}
	a, err := ProjectConfigurationDigest(runnerauth.ProjectConfiguration{ProjectID: "prj1", ObservedAt: now, Diagnostics: diag})
	if err != nil {
		t.Fatal(err)
	}
	b, err := ProjectConfigurationDigest(runnerauth.ProjectConfiguration{ProjectID: "prj1", ObservedAt: now.Add(time.Hour), Diagnostics: &runnerauth.ProjectDiagnostics{ObservedAt: now.Add(time.Hour), Records: diag.Records}})
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatalf("digest changed across observed_at timestamps: %q != %q", a, b)
	}
}

type stubActionAccessReader struct {
	accessstore.Reader
	member accessstore.Member
	grant  accessstore.ProjectGrant
	err    error
}

func (s stubActionAccessReader) AccessMember(context.Context, string) (accessstore.Member, error) {
	if s.err != nil {
		return accessstore.Member{}, s.err
	}
	return s.member, nil
}

func (s stubActionAccessReader) AccessProjectGrant(_ context.Context, userID string, projectID tracker.ProjectID, role string) (accessstore.ProjectGrant, error) {
	if s.err != nil {
		return accessstore.ProjectGrant{}, s.err
	}
	if accessstore.RoleGrantsProjectAccess(role) {
		return accessstore.ProjectGrant{OrganizationID: "org1", UserID: userID, ProjectID: projectID, CanWrite: true, ManageRunner: true}, nil
	}
	if s.grant.ProjectID == "" {
		return accessstore.ProjectGrant{}, corestore.ErrNotFound
	}
	return s.grant, nil
}

func TestAuthorizeActionRunner(t *testing.T) {
	t.Parallel()
	hostedScope := func(role, supportActor, supportReason string) hubscope.NativeScope {
		return hubscope.NativeScope{
			Organization: "org1",
			Project:      "prj1",
			Credential: hubapi.APICredential{
				ID:         "cred1",
				HostedRole: role,
				Hosted: &auth.HostedIdentity{
					Subject:       "user1",
					SupportActor:  supportActor,
					SupportReason: supportReason,
				},
			},
		}
	}
	for _, tc := range []struct {
		name      string
		isolation string
		scope     hubscope.NativeScope
		reader    stubActionAccessReader
		wantCode  int
	}{
		{
			name:  "non-hosted token is allowed",
			scope: hubscope.NativeScope{Organization: "org1", Project: "prj1", Credential: hubapi.APICredential{ID: "tok1"}},
		},
		{
			name:      "hosted member without manage_runner is refused",
			isolation: workspacesession.IsolationSandbox,
			scope:     hostedScope("member", "", ""),
			reader: stubActionAccessReader{
				member: accessstore.Member{UserID: "user1", Role: "member", Active: true},
				grant:  accessstore.ProjectGrant{ProjectID: "prj1", CanWrite: true, ManageRunner: false},
			},
			wantCode: http.StatusForbidden,
		},
		{
			name:      "hosted member with manage_runner is allowed at sandbox isolation",
			isolation: workspacesession.IsolationSandbox,
			scope:     hostedScope("member", "", ""),
			reader: stubActionAccessReader{
				member: accessstore.Member{UserID: "user1", Role: "member", Active: true},
				grant:  accessstore.ProjectGrant{ProjectID: "prj1", CanWrite: true, ManageRunner: true},
			},
		},
		{
			name:      "downgraded member without explicit runner grant is refused",
			isolation: workspacesession.IsolationSandbox,
			scope:     hostedScope("admin", "", ""),
			reader: stubActionAccessReader{
				member: accessstore.Member{UserID: "user1", Role: "member", Active: true},
				grant:  accessstore.ProjectGrant{ProjectID: "prj1", CanWrite: true, ManageRunner: false},
			},
			wantCode: http.StatusForbidden,
		},
		{
			name:      "user isolation refuses member even with manage_runner",
			isolation: workspacesession.IsolationUser,
			scope:     hostedScope("member", "", ""),
			reader: stubActionAccessReader{
				member: accessstore.Member{UserID: "user1", Role: "member", Active: true},
				grant:  accessstore.ProjectGrant{ProjectID: "prj1", CanWrite: true, ManageRunner: true},
			},
			wantCode: http.StatusForbidden,
		},
		{
			name:      "user isolation allows admin",
			isolation: workspacesession.IsolationUser,
			scope:     hostedScope("admin", "", ""),
			reader: stubActionAccessReader{
				member: accessstore.Member{UserID: "user1", Role: "admin", Active: true},
			},
		},
		{
			name:      "support session is refused outside container isolation",
			isolation: workspacesession.IsolationSandbox,
			scope:     hostedScope("owner", "support@example.test", "customer-request"),
			reader: stubActionAccessReader{
				member: accessstore.Member{UserID: "user1", Role: "owner", Active: true},
			},
			wantCode: http.StatusForbidden,
		},
		{
			name:      "support session is allowed at container isolation",
			isolation: workspacesession.IsolationContainer,
			scope:     hostedScope("owner", "support@example.test", "customer-request"),
			reader: stubActionAccessReader{
				member: accessstore.Member{UserID: "user1", Role: "owner", Active: true},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc := NewActions(ActionDeps{
				TerminalIsolation: func() string { return tc.isolation },
			})
			err := svc.authorizeActionRunner(t.Context(), tc.reader, tc.scope)
			if tc.wantCode == 0 {
				if err != nil {
					t.Fatalf("authorizeActionRunner() = %v, want nil", err)
				}
				return
			}
			var native *hubapi.NativeError
			if !errors.As(err, &native) || native.Status != tc.wantCode || native.Code != "forbidden" {
				t.Fatalf("authorizeActionRunner() = %v, want status %d forbidden", err, tc.wantCode)
			}
		})
	}
}
