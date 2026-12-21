package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/failureattribution"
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

type projectGateRetryExecution struct {
	*gateOrderExecution
	prepareIterations int
	prepareErr        error
	onPrepare         func(int)
}

func (e *projectGateRetryExecution) SourceReview(context.Context) (NativeChange, error) {
	change := e.NativeChange()
	if change == nil {
		return NativeChange{}, nil
	}
	return *change, nil
}

func (e *projectGateRetryExecution) PrepareSourceIteration(_ context.Context, _ tracker.NativeChangeReference) error {
	e.prepareIterations++
	if e.onPrepare != nil {
		e.onPrepare(e.prepareIterations)
	}
	if e.prepareErr != nil {
		return e.prepareErr
	}
	e.eventsMu.Lock()
	e.auditResult = nil
	e.reviewResult = nil
	e.validatorResult = nil
	e.validation = nil
	e.eventsMu.Unlock()
	return nil
}

type projectGateSequenceWorkspace struct {
	postImplActivityWorkspace
	results []gate.CommandResult
	onCall  func(int)
}

func (w *projectGateSequenceWorkspace) RunReviewCommand(ctx context.Context, _ workspace.Info, issue workspace.Issue, command string) (gate.CommandResult, error) {
	w.validationCalls++
	call := w.validationCalls
	if w.onValidation != nil {
		w.onValidation()
	}
	if w.onCall != nil {
		w.onCall(call)
	}
	idx := call - 1
	if idx >= len(w.results) {
		idx = len(w.results) - 1
	}
	res := w.results[idx]
	if res.Command == "" {
		res.Command = command
	}
	if res.HeadSHA == "" {
		res.HeadSHA = issue.PullRequestHeadSHA
	}
	if res.TreeSHA == "" {
		res.TreeSHA = strings.Repeat("a", 40)
	}
	return res, ctx.Err()
}

func TestPostApprovalProjectGateInSessionRetry(t *testing.T) {
	t.Parallel()
	const headSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	tests := []struct {
		name              string
		results           []gate.CommandResult
		prepareErr        error
		cancelOnGateCall  int
		wantErr           bool
		wantErrIs         error
		wantValidationErr bool
		wantImplTurns     int
		wantGateCalls     int
		wantPreparations  int
		wantPromptSubstrs []string
	}{
		{
			name: "round 1 gate fails with exit 2 and round 2 passes in session",
			results: []gate.CommandResult{
				{ExitCode: 2, Output: "internal/foo/bar.go:42: unused variable x\nFAIL\tinternal/foo"},
				{ExitCode: 0, Output: "ok"},
			},
			wantImplTurns:    2,
			wantGateCalls:    2,
			wantPreparations: 1,
			wantPromptSubstrs: []string{
				"Command: make pr-gate",
				"Exit code: 2",
				"unused variable x",
			},
		},
		{
			name: "instance failure attribution does not retry in session",
			results: []gate.CommandResult{
				{ExitCode: gate.TemporaryFailureExitCode, Output: "temporary infrastructure failure"},
			},
			wantErr:           true,
			wantValidationErr: true,
			wantImplTurns:     1,
			wantGateCalls:     1,
			wantPreparations:  0,
		},
		{
			name: "lease loss during PrepareSourceIteration terminates cleanly",
			results: []gate.CommandResult{
				{ExitCode: 2, Output: "FAIL TestLeaseLoss"},
			},
			prepareErr:        ErrExecutionAuthorityUnavailable,
			wantErr:           true,
			wantErrIs:         ErrExecutionAuthorityUnavailable,
			wantValidationErr: true,
			wantImplTurns:     1,
			wantGateCalls:     1,
			wantPreparations:  1,
		},
		{
			name: "repeated gate failure terminates cleanly on context cancellation",
			results: []gate.CommandResult{
				{ExitCode: 2, Output: "FAIL TestPersistentRound1"},
				{ExitCode: 2, Output: "FAIL TestPersistentRound2"},
			},
			cancelOnGateCall:  2,
			wantErr:           true,
			wantErrIs:         context.Canceled,
			wantValidationErr: false,
			wantImplTurns:     2,
			wantGateCalls:     2,
			wantPreparations:  1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			var events []string
			exec := &projectGateRetryExecution{
				gateOrderExecution: &gateOrderExecution{
					postImplActivityExecution: &postImplActivityExecution{headSHA: headSHA},
					events:                    &events,
				},
				prepareErr: tc.prepareErr,
			}
			ws := &projectGateSequenceWorkspace{
				postImplActivityWorkspace: postImplActivityWorkspace{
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
				},
				results: tc.results,
				onCall: func(call int) {
					if tc.cancelOnGateCall > 0 && call == tc.cancelOnGateCall {
						cancel()
					}
					if call > 5 {
						t.Errorf("unexpected unbounded gate retry loop (call %d)", call)
						cancel()
					}
				},
			}

			t0 := time.Date(2026, 12, 17, 1, 0, 0, 0, time.UTC)
			var implReqs []AgentTurnRequest
			var implMu sync.Mutex
			backend := &postImplActivityBackend{
				onTurnCtx: func(_ context.Context, req AgentTurnRequest, turn int, emit func(AgentUpdate) error) error {
					if err := emit(AgentUpdate{Type: AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 5000 + turn, GroupID: 5000 + turn, StartedAt: t0}}); err != nil {
						return err
					}
					implMu.Lock()
					implReqs = append(implReqs, req)
					implMu.Unlock()
					if err := emit(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: "thread-gate", TurnID: "turn-gate", ProviderSessionID: "sess-gate"}); err != nil {
						return err
					}
					if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: "Implementation complete.\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"}); err != nil {
						return err
					}
					return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, ThreadID: "thread-gate", TurnID: "turn-gate", ProviderSessionID: "sess-gate", Status: "completed"})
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
					AutomatedReview: gate.AutomatedReviewOff,
					Validator:       gate.ValidatorConfig{Enabled: false},
				}}},
				Workspace:    ws,
				AgentBackend: backend,
			})
			if err != nil {
				t.Fatal(err)
			}

			_, runErr := r.Run(ctx, RunRequest{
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
			if tc.wantErrIs != nil && !errors.Is(runErr, tc.wantErrIs) {
				t.Fatalf("Run() error = %v, want errors.Is(_, %v)", runErr, tc.wantErrIs)
			}
			if tc.wantValidationErr {
				var valErr *workspace.ValidationError
				if !errors.As(runErr, &valErr) {
					t.Fatalf("Run() error = %v, want ValidationError", runErr)
				}
			}
			if got := len(implReqs); got != tc.wantImplTurns {
				t.Fatalf("implementation turns = %d, want %d", got, tc.wantImplTurns)
			}
			if ws.validationCalls != tc.wantGateCalls {
				t.Fatalf("gate calls = %d, want %d", ws.validationCalls, tc.wantGateCalls)
			}
			if exec.prepareIterations != tc.wantPreparations {
				t.Fatalf("PrepareSourceIteration calls = %d, want %d", exec.prepareIterations, tc.wantPreparations)
			}
			if len(tc.wantPromptSubstrs) > 0 {
				if len(implReqs) < 2 {
					t.Fatalf("expected at least 2 implementation turns, got %d", len(implReqs))
				}
				retryReq := implReqs[1]
				for _, want := range tc.wantPromptSubstrs {
					if !strings.Contains(retryReq.Prompt, want) {
						t.Errorf("retry prompt missing %q:\n%s", want, retryReq.Prompt)
					}
				}
			}
		})
	}
}

