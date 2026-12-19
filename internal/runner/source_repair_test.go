package runner

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/failureattribution"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
	"github.com/digitaldrywood/detent/internal/workspace/checkpoint"
)

type unifiedRepairExecution struct {
	*projectGateRetryExecution
	preparedRefs []tracker.NativeChangeReference
}

func (e *unifiedRepairExecution) PrepareReview(context.Context, tracker.NativeChangeReference) error {
	return nil
}

func (e *unifiedRepairExecution) ValidatorVersion(context.Context) (NativeValidation, error) {
	v := e.projectGateRetryExecution.ValidatorVersion
	val, err := v(context.Background())
	if err != nil {
		return val, err
	}
	if val.Version != nil {
		val.Version.ChangeID = "chg_order"
		val.Version.ID = "ver_order"
	}
	return val, nil
}

func (e *unifiedRepairExecution) PrepareSourceIteration(ctx context.Context, expected tracker.NativeChangeReference) error {
	e.preparedRefs = append(e.preparedRefs, expected)
	return e.projectGateRetryExecution.PrepareSourceIteration(ctx, expected)
}

type unifiedRepairWorkspace struct {
	*projectGateSequenceWorkspace
	headSHA string
}

func (w *unifiedRepairWorkspace) Existing(workspace.Issue) (workspace.Info, error) {
	return w.info, nil
}

func (w *unifiedRepairWorkspace) Use(context.Context, workspace.Issue) (func(), error) {
	return func() {}, nil
}

func (w *unifiedRepairWorkspace) Head(context.Context, workspace.Info, workspace.Issue) (string, error) {
	return w.headSHA, nil
}

func (w *unifiedRepairWorkspace) VerifyReviewTree(context.Context, workspace.Info, workspace.Issue) error {
	return nil
}

func TestRestoredReviewAndLiveReviewDeliverIdenticalStructuredEvidence(t *testing.T) {
	t.Parallel()
	const headSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	t0 := time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)
	oversizedOutput := strings.Repeat("a", tracker.NativeFinalizationTextLimit*2) + "\nAuthorization: Bearer secret-token-value\nFAIL TestUnifiedRepair"
	completeMsg := "done\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"

	runCase := func(t *testing.T, restored bool) (string, int, []tracker.NativeChangeReference) {
		t.Helper()
		var implPrompts []string
		var implMu sync.Mutex
		backend := &postImplActivityBackend{
			onTurnCtx: func(_ context.Context, req AgentTurnRequest, turn int, emit func(AgentUpdate) error) error {
				if err := emit(AgentUpdate{Type: AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 6000 + turn, GroupID: 6000 + turn, StartedAt: t0}}); err != nil {
					return err
				}
				implMu.Lock()
				implPrompts = append(implPrompts, req.Prompt)
				implMu.Unlock()
				if err := emit(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: "thread-unified", TurnID: "turn-unified", ProviderSessionID: "sess-unified"}); err != nil {
					return err
				}
				if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: completeMsg}); err != nil {
					return err
				}
				return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, ThreadID: "thread-unified", TurnID: "turn-unified", ProviderSessionID: "sess-unified", Status: "completed"})
			},
		}
		var events []string
		exec := &unifiedRepairExecution{
			projectGateRetryExecution: &projectGateRetryExecution{
				gateOrderExecution: &gateOrderExecution{
					postImplActivityExecution: &postImplActivityExecution{headSHA: headSHA},
					events:                    &events,
					recovery: tracker.NativeRecovery{
						Issue: tracker.NativeIssue{NativeReference: tracker.NativeReference{ProjectID: "prj_1"}},
						ChangeDetail: &tracker.ChangeDetail{
							Versions: []tracker.ChangeVersion{
								{ID: "ver_order", ChangeID: "chg_order", CreatedAt: t0},
							},
						},
					},
				},
			},
		}
		ws := &unifiedRepairWorkspace{
			projectGateSequenceWorkspace: &projectGateSequenceWorkspace{
				postImplActivityWorkspace: postImplActivityWorkspace{
					completedExecutionWorkspace: completedExecutionWorkspace{
						retainedExecutionWorkspace: retainedExecutionWorkspace{
							fakeWorkspaceBackend: &fakeWorkspaceBackend{
								info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "detent/issue-1"},
								recoveryStates: []workspace.RecoveryState{
									{HeadSHA: headSHA, WorkspaceFingerprint: "fp-1"},
								},
							},
						},
					},
				},
				results: []gate.CommandResult{
					{Command: "make pr-gate", ExitCode: 2, HeadSHA: headSHA, Output: oversizedOutput},
					{Command: "make pr-gate", ExitCode: 0, HeadSHA: headSHA, Output: "ok"},
				},
			},
			headSHA: headSHA,
		}
		r, err := NewRunner(Dependencies{
			ProcessSource: emptyProcessSource,
			Now:           func() time.Time { return t0 },
			Store:         &fakeSessionStore{sessionID: 1},
			Workflow: config.Workflow{
				Prompt: "Implement the requested fix.",
				Config: config.Config{Gate: gate.Config{
					Kind:            gate.KindCommand,
					Run:             "make pr-gate",
					AutomatedReview: gate.AutomatedReviewOff,
					Validator:       gate.ValidatorConfig{Enabled: false},
				}},
			},
			Workspace:    ws,
			AgentBackend: backend,
			Logger:       slog.New(slog.DiscardHandler),
		})
		if err != nil {
			t.Fatal(err)
		}
		req := RunRequest{
			Execution:            exec,
			Issue:                connector.Issue{ID: "native", Identifier: "owner/repo#1"},
			Mode:                 RunModeImplement,
			WorkAttemptID:        1,
			Generation:           1,
			DeferExecutionFinish: true,
		}
		if restored {
			req.NativeReviewContinuation = &NativeReviewContinuation{
				Source:       tracker.NativeChangeReference{ChangeID: "chg_order", VersionID: "ver_order", HeadSHA: headSHA},
				FinalMessage: completeMsg,
			}
		}
		_, runErr := r.Run(t.Context(), req)
		if runErr != nil {
			t.Fatalf("Run(restored=%t) error = %v, want nil", restored, runErr)
		}
		if restored {
			if len(implPrompts) != 1 {
				t.Fatalf("restored impl turns = %d, want 1", len(implPrompts))
			}
			return implPrompts[0], ws.validationCalls, exec.preparedRefs
		}
		if len(implPrompts) != 2 {
			t.Fatalf("live impl turns = %d, want 2", len(implPrompts))
		}
		return implPrompts[1], ws.validationCalls, exec.preparedRefs
	}

	livePrompt, liveGates, liveRefs := runCase(t, false)
	restoredPrompt, restoredGates, restoredRefs := runCase(t, true)

	if liveGates != 2 || restoredGates != 2 {
		t.Fatalf("gate calls: live=%d restored=%d, want 2 each", liveGates, restoredGates)
	}
	wantRef := tracker.NativeChangeReference{ChangeID: "chg_order", VersionID: "ver_order", HeadSHA: headSHA}
	if len(liveRefs) != 1 || liveRefs[0] != wantRef {
		t.Fatalf("live PrepareSourceIteration refs = %+v, want [%+v]", liveRefs, wantRef)
	}
	if len(restoredRefs) != 1 || restoredRefs[0] != wantRef {
		t.Fatalf("restored PrepareSourceIteration refs = %+v, want [%+v]", restoredRefs, wantRef)
	}

	for name, prompt := range map[string]string{"live": livePrompt, "restored": restoredPrompt} {
		for _, want := range []string{"Version: ver_order", "Head: " + headSHA, "Command: make pr-gate", "Exit code: 2", "without rerunning host-owned finalization gates"} {
			if !strings.Contains(prompt, want) {
				t.Errorf("%s prompt missing %q:\n%s", name, want, prompt)
			}
		}
		if strings.Contains(prompt, "Re-run the failing check") {
			t.Errorf("%s prompt instructed worker to rerun host-owned gate:\n%s", name, prompt)
		}
		if strings.Contains(prompt, "secret-token-value") {
			t.Errorf("%s prompt leaked secret token:\n%s", name, prompt)
		}
	}

	liveIdx := strings.Index(livePrompt, "Fix the project gate or finalization failure")
	restoredIdx := strings.Index(restoredPrompt, "Fix the project gate or finalization failure")
	if liveIdx < 0 || restoredIdx < 0 {
		t.Fatalf("missing repair header: liveIdx=%d restoredIdx=%d", liveIdx, restoredIdx)
	}
	if gotLive, gotRestored := livePrompt[liveIdx:], restoredPrompt[restoredIdx:]; gotRestored != gotLive {
		t.Fatalf("restored evidence block differs from live evidence block:\n--- live ---\n%s\n--- restored ---\n%s", gotLive, gotRestored)
	}
}

