package runner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type stubResumeVerifyBackend struct {
	verifyErr error
	turnCalls int
}

func (b *stubResumeVerifyBackend) RunTurn(_ context.Context, _ AgentTurnRequest, onUpdate AgentUpdateHandler) (AgentTurnResult, error) {
	b.turnCalls++
	if onUpdate != nil {
		_ = onUpdate(AgentUpdate{
			Type:     AgentUpdateTurnCompleted,
			ThreadID: "11111111-1111-4111-8111-111111111111",
			TurnID:   "turn-1",
			Status:   FinalStateCompleted,
		})
	}
	return AgentTurnResult{
		ThreadID:  "11111111-1111-4111-8111-111111111111",
		SessionID: "11111111-1111-4111-8111-111111111111",
	}, nil
}

func (b *stubResumeVerifyBackend) VerifyResume(context.Context, AgentProcessRequest, AgentResume) error {
	return b.verifyErr
}

type stubSourceIterationExecution struct {
	prepareCalls int
}

func (*stubSourceIterationExecution) Guard(ctx context.Context) (context.Context, func(), error) {
	return ctx, func() {}, nil
}

func (*stubSourceIterationExecution) Validate(context.Context) error { return nil }

func (*stubSourceIterationExecution) Start(context.Context, tracker.NativeExecutionIdentity) error {
	return nil
}

func (*stubSourceIterationExecution) Checkpoint(context.Context, tracker.NativeCheckpoint) error {
	return nil
}

func (*stubSourceIterationExecution) Finish(context.Context, string) error { return nil }

func (*stubSourceIterationExecution) Recovery() tracker.NativeRecovery {
	return tracker.NativeRecovery{}
}

func (*stubSourceIterationExecution) SourceReview(context.Context) (NativeChange, error) {
	return NativeChange{ChangeID: "chg_1", VersionID: "ver_1", HeadSHA: "head_1"}, nil
}

func (e *stubSourceIterationExecution) PrepareSourceIteration(context.Context, tracker.NativeChangeReference) error {
	e.prepareCalls++
	return nil
}

