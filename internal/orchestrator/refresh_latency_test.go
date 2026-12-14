package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/scheduler"
	"github.com/digitaldrywood/detent/internal/selector"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/workpad"
)

func BenchmarkRefreshMaintenance(b *testing.B) {
	backend := &refreshMaintenanceFixture{}
	metrics := &maintenanceStore{maintenanceBackend: backend}
	cfg := normalizeConfig(Config{Project: scheduler.ProjectCandidate{ID: "latency"}, ActiveStates: []string{"In Progress"}, TerminalStates: []string{"Done"}, Authorization: selector.Selector{Labels: selector.Labels{Include: []string{"owned"}}}, DependencyAutoUnblock: DependencyAutoUnblockConfig{Enabled: true}})
	var excluded, blocked []connector.Issue
	for i := range 100 {
		excluded = append(excluded, connector.Issue{ID: fmt.Sprintf("excluded-%d", i), Identifier: fmt.Sprintf("owner/repo#%d", i+1), State: "In Progress"})
		issue := connector.Issue{ID: fmt.Sprintf("blocked-%d", i), Identifier: fmt.Sprintf("owner/repo#%d", i+101), State: "Blocked", Labels: []string{"owned"}, BlockedBy: []connector.BlockedRef{{ID: "dependency", Identifier: "owner/repo#1000", State: "In Progress", Source: connector.BlockedRefSourceNative}}, DependencySource: connector.BlockedRefSourceNative}
		blocked = append(blocked, issue)
		_, err := backend.RecordWorkflowPhaseEvent(b.Context(), store.WorkflowPhaseEvent{ProjectID: "latency", IssueID: issue.ID, Identifier: issue.Identifier, PhaseType: store.WorkflowPhaseTypeLane, PhaseName: "Blocked", Status: "entered", StartedAt: time.Now().Add(-time.Hour)})
		if err != nil {
			b.Fatal(err)
		}
	}
	tracker := &autoPromoteTickConnector{stateIssues: blocked, resolvedIssues: append(cloneIssues(blocked), connector.Issue{ID: "dependency", Identifier: "owner/repo#1000", State: "In Progress"})}
	orch := &Orchestrator{cfg: cfg, connector: tracker, workAttempts: metrics, workflowMetrics: metrics}
	for _, phase := range []string{"authorize", "retired", "dependencies"} {
		b.Run(phase, func(b *testing.B) {
			metrics.reads, metrics.writes, metrics.readTime, metrics.writeTime = 0, 0, 0, 0
			metrics.batches = 0
			tracker.fetchComments = nil
			tracker.fetchIdentifiers = nil
			cycles := 0
			b.ReportAllocs()
			for b.Loop() {
				state := newState(cfg)
				switch phase {
				case "authorize":
					previous := tickPreviousState{pipeline: excluded}
					orch.filterAuthorizedTickIssues(b.Context(), &state, tickFetchedIssues{candidates: excluded, status: excluded}, &previous, time.Now())
				case "retired":
					orch.recoverBlockedIssues(b.Context(), &state, blocked, time.Now())
				case "dependencies":
					orch.operatorClearClosedDependencies(b.Context(), &state, blocked, time.Now())
				}
				cycles++
			}
			b.ReportMetric(float64(metrics.reads)/float64(cycles), "timeline_reads/op")
			b.ReportMetric(float64(metrics.writes)/float64(cycles), "decision_writes/op")
			b.ReportMetric(float64(metrics.batches)/float64(cycles), "batch_calls/op")
			b.ReportMetric(float64(metrics.readTime.Nanoseconds())/float64(cycles), "owner_read_ns/op")
			b.ReportMetric(float64(metrics.writeTime.Nanoseconds())/float64(cycles), "owner_write_ns/op")
			b.ReportMetric(float64(len(tracker.fetchComments))/float64(cycles), "comment_calls/op")
			b.ReportMetric(float64(len(tracker.fetchIdentifiers))/float64(cycles), "identity_calls/op")
		})
	}
}