func TestRestoredReviewReworkContinuesWithoutNewClaim(t *testing.T) {
	t.Parallel()
	const headSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	t0 := time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)
	completeMsg := "done\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"

	var implPrompts []string
	var implMu sync.Mutex
	backend := &postImplActivityBackend{
		onTurnCtx: func(_ context.Context, req AgentTurnRequest, turn int, emit func(AgentUpdate) error) error {
			if err := emit(AgentUpdate{Type: AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 7000 + turn, GroupID: 7000 + turn, StartedAt: t0}}); err != nil {
				return err
			}
			if err := emit(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: "thread-rework", TurnID: "turn-rework", ProviderSessionID: "sess-rework"}); err != nil {
				return err
			}
			if req.ReadOnly {
				implMu.Lock()
				turns := len(implPrompts)
				implMu.Unlock()
				body := `{"verdict":"pass","summary":"All checks pass","confidence":0.95}`
				if turns == 0 {
					body = `{"verdict":"rework","summary":"Fix nil check in handler","confidence":0.95}`
				}
				if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: body}); err != nil {
					return err
				}
				return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, ThreadID: "thread-rework", TurnID: "turn-rework", ProviderSessionID: "sess-rework", Status: "completed"})
			}
			implMu.Lock()
			implPrompts = append(implPrompts, req.Prompt)
			implMu.Unlock()
			if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: completeMsg}); err != nil {
				return err
			}
			return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, ThreadID: "thread-rework", TurnID: "turn-rework", ProviderSessionID: "sess-rework", Status: "completed"})
		},
	}
	var events []string
	exec := &unifiedRepairExecution{
		projectGateRetryExecution: &projectGateRetryExecution{
			gateOrderExecution: &gateOrderExecution{
				postImplActivityExecution: &postImplActivityExecution{headSHA: headSHA},
				events:                    &events,
				recovery: tracker.NativeRecovery{
					Issue: tracker.NativeIssue{NativeReference: tracker.NativeReference{ProjectID: "prj_1"}},
					ChangeDetail: &tracker.ChangeDetail{
						Versions: []tracker.ChangeVersion{
							{ID: "ver_order", ChangeID: "chg_order", CreatedAt: t0},
						},
					},
				},
			},
		},
	}
	ws := &unifiedRepairWorkspace{
		projectGateSequenceWorkspace: &projectGateSequenceWorkspace{
			postImplActivityWorkspace: postImplActivityWorkspace{
				completedExecutionWorkspace: completedExecutionWorkspace{
					retainedExecutionWorkspace: retainedExecutionWorkspace{
						fakeWorkspaceBackend: &fakeWorkspaceBackend{
							info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "detent/issue-2"},
							recoveryStates: []workspace.RecoveryState{
								{HeadSHA: headSHA, WorkspaceFingerprint: "fp-2"},
							},
						},
					},
				},
			},
			results: []gate.CommandResult{{Command: "true", ExitCode: 0, HeadSHA: headSHA}},
		},
		headSHA: headSHA,
	}
	r, err := NewRunner(Dependencies{
		ProcessSource: emptyProcessSource,
		Now:           func() time.Time { return t0 },
		Store:         &fakeSessionStore{sessionID: 1},
		Workflow: config.Workflow{
			Prompt: "Implement the requested fix.",
			Config: config.Config{Gate: gate.Config{
				AutomatedReview: gate.AutomatedReviewOff,
				Validator:       gate.ValidatorConfig{Enabled: true},
			}},
		},
		Workspace:    ws,
		AgentBackend: backend,
		Logger:       slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}

	_, runErr := r.Run(t.Context(), RunRequest{
		Execution:            exec,
		Issue:                connector.Issue{ID: "native", Identifier: "owner/repo#2"},
		Mode:                 RunModeImplement,
		WorkAttemptID:        1,
		Generation:           1,
		DeferExecutionFinish: true,
		NativeReviewContinuation: &NativeReviewContinuation{
			Source:       tracker.NativeChangeReference{ChangeID: "chg_order", VersionID: "ver_order", HeadSHA: headSHA},
			FinalMessage: completeMsg,
		},
	})
	if runErr != nil {
		t.Fatalf("Run() error = %v, want nil", runErr)
	}
	if len(implPrompts) != 1 {
		t.Fatalf("implementation turns = %d, want 1", len(implPrompts))
	}
	if exec.prepareIterations != 1 {
		t.Fatalf("PrepareSourceIteration calls = %d, want 1", exec.prepareIterations)
	}
	for _, want := range []string{"Version: ver_order", "Head: " + headSHA, "Fix nil check in handler"} {
		if !strings.Contains(implPrompts[0], want) {
			t.Errorf("restored review rework prompt missing %q:\n%s", want, implPrompts[0])
		}
	}

	reviewOnlyExec := &unifiedRepairExecution{
		projectGateRetryExecution: &projectGateRetryExecution{
			gateOrderExecution: &gateOrderExecution{
				postImplActivityExecution: &postImplActivityExecution{headSHA: headSHA},
				events:                    new([]string),
				recovery: tracker.NativeRecovery{
					Issue: tracker.NativeIssue{NativeReference: tracker.NativeReference{ProjectID: "prj_1"}},
					ChangeDetail: &tracker.ChangeDetail{
						Versions: []tracker.ChangeVersion{
							{ID: "ver_order", ChangeID: "chg_order", CreatedAt: t0},
						},
					},
				},
			},
		},
	}
	implMu.Lock()
	implPrompts = nil
	implMu.Unlock()
	_, reviewOnlyErr := r.Run(t.Context(), RunRequest{
		Execution:            reviewOnlyExec,
		Issue:                connector.Issue{ID: "native", Identifier: "owner/repo#2"},
		Mode:                 RunModeImplement,
		WorkAttemptID:        2,
		Generation:           1,
		DeferExecutionFinish: true,
		NativeReviewContinuation: &NativeReviewContinuation{
			Source:       tracker.NativeChangeReference{ChangeID: "chg_order", VersionID: "ver_order", HeadSHA: headSHA},
			FinalMessage: completeMsg,
			ReviewOnly:   true,
		},
	})
	if reviewOnlyErr != nil {
		t.Fatalf("ReviewOnly Run() error = %v, want nil", reviewOnlyErr)
	}
	if len(implPrompts) != 0 {
		t.Fatalf("ReviewOnly implementation turns = %d, want 0", len(implPrompts))
	}
	if reviewOnlyExec.prepareIterations != 0 {
		t.Fatalf("ReviewOnly PrepareSourceIteration calls = %d, want 0", reviewOnlyExec.prepareIterations)
	}
}

