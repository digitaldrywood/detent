package dispatch

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestSchedulerProjectRequirementsRefusalIsolationAndRecovery(t *testing.T) {
	h := newNativeChangeHub(t, true)
	h.createInProgress(t, "Work item one")
	h.createInProgress(t, "Work item two")

	var projectABlocked atomic.Bool
	projectABlocked.Store(true)

	var claimCalls atomic.Int64
	transport := fixtureClient(h.native.Transport()).requests.Load()
	fixtureClient(h.native.Transport()).requests.Store(executionRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/claims") {
			claimCalls.Add(1)
		}
		return transport.RoundTrip(req)
	}))
	t.Cleanup(func() { fixtureClient(h.native.Transport()).requests.Store(transport) })

	scheduler, err := newTestScheduler(h.native.Transport(), SchedulerConfig{
		OrganizationID: h.organization,
		NativeProjects: map[string]tracker.ProjectID{
			"project-a": h.project,
			"project-b": h.project,
		},
		Machine:           h.scheduler.machine,
		HeartbeatInterval: time.Second,
		LeaseTTL:          90 * time.Second,
		LeaseHold:         h.leaseHold,
		ProjectRequirementsBlocked: func(project string) bool {
			return project == "project-a" && projectABlocked.Load()
		},
		Problems: func() []runnerauth.Problem {
			if !projectABlocked.Load() {
				return nil
			}
			p := runnerauth.NewProblem("tool_missing")
			p.ProjectID = string(h.project)
			p.Subject = "initdb"
			p.Check = "requirements"
			p.Message = "missing required tool initdb"
			p.FixCommand = "brew install postgresql@18"
			p.ReportedAt = time.Now()
			return []runnerauth.Problem{p}
		},
	})
	if err != nil {
		t.Fatalf("newTestScheduler() error = %v", err)
	}

	issuesA, err := scheduler.FetchCandidateIssues(t.Context(), orchestrator.SchedulingRequest{
		Policy:         h.descriptor,
		ProjectID:      "project-a",
		WorkflowStates: []string{"In Progress"},
	})
	if err != nil {
		t.Fatalf("FetchCandidateIssues(project-a) error = %v", err)
	}
	if len(issuesA) != 0 {
		t.Fatalf("FetchCandidateIssues(project-a) = %d issues, want 0 while blocked", len(issuesA))
	}
	if got := claimCalls.Load(); got != 0 {
		t.Fatalf("hub claim calls while project-a blocked = %d, want 0", got)
	}

	issuesB, err := scheduler.FetchCandidateIssues(t.Context(), orchestrator.SchedulingRequest{
		Policy:         h.descriptor,
		ProjectID:      "project-b",
		WorkflowStates: []string{"In Progress"},
	})
	if err != nil {
		t.Fatalf("FetchCandidateIssues(project-b) error = %v", err)
	}
	if len(issuesB) != 1 {
		t.Fatalf("FetchCandidateIssues(project-b) = %d issues, want 1 while project-a is blocked", len(issuesB))
	}
	if err := scheduler.ReleaseClaim(t.Context(), issuesB[0].ID, "completed"); err != nil {
		t.Fatalf("ReleaseClaim(project-b) error = %v", err)
	}

	projectABlocked.Store(false)
	issuesA, err = scheduler.FetchCandidateIssues(t.Context(), orchestrator.SchedulingRequest{
		Policy:         h.descriptor,
		ProjectID:      "project-a",
		WorkflowStates: []string{"In Progress"},
	})
	if err != nil {
		t.Fatalf("FetchCandidateIssues(project-a after recovery) error = %v", err)
	}
	if len(issuesA) != 1 {
		t.Fatalf("FetchCandidateIssues(project-a after recovery) = %d issues, want 1", len(issuesA))
	}
	if err := scheduler.ReleaseClaim(t.Context(), issuesA[0].ID, "completed"); err != nil {
		t.Fatalf("ReleaseClaim(project-a) error = %v", err)
	}
}
