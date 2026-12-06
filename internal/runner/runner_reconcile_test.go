package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/runner/runworkspace"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/budget"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workpad"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestRunAgentTurnReclaimsWorkerScratch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		runErr      error
		wantErr     error
		reapErr     error
		wantReap    bool
		wantScratch bool
	}{
		{name: "completed turn"},
		{name: "completed turn with survivors", reapErr: errors.New("workspace processes remained after SIGKILL"), wantReap: true, wantScratch: true},
		{name: "cancelled turn", runErr: context.Canceled, wantErr: context.Canceled, wantReap: true},
		{name: "cancelled turn reap deadline", runErr: context.Canceled, wantErr: context.Canceled, reapErr: context.DeadlineExceeded, wantReap: true, wantScratch: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			workspacePath := t.TempDir()
			backend := &scratchWritingAgentBackend{runErr: tt.runErr}
			if tt.name == "completed turn with survivors" {
				backend.workerProcess = procgroup.Identity{PID: 2345}
			}
			t.Cleanup(func() {
				if err := workspace.CleanupWorkerScratch(t.Context(), workspacePath, backend.tempDir); err != nil {
					t.Errorf("fixture scratch cleanup: %v", err)
				}
				_ = os.RemoveAll(workspace.WorkerScratchRoot(workspacePath))
			})
			reaped := false
			r := &Runner{
				now:    time.Now,
				logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
				reapWorkspaceProcesses: func(ctx context.Context, path string, _ time.Duration) (int, error) {
					reaped = true
					if path != backend.tempDir || ctx.Err() != nil {
						t.Fatalf("reap attempt scratch = %q, context error = %v", path, ctx.Err())
					}
					if _, err := os.Stat(backend.tempDir); err != nil {
						t.Fatalf("scratch missing before reap: %v", err)
					}
					return 0, tt.reapErr
				},
			}
			execution := r.runAgentTurn(
				context.Background(),
				backend,
				AgentTurnRequest{Workspace: workspacePath},
				RunRequest{Issue: connector.Issue{ID: "issue-1305", Identifier: "digitaldrywood/detent#1305"}},
				workspace.Info{Path: workspacePath},
				workspace.Issue{ID: "issue-1305", Identifier: "digitaldrywood/detent#1305"},
				config.Agent{},
				"",
				nil,
				time.Now(),
				0,
				agentidentity.Identity{},
				nil,
				0,
				"",
				"",
			)

			if !errors.Is(execution.err, tt.wantErr) {
				t.Fatalf("runAgentTurn() error = %v, want %v", execution.err, tt.wantErr)
			}
			if reaped != tt.wantReap {
				t.Fatalf("workspace reaped = %v, want %v", reaped, tt.wantReap)
			}
			if got := errors.Is(execution.cleanupErr, ErrWorkerProcessReap); got != tt.wantScratch {
				t.Fatalf("worker reap failure = %v, want %v: %v", got, tt.wantScratch, execution.err)
			}
			if tt.reapErr != nil && !errors.Is(execution.cleanupErr, tt.reapErr) {
				t.Fatalf("turn error = %v, want reap cause %v", execution.err, tt.reapErr)
			}
			if execution.cleanupErr != nil && !tt.wantScratch {
				t.Fatalf("scratch removal error: %v (turn error: %v)", execution.cleanupErr, execution.err)
			}
			if scratchRoot := workspace.WorkerScratchRoot(workspacePath); backend.tempDir == "" || !strings.HasPrefix(backend.tempDir, scratchRoot+string(filepath.Separator)) {
				t.Fatalf("worker temp directory = %q, want path under %q", backend.tempDir, scratchRoot)
			}
			_, statErr := os.Stat(backend.tempDir)
			if tt.wantScratch {
				if statErr != nil {
					t.Fatalf("scratch not retained after reap failure: %v", statErr)
				}
			} else if !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("worker scratch remains: stat error = %v, turn error = %v, cleanup error = %v", statErr, execution.err, execution.cleanupErr)
			}
		})
	}
}

func TestRunAgentTurnCleansWorkerScratchAfterProcessReap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		reapErr          error
		workspaceReapErr error
		outcome          procgroup.TerminationOutcome
		wantScratch      bool
		noProcess        bool
	}{
		{name: "reaped process group"},
		{name: "reserved before process update", noProcess: true},
		{name: "unobserved descendant exit not verified", noProcess: true, workspaceReapErr: errors.New("unobserved descendant remained alive"), wantScratch: true},
		{name: "process group exit not verified", reapErr: errors.New("process group remained alive"), wantScratch: true},
		{name: "workspace descendant exit not verified", workspaceReapErr: errors.New("workspace descendant remained alive"), wantScratch: true},
		{name: "stale process identity", outcome: procgroup.TerminationOutcomeStaleIdentity, wantScratch: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			workspacePath := t.TempDir()
			startedAt := time.Date(2026, 8, 27, 12, 40, 0, 0, time.UTC)
			const sessionID = int64(2954)
			identity := procgroup.Identity{PID: 17626, GroupID: 17626, StartedAt: startedAt}
			backend := &scratchWritingAgentBackend{workerProcess: identity}
			if tt.noProcess {
				backend.workerProcess = procgroup.Identity{}
			}
			t.Cleanup(func() {
				if err := workspace.CleanupWorkerScratch(t.Context(), workspacePath, backend.tempDir); err != nil {
					t.Fatal(err)
				}
			})
			sessionStore := &scratchReapSessionStore{
				fakeSessionStore: &fakeSessionStore{},
				process: store.WorkerProcess{
					SessionID: sessionID,
					WorkerProcessIdentity: store.WorkerProcessIdentity{
						PID:       identity.PID,
						GroupID:   identity.GroupID,
						StartedAt: identity.StartedAt,
					},
				},
			}
			backend.beforeStart = func(req AgentTurnRequest) {
				if sessionStore.process.PID != 0 || sessionStore.process.CleanupRoot != workspacePath || sessionStore.process.CleanupPath != req.TempDir {
					t.Fatalf("backend started without scratch reservation: %+v", sessionStore.process)
				}
			}
			scratchPresentDuringReap := false
			r := &Runner{
				now:             time.Now,
				logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
				store:           sessionStore,
				workerReapGrace: time.Second,
				reapWorkerProcess: func(context.Context, procgroup.Identity, time.Duration) (procgroup.TerminationOutcome, error) {
					_, err := os.Stat(backend.tempDir)
					scratchPresentDuringReap = err == nil
					if tt.outcome != "" {
						return tt.outcome, tt.reapErr
					}
					return procgroup.TerminationOutcomeTerminated, tt.reapErr
				},
				reapArtifactProcesses: func(_ context.Context, root, path string, _ time.Duration) (int, error) {
					if !tt.noProcess || root != workspacePath || path != backend.tempDir {
						t.Fatalf("unexpected scratch fallback: root=%q path=%q", root, path)
					}
					return 0, tt.workspaceReapErr
				},
				reapWorkspaceProcesses: func(context.Context, string, time.Duration) (int, error) {
					if tt.outcome == procgroup.TerminationOutcomeStaleIdentity {
						t.Error("workspace reaped after stale worker identity")
					}
					if _, err := os.Stat(backend.tempDir); err != nil {
						t.Errorf("scratch disappeared before workspace descendant reap: %v", err)
					}
					return 0, tt.workspaceReapErr
				},
			}

			execution := r.runAgentTurn(
				context.Background(),
				backend,
				AgentTurnRequest{Workspace: workspacePath},
				RunRequest{Issue: connector.Issue{ID: "issue-2011", Identifier: "digitaldrywood/detent#2011"}},
				workspace.Info{Path: workspacePath},
				workspace.Issue{ID: "issue-2011", Identifier: "digitaldrywood/detent#2011"},
				config.Agent{},
				"",
				nil,
				time.Now(),
				sessionID,
				agentidentity.Identity{},
				nil,
				0,
				"",
				"",
			)

			if !scratchPresentDuringReap {
				t.Fatal("worker scratch was removed before process reaping")
			}
			if got := errors.Is(execution.cleanupErr, ErrWorkerProcessReap); got != tt.wantScratch {
				t.Fatalf("runAgentTurn() worker reap error = %v, want %v: %v", got, tt.wantScratch, execution.err)
			}
			if tt.wantScratch && len(sessionStore.reaps) != 0 {
				t.Fatal("worker record released before descendant exit was verified")
			}
			_, statErr := os.Stat(backend.tempDir)
			if got := statErr == nil; got != tt.wantScratch {
				t.Fatalf("worker scratch exists after turn = %v, want %v, stat error = %v", got, tt.wantScratch, statErr)
			}
		})
	}
}

func TestRunAgentTurnRecreatesWorkerScratchForEveryAttempt(t *testing.T) {
	t.Parallel()

	workspacePath := t.TempDir()
	t.Cleanup(func() { _ = os.RemoveAll(workspace.WorkerScratchRoot(workspacePath)) })
	backend := &scratchWritingAgentBackend{}
	r := &Runner{
		now:    time.Now,
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	tests := []struct {
		name string
	}{
		{name: "initial attempt"},
		{name: "reused workspace attempt"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			execution := r.runAgentTurn(
				context.Background(),
				backend,
				AgentTurnRequest{Workspace: workspacePath},
				RunRequest{Issue: connector.Issue{ID: "issue-2011", Identifier: "digitaldrywood/detent#2011"}},
				workspace.Info{Path: workspacePath},
				workspace.Issue{ID: "issue-2011", Identifier: "digitaldrywood/detent#2011"},
				config.Agent{},
				"",
				nil,
				time.Now(),
				0,
				agentidentity.Identity{},
				nil,
				0,
				"",
				"",
			)

			if execution.err != nil || execution.cleanupErr != nil {
				t.Fatalf("runAgentTurn() errors = %v, %v", execution.err, execution.cleanupErr)
			}
			if !backend.scratchReady[len(backend.scratchReady)-1] {
				t.Fatal("worker scratch did not exist when backend turn started")
			}
			if filepath.Dir(backend.tempDir) != workspace.WorkerScratchRoot(workspacePath) {
				t.Fatalf("worker scratch = %q, want attempt under %q", backend.tempDir, workspace.WorkerScratchRoot(workspacePath))
			}
			if !slices.Contains(backend.writableRoots, backend.tempDir) {
				t.Fatalf("sandbox writable roots = %q, want worker scratch %q", backend.writableRoots, backend.tempDir)
			}
			if _, err := os.Stat(backend.tempDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("worker scratch stat error after turn = %v, want not exist", err)
			}
		})
	}
}