func TestProjectGateReworkPromptBoundsAndRedactsOutput(t *testing.T) {
	t.Parallel()
	oversized := strings.Repeat("x", tracker.NativeFinalizationTextLimit*2) + "\nAuthorization: Bearer secret-token-value\nFAIL TestTail"
	prompt := formatSourceCommandInstruction("ver_1", "head_1", &workspace.ValidationError{
		Stage: workspace.ValidationStageSourceFinalization,
		Result: gate.CommandResult{
			Command:  "make pr-gate",
			ExitCode: 2,
			Output:   oversized,
		},
		Output: oversized,
		Err:    errors.New("exit status 2"),
	}, nil)
	if strings.Contains(prompt, "secret-token-value") {
		t.Fatalf("prompt leaked secret token:\n%s", prompt)
	}
	if !strings.Contains(prompt, "Version: ver_1") || !strings.Contains(prompt, "Head: head_1") || !strings.Contains(prompt, "Command: make pr-gate") || !strings.Contains(prompt, "Exit code: 2") {
		t.Fatalf("prompt missing version, head, command, or exit code:\n%s", prompt)
	}
	if len(prompt) > tracker.NativeFinalizationTextLimit+1024 {
		t.Fatalf("prompt length = %d, expected bounded output", len(prompt))
	}
}

func TestRetryableProjectGateFailureRejectsIndependentBaseFailure(t *testing.T) {
	t.Parallel()
	valErr := &workspace.ValidationError{
		Stage: workspace.ValidationStageSourceFinalization,
		Result: gate.CommandResult{
			Command:     "make pr-gate",
			ExitCode:    2,
			Attribution: failureattribution.Independent,
			Output:      "FAIL TestPreexistingOnBase",
		},
		Output: "FAIL TestPreexistingOnBase",
		Err:    errors.New("exit status 2"),
	}
	if plan := classifySourceRepair(t.Context(), sourceRepairInput{err: failedStep("validation", valErr)}); plan.disposition == repairDispositionSource {
		t.Fatalf("classifySourceRepair() = %v for confirmed independent base failure, want non-source disposition", plan.disposition)
	}
}

type concurrentReviewTestExecution struct {
	*projectGateRetryExecution
	versionMu    sync.Mutex
	versionID    string
	headSHA      string
	steps        []tracker.NativeStepReceipt
	onAuditVer   func(context.Context) (NativeValidation, error)
	onReviewVer  func(context.Context) (NativeValidation, error)
	onValVer     func(context.Context) (NativeValidation, error)
	onRecordStep func(context.Context, tracker.NativeStepReceipt)
}

func (e *concurrentReviewTestExecution) currentInput() NativeValidation {
	e.versionMu.Lock()
	verID := e.versionID
	head := e.headSHA
	e.versionMu.Unlock()
	input, _ := e.attachmentValidatorExecution.ValidatorVersion(context.Background())
	input.Version.ID = verID
	input.Version.HeadSHA = head
	input.Diff.HeadSHA = head
	input.Diff.Digest = "digest-" + verID
	input.Version.Policy.Gates.AutomatedReview = gate.AutomatedReviewRequired
	input.Version.Policy.Gates.Validator = true
	return input
}

func (e *concurrentReviewTestExecution) SecurityAuditVersion(ctx context.Context) (NativeValidation, error) {
	if e.onAuditVer != nil {
		return e.onAuditVer(ctx)
	}
	return e.currentInput(), nil
}

func (e *concurrentReviewTestExecution) ReviewVersion(ctx context.Context) (NativeValidation, error) {
	if e.onReviewVer != nil {
		return e.onReviewVer(ctx)
	}
	return e.currentInput(), nil
}

func (e *concurrentReviewTestExecution) ValidatorVersion(ctx context.Context) (NativeValidation, error) {
	if e.onValVer != nil {
		return e.onValVer(ctx)
	}
	return e.currentInput(), nil
}

func (e *concurrentReviewTestExecution) NativeChange() *NativeChange {
	e.versionMu.Lock()
	verID := e.versionID
	head := e.headSHA
	e.versionMu.Unlock()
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
		ChangeID:             "chg_concurrent",
		VersionID:            verID,
		HeadSHA:              head,
		Reviewed:             reviewed,
		SecurityAudit:        e.auditResult,
		ImplementationReview: e.reviewResult,
		Validator:            e.validatorResult,
	}
}

func (e *concurrentReviewTestExecution) SourceReview(context.Context) (NativeChange, error) {
	return *e.NativeChange(), nil
}

func (e *concurrentReviewTestExecution) Step(_ context.Context, binding tracker.NativeStepReceipt) (tracker.NativeStepReceipt, error) {
	e.versionMu.Lock()
	defer e.versionMu.Unlock()
	for i := len(e.steps) - 1; i >= 0; i-- {
		s := e.steps[i]
		if s.Step == binding.Step && s.Source.HeadSHA == binding.Source.HeadSHA && s.Source.WorkspaceDigest == binding.Source.WorkspaceDigest && s.Change.VersionID == binding.Change.VersionID {
			return s, nil
		}
	}
	return tracker.NativeStepReceipt{}, nil
}

func (e *concurrentReviewTestExecution) RecordStep(ctx context.Context, receipt tracker.NativeStepReceipt) error {
	e.versionMu.Lock()
	e.steps = append(e.steps, receipt)
	cb := e.onRecordStep
	e.versionMu.Unlock()
	if cb != nil {
		cb(ctx, receipt)
	}
	return nil
}