func TestInSessionReviewDoesNotSuppressNonemptyFeedbackOnConcurrentReviewError(t *testing.T) {
	t.Parallel()
	const headSHA = "cccccccccccccccccccccccccccccccccccccccc"
	completeMsg := "done\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"

	t.Run("nativeSourceRework preserves confirmed findings alongside concurrent review error", func(t *testing.T) {
		t.Parallel()
		change := &NativeChange{
			Changed:                   true,
			ChangeID:                  "chg_3",
			VersionID:                 "ver_3",
			HeadSHA:                   headSHA,
			ImplementationReviewError: "sibling reviewer timed out",
			Validator: &gate.ValidatorResult{
				VersionID: "ver_3",
				HeadSHA:   headSHA,
				Verdict:   gate.ValidatorVerdictRework,
				Summary:   "Handle empty input slice",
			},
		}
		got := nativeSourceRework(change, completeMsg)
		if !strings.Contains(got, "Handle empty input slice") {
			t.Fatalf("nativeSourceRework() = %q, want confirmed findings preserved", got)
		}
	})

	t.Run("handleInSessionReview continues when nonempty feedback accompanies non-cancellation review error", func(t *testing.T) {
		t.Parallel()
		ws := &restoredGateTestWorkspace{
			retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{}},
			head:                       headSHA,
			tree:                       "1111111111111111111111111111111111111111",
		}
		exec := &sourceCorrectionIterationExecution{restoredGateTestExecution: &restoredGateTestExecution{testExecution: &testExecution{}}}
		r, err := NewRunner(Dependencies{
			Workflow:     config.Workflow{Config: config.Default(), Prompt: "Complete the issue"},
			Workspace:    ws,
			AgentBackend: &roundVerdictTestAgent{},
			Logger:       slog.New(slog.DiscardHandler),
		})
		if err != nil {
			t.Fatal(err)
		}
		run := &runnerRun{
			r:              r,
			mode:           RunModeImplement,
			runWorkspace:   ws,
			info:           workspace.Info{Path: t.TempDir(), Branch: "detent/example"},
			workspaceIssue: workspace.Issue{ID: "wi_1", Identifier: "owner/repo#3"},
			backend:        &roundVerdictTestAgent{},
			req: RunRequest{
				Mode:      RunModeImplement,
				Attempt:   1,
				Issue:     connector.Issue{ID: "wi_1", Identifier: "owner/repo#3"},
				Execution: exec,
				reviewSource: func(context.Context, *RunResult, *retainedReviewWorkspace) (string, error) {
					return "Handle empty input slice", &NativeImplementationReviewError{Err: errors.New("sibling reviewer timeout")}
				},
			},
		}
		result := RunResult{
			TurnStarted:  true,
			FinalState:   FinalStateCompleted,
			FinalMessage: completeMsg,
			NativeChange: &NativeChange{
				Changed:                   true,
				ChangeID:                  "chg_3",
				VersionID:                 "ver_3",
				HeadSHA:                   headSHA,
				ImplementationReviewError: "sibling reviewer timeout",
			},
		}
		continued, err := run.handleInSessionReview(t.Context(), t.Context(), &agentTurnExecution{
			turnCount:  1,
			turnResult: AgentTurnResult{ThreadID: "thread-1", SessionID: "session-1"},
		}, &result)
		if err != nil || !continued {
			t.Fatalf("handleInSessionReview() = (continued=%v, err=%v), want (true, nil)", continued, err)
		}
		for _, want := range []string{"Version: ver_3", "Head: " + headSHA, "Handle empty input slice"} {
			if !strings.Contains(run.turnRequest.Prompt, want) {
				t.Errorf("continuation prompt missing %q:\n%s", want, run.turnRequest.Prompt)
			}
		}
	})
}