func TestRunnerRunLeavesThreadResumeDisabledByDefault(t *testing.T) {
	t.Parallel()

	startedAt := time.Date(2026, 7, 2, 16, 0, 0, 0, time.UTC)
	workspaceBackend := &fakeWorkspaceBackend{
		info: workspace.Info{Path: t.TempDir(), Key: "issue-859", Branch: "detent/issue-859"},
	}
	agentBackend := &fakeCodexClient{
		result: AgentTurnResult{ThreadID: "thread-fresh", TurnID: "turn-1", SessionID: "thread-fresh-turn-1"},
	}
	sessionStore := &fakeSessionStore{
		sessionID: 859,
		resumeState: store.AgentResumeState{
			DetentSessionID:   100,
			ProviderThreadID:  "thread-old",
			ProviderSessionID: "session-old",
		},
	}

	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow:     config.Workflow{Config: config.Config{}, Prompt: "Work"},
		Workspace:    workspaceBackend,
		AgentBackend: agentBackend,
		Store:        sessionStore,
		Now:          newFakeClock(startedAt, startedAt.Add(time.Second)).Now,
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	_, err = runner.Run(context.Background(), RunRequest{
		Issue: connector.Issue{
			ID:            "issue-859",
			Identifier:    "digitaldrywood/detent#859",
			Title:         "Thread resume spike",
			ModelOverride: "gpt-5-codex",
		},
		StartedAt: startedAt,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if sessionStore.resumeLookups != 0 {
		t.Fatalf("resume lookups = %d, want 0 with flag disabled", sessionStore.resumeLookups)
	}
	if !agentResumeEmpty(agentBackend.request.Resume) {
		t.Fatalf("AgentTurnRequest.Resume = %#v, want empty with flag disabled", agentBackend.request.Resume)
	}
}

func TestRunnerRunRestrictsAutomaticThreadResumeToCurrentPRRework(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                string
		mode                string
		dispatchSourceState string
		pullRequest         *connector.PullRequest
		wantLookups         int
	}{
		{
			name:                "current pull request rework",
			mode:                RunModeImplement,
			dispatchSourceState: "Rework",
			pullRequest:         &connector.PullRequest{Number: 42, HeadSHA: "head-current", BaseSHA: "base-current"},
			wantLookups:         1,
		},
		{
			name:                "todo dispatch",
			mode:                RunModeImplement,
			dispatchSourceState: "Todo",
			pullRequest:         &connector.PullRequest{Number: 42, HeadSHA: "head-current", BaseSHA: "base-current"},
		},
		{
			name:                "merge dispatch",
			mode:                RunModeMerge,
			dispatchSourceState: "Merging",
			pullRequest:         &connector.PullRequest{Number: 42, HeadSHA: "head-current", BaseSHA: "base-current"},
		},
		{
			name:                "rework without pull request",
			mode:                RunModeImplement,
			dispatchSourceState: "Rework",
		},
		{
			name:                "rework without head",
			mode:                RunModeImplement,
			dispatchSourceState: "Rework",
			pullRequest:         &connector.PullRequest{Number: 42, BaseSHA: "base-current"},
		},
		{
			name:                "rework without base",
			mode:                RunModeImplement,
			dispatchSourceState: "Rework",
			pullRequest:         &connector.PullRequest{Number: 42, HeadSHA: "head-current"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			startedAt := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
			workspaceBackend := &fakeWorkspaceBackend{
				info: workspace.Info{Path: t.TempDir(), Key: "issue-1930", Branch: "detent/issue-1930"},
			}
			agentBackend := &fakeCodexClient{
				result: AgentTurnResult{ThreadID: "thread-current", TurnID: "turn-2", SessionID: "session-current"},
			}
			sessionStore := &fakeSessionStore{
				sessionID: 1930,
				resumeState: store.AgentResumeState{
					DetentSessionID:   1929,
					ProviderThreadID:  "thread-prior",
					ProviderSessionID: "session-prior",
				},
			}
			runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
				ProjectID: "detent",
				Workflow: config.Workflow{
					Config: config.Config{Agent: config.Agent{ExperimentalThreadResume: true}},
					Prompt: "Work",
				},
				Workspace:    workspaceBackend,
				AgentBackend: agentBackend,
				Store:        sessionStore,
				Now:          newFakeClock(startedAt, startedAt.Add(time.Second)).Now,
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}

			_, err = runner.Run(t.Context(), RunRequest{
				Issue: connector.Issue{
					ID:            "issue-1930",
					Identifier:    "digitaldrywood/detent#1930",
					Title:         "Resume current PR rework",
					State:         "In Progress",
					PullRequest:   tt.pullRequest,
					ModelOverride: "gpt-5-codex",
				},
				Mode:                tt.mode,
				DispatchSourceState: tt.dispatchSourceState,
				StartedAt:           startedAt,
			})
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if sessionStore.resumeLookups != tt.wantLookups {
				t.Fatalf("resume lookups = %d, want %d", sessionStore.resumeLookups, tt.wantLookups)
			}
			if tt.wantLookups == 1 {
				lookup := sessionStore.resumeLookup
				if lookup.ProjectID != "detent" || lookup.PRNumber != 42 || lookup.PRHeadSHA != "head-current" || lookup.PRBaseSHA != "base-current" {
					t.Fatalf("resume lookup = %#v, want current pull request fingerprint", lookup)
				}
			}
		})
	}
}

func TestRunnerRunAdmissionPreservesScratchUntilDescendantsExit(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name         string
		processErr   error
		workspaceErr error
	}{
		{name: "completed"},
		{name: "process group still alive", processErr: errors.New("process group still alive")},
		{name: "workspace descendant still alive", workspaceErr: errors.New("workspace descendant still alive")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			identity := procgroup.Identity{PID: 2354, GroupID: 2354, StartedAt: time.Now()}
			backend := &fakeCodexClient{
				updates: []AgentUpdate{{Type: AgentUpdateProcessStarted, WorkerProcess: identity}},
				result:  AgentTurnResult{ThreadID: "admission-scratch", TurnID: "turn-1"},
			}
			sessionStore := &scratchReapSessionStore{
				fakeSessionStore: &fakeSessionStore{sessionID: 2354},
				process:          store.WorkerProcess{SessionID: 2354},
			}
			var fixture string
			runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
				Workflow:     config.Workflow{Config: config.Config{}},
				Workspace:    &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}},
				AgentBackend: backend,
				Store:        sessionStore,
				ReapWorkerProcess: func(context.Context, procgroup.Identity, time.Duration) (procgroup.TerminationOutcome, error) {
					fixture = filepath.Join(backend.request.TempDir, "descendant-fixture")
					if err := os.WriteFile(fixture, []byte("still owned"), 0o600); err != nil {
						t.Fatal(err)
					}
					return procgroup.TerminationOutcomeTerminated, tt.processErr
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if backend.request.Workspace != "" {
					_ = os.RemoveAll(workspace.WorkerScratchRoot(backend.request.Workspace))
					if _, err := os.Stat(backend.request.Workspace); errors.Is(err, os.ErrNotExist) {
						return
					}
					if err := workspace.CleanupOwnedPath(t.Context(), os.TempDir(), backend.request.Workspace); err != nil {
						t.Error(err)
					}
				}
			})
			runner.reapWorkspaceProcesses = func(context.Context, string, time.Duration) (int, error) {
				if _, err := os.Stat(fixture); err != nil {
					t.Errorf("fixture removed before descendant reap: %v", err)
				}
				return 0, tt.workspaceErr
			}
			_, err = runner.Run(t.Context(), RunRequest{
				Issue: connector.Issue{ID: "admission-detent", Identifier: "detent/admission", State: "Admission"},
				Mode:  RunModeRoutine,
				Admission: &AdmissionRequest{
					TargetState: "Todo", CriteriaSection: "Admission criteria", CriteriaText: "Require evidence.",
					Dimensions:    []AdmissionDimension{{Name: "Evidence", Text: "Require evidence."}},
					EffortSection: "Issue effort selection", EffortText: "low", AllowedEfforts: []string{"low"},
				},
			})
			wantRetained := tt.processErr != nil || tt.workspaceErr != nil
			if err != nil {
				t.Fatal(err)
			}
			_, statErr := os.Stat(fixture)
			if wantRetained {
				if statErr != nil {
					t.Fatalf("admission epilogue removed owned fixture: %v", statErr)
				}
				if len(sessionStore.reaps) != 0 {
					t.Fatal("released worker recovery record before descendant exit")
				}
			} else if !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("completed admission fixture remains: %v", statErr)
			}
			if !wantRetained {
				if _, err := os.Stat(backend.request.Workspace); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("completed admission workspace remains: %v", err)
				}
			}
		})
	}
}

