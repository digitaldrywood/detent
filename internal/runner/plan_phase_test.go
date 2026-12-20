package runner

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/budget"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner/approvedinputs"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type planLimitsExecution struct {
	recordingUsageExecution
	requirement providercapacity.Requirement
}

func (*planLimitsExecution) StartPhased(context.Context, tracker.NativeExecutionIdentity) error {
	return nil
}

func (e *planLimitsExecution) SetPhaseProvider(_ context.Context, requirement providercapacity.Requirement) error {
	e.requirement = requirement
	return nil
}

type publishedChangePlanExecution struct {
	phaseCompletionExecution
	step tracker.NativeStepReceipt
}

func (e *publishedChangePlanExecution) StartPhased(ctx context.Context, identity tracker.NativeExecutionIdentity) error {
	return e.Start(ctx, identity)
}

func (*publishedChangePlanExecution) SetPhaseProvider(context.Context, providercapacity.Requirement) error {
	return errors.New("provider requested before human plan approval")
}

func (e *publishedChangePlanExecution) RecordStep(_ context.Context, step tracker.NativeStepReceipt) error {
	e.step = step
	return nil
}

type publishedChangePlanWorkspace struct {
	*fakeWorkspaceBackend
	head, tree string
}

func (w *publishedChangePlanWorkspace) ItemPhaseHead(context.Context, workspace.Info, workspace.Issue) (string, string, error) {
	return w.head, w.tree, nil
}

func (w *publishedChangePlanWorkspace) PushItemPhase(ctx context.Context, info workspace.Info, _ workspace.Issue, authorize func(context.Context) error) (string, string, string, error) {
	return info.PublishBranch(), w.head, w.tree, authorize(ctx)
}

func TestPublishedChangeRecoveryRequiresHumanPlanApproval(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		plan                 *tracker.NativePlanState
		uncertainPublication bool
	}{
		{name: "unapproved draft", plan: &tracker.NativePlanState{Draft: "Implement the requested change."}},
		{name: "pending publication cannot skip approval", plan: &tracker.NativePlanState{Draft: "Implement the requested change."}, uncertainPublication: true},
		{name: "missing plan decision fails closed"},
		{name: "approval does not bypass uncertain publication", uncertainPublication: true, plan: &tracker.NativePlanState{
			Draft: "Implement the requested change.", Answer: "Approve plan", AnswerID: "answer_approved", AnswerAttemptID: "attempt_prior",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			head, tree := strings.Repeat("a", 40), strings.Repeat("b", 40)
			change := tracker.NativeChangeReference{VersionID: "version_published", HeadSHA: head}
			recovery := tracker.NativeRecovery{Lease: tracker.NativeLease{ID: "lease_replacement", FencingToken: 2}, Change: &change}
			if tc.uncertainPublication {
				recovery.Attempts = []tracker.NativeAttempt{{
					NativeRunData: tracker.NativeRunData{AttemptID: "attempt_prior"},
					Checkpoint:    &tracker.NativeCheckpoint{ExternalEffect: "pr_create", EffectState: "pending", HeadSHA: head},
				}}
			}
			execution := &publishedChangePlanExecution{phaseCompletionExecution: phaseCompletionExecution{phaseCheckoutExecution: phaseCheckoutExecution{
				testExecution: &testExecution{recovery: recovery},
				continuation:  tracker.NativePhaseContinuation{Plan: tc.plan},
				publishedSource: workspace.ChangeSource{Version: tracker.ChangeVersion{
					ID: change.VersionID, ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: head},
				}},
			}}}
			workspaceBackend := &publishedChangePlanWorkspace{
				fakeWorkspaceBackend: &fakeWorkspaceBackend{
					info:           workspace.Info{Path: t.TempDir(), Branch: "detent/example"},
					recoveryStates: []workspace.RecoveryState{{HeadSHA: head}},
				},
				head: head, tree: tree,
			}
			agent := &fakeCodexClient{}
			cfg := config.Default()
			cfg.Plan = gate.PlanConfig{Enabled: true, Review: gate.PlanReviewHuman}
			r, err := NewRunner(Dependencies{
				Workspace: workspaceBackend, ProcessSource: emptyProcessSource, AgentBackend: agent,
				Workflow: config.Workflow{Config: cfg, Prompt: "Complete the issue"},
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := r.Run(t.Context(), RunRequest{Mode: RunModeImplement, Issue: connector.Issue{ID: "example", Identifier: "EX-1"}, Execution: execution})
			if agent.calls != 0 || result.TurnStarted {
				t.Fatalf("implementation started without approval: calls=%d result=%+v", agent.calls, result)
			}
			if tc.plan == nil {
				if err == nil || !strings.Contains(err.Error(), "human plan approval is unavailable") || workspaceBackend.created {
					t.Fatalf("missing plan decision reached checkout: created=%t error=%v", workspaceBackend.created, err)
				}
				return
			}
			if tc.plan.AnswerID != "" {
				if !errors.Is(err, ErrNativeRecoveryRequired) || execution.publication.Phase != "plan" {
					t.Fatalf("approval skipped source reconciliation: receipt=%s error=%v", execution.publication.Phase, err)
				}
				return
			}
			if err != nil || result.Output != RunOutputPlanApprovalWait || !strings.Contains(result.FinalMessage, tracker.PlanApprovalQuestion) ||
				execution.step.Step != "plan" || execution.publication.Phase != "plan_draft" || execution.publication.HeadSHA != head ||
				workspaceBackend.createIssue.Source == nil || workspaceBackend.createIssue.Source.Version.ID != change.VersionID {
				t.Fatalf("published Change did not wait for approval: output=%s plan=%+v receipt=%+v error=%v", result.Output, execution.step, execution.publication, err)
			}
		})
	}
}

