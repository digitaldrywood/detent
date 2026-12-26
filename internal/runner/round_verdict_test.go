package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/progresscheck"
	"github.com/digitaldrywood/detent/internal/runner/phaserecovery"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
	"github.com/digitaldrywood/detent/internal/workspace/checkpoint"
)

type roundVerdictTestExecution struct {
	*testExecution
	previous *progresscheck.RoundVerdict
}

func (e roundVerdictTestExecution) LatestRoundVerdict(context.Context) (*progresscheck.RoundVerdict, error) {
	return e.previous, nil
}

func (roundVerdictTestExecution) RecordRoundVerdict(context.Context, progresscheck.RoundInput) error {
	return nil
}

type roundVerdictTestWorkspace struct {
	*fakeWorkspaceBackend
	head string
	tree string
}

func (w roundVerdictTestWorkspace) ItemPhaseHead(context.Context, workspace.Info, workspace.Issue) (string, string, error) {
	return w.head, w.tree, nil
}

type roundVerdictTestAgent struct {
	prompt   string
	response string
}

func (a *roundVerdictTestAgent) RunTurn(_ context.Context, req AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
	a.prompt = req.Prompt
	if update != nil {
		if err := update(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: a.response}); err != nil {
			return AgentTurnResult{}, err
		}
	}
	return AgentTurnResult{}, nil
}

func testAssessRoundNeverBlocksOnMachineOrReviewFailure(t *testing.T) {
	const (
		head           = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		tree           = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		blockedMessage = "```detent-status\nschema: 1\nstatus: blocked\nblockers: []\nhuman_action: Should we proceed?\n```"
	)

	cases := []struct {
		name               string
		phase              string
		feedback           string
		result             RunResult
		runErr             error
		llmResponse        string
		wantAction         string
		wantNextPhase      string
		wantReasonContains string
	}{
		{
			name:          "project gate failure with stale blocked message continues in implement",
			phase:         "project_gate",
			result:        RunResult{FinalMessage: blockedMessage},
			runErr:        errors.New("check-landing exited 2"),
			llmResponse:   `{"action":"human_action","next_phase":"","reason":"No continuation phase is available.","human_action":"Please fix check-landing?"}`,
			wantAction:    progresscheck.RoundContinue,
			wantNextPhase: "implement",
		},
		{
			name:     "rejected acceptance validator with nil runErr cannot ask human",
			phase:    "implement",
			feedback: "Criterion not verified",
			result: RunResult{
				FinalMessage: blockedMessage,
				NativeChange: &NativeChange{
					HeadSHA:   head,
					Validator: &gate.ValidatorResult{Verdict: gate.ValidatorVerdictRework, Summary: "Missing test"},
				},
			},
			llmResponse:   `{"action":"human_action","next_phase":"","reason":"Ask human.","human_action":"Should we add a test?"}`,
			wantAction:    progresscheck.RoundContinue,
			wantNextPhase: "implement",
		},
		{
			name:  "native change error with nil runErr cannot ask human",
			phase: "implement",
			result: RunResult{
				FinalMessage: blockedMessage,
				NativeChange: &NativeChange{HeadSHA: head, Error: "publication failed"},
			},
			wantAction:    progresscheck.RoundContinue,
			wantNextPhase: "implement",
		},
		{
			name:  "native change version error surfaces refusal findings and continues in implement",
			phase: "project_gate",
			result: RunResult{
				FinalMessage: blockedMessage,
				NativeChange: &NativeChange{HeadSHA: head, VersionError: "checkpoint could not be safely published: possible credential in selected content"},
			},
			llmResponse:        `{"action":"continue","next_phase":"implement","reason":"Remove credential fixture."}`,
			wantAction:         progresscheck.RoundContinue,
			wantNextPhase:      "implement",
			wantReasonContains: "checkpoint could not be safely published: possible credential in selected content",
		},
		{
			name:          "genuine blocked human action in implement stays human_action",
			phase:         "implement",
			result:        RunResult{FinalMessage: blockedMessage},
			wantAction:    progresscheck.RoundHumanAction,
			wantNextPhase: "",
		},
		{
			name:          "session ceiling in implement rejects fabricated human question and continues",
			phase:         "implement",
			feedback:      "turn_review_deadline: prior round summary",
			result:        RunResult{},
			runErr:        ErrSessionDurationExceeded,
			llmResponse:   `{"action":"human_action","next_phase":"","reason":"Contradictory requirements.","human_action":"Which behavior is required?"}`,
			wantAction:    progresscheck.RoundContinue,
			wantNextPhase: "implement",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agent := &roundVerdictTestAgent{response: tc.llmResponse}
			ws := roundVerdictTestWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{}, head: head, tree: tree}
			r, err := NewRunner(Dependencies{
				Workflow:     config.Workflow{Config: config.Default(), Prompt: "Complete the issue"},
				Workspace:    ws,
				AgentBackend: agent,
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}
			exec := roundVerdictTestExecution{testExecution: &testExecution{}}
			req := RunRequest{
				Mode:          RunModeImplement,
				Execution:     exec,
				Issue:         connector.Issue{ID: "wi_example", Identifier: "prj_example#1", Description: "Fix gate"},
				phaseReceipts: true,
			}
			assessment, input, err := r.assessRound(t.Context(), req, ws, workspace.Info{}, workspace.Issue{}, tc.phase, tc.feedback, tc.result, tc.runErr)
			if err != nil {
				t.Fatalf("assessRound() error = %v", err)
			}
			if agent.prompt != "" {
				t.Fatalf("round evidence invoked a second model: %q", agent.prompt)
			}
			if tc.wantReasonContains != "" && !strings.Contains(input.Reason, tc.wantReasonContains) {
				t.Fatalf("round evidence missing %q: %q", tc.wantReasonContains, input.Reason)
			}
			if assessment.Action != tc.wantAction || assessment.NextPhase != tc.wantNextPhase || input.Action != tc.wantAction || input.NextPhase != tc.wantNextPhase {
				t.Fatalf("got assessment=%+v input=%+v, want action=%q next_phase=%q", assessment, input, tc.wantAction, tc.wantNextPhase)
			}
		})
	}
}

func testIsSourceFixableFinalizationError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "authority lost", err: ErrExecutionAuthorityUnavailable, want: false},
		{name: "transport failure", err: errors.New("hub 502 bad gateway"), want: false},
		{name: "excluded source path", err: errors.Join(errors.New("finalize native work"), checkpoint.ErrUnsafe), want: true},
		{name: "validation failure", err: &workspace.ValidationError{Stage: workspace.ValidationStageSourceFinalization, Err: errors.New("exit status 1")}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := classifySourceRepair(t.Context(), sourceRepairInput{err: tc.err})
			if got := plan.disposition == repairDispositionSource; got != tc.want {
				t.Fatalf("classifySourceRepair(%v).disposition = %v, want source repair=%t", tc.err, plan.disposition, tc.want)
			}
		})
	}
}

func testFormatAttemptHistoryAndBlockedDetail(t *testing.T) {
	t.Parallel()
	history := formatAttemptHistory([]tracker.NativeAttempt{
		{
			NativeRunData: tracker.NativeRunData{
				AttemptID:       "att-1",
				Outcome:         "failed",
				TerminalFailure: &tracker.NativeTerminalFailure{Stage: "commit", ErrorClass: "git", Error: "excluded source path"},
			},
			Status:     "failed",
			Checkpoint: &tracker.NativeCheckpoint{HeadSHA: "head1", TreeSHA: "tree1"},
		},
		{
			NativeRunData: tracker.NativeRunData{AttemptID: "att-2", Outcome: "failed"},
			Status:        "failed",
			Checkpoint:    &tracker.NativeCheckpoint{HeadSHA: "head1", TreeSHA: "tree1"},
		},
	})
	if !strings.Contains(history, "att-2") || !strings.Contains(history, "excluded source path") {
		t.Fatalf("unexpected attempt history:\n%s", history)
	}
	if strings.Index(history, "att-2") > strings.Index(history, "att-1") {
		t.Fatalf("expected newest attempt first:\n%s", history)
	}
}

func TestRoundVerdict(t *testing.T) {
	t.Parallel()
	t.Run("assess_never_blocks_on_machine_or_review_failure", testAssessRoundNeverBlocksOnMachineOrReviewFailure)
	t.Run("is_source_fixable_finalization_error", testIsSourceFixableFinalizationError)
	t.Run("format_attempt_history_and_blocked_detail", testFormatAttemptHistoryAndBlockedDetail)
	t.Run("repeated_no_change_refusal_across_base_updates", testRepeatedNoChangeRefusalAcrossBaseUpdates)
	t.Run("repeated_pre_start_and_review_setup_refusals", testRepeatedPreStartAndReviewSetupRefusals)
	t.Run("append_prior_round_verdict_reason", testAppendPriorRoundVerdictReason)
	t.Run("try_restored_source_finalization_project_gate", testTryRestoredSourceFinalizationProjectGate)
	t.Run("project_gate_unchanged_tree_continues_repair", testProjectGateUnchangedTreeContinuesRepair)
}

func testRepeatedNoChangeRefusalAcrossBaseUpdates(t *testing.T) {
	const (
		firstBase = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		firstTree = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		laterBase = "cccccccccccccccccccccccccccccccccccccccc"
		laterTree = "dddddddddddddddddddddddddddddddddddddddd"
	)
	agent := &roundVerdictTestAgent{response: `{"action":"continue","next_phase":"implement","reason":"Recheck acceptance on the current base."}`}
	ws := roundVerdictTestWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{}, head: firstBase, tree: firstTree}
	r, err := NewRunner(Dependencies{
		Workflow:  config.Workflow{Config: config.Default(), Prompt: "Complete the issue"},
		Workspace: ws, AgentBackend: agent,
	})
	if err != nil {
		t.Fatal(err)
	}
	execution := &roundVerdictTestExecution{testExecution: &testExecution{}}
	req := RunRequest{Mode: RunModeImplement, Execution: execution, phaseReceipts: true}
	change := &NativeChange{
		HeadSHA: firstBase, NoChange: &tracker.NativeNoChangeCompletion{VerifiedSHA: firstBase},
		VersionCode: workspace.LandRefusalBaseMoved, VersionError: "the no-change verification base advanced",
	}
	result := RunResult{NativeChange: change}
	_, first, err := r.assessRound(t.Context(), req, ws, workspace.Info{}, workspace.Issue{}, "implement", "", result, nil)
	if err != nil {
		t.Fatal(err)
	}
	if first.Phase != "acceptance" || first.FailureSignature == "" || first.Action != progresscheck.RoundContinue {
		t.Fatalf("first refusal did not authorize a recheck and record its cause: %+v", first)
	}
	workflow, _, _, _ := r.runtimeSnapshot()
	execution.previous = &progresscheck.RoundVerdict{RoundInput: first, PolicyID: workflow.Config.Policy.ID}
	ws.head, ws.tree = laterBase, laterTree
	change.HeadSHA, change.NoChange.VerifiedSHA = laterBase, laterBase
	agent.response = `{"action":"blocked","reason":"The same freshness refusal recurred after rechecking on the newer source."}`
	assessment, later, err := r.assessRound(t.Context(), req, ws, workspace.Info{}, workspace.Issue{}, "implement", "", result, nil)
	if err != nil {
		t.Fatal(err)
	}
	if later.HeadSHA != laterBase || later.TreeSHA != laterTree || later.FailureSignature != first.FailureSignature {
		t.Fatalf("later refusal lost its identity on the newer source: %+v", later)
	}
	if agent.prompt != "" || !strings.Contains(later.Reason, change.VersionError) ||
		assessment.Action != progresscheck.RoundContinue || assessment.NextPhase != "implement" || assessment.HumanAction != "" ||
		later.Action != progresscheck.RoundContinue || later.NextPhase != "implement" {
		t.Fatalf("judge blocked verdict was not rejected to implement or prompt missed source refs: assessment=%+v later=%+v\n%s", assessment, later, agent.prompt)
	}
}

func testRepeatedPreStartAndReviewSetupRefusals(t *testing.T) {
	const (
		head1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		head2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		tree1 = "cccccccccccccccccccccccccccccccccccccccc"
	)
	attempts := []tracker.NativeAttempt{
		{
			Status: "cancelled",
			NativeRunData: tracker.NativeRunData{
				AttemptID: "att-1", MachineID: "machine-a", Outcome: "cancelled",
				TerminalFailure: &tracker.NativeTerminalFailure{Stage: "pre_provider", ErrorClass: "lease_released", Error: "attempt cancelled before provider start; release reason: provider_capacity_unavailable"},
			},
		},
		{
			Status: "cancelled",
			NativeRunData: tracker.NativeRunData{
				AttemptID: "att-1", MachineID: "machine-a", Outcome: "cancelled",
				TerminalFailure: &tracker.NativeTerminalFailure{Stage: "pre_provider", ErrorClass: "lease_released", Error: "attempt cancelled before provider start; release reason: provider_capacity_unavailable"},
			},
		},
		{
			Status: "cancelled",
			NativeRunData: tracker.NativeRunData{
				AttemptID: "att-ordinary", MachineID: "machine-a", Outcome: "cancelled",
				TerminalFailure: &tracker.NativeTerminalFailure{Stage: "pre_provider", ErrorClass: "lease_released", Error: "attempt cancelled before provider start; release reason: cancelled"},
			},
		},
		{
			Status: "cancelled",
			NativeRunData: tracker.NativeRunData{
				AttemptID: "att-2", MachineID: "machine-a", Outcome: "cancelled",
				TerminalFailure: &tracker.NativeTerminalFailure{Stage: "pre_provider", ErrorClass: "lease_released", Error: "attempt cancelled before provider start; release reason: provider_capacity_unavailable"},
			},
		},
	}
	head := head1
	execution := &roundVerdictTestExecution{testExecution: &testExecution{recovery: tracker.NativeRecovery{Attempts: attempts}}}
	if !strings.Contains(priorAttemptEvidence(execution.recovery, head), "Repeated fenced pre-start or review-setup refusal (pre_provider|lease_released|provider_capacity_unavailable) across 2 distinct attempts (att-1, att-2).") {
		t.Fatalf("round prompt did not surface deduplicated repeated refusal summary:\n%s", priorAttemptEvidence(execution.recovery, head))
	}
	if strings.Count(priorAttemptEvidence(execution.recovery, head), "- attempt=att-1 ") != 1 {
		t.Fatalf("duplicate attempt ID appeared more than once in round history:\n%s", priorAttemptEvidence(execution.recovery, head))
	}

	repaired := append(append([]tracker.NativeAttempt(nil), attempts...), tracker.NativeAttempt{
		Status: "succeeded",
		NativeRunData: tracker.NativeRunData{
			AttemptID:    "att-repaired",
			Outcome:      "succeeded",
			Finalization: &tracker.NativeFinalization{Changed: true, HeadSHA: head2},
		},
	})
	execution.recovery = tracker.NativeRecovery{Attempts: repaired}
	head = head2
	if strings.Contains(priorAttemptEvidence(execution.recovery, head), "Repeated fenced pre-start or review-setup refusal") {
		t.Fatalf("real source repair should clear prior refusal loop summary:\n%s", priorAttemptEvidence(execution.recovery, head))
	}

	reviewAttempts := []tracker.NativeAttempt{
		{
			Status: "cancelled",
			NativeRunData: tracker.NativeRunData{
				AttemptID: "att-val-1", MachineID: "machine-a", Outcome: "cancelled",
				Identity:        &tracker.NativeExecutionIdentity{Role: "validator"},
				TerminalFailure: &tracker.NativeTerminalFailure{Stage: "validator", ErrorClass: "validator", Error: "acceptance review setup refused"},
			},
		},
		{
			Status: "succeeded",
			NativeRunData: tracker.NativeRunData{
				AttemptID:    "att-rework-same",
				Outcome:      "succeeded",
				Identity:     &tracker.NativeExecutionIdentity{Role: "rework"},
				Finalization: &tracker.NativeFinalization{Changed: true, HeadSHA: head1},
			},
		},
		{
			Status: "cancelled",
			NativeRunData: tracker.NativeRunData{
				AttemptID: "att-val-2", MachineID: "machine-a", Outcome: "cancelled",
				Identity:        &tracker.NativeExecutionIdentity{Role: "validator"},
				TerminalFailure: &tracker.NativeTerminalFailure{Stage: "validator", ErrorClass: "validator", Error: "acceptance review setup refused"},
			},
		},
	}
	execution.recovery = tracker.NativeRecovery{Attempts: reviewAttempts}
	head = head1
	if !strings.Contains(priorAttemptEvidence(execution.recovery, head), "Repeated fenced pre-start or review-setup refusal (validator|validator|acceptance review setup refused) across 2 distinct attempts (att-val-1, att-val-2).") {
		t.Fatalf("round prompt did not surface alternating review-setup refusal summary:\n%s", priorAttemptEvidence(execution.recovery, head))
	}

	execution.recovery.ChangeDetail = &tracker.ChangeDetail{
		Versions: []tracker.ChangeVersion{{ID: "ver-1", ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: head1}}},
		Reviews: []tracker.ChangeReview{{
			ID: "rev-1", VersionID: "ver-1", Decision: "approved",
			Validator: &gate.ValidatorResult{Summary: "ok"},
		}},
	}
	if strings.Contains(priorAttemptEvidence(execution.recovery, head), "Repeated fenced pre-start or review-setup refusal") {
		t.Fatalf("approved validator review on current head should clear review-setup loop summary:\n%s", priorAttemptEvidence(execution.recovery, head))
	}

	refusalTime := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
	execution.recovery = tracker.NativeRecovery{
		StartRefusals: []tracker.NativeStartRefusalReceipt{
			{EvidenceID: "dispatch_refusal:org_1:prj_1:lease_1:1", RunnerID: "runner_1", Stage: tracker.StartRefusalStageDispatch, Signature: "memory_pressure_high", Generation: 1, RefusedAt: refusalTime},
			{EvidenceID: "dispatch_refusal:org_1:prj_1:lease_1:1", RunnerID: "runner_1", Stage: tracker.StartRefusalStageDispatch, Signature: "memory_pressure_high", Generation: 1, RefusedAt: refusalTime},
		},
	}
	if strings.Contains(priorAttemptEvidence(execution.recovery, head), "Repeated fenced pre-start or review-setup refusal") {
		t.Fatalf("replayed single start refusal should not trigger repeated refusal summary:\n%s", priorAttemptEvidence(execution.recovery, head))
	}

	execution.recovery.StartRefusals = append(execution.recovery.StartRefusals, tracker.NativeStartRefusalReceipt{
		EvidenceID: "dispatch_refusal:org_1:prj_1:lease_2:2", RunnerID: "runner_1", Stage: tracker.StartRefusalStageDispatch, Signature: "memory_pressure_high", Generation: 2, RefusedAt: refusalTime.Add(time.Minute),
	})
	if !strings.Contains(priorAttemptEvidence(execution.recovery, head), "Repeated fenced pre-start or review-setup refusal (dispatch|start_refusal|memory_pressure_high) across 2 distinct attempts (dispatch_refusal:org_1:prj_1:lease_1:1, dispatch_refusal:org_1:prj_1:lease_2:2).") {
		t.Fatalf("round prompt did not surface repeated zero-attempt start refusals:\n%s", priorAttemptEvidence(execution.recovery, head))
	}
}

