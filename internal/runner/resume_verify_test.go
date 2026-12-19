package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
	"github.com/digitaldrywood/detent/internal/workspace/checkpoint"
)

type stubResumeVerifyBackend struct {
	verifyErr  error
	turnCalls  int
	beforeTurn func(AgentTurnRequest)
}

func (b *stubResumeVerifyBackend) RunTurn(_ context.Context, req AgentTurnRequest, onUpdate AgentUpdateHandler) (AgentTurnResult, error) {
	if b.beforeTurn != nil {
		b.beforeTurn(req)
	}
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
	recovery     *tracker.NativeRecoveryDecision
	observeErr   error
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

func (e *stubSourceIterationExecution) ObserveRuntime(_ context.Context, observation tracker.NativeRuntimeObservation) error {
	if observation.Recovery != nil {
		copyDecision := *observation.Recovery
		e.recovery = &copyDecision
		if e.observeErr != nil && strings.HasPrefix(observation.Recovery.Reason, "resume_unavailable") {
			return e.observeErr
		}
	}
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
					finalizationErr: fmt.Errorf("%w: source.go:4:2: finalization failure", checkpoint.ErrUnsafe),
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

				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()

				_, continueRepair, repairErr := run.prepareAndHandleSourceRepair(ctx, ctx, ctx, execState, &result, nil)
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

func TestCorrectionResumeUnavailableRecordsBoundedReasonBeforeFreshTurn(t *testing.T) {
	t.Parallel()

	longUnavailableErr := fmt.Errorf("%w: resume_target_not_found: %s", ErrAgentResumeUnavailable, strings.Repeat("x", maxResumeUnavailableReasonBytes))
	assertBoundedResumeTargetNotFound := func(t *testing.T, decision *tracker.NativeRecoveryDecision) {
		t.Helper()
		if decision == nil || decision.Action != "fresh_checkout" {
			t.Fatalf("recovery decision = %+v, want action=%q", decision, "fresh_checkout")
		}
		if !strings.HasPrefix(decision.Reason, "resume_unavailable: ") || !strings.Contains(decision.Reason, "resume_target_not_found") {
			t.Fatalf("recovery decision reason = %q, want prefix %q containing %q", decision.Reason, "resume_unavailable: ", "resume_target_not_found")
		}
		if len(decision.Reason) > maxResumeUnavailableReasonBytes || !strings.HasSuffix(decision.Reason, "...") {
			t.Fatalf("recovery decision reason = %q (len=%d), want truncated to <= %d bytes with ellipsis", decision.Reason, len(decision.Reason), maxResumeUnavailableReasonBytes)
		}
	}

	t.Run("review correction records bounded reason before fresh turn starts", func(t *testing.T) {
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
		execution := &stubSourceIterationExecution{}
		var observedBeforeFresh *tracker.NativeRecoveryDecision
		var freshTurnReq AgentTurnRequest
		backend := &stubResumeVerifyBackend{verifyErr: longUnavailableErr}
		backend.beforeTurn = func(req AgentTurnRequest) {
			if backend.turnCalls == 1 {
				freshTurnReq = req
				if execution.recovery != nil {
					copyDecision := *execution.recovery
					observedBeforeFresh = &copyDecision
				}
			}
		}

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

		reviewCalls := 0
		req := RunRequest{
			ProjectID: "prj_example",
			Issue:     connector.Issue{ID: "wi_review_fallback", Identifier: "example-org/example-project#2278", Title: "Review fallback"},
			Mode:      RunModeImplement,
			Execution: execution,
			reviewSource: func(_ context.Context, res *RunResult, _ *retainedReviewWorkspace) (string, error) {
				reviewCalls++
				if reviewCalls == 1 {
					res.NativeChange = &NativeChange{ChangeID: "chg_1", VersionID: "ver_1", HeadSHA: "head_1", Changed: true}
					return "p1: fix the defect", nil
				}
				return "", nil
			},
		}

		if _, err := r.Run(t.Context(), req); err != nil {
			t.Fatalf("Run() unexpected error = %v", err)
		}
		if backend.turnCalls != 2 {
			t.Fatalf("turnCalls = %d, want 2", backend.turnCalls)
		}
		if execution.prepareCalls != 1 {
			t.Fatalf("PrepareSourceIteration calls = %d, want 1", execution.prepareCalls)
		}
		if !agentResumeEmpty(freshTurnReq.Resume) {
			t.Fatalf("fresh review correction turn kept resume = %+v", freshTurnReq.Resume)
		}
		if !strings.Contains(freshTurnReq.Prompt, "Fix the issue") || !strings.Contains(freshTurnReq.Prompt, "p1: fix the defect") {
			t.Fatalf("fresh review correction prompt lost issue context or findings: %q", freshTurnReq.Prompt)
		}
		assertBoundedResumeTargetNotFound(t, observedBeforeFresh)
	})

	t.Run("review correction continues when optional recovery observation write fails", func(t *testing.T) {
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
		observeErr := errors.New("hub observe runtime failed")
		execution := &stubSourceIterationExecution{observeErr: observeErr}
		backend := &stubResumeVerifyBackend{verifyErr: longUnavailableErr}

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

		reviewCalls := 0
		req := RunRequest{
			ProjectID: "prj_example",
			Issue:     connector.Issue{ID: "wi_review_observe_err", Identifier: "example-org/example-project#2278", Title: "Review observe err"},
			Mode:      RunModeImplement,
			Execution: execution,
			reviewSource: func(_ context.Context, res *RunResult, _ *retainedReviewWorkspace) (string, error) {
				reviewCalls++
				if reviewCalls == 1 {
					res.NativeChange = &NativeChange{ChangeID: "chg_1", VersionID: "ver_1", HeadSHA: "head_1", Changed: true}
					return "p1: fix the defect", nil
				}
				return "", nil
			},
		}

		if _, err = r.Run(t.Context(), req); err != nil {
			t.Fatalf("Run() error = %v, want nil", err)
		}
		if backend.turnCalls != 2 {
			t.Fatalf("turnCalls = %d, want 2", backend.turnCalls)
		}
		if execution.prepareCalls != 1 {
			t.Fatalf("PrepareSourceIteration calls = %d, want 1", execution.prepareCalls)
		}
	})

	t.Run("review correction aborts when recovery observation reports stale lease", func(t *testing.T) {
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
		execution := &stubSourceIterationExecution{observeErr: ErrExecutionAuthorityUnavailable}
		backend := &stubResumeVerifyBackend{verifyErr: longUnavailableErr}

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

		req := RunRequest{
			ProjectID: "prj_example",
			Issue:     connector.Issue{ID: "wi_review_stale_lease", Identifier: "example-org/example-project#2279", Title: "Review stale lease"},
			Mode:      RunModeImplement,
			Execution: execution,
			reviewSource: func(_ context.Context, res *RunResult, _ *retainedReviewWorkspace) (string, error) {
				res.NativeChange = &NativeChange{ChangeID: "chg_1", VersionID: "ver_1", HeadSHA: "head_1", Changed: true}
				return "p1: fix the defect", nil
			},
		}

		_, err = r.Run(t.Context(), req)
		if !errors.Is(err, ErrExecutionAuthorityUnavailable) {
			t.Fatalf("Run() error = %v, want %v", err, ErrExecutionAuthorityUnavailable)
		}
		if backend.turnCalls != 1 {
			t.Fatalf("turnCalls = %d, want 1", backend.turnCalls)
		}
		if execution.prepareCalls != 0 {
			t.Fatalf("PrepareSourceIteration calls = %d, want 0", execution.prepareCalls)
		}
	})

	t.Run("project gate source repair records bounded reason before fresh turn", func(t *testing.T) {
		t.Parallel()

		info := workspace.Info{Path: t.TempDir()}
		source := &completedExecutionWorkspace{
			retainedExecutionWorkspace: retainedExecutionWorkspace{
				fakeWorkspaceBackend: &fakeWorkspaceBackend{
					info:           info,
					recoveryStates: []workspace.RecoveryState{{HeadSHA: "head"}},
				},
			},
			finalizationErr: fmt.Errorf("%w: source.go:4:2: finalization failure", checkpoint.ErrUnsafe),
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

		execution := &spooledRoundExecution{}
		run := &runnerRun{
			r:              r,
			runWorkspace:   source,
			info:           info,
			workspaceIssue: workspace.Issue{PhaseSource: &tracker.NativePhaseReceipt{}},
			backend:        &stubResumeVerifyBackend{verifyErr: longUnavailableErr},
			req: RunRequest{
				Execution:          execution,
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

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()

		_, continueRepair, repairErr := run.prepareAndHandleSourceRepair(ctx, ctx, ctx, execState, &result, nil)
		if repairErr != nil || !continueRepair {
			t.Fatalf("prepareAndHandleSourceRepair() = continue:%t err:%v, want true/nil", continueRepair, repairErr)
		}
		if !agentResumeEmpty(run.turnRequest.Resume) {
			t.Fatalf("fresh source repair turn kept resume = %+v", run.turnRequest.Resume)
		}
		assertBoundedResumeTargetNotFound(t, execution.runtime.Recovery)
	})
}

type roundDeadlineVerifyBackend struct {
	verifyErr  error
	firstErr   error
	turnCalls  int
	beforeTurn func(AgentTurnRequest)
}

func (b *roundDeadlineVerifyBackend) RunTurn(_ context.Context, req AgentTurnRequest, onUpdate AgentUpdateHandler) (AgentTurnResult, error) {
	if b.beforeTurn != nil {
		b.beforeTurn(req)
	}
	b.turnCalls++
	if !agentResumeEmpty(req.Resume) && errors.Is(b.verifyErr, ErrAgentResumeUnsupported) {
		return AgentTurnResult{}, ErrAgentResumeUnsupported
	}
	resume := AgentResume{
		ThreadID:  "11111111-1111-4111-8111-111111111111",
		SessionID: "11111111-1111-4111-8111-111111111111",
	}
	if b.turnCalls == 1 {
		if onUpdate != nil {
			_ = onUpdate(AgentUpdate{
				Type:     AgentUpdateTurnStarted,
				ThreadID: resume.ThreadID,
				TurnID:   "round-1",
			})
		}
		return AgentTurnResult{ThreadID: resume.ThreadID, SessionID: resume.SessionID}, b.firstErr
	}
	if onUpdate != nil {
		_ = onUpdate(AgentUpdate{
			Type:     AgentUpdateTurnCompleted,
			ThreadID: resume.ThreadID,
			TurnID:   "round-2",
			Status:   FinalStateCompleted,
		})
	}
	return AgentTurnResult{ThreadID: resume.ThreadID, SessionID: resume.SessionID}, nil
}

func (b *roundDeadlineVerifyBackend) VerifyResume(context.Context, AgentProcessRequest, AgentResume) error {
	return b.verifyErr
}

type roundDeadlineObserveExecution struct {
	deadlineRoundExecution
	observeErr error
}

func (e *roundDeadlineObserveExecution) ObserveRuntime(ctx context.Context, observation tracker.NativeRuntimeObservation) error {
	if e.observeErr != nil && observation.Recovery != nil && strings.HasPrefix(observation.Recovery.Reason, "resume_unavailable") {
		return e.observeErr
	}
	return e.deadlineRoundExecution.ObserveRuntime(ctx, observation)
}

func TestRoundDeadlineContinuationVerifiesResume(t *testing.T) {
	t.Parallel()

	const deadline = time.Minute
	ownershipErr := wrapProviderLaunchOwnershipError(errors.New("hub worker finish failed"))
	observeErr := errors.New("hub observe runtime failed")
	longUnavailableErr := fmt.Errorf("%w: resume_target_not_found: %s", ErrAgentResumeUnavailable, strings.Repeat("x", maxResumeUnavailableReasonBytes))

	tests := []struct {
		name               string
		firstErr           error
		verifyErr          error
		observeErr         error
		wantErr            error
		wantTurns          int
		wantFreshFallback  bool
		wantReasonContains string
		wantTruncated      bool
	}{
		{
			name:               "unsupported backend on turn deadline falls back to fresh turn",
			firstErr:           &sessiontimeout.Error{Kind: sessiontimeout.TurnDeadline, Limit: deadline},
			verifyErr:          ErrAgentResumeUnsupported,
			wantTurns:          2,
			wantFreshFallback:  true,
			wantReasonContains: "agent backend does not support resume verification",
		},
		{
			name:               "unsupported backend on turn duration exceeded falls back to fresh turn",
			firstErr:           ErrTurnDurationExceeded,
			verifyErr:          ErrAgentResumeUnsupported,
			wantTurns:          2,
			wantFreshFallback:  true,
			wantReasonContains: "agent backend does not support resume verification",
		},
		{
			name:               "unavailable session on turn deadline records bounded reason before fresh turn",
			firstErr:           &sessiontimeout.Error{Kind: sessiontimeout.TurnDeadline, Limit: deadline},
			verifyErr:          longUnavailableErr,
			wantTurns:          2,
			wantFreshFallback:  true,
			wantReasonContains: "resume_target_not_found",
			wantTruncated:      true,
		},
		{
			name:      "fatal reap error aborts without starting another turn",
			firstErr:  &sessiontimeout.Error{Kind: sessiontimeout.TurnDeadline, Limit: deadline},
			verifyErr: ErrWorkerProcessReap,
			wantErr:   ErrWorkerProcessReap,
			wantTurns: 1,
		},
		{
			name:      "fatal authority error aborts without starting another turn",
			firstErr:  &sessiontimeout.Error{Kind: sessiontimeout.TurnDeadline, Limit: deadline},
			verifyErr: ErrExecutionAuthorityUnavailable,
			wantErr:   ErrExecutionAuthorityUnavailable,
			wantTurns: 1,
		},
		{
			name:      "fatal ownership error aborts without starting another turn",
			firstErr:  &sessiontimeout.Error{Kind: sessiontimeout.TurnDeadline, Limit: deadline},
			verifyErr: ownershipErr,
			wantErr:   ownershipErr,
			wantTurns: 1,
		},
		{
			name:               "observe fallback error continues to fresh turn",
			firstErr:           &sessiontimeout.Error{Kind: sessiontimeout.TurnDeadline, Limit: deadline},
			verifyErr:          ErrAgentResumeUnsupported,
			observeErr:         observeErr,
			wantTurns:          2,
			wantFreshFallback:  true,
			wantReasonContains: "agent backend does not support resume verification",
		},
		{
			name:       "observe fallback stale lease aborts without starting another turn",
			firstErr:   &sessiontimeout.Error{Kind: sessiontimeout.TurnDeadline, Limit: deadline},
			verifyErr:  ErrAgentResumeUnsupported,
			observeErr: ErrExecutionAuthorityUnavailable,
			wantErr:    ErrExecutionAuthorityUnavailable,
			wantTurns:  1,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				info := workspace.Info{Path: t.TempDir(), Branch: "example-phase"}
				source := &deadlineRoundWorkspace{
					completedExecutionWorkspace: completedExecutionWorkspace{
						retainedExecutionWorkspace: retainedExecutionWorkspace{
							fakeWorkspaceBackend: &fakeWorkspaceBackend{
								info:           info,
								recoveryStates: []workspace.RecoveryState{{HeadSHA: strings.Repeat("c", 40), WorkspaceFingerprint: "completed-digest"}},
							},
						},
					},
				}
				execution := &roundDeadlineObserveExecution{observeErr: test.observeErr}
				var observedBeforeFresh *tracker.NativeRecoveryDecision
				var secondTurnReq AgentTurnRequest
				backend := &roundDeadlineVerifyBackend{
					verifyErr: test.verifyErr,
					firstErr:  test.firstErr,
				}
				backend.beforeTurn = func(req AgentTurnRequest) {
					if backend.turnCalls == 1 {
						secondTurnReq = req
						if execution.runtime.Recovery != nil {
							copyDecision := *execution.runtime.Recovery
							observedBeforeFresh = &copyDecision
						}
					}
				}
				cfg := config.Config{
					Agent: config.Agent{MaxTurns: 1, MaxTurnDurationMS: int(deadline / time.Millisecond)},
				}
				r, err := NewRunner(Dependencies{
					ProcessSource: emptyProcessSource,
					Store:         &fakeSessionStore{sessionID: 42},
					Workspace:     source,
					AgentBackend:  backend,
					Workflow:      config.Workflow{Config: cfg, Prompt: "Complete the native issue"},
				})
				if err != nil {
					t.Fatal(err)
				}
				r.sleepInhibitor = nil

				_, err = r.Run(t.Context(), RunRequest{
					Execution: execution,
					Mode:      RunModeImplement,
					Issue:     connector.Issue{ID: "native", Identifier: "example-org/example-project#2329", State: "Rework"},
				})
				if test.wantErr != nil {
					if !errors.Is(err, test.wantErr) {
						t.Fatalf("Run() error = %v, want %v", err, test.wantErr)
					}
					if errors.Is(test.wantErr, ErrWorkerProcessReap) && execution.finish != "" {
						t.Fatalf("fatal reap error finalized execution with outcome %q, want unretired stop", execution.finish)
					}
				} else if err != nil {
					t.Fatalf("Run() unexpected error = %v", err)
				}
				if backend.turnCalls != test.wantTurns {
					t.Fatalf("turnCalls = %d, want %d", backend.turnCalls, test.wantTurns)
				}
				if !test.wantFreshFallback {
					return
				}
				if !agentResumeEmpty(secondTurnReq.Resume) {
					t.Fatalf("fresh deadline continuation turn kept resume = %+v", secondTurnReq.Resume)
				}
				if !strings.Contains(secondTurnReq.Prompt, "Complete the native issue") {
					t.Fatalf("fresh deadline continuation prompt lost issue context: %q", secondTurnReq.Prompt)
				}
				if test.observeErr != nil {
					return
				}
				if observedBeforeFresh == nil || observedBeforeFresh.Action != "fresh_checkout" {
					t.Fatalf("recovery decision before fresh turn = %+v, want action=%q", observedBeforeFresh, "fresh_checkout")
				}
				if !strings.HasPrefix(observedBeforeFresh.Reason, "resume_unavailable: ") || !strings.Contains(observedBeforeFresh.Reason, test.wantReasonContains) {
					t.Fatalf("recovery decision reason = %q, want prefix %q containing %q", observedBeforeFresh.Reason, "resume_unavailable: ", test.wantReasonContains)
				}
				if test.wantTruncated && (len(observedBeforeFresh.Reason) > maxResumeUnavailableReasonBytes || !strings.HasSuffix(observedBeforeFresh.Reason, "...")) {
					t.Fatalf("recovery decision reason = %q (len=%d), want truncated to <= %d bytes with ellipsis", observedBeforeFresh.Reason, len(observedBeforeFresh.Reason), maxResumeUnavailableReasonBytes)
				}
			})
		})
	}
}
