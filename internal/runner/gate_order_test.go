package runner

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type gateOrderExecution struct {
	*postImplActivityExecution
	eventsMu        sync.Mutex
	events          *[]string
	auditResult     *tracker.SecurityAuditReview
	reviewResult    *gate.ValidatorResult
	validatorResult *gate.ValidatorResult
	validation      *gate.CommandResult
	recovery        tracker.NativeRecovery
}

func (e *gateOrderExecution) Recovery() tracker.NativeRecovery {
	if len(e.recovery.Attempts) > 0 || e.recovery.Issue.ProjectID != "" {
		return e.recovery
	}
	return e.postImplActivityExecution.Recovery()
}

func (e *gateOrderExecution) recordEvent(ev string) {
	e.eventsMu.Lock()
	*e.events = append(*e.events, ev)
	e.eventsMu.Unlock()
}

func (e *gateOrderExecution) snapshotEvents() []string {
	e.eventsMu.Lock()
	defer e.eventsMu.Unlock()
	return slices.Clone(*e.events)
}

func (e *gateOrderExecution) PrepareFinish(ctx context.Context, outcome, body string, failure *tracker.NativeTerminalFailure) error {
	return e.postImplActivityExecution.PrepareFinish(ctx, outcome, body, failure)
}

func (e *gateOrderExecution) RecordSecurityAudit(_ context.Context, review tracker.SecurityAuditReview) error {
	e.eventsMu.Lock()
	*e.events = append(*e.events, "security_audit")
	copied := review
	e.auditResult = &copied
	e.eventsMu.Unlock()
	e.mu.Lock()
	e.auditRecorded = true
	e.mu.Unlock()
	return nil
}

func (e *gateOrderExecution) RecordReview(_ context.Context, result gate.ValidatorResult) error {
	e.eventsMu.Lock()
	*e.events = append(*e.events, "review")
	copied := result
	e.reviewResult = &copied
	e.eventsMu.Unlock()
	e.mu.Lock()
	e.reviewRecorded = true
	e.mu.Unlock()
	return nil
}

func (e *gateOrderExecution) RecordValidator(_ context.Context, result gate.ValidatorResult) error {
	e.eventsMu.Lock()
	*e.events = append(*e.events, "validator")
	copied := result
	e.validatorResult = &copied
	e.eventsMu.Unlock()
	e.mu.Lock()
	e.validatorRecorded = true
	e.mu.Unlock()
	return nil
}

func (e *gateOrderExecution) RecordSourceValidation(_ context.Context, result gate.CommandResult) error {
	e.eventsMu.Lock()
	*e.events = append(*e.events, "gate_recorded")
	copied := result
	e.validation = &copied
	e.eventsMu.Unlock()
	e.mu.Lock()
	e.sourceValidations++
	e.mu.Unlock()
	return nil
}

func (e *gateOrderExecution) NativeChange() *NativeChange {
	e.eventsMu.Lock()
	defer e.eventsMu.Unlock()
	reviewed := e.auditResult == nil || e.auditResult.Verdict == gate.ValidatorVerdictPass
	if e.reviewResult != nil && e.reviewResult.Verdict != gate.ValidatorVerdictPass {
		reviewed = false
	}
	if e.validatorResult != nil && e.validatorResult.Verdict != gate.ValidatorVerdictPass {
		reviewed = false
	}
	return &NativeChange{
		Changed:              true,
		ChangeID:             "chg_order",
		VersionID:            "ver_order",
		HeadSHA:              e.headSHA,
		Reviewed:             reviewed,
		SecurityAudit:        e.auditResult,
		ImplementationReview: e.reviewResult,
		Validator:            e.validatorResult,
	}
}

