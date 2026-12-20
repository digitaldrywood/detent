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
	"github.com/digitaldrywood/detent/internal/gate"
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
	prepareErr   error
	onPrepare    func()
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
	if e.onPrepare != nil {
		e.onPrepare()
	}
	return e.prepareErr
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

	t.Run("session duration expiry after review settles does not rollover without PrepareSourceIteration", func(t *testing.T) {
		t.Parallel()

		reviewGateErr := failedStep("validation", errors.New("gate failed"))
		for _, tc := range []struct {
			name        string
			reviewErr   error
			prepareErr  error
			wantErr     error
			wantPrepare int
		}{
			{
				name:        "session expires during reviewSource before PrepareSourceIteration",
				reviewErr:   reviewGateErr,
				wantErr:     reviewGateErr,
				wantPrepare: 0,
			},
			{
				name:        "session expires during PrepareSourceIteration",
				prepareErr:  ErrSessionDurationExceeded,
				wantErr:     ErrSessionDurationExceeded,
				wantPrepare: 1,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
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
				execution := &stubSourceIterationExecution{prepareErr: tc.prepareErr}
				backend := &stubResumeVerifyBackend{}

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

				var expireSession func()
				r.sessionLimit = func(parent context.Context, _ time.Duration, cause error) (context.Context, context.CancelFunc) {
					sctx, cancel := context.WithCancelCause(parent)
					expireSession = func() { cancel(cause) }
					return sctx, func() { cancel(nil) }
				}

				reviewCalls := 0
				req := RunRequest{
					ProjectID: "prj_example",
					Issue:     connector.Issue{ID: "wi_review_session_expiry", Identifier: "example-org/example-project#1257", Title: "Session expiry during review"},
					Mode:      RunModeImplement,
					Execution: execution,
					reviewSource: func(_ context.Context, res *RunResult, _ *retainedReviewWorkspace) (string, error) {
						reviewCalls++
						res.NativeChange = &NativeChange{ChangeID: "chg_1", VersionID: "ver_1", HeadSHA: "head_1", Changed: true}
						if tc.prepareErr == nil {
							expireSession()
						}
						return "p1: fix the defect", tc.reviewErr
					},
				}
				if tc.prepareErr != nil {
					execution.onPrepare = func() { expireSession() }
				}

				_, err = r.Run(t.Context(), req)
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Run() error = %v, want %v", err, tc.wantErr)
				}
				if backend.turnCalls != 1 {
					t.Fatalf("turnCalls = %d, want 1", backend.turnCalls)
				}
				if reviewCalls != 1 {
					t.Fatalf("reviewCalls = %d, want 1", reviewCalls)
				}
				if execution.prepareCalls != tc.wantPrepare {
					t.Fatalf("PrepareSourceIteration calls = %d, want %d", execution.prepareCalls, tc.wantPrepare)
				}
			})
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
	verifyErr              error
	verifyErrs             []error
	firstErr               error
	turnErrs               []error
	completeMessage        string
	turnCalls              int
	verifyCalls            int
	verifiedResume         AgentResume
	verifiedProcess        AgentProcessRequest
	verifiedCtxHasDeadline bool
	beforeTurn             func(AgentTurnRequest)
}

func (b *roundDeadlineVerifyBackend) RunTurn(_ context.Context, req AgentTurnRequest, onUpdate AgentUpdateHandler) (AgentTurnResult, error) {
	if b.beforeTurn != nil {
		b.beforeTurn(req)
	}
	call := b.turnCalls
	b.turnCalls++
	if !agentResumeEmpty(req.Resume) && errors.Is(b.verifyErr, ErrAgentResumeUnsupported) {
		return AgentTurnResult{}, ErrAgentResumeUnsupported
	}
	resume := AgentResume{
		ThreadID:  "11111111-1111-4111-8111-111111111111",
		SessionID: "11111111-1111-4111-8111-111111111111",
	}
	var turnErr error
	if len(b.turnErrs) > 0 {
		if call < len(b.turnErrs) {
			turnErr = b.turnErrs[call]
		}
	} else if call == 0 {
		turnErr = b.firstErr
	}
	if turnErr != nil {
		if onUpdate != nil {
			_ = onUpdate(AgentUpdate{
				Type:     AgentUpdateTurnStarted,
				ThreadID: resume.ThreadID,
				TurnID:   fmt.Sprintf("round-%d", call+1),
			})
		}
		return AgentTurnResult{ThreadID: resume.ThreadID, SessionID: resume.SessionID}, turnErr
	}
	if onUpdate != nil {
		if b.completeMessage != "" {
			_ = onUpdate(AgentUpdate{
				Type:  AgentUpdateMessageDelta,
				Delta: b.completeMessage,
			})
		}
		_ = onUpdate(AgentUpdate{
			Type:     AgentUpdateTurnCompleted,
			ThreadID: resume.ThreadID,
			TurnID:   fmt.Sprintf("round-%d", call+1),
			Status:   FinalStateCompleted,
		})
	}
	return AgentTurnResult{ThreadID: resume.ThreadID, SessionID: resume.SessionID}, nil
}