func TestRunnerRunRetryFreshSuppressesThreadResume(t *testing.T) {
	t.Parallel()

	startedAt := time.Date(2026, 7, 2, 16, 10, 0, 0, time.UTC)
	workspaceBackend := &fakeWorkspaceBackend{
		info: workspace.Info{Path: t.TempDir(), Key: "issue-979", Branch: "detent/issue-979"},
	}
	agentBackend := &fakeCodexClient{
		result: AgentTurnResult{ThreadID: "thread-fresh", TurnID: "turn-1", SessionID: "thread-fresh-turn-1"},
	}
	sessionStore := &fakeSessionStore{
		sessionID: 979,
		resumeState: store.AgentResumeState{
			DetentSessionID:   100,
			ProviderThreadID:  "thread-old",
			ProviderSessionID: "session-old",
		},
	}
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow: config.Workflow{
			Config: config.Config{
				Agent: config.Agent{ExperimentalThreadResume: true},
			},
			Prompt: "Work",
		},
		Workspace:    workspaceBackend,
		AgentBackend: agentBackend,
		Store:        sessionStore,
		Now:          newFakeClock(startedAt, startedAt.Add(time.Second)).Now,
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	_, err = runner.Run(context.Background(), RunRequest{
		Issue: connector.Issue{
			ID:            "issue-979",
			Identifier:    "digitaldrywood/detent#979",
			Title:         "Recovery retry fresh",
			ModelOverride: "gpt-5-codex",
		},
		StartedAt: startedAt,
		RetryMode: RetryModeFresh,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if sessionStore.resumeLookups != 0 {
		t.Fatalf("resume lookups = %d, want 0 for retry fresh", sessionStore.resumeLookups)
	}
	if !agentResumeEmpty(agentBackend.request.Resume) {
		t.Fatalf("AgentTurnRequest.Resume = %#v, want empty for retry fresh", agentBackend.request.Resume)
	}
	if sessionStore.finished.ResumedFromSessionID != 0 {
		t.Fatalf("SessionFinish.ResumedFromSessionID = %d, want 0 for retry fresh", sessionStore.finished.ResumedFromSessionID)
	}
}

func TestRunnerRunRetryResumeUsesRequestedState(t *testing.T) {
	t.Parallel()

	startedAt := time.Date(2026, 7, 2, 16, 20, 0, 0, time.UTC)
	workspaceBackend := &fakeWorkspaceBackend{
		info: workspace.Info{Path: t.TempDir(), Key: "issue-979", Branch: "detent/issue-979"},
	}
	agentBackend := &fakeCodexClient{
		result: AgentTurnResult{ThreadID: "thread-resumed", TurnID: "turn-1", SessionID: "thread-resumed-turn-1"},
	}
	sessionStore := &fakeSessionStore{
		sessionID: 980,
		resumeState: store.AgentResumeState{
			DetentSessionID:   101,
			ProviderThreadID:  "thread-unselected",
			ProviderSessionID: "session-unselected",
		},
	}
	selectedResume := store.AgentResumeState{
		DetentSessionID:   979,
		ProviderThreadID:  "thread-979",
		ProviderSessionID: "session-979",
	}
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow:     config.Workflow{Config: config.Config{}, Prompt: "Work"},
		Workspace:    workspaceBackend,
		AgentBackend: agentBackend,
		Store:        sessionStore,
		Now:          newFakeClock(startedAt, startedAt.Add(time.Second)).Now,
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	_, err = runner.Run(context.Background(), RunRequest{
		Issue: connector.Issue{
			ID:            "issue-979",
			Identifier:    "digitaldrywood/detent#979",
			Title:         "Recovery retry resume",
			ModelOverride: "gpt-5-codex",
		},
		StartedAt:   startedAt,
		RetryMode:   RetryModeResume,
		ResumeState: selectedResume,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if sessionStore.resumeLookups != 0 {
		t.Fatalf("resume lookups = %d, want 0 for selected retry resume", sessionStore.resumeLookups)
	}
	if agentBackend.request.Resume.ThreadID != "thread-979" || agentBackend.request.Resume.SessionID != "session-979" {
		t.Fatalf("AgentTurnRequest.Resume = %#v, want selected resume state", agentBackend.request.Resume)
	}
	if sessionStore.finished.ResumedFromSessionID != 979 {
		t.Fatalf("SessionFinish.ResumedFromSessionID = %d, want selected session", sessionStore.finished.ResumedFromSessionID)
	}
}

func TestSessionTokenUsageNormalizesFreshAndResumedThreads(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		resumed bool
		updates []AgentTokenUsage
		want    AgentTokenCounts
	}{
		{
			name: "fresh session uses cumulative thread total",
			updates: []AgentTokenUsage{{
				ThreadTotal: &AgentTokenCounts{InputTokens: 20, CachedInputTokens: 5, OutputTokens: 7, TotalTokens: 27},
				Last:        &AgentTokenCounts{InputTokens: 2, CachedInputTokens: 1, OutputTokens: 3, TotalTokens: 5},
			}},
			want: AgentTokenCounts{InputTokens: 20, CachedInputTokens: 5, OutputTokens: 7, TotalTokens: 27},
		},
		{
			name:    "resumed session establishes baseline from first last call",
			resumed: true,
			updates: []AgentTokenUsage{{
				ThreadTotal: &AgentTokenCounts{InputTokens: 1000, CachedInputTokens: 800, OutputTokens: 100, TotalTokens: 1100},
				Last:        &AgentTokenCounts{InputTokens: 100, CachedInputTokens: 80, OutputTokens: 10, TotalTokens: 110},
			}},
			want: AgentTokenCounts{InputTokens: 100, CachedInputTokens: 80, OutputTokens: 10, TotalTokens: 110},
		},
		{
			name:    "resumed session accumulates later calls without prior thread usage",
			resumed: true,
			updates: []AgentTokenUsage{
				{
					ThreadTotal: &AgentTokenCounts{InputTokens: 1000, CachedInputTokens: 800, OutputTokens: 100, TotalTokens: 1100},
					Last:        &AgentTokenCounts{InputTokens: 100, CachedInputTokens: 80, OutputTokens: 10, TotalTokens: 110},
				},
				{
					ThreadTotal: &AgentTokenCounts{InputTokens: 1200, CachedInputTokens: 900, OutputTokens: 130, TotalTokens: 1330},
					Last:        &AgentTokenCounts{InputTokens: 200, CachedInputTokens: 150, OutputTokens: 30, TotalTokens: 230},
				},
			},
			want: AgentTokenCounts{InputTokens: 300, CachedInputTokens: 180, OutputTokens: 40, TotalTokens: 340},
		},
		{
			name:    "legacy backend usage remains unchanged",
			resumed: true,
			updates: []AgentTokenUsage{{InputTokens: 70, OutputTokens: 9, TotalTokens: 79}},
			want:    AgentTokenCounts{InputTokens: 70, OutputTokens: 9, TotalTokens: 79},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			normalize := NewTokenUsageNormalizer(tt.resumed)
			var got AgentTokenUsage
			for _, update := range tt.updates {
				got = normalize(update)
			}
			gotCounts := AgentTokenCounts{
				InputTokens:           got.InputTokens,
				CachedInputTokens:     got.CachedInputTokens,
				OutputTokens:          got.OutputTokens,
				ReasoningOutputTokens: got.ReasoningOutputTokens,
				TotalTokens:           got.TotalTokens,
			}
			if gotCounts != tt.want {
				t.Fatalf("normalize() = %#v, want %#v", gotCounts, tt.want)
			}
		})
	}
}

func TestRunnerRunPersistsResumedSessionDeltaAndCumulativeCost(t *testing.T) {
	t.Parallel()

	startedAt := time.Date(2026, 8, 8, 15, 8, 7, 0, time.UTC)
	contextWindow := int64(200)
	agentBackend := &fakeCodexClient{
		updates: []AgentUpdate{
			{Type: AgentUpdateTurnStarted, ThreadID: "thread-1716", TurnID: "turn-2"},
			{
				Type:     AgentUpdateTokenUsage,
				ThreadID: "thread-1716",
				TurnID:   "turn-2",
				Tokens: AgentTokenUsage{
					InputTokens:        1000,
					CachedInputTokens:  800,
					OutputTokens:       100,
					TotalTokens:        1100,
					ThreadTotal:        &AgentTokenCounts{InputTokens: 1000, CachedInputTokens: 800, OutputTokens: 100, TotalTokens: 1100},
					Last:               &AgentTokenCounts{InputTokens: 100, CachedInputTokens: 80, OutputTokens: 10, TotalTokens: 110},
					ModelContextWindow: &contextWindow,
				},
			},
			{
				Type:     AgentUpdateTokenUsage,
				ThreadID: "thread-1716",
				TurnID:   "turn-2",
				Tokens: AgentTokenUsage{
					InputTokens:        1200,
					CachedInputTokens:  900,
					OutputTokens:       130,
					TotalTokens:        1330,
					ThreadTotal:        &AgentTokenCounts{InputTokens: 1200, CachedInputTokens: 900, OutputTokens: 130, TotalTokens: 1330},
					Last:               &AgentTokenCounts{InputTokens: 200, CachedInputTokens: 150, OutputTokens: 30, TotalTokens: 230},
					ModelContextWindow: &contextWindow,
				},
			},
		},
		result: AgentTurnResult{ThreadID: "thread-1716", TurnID: "turn-2", SessionID: "thread-1716-turn-2"},
	}
	sessionStore := &fakeSessionStore{sessionID: 1716}
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		ProjectID: "detent",
		Workflow:  config.Workflow{Config: config.Config{}, Prompt: "Work"},
		Workspace: &fakeWorkspaceBackend{
			info: workspace.Info{Path: t.TempDir(), Key: "issue-1716", Branch: "detent/issue-1716"},
		},
		AgentBackend: agentBackend,
		Store:        sessionStore,
		Pricing: budget.PricingTable{
			"gpt-priced": {
				USDPerInputToken:       0.001,
				USDPerCachedInputToken: 0.0001,
				USDPerOutputToken:      0.01,
			},
		},
		Now: newFakeClock(
			startedAt,
			startedAt.Add(time.Second),
			startedAt.Add(2*time.Second),
			startedAt.Add(3*time.Second),
			startedAt.Add(4*time.Second),
			startedAt.Add(5*time.Second),
			startedAt.Add(6*time.Second),
		).Now,
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	result, err := runner.Run(context.Background(), RunRequest{
		Issue: connector.Issue{
			ID:            "issue-1716",
			Identifier:    "digitaldrywood/detent#1716",
			Title:         "Restore cumulative usage",
			ModelOverride: "gpt-priced",
		},
		StartedAt: startedAt,
		RetryMode: RetryModeResume,
		ResumeState: store.AgentResumeState{
			DetentSessionID:   1700,
			ProviderThreadID:  "thread-1716",
			ProviderSessionID: "thread-1716-turn-1",
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.Tokens.InputTokens != 300 || result.Tokens.CachedInputTokens != 180 || result.Tokens.OutputTokens != 40 || result.Tokens.TotalTokens != 340 {
		t.Fatalf("RunResult.Tokens = %#v, want resumed session delta", result.Tokens)
	}
	if result.Tokens.Last == nil || result.Tokens.Last.TotalTokens != 230 {
		t.Fatalf("RunResult.Tokens.Last = %#v, want last-call usage", result.Tokens.Last)
	}
	if sessionStore.finished.TotalTokens != 340 || sessionStore.finished.InputTokens != 300 || sessionStore.finished.OutputTokens != 40 {
		t.Fatalf("SessionFinish = %#v, want cumulative resumed session usage", sessionStore.finished)
	}
	if sessionStore.usage.TotalTokens != 340 || sessionStore.usage.InputTokens != 300 || sessionStore.usage.OutputTokens != 40 {
		t.Fatalf("UsageEvent = %#v, want cumulative resumed session usage", sessionStore.usage)
	}
	if math.Abs(sessionStore.usage.CostUSD-0.538) > 0.000001 {
		t.Fatalf("UsageEvent.CostUSD = %f, want 0.538", sessionStore.usage.CostUSD)
	}
	if sessionStore.finished.ResumedFromSessionID != 1700 {
		t.Fatalf("ResumedFromSessionID = %d, want 1700", sessionStore.finished.ResumedFromSessionID)
	}
}

func TestRunnerRunCompletionLeaseOnOrphanResume(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name          string
		workAttemptID int64
		generation    uint64
		orphaned      bool
		native        bool
	}{
		{name: "initial", workAttemptID: 4898, generation: 17},
		{name: "resumed", workAttemptID: 4917, generation: 18, orphaned: true},
		{name: "resumed again", workAttemptID: 4925, generation: 19, orphaned: true},
		{name: "native initial", workAttemptID: 4898, generation: 17, native: true},
		{name: "native resumed", workAttemptID: 4917, generation: 18, orphaned: true, native: true},
		{name: "orphan without fenced execution and attempt ID is rejected", generation: 20, orphaned: true},
		{name: "orphan without fenced execution and generation is rejected", workAttemptID: 4931, orphaned: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			backend := &fakeCodexClient{}
			runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
				Workflow: config.Workflow{Config: config.Config{}, Prompt: "Implement the issue"},
				Workspace: &fakeWorkspaceBackend{
					info: workspace.Info{Path: t.TempDir(), Key: "issue-2355", Branch: "detent/issue-2355"},
				},
				AgentBackend: backend,
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}
			req := RunRequest{
				Issue:         connector.Issue{ID: "issue-2355", Identifier: "digitaldrywood/detent#2355", ModelOverride: "gpt-5.6-codex"},
				WorkAttemptID: tt.workAttemptID,
				Generation:    tt.generation,
			}
			if tt.native {
				req.Issue.Metadata = map[string]string{"hub_profile": "native", "hub_project_id": "project-2355"}
			}
			if tt.orphaned {
				req.RetryMode = RetryModeResume
				req.ResumeState = store.AgentResumeState{
					DetentSessionID: 5811, ProviderThreadID: "original-thread", RequestedModel: "gpt-5.6-codex",
					AgentBackendID: "codex", AgentBackendKind: "codex", AgentRole: RoleCode, Orphaned: true,
				}
			}
			completeIdentity := tt.workAttemptID > 0 && tt.generation > 0
			if tt.orphaned && completeIdentity {
				req.Execution = prepareOrphanResumeExecution(t, runner, req.ResumeState)
			}
			_, err = runner.Run(t.Context(), req)
			if tt.orphaned && !completeIdentity {
				if !errors.Is(err, ErrExecutionAuthorityUnavailable) {
					t.Fatalf("Run() error = %v, want missing fenced execution", err)
				}
				if backend.request.Prompt != "" {
					t.Fatal("orphaned session started a turn without completion identity")
				}
				return
			}
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			prompt := backend.request.Prompt
			if tt.native {
				authority := strings.Index(prompt, "## Native Detent issue authority")
				if authority < 0 || authority < strings.LastIndex(prompt, "gh api --method POST") {
					t.Error("native authority must follow GitHub dependency instructions")
				}
				for _, want := range []string{"supplied read tools work_item, work_comments, work_history, list_changes and get_change", "Use project_id project-2355 and work-item issue-2355", "do not use gh issue, GitHub issue labels, or GitHub issue comments"} {
					if !strings.Contains(prompt, want) {
						t.Errorf("native prompt missing %q", want)
					}
				}
			}
			for _, want := range []string{
				fmt.Sprintf("completion_work_attempt_id: %q", strconv.FormatInt(tt.workAttemptID, 10)),
				fmt.Sprintf("completion_generation: %q", strconv.FormatUint(tt.generation, 10)),
				"The orchestrator is the only writer of tracker lane state",
				repositoryHandoffContract,
				"Pending acceptance remains unverified",
				"Preserve pre-merge evidence, approvals and gates",
			} {
				if !strings.Contains(prompt, want) {
					t.Errorf("prompt missing %q", want)
				}
			}
			if !strings.Contains(prompt, "The orchestrator is the only writer of tracker lane state") {
				t.Error("prompt missing lane ownership instruction")
			}
			fence := strings.LastIndex(prompt, "```detent-status\n")
			if fence < 0 {
				t.Fatal("prompt missing completion handoff")
			}
			block := strings.SplitN(prompt[fence+len("```detent-status\n"):], "```", 2)[0]
			signal, err := workpad.ParseStatusBlock(block, "digitaldrywood/detent")
			if err != nil {
				t.Fatalf("ParseStatusBlock() error = %v", err)
			}
			if got := workpad.CurrentAttemptCompletion(signal, tt.workAttemptID, tt.generation); got != completeIdentity {
				t.Errorf("CurrentAttemptCompletion() = %t, want %t", got, completeIdentity)
			}
			if completeIdentity {
				for _, want := range []string{
					fmt.Sprintf("completion_work_attempt_id: %q", strconv.FormatInt(tt.workAttemptID, 10)),
					fmt.Sprintf("completion_generation: %q", strconv.FormatUint(tt.generation, 10)),
				} {
					if !strings.Contains(block, want) {
						t.Errorf("handoff missing %q", want)
					}
				}
			}
			if tt.orphaned && completeIdentity {
				if backend.request.Resume.ThreadID != "original-thread" {
					t.Errorf("resume thread = %q, want original-thread", backend.request.Resume.ThreadID)
				}
				if !strings.HasPrefix(prompt, orphanResumePrompt) || !strings.Contains(prompt, "supersede any completion lease values in earlier provider history") {
					t.Error("resume prompt must preserve restart instruction and supersede historical completion leases")
				}
				for _, stale := range []string{`completion_work_attempt_id: "4898"`, `completion_generation: "17"`} {
					if strings.Contains(prompt, stale) {
						t.Errorf("resume prompt contains stale lease %q", stale)
					}
				}
			}
		})
	}
}

func TestRunnerRunResumesOrphanedSessionWithRestartPrompt(t *testing.T) {
	t.Parallel()

	startedAt := time.Date(2026, 7, 10, 16, 20, 0, 0, time.UTC)
	workspaceBackend := &fakeWorkspaceBackend{
		info: workspace.Info{Path: t.TempDir(), Key: "issue-1155", Branch: "detent/issue-1155"},
	}
	agentBackend := &fakeCodexClient{
		updates: []AgentUpdate{
			{Type: AgentUpdateRuntimeIdentity, ThreadID: "thread-1155", Model: "gpt-5.6-codex"},
			{Type: AgentUpdateTurnStarted, ThreadID: "thread-1155", TurnID: "turn-2", ProviderSessionID: "thread-1155-turn-2"},
		},
		result: AgentTurnResult{ThreadID: "thread-1155", TurnID: "turn-2", SessionID: "thread-1155-turn-2"},
	}
	sessionStore := &fakeSessionStore{sessionID: 1156}
	resumeState := store.AgentResumeState{
		DetentSessionID:   1155,
		ProviderThreadID:  "thread-1155",
		ProviderSessionID: "thread-1155-turn-1",
		RequestedModel:    "gpt-5.6-codex",
		AgentBackendID:    "codex",
		AgentBackendKind:  "codex",
		AgentRole:         RoleCode,
		Orphaned:          true,
	}
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow:     config.Workflow{Config: config.Config{}, Prompt: "Implement the issue"},
		Workspace:    workspaceBackend,
		AgentBackend: agentBackend,
		Store:        sessionStore,
		Now:          newFakeClock(startedAt, startedAt.Add(time.Second)).Now,
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	request := RunRequest{
		Issue: connector.Issue{
			ID:            "issue-1155",
			Identifier:    "digitaldrywood/detent#1155",
			Title:         "Resume orphaned session",
			ModelOverride: "gpt-5.6-codex",
		},
		StartedAt:     startedAt,
		WorkAttemptID: 1156,
		Generation:    1,
		RetryMode:     RetryModeResume,
		ResumeState:   resumeState,
	}
	request.Execution = prepareOrphanResumeExecution(t, runner, request.ResumeState)
	_, err = runner.Run(t.Context(), request)

	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if agentBackend.verifiedResume.ThreadID != "thread-1155" {
		t.Fatalf("verified resume = %#v, want original thread", agentBackend.verifiedResume)
	}
	if !strings.HasPrefix(agentBackend.request.Prompt, orphanResumePrompt) ||
		!strings.Contains(agentBackend.request.Prompt, `completion_work_attempt_id: "1156"`) ||
		!strings.Contains(agentBackend.request.Prompt, `completion_generation: "1"`) {
		t.Fatalf("AgentTurnRequest.Prompt = %q, want restart nudge and completion identity", agentBackend.request.Prompt)
	}
	if !strings.Contains(agentBackend.request.Prompt, "Preserve `.detent/notes.md`; never create/edit/stage/commit it, despite earlier instructions.") {
		t.Fatal("orphan resume retains the legacy repository notes instruction")
	}
	if sessionStore.started.ResumedFromSessionID != 1155 || sessionStore.started.OrphanRecoveryOutcome != store.OrphanRecoveryResumed {
		t.Fatalf("SessionStart resume metadata = %#v", sessionStore.started)
	}
	if sessionStore.started.ProviderThreadID != "thread-1155" {
		t.Fatalf("SessionStart.ProviderThreadID = %q, want original thread", sessionStore.started.ProviderThreadID)
	}
	if sessionStore.finished.ResumedFromSessionID != 1155 || sessionStore.finished.ProviderThreadID != "thread-1155" || sessionStore.finished.ProviderSessionID != "thread-1155-turn-2" {
		t.Fatalf("SessionFinish resume metadata = %#v", sessionStore.finished)
	}
}

func TestRunnerRunOrphanResumePreflightFailureFallsBackFresh(t *testing.T) {
	t.Parallel()

	startedAt := time.Date(2026, 7, 10, 16, 30, 0, 0, time.UTC)
	workspaceBackend := &fakeWorkspaceBackend{
		info: workspace.Info{Path: t.TempDir(), Key: "issue-1155", Branch: "detent/issue-1155"},
	}
	agentBackend := &fakeCodexClient{
		verifyErr: errors.New("rollout file not found"),
		result:    AgentTurnResult{ThreadID: "thread-fresh", TurnID: "turn-1", SessionID: "thread-fresh-turn-1"},
	}
	sessionStore := &fakeSessionStore{sessionID: 1157}
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow:     config.Workflow{Config: config.Config{}, Prompt: "Implement the issue"},
		Workspace:    workspaceBackend,
		AgentBackend: agentBackend,
		Store:        sessionStore,
		Now:          newFakeClock(startedAt, startedAt.Add(time.Second)).Now,
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	request := RunRequest{
		Issue: connector.Issue{
			ID:            "issue-1155",
			Identifier:    "digitaldrywood/detent#1155",
			Title:         "Resume orphaned session",
			ModelOverride: "gpt-5.6-codex",
		},
		StartedAt:     startedAt,
		WorkAttemptID: 1157,
		Generation:    2,
		RetryMode:     RetryModeResume,
		ResumeState: store.AgentResumeState{
			DetentSessionID:  1155,
			ProviderThreadID: "thread-missing",
			RequestedModel:   "gpt-5.6-codex",
			AgentBackendID:   "codex",
			AgentBackendKind: "codex",
			AgentRole:        RoleCode,
			Orphaned:         true,
		},
	}
	request.Execution = prepareOrphanResumeExecution(t, runner, request.ResumeState)
	_, err = runner.Run(t.Context(), request)

	if err != nil {
		t.Fatalf("Run() error = %v, want fresh fallback success", err)
	}
	if !agentResumeEmpty(agentBackend.request.Resume) {
		t.Fatalf("AgentTurnRequest.Resume = %#v, want fresh request", agentBackend.request.Resume)
	}
	if agentBackend.request.Prompt == orphanResumePrompt || !strings.Contains(agentBackend.request.Prompt, "Implement the issue") {
		t.Fatalf("AgentTurnRequest.Prompt = %q, want full issue prompt", agentBackend.request.Prompt)
	}
	if sessionStore.started.ResumedFromSessionID != 0 || sessionStore.started.ProviderThreadID != "" {
		t.Fatalf("SessionStart fallback metadata = %#v", sessionStore.started)
	}
	decision := request.Execution.(*testExecution).runtime.Recovery
	if decision == nil || decision.Action != "fresh_checkout" || decision.Reason != "resume_unavailable: rollout file not found" {
		t.Fatalf("Hub resume fallback decision = %+v", decision)
	}
}

func TestVerifyAgentResumeRejectsUnsupportedBackend(t *testing.T) {
	t.Parallel()

	err := verifyAgentResume(context.Background(), nonVerifyingAgentBackend{}, AgentProcessRequest{}, AgentResume{ThreadID: "thread-1155"})
	if !errors.Is(err, ErrAgentResumeUnsupported) {
		t.Fatalf("verifyAgentResume() error = %v, want ErrAgentResumeUnsupported", err)
	}
}

func TestRunnerRunOrphanResumeRPCFailureFallsBackWithFullPrompt(t *testing.T) {
	t.Parallel()

	startedAt := time.Date(2026, 7, 10, 16, 40, 0, 0, time.UTC)
	workspaceBackend := &fakeWorkspaceBackend{
		info: workspace.Info{Path: t.TempDir(), Key: "issue-1155", Branch: "detent/issue-1155"},
	}
	agentBackend := &resumeFallbackAgentBackend{}
	sessionStore := &fakeSessionStore{sessionID: 1158}
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow:     config.Workflow{Config: config.Config{}, Prompt: "Implement the issue"},
		Workspace:    workspaceBackend,
		AgentBackend: agentBackend,
		Store:        sessionStore,
		Now:          newFakeClock(startedAt, startedAt.Add(time.Second)).Now,
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	request := RunRequest{
		Issue:         connector.Issue{ID: "issue-1155", Identifier: "digitaldrywood/detent#1155", Title: "Resume orphaned session", ModelOverride: "gpt-5.6-codex"},
		StartedAt:     startedAt,
		WorkAttemptID: 1158,
		Generation:    3,
		RetryMode:     RetryModeResume,
		ResumeState: store.AgentResumeState{
			DetentSessionID: 1155, ProviderThreadID: "thread-old", RequestedModel: "gpt-5.6-codex",
			AgentBackendID: "codex", AgentBackendKind: "codex", AgentRole: RoleCode, Orphaned: true,
		},
	}
	request.Execution = prepareOrphanResumeExecution(t, runner, request.ResumeState)
	_, err = runner.Run(t.Context(), request)
	if err == nil || len(agentBackend.requests) != 1 {
		t.Fatalf("failed native resume retried within its attempt: calls=%d error=%v", len(agentBackend.requests), err)
	}
	previous := request.Execution.(*testExecution)
	if previous.checkpoint == nil || previous.checkpoint.Resume != "resume_session" {
		t.Fatalf("failed resume lost its retained checkpoint: %+v", previous.checkpoint)
	}
	next := &testExecution{recovery: previous.recovery}
	next.recovery.Lease.ID, next.recovery.Lease.FencingToken = "lease_next", 3
	next.recovery.Attempts = []tracker.NativeAttempt{{Status: "failed", NativeRunData: tracker.NativeRunData{AttemptID: "attempt_failed_resume", MachineID: "machine"}, Checkpoint: previous.checkpoint}}
	request.Execution, request.ResumeState, request.RetryMode = next, store.AgentResumeState{}, RetryModeFresh
	request.RecoveryAttemptID = request.WorkAttemptID
	request.WorkAttemptID, request.Generation = 1159, 4
	_, err = runner.Run(t.Context(), request)
	if err != nil {
		t.Fatalf("Run() error = %v, want fresh fallback success", err)
	}
	if len(agentBackend.requests) != 2 {
		t.Fatalf("backend requests = %d, want resume and fresh", len(agentBackend.requests))
	}
	if !strings.HasPrefix(agentBackend.requests[0].Prompt, orphanResumePrompt) {
		t.Fatalf("resume prompt = %q", agentBackend.requests[0].Prompt)
	}
	if agentBackend.requests[1].Prompt == orphanResumePrompt || !strings.Contains(agentBackend.requests[1].Prompt, "Implement the issue") {
		t.Fatalf("fresh fallback prompt = %q, want full prompt", agentBackend.requests[1].Prompt)
	}
	if sessionStore.startCalls != 2 || sessionStore.started.ResumedFromSessionID != 0 || sessionStore.finished.ResumedFromSessionID != 0 {
		t.Fatalf("new Hub attempt inherited failed resume provenance: start=%+v finish=%+v", sessionStore.started, sessionStore.finished)
	}
}

func TestRunnerRunFallsBackFreshWhenResumeFails(t *testing.T) {
	t.Parallel()

	startedAt := time.Date(2026, 7, 2, 16, 30, 0, 0, time.UTC)
	workspaceBackend := &fakeWorkspaceBackend{
		info: workspace.Info{Path: t.TempDir(), Key: "issue-859", Branch: "detent/issue-859"},
	}
	agentBackend := &resumeFallbackAgentBackend{}
	sessionStore := &fakeSessionStore{
		sessionID: 860,
		resumeState: store.AgentResumeState{
			DetentSessionID:   100,
			ProviderThreadID:  "thread-old",
			ProviderSessionID: "session-old",
		},
	}

	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow: config.Workflow{
			Config: config.Config{
				Agent: config.Agent{ExperimentalThreadResume: true},
			},
			Prompt: "Work",
		},
		Workspace:    workspaceBackend,
		AgentBackend: agentBackend,
		Store:        sessionStore,
		Now:          newFakeClock(startedAt, startedAt.Add(time.Second)).Now,
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	result, err := runner.Run(context.Background(), RunRequest{
		Issue: connector.Issue{
			ID:            "issue-859",
			Identifier:    "digitaldrywood/detent#859",
			Title:         "Thread resume spike",
			ModelOverride: "gpt-5-codex",
			PullRequest:   &connector.PullRequest{Number: 42, HeadSHA: "head-current", BaseSHA: "base-current"},
		},
		DispatchSourceState: "Rework",
		StartedAt:           startedAt,
	})
	if err != nil {
		t.Fatalf("Run() error = %v, want fresh fallback success", err)
	}
	if result.FinalState != FinalStateCompleted {
		t.Fatalf("FinalState = %q, want completed", result.FinalState)
	}
	if sessionStore.resumeLookups != 1 {
		t.Fatalf("resume lookups = %d, want 1", sessionStore.resumeLookups)
	}
	if sessionStore.resumeLookup.AgentRole != RoleCode {
		t.Fatalf("resume lookup role = %q, want code", sessionStore.resumeLookup.AgentRole)
	}
	if len(agentBackend.requests) != 2 {
		t.Fatalf("backend requests = %d, want resumed attempt plus fresh fallback", len(agentBackend.requests))
	}
	if agentBackend.requests[0].Resume.ThreadID != "thread-old" || agentBackend.requests[0].Resume.SessionID != "session-old" {
		t.Fatalf("first request resume = %#v, want stored resume IDs", agentBackend.requests[0].Resume)
	}
	if !agentResumeEmpty(agentBackend.requests[1].Resume) {
		t.Fatalf("second request resume = %#v, want fresh fallback", agentBackend.requests[1].Resume)
	}
	if sessionStore.finished.ProviderThreadID != "thread-fresh" || sessionStore.finished.ProviderSessionID != "session-fresh" {
		t.Fatalf("SessionFinish provider IDs = %#v, want fresh IDs", sessionStore.finished)
	}
	if sessionStore.finished.ResumedFromSessionID != 0 {
		t.Fatalf("SessionFinish.ResumedFromSessionID = %d, want 0 after fallback", sessionStore.finished.ResumedFromSessionID)
	}
}

func TestRunnerRunDoesNotFallbackFreshForCapacityError(t *testing.T) {
	t.Parallel()

	startedAt := time.Date(2026, 7, 10, 1, 55, 0, 0, time.UTC)
	workspaceBackend := &fakeWorkspaceBackend{
		info: workspace.Info{Path: t.TempDir(), Key: "issue-1142", Branch: "detent/issue-1142"},
	}
	agentBackend := &resumeCapacityAgentBackend{resetAt: startedAt.Add(44 * time.Minute)}
	sessionStore := &fakeSessionStore{
		sessionID: 1142,
		resumeState: store.AgentResumeState{
			DetentSessionID:   100,
			ProviderThreadID:  "thread-old",
			ProviderSessionID: "session-old",
		},
	}

	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow: config.Workflow{
			Config: config.Config{
				Agent: config.Agent{ExperimentalThreadResume: true},
			},
			Prompt: "Work",
		},
		Workspace:    workspaceBackend,
		AgentBackend: agentBackend,
		Store:        sessionStore,
		Now:          newFakeClock(startedAt, startedAt.Add(time.Second)).Now,
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	_, err = runner.Run(t.Context(), RunRequest{
		Issue: connector.Issue{
			ID:            "issue-1142",
			Identifier:    "digitaldrywood/detent#1142",
			Title:         "Capacity outage",
			ModelOverride: "gpt-5-codex",
			PullRequest:   &connector.PullRequest{Number: 42, HeadSHA: "head-current", BaseSHA: "base-current"},
		},
		DispatchSourceState: "Rework",
		StartedAt:           startedAt,
	})
	if !IsCapacityError(err) {
		t.Fatalf("Run() error = %v, want capacity error", err)
	}
	if len(agentBackend.requests) != 1 {
		t.Fatalf("backend requests = %d, want one capacity probe without fresh fallback", len(agentBackend.requests))
	}
}

func TestRunnerRunDoesNotFallbackAfterResumedTurnStarts(t *testing.T) {
	t.Parallel()

	startedAt := time.Date(2026, 7, 2, 16, 45, 0, 0, time.UTC)
	workspaceBackend := &fakeWorkspaceBackend{
		info: workspace.Info{Path: t.TempDir(), Key: "issue-859", Branch: "detent/issue-859"},
	}
	agentBackend := &resumeStartedFailureAgentBackend{}
	sessionStore := &fakeSessionStore{
		sessionID: 861,
		resumeState: store.AgentResumeState{
			DetentSessionID:   100,
			ProviderThreadID:  "thread-old",
			ProviderSessionID: "session-old",
		},
	}

	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow: config.Workflow{
			Config: config.Config{
				Agent: config.Agent{ExperimentalThreadResume: true},
			},
			Prompt: "Work",
		},
		Workspace:    workspaceBackend,
		AgentBackend: agentBackend,
		Store:        sessionStore,
		Now:          newFakeClock(startedAt, startedAt.Add(time.Second)).Now,
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	result, err := runner.Run(context.Background(), RunRequest{
		Issue: connector.Issue{
			ID:            "issue-859",
			Identifier:    "digitaldrywood/detent#859",
			Title:         "Thread resume spike",
			ModelOverride: "gpt-5-codex",
			PullRequest:   &connector.PullRequest{Number: 42, HeadSHA: "head-current", BaseSHA: "base-current"},
		},
		DispatchSourceState: "Rework",
		StartedAt:           startedAt,
	})
	if err == nil {
		t.Fatal("Run() error = nil, want resumed turn failure")
	}
	if !result.TurnStarted {
		t.Fatal("RunResult.TurnStarted = false, want provider turn evidence")
	}
	if len(agentBackend.requests) != 1 {
		t.Fatalf("backend requests = %d, want no fresh fallback after turn start", len(agentBackend.requests))
	}
	if agentBackend.requests[0].Resume.ThreadID != "thread-old" || agentBackend.requests[0].Resume.SessionID != "session-old" {
		t.Fatalf("request resume = %#v, want stored resume IDs", agentBackend.requests[0].Resume)
	}
	if sessionStore.finished.FinalState != FinalStateFailed {
		t.Fatalf("SessionFinish.FinalState = %q, want failed", sessionStore.finished.FinalState)
	}
	if sessionStore.finished.ResumedFromSessionID != 100 {
		t.Fatalf("SessionFinish.ResumedFromSessionID = %d, want resumed source", sessionStore.finished.ResumedFromSessionID)
	}
}

func TestRunnerRunCompletesSuccessfulTurnWithCleanupError(t *testing.T) {
	t.Parallel()

	workspacePath := t.TempDir()
	var logs bytes.Buffer
	sessionStore := &fakeSessionStore{sessionID: 970}
	codexClient := &fakeCodexClient{
		updates: []AgentUpdate{
			{Type: AgentUpdateTurnStarted, ThreadID: "thread-970", TurnID: "turn-1"},
			{Type: AgentUpdateTurnCompleted, ThreadID: "thread-970", TurnID: "turn-1", Status: "completed"},
		},
		result: AgentTurnResult{ThreadID: "thread-970", TurnID: "turn-1", SessionID: "thread-970-turn-1"},
		err:    NewAgentTurnCleanupError(errors.New("close codex app-server transport: operation not permitted")),
	}
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow: config.Workflow{Config: config.Config{}},
		Workspace: &fakeWorkspaceBackend{
			info: workspace.Info{Path: workspacePath, Key: "issue-970", Branch: "detent/issue-970"},
		},
		AgentBackend: codexClient,
		Store:        sessionStore,
		Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{
			Level: slog.LevelDebug,
		})),
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	result, err := runner.Run(context.Background(), RunRequest{
		Issue: connector.Issue{
			ID:         "issue-970",
			Identifier: "digitaldrywood/detent#970",
			Title:      "Handle stale successful CI checks",
			State:      "Todo",
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.FinalState != FinalStateCompleted {
		t.Fatalf("FinalState = %q, want completed", result.FinalState)
	}
	if sessionStore.finished.FinalState != FinalStateCompleted {
		t.Fatalf("SessionFinish.FinalState = %q, want completed", sessionStore.finished.FinalState)
	}

	logText := logs.String()
	if !strings.Contains(logText, "cleanup_error") || !strings.Contains(logText, "operation not permitted") {
		t.Fatalf("logs missing cleanup warning:\n%s", logText)
	}
	if strings.Contains(logText, "outcome=failed") {
		t.Fatalf("logs reported failed outcome for cleanup-only error:\n%s", logText)
	}
}

func TestRunnerAuditRetainsWorkerScratchUntilLaterProcessReapSucceeds(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name      string
		workerErr error
		scanErr   error
	}{
		{name: "worker remains alive", workerErr: errors.New("process group remained alive")},
		{name: "artifact scan deadline", scanErr: context.DeadlineExceeded},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			auditRoot := t.TempDir()
			startedAt := time.Date(2026, 8, 27, 12, 40, 0, 0, time.UTC)
			identity := procgroup.Identity{PID: 17626, GroupID: 17626, StartedAt: startedAt}
			backend := &fakeCodexClient{
				updates: []AgentUpdate{
					{Type: AgentUpdateProcessStarted, WorkerProcess: identity},
					{Type: AgentUpdateMessageDelta, Delta: `{"verdict":"pass","summary":"No actionable security findings.","findings":[]}`},
				},
				result: AgentTurnResult{AuthenticationMode: securityaudit.AuthenticationSubscription},
			}
			const sessionID = int64(2011)
			sessionStore := &scratchReapSessionStore{
				fakeSessionStore: &fakeSessionStore{sessionID: sessionID},
				process: store.WorkerProcess{
					SessionID: sessionID,
					WorkerProcessIdentity: store.WorkerProcessIdentity{
						PID:       identity.PID,
						GroupID:   identity.GroupID,
						StartedAt: identity.StartedAt,
					},
				},
			}
			reapErr := tt.workerErr
			scanErr := tt.scanErr
			artifactReaps := 0
			scratchPresentDuringReap := false
			runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
				SecurityAuditRoot: auditRoot,
				Workflow: config.Workflow{Config: config.Config{
					Gate: gate.Config{SecurityAudit: gate.SecurityAuditConfig{Enabled: true}},
					Agents: config.Agents{
						Backends: []config.AgentBackend{{ID: "codex", Kind: config.AgentBackendCodex, Protocol: "app-server", Command: "codex app-server"}},
						Routes:   []config.AgentRoute{{Name: "default", Backend: "codex", Default: true}},
					},
				}},
				Workspace:     &fakeWorkspaceBackend{},
				AgentBackends: map[string]AgentBackend{"codex": backend},
				Store:         sessionStore,
				ReapWorkerProcess: func(_ context.Context, got procgroup.Identity, _ time.Duration) (procgroup.TerminationOutcome, error) {
					if got != identity {
						t.Fatalf("worker identity = %#v, want %#v", got, identity)
					}
					_, statErr := os.Stat(backend.request.TempDir)
					scratchPresentDuringReap = statErr == nil
					return procgroup.TerminationOutcomeTerminated, reapErr
				},
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}

			runner.reapArtifactProcesses = func(ctx context.Context, root, path string, grace time.Duration) (int, error) {
				artifactReaps++
				if root != auditRoot || path != backend.request.Workspace {
					t.Fatalf("artifact reap paths = %q, %q, want %q, %q", root, path, auditRoot, backend.request.Workspace)
				}
				if ctx.Err() != nil || grace != runner.workerReapGrace {
					t.Fatalf("artifact reap context = %v, grace = %v", ctx.Err(), grace)
				}
				if _, err := os.Stat(backend.request.TempDir); err != nil {
					t.Fatalf("scratch missing during artifact reap: %v", err)
				}
				return 0, scanErr
			}

			snapshot := securityaudit.Snapshot{
				ProjectID:        "detent",
				IssueID:          "issue-2011",
				Identifier:       "digitaldrywood/detent#2011",
				IssueURL:         "https://github.test/digitaldrywood/detent/issues/2011",
				IssueTitle:       "Retain worker scratch through process reaping",
				IssueDescription: "Worker scratch must outlive provider descendants.",
				Repository:       "digitaldrywood/detent",
				PRNumber:         2012,
				PRTitle:          "Retain worker scratch through process reaping",
				BaseSHA:          "base-1",
				HeadSHA:          "head-1",
				Diff:             "diff --git a/internal/runner/agent.go b/internal/runner/agent.go",
			}
			_, err = runner.Audit(t.Context(), SecurityAuditRequest{
				Issue:    connector.Issue{ID: snapshot.IssueID, Identifier: snapshot.Identifier},
				Snapshot: snapshot,
			})
			if !errors.Is(err, ErrWorkerProcessReap) || (tt.workerErr != nil && !errors.Is(err, tt.workerErr)) || (tt.scanErr != nil && !errors.Is(err, tt.scanErr)) {
				t.Fatalf("Audit() error = %v, want worker process reap failure", err)
			}
			if !scratchPresentDuringReap {
				t.Fatal("worker scratch was removed before process reaping")
			}
			if _, err := os.Stat(backend.request.TempDir); err != nil {
				t.Fatalf("worker scratch stat error after reap failure = %v", err)
			}

			if artifactReaps != 1 || len(sessionStore.reaps) != 0 {
				t.Fatalf("failed audit artifact reaps = %d, recorded reaps = %v", artifactReaps, sessionStore.reaps)
			}

			reapErr = nil
			scanErr = context.DeadlineExceeded
			issue := connector.Issue{ID: snapshot.IssueID, Identifier: snapshot.Identifier}
			if err := runner.reapSessionWorkerProcess(t.Context(), sessionID, issue, "startup"); !errors.Is(err, scanErr) {
				t.Fatalf("later failed scan error = %v, want %v", err, scanErr)
			}
			if _, err := os.Stat(backend.request.TempDir); err != nil {
				t.Fatalf("scratch missing after later failed scan: %v", err)
			}
			if artifactReaps != 2 || len(sessionStore.reaps) != 0 {
				t.Fatalf("failed retry artifact reaps = %d, recorded reaps = %v", artifactReaps, sessionStore.reaps)
			}

			scanErr = nil
			if err := runner.reapSessionWorkerProcess(t.Context(), sessionID, issue, "startup"); err != nil {
				t.Fatalf("reapSessionWorkerProcess() later error = %v", err)
			}
			if _, err := os.Stat(backend.request.Workspace); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("audit workspace stat error after later reap = %v, want not exist", err)
			}
			if artifactReaps != 3 || len(sessionStore.reaps) != 1 {
				t.Fatalf("successful retry artifact reaps = %d, recorded reaps = %v", artifactReaps, sessionStore.reaps)
			}
		})
	}
}