func TestNativeFinalizationRunsCommandGateLast(t *testing.T) {
	t.Parallel()
	const headSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	tests := []struct {
		name             string
		auditEnabled     bool
		reviewEnabled    bool
		validatorEnabled bool
		auditVerdict     string
		reviewVerdict    string
		validatorVerdict string
		gateExit         int
		gateOutput       string
		wantGateCalls    int
		wantErr          bool
		wantReworkStage  string
	}{
		{
			name:             "security_audit rejects skips gate and routes to rework",
			auditEnabled:     true,
			reviewEnabled:    true,
			validatorEnabled: true,
			auditVerdict:     "rework",
			reviewVerdict:    "pass",
			validatorVerdict: "pass",
			wantGateCalls:    0,
			wantReworkStage:  "security_audit",
		},
		{
			name:             "review rejects skips gate and routes to rework",
			auditEnabled:     true,
			reviewEnabled:    true,
			validatorEnabled: true,
			auditVerdict:     "pass",
			reviewVerdict:    "rework",
			validatorVerdict: "pass",
			wantGateCalls:    0,
			wantReworkStage:  "review",
		},
		{
			name:             "validator rejects skips gate and routes to rework",
			auditEnabled:     true,
			reviewEnabled:    true,
			validatorEnabled: true,
			auditVerdict:     "pass",
			reviewVerdict:    "pass",
			validatorVerdict: "rework",
			wantGateCalls:    0,
			wantReworkStage:  "validator",
		},
		{
			name:             "all three approve runs gate once and completes",
			auditEnabled:     true,
			reviewEnabled:    true,
			validatorEnabled: true,
			auditVerdict:     "pass",
			reviewVerdict:    "pass",
			validatorVerdict: "pass",
			wantGateCalls:    1,
		},
		{
			name:             "all three approve and gate fails routes to rework with evidence",
			auditEnabled:     true,
			reviewEnabled:    true,
			validatorEnabled: true,
			auditVerdict:     "pass",
			reviewVerdict:    "pass",
			validatorVerdict: "pass",
			gateExit:         1,
			gateOutput:       "FAIL TestProjectGate: expected 200 got 500",
			wantGateCalls:    1,
			wantErr:          true,
		},
		{
			name:             "all three disabled still runs gate before completing",
			auditEnabled:     false,
			reviewEnabled:    false,
			validatorEnabled: false,
			wantGateCalls:    1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var events []string
			exec := &gateOrderExecution{
				postImplActivityExecution: &postImplActivityExecution{headSHA: headSHA},
				events:                    &events,
			}
			ws := &postImplActivityWorkspace{
				completedExecutionWorkspace: completedExecutionWorkspace{
					retainedExecutionWorkspace: retainedExecutionWorkspace{
						fakeWorkspaceBackend: &fakeWorkspaceBackend{
							info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"},
							recoveryStates: []workspace.RecoveryState{
								{HeadSHA: headSHA, WorkspaceFingerprint: "finalized-digest"},
							},
						},
					},
					validationExit:   tc.gateExit,
					validationOutput: tc.gateOutput,
					onValidation: func() {
						exec.recordEvent("gate_run")
					},
				},
			}

			t0 := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
			backend := &postImplActivityBackend{
				onTurnCtx: func(_ context.Context, req AgentTurnRequest, turn int, emit func(AgentUpdate) error) error {
					if err := emit(AgentUpdate{Type: AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 4242 + turn, GroupID: 4242 + turn, StartedAt: t0}}); err != nil {
						return err
					}
					var delta string
					switch {
					case strings.Contains(req.Prompt, "independent security auditor"):
						if tc.auditVerdict == "rework" {
							delta = `{"verdict":"fail","summary":"Security finding","findings":[{"id":"sec-1","severity":"p1","certainty":"confirmed","body":"SQL injection"}]}`
						} else {
							delta = `{"verdict":"pass","summary":"No findings","findings":[]}`
						}
					case strings.Contains(req.Prompt, "independent Detent implementation reviewer"):
						if tc.reviewVerdict == "rework" {
							delta = `{"verdict":"rework","score":0.4,"summary":"Implementation defect","findings":[{"severity":"p1","body":"Nil dereference"}],"criteria_evidence":[]}`
						} else {
							delta = `{"verdict":"pass","score":1.0,"summary":"Review passed","findings":[],"criteria_evidence":[]}`
						}
					case strings.Contains(req.Prompt, "Detent validator-agent"):
						if tc.validatorVerdict == "rework" {
							delta = `{"verdict":"rework","score":0.4,"summary":"Acceptance failed","findings":[{"severity":"p1","body":"Missing criterion"}],"criteria_evidence":[]}`
						} else {
							delta = `{"verdict":"pass","score":1.0,"summary":"Acceptance passed","findings":[],"criteria_evidence":[]}`
						}
					default:
						delta = "Implementation complete.\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"
					}
					if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: delta}); err != nil {
						return err
					}
					return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
				},
			}

			reviewMode := gate.AutomatedReviewOff
			if tc.reviewEnabled {
				reviewMode = gate.AutomatedReviewRequired
			}
			r, err := NewRunner(Dependencies{
				ProcessSource:     emptyProcessSource,
				Now:               func() time.Time { return t0 },
				SecurityAuditRoot: t.TempDir(),
				Store:             &fakeSessionStore{sessionID: 1},
				Workflow: config.Workflow{Config: config.Config{Gate: gate.Config{
					Kind:            gate.KindCommand,
					Run:             "make pr-gate",
					SecurityAudit:   gate.SecurityAuditConfig{Enabled: tc.auditEnabled, BlockOn: []string{"p1"}},
					AutomatedReview: reviewMode,
					Validator:       gate.ValidatorConfig{Enabled: tc.validatorEnabled},
				}}},
				Workspace:    ws,
				AgentBackend: backend,
			})
			if err != nil {
				t.Fatal(err)
			}

			res, runErr := r.Run(t.Context(), RunRequest{
				Execution:            exec,
				Issue:                connector.Issue{ID: "native", Identifier: "native#1"},
				Mode:                 RunModeImplement,
				WorkAttemptID:        1,
				Generation:           1,
				DeferExecutionFinish: true,
			})
			if (runErr != nil) != tc.wantErr {
				t.Fatalf("Run() error = %v, wantErr = %t", runErr, tc.wantErr)
			}
			gotEvents := exec.snapshotEvents()
			if ws.validationCalls != tc.wantGateCalls {
				t.Fatalf("gate.run calls = %d, want %d (events=%v)", ws.validationCalls, tc.wantGateCalls, gotEvents)
			}
			if tc.wantGateCalls == 0 {
				if slices.Contains(gotEvents, "gate_run") || slices.Contains(gotEvents, "gate_recorded") {
					t.Fatalf("gate ran despite rejection: events=%v", gotEvents)
				}
			} else {
				gateIdx := slices.Index(gotEvents, "gate_run")
				recIdx := slices.Index(gotEvents, "gate_recorded")
				if gateIdx < 0 || recIdx <= gateIdx {
					t.Fatalf("expected gate_run before gate_recorded, got %v", gotEvents)
				}
				if tc.auditEnabled {
					if idx := slices.Index(gotEvents, "security_audit"); idx < 0 || idx > gateIdx {
						t.Fatalf("security_audit must complete before gate_run: %v", gotEvents)
					}
				}
				if tc.reviewEnabled {
					if idx := slices.Index(gotEvents, "review"); idx < 0 || idx > gateIdx {
						t.Fatalf("review must complete before gate_run: %v", gotEvents)
					}
				}
				if tc.validatorEnabled {
					if idx := slices.Index(gotEvents, "validator"); idx < 0 || idx > gateIdx {
						t.Fatalf("validator must complete before gate_run: %v", gotEvents)
					}
				}
			}
			if tc.wantErr {
				var valErr *workspace.ValidationError
				if !errors.As(runErr, &valErr) || !strings.Contains(valErr.Output, tc.gateOutput) {
					t.Fatalf("gate failure error = %v, want ValidationError containing %q", runErr, tc.gateOutput)
				}
				if exec.validation == nil || exec.validation.ExitCode != tc.gateExit {
					t.Fatalf("recorded validation = %+v, want exit %d", exec.validation, tc.gateExit)
				}
				return
			}
			switch tc.wantReworkStage {
			case "security_audit":
				if res.NativeChange == nil || res.NativeChange.SecurityAudit == nil || res.NativeChange.SecurityAudit.Verdict != "rework" || res.NativeChange.Reviewed {
					t.Fatalf("security audit rework missing: %+v", res.NativeChange)
				}
			case "review":
				if res.NativeChange == nil || res.NativeChange.ImplementationReview == nil || res.NativeChange.ImplementationReview.Verdict != "rework" || res.NativeChange.Reviewed {
					t.Fatalf("review rework missing: %+v", res.NativeChange)
				}
			case "validator":
				if res.NativeChange == nil || res.NativeChange.Validator == nil || res.NativeChange.Validator.Verdict != "rework" || res.NativeChange.Reviewed {
					t.Fatalf("validator rework missing: %+v", res.NativeChange)
				}
			default:
				if exec.validation == nil || exec.validation.ExitCode != 0 || exec.validation.HeadSHA != headSHA {
					t.Fatalf("passing gate validation not recorded: %+v", exec.validation)
				}
				if res.NativeChange != nil && !res.NativeChange.Reviewed {
					t.Fatalf("expected approved NativeChange, got %+v", res.NativeChange)
				}
			}
		})
	}
}