func (b *roundDeadlineVerifyBackend) VerifyResume(ctx context.Context, process AgentProcessRequest, resume AgentResume) error {
	call := b.verifyCalls
	b.verifyCalls++
	b.verifiedResume = resume
	b.verifiedProcess = process
	_, b.verifiedCtxHasDeadline = ctx.Deadline()
	if len(b.verifyErrs) > 0 && call < len(b.verifyErrs) {
		return b.verifyErrs[call]
	}
	return b.verifyErr
}

type roundDeadlineObserveExecution struct {
	deadlineRoundExecution
	observeErr           error
	authorityErr         error
	recovery             tracker.NativeRecovery
	prepareCalls         int
	allowInSessionReview bool
	sourceReview         func(context.Context) (NativeChange, error)
}

func (e *roundDeadlineObserveExecution) SourceReview(ctx context.Context) (NativeChange, error) {
	if e.sourceReview != nil {
		return e.sourceReview(ctx)
	}
	return NativeChange{}, nil
}

func (e *roundDeadlineObserveExecution) PrepareSourceIteration(context.Context, tracker.NativeChangeReference) error {
	e.prepareCalls++
	return nil
}

func (e *roundDeadlineObserveExecution) PrepareFinish(ctx context.Context, outcome, message string, failure *tracker.NativeTerminalFailure) error {
	if e.allowInSessionReview {
		return e.Validate(ctx)
	}
	return e.deadlineRoundExecution.PrepareFinish(ctx, outcome, message, failure)
}

func (e *roundDeadlineObserveExecution) Recovery() tracker.NativeRecovery {
	base := e.deadlineRoundExecution.Recovery()
	if e.recovery.Change != nil {
		base.Change = e.recovery.Change
	}
	if e.recovery.ChangeDetail != nil {
		base.ChangeDetail = e.recovery.ChangeDetail
	}
	if len(e.recovery.Attempts) > 0 {
		base.Attempts = e.recovery.Attempts
	}
	return base
}