func TestPlanPhaseAgentEnforcesSessionLimits(t *testing.T) {
	for _, test := range []struct {
		name    string
		updates []AgentUpdate
		want    error
	}{
		{name: "draft token ceiling", updates: []AgentUpdate{{Type: AgentUpdateTokenUsage, Tokens: AgentTokenUsage{TotalTokens: 101}}}, want: ErrSessionTokenCeilingExceeded},
		{name: "draft memory ceiling", updates: []AgentUpdate{{Type: AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 1899}}}, want: ErrSessionMemoryCeilingExceeded},
		{name: "review accumulates draft tokens", updates: []AgentUpdate{
			{Type: AgentUpdateTokenUsage, Tokens: AgentTokenUsage{ThreadTotal: &AgentTokenCounts{TotalTokens: 60}}},
			{Type: AgentUpdateTokenUsage, Tokens: AgentTokenUsage{ThreadTotal: &AgentTokenCounts{TotalTokens: 41}}},
		}, want: ErrSessionTokenCeilingExceeded},
		{name: "review memory ceiling", updates: []AgentUpdate{
			{Type: AgentUpdateTokenUsage, Tokens: AgentTokenUsage{TotalTokens: 10}},
			{Type: AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 1899}},
		}, want: ErrSessionMemoryCeilingExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			turn := 0
			backend := &sessionLimitsBackend{duringTurn: func(_ AgentTurnRequest, emit AgentUpdateHandler) error {
				update := test.updates[turn]
				turn++
				return emit(update)
			}}
			workflow := config.Workflow{Config: config.Config{Agent: config.Agent{MaxSessionTokens: 100}}}
			r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: workflow,
				Workspace: &fakeWorkspaceBackend{info: workspace.Info{Path: dir}}, AgentBackend: backend})
			if err != nil {
				t.Fatal(err)
			}
			r.maxAgentRSSBytes, r.rssPollInterval = 512, time.Second
			r.processRSS = func(context.Context, procgroup.Identity) (uint64, error) { return 513, nil }
			execution := &planLimitsExecution{}
			_, runtime, _, _ := r.runtimeSnapshot()
			agent, _, err := r.planPhaseAgent(t.Context(), RunRequest{Execution: execution}, workflow, runtime, workspace.Info{Path: dir}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(test.updates) == 2 {
				if _, err := agent.NewSession().Turn(t.Context(), "Draft the plan."); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := agent.NewSession().Turn(t.Context(), "Finish the plan."); !errors.Is(err, test.want) {
				t.Fatalf("plan turn error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestPlanPhaseAgentAdmitsTheSelectedPlanner(t *testing.T) {
	dir := t.TempDir()
	checker := &fakeBudgetChecker{refusal: budget.Refusal{Code: budget.ReasonPerDayMaxUSD}}
	estimator := &fakeDispatchEstimator{}
	backend := &sessionLimitsBackend{}
	workflow := config.Workflow{Config: config.Config{Agent: config.Agent{}, Budget: config.Budget{BillingMode: config.BillingModeMetered}, Agents: config.Agents{Routes: []config.AgentRoute{
		{Name: "code", Role: RoleCode, Backend: "codex", Model: "implementation-model", Default: true},
		{Name: "plan", Role: RolePlan, Backend: "codex", Model: "planner-model", Default: true},
	}}}}
	r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: workflow,
		Workspace: &fakeWorkspaceBackend{info: workspace.Info{Path: dir}}, AgentBackend: backend,
		BudgetChecker: checker, DispatchEstimator: estimator})
	if err != nil {
		t.Fatal(err)
	}
	execution := &planLimitsExecution{}
	_, runtime, _, _ := r.runtimeSnapshot()
	agent, admission, err := r.planPhaseAgent(t.Context(), RunRequest{Execution: execution}, workflow, runtime, workspace.Info{Path: dir}, checker, estimator)
	if err == nil || admission.BudgetRefusal == nil || agent != nil || checker.model != "planner-model" || estimator.model != "planner-model" || execution.requirement.Role != "" {
		t.Fatalf("planner admission = %v, checked model %q, estimated model %q, provider %v", err, checker.model, estimator.model, execution.requirement)
	}
}

func TestPlanPhaseAgentHonorsConfiguredMaxTurns(t *testing.T) {
	dir := t.TempDir()
	var captured AgentTurnRequest
	backend := &sessionLimitsBackend{duringTurn: func(req AgentTurnRequest, emit AgentUpdateHandler) error {
		captured = req
		return emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: "plan draft"})
	}}
	workflow := config.Workflow{Config: config.Config{Agent: config.Agent{MaxTurns: 20}}}
	r, err := NewRunner(Dependencies{
		ProcessSource: emptyProcessSource,
		Workflow:      workflow,
		Workspace:     &fakeWorkspaceBackend{info: workspace.Info{Path: dir}},
		AgentBackend:  backend,
	})
	if err != nil {
		t.Fatal(err)
	}
	execution := &planLimitsExecution{}
	_, runtime, _, _ := r.runtimeSnapshot()
	agent, _, err := r.planPhaseAgent(t.Context(), RunRequest{Execution: execution}, workflow, runtime, workspace.Info{Path: dir}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agent.NewSession().Turn(t.Context(), "Draft the plan."); err != nil {
		t.Fatal(err)
	}
	if !captured.ReadOnly || captured.TextOnly || captured.MaxTurns != 20 {
		t.Fatalf("plan turn request = %+v, want ReadOnly=true TextOnly=false MaxTurns=20", captured)
	}
}