func TestCleanupSessionWorkerArtifactsRetriesENOTEMPTY(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		failures  int
		failure   error
		wantCalls int
		wantWaits []time.Duration
		wantErr   bool
	}{
		{name: "first attempt succeeds", wantCalls: 1},
		{
			name:      "ENOTEMPTY self heals",
			failures:  2,
			failure:   &os.PathError{Op: "unlinkat", Path: "node-compile-cache", Err: syscall.ENOTEMPTY},
			wantCalls: 3,
			wantWaits: []time.Duration{10 * time.Millisecond, 20 * time.Millisecond},
		},
		{
			name:      "ENOTEMPTY exhausts bound",
			failures:  4,
			failure:   &os.PathError{Op: "unlinkat", Path: "node-compile-cache", Err: syscall.ENOTEMPTY},
			wantCalls: 4,
			wantWaits: []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond},
			wantErr:   true,
		},
		{
			name:      "permission failure is not retried",
			failures:  1,
			failure:   &os.PathError{Op: "unlinkat", Path: "node-compile-cache", Err: syscall.EPERM},
			wantCalls: 1,
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			calls := 0
			var waits []time.Duration
			runner := &Runner{
				cleanupWorkerArtifacts: func(_ context.Context, root, path string) error {
					calls++
					if root != "/workspace" || path != "/workspace/.detent/tmp" {
						t.Fatalf("cleanup paths = %q, %q", root, path)
					}
					if calls <= tt.failures {
						return tt.failure
					}
					return nil
				},
				waitWorkerArtifactCleanup: func(_ context.Context, delay time.Duration) error {
					waits = append(waits, delay)
					return nil
				},
			}

			attempts, err := runner.cleanupSessionWorkerArtifacts(t.Context(), "/workspace", "/workspace/.detent/tmp")
			if (err != nil) != tt.wantErr {
				t.Fatalf("cleanupSessionWorkerArtifacts() error = %v, want error %v", err, tt.wantErr)
			}
			if attempts != tt.wantCalls || calls != tt.wantCalls {
				t.Fatalf("cleanup attempts = %d, calls = %d, want %d", attempts, calls, tt.wantCalls)
			}
			if !reflect.DeepEqual(waits, tt.wantWaits) {
				t.Fatalf("cleanup waits = %v, want %v", waits, tt.wantWaits)
			}
		})
	}
}

