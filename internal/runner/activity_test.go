package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/activity"
	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner/activityprofile"
	"github.com/digitaldrywood/detent/internal/runtimeoutput"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/workflowmetrics"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestValidationToolOutputReachesUsageTelemetry(t *testing.T) {
	t.Parallel()
	output := func(item, text string) AgentUpdate {
		return AgentUpdate{Type: AgentUpdateToolOutput, ItemID: item, Delta: text}
	}
	for _, tt := range []struct {
		name, message, phase string
		updates              []AgentUpdate
	}{
		{"queued", "validation gate waiting: position=2", "waiting_validation", []AgentUpdate{output("gate", "validation gate waiting: position=2\n")}},
		{"running", "validation gate running: owner_pid=10", "validating", []AgentUpdate{output("gate", "validation gate waiting: position=2\nvalidation gate running: owner_pid=10\n")}},
		{"split marker", "validation gate waiting: position=2", "waiting_validation", []AgentUpdate{output("gate", "validation gate wai"), output("gate", "ting: position=2\n")}},
		{"independent streams", "validation gate waiting: position=2", "waiting_validation", []AgentUpdate{output("gate", "validation gate wai"), output("other", "unrelated output\n"), output("gate", "ting: position=2\n")}},
		{"finished", "validation gate finished: result=passed", "", []AgentUpdate{output("gate", "validation gate waiting: position=2\n"), output("gate", "validation gate finished: result=passed\n")}},
		{"completion payload is not output", "implementing", "", []AgentUpdate{{Type: AgentUpdateToolCompleted, ItemID: "gate", Delta: "validation gate waiting: command payload", Status: "completed"}}},
		{"unrelated output", "implementing", "", []AgentUpdate{output("other", "ordinary output that must not replace prose\n")}},
		{"quoted source", "implementing", "", []AgentUpdate{output("other", `fmt.Println("validation gate waiting: position=2")`)}},
		{"completed stream reset", "implementing", "", []AgentUpdate{output("gate", "validation gate wai"), {Type: AgentUpdateToolCompleted, ItemID: "gate", Status: "completed"}, output("gate", "ting: position=2\n")}},
		{"turn reset", "turn completed", "", []AgentUpdate{output("gate", "validation gate wai"), {Type: AgentUpdateTurnCompleted}, output("gate", "ting: position=2\n")}},
		{"large output", "validation gate running: owner_pid=10", "validating", []AgentUpdate{output("gate", "validation gate running: owner_pid=10\n"+strings.Repeat("ordinary log\n", 1000))}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			progress := newAgentRunProgress(runtimeoutput.Policy{}, "", "", 0, "", 0)
			at := time.Now()
			progress.apply(AgentUpdate{Type: AgentUpdateMessageDelta, ItemID: "prose", Delta: "implementing"}, at)
			for _, update := range tt.updates {
				progress.apply(update, at)
			}
			var usage UsageUpdate
			runner := &Runner{}
			err := runner.publishRunUpdate(t.Context(), RunRequest{Admission: &AdmissionRequest{}, OnUsageUpdate: func(update UsageUpdate) error {
				usage = update
				return nil
			}}, workspace.Info{}, workspace.Issue{}, progress, RunResult{}, at, at, 1, false, false)
			if err != nil {
				t.Fatal(err)
			}
			if usage.LastMessage != tt.message || activity.ValidationPhase(usage.LastMessage) != tt.phase {
				t.Fatalf("published message = %q, phase = %q; want %q, %q", usage.LastMessage, activity.ValidationPhase(usage.LastMessage), tt.message, tt.phase)
			}
			if activity.ValidationMessage(tt.message) != "" && usage.RecentEvents[len(usage.RecentEvents)-1].Message != tt.message {
				t.Fatalf("validation event not published: %+v", usage.RecentEvents)
			}
			if progress.finalMessage() != "implementing" {
				t.Fatalf("tool output replaced final prose: %q", progress.finalMessage())
			}
		})
	}
}