func TestNonRepairableFailuresDoNotRequestCodeEdits(t *testing.T) {
	t.Parallel()
	const headSHA = "dddddddddddddddddddddddddddddddddddddddd"
	const treeSHA = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"

	t.Run("pre-publication independent base failure does not return sourceRepair", func(t *testing.T) {
		t.Parallel()
		ws := &restoredGateTestWorkspace{
			retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{}},
			head:                       headSHA,
			tree:                       treeSHA,
			finalizationErr: &workspace.ValidationError{
				Stage: workspace.ValidationStageSourceFinalization,
				Result: gate.CommandResult{
					Command:     "make pr-gate",
					ExitCode:    2,
					Attribution: failureattribution.Independent,
					Output:      "FAIL TestPreexistingOnBase",
				},
				Output: "FAIL TestPreexistingOnBase",
				Err:    errors.New("exit status 2"),
			},
		}
		exec := &restoredGateTestExecution{testExecution: &testExecution{}}
		r, err := NewRunner(Dependencies{
			Workflow:     config.Workflow{Config: config.Default(), Prompt: "Complete the issue"},
			Workspace:    ws,
			AgentBackend: &roundVerdictTestAgent{},
			Logger:       slog.New(slog.DiscardHandler),
		})
		if err != nil {
			t.Fatal(err)
		}
		req := RunRequest{
			Mode:               RunModeImplement,
			Issue:              connector.Issue{ID: "wi_1", Identifier: "owner/repo#4"},
			Execution:          exec,
			finalizeNativeWork: true,
			reviewSource:       func(context.Context, *RunResult, *retainedReviewWorkspace) (string, error) { return "", nil },
		}
		_, err = r.prepareExecutionCompletion(t.Context(), req, ws, workspace.Info{Path: t.TempDir(), Branch: "detent/example"}, workspace.Issue{ID: "wi_1"}, AgentResume{ThreadID: "t1", SessionID: "s1"}, true)
		var repair *sourceRepair
		if errors.As(err, &repair) {
			t.Fatalf("prepareExecutionCompletion() returned sourceRepair for independent base failure: %v", err)
		}
	})

	t.Run("pre-publication uncertain push does not return sourceRepair", func(t *testing.T) {
		t.Parallel()
		ws := &restoredGateTestWorkspace{
			retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{}},
			head:                       headSHA,
			tree:                       treeSHA,
			finalizationErr:            errors.Join(errors.New("finalize native work"), checkpoint.ErrUnsafe),
		}
		exec := &restoredGateTestExecution{
			testExecution: &testExecution{
				recovery: tracker.NativeRecovery{
					Attempts: []tracker.NativeAttempt{
						{
							NativeRunData: tracker.NativeRunData{AttemptID: "att-1"},
							Status:        "interrupted",
							Checkpoint: &tracker.NativeCheckpoint{
								HeadSHA:        headSHA,
								ExternalEffect: "git_push",
								EffectID:       "eff-1",
								EffectState:    "ambiguous",
							},
						},
					},
				},
			},
		}
		r, err := NewRunner(Dependencies{
			Workflow:     config.Workflow{Config: config.Default(), Prompt: "Complete the issue"},
			Workspace:    ws,
			AgentBackend: &roundVerdictTestAgent{},
			Logger:       slog.New(slog.DiscardHandler),
		})
		if err != nil {
			t.Fatal(err)
		}
		req := RunRequest{
			Mode:               RunModeImplement,
			Issue:              connector.Issue{ID: "wi_1", Identifier: "owner/repo#4"},
			Execution:          exec,
			finalizeNativeWork: true,
			reviewSource:       func(context.Context, *RunResult, *retainedReviewWorkspace) (string, error) { return "", nil },
		}
		_, err = r.prepareExecutionCompletion(t.Context(), req, ws, workspace.Info{Path: t.TempDir(), Branch: "detent/example"}, workspace.Issue{ID: "wi_1"}, AgentResume{ThreadID: "t1", SessionID: "s1"}, true)
		var repair *sourceRepair
		if errors.As(err, &repair) {
			t.Fatalf("prepareExecutionCompletion() returned sourceRepair for uncertain push: %v", err)
		}
	})

	t.Run("in-session review does not request code edits on cancellation or uncertain push", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name      string
			cancelCtx bool
			uncertain bool
			reviewErr error
			wantErr   error
		}{
			{
				name:      "canceled context",
				cancelCtx: true,
				reviewErr: context.Canceled,
				wantErr:   context.Canceled,
			},
			{
				name:      "uncertain push",
				uncertain: true,
			},
			{
				name:      "fatal worker process reap joined with audit error",
				reviewErr: errors.Join(errors.New("audit unavailable"), ErrWorkerProcessReap),
				wantErr:   ErrWorkerProcessReap,
			},
			{
				name:      "lane revoked",
				reviewErr: ErrLaneRevoked,
				wantErr:   ErrLaneRevoked,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				ws := &restoredGateTestWorkspace{
					retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{}},
					head:                       headSHA,
					tree:                       treeSHA,
				}
				var rec tracker.NativeRecovery
				if tc.uncertain {
					rec = tracker.NativeRecovery{
						Attempts: []tracker.NativeAttempt{
							{
								NativeRunData: tracker.NativeRunData{AttemptID: "att-1"},
								Status:        "interrupted",
								Checkpoint: &tracker.NativeCheckpoint{
									HeadSHA:        headSHA,
									ExternalEffect: "git_push",
									EffectID:       "eff-1",
									EffectState:    "ambiguous",
								},
							},
						},
					}
				}
				exec := &sourceCorrectionIterationExecution{restoredGateTestExecution: &restoredGateTestExecution{testExecution: &testExecution{recovery: rec}}}
				r, err := NewRunner(Dependencies{
					Workflow:     config.Workflow{Config: config.Default(), Prompt: "Complete the issue"},
					Workspace:    ws,
					AgentBackend: &roundVerdictTestAgent{},
					Logger:       slog.New(slog.DiscardHandler),
				})
				if err != nil {
					t.Fatal(err)
				}
				run := &runnerRun{
					r:              r,
					mode:           RunModeImplement,
					runWorkspace:   ws,
					info:           workspace.Info{Path: t.TempDir(), Branch: "detent/example"},
					workspaceIssue: workspace.Issue{ID: "wi_1", Identifier: "owner/repo#4"},
					backend:        &roundVerdictTestAgent{},
					req: RunRequest{
						Mode:      RunModeImplement,
						Attempt:   1,
						Issue:     connector.Issue{ID: "wi_1", Identifier: "owner/repo#4"},
						Execution: exec,
						reviewSource: func(context.Context, *RunResult, *retainedReviewWorkspace) (string, error) {
							return "Fix review finding", tc.reviewErr
						},
					},
				}
				sessionCtx, cancel := context.WithCancel(t.Context())
				if tc.cancelCtx {
					cancel()
				} else {
					defer cancel()
				}
				result := RunResult{
					TurnStarted:  true,
					FinalState:   FinalStateCompleted,
					NativeChange: &NativeChange{Changed: true, ChangeID: "chg_4", VersionID: "ver_4", HeadSHA: headSHA},
				}
				continued, gotErr := run.handleInSessionReview(sessionCtx, t.Context(), &agentTurnExecution{
					turnCount:  1,
					turnResult: AgentTurnResult{ThreadID: "thread-1", SessionID: "session-1"},
				}, &result)
				if continued {
					t.Fatalf("handleInSessionReview() continued = true for %s, want false", tc.name)
				}
				if tc.wantErr != nil && !errors.Is(gotErr, tc.wantErr) {
					t.Fatalf("handleInSessionReview() err = %v, want %v", gotErr, tc.wantErr)
				}
				if exec.prepareCalls != 0 {
					t.Fatalf("PrepareSourceIteration calls = %d for %s, want 0", exec.prepareCalls, tc.name)
				}
			})
		}
	})

	t.Run("restored review does not request code edits on fatal error with feedback", func(t *testing.T) {
		t.Parallel()
		t0 := time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)
		completeMsg := "done\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"
		for _, tc := range []struct {
			name      string
			reviewErr error
			wantErr   error
		}{
			{
				name:      "fatal worker process reap joined with audit error",
				reviewErr: errors.Join(errors.New("audit unavailable"), ErrWorkerProcessReap),
				wantErr:   ErrWorkerProcessReap,
			},
			{
				name:      "lane revoked",
				reviewErr: ErrLaneRevoked,
				wantErr:   ErrLaneRevoked,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var implTurns atomic.Int64
				auditEntered := make(chan struct{})
				var auditOnce sync.Once
				validatorDone := make(chan struct{})
				var validatorOnce sync.Once
				backend := &postImplActivityBackend{
					onTurnCtx: func(turnCtx context.Context, req AgentTurnRequest, turn int, emit func(AgentUpdate) error) error {
						if !req.ReadOnly {
							implTurns.Add(1)
							return nil
						}
						if err := emit(AgentUpdate{Type: AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 7500 + turn, GroupID: 7500 + turn, StartedAt: t0}}); err != nil {
							return err
						}
						if strings.Contains(req.Prompt, "independent security auditor") {
							auditOnce.Do(func() { close(auditEntered) })
							select {
							case <-validatorDone:
							case <-turnCtx.Done():
							}
							return tc.reviewErr
						}
						select {
						case <-auditEntered:
						case <-turnCtx.Done():
							return turnCtx.Err()
						}
						defer validatorOnce.Do(func() { close(validatorDone) })
						if err := emit(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: "thread-val", TurnID: "turn-val", ProviderSessionID: "sess-val"}); err != nil {
							return err
						}
						if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: `{"verdict":"rework","summary":"Fix review finding","confidence":0.95}`}); err != nil {
							return err
						}
						return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, ThreadID: "thread-val", TurnID: "turn-val", ProviderSessionID: "sess-val", Status: "completed"})
					},
				}
				var events []string
				exec := &unifiedRepairExecution{
					projectGateRetryExecution: &projectGateRetryExecution{
						gateOrderExecution: &gateOrderExecution{
							postImplActivityExecution: &postImplActivityExecution{headSHA: headSHA},
							events:                    &events,
							recovery: tracker.NativeRecovery{
								Issue: tracker.NativeIssue{NativeReference: tracker.NativeReference{ProjectID: "prj_1"}},
								ChangeDetail: &tracker.ChangeDetail{
									Versions: []tracker.ChangeVersion{
										{ID: "ver_order", ChangeID: "chg_order", CreatedAt: t0},
									},
								},
							},
						},
					},
				}
				ws := &unifiedRepairWorkspace{
					projectGateSequenceWorkspace: &projectGateSequenceWorkspace{
						postImplActivityWorkspace: postImplActivityWorkspace{
							completedExecutionWorkspace: completedExecutionWorkspace{
								retainedExecutionWorkspace: retainedExecutionWorkspace{
									fakeWorkspaceBackend: &fakeWorkspaceBackend{
										info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "detent/issue-4"},
									},
								},
							},
						},
					},
					headSHA: headSHA,
				}
				r, err := NewRunner(Dependencies{
					ProcessSource: emptyProcessSource,
					Now:           func() time.Time { return t0 },
					Store:         &fakeSessionStore{sessionID: 1},
					Workflow: config.Workflow{
						Prompt: "Complete the issue",
						Config: config.Config{Gate: gate.Config{
							AutomatedReview: gate.AutomatedReviewOff,
							Validator:       gate.ValidatorConfig{Enabled: true},
							SecurityAudit:   gate.SecurityAuditConfig{Enabled: true},
						}},
					},
					Workspace:    ws,
					AgentBackend: backend,
					Logger:       slog.New(slog.DiscardHandler),
				})
				if err != nil {
					t.Fatal(err)
				}
				_, runErr := r.Run(t.Context(), RunRequest{
					Execution:            exec,
					Issue:                connector.Issue{ID: "native", Identifier: "owner/repo#4"},
					Mode:                 RunModeImplement,
					WorkAttemptID:        1,
					Generation:           1,
					DeferExecutionFinish: true,
					NativeReviewContinuation: &NativeReviewContinuation{
						Source:       tracker.NativeChangeReference{ChangeID: "chg_order", VersionID: "ver_order", HeadSHA: headSHA},
						FinalMessage: completeMsg,
					},
				})
				if !errors.Is(runErr, tc.wantErr) {
					t.Fatalf("Run() err = %v, want %v", runErr, tc.wantErr)
				}
				if got := implTurns.Load(); got != 0 {
					t.Fatalf("implementation turns = %d, want 0", got)
				}
				if exec.prepareIterations != 0 {
					t.Fatalf("PrepareSourceIteration calls = %d, want 0", exec.prepareIterations)
				}
			})
		}
	})

	t.Run("restored review carries rework findings across ordinary sibling error while halting publication", func(t *testing.T) {
		t.Parallel()
		t0 := time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)
		completeMsg := "done\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"
		var (
			implMu         sync.Mutex
			implPrompts    []string
			auditCalls     atomic.Int64
			validatorCalls atomic.Int64
		)
		auditEntered := make(chan struct{})
		var auditOnce sync.Once
		validatorDone := make(chan struct{})
		var validatorOnce sync.Once
		backend := &postImplActivityBackend{
			onTurnCtx: func(turnCtx context.Context, req AgentTurnRequest, turn int, emit func(AgentUpdate) error) error {
				if err := emit(AgentUpdate{Type: AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 7600 + turn, GroupID: 7600 + turn, StartedAt: t0}}); err != nil {
					return err
				}
				if !req.ReadOnly {
					implMu.Lock()
					implPrompts = append(implPrompts, req.Prompt)
					implMu.Unlock()
					if err := emit(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: "thread-fix", TurnID: "turn-fix", ProviderSessionID: "sess-fix"}); err != nil {
						return err
					}
					if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: completeMsg}); err != nil {
						return err
					}
					return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, ThreadID: "thread-fix", TurnID: "turn-fix", ProviderSessionID: "sess-fix", Status: "completed"})
				}
				if strings.Contains(req.Prompt, "independent security auditor") {
					if auditCalls.Add(1) == 1 {
						auditOnce.Do(func() { close(auditEntered) })
						select {
						case <-validatorDone:
						case <-turnCtx.Done():
						}
						return errors.New("audit unavailable")
					}
					if err := emit(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: "thread-aud", TurnID: "turn-aud", ProviderSessionID: "sess-aud"}); err != nil {
						return err
					}
					if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: `{"verdict":"pass","summary":"No findings","findings":[]}`}); err != nil {
						return err
					}
					return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, ThreadID: "thread-aud", TurnID: "turn-aud", ProviderSessionID: "sess-aud", Status: "completed"})
				}
				call := validatorCalls.Add(1)
				if call == 1 {
					select {
					case <-auditEntered:
					case <-turnCtx.Done():
						return turnCtx.Err()
					}
					defer validatorOnce.Do(func() { close(validatorDone) })
				}
				if err := emit(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: "thread-val", TurnID: "turn-val", ProviderSessionID: "sess-val"}); err != nil {
					return err
				}
				delta := `{"verdict":"pass","summary":"fixed","confidence":0.95}`
				if call == 1 {
					delta = `{"verdict":"rework","summary":"Fix review finding","confidence":0.95}`
				}
				if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: delta}); err != nil {
					return err
				}
				return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, ThreadID: "thread-val", TurnID: "turn-val", ProviderSessionID: "sess-val", Status: "completed"})
			},
		}
		var events []string
		var eventsBeforeEdit []string
		var validatorBeforeEdit *gate.ValidatorResult
		var exec *unifiedRepairExecution
		exec = &unifiedRepairExecution{
			projectGateRetryExecution: &projectGateRetryExecution{
				gateOrderExecution: &gateOrderExecution{
					postImplActivityExecution: &postImplActivityExecution{headSHA: headSHA},
					events:                    &events,
					recovery: tracker.NativeRecovery{
						Issue: tracker.NativeIssue{NativeReference: tracker.NativeReference{ProjectID: "prj_1"}},
						ChangeDetail: &tracker.ChangeDetail{
							Versions: []tracker.ChangeVersion{
								{ID: "ver_order", ChangeID: "chg_order", CreatedAt: t0},
							},
						},
					},
				},
				onPrepare: func(call int) {
					if call == 1 {
						exec.eventsMu.Lock()
						eventsBeforeEdit = append([]string(nil), events...)
						validatorBeforeEdit = exec.validatorResult
						exec.eventsMu.Unlock()
					}
				},
			},
		}
		ws := &unifiedRepairWorkspace{
			projectGateSequenceWorkspace: &projectGateSequenceWorkspace{
				postImplActivityWorkspace: postImplActivityWorkspace{
					completedExecutionWorkspace: completedExecutionWorkspace{
						retainedExecutionWorkspace: retainedExecutionWorkspace{
							fakeWorkspaceBackend: &fakeWorkspaceBackend{
								info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "detent/issue-4"},
								recoveryStates: []workspace.RecoveryState{
									{HeadSHA: headSHA, WorkspaceFingerprint: "fp-4"},
								},
							},
						},
					},
				},
				results: []gate.CommandResult{{Command: "true", ExitCode: 0, HeadSHA: headSHA}},
			},
			headSHA: headSHA,
		}
		r, err := NewRunner(Dependencies{
			ProcessSource: emptyProcessSource,
			Now:           func() time.Time { return t0 },
			Store:         &fakeSessionStore{sessionID: 1},
			Workflow: config.Workflow{
				Prompt: "Complete the issue",
				Config: config.Config{Gate: gate.Config{
					AutomatedReview: gate.AutomatedReviewOff,
					Validator:       gate.ValidatorConfig{Enabled: true},
					SecurityAudit:   gate.SecurityAuditConfig{Enabled: true},
				}},
			},
			Workspace:    ws,
			AgentBackend: backend,
			Logger:       slog.New(slog.DiscardHandler),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, runErr := r.Run(t.Context(), RunRequest{
			Execution:            exec,
			Issue:                connector.Issue{ID: "native", Identifier: "owner/repo#4"},
			Mode:                 RunModeImplement,
			WorkAttemptID:        1,
			Generation:           1,
			DeferExecutionFinish: true,
			NativeReviewContinuation: &NativeReviewContinuation{
				Source:       tracker.NativeChangeReference{ChangeID: "chg_order", VersionID: "ver_order", HeadSHA: headSHA},
				FinalMessage: completeMsg,
			},
		})
		if runErr != nil {
			t.Fatalf("Run() err = %v, want nil", runErr)
		}
		if len(eventsBeforeEdit) != 0 {
			t.Fatalf("published events before corrective edit = %v, want none (publication must stay halted on sibling error)", eventsBeforeEdit)
		}
		if validatorBeforeEdit != nil {
			t.Fatalf("validator published before corrective edit = %+v, want nil", validatorBeforeEdit)
		}
		implMu.Lock()
		gotPrompts := append([]string(nil), implPrompts...)
		implMu.Unlock()
		if len(gotPrompts) != 1 {
			t.Fatalf("implementation turns = %d, want 1", len(gotPrompts))
		}
		if exec.prepareIterations != 1 {
			t.Fatalf("PrepareSourceIteration calls = %d, want 1", exec.prepareIterations)
		}
		if !strings.Contains(gotPrompts[0], "Fix review finding") {
			t.Fatalf("corrective prompt missing %q:\n%s", "Fix review finding", gotPrompts[0])
		}
	})
}