func TestValidateNativeChangeCombinesCompletedFindingsAndInvalidatesOnSourceChange(t *testing.T) {
	t.Parallel()
	const (
		headV1 = "1111111111111111111111111111111111111111"
		headV2 = "2222222222222222222222222222222222222222"
	)

	tests := []struct {
		name               string
		round1Audit        string
		round1Review       string
		round1Validator    string
		cancelStage        string
		priorAttempts      []tracker.NativeAttempt
		wantRound2Substrs  []string
		wantAuditCalls     int32
		wantReviewCalls    int32
		wantValidatorCalls int32
	}{
		{
			name:               "audit and review findings reach one correction together while validator cancels",
			round1Audit:        "rework",
			round1Review:       "rework",
			round1Validator:    "cancel",
			cancelStage:        "validator",
			wantRound2Substrs:  []string{"SQL injection", "Nil dereference", "make pr-gate"},
			wantAuditCalls:     2,
			wantReviewCalls:    2,
			wantValidatorCalls: 2,
		},
		{
			name:            "review and validator findings reach one correction together with prior command failure and changed source invalidates prior audit approval",
			round1Audit:     "pass",
			round1Review:    "rework",
			round1Validator: "rework",
			priorAttempts: []tracker.NativeAttempt{
				{
					Status: "failed",
					NativeRunData: tracker.NativeRunData{
						Runtime: &tracker.NativeRuntimeObservation{
							Validation: &gate.CommandResult{
								Command:  "make pr-gate",
								ExitCode: 2,
								HeadSHA:  headV1,
								Output:   "FAIL TestPriorGate: exit 2",
							},
						},
					},
				},
			},
			wantRound2Substrs:  []string{"Nil dereference", "Missing criterion", "make pr-gate", "FAIL TestPriorGate"},
			wantAuditCalls:     2,
			wantReviewCalls:    2,
			wantValidatorCalls: 2,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var events []string
			baseExec := &gateOrderExecution{
				postImplActivityExecution: &postImplActivityExecution{headSHA: headV1},
				events:                    &events,
				recovery: tracker.NativeRecovery{
					Issue:    tracker.NativeIssue{NativeReference: tracker.NativeReference{ProjectID: "prj_example"}},
					Attempts: tc.priorAttempts,
				},
			}
			var ws *postImplActivityWorkspace
			exec := &concurrentReviewTestExecution{
				projectGateRetryExecution: &projectGateRetryExecution{
					gateOrderExecution: baseExec,
				},
				versionID: "ver_1",
				headSHA:   headV1,
			}
			exec.onPrepare = func(iter int) {
				exec.versionMu.Lock()
				exec.versionID = "ver_2"
				exec.headSHA = headV2
				exec.versionMu.Unlock()
				exec.mu.Lock()
				exec.postImplActivityExecution.headSHA = headV2
				exec.mu.Unlock()
				ws.recoveryStates = []workspace.RecoveryState{
					{HeadSHA: headV2, WorkspaceFingerprint: "finalized-v2"},
				}
			}
			ws = &postImplActivityWorkspace{
				completedExecutionWorkspace: completedExecutionWorkspace{
					retainedExecutionWorkspace: retainedExecutionWorkspace{
						fakeWorkspaceBackend: &fakeWorkspaceBackend{
							info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"},
							recoveryStates: []workspace.RecoveryState{
								{HeadSHA: headV1, WorkspaceFingerprint: "finalized-v1"},
							},
						},
					},
					onValidation: func() {
						exec.recordEvent("gate_run")
					},
				},
			}

			var (
				implMu          sync.Mutex
				implReqs        []AgentTurnRequest
				round           atomic.Int32
				auditCalls      atomic.Int32
				reviewCalls     atomic.Int32
				validatorCalls  atomic.Int32
				r1Arrived       atomic.Int32
				r1AllArrived    = make(chan struct{})
				r1RejectDone    atomic.Int32
				r1AllRejectDone = make(chan struct{})
			)
			exec.onRecordStep = func(stepCtx context.Context, receipt tracker.NativeStepReceipt) {
				if receipt.Change.VersionID != "ver_1" {
					return
				}
				isRejecting := (receipt.Step == "security_audit" && tc.round1Audit == "rework") ||
					(receipt.Step == "review" && tc.round1Review == "rework") ||
					(receipt.Step == "validator" && tc.round1Validator == "rework")
				if !isRejecting {
					return
				}
				if r1RejectDone.Add(1) == 2 {
					close(r1AllRejectDone)
				}
				select {
				case <-r1AllRejectDone:
				case <-stepCtx.Done():
				}
			}
			t0 := time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)
			backend := &postImplActivityBackend{
				onTurnCtx: func(turnCtx context.Context, req AgentTurnRequest, turn int, emit func(AgentUpdate) error) error {
					if err := emit(AgentUpdate{Type: AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 6000 + turn, GroupID: 6000 + turn, StartedAt: t0}}); err != nil {
						return err
					}
					stage := "implement"
					switch {
					case strings.Contains(req.Prompt, "independent security auditor"):
						stage = "security_audit"
						auditCalls.Add(1)
					case strings.Contains(req.Prompt, "independent Detent implementation reviewer"):
						stage = "review"
						reviewCalls.Add(1)
					case strings.Contains(req.Prompt, "Detent validator-agent"):
						stage = "validator"
						validatorCalls.Add(1)
					}
					if stage == "implement" {
						rNum := round.Add(1)
						implMu.Lock()
						implReqs = append(implReqs, req)
						implMu.Unlock()
						if err := emit(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: "thread-c", TurnID: "turn-c", ProviderSessionID: "sess-c"}); err != nil {
							return err
						}
						if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: "Done.\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"}); err != nil {
							return err
						}
						_ = rNum
						return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, ThreadID: "thread-c", TurnID: "turn-c", ProviderSessionID: "sess-c", Status: "completed"})
					}

					if round.Load() == 1 {
						if r1Arrived.Add(1) == 3 {
							close(r1AllArrived)
						}
						select {
						case <-r1AllArrived:
						case <-turnCtx.Done():
							return turnCtx.Err()
						}
						if stage == tc.cancelStage {
							<-turnCtx.Done()
							return turnCtx.Err()
						}
					}

					var delta string
					switch stage {
					case "security_audit":
						if round.Load() == 1 && tc.round1Audit == "rework" {
							delta = `{"verdict":"fail","summary":"Security defect","findings":[{"id":"sec-1","severity":"p1","certainty":"confirmed","body":"SQL injection"}]}`
						} else {
							delta = `{"verdict":"pass","summary":"No findings","findings":[]}`
						}
					case "review":
						if round.Load() == 1 && tc.round1Review == "rework" {
							delta = `{"verdict":"rework","score":0.4,"summary":"Review defect","findings":[{"severity":"p1","body":"Nil dereference"}],"criteria_evidence":[]}`
						} else {
							delta = `{"verdict":"pass","score":1.0,"summary":"Review passed","findings":[],"criteria_evidence":[]}`
						}
					case "validator":
						if round.Load() == 1 && tc.round1Validator == "rework" {
							delta = `{"verdict":"rework","score":0.4,"summary":"Validation defect","findings":[{"severity":"p1","body":"Missing criterion"}],"criteria_evidence":[]}`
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
				Workflow: config.Workflow{Config: config.Config{
					Tracker: config.Tracker{Kind: config.TrackerHubNative},
					Gate: gate.Config{
						Kind:            gate.KindCommand,
						Run:             "make pr-gate",
						SecurityAudit:   gate.SecurityAuditConfig{Enabled: true, BlockOn: []string{"p1"}},
						AutomatedReview: gate.AutomatedReviewRequired,
						Validator:       gate.ValidatorConfig{Enabled: true},
					},
				}},
				Workspace:    ws,
				AgentBackend: backend,
			})
			if err != nil {
				t.Fatal(err)
			}

			runCtx, cancelRun := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancelRun()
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
			implMu.Lock()
			reqs := slices.Clone(implReqs)
			implMu.Unlock()
			if len(reqs) != 2 {
				t.Fatalf("implementation turns = %d, want 2", len(reqs))
			}
			if !strings.Contains(reqs[0].Prompt, "make pr-gate") {
				t.Errorf("round 1 prompt missing configured project command %q:\n%s", "make pr-gate", reqs[0].Prompt)
			}
			if strings.Contains(reqs[0].Prompt, "Verify it passes") || strings.Contains(reqs[1].Prompt, "Verify it passes") {
				t.Errorf("worker prompt must not tell workers to run the full finalization gate command before completion:\nround 1: %s\nround 2: %s", reqs[0].Prompt, reqs[1].Prompt)
			}
			for _, want := range tc.wantRound2Substrs {
				if !strings.Contains(reqs[1].Prompt, want) {
					t.Errorf("round 2 correction prompt missing %q:\n%s", want, reqs[1].Prompt)
				}
			}
			if got := auditCalls.Load(); got != tc.wantAuditCalls {
				t.Errorf("security_audit calls = %d, want %d", got, tc.wantAuditCalls)
			}
			if got := reviewCalls.Load(); got != tc.wantReviewCalls {
				t.Errorf("review calls = %d, want %d", got, tc.wantReviewCalls)
			}
			if got := validatorCalls.Load(); got != tc.wantValidatorCalls {
				t.Errorf("validator calls = %d, want %d", got, tc.wantValidatorCalls)
			}
			if ws.validationCalls != 1 {
				t.Errorf("gate.run calls = %d, want 1", ws.validationCalls)
			}
		})
	}
}