func TestPlanPhaseAgentReportsApprovedPricing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		startup budget.PricingTable
	}{
		{name: "built-in startup", startup: budget.DefaultPricingTable()},
		{name: "conflicting startup", startup: budget.PricingTable{"planner-model": {USDPerInputToken: 0.9}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			workflow := config.Workflow{Config: config.Config{Agents: config.Agents{Routes: []config.AgentRoute{
				{Name: "plan", Role: RolePlan, Backend: "codex", Model: "planner-model", Default: true},
			}}}}
			r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: workflow,
				Workspace: &fakeWorkspaceBackend{info: workspace.Info{Path: dir}}, AgentBackend: &approvedInputTestBackend{}, Pricing: tc.startup})
			if err != nil {
				t.Fatal(err)
			}
			execution := &planLimitsExecution{}
			ctx := approvedinputs.WithPricing(t.Context(), budget.PricingTable{"planner-model": {
				USDPerInputToken: 0.002, USDPerCachedInputToken: 0.0002, USDPerOutputToken: 0.02,
			}})
			_, runtime, _, _ := r.runtimeSnapshot()
			agent, _, err := r.planPhaseAgent(ctx, RunRequest{Execution: execution}, workflow, runtime, workspace.Info{Path: dir}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := agent.NewSession().Turn(ctx, "Draft the plan."); err != nil {
				t.Fatal(err)
			}
			if len(execution.entries) != 1 || math.Abs(execution.entries[0].CostEstimate-1.002) > 0.00000001 {
				t.Fatalf("Hub usage = %+v, want one approved estimate of 1.002", execution.entries)
			}
		})
	}
}