type timeoutRepairExecution struct {
	*unifiedRepairExecution
	nextPhase string
}

func (e *timeoutRepairExecution) PhaseReceipts(context.Context, string) (*tracker.NativePhaseContinuation, error) {
	phase := e.nextPhase
	if phase == "" {
		phase = RunModeImplement
	}
	return &tracker.NativePhaseContinuation{NextPhase: phase}, nil
}

func (e *timeoutRepairExecution) VerifyPhaseAuthority(context.Context) error {
	return nil
}

func (e *timeoutRepairExecution) RecordPhaseReceipt(context.Context, string, string, string, string, string) error {
	return nil
}

type timeoutRepairWorkspace struct {
	*unifiedRepairWorkspace
}

func (w *timeoutRepairWorkspace) PushItemPhase(context.Context, workspace.Info, workspace.Issue, func(context.Context) error) (string, string, string, error) {
	return w.headSHA, "base-sha", "detent/issue-5", nil
}

func (w *timeoutRepairWorkspace) ItemPhaseHead(context.Context, workspace.Info, workspace.Issue) (string, string, error) {
	return w.headSHA, "base-sha", nil
}

type timeoutFallbackRepairBackend struct {
	*postImplActivityBackend
	verifyErr error
}

func (b *timeoutFallbackRepairBackend) VerifyResume(context.Context, AgentProcessRequest, AgentResume) error {
	return b.verifyErr
}

