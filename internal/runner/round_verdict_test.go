package runner

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/progresscheck"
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
		name           string
		phase          string
		feedback       string
		result         RunResult
		runErr         error
		llmResponse    string
		wantAction     string
		wantNextPhase  string
		wantPhasesLine string
	}{
		{
			name:           "project gate failure with stale blocked message continues in implement",
			phase:          "project_gate",
			result:         RunResult{FinalMessage: blockedMessage},
			runErr:         errors.New("check-landing exited 2"),
			llmResponse:    `{"action":"human_action","next_phase":"","reason":"No continuation phase is available.","human_action":"Please fix check-landing?"}`,
			wantAction:     progresscheck.RoundContinue,
			wantNextPhase:  "implement",
			wantPhasesLine: "Available phases: implement\nNew human question allowed: false\n",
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
			llmResponse:    `{"action":"human_action","next_phase":"","reason":"Ask human.","human_action":"Should we add a test?"}`,
			wantAction:     progresscheck.RoundContinue,
			wantNextPhase:  "implement",
			wantPhasesLine: "Available phases: implement\nNew human question allowed: false\n",
		},
		{
			name:  "native change error with nil runErr cannot ask human",
			phase: "implement",
			result: RunResult{
				FinalMessage: blockedMessage,
				NativeChange: &NativeChange{HeadSHA: head, Error: "publication failed"},
			},
			llmResponse:    `{"action":"human_action","next_phase":"","reason":"Ask human.","human_action":"Should we retry?"}`,
			wantAction:     progresscheck.RoundContinue,
			wantNextPhase:  "implement",
			wantPhasesLine: "Available phases: implement\nNew human question allowed: false\n",
		},
		{
			name:  "native change version error surfaces refusal findings and continues in implement",
			phase: "project_gate",
			result: RunResult{
				FinalMessage: blockedMessage,
				NativeChange: &NativeChange{HeadSHA: head, VersionError: "checkpoint could not be safely published: possible credential in selected content"},
			},
			llmResponse:    `{"action":"continue","next_phase":"implement","reason":"Remove credential fixture."}`,
			wantAction:     progresscheck.RoundContinue,
			wantNextPhase:  "implement",
			wantPhasesLine: "checkpoint could not be safely published: possible credential in selected content",
		},
		{
			name:           "genuine blocked human action in implement stays human_action",
			phase:          "implement",
			result:         RunResult{FinalMessage: blockedMessage},
			llmResponse:    `{"action":"human_action","next_phase":"","reason":"Needs human choice.","human_action":"Should we proceed?"}`,
			wantAction:     progresscheck.RoundHumanAction,
			wantNextPhase:  "",
			wantPhasesLine: "Available phases: \nNew human question allowed: true\n",
		},
		{
			name:           "no-progress error in implement with prior evidence still permits human question",
			phase:          "implement",
			feedback:       "turn_review_deadline: prior round summary",
			result:         RunResult{},
			runErr:         &progresscheck.NoProgressError{Evidence: progresscheck.ToolLoopEvidence{Repeats: 3, Period: 1}},
			llmResponse:    `{"action":"human_action","next_phase":"","reason":"Contradictory requirements.","human_action":"Which behavior is required?"}`,
			wantAction:     progresscheck.RoundHumanAction,
			wantNextPhase:  "",
			wantPhasesLine: "Available phases: implement\nNew human question allowed: true\n",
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
			assessment, input, err := r.assessRound(t.Context(), exec, req, ws, workspace.Info{}, workspace.Issue{}, tc.phase, tc.feedback, tc.result, tc.runErr, false)
			if err != nil {
				t.Fatalf("assessRound() error = %v", err)
			}
			if !strings.Contains(agent.prompt, tc.wantPhasesLine) {
				t.Fatalf("prompt missing %q:\n%s", tc.wantPhasesLine, agent.prompt)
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
			if got := isSourceFixableFinalizationError(tc.err); got != tc.want {
				t.Fatalf("isSourceFixableFinalizationError(%v) = %t, want %t", tc.err, got, tc.want)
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

	var result RunResult
	applyRoundHumanAction(&result, progresscheck.RoundAssessment{Action: progresscheck.RoundBlocked, Reason: "Same failure repeated on unchanged tree."})
	if !strings.Contains(result.FinalMessage, "Same failure repeated on unchanged tree.") {
		t.Fatalf("expected blocked reason in FinalMessage, got %q", result.FinalMessage)
	}
}

func TestRoundVerdict(t *testing.T) {
	t.Parallel()
	t.Run("assess_never_blocks_on_machine_or_review_failure", testAssessRoundNeverBlocksOnMachineOrReviewFailure)
	t.Run("is_source_fixable_finalization_error", testIsSourceFixableFinalizationError)
	t.Run("format_attempt_history_and_blocked_detail", testFormatAttemptHistoryAndBlockedDetail)
	t.Run("repeated_no_change_refusal_across_base_updates", testRepeatedNoChangeRefusalAcrossBaseUpdates)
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
	_, first, err := r.assessRound(t.Context(), execution, req, ws, workspace.Info{}, workspace.Issue{}, "implement", "", result, nil, true)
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
	assessment, later, err := r.assessRound(t.Context(), execution, req, ws, workspace.Info{}, workspace.Issue{}, "implement", "", result, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if later.HeadSHA != laterBase || later.TreeSHA != laterTree || later.FailureSignature != first.FailureSignature {
		t.Fatalf("later refusal lost its identity on the newer source: %+v", later)
	}
	if !strings.Contains(agent.prompt, "Repeated no-change base freshness refusal.") || assessment.Action != progresscheck.RoundBlocked || later.Action != progresscheck.RoundBlocked {
		t.Fatalf("judge did not receive repeated refusal evidence or could not stop the round: %+v\n%s", later, agent.prompt)
	}
}
