package orchestrator

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/workpad"
)

type recordingProgressConnector struct{ implementProgressConnector }

func (c *recordingProgressConnector) CreateComment(ctx context.Context, id, body string) error {
	c.refreshed.Comments = append(c.refreshed.Comments, connector.IssueComment{Body: body})
	return c.implementProgressConnector.CreateComment(ctx, id, body)
}

func newDispatchRetentionTestOrchestrator(cfg Config, tracker connector.Connector, now time.Time) *Orchestrator {
	return &Orchestrator{
		cfg:             cfg,
		connector:       tracker,
		workflowMetrics: &autoPromoteWorkflowMetricsRecorder{},
		workAttempts:    &implementProgressAttemptStore{},
		laneLedger:      &recordingLaneLedger{},
		logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		now:             func() time.Time { return now },
	}
}

type completedStubRunner struct{}

func (completedStubRunner) Run(_ context.Context, _ runpkg.RunRequest) (runpkg.RunResult, error) {
	return runpkg.RunResult{FinalState: runpkg.FinalStateCompleted}, nil
}

func TestDispatchRetainsConfiguredModeAfterPriorSessions(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		sessions int
		infra    bool
		wantMode string
		issue    connector.Issue
		phase    string
		message  string
	}{
		{name: "third code session permitted", sessions: 2, wantMode: runpkg.RunModeImplement},
		{name: "fourth code session retains implementation", sessions: 3, wantMode: runpkg.RunModeImplement},
		{name: "fourth current clean head retains implementation", sessions: 3, wantMode: runpkg.RunModeImplement, issue: connector.Issue{PullRequest: &connector.PullRequest{Number: 42, State: "open", HeadSHA: "fourth-head", MergeableState: "clean"}}},
		{name: "infra failure leaves a session", sessions: 3, infra: true, wantMode: runpkg.RunModeImplement},
		{name: "reported question-ending sequence", sessions: 3, wantMode: runpkg.RunModeImplement, phase: "waiting", message: "waiting for a human reply on the original issue"},
		{name: "third conflicted session repairs", sessions: 2, wantMode: runpkg.RunModeImplement, issue: connector.Issue{PullRequest: &connector.PullRequest{State: "open", MergeableState: "dirty"}}},
		{name: "In Progress conflicted sessions retain merge repair", sessions: 3, wantMode: runpkg.RunModeMerge, issue: connector.Issue{State: "In Progress", PullRequest: &connector.PullRequest{State: "open", MergeableState: "dirty"}}},
		{name: "reported conflicted-session sequence", sessions: 3, wantMode: runpkg.RunModeImplement, issue: connector.Issue{PullRequest: &connector.PullRequest{State: "open", MergeableState: "dirty"}}},
		{name: "conflicted PR with human action", sessions: 3, wantMode: runpkg.RunModeImplement, issue: connector.Issue{PullRequest: &connector.PullRequest{State: "open", MergeableState: "dirty"}, WorkpadSignal: &workpad.Signal{Source: workpad.SourceStructured, Status: workpad.StatusBlocked, HumanAction: "check hardware"}}},
		{name: "reported human hardware wait sequence", sessions: 3, wantMode: runpkg.RunModeImplement, issue: connector.Issue{WorkpadSignal: &workpad.Signal{Source: workpad.SourceStructured, Status: workpad.StatusBlocked, HumanAction: "check hardware"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now().UTC()
			issue := tt.issue
			issue.ID = "stalled"
			issue.Identifier = "owner/repo#2595"
			issue.URL = "https://github.com/owner/repo/issues/2595"
			if issue.State == "" {
				issue.State = "Rework"
			}
			cfg := laneMutationTestConfig()
			attempts := &implementProgressAttemptStore{}
			selector := newDispatchRetentionTestOrchestrator(cfg, nil, now)
			selectionState := newState(cfg)
			mode := selector.dispatchMode(t.Context(), &selectionState, issue)
			metadata := marshalWorkAttemptJSON(map[string]any{completionSourceStartMetadataKey: newCompletionSourceStartRecord(issue, mode), "run_mode": mode})
			for i := range tt.sessions {
				class := ""
				if tt.infra && i == tt.sessions-1 {
					class = "service_restart"
				}
				terminal := store.WorkAttemptTerminalSuccess
				if tt.sessions >= 3 {
					terminal = store.WorkAttemptTerminalFailure
					class = "runner_error"
				}
				if issue.PullRequest != nil {
					class = "no_progress"
				}
				started := now.Add(-time.Duration(10-i) * time.Minute)
				if i == 0 {
					started = now.Add(-time.Hour)
				}
				row := store.WorkAttempt{ID: int64(100 + i), ProjectID: cfg.Project.ID, IssueID: issue.ID, Identifier: issue.Identifier, WorkerType: "agent", Lane: issue.State, AttemptNumber: i + 1, StartedAt: started, CompletedAt: now.Add(-time.Duration(9-i) * time.Minute), Status: store.WorkAttemptStatusTerminal, TerminalState: terminal, ErrorClass: class, WorkerMetadataJSON: metadata, Phase: tt.phase, StatusMessage: tt.message}
				attempts.history = append([]store.WorkAttempt{row}, attempts.history...)
			}
			tracker := &recordingProgressConnector{implementProgressConnector: implementProgressConnector{refreshed: issue, hydrated: issue}}
			orch := newDispatchRetentionTestOrchestrator(cfg, tracker, now)
			orch.workAttempts = attempts
			orch.supervisor = newTestSupervisor(t, completedStubRunner{}, cfg)
			orch.runResults = make(chan runpkg.Completion, 1)
			state := newState(cfg)
			if !orch.dispatchIssue(t.Context(), &state, issue, tt.sessions+1, now, "") {
				t.Fatal("dispatch refused")
			}
			var result runpkg.Completion
			select {
			case result = <-orch.runResults:
			case <-t.Context().Done():
				t.Fatal("runner did not complete")
			}
			if result.Request.Mode != tt.wantMode {
				t.Fatalf("mode = %s, want %s", result.Request.Mode, tt.wantMode)
			}
			if len(tracker.updates) != 0 || len(tracker.comments) != 0 {
				t.Fatalf("unexpected issue writes: updates=%+v comments=%+v", tracker.updates, tracker.comments)
			}
		})
	}
}