func (e *roundDeadlineObserveExecution) VerifyPhaseAuthority(ctx context.Context) error {
	if e.authorityErr != nil {
		return e.authorityErr
	}
	return e.deadlineRoundExecution.VerifyPhaseAuthority(ctx)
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

func TestRecoverableProviderTimeoutSessionResumeAndHandoff(t *testing.T) {
	t.Parallel()

	const deadline = time.Minute
	const wantHeadSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const staleHeadSHA = "cccccccccccccccccccccccccccccccccccccccc"
	const wantBaseFP = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const wantSessionID = "11111111-1111-4111-8111-111111111111"

	makeRichRecovery := func(validationHeadSHA string) tracker.NativeRecovery {
		return tracker.NativeRecovery{
			ChangeDetail: &tracker.ChangeDetail{
				Change: tracker.ChangeRequest{
					ID:             "chg_11",
					CurrentVersion: "ver_11",
				},
				Versions: []tracker.ChangeVersion{
					{ID: "ver_11", ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: wantHeadSHA}},
				},
				Reviews: []tracker.ChangeReview{
					{
						ID:        "rev_11",
						VersionID: "ver_11",
						Decision:  "changes_requested",
						Body:      "handle nil pointer on empty resume",
						Validator: &gate.ValidatorResult{
							Verdict: gate.ValidatorVerdictRework,
							Summary: "validator found nil pointer edge case",
							Findings: []gate.Finding{
								{Body: "handle nil pointer on empty resume"},
							},
						},
					},
				},
			},
			Attempts: []tracker.NativeAttempt{
				{
					NativeRunData: tracker.NativeRunData{
						AttemptID: "att_prev",
						Runtime: &tracker.NativeRuntimeObservation{
							Validation: &gate.CommandResult{
								Command:  "go test ./internal/runner",
								ExitCode: 1,
								Output:   "FAIL TestResumeTimeout (0.01s)",
								HeadSHA:  validationHeadSHA,
							},
						},
					},
					Status: "failed",
				},
			},
		}
	}

	tests := []struct {
		name              string
		firstErr          error
		verifyErr         error
		authorityErr      error
		observeErr        error
		validationHeadSHA string
		wantErr           error
		wantTurns         int
		wantVerifyCalls   int
		wantResumed       bool
		wantFreshFallback bool
		wantOmitStaleCmd  bool
	}{
		{
			name:            "supported resume after command deadline preserves session and worktree",
			firstErr:        &sessiontimeout.Error{Kind: sessiontimeout.CommandDeadline, Limit: deadline},
			wantTurns:       2,
			wantVerifyCalls: 1,
			wantResumed:     true,
		},
		{
			name:            "supported resume after idle timeout preserves session and worktree",
			firstErr:        &sessiontimeout.Error{Kind: sessiontimeout.Idle, Limit: deadline},
			wantTurns:       2,
			wantVerifyCalls: 1,
			wantResumed:     true,
		},
		{
			name:              "unavailable resume after command deadline falls back with structured handoff in same worktree",
			firstErr:          &sessiontimeout.Error{Kind: sessiontimeout.CommandDeadline, Limit: deadline},
			verifyErr:         fmt.Errorf("%w: session rollout missing", ErrAgentResumeUnavailable),
			validationHeadSHA: wantHeadSHA,
			wantTurns:         2,
			wantVerifyCalls:   1,
			wantFreshFallback: true,
		},
		{
			name:              "unsupported resume after command deadline falls back with structured handoff in same worktree",
			firstErr:          &sessiontimeout.Error{Kind: sessiontimeout.CommandDeadline, Limit: deadline},
			verifyErr:         ErrAgentResumeUnsupported,
			validationHeadSHA: wantHeadSHA,
			wantTurns:         2,
			wantVerifyCalls:   1,
			wantFreshFallback: true,
		},
		{
			name:              "unavailable resume omits stale failed command evidence from mismatched head",
			firstErr:          &sessiontimeout.Error{Kind: sessiontimeout.CommandDeadline, Limit: deadline},
			verifyErr:         fmt.Errorf("%w: session rollout missing", ErrAgentResumeUnavailable),
			validationHeadSHA: staleHeadSHA,
			wantTurns:         2,
			wantVerifyCalls:   1,
			wantFreshFallback: true,
			wantOmitStaleCmd:  true,
		},
		{
			name:              "unsupported resume omits stale failed command evidence from mismatched head",
			firstErr:          &sessiontimeout.Error{Kind: sessiontimeout.CommandDeadline, Limit: deadline},
			verifyErr:         ErrAgentResumeUnsupported,
			validationHeadSHA: staleHeadSHA,
			wantTurns:         2,
			wantVerifyCalls:   1,
			wantFreshFallback: true,
			wantOmitStaleCmd:  true,
		},
		{
			name:            "lost lease during phase authority check stops without verifying or resuming",
			firstErr:        &sessiontimeout.Error{Kind: sessiontimeout.CommandDeadline, Limit: deadline},
			authorityErr:    ErrExecutionAuthorityUnavailable,
			wantErr:         ErrExecutionAuthorityUnavailable,
			wantTurns:       1,
			wantVerifyCalls: 0,
		},
		{
			name:            "lost lease during resume verification stops without resuming",
			firstErr:        &sessiontimeout.Error{Kind: sessiontimeout.CommandDeadline, Limit: deadline},
			verifyErr:       ErrExecutionAuthorityUnavailable,
			wantErr:         ErrExecutionAuthorityUnavailable,
			wantTurns:       1,
			wantVerifyCalls: 1,
		},
		{
			name:            "lost lease during fallback observation stops without starting fresh turn",
			firstErr:        &sessiontimeout.Error{Kind: sessiontimeout.CommandDeadline, Limit: deadline},
			verifyErr:       ErrAgentResumeUnsupported,
			observeErr:      ErrExecutionAuthorityUnavailable,
			wantErr:         ErrExecutionAuthorityUnavailable,
			wantTurns:       1,
			wantVerifyCalls: 1,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				info := workspace.Info{Path: t.TempDir(), Branch: "audit/11-branch"}
				source := &deadlineRoundWorkspace{
					completedExecutionWorkspace: completedExecutionWorkspace{
						retainedExecutionWorkspace: retainedExecutionWorkspace{
							fakeWorkspaceBackend: &fakeWorkspaceBackend{
								info: info,
								recoveryStates: []workspace.RecoveryState{
									{
										HeadSHA:              wantHeadSHA,
										BaseFingerprint:      wantBaseFP,
										WorkspaceFingerprint: "fp-current-edits",
										UnpushedCommits:      2,
										DiffStat:             workspace.DiffStat{Files: 2, Added: 18, Removed: 4},
										TrackedPaths:         []string{"internal/runner/agent.go"},
										UntrackedPaths:       []string{"internal/runner/resume_handoff.go"},
									},
								},
							},
						},
					},
				}
				validationHead := test.validationHeadSHA
				if validationHead == "" {
					validationHead = wantHeadSHA
				}
				execution := &roundDeadlineObserveExecution{
					observeErr:   test.observeErr,
					authorityErr: test.authorityErr,
					recovery:     makeRichRecovery(validationHead),
				}
				var secondTurnReq AgentTurnRequest
				backend := &roundDeadlineVerifyBackend{
					verifyErr: test.verifyErr,
					firstErr:  test.firstErr,
				}
				backend.beforeTurn = func(req AgentTurnRequest) {
					if backend.turnCalls == 1 {
						secondTurnReq = req
						source.recoveryStates = []workspace.RecoveryState{
							{
								HeadSHA:              wantHeadSHA,
								BaseFingerprint:      wantBaseFP,
								WorkspaceFingerprint: "completed-digest",
							},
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
					Issue:     connector.Issue{ID: "native", Identifier: "example-org/example-project#11", State: "Rework", BranchName: "audit/11-branch"},
				})
				if test.wantErr != nil {
					if !errors.Is(err, test.wantErr) {
						t.Fatalf("Run() error = %v, want %v", err, test.wantErr)
					}
				} else if err != nil {
					t.Fatalf("Run() unexpected error = %v", err)
				}
				if backend.turnCalls != test.wantTurns {
					t.Fatalf("turnCalls = %d, want %d", backend.turnCalls, test.wantTurns)
				}
				if backend.verifyCalls != test.wantVerifyCalls {
					t.Fatalf("verifyCalls = %d, want %d", backend.verifyCalls, test.wantVerifyCalls)
				}
				if test.wantVerifyCalls > 0 {
					if backend.verifiedResume.ThreadID != wantSessionID || backend.verifiedResume.SessionID != wantSessionID {
						t.Fatalf("verifiedResume = %+v, want session %q", backend.verifiedResume, wantSessionID)
					}
					if backend.verifiedProcess.Workspace != info.Path {
						t.Fatalf("verifiedProcess.Workspace = %q, want %q", backend.verifiedProcess.Workspace, info.Path)
					}
					if !backend.verifiedCtxHasDeadline {
						t.Fatal("VerifyResume lost outer deadline")
					}
				}
				if test.wantResumed {
					if secondTurnReq.Resume.ThreadID != wantSessionID || secondTurnReq.Resume.SessionID != wantSessionID {
						t.Fatalf("resumed turn lost session: resume=%+v", secondTurnReq.Resume)
					}
					if secondTurnReq.Workspace != info.Path || source.checkouts != 1 {
						t.Fatalf("resumed turn lost worktree: workspace=%q checkouts=%d", secondTurnReq.Workspace, source.checkouts)
					}
				}
				if test.wantFreshFallback {
					if !agentResumeEmpty(secondTurnReq.Resume) {
						t.Fatalf("fresh fallback turn kept resume = %+v", secondTurnReq.Resume)
					}
					if secondTurnReq.Workspace != info.Path || source.checkouts != 1 {
						t.Fatalf("fresh fallback lost authorized worktree: workspace=%q checkouts=%d", secondTurnReq.Workspace, source.checkouts)
					}
					for _, want := range []string{
						"Fresh session handoff",
						"Verified source:",
						wantHeadSHA,
						"audit/11-branch",
						"Last task:",
						"Edits:",
						"internal/runner/agent.go",
						"internal/runner/resume_handoff.go",
						"Unresolved finding:",
						"handle nil pointer on empty resume",
						"Remaining step:",
					} {
						if !strings.Contains(secondTurnReq.Prompt, want) {
							t.Fatalf("fresh fallback prompt missing %q:\n%s", want, secondTurnReq.Prompt)
						}
					}
					_, handoffSection, hasHandoff := strings.Cut(secondTurnReq.Prompt, "Fresh session handoff")
					if !hasHandoff {
						t.Fatalf("fresh fallback prompt missing handoff block:\n%s", secondTurnReq.Prompt)
					}
					if test.wantOmitStaleCmd {
						for _, unwanted := range []string{
							"Failed command:",
							"go test ./internal/runner",
							"FAIL TestResumeTimeout",
						} {
							if strings.Contains(handoffSection, unwanted) {
								t.Fatalf("fresh fallback handoff leaked stale head command evidence %q:\n%s", unwanted, handoffSection)
							}
						}
					} else {
						for _, want := range []string{
							"Failed command:",
							"go test ./internal/runner",
							"FAIL TestResumeTimeout",
						} {
							if !strings.Contains(handoffSection, want) {
								t.Fatalf("fresh fallback handoff missing current-head failed command %q:\n%s", want, handoffSection)
							}
						}
					}
				}
			})
		})
	}

	t.Run("timeout during current-turn-only correction carries pending finding into fresh fallback", func(t *testing.T) {
		t.Parallel()
		const currentTurnFinding = "p1: fix current-turn-only parser panic on empty input"
		fallbackTests := []struct {
			name      string
			verifyErr error
		}{
			{
				name:      "unavailable resume",
				verifyErr: fmt.Errorf("%w: session rollout missing", ErrAgentResumeUnavailable),
			},
			{
				name:      "unsupported resume",
				verifyErr: ErrAgentResumeUnsupported,
			},
		}
		for _, tc := range fallbackTests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					info := workspace.Info{Path: t.TempDir(), Branch: "audit/11-branch"}
					source := &deadlineRoundWorkspace{
						completedExecutionWorkspace: completedExecutionWorkspace{
							retainedExecutionWorkspace: retainedExecutionWorkspace{
								fakeWorkspaceBackend: &fakeWorkspaceBackend{
									info: info,
									recoveryStates: []workspace.RecoveryState{
										{
											HeadSHA:              wantHeadSHA,
											BaseFingerprint:      wantBaseFP,
											WorkspaceFingerprint: "fp-correction-edits",
											TrackedPaths:         []string{"internal/runner/agent.go"},
										},
									},
								},
							},
						},
					}
					reviewCalls := 0
					execution := &roundDeadlineObserveExecution{
						allowInSessionReview: true,
						sourceReview: func(context.Context) (NativeChange, error) {
							reviewCalls++
							if reviewCalls == 1 {
								return NativeChange{
									ChangeID:  "chg_11",
									VersionID: "ver_11",
									HeadSHA:   wantHeadSHA,
									Changed:   true,
									Validator: &gate.ValidatorResult{
										Verdict:   gate.ValidatorVerdictRework,
										VersionID: "ver_11",
										HeadSHA:   wantHeadSHA,
										Summary:   currentTurnFinding,
										Findings: []gate.Finding{
											{Body: currentTurnFinding},
										},
									},
								}, nil
							}
							return NativeChange{}, nil
						},
					}
					var thirdTurnReq AgentTurnRequest
					backend := &roundDeadlineVerifyBackend{
						completeMessage: "Done.\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```",
						turnErrs: []error{
							nil,
							&sessiontimeout.Error{Kind: sessiontimeout.CommandDeadline, Limit: deadline},
							nil,
						},
						verifyErrs: []error{
							nil,
							tc.verifyErr,
						},
					}
					backend.beforeTurn = func(req AgentTurnRequest) {
						if backend.turnCalls == 2 {
							thirdTurnReq = req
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
						Issue:     connector.Issue{ID: "native", Identifier: "example-org/example-project#11", State: "Rework", BranchName: "audit/11-branch"},
					})
					if err != nil {
						t.Fatalf("Run() unexpected error = %v", err)
					}
					if backend.turnCalls != 3 {
						t.Fatalf("turnCalls = %d, want 3", backend.turnCalls)
					}
					if backend.verifyCalls != 2 {
						t.Fatalf("verifyCalls = %d, want 2", backend.verifyCalls)
					}
					if !agentResumeEmpty(thirdTurnReq.Resume) {
						t.Fatalf("fresh fallback after correction timeout kept resume = %+v", thirdTurnReq.Resume)
					}
					if thirdTurnReq.Workspace != info.Path || source.checkouts != 1 {
						t.Fatalf("fresh fallback lost retained worktree: workspace=%q checkouts=%d", thirdTurnReq.Workspace, source.checkouts)
					}
					for _, want := range []string{
						"Fresh session handoff",
						"Verified source:",
						wantHeadSHA,
						"Unresolved finding:",
						currentTurnFinding,
						"The previous round ended before completing this phase.",
					} {
						if !strings.Contains(thirdTurnReq.Prompt, want) {
							t.Fatalf("fresh fallback prompt after correction timeout missing %q:\n%s", want, thirdTurnReq.Prompt)
						}
					}
					for _, forbidden := range []string{
						"rerun the failing check",
						"re-run the failing check",
					} {
						if strings.Contains(strings.ToLower(thirdTurnReq.Prompt), forbidden) {
							t.Fatalf("fresh fallback prompt must not instruct rerunning host-owned gates (%q):\n%s", forbidden, thirdTurnReq.Prompt)
						}
					}
				})
			})
		}
	})
}