type maintenanceBackend interface {
	store.WorkAttemptStore
	store.SchedulerDecisionBatchStore
	WorkflowMetricsRecorder
	IssueWorkflowTimeline(context.Context, store.IssueIdentity) (store.WorkflowTimeline, error)
}

type refreshMaintenanceFixture struct {
	autoPromoteWorkflowMetricsRecorder
	recordingWorkAttemptStore
}

func (s *refreshMaintenanceFixture) RecordSchedulerDecisions(_ context.Context, decisions []store.SchedulerDecision) ([]int64, error) {
	ids := make([]int64, len(decisions))
	for index, decision := range decisions {
		s.decisions = append(s.decisions, decision)
		ids[index] = int64(len(s.decisions))
	}
	return ids, nil
}

type maintenanceStore struct {
	maintenanceBackend
	batches             int
	reads, writes       int
	readTime, writeTime time.Duration
}

func (s *maintenanceStore) IssueWorkflowTimeline(ctx context.Context, id store.IssueIdentity) (store.WorkflowTimeline, error) {
	start := time.Now()
	s.reads++
	v, e := s.maintenanceBackend.IssueWorkflowTimeline(ctx, id)
	s.readTime += time.Since(start)
	return v, e
}
func (s *maintenanceStore) RecordSchedulerDecision(ctx context.Context, d store.SchedulerDecision) (int64, error) {
	start := time.Now()
	s.writes++
	v, e := s.maintenanceBackend.RecordSchedulerDecision(ctx, d)
	s.writeTime += time.Since(start)
	return v, e
}

func (s *maintenanceStore) RecordSchedulerDecisions(ctx context.Context, d []store.SchedulerDecision) ([]int64, error) {
	start := time.Now()
	s.batches++
	s.writes += len(d)
	ids, e := s.maintenanceBackend.RecordSchedulerDecisions(ctx, d)
	s.writeTime += time.Since(start)
	return ids, e
}

func TestAuthorizationBatchRetainsEveryRefusal(t *testing.T) {
	backend := &refreshMaintenanceFixture{}
	evidence := &maintenanceStore{maintenanceBackend: backend}
	cfg := normalizeConfig(Config{Project: scheduler.ProjectCandidate{ID: "latency"}, ActiveStates: []string{"In Progress"}, Authorization: selector.Selector{Labels: selector.Labels{Include: []string{"owned"}}}})
	state := newState(cfg)
	var issues []connector.Issue
	for i := range 300 {
		issues = append(issues, connector.Issue{ID: fmt.Sprintf("excluded-%d", i), State: "In Progress"})
	}
	previous := tickPreviousState{pipeline: issues}
	orch := &Orchestrator{cfg: cfg, workAttempts: evidence}
	got := orch.filterAuthorizedTickIssues(t.Context(), &state, tickFetchedIssues{candidates: issues, status: issues}, &previous, time.Now())
	if len(got.candidates) != 0 || len(got.status) != 0 || len(previous.pipeline) != 0 || evidence.batches != 1 || evidence.writes != 300 {
		t.Fatalf("authorization batch: candidates=%d status=%d retained=%d batches=%d writes=%d", len(got.candidates), len(got.status), len(previous.pipeline), evidence.batches, evidence.writes)
	}
	if len(backend.decisions) != len(issues) {
		t.Fatalf("recorded refusals=%d, want %d", len(backend.decisions), len(issues))
	}
	byIssue := make(map[string][]store.SchedulerDecision)
	for _, decision := range backend.decisions {
		if decision.ProjectID != "latency" {
			t.Fatalf("refusal project=%q, want latency", decision.ProjectID)
		}
		byIssue[decision.IssueID] = append(byIssue[decision.IssueID], decision)
	}
	for _, issue := range issues {
		rows := byIssue[issue.ID]
		if len(rows) != 1 || rows[0].Reason != dispatchSkipAuthorizationSelector || rows[0].MetadataJSON == "{}" || strings.TrimSpace(rows[0].MetadataJSON) == "" {
			t.Fatalf("lost refusal for %s: %v", issue.ID, rows)
		}
	}
}