func TestValidateNativeChangeSiblingCancellationNotInfrastructureFailure(t *testing.T) {
	t.Parallel()
	const headSHA = "3333333333333333333333333333333333333333"

	tests := []struct {
		name                 string
		rejectStage          string
		cancelStage          string
		validatorFinishes1st bool
	}{
		{
			name:        "review rejection cancels validator with plain context canceled git error",
			rejectStage: "review",
			cancelStage: "validator",
		},
		{
			name:        "review rejection cancels security audit with plain context canceled git error",
			rejectStage: "review",
			cancelStage: "security_audit",
		},
		{
			name:                 "review rejection skips validator publication when validator finished first",
			rejectStage:          "review",
			cancelStage:          "security_audit",
			validatorFinishes1st: true,
		},
		{
			name:        "validator rejection cancels security audit with plain context canceled git error",
			rejectStage: "validator",
			cancelStage: "security_audit",
		},
		{
			name:        "validator-first rework with canceled reviewer",
			rejectStage: "validator",
			cancelStage: "review",
		},
		{
			name:                 "review and validator both rejecting",
			rejectStage:          "both",
			cancelStage:          "security_audit",
			validatorFinishes1st: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var events []string
			exec := &concurrentReviewTestExecution{
				projectGateRetryExecution: &projectGateRetryExecution{
					gateOrderExecution: &gateOrderExecution{
						postImplActivityExecution: &postImplActivityExecution{headSHA: headSHA},
						events:                    &events,
					},
				},
				versionID: "ver_cancel",
				headSHA:   headSHA,
			}
			enteredCancel := make(chan struct{})
			var enteredCancelOnce sync.Once
			validatorFinished := make(chan struct{})
			reviewFinished := make(chan struct{})
			switch tc.cancelStage {
			case "validator":
				exec.onValVer = func(ctx context.Context) (NativeValidation, error) {
					enteredCancelOnce.Do(func() { close(enteredCancel) })
					<-ctx.Done()
					return NativeValidation{}, errors.New("git rev-parse --verify HEAD failed: context canceled")
				}
			case "security_audit":
				exec.onAuditVer = func(ctx context.Context) (NativeValidation, error) {
					enteredCancelOnce.Do(func() { close(enteredCancel) })
					<-ctx.Done()
					return NativeValidation{}, errors.New("git rev-parse --verify HEAD failed: context canceled")
				}
			}
			if tc.validatorFinishes1st {
				exec.onRecordStep = func(stepCtx context.Context, receipt tracker.NativeStepReceipt) {
					switch receipt.Step {
					case "validator":
						close(validatorFinished)
						if tc.rejectStage == "both" {
							select {
							case <-reviewFinished:
							case <-stepCtx.Done():
							}
						}
					case "review":
						if tc.rejectStage == "both" {
							close(reviewFinished)
						}
					}
				}
			}

			t0 := time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC)
			backend := &postImplActivityBackend{
				onTurnCtx: func(turnCtx context.Context, req AgentTurnRequest, turn int, emit func(AgentUpdate) error) error {
					if err := emit(AgentUpdate{Type: AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 7000 + turn, GroupID: 7000 + turn, StartedAt: t0}}); err != nil {
						return err
					}
					if tc.cancelStage == "review" && strings.Contains(req.Prompt, "independent Detent implementation reviewer") {
						enteredCancelOnce.Do(func() { close(enteredCancel) })
						<-turnCtx.Done()
						return turnCtx.Err()
					}
					select {
					case <-enteredCancel:
					case <-turnCtx.Done():
						return turnCtx.Err()
					}
					if tc.validatorFinishes1st && strings.Contains(req.Prompt, "independent Detent implementation reviewer") {
						select {
						case <-validatorFinished:
						case <-turnCtx.Done():
							return turnCtx.Err()
						}
					}
					var delta string
					switch {
					case strings.Contains(req.Prompt, "independent security auditor"):
						delta = `{"verdict":"pass","summary":"No findings","findings":[]}`
					case strings.Contains(req.Prompt, "independent Detent implementation reviewer"):
						if tc.rejectStage == "review" || tc.rejectStage == "both" {
							delta = `{"verdict":"rework","score":0.3,"summary":"Review defect","findings":[{"severity":"p1","body":"Review finding"}],"criteria_evidence":[]}`
						} else {
							delta = `{"verdict":"pass","score":1.0,"summary":"Review passed","findings":[],"criteria_evidence":[]}`
						}
					case strings.Contains(req.Prompt, "Detent validator-agent"):
						if tc.rejectStage == "validator" || tc.rejectStage == "both" {
							delta = `{"verdict":"rework","score":0.3,"summary":"Validation defect","findings":[{"severity":"p1","body":"Validator finding"}],"criteria_evidence":[]}`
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

			ws := &postImplActivityWorkspace{
				completedExecutionWorkspace: completedExecutionWorkspace{
					retainedExecutionWorkspace: retainedExecutionWorkspace{
						fakeWorkspaceBackend: &fakeWorkspaceBackend{
							info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"},
							recoveryStates: []workspace.RecoveryState{
								{HeadSHA: headSHA, WorkspaceFingerprint: "finalized-cancel"},
							},
						},
					},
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

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			_, err = r.validateNativeChangeWithFindings(ctx, RunRequest{
				Execution: exec,
				Issue:     connector.Issue{ID: "native", Identifier: "native#1"},
				Mode:      RunModeImplement,
				retainedReview: &retainedReviewWorkspace{
					backend: ws,
					info:    ws.info,
					issue:   workspace.Issue{BaseRef: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
				},
			})
			if err != nil {
				t.Fatalf("validateNativeChangeWithFindings() error = %v, want nil (sibling cancellation must not become ErrValidatorInfrastructure)", err)
			}
			if ws.validationCalls != 0 {
				t.Fatalf("gate.run calls = %d, want 0", ws.validationCalls)
			}
			if (tc.cancelStage == "validator" || tc.rejectStage == "review") && exec.validatorRecorded {
				t.Fatal("validator unexpectedly recorded approval/result without passing implementation review")
			}
			if tc.cancelStage == "security_audit" && exec.auditRecorded {
				t.Fatal("cancelled security_audit unexpectedly recorded approval/result")
			}
			if (tc.rejectStage == "review" || tc.rejectStage == "both") && (exec.reviewResult == nil || exec.reviewResult.Verdict != gate.ValidatorVerdictRework) {
				t.Fatalf("review rejection not recorded: %+v", exec.reviewResult)
			}
			if (tc.rejectStage == "validator" || tc.rejectStage == "both") && (exec.validatorResult == nil || exec.validatorResult.Verdict != gate.ValidatorVerdictRework) {
				t.Fatalf("validator rejection not recorded: %+v", exec.validatorResult)
			}
		})
	}
}

func TestValidateNativeChangePreservesFatalSiblingErrorAfterEarlierError(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	headSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	var events []string
	valEntered := make(chan struct{})
	exec := &concurrentReviewTestExecution{
		projectGateRetryExecution: &projectGateRetryExecution{
			gateOrderExecution: &gateOrderExecution{
				postImplActivityExecution: &postImplActivityExecution{headSHA: headSHA},
				events:                    &events,
			},
		},
		versionID: "ver_fatal",
		headSHA:   headSHA,
		onAuditVer: func(ctx context.Context) (NativeValidation, error) {
			select {
			case <-valEntered:
			case <-ctx.Done():
				return NativeValidation{}, ctx.Err()
			}
			return NativeValidation{}, errors.New("audit input unavailable")
		},
		onValVer: func(ctx context.Context) (NativeValidation, error) {
			close(valEntered)
			<-ctx.Done()
			return NativeValidation{}, errors.Join(ctx.Err(), ErrWorkerProcessReap)
		},
	}

	ws := &postImplActivityWorkspace{
		completedExecutionWorkspace: completedExecutionWorkspace{
			retainedExecutionWorkspace: retainedExecutionWorkspace{
				fakeWorkspaceBackend: &fakeWorkspaceBackend{
					info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"},
					recoveryStates: []workspace.RecoveryState{
						{HeadSHA: headSHA, WorkspaceFingerprint: "finalized-fatal"},
					},
				},
			},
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
			AutomatedReview: gate.AutomatedReviewOff,
			Validator:       gate.ValidatorConfig{Enabled: true},
		}}},
		Workspace:    ws,
		AgentBackend: &postImplActivityBackend{},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	err = r.validateNativeChange(ctx, RunRequest{
		Execution: exec,
		Issue:     connector.Issue{ID: "native", Identifier: "native#1"},
		Mode:      RunModeImplement,
		retainedReview: &retainedReviewWorkspace{
			backend: ws,
			info:    ws.info,
			issue:   workspace.Issue{BaseRef: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		},
	})
	if err == nil {
		t.Fatal("validateNativeChange() error = nil, want audit error joined with ErrWorkerProcessReap")
	}
	if !errors.Is(err, ErrWorkerProcessReap) {
		t.Fatalf("validateNativeChange() error = %v, want ErrWorkerProcessReap preserved", err)
	}
	if !strings.Contains(err.Error(), "audit input unavailable") {
		t.Fatalf("validateNativeChange() error = %v, want earlier audit error preserved", err)
	}
}

func TestMergeValidatorCleanupError(t *testing.T) {
	t.Parallel()
	siblingCtx, cancelSibling := context.WithCancelCause(t.Context())
	cancelSibling(errSiblingEvaluationCanceled)

	primaryFailure := backendcapacity.NewError(
		backendcapacity.Scope{},
		backendcapacity.Details{Type: backendcapacity.ErrorTypeTransientOverload, Kind: backendcapacity.StartupTimeoutKind},
		context.DeadlineExceeded,
	)
	fatalCleanup := errors.New("permission denied removing scratch")
	reapFailure := errors.New("live worker process survived")

	for _, tc := range []struct {
		name               string
		primary            error
		reap               error
		scratch            error
		cache              error
		wantMergedNil      bool
		wantDiagNonNil     bool
		wantErrTarget      error
		wantSiblingSwallow bool
	}{
		{
			name:           "success plus benign cleanup noise stays successful with diagnostic",
			scratch:        fmt.Errorf("cleanup worker scratch: %w", os.ErrNotExist),
			cache:          fmt.Errorf("close cache lock: %w", os.ErrClosed),
			wantMergedNil:  true,
			wantDiagNonNil: true,
		},
		{
			name:           "primary failure plus benign cleanup noise preserves primary classification",
			primary:        primaryFailure,
			scratch:        os.ErrNotExist,
			cache:          os.ErrClosed,
			wantDiagNonNil: true,
			wantErrTarget:  primaryFailure,
		},
		{
			name:          "cancellation plus independent fatal cleanup failure preserves fatal cause",
			primary:       context.Canceled,
			reap:          reapFailure,
			scratch:       errors.Join(os.ErrClosed, fatalCleanup),
			wantErrTarget: fatalCleanup,
		},
		{
			name:          "single wrapper around joined benign and fatal error preserves fatal cause",
			scratch:       fmt.Errorf("cleanup worker scratch: %w", errors.Join(os.ErrClosed, fatalCleanup)),
			wantErrTarget: fatalCleanup,
		},
		{
			name:           "success plus worker reap failure keeps primary success with diagnostic",
			reap:           reapFailure,
			wantMergedNil:  true,
			wantDiagNonNil: true,
		},
		{
			name:          "primary failure plus worker reap failure retains ErrWorkerProcessReap",
			primary:       primaryFailure,
			reap:          reapFailure,
			wantErrTarget: ErrWorkerProcessReap,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			merged, diag := mergeValidatorCleanupError(tc.primary, tc.reap, tc.scratch, tc.cache)
			if tc.wantMergedNil && merged != nil {
				t.Fatalf("merged = %v, want nil", merged)
			}
			if !tc.wantMergedNil && merged == nil {
				t.Fatal("merged = nil, want non-nil")
			}
			if tc.wantDiagNonNil && diag == nil {
				t.Fatal("diagnostic = nil, want non-nil")
			}
			if tc.wantErrTarget != nil && !errors.Is(merged, tc.wantErrTarget) {
				t.Fatalf("merged = %v, want %v", merged, tc.wantErrTarget)
			}
			if tc.primary == context.Canceled && isSiblingEvaluationCanceled(siblingCtx, merged) != tc.wantSiblingSwallow {
				t.Fatalf("isSiblingEvaluationCanceled(%v) = %v, want %v", merged, isSiblingEvaluationCanceled(siblingCtx, merged), tc.wantSiblingSwallow)
			}
		})
	}
}

func TestValidateNativeChangeSiblingEvaluationCanceledPreservesFatalErrors(t *testing.T) {
	t.Parallel()

	siblingCtx, cancelSibling := context.WithCancelCause(t.Context())
	cancelSibling(errSiblingEvaluationCanceled)

	plainCtx, cancelPlain := context.WithCancel(t.Context())
	cancelPlain()

	tests := []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{
			name: "joined reap error and context canceled is not swallowed",
			ctx:  siblingCtx,
			err:  errors.Join(ErrWorkerProcessReap, context.Canceled),
			want: false,
		},
		{
			name: "joined reap error and sibling sentinel is not swallowed",
			ctx:  siblingCtx,
			err:  errors.Join(ErrWorkerProcessReap, errSiblingEvaluationCanceled),
			want: false,
		},
		{
			name: "joined execution authority error and context canceled is not swallowed",
			ctx:  siblingCtx,
			err:  errors.Join(ErrExecutionAuthorityUnavailable, context.Canceled),
			want: false,
		},
		{
			name: "joined cooperative stop error and context canceled is not swallowed",
			ctx:  siblingCtx,
			err:  errors.Join(ErrOperatorStopped, context.Canceled),
			want: false,
		},
		{
			name: "plain git rev-parse context canceled string under sibling cancel is treated as sibling cancellation",
			ctx:  siblingCtx,
			err:  errors.New("git rev-parse --verify HEAD failed: context canceled"),
			want: true,
		},
		{
			name: "wrapped git rev-parse context canceled under sibling cancel is treated as sibling cancellation",
			ctx:  siblingCtx,
			err:  fmt.Errorf("git rev-parse --verify HEAD failed: %w", context.Canceled),
			want: true,
		},
		{
			name: "context canceled without sibling cancel cause is not sibling cancellation",
			ctx:  plainCtx,
			err:  errors.New("git rev-parse --verify HEAD failed: context canceled"),
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := isSiblingEvaluationCanceled(tc.ctx, tc.err); got != tc.want {
				t.Fatalf("isSiblingEvaluationCanceled(%v) = %t, want %t", tc.err, got, tc.want)
			}
		})
	}
}

func TestRunNativeProjectGateReceiptReuseAndSourceInvalidation(t *testing.T) {
	t.Parallel()
	const (
		headA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		headB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		treeA = "1111111111111111111111111111111111111111"
		treeB = "2222222222222222222222222222222222222222"
	)

	tests := []struct {
		name           string
		receiptHead    string
		receiptTree    string
		receiptDigest  string
		receiptCommand string
		currentHead    string
		currentTree    string
		currentDigest  string
		wantGateCalls  int
	}{
		{
			name:           "matching nonempty reviewed tree and receipt tree reuses valid receipt",
			receiptHead:    headA,
			receiptTree:    treeA,
			receiptDigest:  "fp-a",
			receiptCommand: "make pr-gate",
			currentHead:    headA,
			currentTree:    treeA,
			currentDigest:  "fp-a",
			wantGateCalls:  0,
		},
		{
			name:           "missing receipt tree does not reuse even with identical head command and digest",
			receiptHead:    headA,
			receiptTree:    "",
			receiptDigest:  "fp-a",
			receiptCommand: "make pr-gate",
			currentHead:    headA,
			currentTree:    treeA,
			currentDigest:  "fp-a",
			wantGateCalls:  1,
		},
		{
			name:           "wrong receipt tree does not reuse even with identical head command and digest",
			receiptHead:    headA,
			receiptTree:    treeB,
			receiptDigest:  "fp-a",
			receiptCommand: "make pr-gate",
			currentHead:    headA,
			currentTree:    treeA,
			currentDigest:  "fp-a",
			wantGateCalls:  1,
		},
		{
			name:           "missing reviewed tree does not reuse even with identical head command and digest",
			receiptHead:    headA,
			receiptTree:    treeA,
			receiptDigest:  "fp-a",
			receiptCommand: "make pr-gate",
			currentHead:    headA,
			currentTree:    "",
			currentDigest:  "fp-a",
			wantGateCalls:  1,
		},
		{
			name:           "changed digest invalidates receipt and reruns command",
			receiptHead:    headA,
			receiptTree:    treeA,
			receiptDigest:  "fp-a",
			receiptCommand: "make pr-gate",
			currentHead:    headA,
			currentTree:    treeA,
			currentDigest:  "fp-b",
			wantGateCalls:  1,
		},
		{
			name:           "changed head invalidates receipt and reruns command",
			receiptHead:    headA,
			receiptTree:    treeA,
			receiptDigest:  "fp-a",
			receiptCommand: "make pr-gate",
			currentHead:    headB,
			currentTree:    treeA,
			currentDigest:  "fp-a",
			wantGateCalls:  1,
		},
		{
			name:           "changed command invalidates receipt and reruns command",
			receiptHead:    headA,
			receiptTree:    treeA,
			receiptDigest:  "fp-a",
			receiptCommand: "make other-gate",
			currentHead:    headA,
			currentTree:    treeA,
			currentDigest:  "fp-a",
			wantGateCalls:  1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var events []string
			exec := &concurrentReviewTestExecution{
				projectGateRetryExecution: &projectGateRetryExecution{
					gateOrderExecution: &gateOrderExecution{
						postImplActivityExecution: &postImplActivityExecution{headSHA: tc.currentHead},
						events:                    &events,
					},
				},
				versionID: "ver_receipt",
				headSHA:   tc.currentHead,
				steps: []tracker.NativeStepReceipt{
					{
						Step: "validation",
						Source: tracker.NativeCheckpoint{
							HeadSHA:         tc.receiptHead,
							TreeSHA:         tc.receiptTree,
							WorkspaceDigest: tc.receiptDigest,
						},
						Validation: &gate.CommandResult{
							Command:  tc.receiptCommand,
							ExitCode: 0,
							HeadSHA:  tc.receiptHead,
							TreeSHA:  tc.receiptTree,
							Output:   "cached ok",
						},
					},
				},
			}
			ws := &postImplActivityWorkspace{
				completedExecutionWorkspace: completedExecutionWorkspace{
					retainedExecutionWorkspace: retainedExecutionWorkspace{
						fakeWorkspaceBackend: &fakeWorkspaceBackend{
							info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"},
							recoveryStates: []workspace.RecoveryState{
								{
									HeadSHA:              tc.currentHead,
									WorkspaceFingerprint: tc.currentDigest,
									DiffStat:             workspace.DiffStat{TreeSHA: tc.currentTree},
								},
							},
						},
					},
				},
			}
			r, err := NewRunner(Dependencies{
				ProcessSource: emptyProcessSource,
				Workflow: config.Workflow{Config: config.Config{Gate: gate.Config{
					Kind: gate.KindCommand,
					Run:  "make pr-gate",
				}}},
				Workspace:    ws,
				AgentBackend: &fakeCodexClient{},
			})
			if err != nil {
				t.Fatal(err)
			}
			err = r.runNativeProjectGate(t.Context(), RunRequest{
				Execution: exec,
				Issue:     connector.Issue{ID: "native", Identifier: "native#1"},
				Mode:      RunModeImplement,
				retainedReview: &retainedReviewWorkspace{
					backend: ws,
					info:    ws.info,
					issue:   workspace.Issue{BaseRef: headA},
				},
			})
			if err != nil {
				t.Fatalf("runNativeProjectGate() error = %v", err)
			}
			if ws.validationCalls != tc.wantGateCalls {
				t.Fatalf("gate.run calls = %d, want %d", ws.validationCalls, tc.wantGateCalls)
			}
		})
	}
}