func testAppendPriorRoundVerdictReason(t *testing.T) {
	t.Parallel()
	const (
		headA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		headB = "1111111111111111111111111111111111111111"
		treeA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		treeB = "cccccccccccccccccccccccccccccccccccccccc"
	)
	tests := []struct {
		name          string
		previous      *progresscheck.RoundVerdict
		wsHead        string
		wsTree        string
		preRebaseHead string
		preRebaseTree string
		initial       string
		wantSub       string
		wantAdd       bool
	}{
		{
			name: "matching project_gate verdict is surfaced to promptOptions",
			previous: &progresscheck.RoundVerdict{
				RoundInput: progresscheck.RoundInput{
					Phase:     "project_gate",
					Action:    progresscheck.RoundContinue,
					NextPhase: RunModeImplement,
					HeadSHA:   headA,
					TreeSHA:   treeA,
					Reason:    "check-landing failed gofmt at internal/runnerauth/problems.go:149",
				},
			},
			wsHead:  headA,
			wsTree:  treeA,
			initial: "Individual quota reached",
			wantSub: "Prior round verdict (project_gate on " + headA + "): Fix this failure before reporting complete.",
			wantAdd: true,
		},
		{
			name: "verdict from different tree is preserved with source change marker",
			previous: &progresscheck.RoundVerdict{
				RoundInput: progresscheck.RoundInput{
					Phase:     "project_gate",
					Action:    progresscheck.RoundContinue,
					NextPhase: RunModeImplement,
					HeadSHA:   headA,
					TreeSHA:   treeA,
					Reason:    "check-landing failed gofmt at internal/runnerauth/problems.go:149",
				},
			},
			wsHead:  headA,
			wsTree:  treeB,
			initial: "Individual quota reached",
			wantSub: "Prior round verdict (project_gate on " + headA + ") [source changed since prior check; re-verify and rerun on current workspace]: Fix this failure before reporting complete.",
			wantAdd: true,
		},
		{
			name: "head-only verdict matches current head",
			previous: &progresscheck.RoundVerdict{
				RoundInput: progresscheck.RoundInput{
					Phase:     "project_gate",
					Action:    progresscheck.RoundContinue,
					NextPhase: RunModeImplement,
					HeadSHA:   headA,
					Reason:    "check-landing failed gofmt at internal/runnerauth/problems.go:149",
				},
			},
			wsHead:  headA,
			wsTree:  treeA,
			initial: "",
			wantSub: "Prior round verdict (project_gate on " + headA + "): Fix this failure before reporting complete.",
			wantAdd: true,
		},
		{
			name: "head-only verdict with mismatched head is preserved with source change marker",
			previous: &progresscheck.RoundVerdict{
				RoundInput: progresscheck.RoundInput{
					Phase:     "project_gate",
					Action:    progresscheck.RoundContinue,
					NextPhase: RunModeImplement,
					HeadSHA:   headA,
					Reason:    "check-landing failed gofmt at internal/runnerauth/problems.go:149",
				},
			},
			wsHead:  headB,
			wsTree:  treeA,
			initial: "",
			wantSub: "Prior round verdict (project_gate on " + headA + ") [source changed since prior check; re-verify and rerun on current workspace]: Fix this failure before reporting complete.",
			wantAdd: true,
		},
		{
			name: "verdict without head or tree omits on-ref clause",
			previous: &progresscheck.RoundVerdict{
				RoundInput: progresscheck.RoundInput{
					Phase:     "project_gate",
					Action:    progresscheck.RoundContinue,
					NextPhase: RunModeImplement,
					Reason:    "check-landing failed gofmt",
				},
			},
			wsHead:  headA,
			wsTree:  treeA,
			initial: "",
			wantSub: "Prior round verdict (project_gate): Fix this failure before reporting complete.",
			wantAdd: true,
		},
		{
			name: "non-continue action is skipped",
			previous: &progresscheck.RoundVerdict{
				RoundInput: progresscheck.RoundInput{
					Phase:     "project_gate",
					Action:    progresscheck.RoundBlocked,
					NextPhase: "",
					HeadSHA:   headA,
					TreeSHA:   treeA,
					Reason:    "already blocked",
				},
			},
			wsHead:  headA,
			wsTree:  treeA,
			initial: "",
			wantAdd: false,
		},
		{
			name: "non-implement next phase is skipped",
			previous: &progresscheck.RoundVerdict{
				RoundInput: progresscheck.RoundInput{
					Phase:     "acceptance",
					Action:    progresscheck.RoundContinue,
					NextPhase: "merge",
					HeadSHA:   headA,
					TreeSHA:   treeA,
					Reason:    "ready to land",
				},
			},
			wsHead:  headA,
			wsTree:  treeA,
			initial: "",
			wantAdd: false,
		},
		{
			name: "implement phase verdict is skipped",
			previous: &progresscheck.RoundVerdict{
				RoundInput: progresscheck.RoundInput{
					Phase:     RunModeImplement,
					Action:    progresscheck.RoundContinue,
					NextPhase: RunModeImplement,
					HeadSHA:   headA,
					TreeSHA:   treeA,
					Reason:    "turn budget reached",
				},
			},
			wsHead:  headA,
			wsTree:  treeA,
			initial: "",
			wantAdd: false,
		},
		{
			name: "already included reason is not duplicated",
			previous: &progresscheck.RoundVerdict{
				RoundInput: progresscheck.RoundInput{
					Phase:     "project_gate",
					Action:    progresscheck.RoundContinue,
					NextPhase: RunModeImplement,
					HeadSHA:   headA,
					TreeSHA:   treeA,
					Reason:    "check-landing failed gofmt at internal/runnerauth/problems.go:149",
				},
			},
			wsHead:  headA,
			wsTree:  treeA,
			initial: "check-landing failed gofmt at internal/runnerauth/problems.go:149",
			wantAdd: false,
		},
		{
			name: "pre-rebase tree match preserves verdict after rework rebase",
			previous: &progresscheck.RoundVerdict{
				RoundInput: progresscheck.RoundInput{
					Phase:     "project_gate",
					Action:    progresscheck.RoundContinue,
					NextPhase: RunModeImplement,
					HeadSHA:   headA,
					TreeSHA:   treeA,
					Reason:    "check-landing failed gofmt at internal/runnerauth/problems.go:149",
				},
			},
			wsHead:        headB,
			wsTree:        treeB,
			preRebaseHead: headA,
			preRebaseTree: treeA,
			initial:       "",
			wantSub:       "Prior round verdict (project_gate on " + headA + ") [source changed since prior check; re-verify and rerun on current workspace]: Fix this failure before reporting complete.",
			wantAdd:       true,
		},
		{
			name: "pre-rebase head match preserves head-only verdict after rework rebase",
			previous: &progresscheck.RoundVerdict{
				RoundInput: progresscheck.RoundInput{
					Phase:     "acceptance",
					Action:    progresscheck.RoundContinue,
					NextPhase: RunModeImplement,
					HeadSHA:   headA,
					Reason:    "validator rejected missing test",
				},
			},
			wsHead:        headB,
			wsTree:        treeB,
			preRebaseHead: headA,
			initial:       "",
			wantSub:       "Prior round verdict (acceptance on " + headA + ") [source changed since prior check; re-verify and rerun on current workspace]: Fix this failure before reporting complete.",
			wantAdd:       true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ws := roundVerdictTestWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{}, head: tt.wsHead, tree: tt.wsTree}
			execution := &roundVerdictTestExecution{testExecution: &testExecution{}, previous: tt.previous}
			run := &runnerRun{
				r:             &Runner{logger: slog.New(slog.DiscardHandler)},
				mode:          RunModeImplement,
				runWorkspace:  ws,
				preRebaseHead: tt.preRebaseHead,
				preRebaseTree: tt.preRebaseTree,
				req: RunRequest{
					Mode:          RunModeImplement,
					Execution:     execution,
					phaseReceipts: true,
					PriorAttempt:  PriorAttempt{Reason: tt.initial},
				},
				promptOptions: PromptOptions{
					PriorAttempt: PriorAttempt{Reason: tt.initial},
				},
			}
			run.appendPriorRoundVerdictReason(t.Context())
			got := run.promptOptions.PriorAttempt.Reason
			if tt.wantAdd {
				if !strings.Contains(got, tt.wantSub) || !strings.Contains(got, tt.previous.Reason) {
					t.Fatalf("promptOptions.PriorAttempt.Reason = %q, want substring %q and reason %q", got, tt.wantSub, tt.previous.Reason)
				}
				if run.req.PriorAttempt.Reason != got {
					t.Fatalf("req.PriorAttempt.Reason = %q, want %q", run.req.PriorAttempt.Reason, got)
				}
			} else if got != tt.initial {
				t.Fatalf("promptOptions.PriorAttempt.Reason = %q, want unchanged %q", got, tt.initial)
			}
		})
	}
}

func TestAppendPriorRecoveryFailureContextAcrossRebase(t *testing.T) {
	t.Parallel()
	const (
		headA = "1111111111111111111111111111111111111111"
		headB = "2222222222222222222222222222222222222222"
		treeA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		treeB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	ws := roundVerdictTestWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{}, head: headB, tree: treeB}
	execution := &roundVerdictTestExecution{
		testExecution: &testExecution{
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{
					{
						Status: "failed",
						NativeRunData: tracker.NativeRunData{
							Runtime: &tracker.NativeRuntimeObservation{
								Validation: &gate.CommandResult{
									Command:  "go test ./internal/runner",
									ExitCode: 1,
									HeadSHA:  headA,
									Output:   "FAIL TestExample: expected 2 got 1",
								},
							},
						},
					},
				},
				ChangeDetail: &tracker.ChangeDetail{
					Change: tracker.ChangeRequest{ID: "chg-1", CurrentVersion: "ver-1"},
					Versions: []tracker.ChangeVersion{
						{ID: "ver-1", ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: headA}},
					},
					Reviews: []tracker.ChangeReview{
						{
							VersionID: "ver-1",
							Decision:  "changes_requested",
							Validator: &gate.ValidatorResult{
								Verdict: gate.ValidatorVerdictRework,
								Summary: "Missing edge-case coverage",
								Findings: []gate.Finding{
									{Body: "Handle nil slice in parser"},
								},
							},
						},
					},
				},
			},
		},
		previous: &progresscheck.RoundVerdict{
			RoundInput: progresscheck.RoundInput{
				Phase:     "project_gate",
				Action:    progresscheck.RoundContinue,
				NextPhase: RunModeImplement,
				HeadSHA:   headA,
				TreeSHA:   treeA,
				Reason:    "unit test failed",
			},
			FailedCriteria: []string{"All unit tests pass"},
		},
	}
	run := &runnerRun{
		r:            &Runner{logger: slog.New(slog.DiscardHandler)},
		mode:         RunModeImplement,
		runWorkspace: ws,
		req: RunRequest{
			Mode:          RunModeImplement,
			Execution:     execution,
			phaseReceipts: true,
		},
	}
	run.appendPriorRoundVerdictReason(t.Context())
	got := run.promptOptions.PriorAttempt.Reason
	for _, want := range []string{
		"source changed since prior check",
		"All unit tests pass",
		"Prior failing command (exit 1 on " + headA + ") [source changed since failure",
		"go test ./internal/runner",
		"FAIL TestExample: expected 2 got 1",
		"Prior review finding (version ver-1 on " + headA + ") [source changed since review",
		"Missing edge-case coverage",
		"Handle nil slice in parser",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("PriorAttempt.Reason missing %q:\n%s", want, got)
		}
	}
}

type restoredGateTestExecution struct {
	*testExecution
	previous      *progresscheck.RoundVerdict
	verdictCalls  int
	authorityErr  error
	sourceReceipt *gate.CommandResult
}

func (e *restoredGateTestExecution) LatestRoundVerdict(context.Context) (*progresscheck.RoundVerdict, error) {
	return e.previous, nil
}

func (e *restoredGateTestExecution) RecordRoundVerdict(context.Context, progresscheck.RoundInput) error {
	e.verdictCalls++
	return nil
}

func (e *restoredGateTestExecution) PhaseReceipts(context.Context, string) (*tracker.NativePhaseContinuation, error) {
	return &tracker.NativePhaseContinuation{}, nil
}

func (e *restoredGateTestExecution) VerifyPhaseAuthority(context.Context) error {
	return e.authorityErr
}

func (e *restoredGateTestExecution) RecordPhaseReceipt(context.Context, string, string, string, string, string) error {
	return nil
}

func (e *restoredGateTestExecution) RecordSourceValidation(_ context.Context, receipt gate.CommandResult) error {
	copy := receipt
	e.sourceReceipt = &copy
	return nil
}

type restoredGateTestWorkspace struct {
	retainedExecutionWorkspace
	head            string
	tree            string
	receipt         gate.CommandResult
	finalizationErr error
}

func (w restoredGateTestWorkspace) FinalizeNativeWork(context.Context, workspace.Info, workspace.Issue, func(context.Context) error) (string, error) {
	if w.finalizationErr != nil {
		return "", w.finalizationErr
	}
	return "", nil
}

func (restoredGateTestWorkspace) PreserveIssue(context.Context, workspace.Issue) (workspace.Preservation, error) {
	return workspace.Preservation{Preserved: true}, nil
}

func (w restoredGateTestWorkspace) ItemPhaseHead(context.Context, workspace.Info, workspace.Issue) (string, string, error) {
	return w.head, w.tree, nil
}

func (w restoredGateTestWorkspace) Head(context.Context, workspace.Info, workspace.Issue) (string, error) {
	return w.head, nil
}

func (w restoredGateTestWorkspace) RunReviewCommand(context.Context, workspace.Info, workspace.Issue, string) (gate.CommandResult, error) {
	return w.receipt, nil
}