// Hold the actual dependency provider call indefinitely. Eligible unrelated
// implementation must already have been admitted when maintenance reaches it.
func TestTickDispatchPrecedesBlockedMaintenance(t *testing.T) {
	for _, early := range []bool{false, true} {
		t.Run(fmt.Sprintf("priority_%t", early), func(t *testing.T) {
			cfg := normalizeConfig(Config{Project: scheduler.ProjectCandidate{ID: "latency"}, ActiveStates: []string{"In Progress"}, TerminalStates: []string{"Done"}, MaxConcurrentAgents: 2, DependencyAutoUnblock: DependencyAutoUnblockConfig{Enabled: true}})
			ready := connector.Issue{ID: "ready", AssignedToWorker: true, Title: "Approved implementation", Identifier: "owner/repo#1", State: "In Progress"}
			dependent := connector.Issue{ID: "dependent", AssignedToWorker: true, Title: "Unresolved implementation", Identifier: "owner/repo#2", State: "In Progress", BlockedBy: []connector.BlockedRef{{ID: "dependency", Identifier: "owner/repo#1000", State: "In Progress", Source: connector.BlockedRefSourceNative}}}
			issues := []connector.Issue{ready, dependent}
			for i := range 100 {
				issues = append(issues, connector.Issue{ID: fmt.Sprintf("blocked-%03d", i), Identifier: fmt.Sprintf("owner/repo#%d", i+100), State: "Blocked", BlockedBy: dependent.BlockedBy, DependencySource: connector.BlockedRefSourceNative})
			}
			base := &autoPromoteTickConnector{stateIssues: issues, resolvedIssues: append(cloneIssues(issues), connector.Issue{ID: "dependency", Identifier: "owner/repo#1000", State: "In Progress"})}
			state := newState(cfg)
			state.BoardIssues = cloneIssues(issues)
			state.dependencyUnblockEarly = early
			held := make(chan struct{})
			release := make(chan struct{})
			finished := make(chan struct{})
			tracker := &heldMaintenanceConnector{autoPromoteTickConnector: base, entered: held, release: release, observe: func() {
				if _, ok := state.Running[ready.ID]; !ok {
					t.Error("approved implementation was still waiting when full blocked maintenance began")
				}
				if _, ok := state.Running[dependent.ID]; ok {
					t.Error("unresolved dependent dispatched")
				}
			}, priority: early}
			runner := newWorkerHostRunner()
			orch := &Orchestrator{cfg: cfg, connector: tracker, supervisor: newTestSupervisor(t, runner, cfg), runResults: make(chan runpkg.Completion, 2)}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			orch.publishState(ctx, &state)
			orch.startTick(&state, time.Now())
			go func() {
				defer close(finished)
				defer orch.finishTick(ctx, &state)
				orch.tick(ctx, &state, time.Now())
			}()
			defer func() {
				cancel()
				select {
				case <-finished:
				case <-t.Context().Done():
					t.Error("tick did not finish after cancellation")
				}
			}()
			select {
			case <-held:
			case <-t.Context().Done():
				t.Fatal("maintenance did not reach held provider")
			}
			readCtx, cancelRead := context.WithTimeout(ctx, 5*time.Second)
			published, err := orch.State(readCtx)
			cancelRead()
			if err != nil {
				t.Fatalf("published runtime blocked behind provider: %v", err)
			}
			if _, ok := published.Running[ready.ID]; !ok {
				t.Fatal("admitted worker was not published during blocked maintenance")
			}
			if _, ok := published.Running[dependent.ID]; ok {
				t.Fatal("published an unresolved dependent as running")
			}
			request := receiveWorkerHostRunRequest(t, runner.started)
			if request.Issue.ID != ready.ID {
				t.Fatalf("dispatched %s", request.Issue.ID)
			}
			close(release)
			select {
			case <-finished:
			case <-t.Context().Done():
				t.Fatal("tick did not finish")
			}
			cancel()
			if len(base.updates) != 0 {
				t.Fatalf("unresolved cards advanced: %v", base.updates)
			}
		})
	}
}