func TestReapSessionWorkerProcessArtifactCleanupFailureIsWarning(t *testing.T) {
	t.Parallel()

	startedAt := time.Date(2026, 9, 2, 14, 30, 0, 0, time.UTC)
	const sessionID = int64(2082)
	cleanupPath := filepath.Join("workspace", ".detent", "tmp")
	sessionStore := &scratchReapSessionStore{
		fakeSessionStore: &fakeSessionStore{},
		process: store.WorkerProcess{
			SessionID: sessionID,
			WorkerProcessIdentity: store.WorkerProcessIdentity{
				PID:       2082,
				GroupID:   2082,
				StartedAt: startedAt,
			},
			CleanupRoot: "workspace",
			CleanupPath: cleanupPath,
		},
	}
	var logs bytes.Buffer
	runner := &Runner{
		now:             time.Now,
		logger:          slog.New(slog.NewTextHandler(&logs, nil)),
		store:           sessionStore,
		workerReapGrace: time.Second,
		reapWorkerProcess: func(_ context.Context, identity procgroup.Identity, _ time.Duration) (procgroup.TerminationOutcome, error) {
			if identity.PID != 2082 || identity.GroupID != 2082 || !identity.StartedAt.Equal(startedAt) {
				t.Fatalf("worker identity = %#v", identity)
			}
			return procgroup.TerminationOutcomeTerminated, nil
		},
		cleanupWorkerArtifacts: func(_ context.Context, root, path string) error {
			if root != "workspace" || path != cleanupPath {
				t.Fatalf("cleanup paths = %q, %q", root, path)
			}
			return &os.PathError{Op: "unlinkat", Path: path, Err: syscall.ENOTEMPTY}
		},
		waitWorkerArtifactCleanup: func(context.Context, time.Duration) error { return nil },
	}

	issue := connector.Issue{
		ID:         "issue-2082",
		Identifier: "digitaldrywood/detent#2082",
	}
	if err := runner.reapSessionWorkerProcess(t.Context(), sessionID, issue, "turn_completed"); err != nil {
		t.Fatalf("reapSessionWorkerProcess() error = %v", err)
	}
	if len(sessionStore.reaps) != 1 {
		t.Fatalf("recorded reaps = %v, want one", sessionStore.reaps)
	}
	for _, want := range []string{
		"level=INFO",
		"event=worker_process_reap_decision",
		"level=WARN",
		"event=worker_artifact_cleanup_failed",
		"detent_session_id=2082",
		"path=" + cleanupPath,
		"attempts=4",
		"directory not empty",
	} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("logs = %q, want %q", logs.String(), want)
		}
	}
}