func testTryRestoredSourceFinalizationProjectGate(t *testing.T) {
	t.Parallel()
	const (
		headSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		treeSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		gateOut = "internal/runnerauth/problems.go:149: File is not properly formatted (gofmt)"
	)
	newRun := func(authorityErr error) (*runnerRun, *restoredGateTestExecution, *roundVerdictTestAgent) {
		agent := &roundVerdictTestAgent{response: `{"action":"blocked","reason":"repeated gofmt failure"}`}
		ws := restoredGateTestWorkspace{
			retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{}},
			head:                       headSHA,
			tree:                       treeSHA,
			finalizationErr:            fmt.Errorf("%w: %s", checkpoint.ErrUnsafe, gateOut),
			receipt: gate.CommandResult{
				Command:  "make check-landing",
				ExitCode: 2,
				Output:   gateOut,
				HeadSHA:  headSHA,
				TreeSHA:  treeSHA,
			},
		}
		wf := config.Workflow{
			Config: config.Default(),
			Prompt: "Complete the issue",
		}
		wf.Config.Gate.Run = "make check-landing"
		r, err := NewRunner(Dependencies{
			Workflow:     wf,
			Workspace:    ws,
			AgentBackend: agent,
			Logger:       slog.New(slog.DiscardHandler),
		})
		if err != nil {
			t.Fatal(err)
		}
		exec := &restoredGateTestExecution{
			testExecution: &testExecution{},
			authorityErr:  authorityErr,
			previous: &progresscheck.RoundVerdict{
				RoundInput: progresscheck.RoundInput{
					Phase:     "project_gate",
					Action:    progresscheck.RoundContinue,
					NextPhase: RunModeImplement,
					HeadSHA:   headSHA,
					TreeSHA:   treeSHA,
					Reason:    gateOut,
				},
			},
		}
		phaseSource := &tracker.NativePhaseReceipt{Phase: "implement", Branch: "detent/issue", HeadSHA: headSHA, TreeSHA: treeSHA}
		reviewSource := func(context.Context, *RunResult, *retainedReviewWorkspace) (string, error) { return "", nil }
		run := &runnerRun{
			r:              r,
			workflow:       wf,
			mode:           RunModeImplement,
			runWorkspace:   ws,
			info:           workspace.Info{Path: t.TempDir(), Branch: "detent/issue"},
			workspaceIssue: workspace.Issue{ID: "wi_1", Identifier: "prj_example#1", PhaseSource: phaseSource},
			turnRecovery:   &tracker.NativeAttempt{NativeRunData: tracker.NativeRunData{AttemptID: "att_prior", CompletionBody: "done\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"}},
			phaseSource:    phaseSource,
			startedAt:      time.Now().UTC(),
			req: RunRequest{
				Mode:          RunModeImplement,
				Issue:         connector.Issue{ID: "wi_1", Identifier: "prj_example#1"},
				Execution:     exec,
				phaseReceipts: true,
				reviewSource:  reviewSource,
			},
		}
		return run, exec, agent
	}

	t.Run("hands off gate failure to implementation without blocking or calling judge", func(t *testing.T) {
		t.Parallel()
		run, exec, agent := newRun(nil)
		res, handled, err := run.tryRestoredSourceFinalization(t.Context())
		if err != nil || handled || res.FinalState != "" {
			t.Fatalf("tryRestoredSourceFinalization() = (%+v, handled=%v, err=%v), want fallthrough (zero, false, nil)", res, handled, err)
		}
		if exec.verdictCalls != 0 || agent.prompt != "" {
			t.Fatalf("restored pre-turn gate failure invoked round judge: verdictCalls=%d prompt=%q", exec.verdictCalls, agent.prompt)
		}
		if !strings.Contains(run.promptOptions.PriorAttempt.Reason, gateOut) {
			t.Fatalf("promptOptions.PriorAttempt.Reason = %q, want gate output %q", run.promptOptions.PriorAttempt.Reason, gateOut)
		}
		if !strings.Contains(run.req.PriorAttempt.Reason, gateOut) {
			t.Fatalf("req.PriorAttempt.Reason = %q, want gate output %q", run.req.PriorAttempt.Reason, gateOut)
		}
		if run.req.reviewSource == nil {
			t.Fatal("req.reviewSource was not restored after fallthrough")
		}
		if run.req.finalizeNativeWork || run.req.retainedReview != nil || !run.afterRunPending {
			t.Fatalf("unexpected fallthrough state: finalizeNativeWork=%v retainedReview=%v afterRunPending=%v", run.req.finalizeNativeWork, run.req.retainedReview != nil, run.afterRunPending)
		}
	})

	t.Run("fails closed when phase authority is superseded", func(t *testing.T) {
		t.Parallel()
		wantErr := errors.New("phase authority superseded")
		run, _, _ := newRun(wantErr)
		_, handled, err := run.tryRestoredSourceFinalization(t.Context())
		if !handled || !errors.Is(err, wantErr) {
			t.Fatalf("tryRestoredSourceFinalization() = (handled=%v, err=%v), want handled=true wrapping %v", handled, err, wantErr)
		}
	})
}

type projectGateRepairWorkspace struct {
	*completedExecutionWorkspace
	head string
	tree string
}

func (w projectGateRepairWorkspace) ItemPhaseHead(context.Context, workspace.Info, workspace.Issue) (string, string, error) {
	return w.head, w.tree, nil
}

func testProjectGateUnchangedTreeContinuesRepair(t *testing.T) {
	t.Parallel()
	const (
		headSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		treeSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		gateOut = "internal/runnerauth/problems.go:149: File is not properly formatted (gofmt)"
	)
	agent := &roundVerdictTestAgent{response: `{"action":"blocked","next_phase":"","reason":"Same gofmt failure on unchanged tree."}`}
	info := workspace.Info{Path: t.TempDir(), Branch: "detent/issue"}
	ws := projectGateRepairWorkspace{
		completedExecutionWorkspace: &completedExecutionWorkspace{
			retainedExecutionWorkspace: retainedExecutionWorkspace{
				fakeWorkspaceBackend: &fakeWorkspaceBackend{
					info:           info,
					recoveryStates: []workspace.RecoveryState{{HeadSHA: headSHA}},
				},
			},
			finalizationErr: fmt.Errorf("%w: %s", checkpoint.ErrUnsafe, gateOut),
		},
		head: headSHA,
		tree: treeSHA,
	}
	wf := config.Workflow{Config: config.Default(), Prompt: "Complete the issue"}
	wf.Config.Gate.Run = "make check-landing"
	r, err := NewRunner(Dependencies{
		ProcessSource: emptyProcessSource,
		Workflow:      wf,
		Workspace:     ws,
		AgentBackend:  agent,
		Logger:        slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	exec := &restoredGateTestExecution{testExecution: &testExecution{}}
	req := RunRequest{
		Mode:          RunModeImplement,
		Issue:         connector.Issue{ID: "wi_1", Identifier: "prj_example#1", Description: "Fix gate"},
		Execution:     exec,
		phaseReceipts: true,
	}
	repairErr := &sourceRepair{err: failedStep("validation", errors.New("exit status 2")), output: gateOut}
	_, first, err := r.assessRound(t.Context(), req, ws, info, workspace.Issue{}, "project_gate", gateOut, RunResult{}, repairErr)
	if err != nil {
		t.Fatal(err)
	}
	exec.previous = &progresscheck.RoundVerdict{RoundInput: first}
	assessment, second, err := r.assessRound(t.Context(), req, ws, info, workspace.Issue{}, "project_gate", gateOut, RunResult{}, repairErr)
	if err != nil {
		t.Fatal(err)
	}
	if agent.prompt != "" || !strings.Contains(second.Reason, gateOut) {
		t.Fatalf("repeated source failure did not retain its command evidence: prompt %q, reason %q", agent.prompt, second.Reason)
	}
	if assessment.Action != progresscheck.RoundContinue || assessment.NextPhase != RunModeImplement || second.Action != progresscheck.RoundContinue || second.NextPhase != RunModeImplement {
		t.Fatalf("project_gate blocked verdict was not rejected to implement: assessment=%+v input=%+v", assessment, second)
	}

	run := &runnerRun{
		r:              r,
		workflow:       wf,
		mode:           RunModeImplement,
		runWorkspace:   ws,
		info:           info,
		workspaceIssue: workspace.Issue{ID: "wi_1", Identifier: "prj_example#1", PhaseSource: &tracker.NativePhaseReceipt{}},
		backend:        agent,
		req: RunRequest{
			Mode:               RunModeImplement,
			Issue:              connector.Issue{ID: "wi_1", Identifier: "prj_example#1", Description: "Fix gate"},
			Execution:          exec,
			artifactSpool:      &sourceArtifactSpool{},
			phaseReceipts:      true,
			finalizeNativeWork: true,
			reviewSource:       func(context.Context, *RunResult, *retainedReviewWorkspace) (string, error) { return "", nil },
		},
		retryDelay: func(int) time.Duration { return 0 },
	}
	result := RunResult{TurnStarted: true, FinalState: FinalStateCompleted}

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	_, continueRepair, err := run.prepareAndHandleSourceRepair(ctx, ctx, ctx, &agentTurnExecution{
		turnCount:  1,
		turnResult: AgentTurnResult{ThreadID: "thread-1", SessionID: "session-1"},
	}, &result, nil)
	if err != nil {
		t.Fatalf("prepareAndHandleSourceRepair() error = %v", err)
	}
	if !continueRepair {
		t.Fatalf("prepareAndHandleSourceRepair() continued = %v, want true", continueRepair)
	}
	if strings.Contains(result.FinalMessage, "status: blocked") {
		t.Fatalf("project_gate repair fabricated blocked FinalMessage: %q", result.FinalMessage)
	}
	if !strings.Contains(run.turnRequest.Prompt, gateOut) {
		t.Fatalf("repair prompt missing gate output %q:\n%s", gateOut, run.turnRequest.Prompt)
	}
}

type failingJudgeAgent struct {
	*roundVerdictTestAgent
	judgeErr error
}

func (a *failingJudgeAgent) RunTurn(ctx context.Context, req AgentTurnRequest, onUpdate AgentUpdateHandler) (AgentTurnResult, error) {
	if req.TextOnly {
		return AgentTurnResult{}, a.judgeErr
	}
	return a.roundVerdictTestAgent.RunTurn(ctx, req, onUpdate)
}

func TestSourceRepairProceedsWhenRoundJudgeUnavailable(t *testing.T) {
	t.Parallel()
	const (
		head    = "1111111111111111111111111111111111111111"
		tree    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		gateOut = "internal/foo/bar.go:10: undefined: baz"
	)
	agent := &failingJudgeAgent{
		roundVerdictTestAgent: &roundVerdictTestAgent{},
		judgeErr:              errors.New("judge provider temporarily unavailable"),
	}
	ws := restoredGateTestWorkspace{
		retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{}},
		head:                       head,
		tree:                       tree,
		finalizationErr:            fmt.Errorf("%w: %s", checkpoint.ErrUnsafe, gateOut),
	}
	cfg := config.Default()
	cfg.Gate.Run = "go test ./..."
	r, err := NewRunner(Dependencies{
		Workflow:     config.Workflow{Config: cfg, Prompt: "Complete the issue"},
		Workspace:    ws,
		AgentBackend: agent,
		Logger:       slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	exec := &restoredGateTestExecution{testExecution: &testExecution{}}
	run := &runnerRun{
		r:              r,
		mode:           RunModeImplement,
		runWorkspace:   ws,
		info:           workspace.Info{Path: t.TempDir(), Branch: "detent/example"},
		workspaceIssue: workspace.Issue{ID: "wi_1", Identifier: "prj_example#1", PhaseSource: &tracker.NativePhaseReceipt{}},
		backend:        agent,
		req: RunRequest{
			Mode:               RunModeImplement,
			Issue:              connector.Issue{ID: "wi_1", Identifier: "prj_example#1", Description: "Fix gate"},
			Execution:          exec,
			artifactSpool:      &sourceArtifactSpool{},
			phaseReceipts:      true,
			finalizeNativeWork: true,
			reviewSource:       func(context.Context, *RunResult, *retainedReviewWorkspace) (string, error) { return "", nil },
		},
		retryDelay: func(int) time.Duration { return 0 },
	}
	result := RunResult{TurnStarted: true, FinalState: FinalStateCompleted}

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	_, continueRepair, err := run.prepareAndHandleSourceRepair(ctx, ctx, ctx, &agentTurnExecution{
		turnCount:  1,
		turnResult: AgentTurnResult{ThreadID: "thread-1", SessionID: "session-1"},
	}, &result, nil)
	if err != nil {
		t.Fatalf("prepareAndHandleSourceRepair() error = %v, want nil on judge outage", err)
	}
	if !continueRepair {
		t.Fatalf("prepareAndHandleSourceRepair() continued = %v, want true", continueRepair)
	}
	if !strings.Contains(run.turnRequest.Prompt, gateOut) {
		t.Fatalf("repair prompt missing gate output %q:\n%s", gateOut, run.turnRequest.Prompt)
	}
	if strings.Contains(run.turnRequest.Prompt, "already landed or cannot converge") {
		t.Fatalf("repair prompt still instructs non-convergent blocked:\n%s", run.turnRequest.Prompt)
	}
}

type criteriaVerdictExecution struct {
	*testExecution
	previous *progresscheck.RoundVerdict
	readErr  error
}

func (e *criteriaVerdictExecution) LatestRoundVerdict(context.Context) (*progresscheck.RoundVerdict, error) {
	return e.previous, e.readErr
}

func (e *criteriaVerdictExecution) RecordRoundVerdict(context.Context, progresscheck.RoundInput) error {
	return nil
}

func TestReusedSourceCriteriaChanged(t *testing.T) {
	t.Parallel()
	const (
		headA = "1111111111111111111111111111111111111111"
		headB = "2222222222222222222222222222222222222222"
	)
	cfg := config.Default()
	contract, err := cfg.PolicyIssueContract()
	if err != nil {
		t.Fatal(err)
	}
	descA := "## Acceptance Criteria\n- Criterion A\n"
	descB := "## Acceptance Criteria\n- Criterion A\n- Criterion B\n"
	revA, err := progresscheck.CriteriaRevision(contract.AcceptanceCriteria(descA))
	if err != nil {
		t.Fatal(err)
	}

	stepRecoveryA := tracker.NativeRecovery{
		Lease: tracker.NativeLease{PolicyID: "pol_active"},
		Issue: tracker.NativeIssue{Body: descA},
	}
	stepStateA := tracker.NativeStepReviewState(stepRecoveryA)
	stepStateB := tracker.NativeStepReviewState(tracker.NativeRecovery{Issue: tracker.NativeIssue{Body: descB}})
	stepRecoveryA.Attempts = []tracker.NativeAttempt{
		{
			NativeRunData: tracker.NativeRunData{
				AttemptID: "att-1",
				Steps: []tracker.NativeStepReceipt{
					{Step: "agent_turn", PolicyID: "pol_active", ReviewState: stepStateA, Source: tracker.NativeCheckpoint{HeadSHA: headA}},
				},
			},
		},
	}
	stepRecoveryBodyEdited := stepRecoveryA
	stepRecoveryBodyEdited.Issue = tracker.NativeIssue{Body: descB}
	stepRecoveryBodyOmitted := stepRecoveryA
	stepRecoveryBodyOmitted.Issue = tracker.NativeIssue{}
	stepRecoveryBodyOmitted.Read = &tracker.NativeRecoveryRead{Omitted: []string{"issue.body"}}
	stepRecoveryPolicyChanged := stepRecoveryA
	stepRecoveryPolicyChanged.Attempts = []tracker.NativeAttempt{
		{
			NativeRunData: tracker.NativeRunData{
				AttemptID: "att-1",
				Steps: []tracker.NativeStepReceipt{
					{Step: "agent_turn", PolicyID: "pol_old", ReviewState: stepStateA, Source: tracker.NativeCheckpoint{HeadSHA: headA}},
				},
			},
		},
	}
	stepRecoveryMixedHead := tracker.NativeRecovery{
		Lease: tracker.NativeLease{PolicyID: "pol_active"},
		Issue: tracker.NativeIssue{Body: descB},
		Attempts: []tracker.NativeAttempt{
			{
				NativeRunData: tracker.NativeRunData{
					AttemptID:    "att-1",
					Finalization: &tracker.NativeFinalization{HeadSHA: headA},
					Steps: []tracker.NativeStepReceipt{
						{Step: "agent_turn", PolicyID: "pol_active", ReviewState: stepStateA, Source: tracker.NativeCheckpoint{HeadSHA: headA}},
						{Step: "validation", PolicyID: "pol_active", ReviewState: stepStateB, Source: tracker.NativeCheckpoint{HeadSHA: headB}},
					},
				},
			},
		},
	}

	tests := []struct {
		name        string
		desc        string
		recovery    tracker.NativeRecovery
		previous    *progresscheck.RoundVerdict
		readErr     error
		reusedHead  string
		wantChanged bool
		wantErr     error
	}{
		{
			name:        "matching revision and head allows reuse",
			desc:        descA,
			previous:    &progresscheck.RoundVerdict{RoundInput: progresscheck.RoundInput{CriteriaRevision: revA, HeadSHA: headA}, AttemptID: "att-1"},
			reusedHead:  headA,
			wantChanged: false,
		},
		{
			name:        "changed criteria on same head invalidates reuse",
			desc:        descB,
			previous:    &progresscheck.RoundVerdict{RoundInput: progresscheck.RoundInput{CriteriaRevision: revA, HeadSHA: headA}, AttemptID: "att-1"},
			reusedHead:  headA,
			wantChanged: true,
		},
		{
			name:        "verdict from different head invalidates reuse",
			desc:        descA,
			previous:    &progresscheck.RoundVerdict{RoundInput: progresscheck.RoundInput{CriteriaRevision: revA, HeadSHA: headB}, AttemptID: "att-2"},
			reusedHead:  headA,
			wantChanged: true,
		},
		{
			name:        "missing verdict conservatively invalidates reuse",
			desc:        descA,
			previous:    nil,
			reusedHead:  headA,
			wantChanged: true,
		},
		{
			name:        "missing verdict with matching attempt step review state allows reuse",
			desc:        descA,
			recovery:    stepRecoveryA,
			previous:    nil,
			reusedHead:  headA,
			wantChanged: false,
		},
		{
			name:        "missing verdict with edited body after step review state invalidates reuse",
			desc:        descB,
			recovery:    stepRecoveryBodyEdited,
			previous:    nil,
			reusedHead:  headA,
			wantChanged: true,
		},
		{
			name:        "missing verdict with omitted issue body invalidates reuse",
			desc:        descA,
			recovery:    stepRecoveryBodyOmitted,
			previous:    nil,
			reusedHead:  headA,
			wantChanged: true,
		},
		{
			name:        "missing verdict with policy change on unchanged body invalidates reuse",
			desc:        descA,
			recovery:    stepRecoveryPolicyChanged,
			previous:    nil,
			reusedHead:  headA,
			wantChanged: true,
		},
		{
			name:        "missing verdict with mixed-head attempt receipt invalidates reuse",
			desc:        descB,
			recovery:    stepRecoveryMixedHead,
			previous:    nil,
			reusedHead:  headA,
			wantChanged: true,
		},
		{
			name:        "verdict from different attempt on same head invalidates reuse",
			desc:        descA,
			previous:    &progresscheck.RoundVerdict{RoundInput: progresscheck.RoundInput{CriteriaRevision: revA, HeadSHA: headA}, AttemptID: "att-2"},
			reusedHead:  headA,
			wantChanged: true,
		},
		{
			name:        "missing criteria binding on verdict conservatively invalidates reuse",
			desc:        descA,
			previous:    &progresscheck.RoundVerdict{RoundInput: progresscheck.RoundInput{HeadSHA: headA}, AttemptID: "att-1"},
			reusedHead:  headA,
			wantChanged: true,
		},
		{
			name:        "non-authority read error conservatively invalidates reuse",
			desc:        descA,
			readErr:     errors.New("temporary read failure"),
			reusedHead:  headA,
			wantChanged: true,
		},
		{
			name:       "authority error is propagated",
			desc:       descA,
			readErr:    ErrExecutionAuthorityUnavailable,
			reusedHead: headA,
			wantErr:    ErrExecutionAuthorityUnavailable,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			exec := &criteriaVerdictExecution{testExecution: &testExecution{}, previous: tt.previous, readErr: tt.readErr}
			run := &runnerRun{
				workflow: config.Workflow{Config: cfg},
				req: RunRequest{
					Issue:     connector.Issue{Description: tt.desc},
					Execution: exec,
				},
			}
			got, err := run.reusedSourceCriteriaChanged(t.Context(), tt.recovery, tt.reusedHead, "att-1")
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("reusedSourceCriteriaChanged() err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.wantChanged {
				t.Fatalf("reusedSourceCriteriaChanged() = (%v, %v), want (%v, nil)", got, err, tt.wantChanged)
			}
		})
	}
}

func TestReviewRecoveryUsesImmutableVersionTimestampAndPreservesPublicationRecovery(t *testing.T) {
	t.Parallel()
	const head = "1111111111111111111111111111111111111111"
	publishedAt := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	commentAt := publishedAt.Add(time.Minute)
	lateUpdateAt := publishedAt.Add(5 * time.Minute)

	recovery := tracker.NativeRecovery{
		Change: &tracker.NativeChangeReference{ChangeID: "chg-1", VersionID: "ver-1", HeadSHA: head},
		ChangeDetail: &tracker.ChangeDetail{
			Change: tracker.ChangeRequest{ID: "chg-1", CurrentVersion: "ver-1"},
			Versions: []tracker.ChangeVersion{
				{ID: "ver-1", ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: head}, CreatedAt: publishedAt},
			},
		},
		Attempts: []tracker.NativeAttempt{
			{
				NativeRunData: tracker.NativeRunData{AttemptID: "att-1"},
				Status:        "interrupted",
				UpdatedAt:     lateUpdateAt,
				Checkpoint: &tracker.NativeCheckpoint{
					HeadSHA:        head,
					ExternalEffect: "git_push",
					EffectID:       "eff-1",
					EffectState:    "ambiguous",
				},
			},
		},
		Discussion: []tracker.NativeComment{
			{
				Actor:     tracker.Actor{Kind: "human", PrincipalID: "user-1"},
				Body:      "Please update the error message.",
				CreatedAt: commentAt,
			},
		},
	}

	exec := &testExecution{recovery: recovery}
	run := &runnerRun{
		r:              &Runner{logger: slog.New(slog.DiscardHandler)},
		workflow:       config.Workflow{Config: config.Default()},
		mode:           RunModeImplement,
		reviewRecovery: &recovery.Attempts[0],
		req: RunRequest{
			Mode:      RunModeImplement,
			Execution: exec,
			Issue:     connector.Issue{ID: "wi_1"},
		},
	}
	eval, err := run.evaluateImplementationSchedule(t.Context(), nil)
	if err != nil {
		t.Fatalf("evaluateImplementationSchedule() error = %v", err)
	}
	if eval.Action != phaserecovery.PhaseActionPreserve || eval.Direction.Empty() {
		t.Fatalf("evaluateImplementationSchedule() = %+v, want preserve with human direction after immutable publish before late attempt UpdatedAt", eval)
	}

	run.publicationRecovery = true
	run.reviewRecovery = &recovery.Attempts[0]
	if _, handled, err := run.prepareRecoveryAndPolicy(t.Context()); err != nil || handled {
		t.Fatalf("prepareRecoveryAndPolicy() = (handled=%v, err=%v), want (false, nil)", handled, err)
	}
	if !run.publicationRecovery {
		t.Fatal("prepareRecoveryAndPolicy() cleared publicationRecovery for uncertain forge effect")
	}
	if run.reviewRecovery != nil || run.turnRecovery != nil {
		t.Fatalf("prepareRecoveryAndPolicy() kept review/turn recovery despite newer human comment: review=%v turn=%v", run.reviewRecovery, run.turnRecovery)
	}
}

func TestAppendPriorRecoverySkipsSupersededRejection(t *testing.T) {
	t.Parallel()
	const head = "1111111111111111111111111111111111111111"
	ws := roundVerdictTestWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{}, head: head}
	execution := &roundVerdictTestExecution{
		testExecution: &testExecution{
			recovery: tracker.NativeRecovery{
				ChangeDetail: &tracker.ChangeDetail{
					Change: tracker.ChangeRequest{ID: "chg-1", CurrentVersion: "ver-1"},
					Versions: []tracker.ChangeVersion{
						{ID: "ver-1", ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: head}},
					},
					Reviews: []tracker.ChangeReview{
						{
							VersionID: "ver-1",
							Decision:  "changes_requested",
							Validator: &gate.ValidatorResult{Verdict: gate.ValidatorVerdictRework, Summary: "Obsolete rejection"},
						},
						{
							VersionID: "ver-1",
							Decision:  "approved",
							Validator: &gate.ValidatorResult{Verdict: gate.ValidatorVerdictPass, Summary: "All checks pass"},
						},
					},
				},
			},
		},
	}
	run := &runnerRun{
		r:            &Runner{logger: slog.New(slog.DiscardHandler)},
		mode:         RunModeImplement,
		runWorkspace: ws,
		req:          RunRequest{Mode: RunModeImplement, Execution: execution},
	}
	run.appendPriorRoundVerdictReason(t.Context())
	if strings.Contains(run.promptOptions.PriorAttempt.Reason, "Obsolete rejection") {
		t.Fatalf("PriorAttempt.Reason surfaced superseded rejection:\n%s", run.promptOptions.PriorAttempt.Reason)
	}
}