func TestValidateNativeChangeRunsEvaluationsConcurrentlyAndCancelsSiblings(t *testing.T) {
	t.Parallel()
	const headSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	tests := []struct {
		name          string
		rejectStage   string
		wantGateCalls int
	}{
		{name: "all three run concurrently and approve then run gate once", rejectStage: "", wantGateCalls: 1},
		{name: "security_audit rejection cancels review and validator and skips gate", rejectStage: "security_audit", wantGateCalls: 0},
		{name: "review rejection cancels security_audit and validator and skips gate", rejectStage: "review", wantGateCalls: 0},
		{name: "validator rejection cancels security_audit and review and skips gate", rejectStage: "validator", wantGateCalls: 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var events []string
			exec := &gateOrderExecution{
				postImplActivityExecution: &postImplActivityExecution{headSHA: headSHA},
				events:                    &events,
			}
			ws := &postImplActivityWorkspace{
				completedExecutionWorkspace: completedExecutionWorkspace{
					retainedExecutionWorkspace: retainedExecutionWorkspace{
						fakeWorkspaceBackend: &fakeWorkspaceBackend{
							info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"},
							recoveryStates: []workspace.RecoveryState{
								{HeadSHA: headSHA, WorkspaceFingerprint: "finalized-digest"},
							},
						},
					},
					onValidation: func() {
						exec.recordEvent("gate_run")
					},
				},
			}

			// 3-way synchronization barrier proves all 3 evaluations run concurrently.
			var arrived atomic.Int32
			allArrived := make(chan struct{})
			var canceledSiblings atomic.Int32
			runCtx, cancelRun := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancelRun()

			t0 := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
			backend := &postImplActivityBackend{
				onTurnCtx: func(turnCtx context.Context, req AgentTurnRequest, turn int, emit func(AgentUpdate) error) error {
					if err := emit(AgentUpdate{Type: AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 5242 + turn, GroupID: 5242 + turn, StartedAt: t0}}); err != nil {
						return err
					}
					stage := "implement"
					switch {
					case strings.Contains(req.Prompt, "independent security auditor"):
						stage = "security_audit"
					case strings.Contains(req.Prompt, "independent Detent implementation reviewer"):
						stage = "review"
					case strings.Contains(req.Prompt, "Detent validator-agent"):
						stage = "validator"
					}
					if stage == "implement" {
						if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: "Done.\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"}); err != nil {
							return err
						}
						return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
					}

					if arrived.Add(1) == 3 {
						close(allArrived)
					}
					select {
					case <-allArrived:
					case <-turnCtx.Done():
						return turnCtx.Err()
					}

					if tc.rejectStage != "" && tc.rejectStage != "validator" && stage != tc.rejectStage {
						<-turnCtx.Done()
						canceledSiblings.Add(1)
						return turnCtx.Err()
					}

					var delta string
					switch stage {
					case "security_audit":
						if tc.rejectStage == "security_audit" {
							delta = `{"verdict":"fail","summary":"Security defect","findings":[{"id":"sec-1","severity":"p1","certainty":"confirmed","body":"Injection"}]}`
						} else {
							delta = `{"verdict":"pass","summary":"No findings","findings":[]}`
						}
					case "review":
						if tc.rejectStage == "review" {
							delta = `{"verdict":"rework","score":0.2,"summary":"Review defect","findings":[{"severity":"p1","body":"Bug"}],"criteria_evidence":[]}`
						} else {
							delta = `{"verdict":"pass","score":1.0,"summary":"Review passed","findings":[],"criteria_evidence":[]}`
						}
					case "validator":
						if tc.rejectStage == "validator" {
							delta = `{"verdict":"rework","score":0.2,"summary":"Validation defect","findings":[{"severity":"p1","body":"Missing"}],"criteria_evidence":[]}`
						} else {
							delta = `{"verdict":"pass","score":1.0,"summary":"Validation passed","findings":[],"criteria_evidence":[]}`
						}
					}
					if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: delta}); err != nil {
						return err
					}
					return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
				},
			}

			r, err := NewRunner(Dependencies{
				ProcessSource:     emptyProcessSource,
				Now:               func() time.Time { return t0 },
				SecurityAuditRoot: t.TempDir(),
				Store:             &fakeSessionStore{sessionID: 1},
				Workflow: config.Workflow{Config: config.Config{Gate: gate.Config{
					Kind:            gate.KindCommand,
					Run:             "make pr-gate",
					SecurityAudit:   gate.SecurityAuditConfig{Enabled: true, BlockOn: []string{"p1"}},
					AutomatedReview: gate.AutomatedReviewRequired,
					Validator:       gate.ValidatorConfig{Enabled: true},
				}}},
				Workspace:    ws,
				AgentBackend: backend,
			})
			if err != nil {
				t.Fatal(err)
			}

			_, runErr := r.Run(runCtx, RunRequest{
				Execution:            exec,
				Issue:                connector.Issue{ID: "native", Identifier: "native#1"},
				Mode:                 RunModeImplement,
				WorkAttemptID:        1,
				Generation:           1,
				DeferExecutionFinish: true,
			})
			if runErr != nil {
				t.Fatalf("Run() error = %v, want nil", runErr)
			}
			if arrived.Load() != 3 {
				t.Fatalf("concurrent barrier arrived = %d, want 3", arrived.Load())
			}
			if tc.rejectStage != "" && tc.rejectStage != "validator" && canceledSiblings.Load() != 2 {
				t.Fatalf("canceled siblings = %d, want 2", canceledSiblings.Load())
			}
			if ws.validationCalls != tc.wantGateCalls {
				t.Fatalf("gate.run calls = %d, want %d", ws.validationCalls, tc.wantGateCalls)
			}
		})
	}
}