func TestPublishAgentActivityContent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		update      AgentUpdate
		wantContent string
	}{
		{
			name: "forwards full tool output",
			update: AgentUpdate{
				Type:     AgentUpdateToolOutput,
				ThreadID: "thread-1",
				TurnID:   "turn-1",
				ItemID:   "item-1",
				Tool:     "exec_command",
				Delta:    "complete command output",
			},
			wantContent: "complete command output",
		},
		{
			name: "forwards failed tool backend error",
			update: AgentUpdate{
				Type:                AgentUpdateToolCompleted,
				ThreadID:            "thread-2",
				TurnID:              "turn-2",
				ItemID:              "item-2",
				Tool:                "codex_apps/github.create_pull_request",
				Delta:               "null",
				Status:              "failed",
				BackendErrorMessage: "user rejected MCP tool call",
			},
			wantContent: "user rejected MCP tool call",
		},
		{
			name: "preserves successful tool content",
			update: AgentUpdate{
				Type:                AgentUpdateToolCompleted,
				ThreadID:            "thread-3",
				TurnID:              "turn-3",
				ItemID:              "item-3",
				Tool:                "codex_apps/github.create_pull_request",
				Delta:               `{"url":"https://github.test/acme/widgets/pull/18"}`,
				Status:              "completed",
				BackendErrorMessage: "stale backend error",
			},
			wantContent: `{"url":"https://github.test/acme/widgets/pull/18"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got AgentActivityUpdate
			req := RunRequest{OnActivityUpdate: func(update AgentActivityUpdate) error {
				got = update
				return nil
			}}
			at := time.Date(2026, 7, 10, 15, 0, 0, 0, time.UTC)
			err := publishAgentActivity(req, 1156, tt.update, at)
			if err != nil {
				t.Fatalf("publishAgentActivity() error = %v", err)
			}
			if got.DetentSessionID != 1156 || got.ProviderSessionID != tt.update.ThreadID || got.Type != tt.update.Type || got.Tool != tt.update.Tool || got.Content != tt.wantContent || got.At != at {
				t.Fatalf("activity update = %#v, want content %q", got, tt.wantContent)
			}
		})
	}
}

func TestDistinctRepeatedOutputRemainsActive(t *testing.T) {
	for _, kind := range []AgentUpdateType{AgentUpdateMessageDelta, AgentUpdateToolOutput} {
		t.Run(string(kind), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				session := sessiontimeout.Start(t.Context(), 5*time.Minute, time.Hour, nil)
				defer session.Close()
				update := AgentUpdate{Type: kind, ThreadID: "thread", TurnID: "turn", ItemID: "item", Delta: "working "}
				ObserveProviderActivity(session, update, false)
				<-time.After(4 * time.Minute)
				fresh := ObserveProviderActivity(session, update, false)
				<-time.After(2 * time.Minute)
				synctest.Wait()
				if !fresh || session.Context().Err() != nil {
					t.Fatalf("fresh=%v cause=%v", fresh, context.Cause(session.Context()))
				}
			})
		})
	}
}

func TestProviderTurnSurvivesHubObservationOutage(t *testing.T) {
	for _, tc := range []struct {
		path string
		fail error
		want error
	}{
		{path: "worker", fail: ErrHubUnavailable},
		{path: "rss", fail: ErrHubUnavailable},
		{path: "activity", fail: ErrHubUnavailable},
		{path: "usage", fail: ErrHubUnavailable},
		{path: "worker", fail: errors.Join(ErrHubUnavailable, ErrExecutionAuthorityUnavailable), want: ErrExecutionAuthorityUnavailable},
		{path: "activity", fail: errors.Join(ErrHubUnavailable, context.Canceled), want: context.Canceled},
	} {
		name := tc.path
		if tc.want != nil {
			name += "/" + tc.want.Error()
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				at := time.Now()
				failures, recovered := 0, 0
				failOnce := func() error {
					if failures == 0 {
						failures++
						return encodeSSHError(tc.fail).err()
					}
					recovered++
					return nil
				}
				session := &outageObservationStore{fakeSessionStore: &fakeSessionStore{}}
				identity := procgroup.Identity{PID: 42, GroupID: 42, StartedAt: at}
				rssPolled := make(chan struct{})
				reads := 0
				if tc.path == "worker" || tc.path == "rss" {
					session.register = func() error {
						if tc.path == "rss" && reads < 2 {
							return nil
						}
						return failOnce()
					}
				}
				r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workspace: &fakeWorkspaceBackend{}, Store: session, AgentBackend: nonVerifyingAgentBackend{}})
				if err != nil {
					t.Fatal(err)
				}
				req := RunRequest{Admission: &AdmissionRequest{}}
				if tc.path == "activity" {
					req.OnActivityUpdate = func(AgentActivityUpdate) error { return failOnce() }
				}
				if tc.path == "usage" {
					req.OnUsageUpdate = func(UsageUpdate) error { return failOnce() }
				}
				turn := AgentTurnRequest{}
				if tc.path == "rss" {
					turn.MaxRSSBytes = 512
					turn.RSSPollInterval = time.Second
					turn.processRSS = func(context.Context, procgroup.Identity) (uint64, error) {
						reads++
						if reads == 2 {
							close(rssPolled)
						}
						return 256, nil
					}
				}
				backend := observationTurn(func(ctx context.Context, update AgentUpdateHandler) (AgentTurnResult, error) {
					if err := update(AgentUpdate{Type: AgentUpdateProcessStarted, WorkerProcess: identity}); err != nil {
						return AgentTurnResult{}, err
					}
					if tc.path == "rss" {
						select {
						case <-rssPolled:
							synctest.Wait()
						case <-ctx.Done():
							return AgentTurnResult{}, context.Cause(ctx)
						}
					}
					if err := update(AgentUpdate{Type: AgentUpdateTurnCompleted, TurnID: "turn", WorkerProcess: identity}); err != nil {
						return AgentTurnResult{}, err
					}
					return AgentTurnResult{TurnID: "turn"}, ctx.Err()
				})
				got := r.runAgentTurn(t.Context(), backend, turn, req, workspace.Info{}, workspace.Issue{}, config.Agent{}, "", nil, at, 1, agentidentity.Identity{}, nil, 0, "test-model", config.AgentBackendCodex)
				if tc.want != nil {
					if !errors.Is(got.err, tc.want) || recovered != 0 {
						t.Fatalf("provider did not stop on %v: error=%v recovered=%d", tc.want, got.err, recovered)
					}
				} else if got.err != nil || got.cleanupErr != nil || got.turnResult.TurnID != "turn" || failures != 1 || recovered == 0 {
					t.Fatalf("provider did not finish through outage: turn=%q error=%v cleanup=%v failures=%d recovered=%d", got.turnResult.TurnID, got.err, got.cleanupErr, failures, recovered)
				}
			})
		})
	}
}

type outageObservationStore struct {
	*fakeSessionStore
	register func() error
}

func (s *outageObservationStore) UpdateSessionWorkerProcess(context.Context, int64, store.WorkerProcessRegistration) error {
	if s.register != nil {
		return s.register()
	}
	return nil
}

type observationTurn func(context.Context, AgentUpdateHandler) (AgentTurnResult, error)

func (run observationTurn) RunTurn(ctx context.Context, _ AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
	return run(ctx, update)
}

type activityCheckpointProbe struct {
	SessionStore
	started      chan struct{}
	release      chan struct{}
	profiles     chan store.WorkflowPhaseEvent
	checkContext func(context.Context)
}

func (p *activityCheckpointProbe) SaveWorkflowActivityProfile(ctx context.Context, id int64, event store.WorkflowPhaseEvent, profile workflowmetrics.ActivityProfile) (int64, error) {
	if id == 0 {
		close(p.started)
		<-p.release
	}
	if p.checkContext != nil {
		p.checkContext(ctx)
	}
	data, err := json.Marshal(profile)
	if err != nil {
		return 0, err
	}
	event.MetadataJSON = string(data)
	p.profiles <- event
	return 1, nil
}

// Catches checkpoints that lose the active timeline, completed categories or
// interrupted tool starts, even though the recorder's final flush succeeds.
func TestActivityRecorderAuditsActiveAndInterruptedRuns(t *testing.T) {
	for _, stage := range []string{"planning", "implementation", "rework", "validation", "merging"} {
		t.Run(stage, func(t *testing.T) {
			at := time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)
			var offset atomic.Int64
			probe := &activityCheckpointProbe{started: make(chan struct{}), release: make(chan struct{}), profiles: make(chan store.WorkflowPhaseEvent, 4)}
			close(probe.release)
			workspacePath := t.TempDir()
			issue := workspace.Issue{Identifier: "activity-head", PullRequestHeadSHA: "remote-pr-head"}
			var backend workspace.Backend
			var info workspace.Info
			var err error
			physical := stage == "implementation" || stage == "rework"
			if physical {
				backend, err = workspace.NewBackend(workspace.KindLocalGit, workspace.LocalGitOptions{ProcessSource: emptyProcessSource, Root: workspacePath, SourceRoot: initRunnerSourceRepo(t), AutoBranch: true})
			} else {
				backend, err = workspace.NewFilesystem(workspace.FilesystemOptions{Root: workspacePath})
			}
			if err != nil {
				t.Fatal(err)
			}
			info, err = backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			workspacePath = info.Path
			instructions := "Private policy\nRun go test ./internal/fixture\n"
			if err := os.WriteFile(filepath.Join(workspacePath, "AGENTS.md"), []byte(instructions), 0600); err != nil {
				t.Fatal(err)
			}
			r := &Runner{store: probe, projectID: "fixture", now: func() time.Time { return at.Add(time.Duration(offset.Load())) }, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), workspace: backend}
			recorder := r.startActivityProfile(t.Context(), RunRequest{Issue: connector.Issue{ID: "fixture-issue"}, WorkAttemptID: 42, Generation: 2}, 43, workspacePath, config.Workflow{Prompt: "Run go test ./internal/fixture"}, stage)
			<-probe.profiles // initial durable coverage boundary
			progress := &agentRunProgress{}
			heads := make([]string, 9)
			headTimes := make([]time.Time, 9)
			for i, command := range []string{"cat AGENTS.md", "go test ./internal/fixture", "go test ./internal/fixture", "git diff", "git rebase origin/develop", "gh api repos/fixture/repo/pulls/1/merge", "sleep 1"} {
				if i == 3 && physical {
					runRunnerGit(t, workspacePath, "commit", "--allow-empty", "-m", "change physical head")
				}
				if i == 5 {
					if physical {
						if err := os.Rename(filepath.Join(workspacePath, ".git"), filepath.Join(workspacePath, "hidden-git")); err != nil {
							t.Fatal(err)
						}
					} else {
						r.workspace = &fakeWorkspaceBackend{diffErr: workspace.ErrMissingWorkspace}
					}
				}
				beforeRead := time.Now()
				if i == 0 || i == 3 || i == 5 {
					r.refreshLiveDiffStats(t.Context(), r.workspaceSnapshot(), info, issue, progress)
				}
				heads[i], headTimes[i] = progress.diffStats.HeadSHA, progress.diffStatsHeadObservedAt
				if physical && (i == 0 || i == 3) {
					want := strings.TrimSpace(runRunnerGit(t, workspacePath, "rev-parse", "HEAD"))
					if heads[i] != want || headTimes[i].Before(beforeRead) || headTimes[i].After(time.Now()) {
						t.Fatalf("physical head=%q at=%v, want %q", heads[i], headTimes[i], want)
					}
				}
				if i >= 4 && (heads[i] != heads[3] || !headTimes[i].Equal(headTimes[3])) {
					t.Fatalf("cached/failed refresh changed authority: %q at %v", heads[i], headTimes[i])
				}
				item := strconv.Itoa(i)
				update := AgentUpdate{Type: AgentUpdateToolStarted, TurnID: "turn", ItemID: item, Tool: "Bash", Command: command}
				if i == 0 {
					update.Tool = "commandExecution"
					update.CWD = workspacePath
					update.NativeActions = []NativeCommandAction{{Type: "read", Name: "AGENTS.md", Path: "AGENTS.md"}}
				}
				started := update
				if stage == "validation" {
					started.NativeActions = nil // Provider metadata first arrives on completion.
				}
				observeActivity(recorder, started, at.Add(time.Duration(i*2+1)*time.Second), progress.diffStats.HeadSHA, progress.diffStatsHeadObservedAt)
				observeActivity(recorder, AgentUpdate{Type: AgentUpdateToolCompleted, TurnID: "turn", ItemID: item, Status: "completed", NativeActions: update.NativeActions, CWD: update.CWD}, at.Add(time.Duration(i*2+2)*time.Second), "", time.Time{})
			}
			observeActivity(recorder, AgentUpdate{Type: AgentUpdateToolStarted, TurnID: "turn", ItemID: "edit", Tool: "fileChange"}, at.Add(15*time.Second), progress.diffStats.HeadSHA, progress.diffStatsHeadObservedAt)
			observeActivity(recorder, AgentUpdate{Type: AgentUpdateToolCompleted, TurnID: "turn", ItemID: "edit", Status: "completed"}, at.Add(16*time.Second), "", time.Time{})
			observeActivity(recorder, AgentUpdate{Type: AgentUpdateToolStarted, TurnID: "turn", ItemID: "lost", Tool: "Bash", Command: "go test ./internal/fixture"}, at.Add(17*time.Second), progress.diffStats.HeadSHA, progress.diffStatsHeadObservedAt)
			for _, i := range []int{7, 8} {
				heads[i], headTimes[i] = progress.diffStats.HeadSHA, progress.diffStatsHeadObservedAt
			}
			if physical && (heads[0] == heads[3] || !headTimes[3].After(headTimes[0])) {
				t.Fatalf("second physical observation did not advance: %v, %v", heads, headTimes)
			}
			offset.Store(int64(20 * time.Second))
			recorder.Flush() // advance the existing checkpoint without a wall-clock sleep
			active := <-probe.profiles
			audits := workflowmetrics.ActivityAudits([]workflowmetrics.PhaseEvent{active}, at.Add(21*time.Second))
			if len(audits) != 1 || audits[0].Profile.Stage != stage || audits[0].Breakdown.ObservedSeconds != 8 || audits[0].Breakdown.UnknownSeconds != 12 || audits[0].UnobservedTailSeconds != 1 {
				t.Fatalf("active audit=%+v", audits)
			}
			for _, kind := range []string{"context_read", "implementation", "local_validation", "review", "rebase", "merge", "waiting"} {
				if audits[0].Breakdown.ByKind[kind] == 0 {
					t.Fatalf("missing %s: %+v", kind, audits[0])
				}
			}
			for i, span := range audits[0].Profile.Spans {
				if span.Head != heads[i] || !span.HeadObservedAt.Equal(headTimes[i]) || span.CausalAttribution != "unknown_provider_origin" {
					t.Fatalf("span lost physical observation: %+v, want %q at %v", span, heads[i], headTimes[i])
				}
				if physical && span.HeadAttribution != "last_observed_workspace_snapshot" {
					t.Fatalf("head attribution = %q", span.HeadAttribution)
				}
				if !physical && (span.Head != "" || !span.HeadObservedAt.IsZero() || span.HeadAttribution != "") {
					t.Fatalf("Filesystem supplied head authority: %+v", span)
				}
			}
			nativeRead := audits[0].Profile.Spans[0].Actions
			if len(nativeRead) != 1 || nativeRead[0].Repeat != 1 || nativeRead[0].SourceCoverage != "recorder_snapshot" || len(nativeRead[0].Sources) != 1 || nativeRead[0].Sources[0].Hash != activityprofile.Hash(instructions) || nativeRead[0].CausalAttribution != "unknown_provider_origin" || len(audits[0].Profile.CoverageNotes) == 0 {
				t.Fatalf("native read checkpoint=%+v", nativeRead)
			}
			if audits[0].Profile.Spans[2].Repeat != 2 || audits[0].Profile.Spans[2].Sources[1].MatchedLine != 2 || audits[0].Profile.Spans[8].PendingSeconds != 3 {
				t.Fatalf("evidence=%+v", audits[0].Profile.Spans)
			}
			observeActivity(recorder, AgentUpdate{Type: AgentUpdateTurnCompleted, TurnID: "turn", Status: "interrupted"}, at.Add(20*time.Second), "", time.Time{})
			recorder.Finish()
			final := <-probe.profiles
			audits = workflowmetrics.ActivityAudits([]workflowmetrics.PhaseEvent{final}, at.Add(time.Hour))
			if audits[0].Profile.Status != "cancelled" || audits[0].Profile.Spans[8].Outcome != "unobserved" || audits[0].UnobservedTailSeconds != 0 {
				t.Fatalf("final audit=%+v", audits[0])
			}
			if strings.Contains(final.MetadataJSON, instructions) || strings.Contains(final.MetadataJSON, "go test ./internal/fixture") {
				t.Fatal("instruction or command text leaked")
			}
		})
	}
}