func TestPlanPhasePriorAttemptEvidence(t *testing.T) {
	head, tree := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, tc := range []struct {
		name           string
		attempts       []tracker.NativeAttempt
		discussion     []tracker.NativeComment
		wantSubstrings []string
		forbidSub      string
	}{
		{
			name: "prior planning session timeout feeds deadline evidence and scoping guidance",
			attempts: []tracker.NativeAttempt{{
				Status: "failed",
				NativeRunData: tracker.NativeRunData{
					AttemptID: "att-timeout-1",
					Outcome:   "failed",
					Identity:  &tracker.NativeExecutionIdentity{Role: RolePlan},
					TerminalFailure: &tracker.NativeTerminalFailure{
						Stage:      "provider_session",
						ErrorClass: FinalStateSessionDurationExceeded,
						Error:      "worker cancellation: deadline_exceeded (source: runner.agent_backend)",
					},
				},
			}},
			wantSubstrings: []string{
				"att-timeout-1",
				"deadline_exceeded",
				"previous planning attempt timed out",
				"Bound repository inspection",
			},
		},
		{
			name: "prior implementation timeout does not add planning-timeout guidance",
			attempts: []tracker.NativeAttempt{{
				Status: "failed",
				NativeRunData: tracker.NativeRunData{
					AttemptID: "att-impl-timeout-1",
					Outcome:   "failed",
					Identity:  &tracker.NativeExecutionIdentity{Role: RoleCode},
					TerminalFailure: &tracker.NativeTerminalFailure{
						Stage:      "provider_session",
						ErrorClass: FinalStateSessionDurationExceeded,
						Error:      "worker cancellation: deadline_exceeded (source: runner.agent_backend)",
					},
				},
			}},
			wantSubstrings: []string{"att-impl-timeout-1", "deadline_exceeded"},
			forbidSub:      "previous planning attempt timed out",
		},
		{
			name: "prior non-timeout failure surfaces history without timeout guidance",
			attempts: []tracker.NativeAttempt{{
				Status: "failed",
				NativeRunData: tracker.NativeRunData{
					AttemptID: "att-err-1",
					Outcome:   "failed",
					TerminalFailure: &tracker.NativeTerminalFailure{
						Stage:      "plan",
						ErrorClass: "plan",
						Error:      "planner did not produce an implementation plan",
					},
				},
			}},
			discussion:     []tracker.NativeComment{{Actor: tracker.Actor{Kind: "human", PrincipalID: "user_1"}, Body: "Focus only on internal/runner."}},
			wantSubstrings: []string{"att-err-1", "planner did not produce an implementation plan", "Focus only on internal/runner."},
			forbidSub:      "previous planning attempt timed out",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := &runnerRun{
				req: RunRequest{
					Execution: &testExecution{recovery: tracker.NativeRecovery{
						Attempts:   tc.attempts,
						Discussion: tc.discussion,
					}},
				},
				runWorkspace: &publishedChangePlanWorkspace{
					fakeWorkspaceBackend: &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}},
					head:                 head,
					tree:                 tree,
				},
			}
			prior := run.planPriorAttempt(t.Context())
			for _, want := range tc.wantSubstrings {
				if !strings.Contains(prior.Reason, want) {
					t.Fatalf("planPriorAttempt().Reason missing %q:\n%s", want, prior.Reason)
				}
			}
			if tc.forbidSub != "" && strings.Contains(prior.Reason, tc.forbidSub) {
				t.Fatalf("planPriorAttempt().Reason unexpectedly contained %q:\n%s", tc.forbidSub, prior.Reason)
			}
		})
	}
}