type pendingPlanExecution struct {
	*testExecution
	continuation *tracker.NativePhaseContinuation
	started      bool
}

func (e *pendingPlanExecution) Start(context.Context, tracker.NativeExecutionIdentity) error {
	e.started = true
	return nil
}

func (e *pendingPlanExecution) PhaseReceipts(context.Context, string) (*tracker.NativePhaseContinuation, error) {
	return e.continuation, nil
}

func (e *pendingPlanExecution) VerifyPhaseAuthority(context.Context) error { return nil }
func (e *pendingPlanExecution) RecordPhaseReceipt(context.Context, string, string, string, string, string) error {
	return nil
}

func TestRunExecutionPendingHumanPlanAndRetiredPlanPreflight(t *testing.T) {
	t.Parallel()
	cfg := config.Default()
	cfg.Plan.Enabled = true
	cfg.Plan.Review = gate.PlanReviewHuman

	t.Run("existing unapproved human plan waits without starting implementation", func(t *testing.T) {
		t.Parallel()
		ws := &deadlineRoundWorkspace{completedExecutionWorkspace: completedExecutionWorkspace{retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Branch: "detent/example"}, recoveryStates: []workspace.RecoveryState{{HeadSHA: strings.Repeat("a", 40)}}}}}}
		agent := &roundVerdictTestAgent{}
		r, err := NewRunner(Dependencies{
			Workflow:     config.Workflow{Config: cfg, Prompt: "Complete the issue"},
			Workspace:    ws,
			AgentBackend: agent,
			Logger:       slog.New(slog.DiscardHandler),
		})
		if err != nil {
			t.Fatal(err)
		}
		exec := &pendingPlanExecution{
			testExecution: &testExecution{},
			continuation: &tracker.NativePhaseContinuation{
				Plan: &tracker.NativePlanState{Draft: "1. Refactor handler", Accepted: false},
			},
		}
		result, err := r.runExecution(t.Context(), RunRequest{
			Mode:      RunModeImplement,
			Execution: exec,
			Issue:     connector.Issue{ID: "wi_1", Identifier: "prj_example#1", State: "Todo"},
		})
		if err != nil {
			t.Fatalf("runExecution() error = %v", err)
		}
		if result.Output != RunOutputPlanApprovalWait || !strings.Contains(result.FinalMessage, tracker.PlanApprovalQuestion) || exec.started {
			t.Fatalf("result=%+v started=%v, want plan approval wait without starting implementation", result, exec.started)
		}
	})

	t.Run("configured human-review workflow with empty non-nil plan state starts implementation", func(t *testing.T) {
		t.Parallel()
		ws := &deadlineRoundWorkspace{completedExecutionWorkspace: completedExecutionWorkspace{retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Branch: "detent/example"}, recoveryStates: []workspace.RecoveryState{{HeadSHA: strings.Repeat("a", 40)}}}}}}
		agent := &roundVerdictTestAgent{response: "implemented"}
		r, err := NewRunner(Dependencies{
			Workflow:     config.Workflow{Config: cfg, Prompt: "Complete the issue"},
			Workspace:    ws,
			AgentBackend: agent,
			Logger:       slog.New(slog.DiscardHandler),
		})
		if err != nil {
			t.Fatal(err)
		}
		exec := &pendingPlanExecution{
			testExecution: &testExecution{},
			continuation: &tracker.NativePhaseContinuation{
				Plan: &tracker.NativePlanState{},
			},
		}
		result, err := r.runExecution(t.Context(), RunRequest{
			Mode:      RunModeImplement,
			Execution: exec,
			Issue:     connector.Issue{ID: "wi_2", Identifier: "prj_example#2", State: "Todo"},
		})
		if err != nil {
			t.Fatalf("runExecution() error = %v, want implementation to succeed with empty non-nil NativePlanState", err)
		}
		if result.Output == RunOutputPlanApprovalWait || !exec.started {
			t.Fatalf("result=%+v started=%v, want implementation started", result, exec.started)
		}
	})
}

type reviewContinuationTestExecution struct {
	*testExecution
	previous      *progresscheck.RoundVerdict
	started       bool
	prepareReview bool
}

func (e *reviewContinuationTestExecution) Start(context.Context, tracker.NativeExecutionIdentity) error {
	e.started = true
	return nil
}

func (e *reviewContinuationTestExecution) PrepareReview(context.Context, tracker.NativeChangeReference) error {
	e.prepareReview = true
	return nil
}

func (e *reviewContinuationTestExecution) LatestRoundVerdict(context.Context) (*progresscheck.RoundVerdict, error) {
	return e.previous, nil
}

func (e *reviewContinuationTestExecution) RecordRoundVerdict(context.Context, progresscheck.RoundInput) error {
	return nil
}

func TestRunExecutionNativeReviewContinuationInvalidatedByHumanAmendment(t *testing.T) {
	t.Parallel()
	const head = "1111111111111111111111111111111111111111"
	const otherHead = "2222222222222222222222222222222222222222"
	publishedAt := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.Policy.ID = "pol_active"
	contract, err := cfg.PolicyIssueContract()
	if err != nil {
		t.Fatal(err)
	}
	descA := "## Acceptance Criteria\n- Criterion A\n"
	descB := "## Acceptance Criteria\n- Criterion A\n- Criterion B\n"
	revA, err := progresscheck.CriteriaRevision(contract.AcceptanceCriteria(descA))
	if err != nil {
		t.Fatal(err)
	}
	stateA := tracker.NativeStepReviewState(tracker.NativeRecovery{Issue: tracker.NativeIssue{Body: descA}})
	stateB := tracker.NativeStepReviewState(tracker.NativeRecovery{Issue: tracker.NativeIssue{Body: descB}})

	tests := []struct {
		name              string
		desc              string
		discussion        []tracker.NativeComment
		attempts          []tracker.NativeAttempt
		noVerdict         bool
		wantStarted       bool
		wantPrepareReview bool
	}{
		{
			name: "human comment on same SHA between handoff and review schedules implementation",
			desc: descA,
			discussion: []tracker.NativeComment{
				{
					Actor:     tracker.Actor{Kind: "human", PrincipalID: "user-1"},
					Body:      "Please also validate empty input.",
					CreatedAt: publishedAt.Add(time.Minute),
				},
			},
			wantStarted:       true,
			wantPrepareReview: false,
		},
		{
			name:              "amended criteria on same SHA between handoff and review schedules implementation",
			desc:              descB,
			wantStarted:       true,
			wantPrepareReview: false,
		},
		{
			name:              "unchanged contract and no newer human feedback continues to review",
			desc:              descA,
			wantStarted:       false,
			wantPrepareReview: true,
		},
		{
			name:      "mixed-head attempt with amended validation receipt on other head schedules implementation",
			desc:      descB,
			noVerdict: true,
			attempts: []tracker.NativeAttempt{
				{
					NativeRunData: tracker.NativeRunData{
						AttemptID:    "att-1",
						Finalization: &tracker.NativeFinalization{HeadSHA: head},
						Steps: []tracker.NativeStepReceipt{
							{Step: "agent_turn", PolicyID: "pol_active", ReviewState: stateA, Source: tracker.NativeCheckpoint{HeadSHA: head}},
							{Step: "validation", PolicyID: "pol_active", ReviewState: stateB, Source: tracker.NativeCheckpoint{HeadSHA: otherHead}},
						},
					},
				},
			},
			wantStarted:       true,
			wantPrepareReview: false,
		},
		{
			name:      "policy change on unchanged body and SHA without verdict schedules implementation",
			desc:      descA,
			noVerdict: true,
			attempts: []tracker.NativeAttempt{
				{
					NativeRunData: tracker.NativeRunData{
						AttemptID: "att-1",
						Steps: []tracker.NativeStepReceipt{
							{Step: "agent_turn", PolicyID: "pol_old", ReviewState: stateA, Source: tracker.NativeCheckpoint{HeadSHA: head}},
						},
					},
				},
			},
			wantStarted:       true,
			wantPrepareReview: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ws := &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Branch: "detent/example"}}
			agent := &roundVerdictTestAgent{response: "implemented"}
			r, err := NewRunner(Dependencies{
				Workflow:     config.Workflow{Config: cfg, Prompt: "Complete the issue"},
				Workspace:    ws,
				AgentBackend: agent,
				Logger:       slog.New(slog.DiscardHandler),
			})
			if err != nil {
				t.Fatal(err)
			}
			var previous *progresscheck.RoundVerdict
			if !tt.noVerdict {
				previous = &progresscheck.RoundVerdict{
					RoundInput: progresscheck.RoundInput{CriteriaRevision: revA, HeadSHA: head},
					AttemptID:  "att-1",
				}
			}
			exec := &reviewContinuationTestExecution{
				testExecution: &testExecution{
					recovery: tracker.NativeRecovery{
						Lease:  tracker.NativeLease{PolicyID: "pol_active"},
						Issue:  tracker.NativeIssue{Body: tt.desc},
						Change: &tracker.NativeChangeReference{ChangeID: "chg-1", VersionID: "ver-1", HeadSHA: head},
						ChangeDetail: &tracker.ChangeDetail{
							Change: tracker.ChangeRequest{ID: "chg-1", CurrentVersion: "ver-1"},
							Versions: []tracker.ChangeVersion{
								{ID: "ver-1", ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: head, AttemptID: "att-1"}, CreatedAt: publishedAt},
							},
						},
						Discussion: tt.discussion,
						Attempts:   tt.attempts,
					},
				},
				previous: previous,
			}
			_, err = r.runExecution(t.Context(), RunRequest{
				Mode:      RunModeImplement,
				Execution: exec,
				Issue:     connector.Issue{ID: "wi_1", Identifier: "prj_example#1", State: "In Progress", Description: tt.desc},
				NativeReviewContinuation: &NativeReviewContinuation{
					Source:       tracker.NativeChangeReference{ChangeID: "chg-1", VersionID: "ver-1", HeadSHA: head},
					FinalMessage: "ready for review",
				},
			})
			if err != nil {
				t.Fatalf("runExecution() error = %v", err)
			}
			if exec.started != tt.wantStarted || exec.prepareReview != tt.wantPrepareReview {
				t.Fatalf("started=%v prepareReview=%v, want started=%v prepareReview=%v", exec.started, exec.prepareReview, tt.wantStarted, tt.wantPrepareReview)
			}
		})
	}
}

type liveReviewContinuationExecution struct {
	*reviewContinuationTestExecution
	liveDiscussion NativeReviewDiscussion
	liveVersion    *tracker.ChangeVersion
}

func (e *liveReviewContinuationExecution) ReviewVersion(context.Context) (NativeValidation, error) {
	return NativeValidation{
		Discussion: e.liveDiscussion,
		Version:    e.liveVersion,
	}, nil
}

func (e *liveReviewContinuationExecution) RecordReview(context.Context, gate.ValidatorResult) error {
	return nil
}