func TestValidateNativeChangeDefersSecurityAuditPublicationUntilErrorFree(t *testing.T) {
	t.Parallel()
	const headSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	transientErr := errors.New("validator unavailable")

	for _, tc := range []struct {
		name        string
		mode        string
		siblingErr  error
		wantEvents  []string
		wantFinding string
	}{
		{
			name:       "audit passes first then validator errors publishes approved audit",
			mode:       "audit_pass_validator_err",
			siblingErr: transientErr,
			wantEvents: []string{"security_audit"},
		},
		{
			name:        "audit rework first then validator errors publishes nothing and carries findings",
			mode:        "audit_rework_validator_err",
			siblingErr:  transientErr,
			wantFinding: "SQL injection in query builder",
		},
		{
			name:       "audit passes first then validator returns fatal authority error publishes nothing",
			mode:       "audit_pass_validator_err",
			siblingErr: ErrExecutionAuthorityUnavailable,
		},
		{
			name:       "review and validator pass before security audit errors publishes both",
			mode:       "review_validator_pass_audit_err",
			siblingErr: transientErr,
			wantEvents: []string{"review", "validator"},
		},
		{
			name:       "validator passes while review errors skips validator without approved review",
			mode:       "validator_pass_review_err",
			siblingErr: transientErr,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var events []string
			auditStepRecorded := make(chan struct{})
			var auditStepOnce sync.Once
			reviewStepRecorded := make(chan struct{})
			var reviewStepOnce sync.Once
			validatorStepRecorded := make(chan struct{})
			var validatorStepOnce sync.Once
			var arrived atomic.Int32
			allArrived := make(chan struct{})
			evalCanceled := make(chan struct{})
			var evalCanceledOnce sync.Once
			exec := &concurrentReviewTestExecution{
				projectGateRetryExecution: &projectGateRetryExecution{
					gateOrderExecution: &gateOrderExecution{
						postImplActivityExecution: &postImplActivityExecution{headSHA: headSHA},
						events:                    &events,
					},
				},
				versionID: "ver_1",
				headSHA:   headSHA,
				onRecordStep: func(stepCtx context.Context, receipt tracker.NativeStepReceipt) {
					switch receipt.Step {
					case "security_audit":
						auditStepOnce.Do(func() { close(auditStepRecorded) })
						if tc.mode == "audit_rework_validator_err" {
							select {
							case <-evalCanceled:
							case <-stepCtx.Done():
							}
						}
					case "review":
						reviewStepOnce.Do(func() { close(reviewStepRecorded) })
					case "validator":
						validatorStepOnce.Do(func() { close(validatorStepRecorded) })
					}
				},
			}
			t0 := time.Date(2026, 12, 19, 1, 0, 0, 0, time.UTC)
			passValidatorDelta := `{"verdict":"pass","summary":"Approved","findings":[]}`
			backend := &postImplActivityBackend{
				onTurnCtx: func(turnCtx context.Context, req AgentTurnRequest, turn int, emit func(AgentUpdate) error) error {
					if err := emit(AgentUpdate{Type: AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 7100 + turn, GroupID: 7100 + turn, StartedAt: t0}}); err != nil {
						return err
					}
					if arrived.Add(1) == 3 {
						close(allArrived)
					}
					select {
					case <-allArrived:
					case <-turnCtx.Done():
						return turnCtx.Err()
					}
					switch {
					case strings.Contains(req.Prompt, "independent security auditor"):
						switch tc.mode {
						case "audit_pass_validator_err", "audit_rework_validator_err":
							delta := `{"verdict":"pass","summary":"No findings","findings":[]}`
							if tc.mode == "audit_rework_validator_err" {
								delta = `{"verdict":"fail","summary":"Security defect","findings":[{"id":"sec-1","severity":"p1","certainty":"confirmed","body":"SQL injection in query builder"}]}`
							}
							if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: delta}); err != nil {
								return err
							}
							return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
						case "review_validator_pass_audit_err":
							for _, ready := range []chan struct{}{reviewStepRecorded, validatorStepRecorded} {
								select {
								case <-ready:
								case <-turnCtx.Done():
									return tc.siblingErr
								}
							}
							return tc.siblingErr
						default:
							<-turnCtx.Done()
							evalCanceledOnce.Do(func() { close(evalCanceled) })
							return turnCtx.Err()
						}
					case strings.Contains(req.Prompt, "Detent validator-agent"):
						switch tc.mode {
						case "audit_pass_validator_err", "audit_rework_validator_err":
							select {
							case <-auditStepRecorded:
							case <-turnCtx.Done():
								return tc.siblingErr
							}
							return tc.siblingErr
						case "review_validator_pass_audit_err", "validator_pass_review_err":
							if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: passValidatorDelta}); err != nil {
								return err
							}
							return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
						default:
							<-turnCtx.Done()
							return turnCtx.Err()
						}
					default:
						switch tc.mode {
						case "review_validator_pass_audit_err":
							if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: passValidatorDelta}); err != nil {
								return err
							}
							return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
						case "validator_pass_review_err":
							select {
							case <-validatorStepRecorded:
							case <-turnCtx.Done():
								return tc.siblingErr
							}
							return tc.siblingErr
						default:
							<-turnCtx.Done()
							evalCanceledOnce.Do(func() { close(evalCanceled) })
							return turnCtx.Err()
						}
					}
				},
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

			runCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			findings, valErr := r.validateNativeChangeWithFindings(runCtx, RunRequest{
				Execution:     exec,
				Issue:         connector.Issue{ID: "native", Identifier: "native#1"},
				Mode:          RunModeImplement,
				WorkAttemptID: 1,
				Generation:    1,
				retainedReview: &retainedReviewWorkspace{
					backend: ws,
					info:    ws.info,
				},
			})
			if !errors.Is(valErr, tc.siblingErr) {
				t.Fatalf("validateNativeChangeWithFindings() err = %v, want %v", valErr, tc.siblingErr)
			}
			if got := exec.snapshotEvents(); !slices.Equal(got, tc.wantEvents) {
				t.Fatalf("published events = %v, want %v", got, tc.wantEvents)
			}
			feedback := findings.reworkFeedback(&NativeChange{VersionID: "ver_1", HeadSHA: headSHA}, nil, "Done.\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```")
			if tc.wantFinding == "" {
				if feedback != "" {
					t.Fatalf("reworkFeedback = %q, want empty", feedback)
				}
				return
			}
			if !strings.Contains(feedback, tc.wantFinding) {
				t.Fatalf("reworkFeedback = %q, want %q", feedback, tc.wantFinding)
			}
		})
	}
}