func TestPlanPhaseAgentRepairsOversizedOutput(t *testing.T) {
	withinLimit := strings.Repeat("p", 40<<10)
	oversized := strings.Repeat("a", (64<<10)+128)
	concise := "## Plan\n- Update internal/runner/plan_phase.go\n"

	for _, tc := range []struct {
		name           string
		initialOutput  string
		emitThreadID   string
		succeedOnCall  int
		wantCalls      int
		wantResumeID   string
		wantOutput     string
		wantErr        error
		wantPromptText string
	}{
		{
			name:          "accepts thorough plan up to 64 KiB without repair",
			initialOutput: withinLimit,
			wantCalls:     1,
			wantOutput:    withinLimit,
		},
		{
			name:           "resumes active session and succeeds with concise plan",
			initialOutput:  oversized,
			emitThreadID:   "thread-plan-1",
			succeedOnCall:  2,
			wantCalls:      2,
			wantResumeID:   "thread-plan-1",
			wantOutput:     strings.TrimSpace(concise),
			wantPromptText: "64 KiB",
		},
		{
			name:           "retries without resume handle and succeeds with concise plan",
			initialOutput:  oversized,
			succeedOnCall:  2,
			wantCalls:      2,
			wantOutput:     strings.TrimSpace(concise),
			wantPromptText: "Draft the plan.",
		},
		{
			name:           "repairs more than two oversized outputs then succeeds with concise plan",
			initialOutput:  oversized,
			emitThreadID:   "thread-plan-2",
			succeedOnCall:  4,
			wantCalls:      4,
			wantResumeID:   "thread-plan-2",
			wantOutput:     strings.TrimSpace(concise),
			wantPromptText: "64 KiB",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			var requests []AgentTurnRequest
			backend := &sessionLimitsBackend{duringTurn: func(req AgentTurnRequest, emit AgentUpdateHandler) error {
				requests = append(requests, req)
				if tc.emitThreadID != "" {
					if err := emit(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: tc.emitThreadID}); err != nil {
						return err
					}
				}
				if tc.succeedOnCall > 0 && len(requests) >= tc.succeedOnCall {
					return emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: concise})
				}
				return emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: tc.initialOutput})
			}}
			workflow := config.Workflow{Config: config.Config{Agent: config.Agent{MaxTurns: 10}}}
			r, err := NewRunner(Dependencies{
				ProcessSource: emptyProcessSource,
				Workflow:      workflow,
				Workspace:     &fakeWorkspaceBackend{info: workspace.Info{Path: dir}},
				AgentBackend:  backend,
			})
			if err != nil {
				t.Fatal(err)
			}
			execution := &planLimitsExecution{}
			_, runtime, _, _ := r.runtimeSnapshot()
			agent, _, err := r.planPhaseAgent(t.Context(), RunRequest{Execution: execution}, workflow, runtime, workspace.Info{Path: dir}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			got, err := agent.NewSession().Turn(t.Context(), "Draft the plan.")
			if len(requests) != tc.wantCalls {
				t.Fatalf("turn calls = %d, want %d", len(requests), tc.wantCalls)
			}
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("generate() error = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("generate() error = %v", err)
			}
			if got != tc.wantOutput {
				t.Fatalf("generate() = %q, want %q", got, tc.wantOutput)
			}
			if tc.wantCalls < 2 {
				return
			}
			if requests[1].Resume.ThreadID != tc.wantResumeID {
				t.Fatalf("repair turn Resume.ThreadID = %q, want %q", requests[1].Resume.ThreadID, tc.wantResumeID)
			}
			if !strings.Contains(requests[1].Prompt, tc.wantPromptText) {
				t.Fatalf("repair turn Prompt missing %q:\n%s", tc.wantPromptText, requests[1].Prompt)
			}
		})
	}
}