func TestRunExecutionNativeReviewContinuationDetectsPostSnapshotLiveAmendment(t *testing.T) {
	t.Parallel()
	const head = "1111111111111111111111111111111111111111"
	publishedAt := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	cfg := config.Default()
	contract, err := cfg.PolicyIssueContract()
	if err != nil {
		t.Fatal(err)
	}
	desc := "## Acceptance Criteria\n- Criterion A\n"
	rev, err := progresscheck.CriteriaRevision(contract.AcceptanceCriteria(desc))
	if err != nil {
		t.Fatal(err)
	}
	ws := &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Branch: "detent/example"}}
	agent := &roundVerdictTestAgent{response: "implemented"}
	r, err := NewRunner(Dependencies{
		Workflow:     config.Workflow{Config: cfg, Prompt: "Complete the issue"},
		Workspace:    ws,
		AgentBackend: agent,
		Logger:       slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	exec := &liveReviewContinuationExecution{
		reviewContinuationTestExecution: &reviewContinuationTestExecution{
			testExecution: &testExecution{
				recovery: tracker.NativeRecovery{
					Change: &tracker.NativeChangeReference{ChangeID: "chg-1", VersionID: "ver-1", HeadSHA: head},
					ChangeDetail: &tracker.ChangeDetail{
						Change: tracker.ChangeRequest{ID: "chg-1", CurrentVersion: "ver-1"},
						Versions: []tracker.ChangeVersion{
							{ID: "ver-1", ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: head, AttemptID: "att-1"}, CreatedAt: publishedAt},
						},
					},
				},
			},
			previous: &progresscheck.RoundVerdict{
				RoundInput: progresscheck.RoundInput{CriteriaRevision: rev, HeadSHA: head},
				AttemptID:  "att-1",
			},
		},
		liveVersion: &tracker.ChangeVersion{ID: "ver-1", ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: head, AttemptID: "att-1"}, CreatedAt: publishedAt},
		liveDiscussion: NativeReviewDiscussionForVersion([]tracker.NativeComment{
			{
				Actor:     tracker.Actor{Kind: "human", PrincipalID: "user-1"},
				Body:      "Amendment added after initial recovery snapshot.",
				CreatedAt: publishedAt.Add(2 * time.Minute),
			},
		}, nil, "ver-1"),
	}
	_, err = r.runExecution(t.Context(), RunRequest{
		Mode:      RunModeImplement,
		Execution: exec,
		Issue:     connector.Issue{ID: "wi_1", Identifier: "prj_example#1", State: "In Progress", Description: desc},
		NativeReviewContinuation: &NativeReviewContinuation{
			Source:       tracker.NativeChangeReference{ChangeID: "chg-1", VersionID: "ver-1", HeadSHA: head},
			FinalMessage: "ready for review",
		},
	})
	if err != nil {
		t.Fatalf("runExecution() error = %v", err)
	}
	if !exec.started {
		t.Fatal("runExecution() did not schedule implementation after live post-snapshot human feedback")
	}
}

type remoteRefReconcileWorkspace struct {
	retainedExecutionWorkspace
	observedRef string
	reconcileFn func(context.Context) (string, error)
}

func (w *remoteRefReconcileWorkspace) FinalizeNativeWork(ctx context.Context, _ workspace.Info, _ workspace.Issue, validate func(context.Context) error) (string, error) {
	if err := validate(ctx); err != nil {
		return "", err
	}
	return w.reconcileFn(ctx)
}

type publicationReconcileExecution struct {
	*testExecution
	reconciledRef string
	reconcileErr  error
	cachedCommit  tracker.NativeStepReceipt
}

func (e *publicationReconcileExecution) ReconcilePublication(_ context.Context, checkpoint tracker.NativeCheckpoint) error {
	e.reconciledRef = checkpoint.HeadSHA
	return e.reconcileErr
}

func (e *publicationReconcileExecution) RecordStep(context.Context, tracker.NativeStepReceipt) error {
	return nil
}

func (e *publicationReconcileExecution) Step(_ context.Context, binding tracker.NativeStepReceipt) (tracker.NativeStepReceipt, error) {
	if binding.Step == "commit" {
		return e.cachedCommit, nil
	}
	return tracker.NativeStepReceipt{}, nil
}

func TestPublicationRecoveryWithHumanFeedbackCarriesImplementationAfterReconcile(t *testing.T) {
	t.Parallel()
	const head = "1111111111111111111111111111111111111111"
	uncertainRecovery := tracker.NativeRecovery{
		Attempts: []tracker.NativeAttempt{
			{
				NativeRunData: tracker.NativeRunData{AttemptID: "att-1"},
				Status:        "interrupted",
				Checkpoint: &tracker.NativeCheckpoint{
					HeadSHA:        head,
					ExternalEffect: "git_push",
					EffectID:       "eff-1",
					EffectState:    "ambiguous",
				},
			},
		},
	}

	t.Run("committed remote ref reconciles through publication owner even with cached commit receipt", func(t *testing.T) {
		t.Parallel()
		ws := &remoteRefReconcileWorkspace{
			retainedExecutionWorkspace: retainedExecutionWorkspace{
				fakeWorkspaceBackend: &fakeWorkspaceBackend{
					info:           workspace.Info{Path: t.TempDir(), Branch: "detent/example"},
					recoveryStates: []workspace.RecoveryState{{HeadSHA: head, WorkspaceFingerprint: "fp-1"}},
				},
			},
		}
		ws.reconcileFn = func(context.Context) (string, error) {
			ws.observedRef = head
			return head, nil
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
		exec := &publicationReconcileExecution{
			testExecution: &testExecution{recovery: uncertainRecovery},
			cachedCommit:  tracker.NativeStepReceipt{Step: "commit", Source: tracker.NativeCheckpoint{HeadSHA: head, WorktreeState: "clean"}, FinalizedBaseSHA: head},
		}
		run := &runnerRun{
			r:                         r,
			workflow:                  config.Workflow{Config: config.Default()},
			mode:                      RunModeImplement,
			runWorkspace:              ws,
			info:                      ws.info,
			publicationRecovery:       true,
			implementAfterPublication: true,
			req: RunRequest{
				Mode:      RunModeImplement,
				Execution: exec,
				Issue:     connector.Issue{ID: "wi_1"},
			},
		}
		_, handled, err := run.tryRestoredSourceFinalization(t.Context())
		if err != nil || handled {
			t.Fatalf("tryRestoredSourceFinalization() = (handled=%v, err=%v), want (false, nil) to continue to implementation", handled, err)
		}
		if ws.observedRef != head || exec.reconciledRef != head {
			t.Fatalf("observed=%q reconciled=%q, want %q before continuing to implementation", ws.observedRef, exec.reconciledRef, head)
		}
		if run.publicationRecovery || run.implementAfterPublication || !run.afterRunPending {
			t.Fatalf("post-reconcile state: publicationRecovery=%v implementAfterPublication=%v afterRunPending=%v", run.publicationRecovery, run.implementAfterPublication, run.afterRunPending)
		}
	})

	t.Run("moved remote ref surfaces recovery error from publication owner instead of silently continuing", func(t *testing.T) {
		t.Parallel()
		movedHead := "2222222222222222222222222222222222222222"
		ws := &remoteRefReconcileWorkspace{
			retainedExecutionWorkspace: retainedExecutionWorkspace{
				fakeWorkspaceBackend: &fakeWorkspaceBackend{
					info:           workspace.Info{Path: t.TempDir(), Branch: "detent/example"},
					recoveryStates: []workspace.RecoveryState{{HeadSHA: head, WorkspaceFingerprint: "fp-1"}},
				},
			},
		}
		ws.reconcileFn = func(context.Context) (string, error) {
			ws.observedRef = head
			return head, nil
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
		exec := &publicationReconcileExecution{
			testExecution: &testExecution{recovery: uncertainRecovery},
			cachedCommit:  tracker.NativeStepReceipt{Step: "commit", Source: tracker.NativeCheckpoint{HeadSHA: head, WorktreeState: "clean"}, FinalizedBaseSHA: head},
			reconcileErr:  fmt.Errorf("%w: remote ref moved from %s to %s", ErrNativeRecoveryRequired, head, movedHead),
		}
		run := &runnerRun{
			r:                         r,
			workflow:                  config.Workflow{Config: config.Default()},
			mode:                      RunModeImplement,
			runWorkspace:              ws,
			info:                      ws.info,
			publicationRecovery:       true,
			implementAfterPublication: true,
			req: RunRequest{
				Mode:      RunModeImplement,
				Execution: exec,
				Issue:     connector.Issue{ID: "wi_1"},
			},
		}
		_, handled, err := run.tryRestoredSourceFinalization(t.Context())
		if !handled || !errors.Is(err, ErrNativeRecoveryRequired) || exec.reconciledRef != head {
			t.Fatalf("tryRestoredSourceFinalization() = (handled=%v, err=%v, ref=%q), want (true, ErrNativeRecoveryRequired, %q)", handled, err, exec.reconciledRef, head)
		}
	})

	t.Run("missing source attempt refuses instead of clearing publication recovery", func(t *testing.T) {
		t.Parallel()
		ws := &remoteRefReconcileWorkspace{
			retainedExecutionWorkspace: retainedExecutionWorkspace{
				fakeWorkspaceBackend: &fakeWorkspaceBackend{
					info:           workspace.Info{Path: t.TempDir(), Branch: "detent/example"},
					recoveryStates: []workspace.RecoveryState{{HeadSHA: head, WorkspaceFingerprint: "fp-1"}},
				},
			},
		}
		ws.reconcileFn = func(context.Context) (string, error) { return head, nil }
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
			r:                         r,
			workflow:                  config.Workflow{Config: config.Default()},
			mode:                      RunModeImplement,
			runWorkspace:              ws,
			info:                      ws.info,
			publicationRecovery:       true,
			implementAfterPublication: true,
			req: RunRequest{
				Mode:      RunModeImplement,
				Execution: &testExecution{},
				Issue:     connector.Issue{ID: "wi_1"},
			},
		}
		_, handled, err := run.tryRestoredSourceFinalization(t.Context())
		if !handled || !errors.Is(err, ErrNativeRecoveryRequired) || !run.publicationRecovery {
			t.Fatalf("tryRestoredSourceFinalization(missing source attempt) = (handled=%v, err=%v, publicationRecovery=%v), want (true, ErrNativeRecoveryRequired, true)", handled, err, run.publicationRecovery)
		}
	})
}

func TestReusedSourceBindingMatchesExactVersionAndHead(t *testing.T) {
	t.Parallel()
	const head = "1111111111111111111111111111111111111111"
	t1 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(10 * time.Minute)
	recovery := tracker.NativeRecovery{
		Change: &tracker.NativeChangeReference{ChangeID: "chg-1", VersionID: "ver-1", HeadSHA: head},
		ChangeDetail: &tracker.ChangeDetail{
			Change: tracker.ChangeRequest{ID: "chg-1", CurrentVersion: "ver-1"},
			Versions: []tracker.ChangeVersion{
				{ID: "ver-1", ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: head, AttemptID: "att-1"}, CreatedAt: t1},
				{ID: "ver-2", ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: head, AttemptID: "att-2"}, CreatedAt: t2},
			},
		},
		Attempts: []tracker.NativeAttempt{
			{
				NativeRunData: tracker.NativeRunData{
					AttemptID: "att-1",
					Steps: []tracker.NativeStepReceipt{
						{Step: "agent_turn", CompletedAt: t2, Source: tracker.NativeCheckpoint{HeadSHA: ""}},
					},
				},
			},
		},
	}
	run := &runnerRun{
		reviewRecovery: &recovery.Attempts[0],
	}
	since, _, _ := run.reusedSourceBinding(recovery)
	if !since.Equal(t1) {
		t.Fatalf("reusedSourceBinding(reviewRecovery) since = %v, want exact ver-1 timestamp %v", since, t1)
	}
	run2 := &runnerRun{
		phaseSource: &tracker.NativePhaseReceipt{AttemptID: "att-1", HeadSHA: head},
	}
	since2, _, _ := run2.reusedSourceBinding(recovery)
	if !since2.Equal(t1) {
		t.Fatalf("reusedSourceBinding(phaseSource) since = %v, want exact att-1 version timestamp %v (ignoring headless step at %v)", since2, t1, t2)
	}
	run3 := &runnerRun{
		phaseSource: &tracker.NativePhaseReceipt{AttemptID: "", HeadSHA: head},
	}
	since3, _, _ := run3.reusedSourceBinding(recovery)
	if !since3.IsZero() {
		t.Fatalf("reusedSourceBinding(empty attemptID) since = %v, want zero (no wildcard match)", since3)
	}
	runNoVerdictReader := &runnerRun{
		workflow: config.Workflow{Config: config.Default()},
		req:      RunRequest{Execution: &testExecution{}, Issue: connector.Issue{Description: "## Acceptance Criteria\n- A\n"}},
	}
	if changed, err := runNoVerdictReader.reusedSourceCriteriaChanged(t.Context(), tracker.NativeRecovery{}, head, "att-1"); err != nil || !changed {
		t.Fatalf("reusedSourceCriteriaChanged(no verdict reader) = (%v, %v), want (true, nil)", changed, err)
	}
}

type failingHeadWorkspace struct {
	restoredGateTestWorkspace
	headErr error
}

func (w failingHeadWorkspace) ItemPhaseHead(context.Context, workspace.Info, workspace.Issue) (string, string, error) {
	return "", "", w.headErr
}

