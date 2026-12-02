package projectops

import (
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/runnerauth"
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