type toolAwarePostImplBackend struct {
	mu              sync.Mutex
	turns           int
	onTurnWithTools func(ctx context.Context, req AgentTurnRequest, turn int, handle AgentToolHandler, emit func(AgentUpdate) error) error
}

func (b *toolAwarePostImplBackend) RunTurn(ctx context.Context, req AgentTurnRequest, onUpdate AgentUpdateHandler) (AgentTurnResult, error) {
	return b.RunTurnWithTools(ctx, req, nil, nil, onUpdate)
}

func (b *toolAwarePostImplBackend) RunTurnWithTools(ctx context.Context, req AgentTurnRequest, _ []AgentTool, handle AgentToolHandler, onUpdate AgentUpdateHandler) (AgentTurnResult, error) {
	b.mu.Lock()
	b.turns++
	turn := b.turns
	b.mu.Unlock()
	emit := func(u AgentUpdate) error {
		if onUpdate == nil {
			return nil
		}
		return onUpdate(u)
	}
	if err := b.onTurnWithTools(ctx, req, turn, handle, emit); err != nil {
		return AgentTurnResult{}, err
	}
	return AgentTurnResult{
		ThreadID:  "thread-tool-cancel",
		SessionID: "session-tool-cancel",
		TurnID:    "turn-tool-cancel",
	}, nil
}