func TestSourceRepairFailsOnGitSourceErrorEvenWithJudgeFallback(t *testing.T) {
	t.Parallel()
	const (
		head    = "1111111111111111111111111111111111111111"
		tree    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		gateOut = "internal/foo/bar.go:10: undefined: baz"
	)
	headErr := errors.New("git rev-parse failed")
	ws := failingHeadWorkspace{
		restoredGateTestWorkspace: restoredGateTestWorkspace{
			retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{}},
			head:                       head,
			tree:                       tree,
			finalizationErr:            fmt.Errorf("%w: %s", checkpoint.ErrUnsafe, gateOut),
			receipt: gate.CommandResult{
				Stage:    gate.StageSourceFinalization,
				Command:  "go test ./...",
				ExitCode: 2,
				HeadSHA:  head,
				TreeSHA:  tree,
				Output:   gateOut,
			},
		},
		headErr: headErr,
	}
	cfg := config.Default()
	cfg.Gate.Run = "go test ./..."
	agent := &roundVerdictTestAgent{}
	r, err := NewRunner(Dependencies{
		Workflow:     config.Workflow{Config: cfg, Prompt: "Complete the issue"},
		Workspace:    ws,
		AgentBackend: agent,
		Logger:       slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	exec := &restoredGateTestExecution{testExecution: &testExecution{}}
	run := &runnerRun{
		r:              r,
		mode:           RunModeImplement,
		runWorkspace:   ws,
		info:           workspace.Info{Path: t.TempDir(), Branch: "detent/example"},
		workspaceIssue: workspace.Issue{ID: "wi_1", Identifier: "prj_example#1", PhaseSource: &tracker.NativePhaseReceipt{}},
		backend:        agent,
		req: RunRequest{
			Mode:               RunModeImplement,
			Issue:              connector.Issue{ID: "wi_1", Identifier: "prj_example#1", Description: "Fix gate"},
			Execution:          exec,
			artifactSpool:      &sourceArtifactSpool{},
			phaseReceipts:      true,
			finalizeNativeWork: true,
			reviewSource:       func(context.Context, *RunResult, *retainedReviewWorkspace) (string, error) { return "", nil },
		},
		retryDelay: func(int) time.Duration { return 0 },
	}
	result := RunResult{TurnStarted: true, FinalState: FinalStateCompleted}

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	_, continueRepair, err := run.prepareAndHandleSourceRepair(ctx, ctx, ctx, &agentTurnExecution{
		turnCount:  1,
		turnResult: AgentTurnResult{ThreadID: "thread-1", SessionID: "session-1"},
	}, &result, nil)
	if continueRepair || !errors.Is(err, headErr) {
		t.Fatalf("prepareAndHandleSourceRepair() = (continueRepair=%v, err=%v), want (false, wrapping %v)", continueRepair, err, headErr)
	}
}

type sliceBackedError struct {
	parts []string
}

func (e sliceBackedError) Error() string { return strings.Join(e.parts, ": ") }

type recordingValidationProcess struct {
	started  bool
	finished bool
	gotErr   error
}

func (p *recordingValidationProcess) Started(context.Context, procgroup.Identity) error {
	p.started = true
	return nil
}

func (p *recordingValidationProcess) Finished(_ context.Context, _ gate.CommandResult, err error) error {
	p.finished = true
	p.gotErr = err
	return nil
}

type supervisedTurnAgent struct {
	run func(context.Context, AgentTurnRequest) (AgentTurnResult, error)
}

func (a supervisedTurnAgent) RunTurn(ctx context.Context, req AgentTurnRequest, _ AgentUpdateHandler) (AgentTurnResult, error) {
	return a.run(ctx, req)
}

func TestGenerateTextTurnPreservesOwnershipErrorAndRecordsFailureExit(t *testing.T) {
	t.Parallel()
	storageErr := errors.New("ownership ledger write failed")
	ownershipErr := &providerLaunchOwnershipError{err: storageErr}
	agent := &failingJudgeAgent{
		roundVerdictTestAgent: &roundVerdictTestAgent{},
		judgeErr:              ownershipErr,
	}
	r, err := NewRunner(Dependencies{
		Workflow:     config.Workflow{Config: config.Default(), Prompt: "Complete the issue"},
		Workspace:    &fakeWorkspaceBackend{},
		AgentBackend: agent,
		Logger:       slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, genErr := r.generateTextTurn(t.Context(), agent, AgentTurnRequest{TextOnly: true, ReadOnly: true}, &testExecution{}, config.AgentBackendCodex, 1024, nil)
	var textErr *textGenerationError
	var gotOwnership *providerLaunchOwnershipError
	if !errors.As(genErr, &gotOwnership) || errors.As(genErr, &textErr) {
		t.Fatalf("generateTextTurn(ownership error) = %v, want unwrapped providerLaunchOwnershipError without textGenerationError", genErr)
	}

	sliceAgent := &failingJudgeAgent{
		roundVerdictTestAgent: &roundVerdictTestAgent{},
		judgeErr:              sliceBackedError{parts: []string{"provider", "exit 17"}},
	}
	_, sliceErr := r.generateTextTurn(t.Context(), sliceAgent, AgentTurnRequest{TextOnly: true, ReadOnly: true}, &testExecution{}, config.AgentBackendCodex, 1024, nil)
	if _, ok := sliceErr.(*textGenerationError); !ok {
		t.Fatalf("generateTextTurn(slice-backed error) = %T (%v), want *textGenerationError without panic", sliceErr, sliceErr)
	}

	t.Run("supervised subprocess exit 17 records failed session and classifies as textGenerationError", func(t *testing.T) {
		t.Parallel()
		proc := &recordingValidationProcess{}
		supAgent := supervisedTurnAgent{
			run: func(ctx context.Context, _ AgentTurnRequest) (AgentTurnResult, error) {
				cmd := exec.CommandContext(ctx, "sh", "-c", "exit 17")
				procgroup.Configure(ctx, cmd)
				if err := procgroup.StartAuthorized(ctx, cmd); err != nil {
					return AgentTurnResult{}, err
				}
				return AgentTurnResult{}, procgroup.Wait(cmd)
			},
		}
		supCtx := workspace.WithValidationProcessOwner(
			workspace.WithAttemptWorkspace(t.Context(), workspace.AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_11111111111111111111111111111111"}),
			func(context.Context, workspace.Info, workspace.Issue, string) (workspace.ValidationProcess, error) {
				return proc, nil
			},
		)
		wsDir := t.TempDir()
		_, supErr := r.generateTextTurn(supCtx, supAgent, AgentTurnRequest{Workspace: wsDir, TempDir: wsDir, TextOnly: true, ReadOnly: true}, &testExecution{}, config.AgentBackendCodex, 1024, nil)
		var exitErr *exec.ExitError
		if !proc.started || !proc.finished || !errors.As(proc.gotErr, &exitErr) || exitErr.ExitCode() != 17 {
			t.Fatalf("supervised session state: started=%v finished=%v gotErr=%v, want exit 17 recorded", proc.started, proc.finished, proc.gotErr)
		}
		var gotExit *exec.ExitError
		if _, ok := supErr.(*textGenerationError); !ok || !errors.As(supErr, &gotExit) || gotExit.ExitCode() != 17 {
			t.Fatalf("generateTextTurn(supervised exit 17) = %T (%v), want direct *textGenerationError wrapping exit 17", supErr, supErr)
		}
	})

	t.Run("canceled turn retains controller cause and provider error without qualifying for judge fallback", func(t *testing.T) {
		t.Parallel()
		controllerCause := errors.New("lease revoked by controller")
		providerErr := errors.New("provider stream closed")
		cancelCtx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		cancelAgent := supervisedTurnAgent{
			run: func(context.Context, AgentTurnRequest) (AgentTurnResult, error) {
				cancel(controllerCause)
				return AgentTurnResult{}, providerErr
			},
		}
		_, gotErr := r.generateTextTurn(cancelCtx, cancelAgent, AgentTurnRequest{TextOnly: true, ReadOnly: true}, &testExecution{}, config.AgentBackendCodex, 1024, nil)
		if !errors.Is(gotErr, controllerCause) || !errors.Is(gotErr, providerErr) {
			t.Fatalf("generateTextTurn(canceled) = %v, want both controllerCause and providerErr", gotErr)
		}
		if _, ok := gotErr.(*textGenerationError); ok {
			t.Fatalf("generateTextTurn(canceled) = %T, must not qualify as direct *textGenerationError", gotErr)
		}
	})
}

type disabledReviewLivePhaseExecution struct {
	*reviewContinuationTestExecution
	nextPhase string
}

func (*disabledReviewLivePhaseExecution) ReviewVersion(context.Context) (NativeValidation, error) {
	return NativeValidation{}, nil
}

func (*disabledReviewLivePhaseExecution) RecordReview(context.Context, gate.ValidatorResult) error {
	return nil
}

func (e *disabledReviewLivePhaseExecution) PhaseReceipts(context.Context, string) (*tracker.NativePhaseContinuation, error) {
	return &tracker.NativePhaseContinuation{NextPhase: e.nextPhase}, nil
}

func (*disabledReviewLivePhaseExecution) VerifyPhaseAuthority(context.Context) error { return nil }

func (*disabledReviewLivePhaseExecution) RecordPhaseReceipt(context.Context, string, string, string, string, string) error {
	return nil
}

func TestReviewContinuationInvalidatesViaLivePhaseReceiptsWhenReviewDisabled(t *testing.T) {
	t.Parallel()
	const head = "1111111111111111111111111111111111111111"
	publishedAt := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.Gate.AutomatedReview = gate.AutomatedReviewOff
	cfg.Gate.Validator.Enabled = true
	contract, err := cfg.PolicyIssueContract()
	if err != nil {
		t.Fatal(err)
	}
	desc := "## Acceptance Criteria\n- Criterion A\n"
	rev, err := progresscheck.CriteriaRevision(contract.AcceptanceCriteria(desc))
	if err != nil {
		t.Fatal(err)
	}
	ws := &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Branch: "detent/example"}}
	agent := &roundVerdictTestAgent{response: "implemented"}
	r, err := NewRunner(Dependencies{
		Workflow:     config.Workflow{Config: cfg, Prompt: "Complete the issue"},
		Workspace:    ws,
		AgentBackend: agent,
		Logger:       slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	exec := &disabledReviewLivePhaseExecution{
		reviewContinuationTestExecution: &reviewContinuationTestExecution{
			testExecution: &testExecution{
				recovery: tracker.NativeRecovery{
					Change: &tracker.NativeChangeReference{ChangeID: "chg-1", VersionID: "ver-1", HeadSHA: head},
					ChangeDetail: &tracker.ChangeDetail{
						Change: tracker.ChangeRequest{ID: "chg-1", CurrentVersion: "ver-1"},
						Versions: []tracker.ChangeVersion{
							{ID: "ver-1", ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: head, AttemptID: "att-1"}, CreatedAt: publishedAt},
						},
					},
				},
			},
			previous: &progresscheck.RoundVerdict{
				RoundInput: progresscheck.RoundInput{CriteriaRevision: rev, HeadSHA: head},
				AttemptID:  "att-1",
			},
		},
		nextPhase: RunModeImplement,
	}
	_, err = r.runExecution(t.Context(), RunRequest{
		Mode:      RunModeImplement,
		Execution: exec,
		Issue:     connector.Issue{ID: "wi_1", Identifier: "prj_example#1", State: "In Progress", Description: desc},
		NativeReviewContinuation: &NativeReviewContinuation{
			Source:       tracker.NativeChangeReference{ChangeID: "chg-1", VersionID: "ver-1", HeadSHA: head},
			FinalMessage: "ready for validation",
		},
	})
	if err != nil {
		t.Fatalf("runExecution() error = %v", err)
	}
	if !exec.started {
		t.Fatal("runExecution() did not schedule implementation when live PhaseReceipts returned implement with review disabled")
	}
}

type boundedClaimRefreshExec struct {
	*reviewContinuationTestExecution
	refreshedRecovery tracker.NativeRecovery
	refreshCalls      int
}

func (e *boundedClaimRefreshExec) RefreshRecovery(context.Context) (tracker.NativeRecovery, error) {
	e.refreshCalls++
	return e.refreshedRecovery, nil
}

func TestPrepareRecoveryAndPolicyHydratesCleanBoundedClaimAndRetainsResumablePhase(t *testing.T) {
	t.Parallel()
	const head = "1111111111111111111111111111111111111111"
	publishedAt := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.Gate.AutomatedReview = gate.AutomatedReviewRequired
	cfg.Gate.Validator.Enabled = true
	contract, err := cfg.PolicyIssueContract()
	if err != nil {
		t.Fatal(err)
	}
	desc := "## Acceptance Criteria\n- Criterion A\n"
	rev, err := progresscheck.CriteriaRevision(contract.AcceptanceCriteria(desc))
	if err != nil {
		t.Fatal(err)
	}
	baseRecovery := tracker.NativeRecovery{
		Issue:  tracker.NativeIssue{Body: desc},
		Change: &tracker.NativeChangeReference{ChangeID: "chg-1", VersionID: "ver-1", HeadSHA: head},
		ChangeDetail: &tracker.ChangeDetail{
			Change: tracker.ChangeRequest{ID: "chg-1", CurrentVersion: "ver-1"},
			Versions: []tracker.ChangeVersion{
				{ID: "ver-1", ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: head, AttemptID: "att-1"}, CreatedAt: publishedAt},
			},
		},
		Read: &tracker.NativeRecoveryRead{
			Omitted: []string{"command_output", "change_detail.reviews", "change_detail.checks", "change_detail.discussion"},
		},
	}
	baseRecovery.Attempts = []tracker.NativeAttempt{
		{
			NativeRunData: tracker.NativeRunData{
				AttemptID: "att-1",
				Handoff: &tracker.NativeCheckpoint{
					HeadSHA: head,
					Change:  &tracker.NativeChangeReference{ChangeID: "chg-1", VersionID: "ver-1", HeadSHA: head},
				},
				Steps: []tracker.NativeStepReceipt{
					{
						Step:           "agent_turn",
						Source:         tracker.NativeCheckpoint{HeadSHA: head, Change: &tracker.NativeChangeReference{ChangeID: "chg-1", VersionID: "ver-1", HeadSHA: head}},
						ReviewState:    tracker.NativeStepReviewState(baseRecovery),
						ReviewEpoch:    tracker.NativeStepReviewEpoch(baseRecovery),
						CompletionBody: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```",
						CompletedAt:    publishedAt,
					},
				},
			},
			Status: "failed",
		},
	}

	cases := []struct {
		name             string
		refreshedOmitted []string
		wantTurnRecovery bool
	}{
		{
			name:             "hydrated_bounded_claim_retains_resumable_phase",
			refreshedOmitted: []string{"command_output", "change_detail.checks"},
			wantTurnRecovery: true,
		},
		{
			name:             "still_omitted_discussion_after_refresh_requires_implementation",
			refreshedOmitted: []string{"command_output", "change_detail.checks", "discussion"},
			wantTurnRecovery: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			refreshed := baseRecovery
			refreshed.Read = &tracker.NativeRecoveryRead{Omitted: append([]string(nil), tc.refreshedOmitted...)}
			exec := &boundedClaimRefreshExec{
				reviewContinuationTestExecution: &reviewContinuationTestExecution{
					testExecution: &testExecution{recovery: baseRecovery},
					previous: &progresscheck.RoundVerdict{
						RoundInput: progresscheck.RoundInput{CriteriaRevision: rev, HeadSHA: head},
						AttemptID:  "att-1",
					},
				},
				refreshedRecovery: refreshed,
			}
			r, err := NewRunner(Dependencies{
				Workflow:     config.Workflow{Config: cfg, Prompt: "Complete the issue"},
				Workspace:    &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Branch: "detent/example"}},
				AgentBackend: &roundVerdictTestAgent{response: "implemented"},
				Logger:       slog.New(slog.DiscardHandler),
			})
			if err != nil {
				t.Fatal(err)
			}
			run := &runnerRun{
				r:        r,
				workflow: config.Workflow{Config: cfg, Prompt: "Complete the issue"},
				mode:     RunModeImplement,
				req: RunRequest{
					Mode:          RunModeImplement,
					Execution:     exec,
					Issue:         connector.Issue{ID: "wi_1", Identifier: "prj_example#1", State: "In Progress", Description: desc},
					phaseReceipts: true,
					phaseContinuation: &tracker.NativePhaseContinuation{
						NextPhase: "validate",
						LastPushed: &tracker.NativePhaseReceipt{
							Phase:     RunModeImplement,
							AttemptID: "att-1",
							HeadSHA:   head,
						},
					},
				},
			}
			_, done, err := run.prepareRecoveryAndPolicy(t.Context())
			if err != nil || done {
				t.Fatalf("prepareRecoveryAndPolicy() = (done=%v, err=%v), want (false, nil)", done, err)
			}
			if exec.refreshCalls != 1 {
				t.Fatalf("RefreshRecovery calls = %d, want 1", exec.refreshCalls)
			}
			if (run.turnRecovery != nil) != tc.wantTurnRecovery {
				t.Fatalf("turnRecovery != nil is %v, want %v", run.turnRecovery != nil, tc.wantTurnRecovery)
			}
		})
	}
}

type sourceCorrectionIterationExecution struct {
	*restoredGateTestExecution
	prepareCalls int
}

func (e *sourceCorrectionIterationExecution) PrepareSourceIteration(context.Context, tracker.NativeChangeReference) error {
	e.prepareCalls++
	return nil
}

func (e *sourceCorrectionIterationExecution) SourceReview(context.Context) (NativeChange, error) {
	return NativeChange{}, nil
}

func TestSourceCorrectionTurnsVsMachineRetries(t *testing.T) {
	t.Parallel()
	const (
		tree1   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		tree2   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		gateOut = "internal/foo/bar.go:10: undefined: baz"
	)
	newRun := func(t *testing.T, ws *restoredGateTestWorkspace, exec *sourceCorrectionIterationExecution, attempt int, delays *[]int) *runnerRun {
		t.Helper()
		agent := &roundVerdictTestAgent{}
		cfg := config.Default()
		cfg.Gate.Run = "go test ./..."
		r, err := NewRunner(Dependencies{
			Workflow:     config.Workflow{Config: cfg, Prompt: "Complete the issue"},
			Workspace:    ws,
			AgentBackend: agent,
			Logger:       slog.New(slog.DiscardHandler),
		})
		if err != nil {
			t.Fatal(err)
		}
		return &runnerRun{
			r:              r,
			mode:           RunModeImplement,
			runWorkspace:   ws,
			info:           workspace.Info{Path: t.TempDir(), Branch: "detent/example"},
			workspaceIssue: workspace.Issue{ID: "wi_1", Identifier: "prj_example#1", PhaseSource: &tracker.NativePhaseReceipt{}},
			backend:        agent,
			req: RunRequest{
				Mode:               RunModeImplement,
				Attempt:            attempt,
				Issue:              connector.Issue{ID: "wi_1", Identifier: "prj_example#1", Description: "Fix gate"},
				Execution:          exec,
				artifactSpool:      &sourceArtifactSpool{},
				phaseReceipts:      true,
				finalizeNativeWork: true,
				reviewSource: func(context.Context, *RunResult, *retainedReviewWorkspace) (string, error) {
					return "Fix edge case in handler", nil
				},
			},
			retryDelay: func(n int) time.Duration {
				*delays = append(*delays, n)
				return 0
			},
		}
	}

	t.Run("first actionable correction needs no backoff delay or redispatch", func(t *testing.T) {
		t.Parallel()
		ws := &restoredGateTestWorkspace{
			retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{}},
			head:                       "1111111111111111111111111111111111111111",
			tree:                       tree1,
			finalizationErr:            fmt.Errorf("%w: %s", checkpoint.ErrUnsafe, gateOut),
		}
		exec := &sourceCorrectionIterationExecution{restoredGateTestExecution: &restoredGateTestExecution{testExecution: &testExecution{}}}
		var delays []int
		run := newRun(t, ws, exec, 1, &delays)
		result := RunResult{TurnStarted: true, FinalState: FinalStateCompleted}

		_, continued, err := run.prepareAndHandleSourceRepair(t.Context(), t.Context(), t.Context(), &agentTurnExecution{
			turnCount:  1,
			turnResult: AgentTurnResult{ThreadID: "thread-1", SessionID: "session-1"},
		}, &result, nil)
		if err != nil || !continued {
			t.Fatalf("first source repair = (continued=%v, err=%v), want (true, nil)", continued, err)
		}
		if len(delays) != 0 {
			t.Fatalf("first actionable correction delayed with attempts %v, want no delay", delays)
		}

		ws.head = "2222222222222222222222222222222222222222"
		_, continued, err = run.prepareAndHandleSourceRepair(t.Context(), t.Context(), t.Context(), &agentTurnExecution{
			turnCount:  2,
			turnResult: AgentTurnResult{ThreadID: "thread-2", SessionID: "session-2"},
		}, &result, nil)
		if err != nil || !continued {
			t.Fatalf("unchanged-tree repeat = (continued=%v, err=%v), want (true, nil)", continued, err)
		}
		if !slices.Equal(delays, []int{1}) {
			t.Fatalf("unchanged-tree repeat delays = %v, want [1]", delays)
		}

		ws.head = "3333333333333333333333333333333333333333"
		ws.tree = tree2
		reviewResult := RunResult{
			TurnStarted:  true,
			FinalState:   FinalStateCompleted,
			NativeChange: &NativeChange{Changed: true, ChangeID: "chg_1", VersionID: "ver_2", HeadSHA: ws.head},
		}
		continued, err = run.handleInSessionReview(t.Context(), t.Context(), &agentTurnExecution{
			turnCount:  3,
			turnResult: AgentTurnResult{ThreadID: "thread-3", SessionID: "session-3"},
		}, &reviewResult)
		if err != nil || !continued {
			t.Fatalf("changed-tree review turn = (continued=%v, err=%v), want (true, nil)", continued, err)
		}
		if !slices.Equal(delays, []int{1}) || exec.prepareCalls != 1 {
			t.Fatalf("changed-tree review delays=%v prepareCalls=%d, want delays=[1] prepareCalls=1", delays, exec.prepareCalls)
		}
	})

	t.Run("first correction after successful same-tree phase handoff is immediate", func(t *testing.T) {
		t.Parallel()
		const head = "4444444444444444444444444444444444444444"
		priorState := workspace.RecoveryState{
			HeadSHA:              head,
			DiffStat:             workspace.DiffStat{HeadSHA: head, TreeSHA: tree1},
			WorkspaceFingerprint: "fp-plan-clean",
		}
		planCheckpoint := executionCheckpoint(&priorState)
		ws := &restoredGateTestWorkspace{
			retainedExecutionWorkspace: retainedExecutionWorkspace{
				fakeWorkspaceBackend: &fakeWorkspaceBackend{
					recoveryStates: []workspace.RecoveryState{priorState},
				},
			},
			head:            head,
			tree:            tree1,
			finalizationErr: fmt.Errorf("%w: %s", checkpoint.ErrUnsafe, gateOut),
		}
		exec := &sourceCorrectionIterationExecution{
			restoredGateTestExecution: &restoredGateTestExecution{
				testExecution: &testExecution{
					recovery: tracker.NativeRecovery{
						Attempts: []tracker.NativeAttempt{
							{
								NativeRunData: tracker.NativeRunData{AttemptID: "att-plan", Outcome: "succeeded"},
								Status:        "succeeded",
								Checkpoint:    &planCheckpoint,
							},
						},
					},
				},
			},
		}
		var delays []int
		run := newRun(t, ws, exec, 2, &delays)
		result := RunResult{TurnStarted: true, FinalState: FinalStateCompleted}

		_, continued, err := run.prepareAndHandleSourceRepair(t.Context(), t.Context(), t.Context(), &agentTurnExecution{
			turnCount:  1,
			turnResult: AgentTurnResult{ThreadID: "thread-after-plan", SessionID: "session-after-plan"},
		}, &result, nil)
		if err != nil || !continued {
			t.Fatalf("first repair after successful plan handoff = (continued=%v, err=%v), want (true, nil)", continued, err)
		}
		if len(delays) != 0 {
			t.Fatalf("first repair after successful plan handoff delayed with %v, want no delay", delays)
		}
	})

	t.Run("older attempts on different tree do not inflate new streak", func(t *testing.T) {
		t.Parallel()
		ws := &restoredGateTestWorkspace{
			retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{}},
			head:                       "6666666666666666666666666666666666666666",
			tree:                       tree1,
			finalizationErr:            fmt.Errorf("%w: %s", checkpoint.ErrUnsafe, gateOut),
		}
		exec := &sourceCorrectionIterationExecution{
			restoredGateTestExecution: &restoredGateTestExecution{
				testExecution: &testExecution{
					recovery: tracker.NativeRecovery{
						Attempts: []tracker.NativeAttempt{
							{
								NativeRunData: tracker.NativeRunData{AttemptID: "att-1", Outcome: "failed"},
								Status:        "failed",
								Checkpoint:    &tracker.NativeCheckpoint{HeadSHA: "1111111111111111111111111111111111111111", TreeSHA: tree2},
							},
							{
								NativeRunData: tracker.NativeRunData{AttemptID: "att-2", Outcome: "failed"},
								Status:        "failed",
								Checkpoint:    &tracker.NativeCheckpoint{HeadSHA: "2222222222222222222222222222222222222222", TreeSHA: tree2},
							},
						},
					},
				},
			},
		}
		var delays []int
		run := newRun(t, ws, exec, 5, &delays)
		result := RunResult{TurnStarted: true, FinalState: FinalStateCompleted}

		_, continued, err := run.prepareAndHandleSourceRepair(t.Context(), t.Context(), t.Context(), &agentTurnExecution{
			turnCount:  1,
			turnResult: AgentTurnResult{ThreadID: "thread-new-tree-1", SessionID: "session-new-tree-1"},
		}, &result, nil)
		if err != nil || !continued {
			t.Fatalf("first repair on new tree = (continued=%v, err=%v), want (true, nil)", continued, err)
		}
		if len(delays) != 0 {
			t.Fatalf("first repair on new tree delayed with %v, want no delay", delays)
		}

		_, continued, err = run.prepareAndHandleSourceRepair(t.Context(), t.Context(), t.Context(), &agentTurnExecution{
			turnCount:  2,
			turnResult: AgentTurnResult{ThreadID: "thread-new-tree-2", SessionID: "session-new-tree-2"},
		}, &result, nil)
		if err != nil || !continued {
			t.Fatalf("second repair on new tree = (continued=%v, err=%v), want (true, nil)", continued, err)
		}
		if !slices.Equal(delays, []int{1}) {
			t.Fatalf("second repair on new tree delays = %v, want [1]", delays)
		}
	})

	t.Run("real executionCheckpoint with amended commit message retains backoff across handoff", func(t *testing.T) {
		t.Parallel()
		const (
			originalHead = "1111111111111111111111111111111111111111"
			amendedHead  = "4444444444444444444444444444444444444444"
		)
		otherState := workspace.RecoveryState{
			HeadSHA:              "0000000000000000000000000000000000000000",
			DiffStat:             workspace.DiffStat{HeadSHA: "0000000000000000000000000000000000000000", TreeSHA: tree2},
			WorkspaceFingerprint: "fp-other",
		}
		otherCP := executionCheckpoint(&otherState)
		failingState := workspace.RecoveryState{
			HeadSHA:              originalHead,
			DiffStat:             workspace.DiffStat{HeadSHA: originalHead, TreeSHA: tree1},
			WorkspaceFingerprint: "fp-original-head",
		}
		failingCP := executionCheckpoint(&failingState)
		if failingCP.Storage != "local_only" || failingCP.HeadSHA != originalHead || failingCP.TreeSHA != tree1 || failingCP.WorkspaceDigest != failingState.WorkspaceFingerprint {
			t.Fatalf("executionCheckpoint() = %+v, want Storage=local_only HeadSHA=%s TreeSHA=%s WorkspaceDigest=%s", failingCP, originalHead, tree1, failingState.WorkspaceFingerprint)
		}
		amendedState := workspace.RecoveryState{
			HeadSHA:              amendedHead,
			DiffStat:             workspace.DiffStat{HeadSHA: amendedHead, TreeSHA: tree1},
			WorkspaceFingerprint: "fp-amended-head",
		}
		ws := &restoredGateTestWorkspace{
			retainedExecutionWorkspace: retainedExecutionWorkspace{
				fakeWorkspaceBackend: &fakeWorkspaceBackend{
					recoveryStates: []workspace.RecoveryState{amendedState},
				},
			},
			head:            amendedHead,
			tree:            tree1,
			finalizationErr: fmt.Errorf("%w: %s", checkpoint.ErrUnsafe, gateOut),
		}
		exec := &sourceCorrectionIterationExecution{
			restoredGateTestExecution: &restoredGateTestExecution{
				testExecution: &testExecution{
					recovery: tracker.NativeRecovery{
						Attempts: []tracker.NativeAttempt{
							{
								NativeRunData: tracker.NativeRunData{AttemptID: "att-old-other", Outcome: "failed"},
								Status:        "failed",
								Checkpoint:    &otherCP,
							},
							{
								NativeRunData: tracker.NativeRunData{AttemptID: "att-fail-1", Outcome: "failed"},
								Status:        "terminal",
								Checkpoint:    &failingCP,
							},
						},
					},
				},
			},
		}
		var delays []int
		run := newRun(t, ws, exec, 5, &delays)
		result := RunResult{TurnStarted: true, FinalState: FinalStateCompleted}

		_, continued, err := run.prepareAndHandleSourceRepair(t.Context(), t.Context(), t.Context(), &agentTurnExecution{
			turnCount:  1,
			turnResult: AgentTurnResult{ThreadID: "thread-amended-handoff", SessionID: "session-amended-handoff"},
		}, &result, nil)
		if err != nil || !continued {
			t.Fatalf("handoff amended-commit repair = (continued=%v, err=%v), want (true, nil)", continued, err)
		}
		if !slices.Equal(delays, []int{2}) {
			t.Fatalf("handoff amended-commit delays = %v, want [2]", delays)
		}
	})

	t.Run("ownership loss stops further edits", func(t *testing.T) {
		t.Parallel()
		ws := &restoredGateTestWorkspace{
			retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{}},
			head:                       "5555555555555555555555555555555555555555",
			tree:                       tree1,
			finalizationErr:            fmt.Errorf("%w: %s", checkpoint.ErrUnsafe, gateOut),
		}
		exec := &sourceCorrectionIterationExecution{
			restoredGateTestExecution: &restoredGateTestExecution{
				testExecution: &testExecution{},
				authorityErr:  ErrExecutionAuthorityUnavailable,
			},
		}
		var delays []int
		run := newRun(t, ws, exec, 1, &delays)
		result := RunResult{
			TurnStarted:  true,
			FinalState:   FinalStateCompleted,
			NativeChange: &NativeChange{Changed: true, ChangeID: "chg_1", VersionID: "ver_1", HeadSHA: ws.head},
		}

		_, continued, err := run.prepareAndHandleSourceRepair(t.Context(), t.Context(), t.Context(), &agentTurnExecution{
			turnCount:  1,
			turnResult: AgentTurnResult{ThreadID: "thread-1", SessionID: "session-1"},
		}, &result, nil)
		if continued || !errors.Is(err, ErrExecutionAuthorityUnavailable) {
			t.Fatalf("source repair after authority loss = (continued=%v, err=%v), want (false, ErrExecutionAuthorityUnavailable)", continued, err)
		}

		continued, err = run.handleInSessionReview(t.Context(), t.Context(), &agentTurnExecution{
			turnCount:  1,
			turnResult: AgentTurnResult{ThreadID: "thread-1", SessionID: "session-1"},
		}, &result)
		if continued || !errors.Is(err, ErrExecutionAuthorityUnavailable) || exec.prepareCalls != 0 {
			t.Fatalf("in-session review after authority loss = (continued=%v, err=%v, prepareCalls=%d), want (false, ErrExecutionAuthorityUnavailable, 0)", continued, err, exec.prepareCalls)
		}
	})
}

type restoredTurnRepairTestExecution struct {
	*restoredGateTestExecution
	prepareCalls      int
	prepareRefs       []tracker.NativeChangeReference
	prepareErr        error
	prepareFinishCall int
	sourceReviewCalls int
	change            NativeChange
	omitChange        bool
	stepReceipts      []tracker.NativeStepReceipt
}

func (e *restoredTurnRepairTestExecution) PrepareFinish(context.Context, string, string, *tracker.NativeTerminalFailure) error {
	e.prepareFinishCall++
	return nil
}

func (e *restoredTurnRepairTestExecution) PrepareSourceIteration(_ context.Context, ref tracker.NativeChangeReference) error {
	e.prepareCalls++
	e.prepareRefs = append(e.prepareRefs, ref)
	return e.prepareErr
}

func (e *restoredTurnRepairTestExecution) SourceReview(context.Context) (NativeChange, error) {
	e.sourceReviewCalls++
	if e.omitChange {
		return NativeChange{}, nil
	}
	return e.change, nil
}

func (e *restoredTurnRepairTestExecution) RecordStep(_ context.Context, receipt tracker.NativeStepReceipt) error {
	e.stepReceipts = append(e.stepReceipts, receipt)
	return nil
}

func (e *restoredTurnRepairTestExecution) LoadStep(context.Context, tracker.NativeStepReceipt) (tracker.NativeStepReceipt, error) {
	return tracker.NativeStepReceipt{}, nil
}

func (e *restoredTurnRepairTestExecution) PhaseReceipts(context.Context, string) (*tracker.NativePhaseContinuation, error) {
	return nil, nil
}

type restoredTurnRepairWorkspace struct {
	retainedExecutionWorkspace
	head            string
	tree            string
	finalizationErr error
	afterRunCalls   int
	reviewCommands  []string
	reviewHeads     []string
	runReviewCmd    func(head string) (gate.CommandResult, error)
}

func (w *restoredTurnRepairWorkspace) AfterRun(_ context.Context, _ workspace.Info, _ workspace.Issue) {
	w.afterRunCalls++
}

func (w *restoredTurnRepairWorkspace) FinalizeNativeWork(context.Context, workspace.Info, workspace.Issue, func(context.Context) error) (string, error) {
	if w.finalizationErr != nil {
		return "", w.finalizationErr
	}
	return "", nil
}

func (w *restoredTurnRepairWorkspace) PreserveIssue(context.Context, workspace.Issue) (workspace.Preservation, error) {
	return workspace.Preservation{Preserved: true}, nil
}

func (w *restoredTurnRepairWorkspace) Head(context.Context, workspace.Info, workspace.Issue) (string, error) {
	return w.head, nil
}

func (w *restoredTurnRepairWorkspace) ItemPhaseHead(context.Context, workspace.Info, workspace.Issue) (string, string, error) {
	return w.head, w.tree, nil
}

func (w *restoredTurnRepairWorkspace) VerifyReviewTree(context.Context, workspace.Info, workspace.Issue) error {
	return nil
}

func (w *restoredTurnRepairWorkspace) RecoveryState(context.Context, workspace.Info, workspace.Issue) (workspace.RecoveryState, error) {
	return workspace.RecoveryState{
		HeadSHA:              w.head,
		WorkspaceFingerprint: "digest-" + w.tree,
		DiffStat:             workspace.DiffStat{TreeSHA: w.tree},
	}, nil
}

func (w *restoredTurnRepairWorkspace) RunReviewCommand(_ context.Context, _ workspace.Info, _ workspace.Issue, command string) (gate.CommandResult, error) {
	w.reviewCommands = append(w.reviewCommands, command)
	w.reviewHeads = append(w.reviewHeads, w.head)
	if w.runReviewCmd != nil {
		return w.runReviewCmd(w.head)
	}
	return gate.CommandResult{Command: command, ExitCode: 0, HeadSHA: w.head, TreeSHA: w.tree}, nil
}

type restoredTurnRepairAgent struct {
	calls   int
	prompts []string
	onTurn  func(req AgentTurnRequest) (string, error)
}

func (a *restoredTurnRepairAgent) RunTurn(_ context.Context, req AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
	a.calls++
	a.prompts = append(a.prompts, req.Prompt)
	msg := "repaired\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"
	if a.onTurn != nil {
		var err error
		msg, err = a.onTurn(req)
		if err != nil {
			return AgentTurnResult{}, err
		}
	}
	if update != nil {
		_ = update(AgentUpdate{Type: AgentUpdateMessageDelta, ItemID: "msg-1", Delta: msg})
	}
	return AgentTurnResult{ThreadID: "thread-repair", SessionID: "session-repair"}, nil
}

func TestRestoredTurnReviewSourceRepair(t *testing.T) {
	t.Parallel()
	const (
		head1   = "1111111111111111111111111111111111111111"
		tree1   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		head2   = "2222222222222222222222222222222222222222"
		tree2   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		gateOut = "internal/example/search_test.go:168:5: File is not properly formatted (gofmt)"
		doneMsg = "done\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"
	)

	newRunnerEnv := func(t *testing.T, ws *restoredTurnRepairWorkspace, exec *restoredTurnRepairTestExecution, agent *restoredTurnRepairAgent) (*Runner, *fakeSessionStore) {
		t.Helper()
		cfg := config.Config{
			Gate: gate.Config{
				Kind:            gate.KindCommand,
				Run:             "make pr-gate",
				SecurityAudit:   gate.SecurityAuditConfig{Enabled: false},
				AutomatedReview: gate.AutomatedReviewOff,
				Validator:       gate.ValidatorConfig{Enabled: false},
			},
		}
		st := &fakeSessionStore{sessionID: 1}
		r, err := NewRunner(Dependencies{
			Workflow:     config.Workflow{Config: cfg, Prompt: "Complete the issue"},
			Workspace:    ws,
			AgentBackend: agent,
			Store:        st,
			Logger:       slog.New(slog.DiscardHandler),
		})
		if err != nil {
			t.Fatal(err)
		}
		return r, st
	}

	recoveryWithRestoredTurn := func() tracker.NativeRecovery {
		const policyID = "pol_test"
		rec := tracker.NativeRecovery{
			Issue: tracker.NativeIssue{
				State: "In Progress",
			},
			Lease: tracker.NativeLease{
				PolicyID: policyID,
			},
		}
		reviewState := tracker.NativeStepReviewState(rec)
		completedAt := time.Now().UTC().Add(-time.Minute)
		rec.Attempts = []tracker.NativeAttempt{
			{
				Status: "interrupted",
				Checkpoint: &tracker.NativeCheckpoint{
					Availability:    "available",
					HeadSHA:         head1,
					TreeSHA:         tree1,
					WorkspaceDigest: "digest-" + tree1,
					WorktreeState:   "clean",
					Storage:         "local_only",
					Resume:          "fresh_checkout",
				},
				NativeRunData: tracker.NativeRunData{
					AttemptID:      "att_prior",
					CompletionBody: doneMsg,
					Steps: []tracker.NativeStepReceipt{
						{
							Step:           "agent_turn",
							CompletedAt:    completedAt,
							PolicyID:       policyID,
							ReviewState:    reviewState,
							CompletionBody: doneMsg,
							Source: tracker.NativeCheckpoint{
								Availability:    "available",
								HeadSHA:         head1,
								TreeSHA:         tree1,
								WorkspaceDigest: "digest-" + tree1,
								WorktreeState:   "clean",
							},
						},
					},
				},
			},
		}
		return rec
	}

	t.Run("gate failure on restored turn without phase source repairs in-session and reviews once per head", func(t *testing.T) {
		t.Parallel()
		wsDir := t.TempDir()
		ws := &restoredTurnRepairWorkspace{
			retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{
				info: workspace.Info{Path: wsDir, Branch: "detent/issue-2565"},
			}},
			head: head1,
			tree: tree1,
		}
		exec := &restoredTurnRepairTestExecution{
			restoredGateTestExecution: &restoredGateTestExecution{
				testExecution: &testExecution{recovery: recoveryWithRestoredTurn()},
			},
			change: NativeChange{Changed: true, ChangeID: "chg_2565", VersionID: "ver_1", HeadSHA: head1},
		}
		afterRunBeforeRepair := -1
		agent := &restoredTurnRepairAgent{
			onTurn: func(AgentTurnRequest) (string, error) {
				afterRunBeforeRepair = ws.afterRunCalls
				ws.head = head2
				ws.tree = tree2
				exec.change = NativeChange{Changed: true, ChangeID: "chg_2565", VersionID: "ver_2", HeadSHA: head2}
				return doneMsg, nil
			},
		}
		ws.runReviewCmd = func(head string) (gate.CommandResult, error) {
			if head == head1 {
				return gate.CommandResult{Command: "make pr-gate", ExitCode: 2, Output: gateOut, HeadSHA: head1, TreeSHA: tree1}, nil
			}
			return gate.CommandResult{Command: "make pr-gate", ExitCode: 0, HeadSHA: head2, TreeSHA: tree2}, nil
		}

		r, st := newRunnerEnv(t, ws, exec, agent)
		res, err := r.Run(t.Context(), RunRequest{
			Mode:      RunModeImplement,
			Issue:     connector.Issue{ID: "wi_2565", Identifier: "prj_example#2565", Title: "Quick search"},
			Execution: exec,
		})
		if err != nil {
			t.Fatalf("Run() error = %v, want nil", err)
		}
		if st.startCalls != 2 || st.finishCalls != 2 {
			t.Fatalf("session lifecycle calls = (start=%d, finish=%d), want (2, 2)", st.startCalls, st.finishCalls)
		}
		if res.FinalState != FinalStateCompleted || !res.sourceReviewed {
			t.Fatalf("Run() result = (FinalState=%q, sourceReviewed=%v), want (completed, true)", res.FinalState, res.sourceReviewed)
		}
		if agent.calls != 1 {
			t.Fatalf("agent calls = %d, want 1", agent.calls)
		}
		if !strings.Contains(agent.prompts[0], gateOut) {
			t.Fatalf("repair prompt missing gate output %q:\n%s", gateOut, agent.prompts[0])
		}
		if afterRunBeforeRepair != 0 {
			t.Fatalf("AfterRun ran %d times before repair turn, want 0", afterRunBeforeRepair)
		}
		if ws.afterRunCalls != 1 {
			t.Fatalf("AfterRun calls = %d, want 1", ws.afterRunCalls)
		}
		wantRef := tracker.NativeChangeReference{ChangeID: "chg_2565", VersionID: "ver_1", HeadSHA: head1}
		if exec.prepareCalls != 1 || len(exec.prepareRefs) != 1 || exec.prepareRefs[0] != wantRef {
			t.Fatalf("PrepareSourceIteration = (%d, %+v), want (1, [%+v])", exec.prepareCalls, exec.prepareRefs, wantRef)
		}
		if !slices.Equal(ws.reviewHeads, []string{head1, head2}) {
			t.Fatalf("review gate heads = %v, want [%s %s]", ws.reviewHeads, head1, head2)
		}
	})

	t.Run("clean restored turn without phase source reviews exactly once without calling agent", func(t *testing.T) {
		t.Parallel()
		wsDir := t.TempDir()
		ws := &restoredTurnRepairWorkspace{
			retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{
				info: workspace.Info{Path: wsDir, Branch: "detent/issue-2565"},
			}},
			head: head1,
			tree: tree1,
		}
		exec := &restoredTurnRepairTestExecution{
			restoredGateTestExecution: &restoredGateTestExecution{
				testExecution: &testExecution{recovery: recoveryWithRestoredTurn()},
			},
			change: NativeChange{Changed: true, ChangeID: "chg_2565", VersionID: "ver_1", HeadSHA: head1},
		}
		agent := &restoredTurnRepairAgent{}
		r, st := newRunnerEnv(t, ws, exec, agent)
		res, err := r.Run(t.Context(), RunRequest{
			Mode:      RunModeImplement,
			Issue:     connector.Issue{ID: "wi_2565", Identifier: "prj_example#2565", Title: "Quick search"},
			Execution: exec,
		})
		if err != nil {
			t.Fatalf("Run() error = %v, want nil", err)
		}
		if st.startCalls != 1 || st.finishCalls != 1 {
			t.Fatalf("session lifecycle calls = (start=%d, finish=%d), want (1, 1)", st.startCalls, st.finishCalls)
		}
		if res.FinalState != FinalStateCompleted || !res.sourceReviewed {
			t.Fatalf("Run() result = (FinalState=%q, sourceReviewed=%v), want (completed, true)", res.FinalState, res.sourceReviewed)
		}
		if agent.calls != 0 {
			t.Fatalf("agent calls = %d, want 0", agent.calls)
		}
		if !slices.Equal(ws.reviewHeads, []string{head1}) {
			t.Fatalf("review gate heads = %v, want [%s]", ws.reviewHeads, head1)
		}
		if ws.afterRunCalls != 1 {
			t.Fatalf("AfterRun calls = %d, want 1", ws.afterRunCalls)
		}
	})

	t.Run("pre-review finalization failure without phase source falls through without AfterRun", func(t *testing.T) {
		t.Parallel()
		ws := &restoredTurnRepairWorkspace{
			retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{}},
			head:                       head1,
			tree:                       tree1,
			finalizationErr:            fmt.Errorf("%w: %s", checkpoint.ErrUnsafe, gateOut),
		}
		exec := &restoredTurnRepairTestExecution{
			restoredGateTestExecution: &restoredGateTestExecution{testExecution: &testExecution{}},
		}
		agent := &restoredTurnRepairAgent{}
		r, st := newRunnerEnv(t, ws, exec, agent)
		reviewSource := func(context.Context, *RunResult, *retainedReviewWorkspace) (string, error) { return "", nil }
		run := &runnerRun{
			r:              r,
			workflow:       config.Workflow{Config: config.Default(), Prompt: "Complete the issue"},
			mode:           RunModeImplement,
			runWorkspace:   ws,
			info:           workspace.Info{Path: t.TempDir(), Branch: "detent/issue-2565"},
			workspaceIssue: workspace.Issue{ID: "wi_2565", Identifier: "prj_example#2565"},
			turnRecovery:   &tracker.NativeAttempt{NativeRunData: tracker.NativeRunData{AttemptID: "att_prior", CompletionBody: doneMsg}},
			startedAt:      time.Now().UTC(),
			req: RunRequest{
				Mode:         RunModeImplement,
				Issue:        connector.Issue{ID: "wi_2565", Identifier: "prj_example#2565"},
				Execution:    exec,
				reviewSource: reviewSource,
			},
		}
		res, handled, err := run.tryRestoredSourceFinalization(t.Context())
		if err != nil || handled || res.FinalState != "" {
			t.Fatalf("tryRestoredSourceFinalization() = (%+v, handled=%v, err=%v), want fallthrough (zero, false, nil)", res, handled, err)
		}
		if ws.afterRunCalls != 0 {
			t.Fatalf("AfterRun calls = %d, want 0", ws.afterRunCalls)
		}
		if run.req.restoredTurnFinalization || !run.afterRunPending || run.req.reviewSource == nil {
			t.Fatalf("unexpected fallthrough state: restoredTurnFinalization=%v afterRunPending=%v reviewSourceNil=%v", run.req.restoredTurnFinalization, run.afterRunPending, run.req.reviewSource == nil)
		}
		if !strings.Contains(run.promptOptions.PriorAttempt.Reason, gateOut) {
			t.Fatalf("PriorAttempt.Reason = %q, want %q", run.promptOptions.PriorAttempt.Reason, gateOut)
		}
		if st.startCalls != 1 || st.finishCalls != 1 {
			t.Fatalf("session lifecycle calls = (start=%d, finish=%d), want (1, 1)", st.startCalls, st.finishCalls)
		}
	})

	t.Run("no_change_needed base-moved feedback repairs with empty IDs and exact head", func(t *testing.T) {
		t.Parallel()
		ws := &restoredTurnRepairWorkspace{
			retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{}},
			head:                       head1,
			tree:                       tree1,
		}
		exec := &restoredTurnRepairTestExecution{
			restoredGateTestExecution: &restoredGateTestExecution{testExecution: &testExecution{}},
		}
		agent := &restoredTurnRepairAgent{}
		r, st := newRunnerEnv(t, ws, exec, agent)
		reviewSource := func(_ context.Context, res *RunResult, _ *retainedReviewWorkspace) (string, error) {
			res.NativeChange = &NativeChange{
				HeadSHA:     head1,
				VersionCode: workspace.LandRefusalBaseMoved,
				NoChange:    &tracker.NativeNoChangeCompletion{VerifiedSHA: head1},
			}
			res.sourceReviewed = true
			return "base branch moved before no-change verification", nil
		}
		run := &runnerRun{
			r:              r,
			workflow:       config.Workflow{Config: config.Default(), Prompt: "Complete the issue"},
			mode:           RunModeImplement,
			runWorkspace:   ws,
			info:           workspace.Info{Path: t.TempDir(), Branch: "detent/issue-2565"},
			workspaceIssue: workspace.Issue{ID: "wi_2565", Identifier: "prj_example#2565"},
			turnRecovery:   &tracker.NativeAttempt{NativeRunData: tracker.NativeRunData{AttemptID: "att_prior", CompletionBody: doneMsg}},
			startedAt:      time.Now().UTC(),
			req: RunRequest{
				Mode:         RunModeImplement,
				Issue:        connector.Issue{ID: "wi_2565", Identifier: "prj_example#2565"},
				Execution:    exec,
				reviewSource: reviewSource,
			},
		}
		res, handled, err := run.tryRestoredSourceFinalization(t.Context())
		if err != nil || handled || res.FinalState != "" || res.sourceReviewed {
			t.Fatalf("tryRestoredSourceFinalization() = (%+v, handled=%v, err=%v), want fallthrough (zero, false, nil)", res, handled, err)
		}
		wantRef := tracker.NativeChangeReference{HeadSHA: head1}
		if exec.prepareCalls != 1 || len(exec.prepareRefs) != 1 || exec.prepareRefs[0] != wantRef {
			t.Fatalf("PrepareSourceIteration = (%d, %+v), want (1, [%+v])", exec.prepareCalls, exec.prepareRefs, wantRef)
		}
		if ws.afterRunCalls != 0 {
			t.Fatalf("AfterRun calls = %d, want 0", ws.afterRunCalls)
		}
		if st.startCalls != 1 || st.finishCalls != 1 {
			t.Fatalf("session lifecycle calls = (start=%d, finish=%d), want (1, 1)", st.startCalls, st.finishCalls)
		}
	})

	t.Run("unpublished VersionError with empty ChangeID repairs in session", func(t *testing.T) {
		t.Parallel()
		ws := &restoredTurnRepairWorkspace{
			retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{}},
			head:                       head1,
			tree:                       tree1,
		}
		exec := &restoredTurnRepairTestExecution{
			restoredGateTestExecution: &restoredGateTestExecution{testExecution: &testExecution{}},
		}
		agent := &restoredTurnRepairAgent{}
		r, st := newRunnerEnv(t, ws, exec, agent)
		reviewSource := func(_ context.Context, res *RunResult, _ *retainedReviewWorkspace) (string, error) {
			res.NativeChange = &NativeChange{
				VersionError: `checkpoint could not be safely published: excluded source path ".env"`,
				VersionCode:  "invalid_request",
			}
			res.sourceReviewed = true
			return "", failedStep("validation", &workspace.ValidationError{
				Stage:  gate.StageSourceFinalization,
				Result: gate.CommandResult{Stage: gate.StageSourceFinalization, Command: "make check-fast", ExitCode: 2, HeadSHA: head1, Output: gateOut},
				Output: gateOut,
				Err:    errors.New("exit status 2"),
			})
		}
		run := &runnerRun{
			r:              r,
			workflow:       config.Workflow{Config: config.Default(), Prompt: "Complete the issue"},
			mode:           RunModeImplement,
			runWorkspace:   ws,
			info:           workspace.Info{Path: t.TempDir(), Branch: "detent/issue-2565"},
			workspaceIssue: workspace.Issue{ID: "wi_2565", Identifier: "prj_example#2565"},
			turnRecovery:   &tracker.NativeAttempt{NativeRunData: tracker.NativeRunData{AttemptID: "att_prior", CompletionBody: doneMsg}},
			startedAt:      time.Now().UTC(),
			req: RunRequest{
				Mode:         RunModeImplement,
				Issue:        connector.Issue{ID: "wi_2565", Identifier: "prj_example#2565"},
				Execution:    exec,
				reviewSource: reviewSource,
			},
		}
		res, handled, err := run.tryRestoredSourceFinalization(t.Context())
		if err != nil || handled || res.FinalState != "" || res.sourceReviewed {
			t.Fatalf("tryRestoredSourceFinalization() = (%+v, handled=%v, err=%v), want fallthrough (zero, false, nil)", res, handled, err)
		}
		wantRef := tracker.NativeChangeReference{}
		if exec.prepareCalls != 1 || len(exec.prepareRefs) != 1 || exec.prepareRefs[0] != wantRef {
			t.Fatalf("PrepareSourceIteration = (%d, %+v), want (1, [%+v])", exec.prepareCalls, exec.prepareRefs, wantRef)
		}
		if ws.afterRunCalls != 0 {
			t.Fatalf("AfterRun calls = %d, want 0", ws.afterRunCalls)
		}
		if st.startCalls != 1 || st.finishCalls != 1 {
			t.Fatalf("session lifecycle calls = (start=%d, finish=%d), want (1, 1)", st.startCalls, st.finishCalls)
		}
	})

	failCases := []struct {
		name            string
		prepareErr      error
		omitChange      bool
		cancelCtx       bool
		authorityErr    error
		wantPrepareCall int
	}{
		{name: "prepare_source_iteration_error", prepareErr: errors.New("iteration rejected"), wantPrepareCall: 1},
		{name: "missing_change_reference", omitChange: true, wantPrepareCall: 0},
		{name: "canceled_context", cancelCtx: true, wantPrepareCall: 0},
		{name: "phase_authority_superseded", authorityErr: ErrExecutionAuthorityUnavailable, wantPrepareCall: 0},
	}
	for _, tc := range failCases {
		t.Run("fail_closed/"+tc.name, func(t *testing.T) {
			t.Parallel()
			ws := &restoredTurnRepairWorkspace{
				retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{}},
				head:                       head1,
				tree:                       tree1,
			}
			exec := &restoredTurnRepairTestExecution{
				restoredGateTestExecution: &restoredGateTestExecution{
					testExecution: &testExecution{},
					authorityErr:  tc.authorityErr,
				},
				prepareErr: tc.prepareErr,
				omitChange: tc.omitChange,
				change:     NativeChange{Changed: true, ChangeID: "chg_2565", VersionID: "ver_1", HeadSHA: head1},
			}
			agent := &restoredTurnRepairAgent{}
			r, st := newRunnerEnv(t, ws, exec, agent)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			gateErr := failedStep("validation", &workspace.ValidationError{
				Stage:  workspace.ValidationStageSourceFinalization,
				Result: gate.CommandResult{Command: "make pr-gate", ExitCode: 2, Output: gateOut, HeadSHA: head1},
				Output: gateOut,
				Err:    errors.New("exit status 2"),
			})
			reviewSource := func(_ context.Context, res *RunResult, _ *retainedReviewWorkspace) (string, error) {
				if !tc.omitChange {
					c := exec.change
					res.NativeChange = &c
				}
				if tc.cancelCtx {
					cancel()
				}
				return "", gateErr
			}
			run := &runnerRun{
				r:              r,
				workflow:       config.Workflow{Config: config.Default(), Prompt: "Complete the issue"},
				mode:           RunModeImplement,
				runWorkspace:   ws,
				info:           workspace.Info{Path: t.TempDir(), Branch: "detent/issue-2565"},
				workspaceIssue: workspace.Issue{ID: "wi_2565", Identifier: "prj_example#2565"},
				turnRecovery:   &tracker.NativeAttempt{NativeRunData: tracker.NativeRunData{AttemptID: "att_prior", CompletionBody: doneMsg}},
				startedAt:      time.Now().UTC(),
				req: RunRequest{
					Mode:          RunModeImplement,
					Issue:         connector.Issue{ID: "wi_2565", Identifier: "prj_example#2565"},
					Execution:     exec,
					phaseReceipts: tc.authorityErr != nil,
					reviewSource:  reviewSource,
				},
			}
			res, handled, err := run.tryRestoredSourceFinalization(ctx)
			if !handled || err == nil {
				t.Fatalf("tryRestoredSourceFinalization() = (handled=%v, err=%v), want (true, non-nil)", handled, err)
			}
			if res.sourceReviewed {
				t.Fatal("result.sourceReviewed = true on failed repair handoff, want false")
			}
			if ws.afterRunCalls != 0 {
				t.Fatalf("AfterRun calls = %d, want 0 (workspace must be preserved on fail-closed)", ws.afterRunCalls)
			}
			if exec.prepareCalls != tc.wantPrepareCall {
				t.Fatalf("PrepareSourceIteration calls = %d, want %d", exec.prepareCalls, tc.wantPrepareCall)
			}
			if st.startCalls != 1 || st.finishCalls != 1 {
				t.Fatalf("session lifecycle calls = (start=%d, finish=%d), want (1, 1)", st.startCalls, st.finishCalls)
			}
		})
	}
}