func TestRunnerRunKeepsSuccessfulOutcomeAfterArtifactCleanupFailure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		request func() RunRequest
	}{
		{
			name: "implementation worker",
			request: func() RunRequest {
				return RunRequest{
					Issue: connector.Issue{
						ID:         "issue-2082",
						Identifier: "digitaldrywood/detent#2082",
						Title:      "Preserve completed worker outcome",
						State:      "In Progress",
					},
				}
			},
		},
		{
			name: "scheduled backlog admission",
			request: func() RunRequest {
				return RunRequest{
					Issue: connector.Issue{ID: "admission-detent", Identifier: "detent/admission", State: "Admission"},
					Mode:  RunModeRoutine,
					Admission: &AdmissionRequest{
						TargetState:     "Todo",
						CriteriaSection: "Admission criteria",
						CriteriaText:    "- **Evidence** — Require reproducible evidence.",
						Dimensions: []AdmissionDimension{{
							Name: "Evidence",
							Text: "Require reproducible evidence.",
						}},
						EffortSection:  "Issue effort selection",
						EffortText:     "- `high` — standard feature work.",
						AllowedEfforts: []string{"high"},
						Candidates: []AdmissionCandidate{{
							ID:          "issue-candidate",
							Identifier:  "digitaldrywood/detent#2083",
							Title:       "Candidate",
							Description: "Ready for evaluation.",
						}},
					},
				}
			},
		},
	}

	scanErr := errors.New("scan workspace processes: signal: killed")
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			for _, reapTest := range []struct {
				name string
				err  error
			}{
				{name: "successful workspace reap"},
				{name: "failed workspace scan", err: scanErr},
			} {
				t.Run(reapTest.name, func(t *testing.T) {
					t.Parallel()

					workspacePath := t.TempDir()
					startedAt := time.Date(2026, 9, 2, 15, 0, 0, 0, time.UTC)
					identity := procgroup.Identity{PID: 2082, GroupID: 2082, StartedAt: startedAt}
					const sessionID = int64(2082)
					sessionStore := &scratchReapSessionStore{
						fakeSessionStore: &fakeSessionStore{sessionID: sessionID},
						process: store.WorkerProcess{
							SessionID: sessionID,
							WorkerProcessIdentity: store.WorkerProcessIdentity{
								PID:       identity.PID,
								GroupID:   identity.GroupID,
								StartedAt: identity.StartedAt,
							},
						},
					}
					backend := &fakeCodexClient{
						updates: []AgentUpdate{{Type: AgentUpdateProcessStarted, WorkerProcess: identity}},
						result:  AgentTurnResult{ThreadID: "thread-2082", TurnID: "turn-1", SessionID: "thread-2082-turn-1"},
					}
					var logs bytes.Buffer
					workspaceReaps := 0
					cleanupCalls := 0
					runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
						Workflow: config.Workflow{Config: config.Config{}},
						Workspace: &fakeWorkspaceBackend{
							info: workspace.Info{Path: workspacePath, Key: "issue-2082", Branch: "detent/issue-2082"},
						},
						AgentBackend: backend,
						Store:        sessionStore,
						Logger:       slog.New(slog.NewTextHandler(&logs, nil)),
						ReapWorkspaceProcesses: func(ctx context.Context, path string, _ time.Duration) (int, error) {
							workspaceReaps++
							if path != backend.request.TempDir {
								t.Fatalf("reaped scratch = %q, want %q", path, backend.request.TempDir)
							}
							if err := ctx.Err(); err != nil {
								t.Fatalf("workspace reap context error = %v", err)
							}
							return 0, reapTest.err
						},
						ReapWorkerProcess: func(_ context.Context, got procgroup.Identity, _ time.Duration) (procgroup.TerminationOutcome, error) {
							if got != identity {
								t.Fatalf("worker identity = %#v, want %#v", got, identity)
							}
							return procgroup.TerminationOutcomeTerminated, nil
						},
					})
					if err != nil {
						t.Fatalf("NewRunner() error = %v", err)
					}
					runner.cleanupWorkerArtifacts = func(_ context.Context, root, path string) error {
						cleanupCalls++
						if root != backend.request.Workspace || path != backend.request.TempDir {
							t.Fatalf("cleanup paths = %q, %q", root, path)
						}
						return &os.PathError{Op: "unlinkat", Path: path, Err: syscall.ENOTEMPTY}
					}
					runner.waitWorkerArtifactCleanup = func(context.Context, time.Duration) error { return nil }

					result, err := runner.Run(t.Context(), tt.request())
					if workspaceReaps != 1 {
						t.Fatalf("workspace reaps = %d, want 1", workspaceReaps)
					}
					if reapTest.err != nil {
						if err != nil || result.FinalState != FinalStateCompleted || sessionStore.finished.FinalState != FinalStateCompleted {
							t.Fatalf("cleanup failure changed successful work: error=%v result=%q session=%q", err, result.FinalState, sessionStore.finished.FinalState)
						}
						if !strings.Contains(logs.String(), "attribution=instance") || !strings.Contains(logs.String(), reapTest.err.Error()) {
							t.Fatalf("cleanup failure lost instance evidence: %s", logs.String())
						}
						if cleanupCalls != 0 || len(sessionStore.reaps) != 0 {
							t.Fatalf("scan failure cleanup calls = %d, reaps = %v, want no cleanup or recorded reaps", cleanupCalls, sessionStore.reaps)
						}
						return
					}
					if err != nil {
						t.Fatalf("Run() error = %v", err)
					}
					if result.FinalState != FinalStateCompleted || sessionStore.finished.FinalState != FinalStateCompleted {
						t.Fatalf("final states = result %q, session %q, want completed", result.FinalState, sessionStore.finished.FinalState)
					}
					if len(sessionStore.reaps) != 1 {
						t.Fatalf("recorded reaps = %v, want one", sessionStore.reaps)
					}
					if got := logs.String(); !strings.Contains(got, "event=worker_artifact_cleanup_failed") || !strings.Contains(got, "directory not empty") {
						t.Fatalf("logs missing artifact cleanup warning:\n%s", got)
					}
				})
			}
		})
	}
}