func TestResumeVerifyFatalErrorsAbortCorrectionAndOrphanPaths(t *testing.T) {
	t.Parallel()

	ownershipErr := wrapProviderLaunchOwnershipError(errors.New("hub worker finish failed"))

	tests := []struct {
		name      string
		verifyErr error
		wantErr   error
	}{
		{
			name:      "reap failure",
			verifyErr: ErrWorkerProcessReap,
			wantErr:   ErrWorkerProcessReap,
		},
		{
			name:      "authority failure",
			verifyErr: ErrExecutionAuthorityUnavailable,
			wantErr:   ErrExecutionAuthorityUnavailable,
		},
		{
			name:      "ownership write failure",
			verifyErr: ownershipErr,
			wantErr:   ownershipErr,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			t.Run("review correction aborts without starting another turn", func(t *testing.T) {
				t.Parallel()

				info := workspace.Info{Path: t.TempDir()}
				source := &completedExecutionWorkspace{
					retainedExecutionWorkspace: retainedExecutionWorkspace{
						fakeWorkspaceBackend: &fakeWorkspaceBackend{
							info:           info,
							recoveryStates: []workspace.RecoveryState{{HeadSHA: "head"}},
						},
					},
				}
				backend := &stubResumeVerifyBackend{verifyErr: test.verifyErr}
				cfg := config.Config{}
				cfg.Tracker.Kind = config.TrackerHubNative
				cfg.Agents.Backends = []config.AgentBackend{{ID: "claude", Kind: config.AgentBackendClaudeCode, Command: "claude"}}
				cfg.Agents.Routes = []config.AgentRoute{{Name: "default", Role: RoleCode, Backend: "claude", Model: "fable", Default: true}}

				r, err := NewRunner(Dependencies{
					ProjectID:     "prj_example",
					ProcessSource: emptyProcessSource,
					Workflow:      config.Workflow{Config: cfg, Prompt: "Fix the issue"},
					Workspace:     source,
					AgentBackends: map[string]AgentBackend{"claude": backend},
				})
				if err != nil {
					t.Fatal(err)
				}

				execution := &stubSourceIterationExecution{}
				req := RunRequest{
					ProjectID: "prj_example",
					Issue:     connector.Issue{ID: "wi_review_reap", Identifier: "example-org/example-project#2278", Title: "Review reap"},
					Mode:      RunModeImplement,
					Execution: execution,
					reviewSource: func(_ context.Context, res *RunResult, _ *retainedReviewWorkspace) (string, error) {
						res.NativeChange = &NativeChange{ChangeID: "chg_1", VersionID: "ver_1", HeadSHA: "head_1", Changed: true}
						return "p1: fix the defect", nil
					},
				}

				_, err = r.Run(t.Context(), req)
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("Run() error = %v, want %v", err, test.wantErr)
				}
				if backend.turnCalls != 1 {
					t.Fatalf("turnCalls = %d, want 1 (no subsequent turn after correction verify failure)", backend.turnCalls)
				}
				if execution.prepareCalls != 0 {
					t.Fatalf("PrepareSourceIteration calls = %d, want 0", execution.prepareCalls)
				}
			})

			t.Run("source repair aborts without preparing another turn", func(t *testing.T) {
				t.Parallel()

				info := workspace.Info{Path: t.TempDir()}
				source := &completedExecutionWorkspace{
					retainedExecutionWorkspace: retainedExecutionWorkspace{
						fakeWorkspaceBackend: &fakeWorkspaceBackend{
							info:           info,
							recoveryStates: []workspace.RecoveryState{{HeadSHA: "head"}},
						},
					},
					validationExit:   1,
					validationOutput: "source.go:4:2: project gate failure",
				}
				cfg := config.Config{}
				cfg.Gate.Run = "make check"
				r, err := NewRunner(Dependencies{
					ProcessSource: emptyProcessSource,
					Workflow:      config.Workflow{Config: cfg},
					Workspace:     source,
					AgentBackend:  &fakeCodexClient{},
				})
				if err != nil {
					t.Fatal(err)
				}

				run := &runnerRun{
					r:              r,
					runWorkspace:   source,
					info:           info,
					workspaceIssue: workspace.Issue{PhaseSource: &tracker.NativePhaseReceipt{}},
					backend:        &stubResumeVerifyBackend{verifyErr: test.verifyErr},
					req: RunRequest{
						Execution:          &spooledRoundExecution{},
						artifactSpool:      &sourceArtifactSpool{},
						finalizeNativeWork: true,
						reviewSource:       func(context.Context, *RunResult, *retainedReviewWorkspace) (string, error) { return "", nil },
					},
				}
				execState := &agentTurnExecution{
					turnResult: AgentTurnResult{
						ThreadID:  "11111111-1111-4111-8111-111111111111",
						SessionID: "11111111-1111-4111-8111-111111111111",
					},
				}
				result := RunResult{TurnStarted: true, FinalState: FinalStateCompleted}
				verdictAttempted := false
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()

				_, _, continueRepair, repairErr := run.prepareAndHandleSourceRepair(ctx, ctx, ctx, execState, &result, nil, &verdictAttempted)
				if continueRepair {
					t.Fatal("prepareAndHandleSourceRepair() returned continueRepair=true, want false")
				}
				if !errors.Is(repairErr, test.wantErr) {
					t.Fatalf("prepareAndHandleSourceRepair() error = %v, want %v", repairErr, test.wantErr)
				}
			})

			t.Run("orphan preflight aborts without fresh fallback", func(t *testing.T) {
				t.Parallel()

				r, err := NewRunner(Dependencies{
					ProcessSource: emptyProcessSource,
					Workflow:      config.Workflow{Prompt: "Continue work"},
					Workspace:     &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}},
					AgentBackend:  &fakeCodexClient{},
				})
				if err != nil {
					t.Fatal(err)
				}

				run := &runnerRun{
					r:             r,
					workflow:      config.Workflow{Prompt: "Continue work"},
					mode:          RunModeImplement,
					role:          RoleCode,
					sessionModel:  "fable",
					backend:       &stubResumeVerifyBackend{verifyErr: test.verifyErr},
					backendConfig: config.AgentBackend{ID: "claude", Kind: config.AgentBackendClaudeCode},
					resumeState: store.AgentResumeState{
						Orphaned:          true,
						ProviderThreadID:  "11111111-1111-4111-8111-111111111111",
						ProviderSessionID: "11111111-1111-4111-8111-111111111111",
						RequestedModel:    "fable",
						AgentBackendID:    "claude",
						AgentBackendKind:  config.AgentBackendClaudeCode,
						AgentRole:         RoleCode,
					},
				}
				run.selection.BackendID = "claude"

				err = run.buildPromptAndVerifyOrphan(t.Context())
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("buildPromptAndVerifyOrphan() error = %v, want %v", err, test.wantErr)
				}
				if run.orphanRecoveryOutcome == store.OrphanRecoveryFresh {
					t.Fatal("buildPromptAndVerifyOrphan() fell back to OrphanRecoveryFresh on fatal verify error")
				}
			})
		})
	}
}
