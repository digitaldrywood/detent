package runner

import (
	"context"
	"errors"
	"strings"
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
	events          *[]string
	auditResult     *tracker.SecurityAuditReview
	reviewResult    *gate.ValidatorResult
	validatorResult *gate.ValidatorResult
	validation      *gate.CommandResult
}

func (e *gateOrderExecution) PrepareFinish(ctx context.Context, outcome, body string, failure *tracker.NativeTerminalFailure) error {
	return e.postImplActivityExecution.PrepareFinish(ctx, outcome, body, failure)
}

func (e *gateOrderExecution) RecordSecurityAudit(_ context.Context, review tracker.SecurityAuditReview) error {
	*e.events = append(*e.events, "security_audit")
	copied := review
	e.auditResult = &copied
	e.auditRecorded = true
	return nil
}

func (e *gateOrderExecution) RecordReview(_ context.Context, result gate.ValidatorResult) error {
	*e.events = append(*e.events, "review")
	copied := result
	e.reviewResult = &copied
	e.reviewRecorded = true
	return nil
}

func (e *gateOrderExecution) RecordValidator(_ context.Context, result gate.ValidatorResult) error {
	*e.events = append(*e.events, "validator")
	copied := result
	e.validatorResult = &copied
	e.validatorRecorded = true
	return nil
}

func (e *gateOrderExecution) RecordSourceValidation(_ context.Context, result gate.CommandResult) error {
	*e.events = append(*e.events, "gate_recorded")
	copied := result
	e.validation = &copied
	e.sourceValidations++
	return nil
}

func (e *gateOrderExecution) NativeChange() *NativeChange {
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
		wantEvents       []string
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
			wantEvents:       []string{"security_audit"},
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
			wantEvents:       []string{"security_audit", "review"},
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
			wantEvents:       []string{"security_audit", "review", "validator"},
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
			wantEvents:       []string{"security_audit", "review", "validator", "gate_run", "gate_recorded"},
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
			wantEvents:       []string{"security_audit", "review", "validator", "gate_run", "gate_recorded"},
			wantErr:          true,
		},
		{
			name:             "all three disabled still runs gate before completing",
			auditEnabled:     false,
			reviewEnabled:    false,
			validatorEnabled: false,
			wantGateCalls:    1,
			wantEvents:       []string{"gate_run", "gate_recorded"},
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
						events = append(events, "gate_run")
					},
				},
			}

			var turnResponses []string
			turnResponses = append(turnResponses, "Implementation complete.\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```")
			if tc.auditEnabled {
				if tc.auditVerdict == "rework" {
					turnResponses = append(turnResponses, `{"verdict":"fail","summary":"Security finding","findings":[{"id":"sec-1","severity":"p1","certainty":"confirmed","body":"SQL injection"}]}`)
				} else {
					turnResponses = append(turnResponses, `{"verdict":"pass","summary":"No findings","findings":[]}`)
				}
			}
			if tc.reviewEnabled {
				if tc.reviewVerdict == "rework" {
					turnResponses = append(turnResponses, `{"verdict":"rework","score":0.4,"summary":"Implementation defect","findings":[{"severity":"p1","body":"Nil dereference"}],"criteria_evidence":[]}`)
				} else {
					turnResponses = append(turnResponses, `{"verdict":"pass","score":1.0,"summary":"Review passed","findings":[],"criteria_evidence":[]}`)
				}
			}
			if tc.validatorEnabled {
				if tc.validatorVerdict == "rework" {
					turnResponses = append(turnResponses, `{"verdict":"rework","score":0.4,"summary":"Acceptance failed","findings":[{"severity":"p1","body":"Missing criterion"}],"criteria_evidence":[]}`)
				} else {
					turnResponses = append(turnResponses, `{"verdict":"pass","score":1.0,"summary":"Acceptance passed","findings":[],"criteria_evidence":[]}`)
				}
			}

			t0 := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
			backend := &postImplActivityBackend{
				onTurn: func(turn int, emit func(AgentUpdate) error) error {
					if turn < 1 || turn > len(turnResponses) {
						return errors.New("unexpected provider turn")
					}
					if err := emit(AgentUpdate{Type: AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 4242 + turn, GroupID: 4242 + turn, StartedAt: t0}}); err != nil {
						return err
					}
					if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: turnResponses[turn-1]}); err != nil {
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
			if ws.validationCalls != tc.wantGateCalls {
				t.Fatalf("gate.run calls = %d, want %d (events=%v)", ws.validationCalls, tc.wantGateCalls, events)
			}
			if len(events) != len(tc.wantEvents) {
				t.Fatalf("events = %v, want %v", events, tc.wantEvents)
			}
			for i := range tc.wantEvents {
				if events[i] != tc.wantEvents[i] {
					t.Fatalf("events = %v, want %v", events, tc.wantEvents)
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