func TestRestoredAndLiveRepairsPreserveActiveCorrectionThroughTimeout(t *testing.T) {
	t.Parallel()
	const headSHA = "ffffffffffffffffffffffffffffffffffffffff"
	t0 := time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)
	completeMsg := "done\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"

	for _, tc := range []struct {
		name     string
		restored bool
	}{
		{name: "live repair preserves activeCorrection through timeout", restored: false},
		{name: "restored repair preserves activeCorrection through timeout", restored: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var implPrompts []string
			var implMu sync.Mutex
			timedOut := false
			backend := &timeoutFallbackRepairBackend{
				verifyErr: ErrAgentResumeUnavailable,
				postImplActivityBackend: &postImplActivityBackend{
					onTurnCtx: func(_ context.Context, req AgentTurnRequest, turn int, emit func(AgentUpdate) error) error {
						if err := emit(AgentUpdate{Type: AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 8000 + turn, GroupID: 8000 + turn, StartedAt: t0}}); err != nil {
							return err
						}
						implMu.Lock()
						implPrompts = append(implPrompts, req.Prompt)
						turnIdx := len(implPrompts)
						implMu.Unlock()
						if err := emit(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: "thread-timeout", TurnID: "turn-timeout", ProviderSessionID: "sess-timeout"}); err != nil {
							return err
						}
						shouldTimeout := (tc.restored && turnIdx == 1) || (!tc.restored && turnIdx == 2)
						if shouldTimeout && !timedOut {
							timedOut = true
							return &sessiontimeout.Error{Kind: sessiontimeout.CommandDeadline, Limit: time.Minute}
						}
						if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: completeMsg}); err != nil {
							return err
						}
						return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, ThreadID: "thread-timeout", TurnID: "turn-timeout", ProviderSessionID: "sess-timeout", Status: "completed"})
					},
				},
			}
			var events []string
			nextPhase := RunModeImplement
			if tc.restored {
				nextPhase = "review"
			}
			exec := &timeoutRepairExecution{
				nextPhase: nextPhase,
				unifiedRepairExecution: &unifiedRepairExecution{
					projectGateRetryExecution: &projectGateRetryExecution{
						gateOrderExecution: &gateOrderExecution{
							postImplActivityExecution: &postImplActivityExecution{headSHA: headSHA},
							events:                    &events,
							recovery: tracker.NativeRecovery{
								Issue: tracker.NativeIssue{NativeReference: tracker.NativeReference{ProjectID: "prj_1"}},
								ChangeDetail: &tracker.ChangeDetail{
									Versions: []tracker.ChangeVersion{
										{ID: "ver_order", ChangeID: "chg_order", CreatedAt: t0},
									},
								},
							},
						},
					},
				},
			}
			ws := &timeoutRepairWorkspace{
				unifiedRepairWorkspace: &unifiedRepairWorkspace{
					projectGateSequenceWorkspace: &projectGateSequenceWorkspace{
						postImplActivityWorkspace: postImplActivityWorkspace{
							completedExecutionWorkspace: completedExecutionWorkspace{
								retainedExecutionWorkspace: retainedExecutionWorkspace{
									fakeWorkspaceBackend: &fakeWorkspaceBackend{
										info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "detent/issue-5"},
										recoveryStates: []workspace.RecoveryState{
											{HeadSHA: headSHA, WorkspaceFingerprint: "fp-5"},
										},
									},
								},
							},
						},
						results: []gate.CommandResult{
							{Command: "make pr-gate", ExitCode: 2, HeadSHA: headSHA, Output: "FAIL TestActiveCorrectionPreserved"},
							{Command: "make pr-gate", ExitCode: 0, HeadSHA: headSHA, Output: "ok"},
						},
					},
					headSHA: headSHA,
				},
			}
			r, err := NewRunner(Dependencies{
				ProcessSource: emptyProcessSource,
				Now:           func() time.Time { return t0 },
				Store:         &fakeSessionStore{sessionID: 1},
				Workflow: config.Workflow{
					Prompt: "Implement the requested fix.",
					Config: config.Config{
						Agent: config.Agent{MaxTurns: 1, MaxTurnDurationMS: int(time.Minute / time.Millisecond), MaxRetryBackoffMS: 1},
						Gate: gate.Config{
							Kind:            gate.KindCommand,
							Run:             "make pr-gate",
							AutomatedReview: gate.AutomatedReviewOff,
							Validator:       gate.ValidatorConfig{Enabled: false},
						},
					},
				},
				Workspace:    ws,
				AgentBackend: backend,
				Logger:       slog.New(slog.DiscardHandler),
			})
			if err != nil {
				t.Fatal(err)
			}
			req := RunRequest{
				Execution:            exec,
				Issue:                connector.Issue{ID: "native", Identifier: "owner/repo#5"},
				Mode:                 RunModeImplement,
				WorkAttemptID:        1,
				Generation:           1,
				DeferExecutionFinish: true,
			}
			if tc.restored {
				req.NativeReviewContinuation = &NativeReviewContinuation{
					Source:       tracker.NativeChangeReference{ChangeID: "chg_order", VersionID: "ver_order", HeadSHA: headSHA},
					FinalMessage: completeMsg,
				}
			}
			_, runErr := r.Run(t.Context(), req)
			if runErr != nil {
				t.Fatalf("Run() error = %v, want nil", runErr)
			}
			wantTurns := 3
			if tc.restored {
				wantTurns = 2
			}
			if len(implPrompts) != wantTurns {
				t.Fatalf("implementation turns = %d, want %d", len(implPrompts), wantTurns)
			}
			fallbackPrompt := implPrompts[len(implPrompts)-1]
			for _, want := range []string{
				"Fresh session handoff",
				"Failed command: make pr-gate (exit 2): FAIL TestActiveCorrectionPreserved",
				"Version: ver_order",
				"Head: " + headSHA,
				"FAIL TestActiveCorrectionPreserved",
				"The previous round ended before completing this phase.",
			} {
				if !strings.Contains(fallbackPrompt, want) {
					t.Errorf("fallback prompt missing %q:\n%s", want, fallbackPrompt)
				}
			}
		})
	}
}