type heldMaintenanceConnector struct {
	*autoPromoteTickConnector
	entered  chan struct{}
	release  <-chan struct{}
	observe  func()
	priority bool
	held     bool
}

func (c *heldMaintenanceConnector) FetchIssueStatesByIdentifiers(ctx context.Context, refs []string) ([]connector.Issue, error) {
	// The one pre-fetch priority recovery may look up its own issue and dependency.
	// All other blocked-card self hydration belongs to the full maintenance pass.
	if len(refs) == 1 && refs[0] != "owner/repo#1000" && !c.held {
		if c.priority {
			c.priority = false
		} else {
			c.held = true
			c.observe()
			close(c.entered)
			select {
			case <-c.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	return c.autoPromoteTickConnector.FetchIssueStatesByIdentifiers(ctx, refs)
}

// Catch admission using an active candidate when the same fresh status batch
// says Blocked, and stale project-status evidence delaying a released candidate.
func TestDispatchCandidateStatusBeforeMaintenance(t *testing.T) {
	for _, blocked := range []bool{true, false} {
		t.Run(fmt.Sprintf("blocked_%t", blocked), func(t *testing.T) {
			cfg := normalizeConfig(Config{ActiveStates: []string{"In Progress"}, TerminalStates: []string{"Done"}, MaxConcurrentAgents: 1})
			issue := dispatchTestIssue("ready", "In Progress")
			issue.AssignedToWorker = true
			status := cloneIssue(issue)
			if blocked {
				status.State = "Blocked"
				status.Metadata = map[string]string{"hub_profile": "native"}
				status.WorkpadSignal = &workpad.Signal{Source: workpad.SourceStructured, Status: workpad.StatusBlocked, HumanAction: "Approve requested scope"}
			}
			state := newState(cfg)
			state.Blocked[issue.ID] = Blocked{Issue: issue, Source: BlockedSourceProjectStatus, Reason: "blocked by project status"}
			runner := newWorkerHostRunner()
			orch := &Orchestrator{cfg: cfg, connector: &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}, supervisor: newTestSupervisor(t, runner, cfg), runResults: make(chan runpkg.Completion, 1)}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			orch.dispatchTickIssues(ctx, &state, tickFetchedIssues{candidates: []connector.Issue{issue}, status: []connector.Issue{status}, statusOK: true}, tickTransitionRefresh{blockedRefreshOK: true}, tickPreviousState{}, nil, time.Now(), nil)
			_, running := state.Running[issue.ID]
			if running == blocked {
				t.Fatalf("running=%t with current blocked status=%t; decisions=%+v", running, blocked, state.SchedulerDecisions)
			}
		})
	}
}

type zeroCapacityScheduling struct {
	*hubSchedulingSource
}

func (zeroCapacityScheduling) ProjectAtZeroCapacity(project string) bool {
	return project == "paused"
}

func TestZeroCapacityRefreshPreservesOutstandingExecution(t *testing.T) {
	for _, test := range []struct {
		name     string
		retained bool
	}{
		{name: "idle"},
		{name: "held claim", retained: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := normalizeConfig(Config{Project: scheduler.ProjectCandidate{ID: "paused"}})
			orch := &Orchestrator{cfg: cfg, connector: &autoPromoteTickConnector{}, scheduling: zeroCapacityScheduling{&hubSchedulingSource{}}, logger: slog.New(slog.DiscardHandler)}
			state := newState(cfg)
			if test.retained {
				state.Claimed["retained"] = Claimed{Issue: connector.Issue{ID: "retained"}}
			}
			now := time.Now()
			orch.tick(t.Context(), &state, now)
			if state.NextRefreshAt.IsZero() == test.retained {
				t.Fatalf("next refresh = %s, want refresh = %t", state.NextRefreshAt, test.retained)
			}
		})
	}
}