func TestRunnerRunUsesFreshContextForAfterRunCleanup(t *testing.T) {
	t.Parallel()

	workspaceBackend := &fakeWorkspaceBackend{
		info: workspace.Info{Path: t.TempDir(), Key: "issue-22", Branch: "detent/issue-22"},
	}
	ctx, cancel := context.WithCancel(context.Background())
	codexClient := &cancelingCodexClient{cancel: cancel}

	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow:     config.Workflow{Config: config.Config{}},
		Workspace:    workspaceBackend,
		AgentBackend: codexClient,
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	_, err = runner.Run(ctx, RunRequest{
		Issue: connector.Issue{
			ID:         "issue-22",
			Identifier: "digitaldrywood/detent#22",
			Title:      "Add runner",
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context canceled", err)
	}
	if !workspaceBackend.afterRun {
		t.Fatal("AfterRun was not called")
	}
	if workspaceBackend.afterRunErr != nil {
		t.Fatalf("AfterRun context error = %v, want nil", workspaceBackend.afterRunErr)
	}
}

func TestRunnerReapWorkspaceUsesWorkspaceIssueCleanup(t *testing.T) {
	t.Parallel()
	cacheRoot := t.TempDir()
	cache, cacheErr := toolcache.NewManaged(t.Context(), cacheRoot, filepath.Join(cacheRoot, "runtime.db"))
	if cacheErr != nil {
		t.Fatal(cacheErr)
	}

	workspaceBackend := &fakeWorkspaceBackend{
		cleanupResult: workspace.CleanupResult{Worktrees: 1, Branches: 1, Processes: 2},
	}
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		BuildCache:   cache,
		Workflow:     config.Workflow{Config: config.Config{}},
		Workspace:    workspaceBackend,
		AgentBackend: &fakeCodexClient{},
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	result, err := runner.ReapWorkspace(context.Background(), connector.Issue{
		ID:         "issue-311",
		Identifier: "digitaldrywood/detent#311",
		BranchName: "detent/digitaldrywood_detent_311",
	})
	if err != nil {
		t.Fatalf("ReapWorkspace() error = %v", err)
	}

	if workspaceBackend.cleanupCache != cacheRoot {
		t.Fatalf("cleanup did not use managed cache: %q", workspaceBackend.cleanupCache)
	}

	if result.Worktrees != 1 || result.Branches != 1 || result.Processes != 2 {
		t.Fatalf("ReapWorkspace() result = %#v, want 1 worktree, 1 branch, 2 processes", result)
	}
	if workspaceBackend.cleanupIssue.ProjectID != "default" ||
		workspaceBackend.cleanupIssue.ID != "issue-311" ||
		workspaceBackend.cleanupIssue.Identifier != "digitaldrywood/detent#311" ||
		workspaceBackend.cleanupIssue.BranchName != "detent/digitaldrywood_detent_311" {
		t.Fatalf("CleanupIssue() issue = %#v", workspaceBackend.cleanupIssue)
	}
}

func TestRunnerReconcileWorkspacesUsesResidualReconciler(t *testing.T) {
	t.Parallel()
	cacheRoot := t.TempDir()
	cache, cacheErr := toolcache.NewManaged(t.Context(), cacheRoot, filepath.Join(cacheRoot, "runtime.db"))
	if cacheErr != nil {
		t.Fatal(cacheErr)
	}

	workspaceBackend := &fakeResidualWorkspaceBackend{
		fakeWorkspaceBackend: &fakeWorkspaceBackend{},
		result: workspace.ReconcileResult{
			Removed:       1,
			ActiveSkipped: 2,
			CompletedPaths: []string{
				"/workspaces/removed",
			},
			Failures: []workspace.CleanupFailure{{Path: "/workspaces/residual", Error: "permission denied"}},
		},
	}
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		BuildCache:   cache,
		Workflow:     config.Workflow{Config: config.Config{}},
		Workspace:    workspaceBackend,
		AgentBackend: &fakeCodexClient{},
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}
	active := []connector.Issue{{ID: "issue-2140", Identifier: "digitaldrywood/detent#2140", Metadata: map[string]string{"workspace_cleanup_running": "true"}}}

	result, err := runner.ReconcileWorkspaces(t.Context(), active)
	if err != nil {
		t.Fatalf("ReconcileWorkspaces() error = %v", err)
	}
	if workspaceBackend.cache != cacheRoot {
		t.Fatalf("cleanup did not use managed cache: %q", workspaceBackend.cache)
	}

	if result.Removed != 1 || result.ActiveSkipped != 2 || len(result.CompletedPaths) != 1 || result.CompletedPaths[0] != "/workspaces/removed" || len(result.Failures) != 1 {
		t.Fatalf("ReconcileWorkspaces() = %+v", result)
	}
	if len(workspaceBackend.active) != 1 || !workspaceBackend.active[0].CleanupInUse || workspaceBackend.active[0].ProjectID != "default" || workspaceBackend.active[0].Identifier != active[0].Identifier {
		t.Fatalf("ReconcileResiduals() active issues = %+v", workspaceBackend.active)
	}
}

func TestRunnerReapSquashLandedWorkspace(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		evidence      string
		pullState     string
		laterCommit   bool
		wantPreserved bool
	}{
		{name: "hub landed metadata", evidence: "hub"},
		{name: "cached merged pull request with deleted branch", evidence: "pull", pullState: "MERGED", wantPreserved: true},
		{name: "verified merged PR", evidence: "verified"},
		{name: "closed unmerged pull request", evidence: "pull", pullState: "CLOSED", wantPreserved: true},
		{name: "work after merged pull request", evidence: "pull", pullState: "MERGED", laterCommit: true, wantPreserved: true},
		{name: "no landing evidence", wantPreserved: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			source := initRunnerSourceRepo(t)
			remote := filepath.Join(t.TempDir(), "remote.git")
			runRunnerGit(t, source, "init", "--bare", remote)
			runRunnerGit(t, source, "remote", "add", "origin", remote)
			runRunnerGit(t, source, "push", "-u", "origin", "main")
			runRunnerGit(t, remote, "symbolic-ref", "HEAD", "refs/heads/main")
			backend, err := workspace.NewLocalGit(workspace.LocalGitOptions{ProcessSource: emptyProcessSource, Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: source, AutoBranch: true})
			if err != nil {
				t.Fatal(err)
			}
			issue := connector.Issue{ID: "wi_1", Identifier: "repo#1", State: "Done", Closed: true}
			info, err := backend.Create(t.Context(), runworkspace.Issue("project", issue))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(info.Path, "delivered.txt"), []byte("delivered work\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			runRunnerGit(t, info.Path, "add", "delivered.txt")
			runRunnerGit(t, info.Path, "commit", "-m", "delivered work")
			landedHead := strings.TrimSpace(runRunnerGit(t, info.Path, "rev-parse", "HEAD"))
			runRunnerGit(t, info.Path, "push", "origin", "HEAD:refs/heads/"+info.Branch)
			runRunnerGit(t, source, "fetch", "origin")
			runRunnerGit(t, source, "merge", "--squash", info.Branch)
			runRunnerGit(t, source, "commit", "-m", "squash delivered work")
			runRunnerGit(t, source, "push", "origin", "main")
			runRunnerGit(t, source, "push", "origin", "--delete", info.Branch)
			switch tt.evidence {
			case "verified":
				issue.CleanupDeliveredHeadSHA = landedHead
			case "hub":
				issue.Metadata = map[string]string{"hub_landed_head_sha": landedHead}
			case "pull":
				issue.PullRequest = &connector.PullRequest{Number: 7, State: tt.pullState, HeadSHA: landedHead}
			}
			if tt.laterCommit {
				runRunnerGit(t, info.Path, "commit", "--allow-empty", "-m", "later work")
			}
			runner := &Runner{projectID: "project", workspace: backend}
			result, err := runner.ReapWorkspace(t.Context(), issue)
			if got := errors.Is(err, workspace.ErrWorkspacePreserved); got != tt.wantPreserved {
				t.Fatalf("ReapWorkspace() = %+v, %v; want preserved %t", result, err, tt.wantPreserved)
			}
			if tt.wantPreserved {
				if _, statErr := os.Stat(info.Path); statErr != nil {
					t.Fatalf("preserved workspace missing: %v", statErr)
				}
				return
			}
			if err != nil || result.Worktrees != 1 || result.Branches != 1 {
				t.Fatalf("ReapWorkspace() = %+v, %v", result, err)
			}
			reconciled, err := runner.ReconcileWorkspaces(t.Context(), nil)
			if err != nil || reconciled.Removed != 0 || len(reconciled.Failures) != 0 {
				t.Fatalf("ReconcileWorkspaces() = %+v, %v; want no cleanup failures", reconciled, err)
			}
		})
	}
}