type blockingReviewCommandWorkspace struct {
	postImplActivityWorkspace
	onReviewCommand func(ctx context.Context, issue workspace.Issue, command string) (gate.CommandResult, error)
}

func (w *blockingReviewCommandWorkspace) RunReviewCommand(ctx context.Context, _ workspace.Info, issue workspace.Issue, command string) (gate.CommandResult, error) {
	return w.onReviewCommand(ctx, issue, command)
}

func TestValidateNativeChangeValidatorCommandCancel(t *testing.T) {
	t.Parallel()

	headSHA := strings.Repeat("b", 40)
	treeSHA := strings.Repeat("c", 40)
	t0 := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)

	tests := []struct {
		name               string
		reviewVerdict      string
		swallowToolCancel  bool
		perCallToolCancel  bool
		cancelOuterParent  bool
		wantErrIs          error
		wantReviewRecorded bool
		wantValidatorPass  bool
		wantReviewVerdict  string
	}{
		{
			name:               "sibling review rework cancels mid-validation command",
			reviewVerdict:      gate.ValidatorVerdictRework,
			wantReviewRecorded: true,
			wantReviewVerdict:  gate.ValidatorVerdictRework,
		},
		{
			name:               "sibling review rework cancels mid-validation command with clean backend return",
			reviewVerdict:      gate.ValidatorVerdictRework,
			swallowToolCancel:  true,
			wantReviewRecorded: true,
			wantReviewVerdict:  gate.ValidatorVerdictRework,
		},
		{
			name:               "per-tool-call cancel does not poison completed acceptance validator",
			reviewVerdict:      gate.ValidatorVerdictPass,
			perCallToolCancel:  true,
			wantReviewRecorded: true,
			wantValidatorPass:  true,
			wantReviewVerdict:  gate.ValidatorVerdictPass,
		},
		{
			name:              "outer parent cancel mid-validation command returns canceled",
			reviewVerdict:     gate.ValidatorVerdictPass,
			cancelOuterParent: true,
			wantErrIs:         context.Canceled,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cmdStarted := make(chan struct{})
			var cmdStartedOnce sync.Once

			var events []string
			exec := &concurrentReviewTestExecution{
				projectGateRetryExecution: &projectGateRetryExecution{
					gateOrderExecution: &gateOrderExecution{
						postImplActivityExecution: &postImplActivityExecution{headSHA: headSHA},
						events:                    &events,
					},
				},
				versionID: "ver_cmd_cancel",
				headSHA:   headSHA,
			}
			ws := &blockingReviewCommandWorkspace{
				postImplActivityWorkspace: postImplActivityWorkspace{
					completedExecutionWorkspace: completedExecutionWorkspace{
						retainedExecutionWorkspace: retainedExecutionWorkspace{
							fakeWorkspaceBackend: &fakeWorkspaceBackend{
								info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"},
								recoveryStates: []workspace.RecoveryState{
									{HeadSHA: headSHA, WorkspaceFingerprint: "finalized-cmd-cancel"},
								},
							},
						},
					},
				},
				onReviewCommand: func(ctx context.Context, issue workspace.Issue, command string) (gate.CommandResult, error) {
					if command == "go test ./canceled" {
						cmdStartedOnce.Do(func() { close(cmdStarted) })
						<-ctx.Done()
						return gate.CommandResult{}, ctx.Err()
					}
					return gate.CommandResult{
						ReceiptID: "rcpt_pass",
						Command:   command,
						HeadSHA:   issue.PullRequestHeadSHA,
						TreeSHA:   treeSHA,
						ExitCode:  0,
						Output:    "ok",
					}, nil
				},
			}

			runCtx, cancelRun := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancelRun()

			backend := &toolAwarePostImplBackend{
				onTurnWithTools: func(turnCtx context.Context, req AgentTurnRequest, turn int, handle AgentToolHandler, emit func(AgentUpdate) error) error {
					if err := emit(AgentUpdate{Type: AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 7500 + turn, GroupID: 7500 + turn, StartedAt: t0}}); err != nil {
						return err
					}
					switch {
					case strings.Contains(req.Prompt, "independent Detent implementation reviewer"):
						if tc.cancelOuterParent {
							<-cmdStarted
							cancelRun()
							<-turnCtx.Done()
							return turnCtx.Err()
						}
						if !tc.perCallToolCancel {
							select {
							case <-cmdStarted:
							case <-turnCtx.Done():
								return turnCtx.Err()
							}
						}
						delta := `{"verdict":"pass","score":1.0,"summary":"Review passed","findings":[],"criteria_evidence":[]}`
						if tc.reviewVerdict == gate.ValidatorVerdictRework {
							delta = `{"verdict":"rework","score":0.3,"summary":"Review defect","findings":[{"severity":"p1","body":"Review finding"}],"criteria_evidence":[]}`
						}
						if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: delta}); err != nil {
							return err
						}
						return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})

					case strings.Contains(req.Prompt, "Detent validator-agent"):
						if handle == nil {
							return errors.New("missing validator tool handler")
						}
						if tc.perCallToolCancel {
							toolCtx, cancelTool := context.WithCancel(turnCtx)
							cancelTool()
							_, toolErr := handle(toolCtx, AgentToolCall{
								Name:      "detent_run_validation",
								Arguments: []byte(`{"command":"go test ./canceled"}`),
							})
							if !errors.Is(toolErr, context.Canceled) {
								return fmt.Errorf("per-call canceled tool err = %v, want context.Canceled", toolErr)
							}
							if _, err := handle(turnCtx, AgentToolCall{
								Name:      "detent_run_validation",
								Arguments: []byte(`{"command":"go test ./ok"}`),
							}); err != nil {
								return err
							}
							if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: `{"verdict":"pass","score":1.0,"summary":"Validation passed","findings":[],"criteria_evidence":[]}`}); err != nil {
								return err
							}
							return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
						}
						_, toolErr := handle(turnCtx, AgentToolCall{
							Name:      "detent_run_validation",
							Arguments: []byte(`{"command":"go test ./canceled"}`),
						})
						if tc.swallowToolCancel {
							return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
						}
						return toolErr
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
					AutomatedReview: gate.AutomatedReviewRequired,
					Validator:       gate.ValidatorConfig{Enabled: true},
				}}},
				Workspace:    ws,
				AgentBackend: backend,
			})
			if err != nil {
				t.Fatal(err)
			}

			_, err = r.validateNativeChangeWithFindings(runCtx, RunRequest{
				Execution: exec,
				Issue:     connector.Issue{ID: "native", Identifier: "native#1"},
				Mode:      RunModeImplement,
				retainedReview: &retainedReviewWorkspace{
					backend: ws,
					info:    ws.info,
					issue:   workspace.Issue{BaseRef: strings.Repeat("a", 40)},
				},
			})

			if tc.wantErrIs != nil {
				if !errors.Is(err, tc.wantErrIs) {
					t.Fatalf("validateNativeChangeWithFindings() error = %v, want %v", err, tc.wantErrIs)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateNativeChangeWithFindings() error = %v, want nil", err)
			}
			if tc.wantReviewRecorded && (exec.reviewResult == nil || exec.reviewResult.Verdict != tc.wantReviewVerdict) {
				t.Fatalf("review result = %+v, want verdict %q", exec.reviewResult, tc.wantReviewVerdict)
			}
			if tc.wantValidatorPass {
				if !exec.validatorRecorded || exec.validatorResult == nil || exec.validatorResult.Verdict != gate.ValidatorVerdictPass {
					t.Fatalf("validator result = %+v (recorded=%t), want pass", exec.validatorResult, exec.validatorRecorded)
				}
			} else if exec.validatorRecorded {
				t.Fatalf("validator unexpectedly recorded result: %+v", exec.validatorResult)
			}
		})
	}
}