type planPhaseSessionExecution struct {
	phaseCompletionExecution
	steps []tracker.NativeStepReceipt
}

func (e *planPhaseSessionExecution) StartPhased(ctx context.Context, identity tracker.NativeExecutionIdentity) error {
	return e.Start(ctx, identity)
}

func (*planPhaseSessionExecution) SetPhaseProvider(context.Context, providercapacity.Requirement) error {
	return nil
}

func (e *planPhaseSessionExecution) RecordStep(_ context.Context, step tracker.NativeStepReceipt) error {
	e.steps = append(e.steps, step)
	return nil
}

func TestRunPlanPhaseSessionRoutingAndPreservation(t *testing.T) {
	head, tree := strings.Repeat("a", 40), strings.Repeat("b", 40)

	t.Run("default config does not enable mandatory automated planning", func(t *testing.T) {
		cfg := config.Default()
		if cfg.Plan.Enabled {
			t.Fatalf("config.Default().Plan.Enabled = true, want false")
		}
		if cfg.Plan.Review == gate.PlanReviewAutomated {
			t.Fatalf("config.Default().Plan.Review = %q, must not default to automated", cfg.Plan.Review)
		}
		effective := gate.EffectivePlan(gate.PlanConfig{})
		if effective.Enabled || effective.Review == gate.PlanReviewAutomated {
			t.Fatalf("EffectivePlan(zero) = %+v, must not enable automated planning by default", effective)
		}
	})

	t.Run("rejected draft routes revision to same author session", func(t *testing.T) {
		dir := t.TempDir()
		var requests []AgentTurnRequest
		responses := []string{
			"Draft v1",
			"CHANGES REQUESTED\nHandle empty input",
			"Draft v2 with empty input check",
			"APPROVED",
		}
		nextThread := 0
		backend := &sessionLimitsBackend{duringTurn: func(req AgentTurnRequest, emit AgentUpdateHandler) error {
			requests = append(requests, req)
			threadID := req.Resume.ThreadID
			if threadID == "" {
				nextThread++
				threadID = "thread-" + string(rune('0'+nextThread))
			}
			if err := emit(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: threadID}); err != nil {
				return err
			}
			return emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: responses[len(requests)-1]})
		}}
		cfg := config.Default()
		cfg.Plan = gate.PlanConfig{Enabled: true, Review: gate.PlanReviewAutomated}
		workflow := config.Workflow{Config: cfg, Prompt: "Draft the plan."}
		ws := &publishedChangePlanWorkspace{
			fakeWorkspaceBackend: &fakeWorkspaceBackend{info: workspace.Info{Path: dir, Branch: "detent/example"}},
			head:                 head,
			tree:                 tree,
		}
		r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: workflow, Workspace: ws, AgentBackend: backend})
		if err != nil {
			t.Fatal(err)
		}
		execution := &planPhaseSessionExecution{phaseCompletionExecution: phaseCompletionExecution{phaseCheckoutExecution: phaseCheckoutExecution{
			testExecution: &testExecution{},
		}}}
		_, runtime, _, _ := r.runtimeSnapshot()
		plan, wait, _, err := r.runPlanPhase(t.Context(), RunRequest{
			Mode:              RunModeImplement,
			Issue:             connector.Issue{ID: "ex-1", Identifier: "EX-1", Description: "Support empty input."},
			Execution:         execution,
			phaseContinuation: &tracker.NativePhaseContinuation{Plan: &tracker.NativePlanState{}},
		}, workflow, runtime, ws, ws.info, workspace.Issue{Identifier: "EX-1"}, nil, nil, PromptOptions{})
		if err != nil || wait != "" || plan != "Draft v2 with empty input check" {
			t.Fatalf("runPlanPhase() = (%q, %q, %v), want approved Draft v2", plan, wait, err)
		}
		if len(requests) != 4 {
			t.Fatalf("requests = %d, want 4", len(requests))
		}
		if requests[1].Resume.ThreadID != "" {
			t.Fatalf("initial reviewer turn reused session %q, want independent session", requests[1].Resume.ThreadID)
		}
		if requests[2].Resume.ThreadID != "thread-1" {
			t.Fatalf("author revision Resume.ThreadID = %q, want thread-1 (same author session)", requests[2].Resume.ThreadID)
		}
		if !strings.Contains(requests[2].Prompt, "Handle empty input") {
			t.Fatalf("author revision prompt missing findings: %q", requests[2].Prompt)
		}
	})

	t.Run("malformed reviewer decision routes format correction to same reviewer session", func(t *testing.T) {
		dir := t.TempDir()
		var requests []AgentTurnRequest
		responses := []string{
			"Draft v1",
			"The draft looks reasonable.",
			"APPROVED",
		}
		nextThread := 0
		backend := &sessionLimitsBackend{duringTurn: func(req AgentTurnRequest, emit AgentUpdateHandler) error {
			requests = append(requests, req)
			threadID := req.Resume.ThreadID
			if threadID == "" {
				nextThread++
				threadID = "thread-" + string(rune('0'+nextThread))
			}
			if err := emit(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: threadID}); err != nil {
				return err
			}
			return emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: responses[len(requests)-1]})
		}}
		cfg := config.Default()
		cfg.Plan = gate.PlanConfig{Enabled: true, Review: gate.PlanReviewAutomated}
		workflow := config.Workflow{Config: cfg, Prompt: "Draft the plan."}
		ws := &publishedChangePlanWorkspace{
			fakeWorkspaceBackend: &fakeWorkspaceBackend{info: workspace.Info{Path: dir, Branch: "detent/example"}},
			head:                 head,
			tree:                 tree,
		}
		r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: workflow, Workspace: ws, AgentBackend: backend})
		if err != nil {
			t.Fatal(err)
		}
		execution := &planPhaseSessionExecution{phaseCompletionExecution: phaseCompletionExecution{phaseCheckoutExecution: phaseCheckoutExecution{
			testExecution: &testExecution{},
		}}}
		_, runtime, _, _ := r.runtimeSnapshot()
		plan, wait, _, err := r.runPlanPhase(t.Context(), RunRequest{
			Mode:              RunModeImplement,
			Issue:             connector.Issue{ID: "ex-2", Identifier: "EX-2", Description: "Support empty input."},
			Execution:         execution,
			phaseContinuation: &tracker.NativePhaseContinuation{Plan: &tracker.NativePlanState{}},
		}, workflow, runtime, ws, ws.info, workspace.Issue{Identifier: "EX-2"}, nil, nil, PromptOptions{})
		if err != nil || wait != "" || plan != "Draft v1" {
			t.Fatalf("runPlanPhase() = (%q, %q, %v), want approved Draft v1", plan, wait, err)
		}
		if len(requests) != 3 {
			t.Fatalf("requests = %d, want 3", len(requests))
		}
		if requests[2].Resume.ThreadID != "thread-2" {
			t.Fatalf("format correction Resume.ThreadID = %q, want thread-2 (same reviewer session)", requests[2].Resume.ThreadID)
		}
	})

	t.Run("provider interruption preserves draft and findings for next turn", func(t *testing.T) {
		dir := t.TempDir()
		interrupted := errors.New("provider connection reset")
		var firstAttemptRequests []AgentTurnRequest
		firstBackend := &sessionLimitsBackend{duringTurn: func(req AgentTurnRequest, emit AgentUpdateHandler) error {
			firstAttemptRequests = append(firstAttemptRequests, req)
			switch len(firstAttemptRequests) {
			case 1:
				if err := emit(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: "author-1"}); err != nil {
					return err
				}
				return emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: "Draft v1"})
			case 2:
				if err := emit(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: "reviewer-1"}); err != nil {
					return err
				}
				return emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: "CHANGES REQUESTED\nHandle empty input"})
			default:
				return interrupted
			}
		}}
		cfg := config.Default()
		cfg.Plan = gate.PlanConfig{Enabled: true, Review: gate.PlanReviewAutomated}
		workflow := config.Workflow{Config: cfg, Prompt: "Draft the plan."}
		ws := &publishedChangePlanWorkspace{
			fakeWorkspaceBackend: &fakeWorkspaceBackend{info: workspace.Info{Path: dir, Branch: "detent/example"}},
			head:                 head,
			tree:                 tree,
		}
		r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: workflow, Workspace: ws, AgentBackend: firstBackend})
		if err != nil {
			t.Fatal(err)
		}
		execution := &planPhaseSessionExecution{phaseCompletionExecution: phaseCompletionExecution{phaseCheckoutExecution: phaseCheckoutExecution{
			testExecution: &testExecution{},
		}}}
		_, runtime, _, _ := r.runtimeSnapshot()
		_, _, _, err = r.runPlanPhase(t.Context(), RunRequest{
			Mode:              RunModeImplement,
			Issue:             connector.Issue{ID: "ex-3", Identifier: "EX-3", Description: "Support empty input."},
			Execution:         execution,
			phaseContinuation: &tracker.NativePhaseContinuation{Plan: &tracker.NativePlanState{}},
		}, workflow, runtime, ws, ws.info, workspace.Issue{Identifier: "EX-3"}, nil, nil, PromptOptions{})
		if !errors.Is(err, interrupted) {
			t.Fatalf("first runPlanPhase() error = %v, want %v", err, interrupted)
		}
		if execution.publication.Phase != "plan_review" || len(execution.steps) == 0 {
			t.Fatalf("interruption did not preserve plan_review: phase=%q steps=%d", execution.publication.Phase, len(execution.steps))
		}
		preserved := execution.steps[len(execution.steps)-1]
		if preserved.CompletionBody != "Draft v1" || preserved.PlanApproval != "Handle empty input" {
			t.Fatalf("preserved receipt = (%q, %q), want (Draft v1, Handle empty input)", preserved.CompletionBody, preserved.PlanApproval)
		}

		var resumedRequests []AgentTurnRequest
		resumedBackend := &sessionLimitsBackend{duringTurn: func(req AgentTurnRequest, emit AgentUpdateHandler) error {
			resumedRequests = append(resumedRequests, req)
			if len(resumedRequests) == 1 {
				return emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: "Draft v2 addressing empty input"})
			}
			return emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: "APPROVED"})
		}}
		r2, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: workflow, Workspace: ws, AgentBackend: resumedBackend})
		if err != nil {
			t.Fatal(err)
		}
		execution2 := &planPhaseSessionExecution{phaseCompletionExecution: phaseCompletionExecution{phaseCheckoutExecution: phaseCheckoutExecution{
			testExecution: &testExecution{},
		}}}
		_, runtime2, _, _ := r2.runtimeSnapshot()
		plan, wait, _, err := r2.runPlanPhase(t.Context(), RunRequest{
			Mode:      RunModeImplement,
			Issue:     connector.Issue{ID: "ex-3", Identifier: "EX-3", Description: "Support empty input."},
			Execution: execution2,
			phaseContinuation: &tracker.NativePhaseContinuation{Plan: &tracker.NativePlanState{
				Draft:         preserved.CompletionBody,
				ReviewPending: true,
				Findings:      preserved.PlanApproval,
			}},
		}, workflow, runtime2, ws, ws.info, workspace.Issue{Identifier: "EX-3"}, nil, nil, PromptOptions{})
		if err != nil || wait != "" || plan != "Draft v2 addressing empty input" {
			t.Fatalf("resumed runPlanPhase() = (%q, %q, %v), want approved Draft v2", plan, wait, err)
		}
		if len(resumedRequests) != 2 {
			t.Fatalf("resumed requests = %d, want 2", len(resumedRequests))
		}
		if !strings.Contains(resumedRequests[0].Prompt, "Draft v1") || !strings.Contains(resumedRequests[0].Prompt, "Handle empty input") {
			t.Fatalf("resumed author turn did not start from preserved draft and findings:\n%s", resumedRequests[0].Prompt)
		}
	})
}