type lazyBaseAttributionWorkspace struct {
	completedExecutionWorkspace
	baseCalls atomic.Int32
}

func (w *lazyBaseAttributionWorkspace) RunBaseCommand(_ context.Context, _ workspace.Info, _ workspace.Issue, base, command string) (gate.CommandResult, error) {
	w.baseCalls.Add(1)
	return gate.CommandResult{
		Command:  command,
		HeadSHA:  base,
		ExitCode: 1,
		Output:   w.validationOutput,
	}, nil
}

func TestLazyBaseAttributionSkipsFirstOccurrenceGateFailure(t *testing.T) {
	t.Parallel()
	const headSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const baseSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	tests := []struct {
		name          string
		attempt       int
		nativeRework  bool
		priorAttempts []tracker.NativeAttempt
		wantBaseCalls int32
	}{
		{
			name:          "first occurrence gate failure skips RunBaseCommand",
			attempt:       1,
			wantBaseCalls: 0,
		},
		{
			name:          "second attempt gate failure runs RunBaseCommand for attribution",
			attempt:       2,
			wantBaseCalls: 1,
		},
		{
			name:         "native rework with prior gate failure runs RunBaseCommand",
			attempt:      1,
			nativeRework: true,
			priorAttempts: []tracker.NativeAttempt{
				{
					NativeRunData: tracker.NativeRunData{
						Runtime: &tracker.NativeRuntimeObservation{
							Validation: &gate.CommandResult{Command: "make pr-gate", ExitCode: 1},
						},
					},
				},
			},
			wantBaseCalls: 1,
		},
		{
			name:          "native rework without prior gate failure skips RunBaseCommand",
			attempt:       1,
			nativeRework:  true,
			wantBaseCalls: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var events []string
			exec := &gateOrderExecution{
				postImplActivityExecution: &postImplActivityExecution{headSHA: headSHA},
				events:                    &events,
				recovery: tracker.NativeRecovery{
					Issue:    tracker.NativeIssue{NativeReference: tracker.NativeReference{ProjectID: "prj_example"}},
					Attempts: tc.priorAttempts,
				},
			}
			ws := &lazyBaseAttributionWorkspace{
				completedExecutionWorkspace: completedExecutionWorkspace{
					retainedExecutionWorkspace: retainedExecutionWorkspace{
						fakeWorkspaceBackend: &fakeWorkspaceBackend{
							info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"},
							recoveryStates: []workspace.RecoveryState{
								{HeadSHA: headSHA, WorkspaceFingerprint: "finalized-digest"},
							},
						},
					},
					validationExit:   1,
					validationOutput: "compile error: undefined foo",
				},
			}
			r, err := NewRunner(Dependencies{
				ProcessSource: emptyProcessSource,
				Workflow: config.Workflow{Config: config.Config{Gate: gate.Config{
					Kind:            gate.KindCommand,
					Run:             "make pr-gate",
					AutomatedReview: gate.AutomatedReviewOff,
					Validator:       gate.ValidatorConfig{Enabled: false},
				}}},
				Workspace:    ws,
				AgentBackend: &fakeCodexClient{},
			})
			if err != nil {
				t.Fatal(err)
			}

			req := RunRequest{
				Execution: exec,
				Attempt:   tc.attempt,
				Issue:     connector.Issue{ID: "native", Identifier: "native#1"},
				Mode:      RunModeImplement,
				retainedReview: &retainedReviewWorkspace{
					backend: ws,
					info:    ws.info,
					issue:   workspace.Issue{BaseRef: baseSHA, NativeRework: tc.nativeRework},
				},
			}
			runErr := r.runNativeProjectGate(t.Context(), req)
			var valErr *workspace.ValidationError
			if !errors.As(runErr, &valErr) || !strings.Contains(valErr.Output, "compile error: undefined foo") {
				t.Fatalf("runNativeProjectGate() error = %v, want ValidationError with failure output", runErr)
			}
			if got := ws.baseCalls.Load(); got != tc.wantBaseCalls {
				t.Fatalf("RunBaseCommand calls = %d, want %d", got, tc.wantBaseCalls)
			}
		})
	}
}
