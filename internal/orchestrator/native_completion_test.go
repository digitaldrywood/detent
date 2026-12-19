package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/failureattribution"
	"github.com/digitaldrywood/detent/internal/gate"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/telemetry"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workpad"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type nativeLandingHandoffExecution struct {
	nativeLandingJourneyExecution
	observed runpkg.NativeLanding
}

func (e *nativeLandingHandoffExecution) ObserveLanding(_ context.Context, landing runpkg.NativeLanding) error {
	e.observed = landing
	return nil
}

type nativeWorkflowConnector struct {
	*autoPromoteTickConnector
	states       []connector.WorkflowState
	statesErr    error
	beforeStates func()
	reasons      []string
	reasonCodes  []string
	// reviewed is the change's review state when the completion is applied;
	// nil answers as a failed read.
	reviewed    *bool
	reviewState *connector.ChangeReview
	reviewErr   error
}

func (c *nativeWorkflowConnector) UpdateIssueState(ctx context.Context, id, state string) error {
	c.reasons = append(c.reasons, connector.LaneTransitionReasonDetail(ctx))
	c.reasonCodes = append(c.reasonCodes, connector.LaneTransitionReason(ctx))
	return c.autoPromoteTickConnector.UpdateIssueState(ctx, id, state)
}

func (c *nativeWorkflowConnector) ReadChangeReview(context.Context, string, string, string, string) (connector.ChangeReview, error) {
	if c.reviewErr != nil {
		return connector.ChangeReview{}, c.reviewErr
	}
	if c.reviewState != nil {
		return *c.reviewState, nil
	}
	return connector.ChangeReview{Current: true, Reviewed: c.reviewed != nil && *c.reviewed}, nil
}

func (c *nativeWorkflowConnector) WorkflowStates(context.Context) ([]connector.WorkflowState, error) {
	if c.beforeStates != nil {
		c.beforeStates()
	}
	return c.states, c.statesErr
}

func TestNativeInstanceBlockerCompletion(t *testing.T) {
	t.Parallel()
	const report = "```detent-status\nschema: 1\nstatus: blocked\nblockers:\n  - owner: instance\n    reason: Supply the CI job logs through the native evidence path\n    unverifiable: true\nhuman_action: null\n```"
	const predicateReport = "```detent-status\nschema: 1\nstatus: blocked\nblockers:\n  - owner: instance\n    reason: Wait for the instance configuration to change\n    predicate:\n      type: config_fingerprint\n      fingerprint: previous-config\nhuman_action: null\n```"
	benchBlocker := "  - owner: instance\n    reason: Pair the staging bench\n"
	multiple := strings.Replace(report, "human_action: null", benchBlocker+"human_action: null", 1)
	reordered := strings.Replace(report, "  - owner: instance", benchBlocker+"  - owner: instance", 1)
	for _, tt := range []struct {
		name       string
		first      string
		second     string
		diff       DiffStats
		wantHuman  bool
		historyErr error
	}{
		{name: "repeated blocker on unchanged source"},
		{name: "multiple blockers reordered", first: multiple, second: reordered},
		{name: "explicit question survives repeated blocker", second: strings.Replace(report, "human_action: null", "human_action: May I access the CI job logs?\ndecision_request:\n  summary: CI logs are needed to diagnose the failure.\n  question: May I access the CI job logs?\n  custom_allowed: true\n  options:\n    - label: Grant log access\n      consequence: Resumes in Rework with CI log access.\n      target_state: Rework\n      recommended: true\n    - label: Skip CI logs\n      consequence: Returns to Todo without CI logs.\n      target_state: Todo", 1), wantHuman: true},
		{name: "typed instance predicate keeps retry owner", first: predicateReport, second: predicateReport},
		{name: "changed head", diff: DiffStats{Status: "clean", HeadSHA: "new-head", TreeSHA: "tree"}},
		{name: "changed tree", diff: DiffStats{Status: "clean", HeadSHA: "head", TreeSHA: "new-tree"}},
		{name: "changed workspace diff", diff: DiffStats{Status: "changed", HeadSHA: "head", TreeSHA: "tree", FilesChanged: 1, Fingerprint: "new-diff"}},
		{name: "unavailable source", diff: DiffStats{Status: "clean"}},
		{name: "changed blocker", second: strings.ReplaceAll(report, "CI job logs", "paired bench")},
		{name: "history unavailable", historyErr: errors.New("history unavailable")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			issue := completionTransitionIssue("In Progress", "")
			tick := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
			tracker := &nativeWorkflowConnector{autoPromoteTickConnector: tick, states: []connector.WorkflowState{
				{Name: "In Progress", Dispatchable: true, Transitions: []string{"Rework", "Blocked"}},
				{Name: "Rework", Dispatchable: true, Transitions: []string{"Blocked"}},
				{Name: "Blocked", Transitions: []string{"Rework"}},
			}}
			cfg := normalizeConfig(Config{ActiveStates: []string{"In Progress", "Rework"}})
			cfg.AutoPromote.HumanReview = new(false)
			attempts := &recordingWorkAttemptStore{}
			o := &Orchestrator{cfg: cfg, connector: tracker, workAttempts: attempts}
			state := newState(cfg)
			now := time.Now()
			for turn := range 2 {
				diff := DiffStats{Status: "clean", HeadSHA: "head", TreeSHA: "tree"}
				message := firstNonBlank(tt.first, report)
				if turn == 1 {
					if diffStatsPresent(tt.diff) {
						diff = tt.diff
					}
					message = firstNonBlank(tt.second, report)
					prior := attempts.completions[0]
					attempts.history = []store.WorkAttempt{{ID: prior.AttemptID, TerminalState: prior.TerminalState, WorkerMetadataJSON: prior.WorkerMetadataJSON}}
					attempts.historyErr = tt.historyErr
				}
				state.Running[issue.ID] = Running{Issue: issue, Mode: runpkg.RunModeImplement, WorkAttemptID: int64(turn + 1), TurnCount: 1, Attempt: turn + 1}
				state.Claimed[issue.ID] = Claimed{Issue: issue}
				o.handleRunResult(t.Context(), &state, runpkg.Completion{IssueID: issue.ID, CompletedAt: now.Add(time.Duration(turn) * time.Minute), Result: runpkg.RunResult{FinalState: FinalStateCompleted, FinalMessage: message, DiffStats: diff}})
				if _, deferred := state.deferredCompletions[issue.ID]; deferred {
					t.Fatalf("turn %d deferred for instance blocker history", turn)
				}
				wantHuman := turn == 1 && tt.wantHuman
				blocked, held := state.Blocked[issue.ID]
				_, retry := state.Retry[issue.ID]
				if held != wantHuman || retry == wantHuman {
					t.Fatalf("turn %d: blocked=%+v retry=%t updates=%+v", turn, blocked, retry, tick.updates)
				}
				if wantHuman {
					if explicitHumanAction(blocked.Issue) == "" || !strings.Contains(explicitHumanAction(blocked.Issue), "CI job logs") || len(tick.updates) != 1 || tick.updates[0].state != "Blocked" {
						t.Fatalf("human action lost: blocked=%+v updates=%+v", blocked, tick.updates)
					}
					decision := o.liveDispatchPlanner(t.Context()).dispatchableIssueDecision(blocked.Issue, &state, false, now.Add(time.Hour), "")
					if decision.dispatchable {
						t.Fatal("human action dispatched another provider turn")
					}
				} else if len(tick.updates) != 0 {
					t.Fatalf("instance retry changed lane: %+v", tick.updates)
				}
				if len(attempts.completions) != turn+1 {
					t.Fatalf("completion receipts = %+v", attempts.completions)
				}
			}
		})
	}
}

// TestNativeChangeRunCompletion drives a successful native run's completion
// through the success path: the orchestrator moves the item along the hub
// workflow through the lane ledger and releases the claim instead of
// continuing the item in its active lane.
func TestNativeChangeRunCompletion(t *testing.T) {
	t.Parallel()
	blockedHumanAction := func(action string) string {
		return workpad.BlockedDecisionDetail(action, &workpad.DecisionRequest{
			Summary:       "Human input is required before continuing.",
			Question:      action,
			CustomAllowed: true,
			Options: []workpad.DecisionOption{
				{Label: "Proceed", Consequence: "Resumes in Rework with operator direction.", TargetState: "Rework", Recommended: true},
				{Label: "Defer", Consequence: "Returns to Todo for later.", TargetState: "Todo"},
			},
		})
	}
	workflow := []connector.WorkflowState{
		{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}},
		{Name: "In Progress", Dispatchable: true, Transitions: []string{"Blocked", "In Review", "Done", "Todo"}},
		{Name: "Blocked", Transitions: []string{"In Progress"}},
		{Name: "In Review", Transitions: []string{"In Progress", "Done"}},
		{Name: "Done", Terminal: true},
	}
	hosted := []connector.WorkflowState{
		{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}},
		{Name: "In Progress", Dispatchable: true, Transitions: []string{"Todo", "Done"}},
		{Name: "Done", Terminal: true, Transitions: []string{"Todo"}},
	}
	landing := []connector.WorkflowState{
		{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}},
		{Name: "In Progress", Dispatchable: true, Transitions: []string{"Todo", "In Review", "Merging", "Done"}},
		{Name: "In Review", Transitions: []string{"Done", "In Progress", "Merging"}},
		{Name: "Merging", Dispatchable: true, Transitions: []string{"Done", "In Review", "In Progress"}},
		{Name: "Done", Terminal: true, Transitions: []string{"Todo"}},
	}
	landingRequired := append([]connector.WorkflowState(nil), landing...)
	landingRequired[1].Transitions = []string{"Todo", "In Review", "Merging"}
	fourLanes := []connector.WorkflowState{
		{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Human Review", "Done"}},
		{Name: "In Progress", Dispatchable: true, Transitions: []string{"Todo", "Human Review", "Done"}},
		{Name: "Human Review", Transitions: []string{"In Progress", "Done"}},
		{Name: "Done", Terminal: true},
	}
	planRecovery := append([]connector.WorkflowState(nil), workflow...)
	planRecovery[0].Transitions = append([]string{"Blocked"}, planRecovery[0].Transitions...)
	dispatchableBlocked := append([]connector.WorkflowState(nil), planRecovery...)
	dispatchableBlocked[2].Dispatchable = true
	operatorBlocked := append([]connector.WorkflowState(nil), planRecovery...)
	operatorBlocked[2].OperatorOnly = true
	undispatched := append([]connector.WorkflowState(nil), landing...)
	undispatched[3].Dispatchable = false
	rework := append(append([]connector.WorkflowState(nil), landing...), connector.WorkflowState{Name: "Rework", Dispatchable: true, Transitions: []string{"In Review", "Merging", "Blocked"}})
	reworkRetry := append(append([]connector.WorkflowState(nil), landing...), connector.WorkflowState{Name: "Rework", Dispatchable: true, Transitions: []string{"Todo", "In Review", "Merging", "Blocked"}})
	blockedLanding := append([]connector.WorkflowState(nil), landing...)
	blockedLanding[1].Transitions = append([]string{"Blocked"}, blockedLanding[1].Transitions...)
	blockedLanding = append(blockedLanding, connector.WorkflowState{Name: "Blocked", Transitions: []string{"In Progress"}})
	blockedExecution := append([]connector.WorkflowState(nil), blockedLanding...)
	blockedExecution[1].Dispatchable = false
	unfinishedWorkflow := append(append([]connector.WorkflowState(nil), blockedLanding...), connector.WorkflowState{Name: "Rework", Dispatchable: true, Transitions: []string{"In Review", "Merging", "Blocked"}})
	unfinishedWorkflow[1].Transitions = append([]string{"Rework"}, unfinishedWorkflow[1].Transitions...)
	blockedRecovery := append([]connector.WorkflowState(nil), unfinishedWorkflow...)
	blockedRecovery[1].Dispatchable = false
	noDispatchRework := append([]connector.WorkflowState(nil), unfinishedWorkflow...)
	noDispatchRework[len(noDispatchRework)-1].Dispatchable = false
	operatorRework := append([]connector.WorkflowState(nil), unfinishedWorkflow...)
	operatorRework[len(operatorRework)-1].OperatorOnly = true
	customRework := append([]connector.WorkflowState(nil), unfinishedWorkflow...)
	customRework[1].Transitions = append([]string{"Fixing"}, customRework[1].Transitions...)
	customRework[len(customRework)-1].Name = "Fixing"
	unfinishedReport := "```detent-status\nschema: 1\nstatus: in_progress\nblockers: []\nhuman_action: null\n```"
	instanceReport := "```detent-status\nschema: 1\nstatus: blocked\nblockers:\n  - ref: instance:worker-loopback\n    reason: sandbox refused the mock listener with EPERM\nhuman_action: null\n```"
	prerequisiteReport := "```detent-status\nschema: 1\nstatus: blocked\nblockers:\n  - ref: prj_6d4919bebd73446798e6cd807feda10e#411\n    reason: prerequisite must finish\nhuman_action: null\n```"
	noRecoveryLane := []connector.WorkflowState{
		{Name: "In Progress", Dispatchable: true, Transitions: []string{"Done"}},
		{Name: "Done", Terminal: true},
	}
	configuredRetry := append([]connector.WorkflowState(nil), customRework...)
	configuredRetry[1].Transitions = []string{"Merging", "Fixing", "Done", "Blocked"}
	customRetry := []connector.WorkflowState{
		{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress"}},
		{Name: "In Progress", Transitions: []string{"Operator Queue", "Blocked", "Done", "Repair Queue"}},
		{Name: "Operator Queue", Dispatchable: true, OperatorOnly: true},
		{Name: "Blocked"},
		{Name: "Done", Terminal: true},
		{Name: "Repair Queue", Dispatchable: true},
	}
	checkpoint := DiffStats{Status: "clean", HeadSHA: strings.Repeat("c", 40), RecoveryStateExpected: true, RecoveryStateAvailable: true}
	checkpointDeadline := fmt.Errorf("worker cancellation: deadline_exceeded (source: orchestrator.parent_context)\nrun agent turn: %w\nresolve cleanup ownership source: git rev-parse --git-common-dir failed: %w", runpkg.ErrNativeRecoveryRequired, context.DeadlineExceeded)
	yes, no := true, false
	head := strings.Repeat("c", 40)
	opened := &runpkg.NativeChange{Changed: true, ChangeID: "change_1", HeadSHA: head, Files: 2}
	waiting := &runpkg.NativeChange{Changed: true, ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, Files: 2}
	accepted := &runpkg.NativeChange{Changed: true, ChangeID: "change_1", VersionID: "version_1", Reviewed: true, HeadSHA: head, Files: 2}
	validatorRework := func() *runpkg.NativeChange {
		return &runpkg.NativeChange{Changed: true, ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, Files: 2, Validator: &gate.ValidatorResult{VersionID: "version_1", Submitted: true, Verdict: gate.ValidatorVerdictRework, Score: 1}}
	}
	auditRework := *waiting
	auditRework.SecurityAudit = &tracker.SecurityAuditReview{Verdict: "rework", Run: securityaudit.Run{Findings: []securityaudit.Finding{{ID: "audit-finding-1", Severity: "p1", Body: "Handle missing authority"}, {ID: "audit-finding-2", Severity: "p2", Body: "Preserve the request boundary"}, {ID: "resolved-finding", Status: "resolved"}}}}
	attributed := func(role, value string) *runpkg.NativeChange {
		base := strings.Repeat("a", 40)
		diagnostic := "source.go:4: invalid input"
		reproduction := failureattribution.Observation{Command: "check-input", HeadSHA: base, ExitCode: 1, Output: diagnostic, Complete: true}
		if value == "change" {
			reproduction.ExitCode, reproduction.Output = 0, ""
		}
		if value == "unknown" {
			reproduction.Complete = false
		}
		receipt := gate.CommandResult{Command: "check-input", HeadSHA: head, ExitCode: 1, Output: diagnostic, FinishedAt: time.Now(), BaseReproduction: &reproduction}
		review := &gate.ValidatorResult{BaseSHA: base, HeadSHA: head, Verdict: "rework", Findings: []gate.Finding{{Severity: "p1", Body: diagnostic, CheckCommand: receipt.Command, CheckDiagnostic: diagnostic}}, Commands: []gate.CommandResult{receipt}}
		gate.AttributeFindings(base, head, review.Findings, review.Commands)
		gate.NormalizeAttribution(review)
		change := *waiting
		change.BaseSHA = base
		switch role {
		case "validator":
			change.Validator = review
		case "implementation_review":
			change.ImplementationReview = review
		case "security_audit":
			change.SecurityAudit = &tracker.SecurityAuditReview{Verdict: "rework", Run: securityaudit.Run{BaseSHA: base, HeadSHA: head, Findings: []securityaudit.Finding{{ID: "input", Severity: "p1", Body: diagnostic, CheckCommand: receipt.Command, CheckDiagnostic: diagnostic}}, Checks: []securityaudit.CheckComparison{{Head: gate.CommandObservation(receipt), Base: reproduction}}}}
		}
		return &change
	}
	sourceWait := func() *runpkg.NativeChange {
		return &runpkg.NativeChange{Changed: true, ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, Files: 2, ImplementationReview: &gate.ValidatorResult{VersionID: "version_1", HeadSHA: head, Verdict: "wait", Commands: []gate.CommandResult{{Command: "unavailable-host-tool", HeadSHA: head, ExitCode: 127}}}}
	}
	chatGPTCriterion := "a real ChatGPT custom connector signs in against production"
	claudeCriterion := "a real Claude connector signs in against production"
	criterionChange := func(entries ...gate.CriterionEvidence) *runpkg.NativeChange {
		change := *accepted
		var criteria []string
		for _, entry := range entries {
			criteria = append(criteria, entry.Criterion)
		}
		change.Validator = &gate.ValidatorResult{VersionID: "version_1", Submitted: true, Verdict: gate.ValidatorVerdictPass, Score: 1, CriteriaEvidence: entries}
		gate.NormalizeCriterionEvidence(change.Validator, criteria, "")
		cfg := gate.ValidatorConfig{Enabled: true, UnverifiedCriteria: gate.UnverifiedCriteriaRework}
		gate.ApplyCriterionPolicy(cfg, change.Validator)
		if decision, stopped := gate.EvaluateValidator(cfg, *change.Validator); stopped {
			change.Validator.Verdict = string(decision.Action)
		}
		return &change
	}
	criterionReview := func(verdict string, score float64, findings ...gate.Finding) *runpkg.NativeChange {
		change := criterionChange(gate.CriterionEvidence{Criterion: chatGPTCriterion, Kind: gate.EvidenceNotVerified, UnverifiedClass: gate.CriterionUnsatisfiable})
		change.Validator.Verdict = verdict
		change.Validator.Score = score
		change.Validator.Findings = findings
		gate.ApplyCriterionPolicy(gate.ValidatorConfig{}, change.Validator)
		return change
	}
	standingReviews := &tracker.NativeRecovery{ChangeDetail: &tracker.ChangeDetail{
		Change: tracker.ChangeRequest{ID: "change_1", CurrentVersion: "version_1"},
		Reviews: []tracker.ChangeReview{
			{ID: "finding-1", VersionID: "version_1", Decision: "changes_requested"},
			{ID: "finding-2", VersionID: "version_1", Decision: "changes_requested"},
			{ID: "old-finding", VersionID: "version_0", Decision: "changes_requested"},
		},
	}}
	reviewConversations := workspace.ReviewConversationsRefusalText + " Address each finding in Rework, then resolve its conversation with evidence of the fix or dismissal.\n- review-bot on internal/app.go:12: handle the empty case"
	refusedVersion := func(version string) *tracker.NativeRecovery {
		return &tracker.NativeRecovery{
			Change:   &tracker.NativeChangeReference{ChangeID: "change_1", VersionID: version, HeadSHA: head},
			Attempts: []tracker.NativeAttempt{{NativeRunData: tracker.NativeRunData{Runtime: &tracker.NativeRuntimeObservation{Landing: &tracker.NativeLandingReceipt{ChangeID: "change_1", VersionID: version, HeadSHA: head, RefusalKind: workspace.LandRefusalProtected}}}}},
			History:  []tracker.CollaborationEvent{{Type: "workflow.transitioned", Data: tracker.CollaborationData{FromState: "Merging", ToState: "Rework", ReasonDetail: reviewConversations}}},
		}
	}
	deliveryErr := &runpkg.DeliverableRecoveryError{Err: &runpkg.DeliverableCommandError{OperationClass: "pull_request", Message: "pull request publication failed"}}
	for _, test := range []struct {
		machineAttempt   int
		progressCycles   bool
		optout           bool
		name             string
		republish        bool
		finalState       string
		finalMessage     string
		runErr           error
		wantHuman        bool
		wantHumanDetails []string
		delegated        bool
		wantAction       string
		wantWaitKind     string
		noUsage          bool
		change           *runpkg.NativeChange
		states           []connector.WorkflowState
		statesErr        error
		reviewed         *bool
		reviewState      *connector.ChangeReview
		startHead        string
		updateErr        error
		plain            bool
		quotaWait        bool
		draining         bool
		sourceState      string
		reworkState      string
		wantSameState    bool
		repeatRetry      bool
		retryCycles      bool
		landingHandoff   bool
		wantDirect       bool
		directLane       string
		diffStats        DiffStats
		wantOrdinary     bool
		wantInstance     bool
		wantSettled      bool
		wantParked       bool
		retryDetails     []string
		wantFindings     bool
		auditFindings    bool
		humanReview      *bool
		wantAttribution  string
		wantState        string
		wantComment      string
		wantReason       string
		laneReason       string
		details          []string
		wantSummary      string
		wantDeferred     bool
		wantContinue     bool
		wantAbandoned    bool
		wantTerminal     store.WorkAttemptTerminalState
		roundTrip        bool
		lifecycle        string
		validationErr    error
		wantRecovery     bool
		blockerState     string
		handoffState     string
		interrupted      bool
		turnStarted      bool
		mode             string
		preProvider      bool
		preInstance      bool
		releaseDelivery  bool
		wantAuthority    bool
		recovery         *tracker.NativeRecovery
		cleared          bool
		reusedAttempt    string
	}{
		{name: "release delivery repository setup failure retains Rework", sourceState: "Rework", preProvider: true, states: reworkRetry, humanReview: &no, runErr: fmt.Errorf("%w: create workspace: invalid pull request repository", runpkg.ErrWorkspacePreparation), preInstance: true, releaseDelivery: true, roundTrip: true},
		{name: "release delivery unavailable base retains Rework", sourceState: "Rework", preProvider: true, states: reworkRetry, humanReview: &no, runErr: fmt.Errorf("%w: create workspace: resolve recovery base: local progress base branch is unavailable", runpkg.ErrWorkspacePreparation), preInstance: true, releaseDelivery: true},
		{name: "phase history refusal returns to Rework", preProvider: true, states: unfinishedWorkflow, humanReview: &no,
			runErr: fmt.Errorf("%w: published item history diverged", runpkg.ErrNativeRecoveryRequired),
			change: &runpkg.NativeChange{VersionCode: workspace.LandRefusalHeadMoved, VersionError: "published item history diverged"}},
		{name: "CODE pre-provider checkpoint recovery retries the instance", preProvider: true, states: planRecovery, humanReview: &no, runErr: fmt.Errorf("%w: checkpoint_requires_recovery", runpkg.ErrNativeRecoveryRequired), preInstance: true},
		{name: "CODE pre_provider external effect uncertainty retries the instance", preProvider: true, states: planRecovery, humanReview: &no, runErr: fmt.Errorf("%w: external_effect_uncertain", runpkg.ErrNativeRecoveryRequired), preInstance: true},
		{name: "CODE unavailable retained checkpoint retries the instance", preProvider: true, states: planRecovery, humanReview: &no, runErr: fmt.Errorf("%w: checkpoint_unavailable", runpkg.ErrNativeRecoveryRequired), preInstance: true},
		{name: "CODE changed local checkpoint retries the instance", preProvider: true, states: planRecovery, humanReview: &no, runErr: fmt.Errorf("%w: local_checkpoint_changed", runpkg.ErrNativeRecoveryRequired), preInstance: true},
		{name: "CODE post-provider external effect uncertainty returns to retry", states: planRecovery, humanReview: &yes, turnStarted: true, runErr: fmt.Errorf("%w: external_effect_uncertain", runpkg.ErrNativeRecoveryRequired), wantContinue: true, wantState: "Todo", wantTerminal: store.WorkAttemptTerminalCancelled, wantRecovery: true},
		{name: "source free completion without Change returns to Todo", states: fourLanes, humanReview: &no, wantSettled: true, wantContinue: true, wantState: "Todo"},
		{name: "unfinished completion without Change returns checkpoint to Rework", states: unfinishedWorkflow, humanReview: &no, finalMessage: unfinishedReport, diffStats: checkpoint, wantSettled: true, wantContinue: true, wantState: "Rework"},
		{name: "typed instance blockers retry with instance reason code", states: blockedLanding, humanReview: &no, finalMessage: strings.Replace(instanceReport, "status: blocked", "status: blocked\nreason_code: instance_limitation", 1), wantInstance: true},
		{name: "instance blocked completion without Change retries", states: blockedLanding, humanReview: &no, finalMessage: instanceReport, wantInstance: true},
		{name: "released instance blocked completion leaves nondispatchable execution lane", states: blockedExecution, humanReview: &no, finalMessage: instanceReport, wantInstance: true, wantState: "Todo", roundTrip: true},
		{name: "released instance blocked checkpoint recovers through Rework", states: blockedRecovery, humanReview: &no, finalMessage: instanceReport, diffStats: checkpoint, wantInstance: true, wantState: "Rework", roundTrip: true},
		{name: "instance blocked settlement failure retains completion owner", states: blockedExecution, humanReview: &no, finalMessage: instanceReport, updateErr: connector.ErrStateUpdateBlocked, wantDeferred: true, wantState: "Todo"},
		{name: "instance infrastructure restoration retains completion on workflow outage", states: blockedExecution, humanReview: &no, runErr: runpkg.ErrValidatorInfrastructure, statesErr: errors.New("workflow unavailable"), wantDeferred: true},
		{name: "instance blocked completion preserves active landing handoff", states: blockedExecution, humanReview: &no, finalMessage: instanceReport, handoffState: "Merging", wantInstance: true},
		{name: "blocked unchanged Rework preserves instance checkpoint without Change", states: unfinishedWorkflow, sourceState: "Rework", humanReview: &no, finalMessage: instanceReport, diffStats: checkpoint, wantInstance: true, roundTrip: true},
		{name: "blocked unchanged Rework preserves unmet prerequisite without Change", states: unfinishedWorkflow, sourceState: "Rework", humanReview: &no, finalMessage: prerequisiteReport, blockerState: "Backlog", diffStats: checkpoint, wantState: "Rework", wantSameState: true, wantComment: "detent-status blocked", roundTrip: true},
		{name: "instance blocker lane refusal still retries", states: blockedLanding, humanReview: &no, finalMessage: instanceReport, updateErr: connector.ErrStateUpdateBlocked, wantInstance: true},
		{name: "instance blocker without Blocked lane retries", states: fourLanes, humanReview: &no, finalMessage: instanceReport, wantInstance: true},
		{name: "Rework completion leaving requested changes on its starting head has no work product", change: waiting, recovery: standingReviews, wantFindings: true, startHead: head, reviewState: &connector.ChangeReview{Current: true, ChangesRequested: true}, states: reworkRetry, sourceState: "Rework", humanReview: &no, finalMessage: "```detent-status\\nschema: 1\\nstatus: complete\\nblockers: []\\nhuman_action: null\\n```", wantSettled: true, wantContinue: true, wantSameState: true, wantState: "Rework"},
		{name: "Rework completion leaving a validator rework verdict on its starting head has no work product", change: validatorRework(), startHead: head, states: reworkRetry, sourceState: "Rework", humanReview: &no, finalMessage: "```detent-status\\nschema: 1\\nstatus: complete\\nblockers: []\\nhuman_action: null\\n```", wantSettled: true, wantContinue: true, wantSameState: true, wantState: "Rework"},
		{name: "unchanged audited Rework parks without an allowed Todo retry", change: &auditRework, startHead: head, states: unfinishedWorkflow, sourceState: "Rework", humanReview: &no, finalMessage: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```", wantSettled: true, wantContinue: true, wantSameState: true, auditFindings: true, wantState: "Rework"},
		{name: "Rework publishing a new head with standing findings remains in Rework", change: validatorRework(), startHead: strings.Repeat("d", 40), states: reworkRetry, sourceState: "Rework", humanReview: &no, finalMessage: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```", wantState: "Rework", wantSameState: true, wantComment: "validator requested changes"},
		{name: "standing native findings take the retry brake before a review-conversation refusal", change: validatorRework(), startHead: head, recovery: refusedVersion("version_1"), states: reworkRetry, sourceState: "Rework", humanReview: &no, finalMessage: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```", wantSettled: true, wantContinue: true, wantSameState: true, wantState: "Rework"},
		{name: "an unchanged reviewed head with only a review-conversation refusal holds for review", change: accepted, startHead: head, recovery: refusedVersion("version_1"), states: unfinishedWorkflow, sourceState: "Rework", humanReview: &no, reviewed: &yes, finalMessage: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```", wantState: "Rework", wantSameState: true, wantComment: "resolved none of the review conversations"},
		{name: "Rework completion with new commits under requested changes stays in Rework", change: waiting, startHead: strings.Repeat("e", 40), reviewState: &connector.ChangeReview{Current: true, ChangesRequested: true}, states: reworkRetry, sourceState: "Rework", humanReview: &no, finalMessage: "```detent-status\\nschema: 1\\nstatus: complete\\nblockers: []\\nhuman_action: null\\n```", wantState: "Rework", wantSameState: true},
		{name: "unfinished source free completion with checkpoint returns to Rework", states: unfinishedWorkflow, change: &runpkg.NativeChange{}, humanReview: &no, diffStats: checkpoint, wantSettled: true, wantContinue: true, wantState: "Rework"},
		{name: "recorded failed completion with retained checkpoint returns to Rework", states: unfinishedWorkflow, humanReview: &no, runErr: checkpointDeadline, diffStats: checkpoint, turnStarted: true, wantContinue: true, wantState: "Rework", wantTerminal: store.WorkAttemptTerminalCancelled, wantRecovery: true},
		{name: "recorded failed completion without checkpoint returns to Todo", states: fourLanes, humanReview: &no, runErr: checkpointDeadline, turnStarted: true, wantContinue: true, wantState: "Todo", wantTerminal: store.WorkAttemptTerminalCancelled, wantRecovery: true},
		{name: "retained failed checkpoint uses configured Rework", states: customRework, reworkState: "Fixing", humanReview: &no, runErr: checkpointDeadline, diffStats: checkpoint, wantContinue: true, wantState: "Fixing", wantTerminal: store.WorkAttemptTerminalCancelled, wantRecovery: true},
		{name: "retained failed checkpoint refuses nondispatchable Rework", states: noDispatchRework, humanReview: &no, runErr: checkpointDeadline, diffStats: checkpoint, wantDeferred: true},
		{name: "retained failed checkpoint refuses operator Rework", states: operatorRework, humanReview: &no, runErr: checkpointDeadline, diffStats: checkpoint, wantDeferred: true},
		{name: "retained checkpoint routing survives deferred replay", states: unfinishedWorkflow, humanReview: &no, runErr: checkpointDeadline, diffStats: checkpoint, roundTrip: true, wantContinue: true, wantState: "Rework", wantTerminal: store.WorkAttemptTerminalCancelled, wantRecovery: true},
		{name: "failed Rework checkpoint stays in Rework", states: unfinishedWorkflow, sourceState: "Rework", humanReview: &no, runErr: checkpointDeadline, diffStats: checkpoint, wantContinue: true, wantState: "Rework", wantSameState: true, wantTerminal: store.WorkAttemptTerminalCancelled, wantRecovery: true},
		{name: "retained failed checkpoint lane refusal preserves authority", states: unfinishedWorkflow, humanReview: &no, runErr: checkpointDeadline, diffStats: checkpoint, updateErr: connector.ErrStateUpdateBlocked, wantDeferred: true},
		{name: "failed provider with checkpoint returns to Rework", states: unfinishedWorkflow, humanReview: &no, runErr: errors.New("provider failed"), diffStats: checkpoint, wantContinue: true, wantState: "Rework"},
		{name: "unattributed failure without outgoing retry retries in place", states: noRecoveryLane, humanReview: &no, runErr: errors.New("worker failed"), turnStarted: true, machineAttempt: 3, repeatRetry: true, wantContinue: true, wantState: "In Progress", wantSameState: true},
		{name: "unattributed failure without Todo route retries in configured lane", states: configuredRetry, reworkState: "Fixing", humanReview: &no, runErr: errors.New("worker failed"), turnStarted: true, machineAttempt: 3, repeatRetry: true, wantContinue: true, wantState: "Fixing"},
		{name: "unattributed failure uses reachable custom retry lane", states: customRetry, humanReview: &no, runErr: errors.New("worker failed"), turnStarted: true, machineAttempt: 3, repeatRetry: true, wantContinue: true, wantState: "Repair Queue"},
		{name: "unattributed failure preserves concurrent operator hold", states: configuredRetry, reworkState: "Fixing", humanReview: &no, runErr: errors.New("worker failed"), turnStarted: true, handoffState: "Blocked", wantState: "Blocked", wantSameState: true},
		{name: "source free completion without Todo route retries in place", states: noRecoveryLane, change: &runpkg.NativeChange{}, humanReview: &no, machineAttempt: 3, wantSettled: true, wantContinue: true, wantState: "In Progress", wantSameState: true},
		{name: "completed checkpoint ownership deadline is instance owned with human review", states: workflow, humanReview: &yes, runErr: errors.Join(runpkg.ErrWorkspacePreparation, runpkg.ErrNativeRecoveryRequired, context.DeadlineExceeded), wantContinue: true},
		{name: "completed checkpoint ownership deadline is instance owned without human review", states: workflow, humanReview: &no, runErr: errors.Join(runpkg.ErrWorkspacePreparation, runpkg.ErrNativeRecoveryRequired, context.DeadlineExceeded), wantContinue: true},
		{name: "checkpoint mismatch without retained source returns to Todo", states: fourLanes, humanReview: &no, runErr: fmt.Errorf("%w: local_checkpoint_changed", runpkg.ErrNativeRecoveryRequired), wantContinue: true, wantState: "Todo", wantTerminal: store.WorkAttemptTerminalCancelled, wantRecovery: true},
		{name: "checkpoint mismatch without human review returns to Todo", states: workflow, humanReview: &no, runErr: fmt.Errorf("%w: local_checkpoint_changed", runpkg.ErrNativeRecoveryRequired), wantContinue: true, wantState: "Todo", wantTerminal: store.WorkAttemptTerminalCancelled, wantRecovery: true},
		{name: "checkpoint mismatch optout returns to retry", states: workflow, humanReview: &no, optout: true, runErr: fmt.Errorf("%w: local_checkpoint_changed", runpkg.ErrNativeRecoveryRequired), wantContinue: true, wantState: "Todo", wantTerminal: store.WorkAttemptTerminalCancelled, wantRecovery: true},
		{name: "checkpoint mismatch is not human review ready", states: workflow, runErr: fmt.Errorf("%w: local_checkpoint_changed", runpkg.ErrNativeRecoveryRequired), wantContinue: true, wantState: "Todo", wantTerminal: store.WorkAttemptTerminalCancelled, wantRecovery: true},
		{name: "missing legacy source is not human review ready", states: workflow, runErr: fmt.Errorf("%w: missing_head: legacy Change has no retained source", runpkg.ErrNativeRecoveryRequired), wantContinue: true, wantState: "Todo", wantTerminal: store.WorkAttemptTerminalCancelled, wantRecovery: true},
		{name: "deferred checkpoint mismatch retains refusal after restart", states: fourLanes, humanReview: &no, runErr: fmt.Errorf("%w: local_checkpoint_changed", runpkg.ErrNativeRecoveryRequired), wantContinue: true, wantState: "Todo", wantTerminal: store.WorkAttemptTerminalCancelled, wantRecovery: true, roundTrip: true},
		{name: "persisted policy mismatch leaves dispatch", states: fourLanes, humanReview: &no, runErr: fmt.Errorf("%w: policy_mismatch: persisted session policy changed", runpkg.ErrNativeRecoveryRequired), wantContinue: true, wantState: "Todo", wantTerminal: store.WorkAttemptTerminalCancelled, wantRecovery: true},
		{name: "checkpoint mismatch without destination retains completion", states: noRecoveryLane, humanReview: &no, runErr: fmt.Errorf("%w: local_checkpoint_changed", runpkg.ErrNativeRecoveryRequired), wantDeferred: true, roundTrip: true},
		{name: "checkpoint mismatch lane write refusal retains completion", states: fourLanes, humanReview: &no, runErr: fmt.Errorf("%w: local_checkpoint_changed", runpkg.ErrNativeRecoveryRequired), updateErr: connector.ErrStateUpdateBlocked, wantDeferred: true},
		{name: "permanent excluded source refusal settles without tracker outage", change: &runpkg.NativeChange{VersionError: `checkpoint could not be safely published: excluded source path ".detent/skills/split-issue.md"`}, states: fourLanes, humanReview: &no, wantSettled: true, wantContinue: true, wantState: "Todo", roundTrip: true},
		{name: "permanent source refusal cannot accept a complete report", change: &runpkg.NativeChange{VersionError: `checkpoint could not be safely published: excluded source path ".detent/skills/split-issue.md"`}, states: workflow, finalMessage: strings.Replace(unfinishedReport, "in_progress", "complete", 1), wantState: "In Review", wantComment: "excluded source path"},
		{name: "settled head refusal retires deferred completion authority", lifecycle: "refusal", republish: true, change: &runpkg.NativeChange{Changed: true, ChangeID: "change_1", HeadSHA: head, VersionError: "the final attempt diff does not identify the current Change Request head"}, states: fourLanes, statesErr: errors.New("workflow temporarily unavailable"), humanReview: &no, wantSettled: true, wantContinue: true, roundTrip: true},
		{name: "settled policy refusal retires deferred completion authority", lifecycle: "refusal", republish: true, change: &runpkg.NativeChange{Changed: true, ChangeID: "change_1", VersionID: "version_1", Reviewed: true, HeadSHA: head, VersionError: "policy mismatch", VersionCode: "policy_mismatch"}, states: landing, statesErr: errors.New("workflow temporarily unavailable"), reviewed: &yes, humanReview: &no, wantSettled: true, wantContinue: true},
		{name: "no review missing report returns source free completion to Todo", machineAttempt: 3, lifecycle: "settle", change: &runpkg.NativeChange{}, states: fourLanes, humanReview: &no, wantSettled: true, wantContinue: true, wantState: "Todo", roundTrip: true},
		{name: "no review failed final state returns to Todo", diffStats: DiffStats{Status: "clean", HeadSHA: head, TreeSHA: "changed-tree"}, machineAttempt: 4, change: accepted, states: fourLanes, humanReview: &no, finalState: runpkg.FinalStateFailed, wantContinue: true, wantState: "Todo", wantTerminal: store.WorkAttemptTerminalFailure},
		{name: "refusal without a safe workflow destination settles without relaning", change: &runpkg.NativeChange{Changed: true, ChangeID: "change_1", HeadSHA: head, VersionError: "head mismatch"}, states: hosted, humanReview: &no, wantSettled: true, wantContinue: true, roundTrip: true},
		{name: "native release outage keeps completion ownership", lifecycle: "release", change: waiting, states: landing, reviewed: &no, wantState: "In Review"},
		{name: "normal provider exit renews through delayed native settlement", lifecycle: "settle", change: waiting, states: landing, reviewed: &no, wantState: "In Review"},
		{name: "normal provider exit renews through deferred native publication", lifecycle: "defer", republish: true, change: &runpkg.NativeChange{Changed: true, Error: "native publication unavailable"}, states: landing, reviewed: &no, wantState: "In Review"},
		{name: "canceled validation retains completed native result", lifecycle: "interrupted", validationErr: context.Canceled, republish: true, change: &runpkg.NativeChange{Changed: true, Error: "native publication unavailable"}, states: landing, reviewed: &no, wantState: "In Review"},
		{name: "timed out validation retains completed native result", lifecycle: "interrupted", validationErr: context.DeadlineExceeded, republish: true, change: &runpkg.NativeChange{Changed: true, Error: "native publication unavailable"}, states: landing, reviewed: &no, wantState: "In Review"},
		{name: "deferred native publication loses fencing authority", lifecycle: "lost", republish: true, change: &runpkg.NativeChange{Changed: true, Error: "native publication unavailable"}, states: landing, reviewed: &yes},
		{name: "true provider cancellation retires renewal", lifecycle: "cancel", runErr: context.Canceled, states: workflow, wantState: "In Review", wantTerminal: store.WorkAttemptTerminalCancelled},
		{name: "reviewed change hands off landing in current lane without a supervisor", change: accepted, states: fourLanes, humanReview: &no, landingHandoff: true, wantState: "In Progress", wantSameState: true},
		{name: "reviewed change hands off landing in Merging without a supervisor", change: accepted, states: landingRequired, humanReview: &no, landingHandoff: true, wantState: "Merging"},
		{name: "four lane reviewed change lands from current lane", change: accepted, states: fourLanes, humanReview: &no, wantDirect: true},
		{name: "four lane reviewed change lands during drain", change: accepted, states: fourLanes, humanReview: &no, draining: true, wantDirect: true},
		{name: "four lane reviewed optout waits for human review", change: accepted, states: fourLanes, reviewed: &yes, optout: true, humanReview: &no, wantState: "Human Review"},
		{name: "native token ceiling uses growing retry", machineAttempt: 8, change: accepted, states: fourLanes, humanReview: &no, runErr: runpkg.ErrSessionTokenCeilingExceeded, turnStarted: true, wantContinue: true, wantState: "Todo"},
		{name: "four lane failed run returns to Todo", diffStats: DiffStats{Status: "clean", HeadSHA: head, TreeSHA: "changed-tree"}, machineAttempt: 5, lifecycle: "settle", roundTrip: true, change: accepted, states: fourLanes, humanReview: &no, runErr: errors.New("provider failed"), wantContinue: true, wantState: "Todo"},
		{name: "four lane unreviewed version hands off to review", change: waiting, states: fourLanes, humanReview: &no, lifecycle: "review_wait"},
		{name: "four lane unfinished source settles without a Rework move", change: accepted, states: fourLanes, humanReview: &no, finalMessage: unfinishedReport, wantSettled: true, wantContinue: true},
		{name: "reason only report settles without acceptance", change: accepted, states: unfinishedWorkflow, humanReview: &no, finalMessage: "Source conflicts remain unresolved.\n```detent-status\nschema: 1\nstatus: blocked\nreason_code: merge_conflict\nblockers: []\nhuman_action: null\n```", wantSettled: true, wantContinue: true},
		{name: "human action comment retains agent reason and summary", change: accepted, states: workflow, finalMessage: "The operator must approve the migration.\n```detent-status\nschema: 1\nstatus: blocked\nreason_code: permission_wait\nblockers: []\nhuman_action: Approve the migration\ndecision_request:\n  summary: Migration is prepared and awaiting approval.\n  question: Approve the migration\n  custom_allowed: true\n  options:\n    - label: Approve migration\n      consequence: Resumes in Rework to apply the migration.\n      target_state: Rework\n      recommended: true\n    - label: Defer migration\n      consequence: Returns to Todo for later.\n      target_state: Todo\n```", wantHuman: true, wantAction: "Approve the migration", wantReason: "permission_wait", wantSummary: "The operator must approve the migration."},
		{name: "untyped instance limitation settles without acceptance", change: accepted, states: unfinishedWorkflow, humanReview: &no, finalMessage: "Sandbox forbids TCP listeners; upstream fetch returned HTTP 403.\n```detent-status\nschema: 1\nstatus: blocked\nreason_code: instance_limitation\nblockers: []\nhuman_action: null\n```", wantSettled: true, wantContinue: true},
		{name: "deferred cleanup deadline retains instance attribution", states: workflow, runErr: errors.Join(runpkg.ErrWorkerProcessReap, context.DeadlineExceeded), roundTrip: true, wantContinue: true},
		{name: "deferred provider cancellation retains its outcome", states: workflow, runErr: context.Canceled, wantState: "In Review", wantTerminal: store.WorkAttemptTerminalCancelled, roundTrip: true},
		{name: "failed native stale authority is rejected", states: workflow, runErr: errors.New("provider failed"), updateErr: errors.Join(runpkg.ErrExecutionAuthorityUnavailable, errors.New("final diff unavailable")), wantAbandoned: true},
		{name: "failed provider without native change settles for review", states: workflow, runErr: errors.New("provider failed"), wantState: "In Review"},
		{name: "failed provider optout prefers review over Blocked", states: workflow, humanReview: &no, optout: true, runErr: errors.New("provider failed"), wantState: "In Review"},
		{name: "failed provider lane refusal retains authority", states: workflow, runErr: errors.New("provider failed"), updateErr: errors.New("stale fencing token"), wantDeferred: true},
		{name: "failed provider missing allowed lane retains authority", states: hosted, runErr: errors.New("provider failed"), wantDeferred: true},
		{name: "failed outcome without error cannot publish", states: workflow, finalState: runpkg.FinalStateFailed, change: accepted, wantState: "In Review", wantTerminal: store.WorkAttemptTerminalFailure},
		{name: "successful native rework retains current version during drain", change: accepted, states: rework, sourceState: "Rework", draining: true, wantDirect: true, directLane: "Merging"},
		{name: "native publication authority failure during drain is instance owned", states: rework, sourceState: "Rework", draining: true, runErr: errors.Join(runpkg.ErrExecutionAuthorityUnavailable, errors.New("final diff unavailable")), wantAbandoned: true},
		{name: "missing native result during drain keeps ordinary cleanup", states: rework, sourceState: "Rework", draining: true, wantOrdinary: true},
		{name: "refused native lane write during drain stays with native completion", change: waiting, states: rework, sourceState: "Rework", draining: true, updateErr: errors.New("stale fencing token"), wantDeferred: true},
		{name: "failed native rework during drain cannot complete a published version", change: accepted, states: rework, sourceState: "Rework", draining: true, runErr: errors.New("backend failed during drain"), wantState: "In Review"},
		{name: "interrupted native rework during drain cannot complete a published version", change: accepted, states: rework, sourceState: "Rework", draining: true, runErr: context.Canceled, wantTerminal: store.WorkAttemptTerminalCancelled, wantState: "In Review"},
		{name: "successful coding publishes during landing quota wait", change: accepted, states: landing, quotaWait: true, wantDirect: true},
		{name: "commits move to the configured review lane", change: waiting, states: workflow, wantState: "In Review", wantComment: "opened Change Request change_1"},
		{name: "MergeResolution changed source returns from merge to review", mode: runpkg.RunModeMerge, sourceState: "Merging", change: &runpkg.NativeChange{MergeResolution: true, Changed: true, ChangeID: "change_1", VersionID: "version_1", HeadSHA: head}, states: landing, wantState: "In Review", wantComment: "opened Change Request change_1"},
		{name: "a version waiting for a reviewer goes to review", change: waiting, states: landing, wantState: "In Review", wantComment: "opened Change Request change_1"},
		{name: "published passing version hands off to review", lifecycle: "review_wait", change: waiting, states: unfinishedWorkflow, humanReview: &no, reviewed: &no, finalMessage: strings.Replace(unfinishedReport, "in_progress", "complete", 1)},
		{name: "published version retains audit infrastructure failure", lifecycle: "review_audit", runErr: fmt.Errorf("%w: landing security audit: unavailable", runpkg.ErrValidatorInfrastructure), finalState: runpkg.FinalStateFailed, change: waiting, states: unfinishedWorkflow, humanReview: &no, reviewed: &no, finalMessage: strings.Replace(unfinishedReport, "in_progress", "complete", 1)},
		{name: "published version retains unparseable validator output", lifecycle: "review_validator", runErr: fmt.Errorf("%w: parse validator result: invalid character", runpkg.ErrValidatorInfrastructure), finalState: runpkg.FinalStateFailed, change: waiting, states: unfinishedWorkflow, sourceState: "Rework", humanReview: &no, reviewed: &no, finalMessage: strings.Replace(unfinishedReport, "in_progress", "complete", 1)},
		{name: "missing validator capability hands off unchanged source without Rework", runErr: fmt.Errorf("%w: missing required scoped evidence tools: read_attachment", runpkg.ErrValidatorCapabilityUnavailable), finalState: runpkg.FinalStateFailed, change: waiting, states: unfinishedWorkflow, sourceState: "In Progress", humanReview: &no, reviewed: &no, finalMessage: strings.Replace(unfinishedReport, "in_progress", "complete", 1), wantState: "In Progress", wantSameState: true, wantContinue: true, retryDetails: []string{"missing required scoped evidence tools: read_attachment"}},
		{name: "capability_unavailable validator wait hands off unchanged source without Rework", change: criterionChange(gate.CriterionEvidence{Criterion: "Focused PostgreSQL test passes", Kind: gate.EvidenceNotVerified, UnverifiedClass: gate.CriterionCapabilityUnavailable, Reference: "Missing read_attachment"}), states: unfinishedWorkflow, sourceState: "In Progress", humanReview: &no, reviewed: &no, finalMessage: strings.Replace(unfinishedReport, "in_progress", "complete", 1), wantState: "In Progress", wantSameState: true, wantContinue: true, retryDetails: []string{"Acceptance criteria not verified"}},
		{name: "unretired validator cannot resume review under the same lease", runErr: errors.Join(runpkg.ErrValidatorInfrastructure, runpkg.ErrProviderSessionUnretired), finalState: runpkg.FinalStateFailed, change: waiting, states: unfinishedWorkflow, sourceState: "Rework", humanReview: &no, reviewed: &no, finalMessage: strings.Replace(unfinishedReport, "in_progress", "complete", 1), wantAbandoned: true},
		{name: "published version retries unparseable validator without completion report", runErr: fmt.Errorf("%w: parse validator result: invalid character", runpkg.ErrValidatorInfrastructure), finalState: runpkg.FinalStateFailed, change: waiting, states: unfinishedWorkflow, sourceState: "Rework", humanReview: &no, wantState: "Rework", wantSameState: true, wantContinue: true},
		{name: "verified empty Rework hands off retained source to review", lifecycle: "review_wait", change: &runpkg.NativeChange{Changed: true, ChangeID: "change_1", VersionID: "version_1", BaseSHA: strings.Repeat("b", 40), HeadSHA: head, Files: 0}, states: unfinishedWorkflow, sourceState: "Rework", humanReview: &no, reviewed: &no, finalMessage: strings.Replace(unfinishedReport, "in_progress", "complete", 1)},
		{name: "published review wait resumes after Hub timeout", lifecycle: "review_timeout", change: waiting, states: unfinishedWorkflow, sourceState: "In Progress", humanReview: &no, reviewed: &no, finalMessage: strings.Replace(unfinishedReport, "in_progress", "complete", 1)},
		{name: "published review wait receives actionable findings", lifecycle: "review_rework", change: waiting, states: unfinishedWorkflow, sourceState: "In Progress", humanReview: &no, reviewed: &no, finalMessage: strings.Replace(unfinishedReport, "in_progress", "complete", 1)},
		{name: "published review wait refuses changed head", lifecycle: "review_head", change: waiting, states: unfinishedWorkflow, sourceState: "In Progress", humanReview: &no, reviewed: &no, finalMessage: strings.Replace(unfinishedReport, "in_progress", "complete", 1)},
		{name: "published review wait rejects expired authority", lifecycle: "review_expired", change: waiting, states: unfinishedWorkflow, sourceState: "In Progress", humanReview: &no, reviewed: &no, finalMessage: strings.Replace(unfinishedReport, "in_progress", "complete", 1)},
		{name: "published review wait preserves operator hold", lifecycle: "review_operator", change: waiting, states: unfinishedWorkflow, sourceState: "In Progress", humanReview: &no, reviewed: &no, finalMessage: strings.Replace(unfinishedReport, "in_progress", "complete", 1)},
		{name: "disabled review complete source settles publication refusal", machineAttempt: 3, change: &runpkg.NativeChange{Changed: true, ChangeID: "change_1", HeadSHA: head, VersionID: "version_1", Reviewed: true, VersionError: "the final attempt diff does not identify the current Change Request head", VersionCode: "policy_mismatch"}, states: unfinishedWorkflow, humanReview: &no, reviewed: &yes, finalMessage: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```", wantSettled: true, wantContinue: true, roundTrip: true},
		{name: "required Merging transition retains the current claim", change: accepted, states: landingRequired, wantDirect: true, directLane: "Merging"},
		{name: "dispatchable landing lane retains the current claim", change: accepted, states: landing, finalMessage: strings.Replace(unfinishedReport, "in_progress", "complete", 1), wantDirect: true},
		{name: "an accepted version without a landing move lands directly", change: accepted, states: workflow, wantDirect: true},
		{name: "an approval that arrived after the publish lands", change: waiting, states: landing, reviewed: &yes, wantDirect: true},
		{name: "reused completion names its source attempt in the item comment", change: waiting, states: rework, sourceState: "Rework", reviewed: &yes, reusedAttempt: "attempt_source", wantDirect: true, directLane: "Merging", wantComment: "Detent reused the completed disposition from attempt attempt_source to resume review without rerunning implementation."},
		{name: "reused completion discloses its source when acceptance requests rework", change: criterionReview("rework", 1, gate.Finding{Severity: "p2", Body: "Source defect"}), states: unfinishedWorkflow, humanReview: &no, reusedAttempt: "attempt_source", wantState: "Rework", wantComment: "Detent reused the completed disposition from attempt attempt_source to resume review without rerunning implementation."},
		{name: "a run that published no version cannot succeed on an earlier reviewed one", change: opened, states: landing, reviewed: &yes, wantDeferred: true},
		{name: "unavailable version evidence retains publication owner", change: &runpkg.NativeChange{Changed: true, ChangeID: "change_1", HeadSHA: head, Error: "publication unavailable"}, states: landing, wantDeferred: true},
		{name: "unproven absorbed rework hands off the actual mismatch without publication replay", change: &runpkg.NativeChange{Changed: true, ChangeID: "change_1", HeadSHA: head, VersionError: "the final attempt diff does not identify the current Change Request head"}, finalMessage: unfinishedReport, states: landing, humanReview: &no, wantSettled: true, wantContinue: true},
		{name: "refused policy cannot inherit earlier version approval", change: &runpkg.NativeChange{Changed: true, ChangeID: "change_1", HeadSHA: head, VersionID: "version_1", Reviewed: true, VersionError: "policy mismatch", VersionCode: "policy_mismatch"}, reviewed: &yes, states: rework, sourceState: "Rework", wantState: "In Review", wantComment: "policy mismatch"},
		{name: "PR publication head refusal retries Rework", change: &runpkg.NativeChange{Changed: true, ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, VersionError: "required GitHub PR is not ready; preserve source and resolve publication blocker: head_moved: PR publication identity mismatch; preserve source and reconcile the recorded PR before retrying", VersionCode: "head_moved"}, states: unfinishedWorkflow, sourceState: "Rework", humanReview: &no, wantState: "Rework", wantSameState: true, wantComment: "reconcile the recorded PR"},
		{name: "PR publication head refusal moves to Rework", change: &runpkg.NativeChange{Changed: true, ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, VersionError: "required GitHub PR is not ready; preserve source and resolve publication blocker: head_moved: PR publication identity mismatch; preserve source and reconcile the recorded PR before retrying", VersionCode: "head_moved"}, states: unfinishedWorkflow, sourceState: "In Progress", humanReview: &no, wantState: "Rework", wantComment: "reconcile the recorded PR"},
		{name: "publication refusal preserves review owner during drain", change: &runpkg.NativeChange{Changed: true, ChangeID: "change_1", HeadSHA: head, VersionError: "producer allowance exhausted", VersionCode: "allowance_exhausted"}, states: rework, sourceState: "Rework", draining: true, wantState: "In Review", wantComment: "allowance exhausted"},
		{name: "native publication authority failure is instance owned", states: workflow, runErr: errors.Join(runpkg.ErrExecutionAuthorityUnavailable, errors.New("final diff unavailable")), wantAbandoned: true},
		{name: "a version that lost its acceptance goes to review", change: accepted, states: landing, reviewed: &no, wantState: "In Review", wantComment: "opened Change Request change_1"},
		{name: "an accepted version lands directly without a dispatchable landing lane", change: accepted, states: undispatched, wantDirect: true},
		{name: "unsatisfiable criterion preserves blocking finding", change: criterionReview("wait", 1, gate.Finding{Severity: "p1", Body: "Source defect"}), states: unfinishedWorkflow, humanReview: &no, wantState: "Rework", wantComment: "validator requested changes", laneReason: "validator_rework", details: []string{"Source defect"}},
		{name: "unsatisfiable criterion ignores retired minimum score", change: criterionReview("wait", .2), states: unfinishedWorkflow, humanReview: &no, wantState: "Rework", wantComment: "Preserve the original acceptance requirement"},
		{name: "unsatisfiable criterion preserves explicit source rework", change: criterionReview("rework", 1), states: unfinishedWorkflow, humanReview: &no, wantState: "Rework", wantComment: "validator requested changes"},
		{name: "unsatisfiable criterion preserves published review findings", change: criterionReview("wait", 1), reviewState: &connector.ChangeReview{Current: true, ChangesRequested: true}, states: unfinishedWorkflow, humanReview: &no, wantState: "Rework", wantComment: "opened Change Request"},
		{name: "undecidable security audit asks implementation to gather evidence", change: &runpkg.NativeChange{Changed: true, ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, SecurityAudit: &tracker.SecurityAuditReview{Verdict: "wait", Run: securityaudit.Run{Findings: []securityaudit.Finding{{ID: "auth", Certainty: securityaudit.CertaintyUndetermined, Body: "Potential p2 access", UnresolvedFact: "Whether caller authenticates"}}}}}, states: unfinishedWorkflow, humanReview: &no, wantState: "Rework", wantComment: "Whether caller authenticates"},
		{name: "unsatisfiable criterion preserves reported human action", change: criterionReview("wait", 1), states: unfinishedWorkflow, humanReview: &no, finalMessage: strings.ReplaceAll(unfinishedReport, "human_action: null", "human_action: Approve the consumer rollout"), wantState: "Blocked", wantComment: "issue acceptance is not recorded"},
		{name: "rejected review with worker human_action parks in Blocked", change: criterionReview("wait", 1), reviewState: &connector.ChangeReview{Current: true, ChangesRequested: true}, states: unfinishedWorkflow, humanReview: &no, finalMessage: "Criterion requires a deleted file.\n```detent-status\nschema: 1\nstatus: blocked\nblockers: []\nhuman_action: Decide whether to drop the deleted file criterion\ndecision_request:\n  summary: Review found a criterion referencing a deleted file.\n  question: Decide whether to drop the deleted file criterion\n  custom_allowed: true\n  options:\n    - label: Drop deleted file criterion\n      consequence: Resumes in Rework without that criterion.\n      target_state: Rework\n      recommended: true\n    - label: Restore the file\n      consequence: Returns to Todo to restore the file.\n      target_state: Todo\n```", wantHuman: true, wantAction: "Decide whether to drop the deleted file criterion"},
		{name: "unsatisfiable criterion preserves prerequisite owner", change: criterionReview("wait", 1), states: unfinishedWorkflow, humanReview: &no, finalMessage: prerequisiteReport, wantState: "Rework", wantComment: "prerequisite must finish"},
		{name: "fixable criterion keeps Rework", change: criterionChange(gate.CriterionEvidence{Criterion: "Missing screenshot", Kind: gate.EvidenceNotVerified, UnverifiedClass: gate.CriterionReworkFixable}), states: unfinishedWorkflow, humanReview: &no, wantState: "Rework", wantComment: "validator requested changes"},
		{name: "delegated external verification returns to source rework", delegated: true, change: criterionChange(gate.CriterionEvidence{Criterion: chatGPTCriterion, Kind: gate.EvidenceNotVerified, UnverifiedClass: gate.CriterionUnsatisfiable}), states: unfinishedWorkflow, humanReview: &no, wantState: "Rework", laneReason: "validator_rework", wantComment: "Propose equivalent pre-merge criteria", details: []string{chatGPTCriterion}},
		{name: "delegated policy preserves actual human action", delegated: true, change: criterionReview("wait", 1), states: unfinishedWorkflow, humanReview: &no, finalMessage: strings.ReplaceAll(unfinishedReport, "human_action: null", "human_action: Approve the consumer rollout"), wantState: "Blocked", wantComment: "issue acceptance is not recorded"},
		{name: "production criteria route to Rework without a contract", change: criterionChange(gate.CriterionEvidence{Criterion: chatGPTCriterion, Kind: gate.EvidenceNotVerified, UnverifiedClass: gate.CriterionUnsatisfiable}, gate.CriterionEvidence{Criterion: claudeCriterion, Kind: gate.EvidenceNotVerified, UnverifiedClass: gate.CriterionUnsatisfiable}), states: unfinishedWorkflow, humanReview: &no, wantState: "Rework", laneReason: "validator_rework", wantComment: "Preserve the original acceptance requirement", details: []string{chatGPTCriterion, claudeCriterion}},
		{name: "unchanged Rework with unsatisfiable criteria retries with the evidence", sourceState: "Rework", startHead: head, change: criterionChange(gate.CriterionEvidence{Criterion: chatGPTCriterion, Kind: gate.EvidenceNotVerified, UnverifiedClass: gate.CriterionUnsatisfiable}, gate.CriterionEvidence{Criterion: claudeCriterion, Kind: gate.EvidenceNotVerified, UnverifiedClass: gate.CriterionUnsatisfiable}), reviewState: &connector.ChangeReview{Current: true, UnsatisfiableCriteria: []string{chatGPTCriterion, claudeCriterion}}, states: unfinishedWorkflow, humanReview: &no, finalMessage: strings.Replace(unfinishedReport, "in_progress", "complete", 1), wantState: "Rework", wantContinue: true, wantSettled: true, wantSameState: true, retryDetails: []string{chatGPTCriterion, claudeCriterion}},
		{name: "restored completion with unverified criteria goes to Rework", change: waiting, reviewState: &connector.ChangeReview{Current: true, UnsatisfiableCriteria: []string{chatGPTCriterion, claudeCriterion}}, states: unfinishedWorkflow, humanReview: &no, finalMessage: strings.Replace(unfinishedReport, "in_progress", "complete", 1), wantState: "Rework", laneReason: "validator_rework", wantComment: "Preserve the original acceptance requirement", details: []string{chatGPTCriterion, claudeCriterion}},
		{name: "restored delegated completion with review criteria wait returns to Rework without inline validator", delegated: true, change: waiting, reviewState: &connector.ChangeReview{Current: true, UnsatisfiableCriteria: []string{chatGPTCriterion}}, states: unfinishedWorkflow, humanReview: &no, finalMessage: strings.Replace(unfinishedReport, "in_progress", "complete", 1), wantState: "Rework", laneReason: "validator_rework", wantComment: "Propose equivalent pre-merge criteria", details: []string{chatGPTCriterion}},
		{name: "criteria gate lane outage defers without a generic permission wait", change: criterionChange(gate.CriterionEvidence{Criterion: chatGPTCriterion, Kind: gate.EvidenceNotVerified, UnverifiedClass: gate.CriterionUnsatisfiable}, gate.CriterionEvidence{Criterion: claudeCriterion, Kind: gate.EvidenceNotVerified, UnverifiedClass: gate.CriterionUnsatisfiable}), states: unfinishedWorkflow, humanReview: &no, updateErr: errors.New("native lane write unavailable"), wantDeferred: true, wantState: "Rework"},
		{name: "mixed criteria retain original acceptance requirements", change: criterionChange(gate.CriterionEvidence{Criterion: "Missing regression test", Kind: gate.EvidenceNotVerified, UnverifiedClass: gate.CriterionReworkFixable}, gate.CriterionEvidence{Criterion: chatGPTCriterion, Kind: gate.EvidenceNotVerified, UnverifiedClass: gate.CriterionUnsatisfiable}, gate.CriterionEvidence{Criterion: claudeCriterion, Kind: gate.EvidenceNotVerified, UnverifiedClass: gate.CriterionUnsatisfiable}), states: unfinishedWorkflow, humanReview: &no, finalMessage: unfinishedReport, wantState: "Rework", laneReason: "validator_rework", wantComment: "Preserve the original acceptance requirement", details: []string{chatGPTCriterion, claudeCriterion}},
		{name: "rewritten connector criterion reuses retained source and passes", change: criterionChange(gate.CriterionEvidence{Criterion: "Connector sign-in covered by local regression", Kind: gate.EvidenceTest, Reference: "connector_test.go:TestSignIn", Behavior: "The local client signs in successfully"}), states: rework, sourceState: "Rework", humanReview: &no, wantDirect: true, directLane: "Merging"},
		{name: "IndependentFailure repair dependency retains dispatchable lane", change: attributed("validator", "independent"), reviewState: &connector.ChangeReview{Current: true, ChangesRequested: true, RepairPending: true}, states: unfinishedWorkflow, humanReview: &no, wantState: "In Progress", wantSameState: true, wantContinue: true},
		{name: "Attribution validator independent retains Rework", change: attributed("validator", "independent"), wantAttribution: "independent", states: unfinishedWorkflow, humanReview: &no, wantState: "Rework"},
		{name: "Attribution validator change retains Rework", change: attributed("validator", "change"), wantAttribution: "change", states: unfinishedWorkflow, humanReview: &no, wantState: "Rework"},
		{name: "Attribution validator unknown retains Rework", change: attributed("validator", "unknown"), wantAttribution: "unknown", states: unfinishedWorkflow, humanReview: &no, wantState: "Rework"},
		{name: "Attribution implementation_review independent retains Rework", change: attributed("implementation_review", "independent"), wantAttribution: "independent", states: unfinishedWorkflow, humanReview: &no, wantState: "Rework"},
		{name: "Attribution implementation_review change retains Rework", change: attributed("implementation_review", "change"), wantAttribution: "change", states: unfinishedWorkflow, humanReview: &no, wantState: "Rework"},
		{name: "Attribution implementation_review unknown retains Rework", change: attributed("implementation_review", "unknown"), wantAttribution: "unknown", states: unfinishedWorkflow, humanReview: &no, wantState: "Rework"},
		{name: "Attribution security_audit independent retains Rework", change: attributed("security_audit", "independent"), wantAttribution: "independent", states: unfinishedWorkflow, humanReview: &no, wantState: "Rework"},
		{name: "Attribution security_audit change retains Rework", change: attributed("security_audit", "change"), wantAttribution: "change", states: unfinishedWorkflow, humanReview: &no, wantState: "Rework"},
		{name: "Attribution security_audit unknown retains Rework", change: attributed("security_audit", "unknown"), wantAttribution: "unknown", states: unfinishedWorkflow, humanReview: &no, wantState: "Rework"},
		{name: "validator rework routes to Rework", diffStats: DiffStats{Status: "clean", HeadSHA: head, TreeSHA: "changed-tree"}, retryCycles: true, change: &runpkg.NativeChange{Changed: true, ChangeID: "change", VersionID: "version", HeadSHA: head, Validator: &gate.ValidatorResult{Verdict: "rework", Summary: "Changes requested", NotVerified: []string{"Reject invalid input"}, Findings: []gate.Finding{{Severity: "p1", Path: "input.go", Body: "Invalid input is accepted"}}}}, states: unfinishedWorkflow, wantState: "Rework", wantComment: "validator requested changes", laneReason: "validator_rework", details: []string{"Reject invalid input", "p1 input.go: Invalid input is accepted", "Changes requested"}},
		{name: "unfinished source with validator findings retains completion routing", change: &runpkg.NativeChange{Changed: true, ChangeID: "change", VersionID: "version", HeadSHA: head, Validator: &gate.ValidatorResult{Verdict: "rework", Summary: "The requested repair remains incomplete", NotVerified: []string{"Reject invalid input"}, Findings: []gate.Finding{{Severity: "p1", Path: "input.go", Body: "Invalid input is accepted"}}}}, states: unfinishedWorkflow, finalMessage: unfinishedReport, wantState: "Rework", wantComment: "validator requested changes", laneReason: "validator_rework", details: []string{"Reject invalid input", "p1 input.go: Invalid input is accepted", "The requested repair remains incomplete"}},
		{name: "validator rework bounds long summary and retains criteria", change: &runpkg.NativeChange{Changed: true, ChangeID: "change", VersionID: "version", HeadSHA: head, Validator: &gate.ValidatorResult{Verdict: "rework", Summary: strings.Repeat("界", workpad.MaxFinalSummaryBytes), NotVerified: []string{"Reject invalid input"}}}, states: customRework, reworkState: "Fixing", humanReview: &no, wantState: "Fixing", wantComment: "validator requested changes", laneReason: "validator_rework", details: []string{"Reject invalid input", "…"}},
		{name: "validator rework without findings explains gate", change: &runpkg.NativeChange{Changed: true, ChangeID: "change", VersionID: "version", HeadSHA: head, Validator: &gate.ValidatorResult{Verdict: "rework"}}, states: unfinishedWorkflow, finalMessage: unfinishedReport, humanReview: &no, wantState: "Rework", wantComment: "validator requested changes", laneReason: "validator_rework", details: []string{"The validator requested changes"}},
		{name: "source review rework routes to Rework", diffStats: DiffStats{Status: "clean", HeadSHA: head, TreeSHA: "changed-tree"}, change: &runpkg.NativeChange{Changed: true, ChangeID: "change", VersionID: "version", HeadSHA: head, ImplementationReview: &gate.ValidatorResult{Verdict: "rework"}}, states: unfinishedWorkflow, humanReview: &no, wantState: "Rework"},
		{name: "acknowledged current source rework outranks summary evidence error", change: &runpkg.NativeChange{Changed: true, ChangeID: "change", VersionID: "version", HeadSHA: head, ImplementationReview: &gate.ValidatorResult{VersionID: "version", HeadSHA: head, Verdict: "rework"}, ImplementationReviewError: "summary unavailable"}, states: unfinishedWorkflow, humanReview: &no, finalMessage: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```", wantState: "Rework"},
		{name: "source review wait releases completion ownership", change: sourceWait(), states: unfinishedWorkflow, sourceState: "Rework", humanReview: &no, finalMessage: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```", lifecycle: "review_wait", roundTrip: true},
		{name: "source review producer failure hands off retained source", lifecycle: "review_source", change: &runpkg.NativeChange{Changed: true, ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, ImplementationReviewError: "required source review backend unavailable"}, states: unfinishedWorkflow, sourceState: "Rework", humanReview: &no, finalMessage: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```", runErr: runpkg.NewSSHRunResponse(runpkg.RunResult{}, &runpkg.NativeImplementationReviewError{Err: errors.New("required source review backend unavailable")}).Err(), roundTrip: true},
		{name: "source review handoff does not need a lane write", change: sourceWait(), states: unfinishedWorkflow, sourceState: "Rework", humanReview: &no, finalMessage: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```", updateErr: errors.New("tracker unavailable"), lifecycle: "review_wait"},
		{name: "source review handoff keeps a dispatchable lane without a Rework transition", change: sourceWait(), states: append(append([]connector.WorkflowState(nil), unfinishedWorkflow[:len(unfinishedWorkflow)-2]...), connector.WorkflowState{Name: "Blocked"}, unfinishedWorkflow[len(unfinishedWorkflow)-1]), sourceState: "Rework", humanReview: &no, finalMessage: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```", lifecycle: "review_wait"},
		{name: "source review wait respects custom Rework", change: sourceWait(), states: customRework, reworkState: "Fixing", humanReview: &no, lifecycle: "review_wait"},
		{name: "source review wait with disabled Rework settles", change: sourceWait(), states: noDispatchRework, humanReview: &no, lifecycle: "review_wait"},
		{name: "source review wait without Rework settles", change: sourceWait(), states: fourLanes, humanReview: &no, lifecycle: "review_wait"},
		{name: "source review wait retains human review lane", change: sourceWait(), states: unfinishedWorkflow, wantState: "In Review"},
		{name: "source review wait without review destination defers", change: sourceWait(), states: hosted, wantDeferred: true},
		{name: "source review wait preserves prerequisite authority", change: sourceWait(), states: unfinishedWorkflow, humanReview: &no, finalMessage: prerequisiteReport, wantState: "Rework", wantComment: "prerequisite must finish"},
		{name: "source review wait preserves human action", change: sourceWait(), states: unfinishedWorkflow, humanReview: &no, finalMessage: strings.ReplaceAll(unfinishedReport, "human_action: null", "human_action: Approve the consumer rollout"), wantState: "Blocked", wantComment: "issue acceptance is not recorded"},
		{name: "source review rework preserves prerequisite authority", change: &runpkg.NativeChange{Changed: true, ChangeID: "change", VersionID: "version", HeadSHA: head, ImplementationReview: &gate.ValidatorResult{Verdict: "rework"}}, states: unfinishedWorkflow, humanReview: &no, finalMessage: prerequisiteReport, wantState: "Rework", wantComment: "prerequisite must finish"},
		{name: "source review rework preserves human action", change: &runpkg.NativeChange{Changed: true, ChangeID: "change", VersionID: "version", HeadSHA: head, ImplementationReview: &gate.ValidatorResult{Verdict: "rework"}}, states: unfinishedWorkflow, humanReview: &no, finalMessage: strings.ReplaceAll(unfinishedReport, "human_action: null", "human_action: Approve the consumer rollout"), wantState: "Blocked", wantComment: "issue acceptance is not recorded"},
		{name: "reviewed validator rework cannot land", change: &runpkg.NativeChange{Changed: true, ChangeID: "change", VersionID: "version", HeadSHA: head, Reviewed: true, Validator: &gate.ValidatorResult{Verdict: "rework", Summary: "Missing validation evidence"}}, states: unfinishedWorkflow, humanReview: &no, wantState: "Rework", wantComment: "validator requested changes", laneReason: "validator_rework", details: []string{"Missing validation evidence"}},
		{name: "validator rework preserves prerequisite authority", change: &runpkg.NativeChange{Changed: true, ChangeID: "change", VersionID: "version", HeadSHA: head, Validator: &gate.ValidatorResult{Verdict: "rework"}}, states: unfinishedWorkflow, humanReview: &no, finalMessage: prerequisiteReport, wantState: "Rework", wantComment: "prerequisite must finish"},
		{name: "validator rework preserves reported human action", change: &runpkg.NativeChange{Changed: true, ChangeID: "change", VersionID: "version", HeadSHA: head, Validator: &gate.ValidatorResult{Verdict: "rework"}}, states: unfinishedWorkflow, humanReview: &no, finalMessage: strings.ReplaceAll(unfinishedReport, "human_action: null", "human_action: Approve the consumer rollout"), wantState: "Blocked", wantComment: "issue acceptance is not recorded"},
		{name: "validated optout remains in human review", change: accepted, states: landing, reviewed: &yes, optout: true, humanReview: &no, wantState: "In Review"},
		{name: "terminal human question keeps action reason", change: &runpkg.NativeChange{}, states: workflow, finalMessage: blockedHumanAction("Choose the storage architecture"), wantHuman: true, wantAction: "Choose the storage architecture", roundTrip: true},
		{name: "permission wording in structured human action keeps action reason", change: &runpkg.NativeChange{}, states: workflow, finalMessage: blockedHumanAction("May I implement the storage architecture?"), wantHuman: true, wantAction: "May I implement the storage architecture?"},
		{name: "implementation permission retains permission reason", change: &runpkg.NativeChange{}, states: workflow, finalMessage: "May I implement the assigned fix?", wantState: "In Review"},
		{name: "unchanged work with final approval question needs human", change: &runpkg.NativeChange{}, states: workflow, finalMessage: "May I merge?", wantState: "In Review"},
		{name: "unchanged work with final structured blocker needs human", change: &runpkg.NativeChange{}, states: workflow, finalMessage: blockedHumanAction("Approve the migration"), wantHuman: true, wantAction: "Approve the migration"},
		{name: "round hold with a retained Rework checkpoint releases without retry", states: unfinishedWorkflow, sourceState: "Rework", humanReview: &no, diffStats: checkpoint, turnStarted: true, finalMessage: blockedHumanAction("Approve the migration"), wantHuman: true, wantAction: "Approve the migration"},
		{name: "human attention without a produced change", states: workflow, finalState: runpkg.FinalStateNeedsHumanAttention, finalMessage: blockedHumanAction("Choose the storage architecture"), wantAction: "Choose the storage architecture", wantHuman: true},
		{name: "human attention without final text", states: workflow, finalState: runpkg.FinalStateNeedsHumanAttention, wantContinue: true, noUsage: true},
		{name: "human attention with synthetic unchanged change", change: &runpkg.NativeChange{}, states: workflow, finalState: runpkg.FinalStateNeedsHumanAttention, finalMessage: blockedHumanAction("Approve the migration"), wantAction: "Approve the migration", wantHuman: true},
		{name: "human attention with failed producer and no change", states: workflow, finalState: runpkg.FinalStateNeedsHumanAttention, finalMessage: blockedHumanAction("Approve the migration"), wantAction: "Approve the migration", runErr: deliveryErr, wantHuman: true},
		{name: "human attention retains instance workspace failure", states: workflow, finalState: runpkg.FinalStateNeedsHumanAttention, finalMessage: "Approve the migration", runErr: errors.Join(deliveryErr, runpkg.ErrWorkspacePreparation), wantContinue: true},
		{name: "human attention retains checkpoint failure", states: workflow, finalState: runpkg.FinalStateNeedsHumanAttention, finalMessage: "Approve the migration", runErr: errors.Join(deliveryErr, errors.New("checkpoint persistence failed")), wantState: "In Review"},
		{name: "human attention retains lease failure", states: workflow, finalState: runpkg.FinalStateNeedsHumanAttention, finalMessage: "Approve the migration", runErr: errors.Join(deliveryErr, errors.New("native execution lease lost")), wantState: "In Review"},
		{name: "human attention retains session failure", states: workflow, finalState: runpkg.FinalStateNeedsHumanAttention, finalMessage: "Approve the migration", runErr: errors.Join(deliveryErr, errors.New("session persistence failed")), wantState: "In Review"},
		{name: "human attention defers a refused lane write", states: workflow, finalMessage: blockedHumanAction("Approve merge"), updateErr: errors.New("stale fencing token"), wantDeferred: true},
		{name: "unchanged inspection cannot complete on a provider claim", change: &runpkg.NativeChange{BaseSHA: head}, states: workflow, finalMessage: "Inspection verified the requested behavior.\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```", wantState: "In Review", wantComment: "issue acceptance is not recorded"},
		{name: "NoWorkProduct complete claim without delivery retries implementation", change: &runpkg.NativeChange{BaseSHA: head}, states: unfinishedWorkflow, humanReview: &no, finalMessage: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```", wantSettled: true, wantContinue: true, wantState: "Todo"},
		{name: "native26 missing acceptance report preserves review", change: &runpkg.NativeChange{BaseSHA: head, HeadSHA: head}, states: workflow, finalMessage: "Full parity remains blocked. No source changes were made or staged.\n\n- Five capabilities remain pending: credit checkout, auto-funding, invitation grants, invitation editing, and resend.\n- Inventory validation fails on 37 uncovered and 13 stale source sites, including Cloud attachments.\n- Focused MCP, operator, and dashboard regressions passed. Hosted tests were blocked by sandbox loopback restrictions.\n- Node 24 make app and the configured true gate passed.\n\nThe native owner needs focused follow-ups for these gaps before final parent conformance can pass.", wantState: "In Review", wantComment: "no valid complete detent-status disposition", roundTrip: true},
		{name: "empty legacy unchanged report preserves review", change: &runpkg.NativeChange{BaseSHA: head}, states: workflow, wantState: "In Review", wantComment: "issue acceptance is not recorded"},
		{name: "typed unfinished unchanged work preserves review", change: &runpkg.NativeChange{BaseSHA: head}, states: workflow, finalMessage: "```detent-status\nschema: 1\nstatus: in_progress\nblockers: []\nhuman_action: null\n```", wantState: "In Review", wantComment: "detent-status in_progress"},
		{name: "native272 clean instance report reuses completion owner", change: &runpkg.NativeChange{BaseSHA: head, HeadSHA: head}, states: blockedLanding, humanReview: &no, finalMessage: instanceReport, wantInstance: true, roundTrip: true},
		{name: "native instance report preserves authentic published source", change: accepted, states: unfinishedWorkflow, sourceState: "Rework", finalMessage: instanceReport, wantInstance: true},
		{name: "native instance report retains publication refusal with instance owner", change: &runpkg.NativeChange{Changed: true, ChangeID: "change_1", VersionError: "policy mismatch"}, states: blockedLanding, humanReview: &no, finalMessage: instanceReport, wantInstance: true, roundTrip: true},
		{name: "native273 malformed predicate settles without acceptance with disabled review", change: &runpkg.NativeChange{BaseSHA: head}, states: blockedLanding, humanReview: &no, finalMessage: strings.Replace(instanceReport, "    reason:", "    predicate: instance_available\n    reason:", 1), wantSettled: true, wantContinue: true, wantState: "Todo"},
		{name: "instance and human action retain human owner", change: accepted, states: blockedLanding, humanReview: &no, finalMessage: strings.Replace(instanceReport, "human_action: null", "human_action: Approve the exception\ndecision_request:\n  summary: Exception approval is required before continuing.\n  question: Approve the exception\n  custom_allowed: true\n  options:\n    - label: Approve exception\n      consequence: Resumes in Rework with the exception approved.\n      target_state: Rework\n      recommended: true\n    - label: Defer\n      consequence: Returns to Todo for later.\n      target_state: Todo", 1), wantState: "Blocked", wantHuman: true, wantAction: "Approve the exception"},
		{name: "instance and external blockers settle without acceptance with disabled review", change: accepted, states: blockedLanding, humanReview: &no, finalMessage: strings.Replace(instanceReport, "human_action: null", "  - ref: '#42'\n    reason: Await dependency\nhuman_action: null", 1), wantSettled: true, wantContinue: true},
		{name: "malformed status report cannot accept unchanged work", change: &runpkg.NativeChange{BaseSHA: head}, lifecycle: "settle", states: fourLanes, humanReview: &no, roundTrip: true, finalMessage: "```detent-status\nschema: 99\nstatus: complete\nblockers: []\nhuman_action: null\n```", wantSettled: true, wantContinue: true, wantState: "Todo"},
		{name: "ordinary code fence cannot accept unchanged work", change: &runpkg.NativeChange{BaseSHA: head}, states: workflow, finalMessage: "```text\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```", wantState: "In Review", wantComment: "no valid complete detent-status disposition"},
		{name: "current typed claim still requires delivery evidence", change: &runpkg.NativeChange{BaseSHA: head}, states: workflow, finalMessage: "The previous run was blocked; inspection now verifies all acceptance.\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```", wantState: "In Review", wantComment: "issue acceptance is not recorded"},
		{name: "native26 unfinished reviewed source continues implementation", progressCycles: true, change: accepted, states: unfinishedWorkflow, humanReview: &no, finalMessage: unfinishedReport, wantState: "Rework", wantComment: "implementation remains unfinished", roundTrip: true},
		{name: "unfinished source continues before native review", progressCycles: true, change: waiting, states: unfinishedWorkflow, finalMessage: unfinishedReport, wantState: "Rework", wantComment: "issue acceptance is not recorded"},
		{name: "unfinished unchanged turn uses allowed implementation lane", change: &runpkg.NativeChange{BaseSHA: head}, states: unfinishedWorkflow, finalMessage: unfinishedReport, wantState: "Rework", wantComment: "further work"},
		{name: "unfinished Rework stays runnable without a self transition", progressCycles: true, change: accepted, states: unfinishedWorkflow, sourceState: "Rework", humanReview: &no, finalMessage: unfinishedReport, wantState: "Rework", wantSameState: true, wantComment: "implementation remains unfinished"},
		{name: "unfinished source respects configured rework name", change: accepted, states: customRework, reworkState: "Fixing", humanReview: &no, finalMessage: unfinishedReport, wantState: "Fixing", wantComment: "implementation remains unfinished"},
		{name: "disabled Rework settles without acceptance with disabled review", change: accepted, states: noDispatchRework, humanReview: &no, finalMessage: unfinishedReport, wantSettled: true, wantContinue: true},
		{name: "operator only Rework settles without acceptance with disabled review", change: accepted, states: operatorRework, humanReview: &no, finalMessage: unfinishedReport, wantSettled: true, wantContinue: true},
		{name: "disallowed Rework keeps configured review", change: accepted, states: rework, finalMessage: unfinishedReport, wantState: "In Review", wantComment: "issue acceptance is not recorded"},
		{name: "in progress external blocker cannot dispatch Rework", change: accepted, states: unfinishedWorkflow, humanReview: &no, finalMessage: strings.ReplaceAll(unfinishedReport, "blockers: []", "blockers:\n  - ref: '#42'\n    reason: Await the dependent project"), wantSettled: true, wantContinue: true},
		{name: "explicit external blocked report cannot dispatch Rework", change: accepted, states: unfinishedWorkflow, humanReview: &no, finalMessage: strings.ReplaceAll(unfinishedReport, "status: in_progress\nblockers: []", "status: blocked\nblockers:\n  - reason: Await external acceptance"), wantSettled: true, wantContinue: true},
		{name: "in progress human action remains held", change: &runpkg.NativeChange{Changed: true, ChangeID: "change_1", VersionID: "version_1", Reviewed: true, HeadSHA: head, VersionError: "head mismatch"}, states: unfinishedWorkflow, humanReview: &no, finalMessage: strings.ReplaceAll(unfinishedReport, "human_action: null", "human_action: Approve the consumer rollout"), wantState: "Blocked", wantComment: "issue acceptance is not recorded"},
		{name: "unfinished policy refusal settles with source owner without relaning", change: &runpkg.NativeChange{Changed: true, ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, VersionError: "policy mismatch", VersionCode: "policy_mismatch"}, states: unfinishedWorkflow, humanReview: &no, finalMessage: unfinishedReport, wantSettled: true, wantContinue: true, roundTrip: true},
		{name: "unfinished refused Rework retains authentic source owner without relaning", change: &runpkg.NativeChange{Changed: true, ChangeID: "change_1", VersionError: "policy mismatch", VersionCode: "policy_mismatch"}, states: unfinishedWorkflow, sourceState: "Rework", humanReview: &no, finalMessage: unfinishedReport, wantSettled: true, wantContinue: true},
		{name: "typed unfinished published source cannot auto land", change: accepted, states: landing, finalMessage: "```detent-status\nschema: 1\nstatus: in_progress\nblockers: []\nhuman_action: null\n```", wantState: "In Review", wantComment: "detent-status in_progress"},
		{name: "malformed published report cannot auto land", change: accepted, states: landing, finalMessage: "```detent-status\nschema: 99\nstatus: complete\n```", wantState: "In Review", wantComment: "no valid complete detent-status disposition"},
		{name: "unchanged Rework after a review-conversation refusal goes to human review", change: accepted, states: rework, sourceState: "Rework", reviewed: &yes, recovery: refusedVersion("version_1"), wantState: "Rework", wantSameState: true, wantComment: "resolved none of the review conversations"},
		{name: "unchanged Rework after a review-conversation refusal holds without human review", retryCycles: true, change: accepted, states: unfinishedWorkflow, sourceState: "Rework", humanReview: &no, reviewed: &yes, recovery: refusedVersion("version_1"), wantState: "Rework", wantSameState: true, wantComment: "internal/app.go:12"},
		{name: "opted-out unchanged Rework after a review-conversation refusal keeps its review lane", change: accepted, states: unfinishedWorkflow, sourceState: "Rework", humanReview: &no, optout: true, reviewed: &yes, recovery: refusedVersion("version_1"), wantState: "Rework", wantSameState: true, wantComment: "resolved none of the review conversations"},
		{name: "Rework whose refused conversations are cleared lands", change: accepted, states: rework, sourceState: "Rework", humanReview: &no, reviewed: &yes, recovery: refusedVersion("version_1"), cleared: true, wantDirect: true, directLane: "Merging", wantComment: workspace.ReviewConversationsResolvedText},
		{name: "unreadable review conversation state retries as an instance failure", change: accepted, states: rework, sourceState: "Rework", reviewed: &yes, recovery: refusedVersion("version_1"), runErr: fmt.Errorf("%w: bad gateway", runpkg.ErrReviewConversationsUnavailable), turnStarted: true, wantSameState: true, wantContinue: true},
		{name: "Rework that published a new version after the refusal lands", change: accepted, states: rework, sourceState: "Rework", humanReview: &no, reviewed: &yes, recovery: refusedVersion("version_0"), wantDirect: true, directLane: "Merging"},
		{name: "refused completed Rework landing retains completion ownership", change: accepted, states: rework, sourceState: "Rework", humanReview: &no, reviewed: &yes, finalMessage: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```", updateErr: errors.New("stale fencing token"), wantState: "Merging", wantDeferred: true, roundTrip: true},
		{name: "gate passed Change survives failed version publication", sourceState: "In Progress", states: unfinishedWorkflow, humanReview: &no, turnStarted: true, runErr: errors.New("version publication failed"), change: &runpkg.NativeChange{Changed: true, ChangeID: "change_pending", BaseSHA: strings.Repeat("a", 40), HeadSHA: head, VersionError: "run_sequence_conflict"}, wantState: "Rework", wantContinue: true},
		{name: "publication outage retries current publisher", reviewed: &no, republish: true, change: &runpkg.NativeChange{Error: "hub unavailable"}, states: landing, wantDeferred: true},
		{name: "an unopened change is handed off, not reviewed", change: &runpkg.NativeChange{Changed: true, Error: "hub unavailable", HeadSHA: head, Files: 1}, states: workflow, wantDeferred: true},
		{name: "a workflow without the review lane is handed off, never ended", change: waiting, states: hosted, wantDeferred: true},
		{name: "a workflow without a terminal move is handed off", change: &runpkg.NativeChange{}, finalMessage: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```", states: []connector.WorkflowState{{Name: "In Progress", Dispatchable: true, Transitions: []string{"Blocked"}}, {Name: "Blocked"}}, wantDeferred: true},
		{name: "an unreadable workflow is handed off", change: waiting, statesErr: errors.New("hub unavailable"), wantDeferred: true},
		{name: "a refused lane write is handed off", change: waiting, states: workflow, updateErr: errors.New("stale fencing token"), wantDeferred: true},
		{name: "missing native result keeps ordinary continuation", states: workflow, wantOrdinary: true, wantContinue: true},
		{name: "dirty1067 prerequisite report retains native blocked handoff", states: workflow, finalMessage: prerequisiteReport, wantState: "Todo", wantComment: "detent-status blocked", diffStats: DiffStats{Status: "changed", FilesChanged: 2, TrackedPaths: []string{"inventory.go", "inventory_test.go"}}},
		{name: "clean prerequisite report retains the same blocked handoff", change: &runpkg.NativeChange{}, states: workflow, finalMessage: prerequisiteReport, wantState: "Todo", wantComment: "detent-status blocked"},
		{name: "terminal prerequisite is evaluated before blocked write", states: workflow, finalMessage: prerequisiteReport, blockerState: "Done", wantState: "Todo", wantComment: "detent-status blocked"},
		{name: "unfinished prerequisite still writes blocked", states: workflow, finalMessage: prerequisiteReport, blockerState: "In Progress", wantState: "Todo", wantComment: "detent-status blocked"},
		{name: "interrupted attempt then satisfied prerequisite does not reapply blocked", states: workflow, humanReview: &no, finalMessage: prerequisiteReport, blockerState: "Done", interrupted: true, wantState: "Todo", wantComment: "detent-status blocked"},
		{name: "interrupted attempt then unmet prerequisite retains blocked", states: workflow, humanReview: &no, finalMessage: prerequisiteReport, blockerState: "In Progress", interrupted: true, wantState: "Todo", wantComment: "detent-status blocked"},
		{name: "prerequisite handoff respects a workflow without Blocked", states: fourLanes, finalMessage: prerequisiteReport, wantState: "Todo"},
		{name: "prerequisite retains blocked owner and publication refusal", change: &runpkg.NativeChange{Changed: true, ChangeID: "change_1", VersionError: "policy mismatch"}, states: workflow, finalMessage: prerequisiteReport, humanReview: &no, wantState: "Todo", wantComment: "policy mismatch", roundTrip: true},
		{name: "no review Rework prerequisite retains readiness owner despite refusal", change: &runpkg.NativeChange{Changed: true, ChangeID: "change_1", VersionID: "version_1", Reviewed: true, VersionError: "unrelated source provenance", VersionCode: "invalid_request"}, states: unfinishedWorkflow, sourceState: "Rework", humanReview: &no, finalMessage: prerequisiteReport, wantState: "Rework", wantSameState: true, wantComment: "unrelated source provenance"},
		{name: "human hold retains authority despite publication refusal", change: &runpkg.NativeChange{Changed: true, ChangeID: "change_1", VersionError: "policy mismatch"}, states: blockedLanding, humanReview: &no, finalMessage: blockedHumanAction("Approve the migration"), wantHuman: true, wantAction: "Approve the migration"},
		{name: "malformed dirty prerequisite retains ordinary path", states: workflow, finalMessage: strings.Replace(prerequisiteReport, "schema: 1", "schema: 99", 1), wantOrdinary: true, wantContinue: true},
		{name: "human owned dirty prerequisite retains ordinary path", states: workflow, finalMessage: strings.Replace(prerequisiteReport, "    reason:", "    owner: human\n    reason:", 1), wantOrdinary: true, wantContinue: true},
		{name: "dirty tracked native Code keeps ordinary continuation", states: workflow, wantOrdinary: true, wantContinue: true, diffStats: DiffStats{Status: "changed", FilesChanged: 1, TrackedPaths: []string{"source.go"}}},
		{name: "dirty untracked native Rework keeps ordinary continuation", states: rework, sourceState: "Rework", wantOrdinary: true, wantContinue: true, diffStats: DiffStats{Status: "changed", FilesChanged: 1, UntrackedPaths: []string{"source.go"}}},
		{name: "late host source conflict preserves progress", states: rework, sourceState: "Rework", wantOrdinary: true, wantContinue: true, diffStats: DiffStats{Status: "changed", FilesChanged: 1, TrackedPaths: []string{"docs/invariants.md"}, TreeSHA: "committed-tree", Fingerprint: "late-host-conflict", RecoveryStateExpected: true, RecoveryStateAvailable: true}},
		{name: "late host conflict after replay preserves unpublished progress", states: rework, sourceState: "Rework", wantOrdinary: true, wantContinue: true, diffStats: DiffStats{Status: "changed", FilesChanged: 1, TrackedPaths: []string{"docs/invariants.md"}, UnpushedCommits: 1, TreeSHA: "committed-tree", Fingerprint: "late-host-conflict", RecoveryStateExpected: true, RecoveryStateAvailable: true}},
		{name: "already paused conflict left unresolved remains failure", states: rework, sourceState: "Rework", runErr: fmt.Errorf("finalize native work: %w: unresolved source conflicts: docs/invariants.md", workspace.ErrMergeResolutionInvalid), wantState: "In Review", diffStats: DiffStats{Status: "changed", FilesChanged: 1, TrackedPaths: []string{"docs/invariants.md"}, Fingerprint: "existing-conflict", RecoveryStateExpected: true, RecoveryStateAvailable: true}},
		{name: "non-native final question keeps the ordinary path", finalMessage: "May I merge?", plain: true, wantContinue: true},
		{name: "a connector without a workflow keeps the ordinary path", change: &runpkg.NativeChange{}, plain: true, wantContinue: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			issue := completionTransitionIssue(firstNonBlank(test.sourceState, "In Progress"), "")
			if test.releaseDelivery {
				issue.PRRepository = "https://github.com/example-org/example-project"
				issue.BranchName = "operator/release-pick"
				issue.PullRequest = &connector.PullRequest{Number: 7, State: "OPEN", BranchName: issue.BranchName, HeadSHA: head, BaseRef: "release/v1.2", BaseSHA: strings.Repeat("a", 40)}
			}
			if test.blockerState != "" {
				issue.DependencySource = connector.BlockedRefSourceNative
				issue.Metadata = map[string]string{"hub_profile": "native", "hub_revision": "6"}
			}
			if test.optout {
				issue.Labels = append(issue.Labels, "requires-human-review")
			}
			if (test.preInstance || errors.Is(test.runErr, runpkg.ErrWorkspacePreparation) || errors.Is(test.runErr, runpkg.ErrWorkerProcessReap) || errors.Is(test.runErr, runpkg.ErrValidatorInfrastructure) || errors.Is(test.runErr, runpkg.ErrReviewConversationsUnavailable)) && !errors.Is(test.runErr, runpkg.ErrNativeRecoveryRequired) && !errors.Is(test.runErr, runpkg.ErrExecutionAuthorityUnavailable) {
				test.runErr = decidedTestFailure{test.runErr, "instance"}
			}
			tick := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}, updateErr: test.updateErr}
			if test.handoffState != "" {
				tick.stateIssues[0].State = test.handoffState
			}
			if test.blockerState != "" {
				tick.resolvedIssues = []connector.Issue{{ID: "prerequisite", Identifier: "prj_6d4919bebd73446798e6cd807feda10e#411", State: test.blockerState, Closed: test.blockerState == "Done"}}
			}
			var tracker connector.Connector = &nativeWorkflowConnector{autoPromoteTickConnector: tick, states: test.states, statesErr: test.statesErr, reviewed: test.reviewed, reviewState: test.reviewState}
			if test.plain {
				tracker = tick
			}
			cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress", "Rework"}, TerminalStates: []string{"Done"}})
			if (test.wantInstance || test.wantDeferred) && len(test.states) > 0 && !dispatchableState(test.states, "In Progress") {
				cfg.ActiveStates = []string{"Todo", "Rework"}
			}
			if test.handoffState != "" {
				cfg.ActiveStates = append(cfg.ActiveStates, test.handoffState)
			}
			if test.delegated {
				cfg.IssueContract = &workflowconfig.IssueContract{Context: "## Issue Contract\n- Acceptance criteria\n\nAgent-authored criteria do not require human confirmation.\n"}
			}
			cfg.AutoPromote.SourceState = "In Review"
			cfg.AutoPromote.HumanReview = test.humanReview
			if test.reworkState != "" {
				cfg.AutoPromote.ReworkState = test.reworkState
			}
			attempts := &recordingWorkAttemptStore{}
			scheduling := &nativeCompletionScheduling{hubSchedulingSource: &hubSchedulingSource{}}
			publisher := &nativeCompletionPublisher{change: waiting}
			if test.republish {
				scheduling.execution = publisher
				if test.lifecycle == "refusal" {
					publisher.change = test.change
				}
			}
			scheduling.release = func() {
				for _, update := range tick.updates {
					if test.wantInstance && update.state == "Blocked" {
						t.Fatalf("instance claim released after a Blocked handoff: %v", tick.updates)
					}
				}
				if test.wantState != "" && !test.wantSameState && !test.wantDirect && (len(tick.updates) != 1 || tick.updates[0].state != test.wantState) {
					t.Fatalf("claim released before lane settlement: updates=%v, want=%s", tick.updates, test.wantState)
				}
			}
			metrics := &workflowMetricsRecorderSpy{}
			orch := &Orchestrator{cfg: cfg, connector: tracker, workAttempts: attempts, scheduling: scheduling, workflowMetrics: metrics}
			if test.machineAttempt > 0 {
				orch.workflowMetrics = &autoPromoteWorkflowMetricsRecorder{}
			}
			if native, ok := tracker.(*nativeWorkflowConnector); ok && test.reviewed == nil && test.change != nil {
				native.reviewed = &test.change.Reviewed
			}
			landingGate := &countingProjectDispatchGate{}
			prepareLanding := func(backend runpkg.Backend, execution runpkg.Execution) {
				var err error
				orch.supervisor, err = runpkg.NewSupervisor(backend, runpkg.SupervisorConfig{})
				if err != nil {
					t.Fatal(err)
				}
				orch.runResults = make(chan runpkg.Completion, 1)
				orch.globalDispatchGate = landingGate
				scheduling.execution = execution
			}
			var journey *nativeLandingJourney
			if test.wantDirect {
				journey = newNativeLandingJourney(t, issue, "", 200, false, false)
				prepareLanding(journey.runner, journey.execution)
			}
			state := newState(cfg)
			state.Draining = test.draining
			now := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
			if test.quotaWait {
				orch.setGitHubRESTCapacityOutage(&state, githubRESTBudgetEvidence{Consumer: "worker", CredentialIdentity: "runner", RateLimitKind: "primary_exhausted", ObservedAt: now, ResetAt: now.Add(time.Hour)}, now)
			}
			mode := firstNonBlank(test.mode, runpkg.RunModeImplement)
			runningTokens := TokenTotals{TotalTokens: 42}
			if test.preProvider {
				runningTokens = TokenTotals{}
			}
			state.Running[issue.ID] = Running{Issue: issue, Attempt: 1, WorkAttemptID: 42, Generation: 7, SessionID: "native-session", Tokens: runningTokens, Mode: mode, DispatchSourceState: issue.State, DispatchTargetState: issue.State, StartedAt: now.Add(-time.Minute)}
			if test.diffStats.TreeSHA != "" {
				running := state.Running[issue.ID]
				running.CompletionSourceStart = completionSourceStartRecord{Captured: true, Fingerprint: completionSourceFingerprint{WorkspaceTree: "dispatch-tree"}}
				state.Running[issue.ID] = running
			}
			if test.startHead != "" {
				running := state.Running[issue.ID]
				running.CompletionSourceStart = completionSourceStartRecord{Captured: true, WorkspaceHeadAvailable: true, Fingerprint: completionSourceFingerprint{WorkspaceHead: test.startHead}}
				state.Running[issue.ID] = running
			}
			if test.machineAttempt > 0 {
				running := state.Running[issue.ID]
				running.Attempt = test.machineAttempt
				state.Running[issue.ID] = running
			}
			state.Claimed[issue.ID] = Claimed{Issue: issue, ClaimedAt: now.Add(-time.Minute)}
			if test.interrupted {
				previous := cloneIssue(issue)
				previous.WorkpadSignal, _ = workpad.SignalFromComment(prerequisiteReport, "", "")
				previous.Comments = []connector.IssueComment{{Body: "## Codex Workpad\n\n" + prerequisiteReport}}
				running := state.Running[issue.ID]
				running.Issue = previous
				interrupted := newState(cfg)
				interrupted.Running[issue.ID] = running
				interrupted.Claimed[issue.ID] = state.Claimed[issue.ID]
				settlement := *scheduling
				settlement.hubSchedulingSource = &hubSchedulingSource{}
				settlement.release = nil
				owner := &Orchestrator{cfg: cfg, connector: tracker, workAttempts: &recordingWorkAttemptStore{}, scheduling: &settlement}
				event := runpkg.Completion{IssueID: issue.ID, Err: context.Canceled, CompletedAt: now, Request: runpkg.RunRequest{Mode: runpkg.RunModeImplement}, Result: runpkg.RunResult{TurnStarted: true}}
				if !owner.completeNativeChangeRun(t.Context(), &interrupted, event, running, runpkg.FinalStateFailed) || len(tick.updates) != 1 || tick.updates[0].state != "Todo" {
					t.Fatalf("interrupted attempt did not return to Todo: %v", tick.updates)
				}
				tick.updates = nil
				tick.stateIssues[0] = issue
				tracker.(*nativeWorkflowConnector).reasons = nil
				tracker.(*nativeWorkflowConnector).reasonCodes = nil
				state.Running[issue.ID] = running
			}
			finalState := test.finalState
			if finalState == "" {
				finalState = FinalStateCompleted
			}
			tokens := TokenTotals{TotalTokens: 42}
			if test.noUsage || test.preProvider {
				tokens = TokenTotals{}
			}
			diffStats := test.diffStats
			if !diffStatsPresent(diffStats) {
				diffStats = DiffStats{Status: "clean", HeadSHA: head}
			}
			var advance func()
			if strings.HasPrefix(test.lifecycle, "review_") {
				orch.now = func() time.Time { return now }
			}
			if test.lifecycle != "" && !strings.HasPrefix(test.lifecycle, "review_") {
				cfg.Claiming.LeaseTTL = 90 * time.Second
				cfg.Claiming.HeartbeatInterval = 30 * time.Second
				orch.cfg = cfg
				orch.now = func() time.Time { return now }
				orch.heartbeats = newHeartbeatManager(cfg, tracker, attempts, orch.now, nil, scheduling)
				expires := now.Add(cfg.Claiming.LeaseTTL)
				released := false
				scheduling.renew = func() (Claimed, error) {
					if released || !now.Before(expires) {
						return Claimed{}, ErrSchedulingClaimLost
					}
					expires = now.Add(cfg.Claiming.LeaseTTL)
					return Claimed{Issue: issue, Owner: "machine-a", LeaseRenewedAt: now, LeaseExpiresAt: expires}, nil
				}
				running := state.Running[issue.ID]
				running.WorkerProcess = startHeartbeatWorkerProcess(t, true)
				running.progress = newWorkerProgress(running, store.WorkAttemptHeartbeat{AttemptID: 42}, attempts, 1024)
				state.Running[issue.ID] = running
				state.Claimed[issue.ID] = Claimed{Issue: issue, Owner: "machine-a", LeaseExpiresAt: expires}
				orch.trackRunningHeartbeat(&state, running, state.Claimed[issue.ID], now)
				advance = func() {
					for range 7 {
						now = now.Add(cfg.Claiming.HeartbeatInterval)
						due := orch.heartbeats.due(now)
						if len(due) != 1 {
							t.Fatalf("host completion lost heartbeat owner: %d targets", len(due))
						}
						orch.heartbeats.execute(t.Context(), due[0])
						result := <-orch.heartbeats.results
						if !result.claimRenewed || !result.workAttemptRenewed || !result.workerChecked || result.workerAlive || result.heartbeat.AttemptID != 42 {
							t.Fatalf("exited provider lost existing ownership or appeared healthy: %#v", result)
						}
						orch.handleHeartbeatResult(&state, result)
					}
				}
				advance()
				tracker.(*nativeWorkflowConnector).beforeStates = advance
				publisher.prepare = advance
				release := scheduling.release
				scheduling.release = func() {
					advance()
					release()
					if !now.Before(expires) {
						t.Fatal("completion released an expired existing lease")
					}
					released = scheduling.releaseError == nil
				}
				if test.lifecycle == "release" {
					scheduling.releaseError = errors.Join(ErrSchedulingUnavailable, errors.New("native Finish publication unavailable"))
				}
				if test.lifecycle == "cancel" {
					orch.cancelRunning(&state, issue.ID, "test.cancellation")
					if len(orch.heartbeats.due(now.Add(time.Hour))) != 0 {
						t.Fatal("true cancellation retained renewal ownership")
					}
					tracker.(*nativeWorkflowConnector).beforeStates = nil
					scheduling.release = release
				}
			}
			event := runpkg.Completion{
				IssueID: issue.ID, CompletedAt: now, Err: test.runErr,
				Request: runpkg.RunRequest{Mode: mode, WorkAttemptID: 42, Generation: 7},
				Result:  runpkg.RunResult{FinalState: finalState, FinalMessage: test.finalMessage, NativeChange: test.change, Tokens: tokens, DiffStats: diffStats, TurnStarted: test.turnStarted || test.wantInstance || test.wantSettled || test.diffStats.Fingerprint != "", ReviewConversationsCleared: test.cleared},
			}
			if test.reusedAttempt != "" {
				copy := *event.Result.NativeChange
				copy.ReusedDispositionAttemptID = test.reusedAttempt
				event.Result.NativeChange = &copy
			}
			if test.recovery != nil {
				event.Request.Execution = &nativeLandingJourneyExecution{recovery: *test.recovery}
			}
			if test.wantDirect {
				change := *event.Result.NativeChange
				change.HeadSHA = journey.target.HeadSHA
				event.Result.NativeChange = &change
				if test.recovery != nil {
					recovery := refusedVersion(test.recovery.Change.VersionID)
					recovery.Change.HeadSHA = change.HeadSHA
					recovery.Attempts[0].Runtime.Landing.HeadSHA = change.HeadSHA
					journey.execution.recovery = *recovery
				}
				event.Request.Execution = journey.execution
				event.Request.DeferExecutionFinish = true
				event.Result.TokenUSD = 0.25
				event.Request.OnActivityUpdate = func(runpkg.AgentActivityUpdate) error { return context.Canceled }
			}
			landingHandoff := &nativeLandingHandoffExecution{}
			if test.landingHandoff {
				event.Request.Execution = landingHandoff
			}
			if test.roundTrip {
				data, err := json.Marshal(newDeferredCompletion(event, state.Running[issue.ID], errors.New("lane unavailable"), now))
				if err != nil {
					t.Fatal(err)
				}
				var restored deferredCompletion
				if err := json.Unmarshal(data, &restored); err != nil {
					t.Fatal(err)
				}
				event = restored.completion()
			}
			if test.wantOrdinary && orch.completeNativeChangeRun(t.Context(), &state, event, state.Running[issue.ID], finalState) {
				t.Fatal("nil native result bypassed ordinary continuation ownership")
			}
			legacyReviewReplay := test.lifecycle == "review_timeout" || test.lifecycle == "review_rework" || test.lifecycle == "review_head" || test.lifecycle == "review_operator" || test.lifecycle == "review_expired"
			if legacyReviewReplay {
				orch.deferTrackerUnavailableCompletion(t.Context(), &state, event, state.Running[issue.ID], errNativeReviewPending)
			} else {
				orch.handleRunResult(t.Context(), &state, event)
			}
			if change := event.Result.NativeChange; change != nil && (change.VersionID != "" || change.ChangeID != "" && change.Changed && change.HeadSHA != "") {
				if native, ok := tracker.(*nativeWorkflowConnector); ok {
					for _, reason := range native.reasonCodes {
						if reason == terminalAttemptWithoutWorkProductReason {
							t.Fatal("published version was classified as without work product")
						}
					}
				}
				for _, receipt := range attempts.completions {
					if receipt.ErrorClass == terminalAttemptWithoutWorkProductReason {
						t.Fatal("published version receipt was classified as without work product")
					}
				}
			}
			if test.machineAttempt > 0 {
				wantDelay := map[int]time.Duration{3: 80 * time.Second, 4: 160 * time.Second, 5: 300 * time.Second, 8: 300 * time.Second}[test.machineAttempt]
				assertCompletionMachineRetry(t, orch, state, issue.ID, event.CompletedAt, test.machineAttempt+1, wantDelay)
				if scheduling.releases != 1 {
					t.Fatalf("lease releases = %d, want 1", scheduling.releases)
				}
			}
			if test.landingHandoff {
				retry := state.Retry[issue.ID]
				receipt := landingHandoff.observed
				if len(state.deferredCompletions) != 0 || scheduling.releases != 1 || len(attempts.completions) != 1 || len(state.Completed) != 0 || retry.Issue.State != test.wantState {
					t.Fatalf("landing retained the old owner or wrong lane: retry=%#v releases=%d completions=%#v", retry, scheduling.releases, attempts.completions)
				}
				if !receipt.Waiting || receipt.HeadSHA != head || receipt.VersionID != test.change.VersionID || retry.Issue.NativeLandingHeadSHA != head || orch.dispatchMode(t.Context(), &state, retry.Issue) != runpkg.RunModeMerge {
					t.Fatalf("handed-off landing lost its exact reviewed source: receipt=%#v retry=%#v", receipt, retry)
				}
				return
			}
			if legacyReviewReplay {
				if len(state.deferredCompletions) != 1 || !state.Retry[issue.ID].CompletionDeferred || scheduling.releases != 0 || len(attempts.completions) != 0 || tick.stateIssues[0].State != issue.State {
					t.Fatalf("published unreviewed version lost completion ownership: deferred=%d releases=%d completions=%d lane=%s", len(state.deferredCompletions), scheduling.releases, len(attempts.completions), tick.stateIssues[0].State)
				}
				native := tracker.(*nativeWorkflowConnector)

				last := attempts.heartbeats[len(attempts.heartbeats)-1]
				if last.WaitReason != string(gate.ReasonAutomatedReviewMissing) || !strings.Contains(last.StatusMessage, "waiting on review evidence") || strings.Contains(last.StatusMessage, "without work product") {
					t.Fatalf("missing review cause: %+v", last)
				}
				record, err := decodeDeferredCompletion(store.WorkAttempt{ID: 42, WorkerMetadataJSON: last.WorkerMetadataJSON})
				if err != nil {
					t.Fatal(err)
				}
				if record.Result.NativeChange.VersionID != "version_1" || record.Result.NativeChange.HeadSHA != head {
					t.Fatal("review wait lost immutable source")
				}
				state = newState(cfg)
				orch.recoverDeferredCompletions(t.Context(), &state, []store.WorkAttempt{{ID: 42, Phase: deferredCompletionPhase, WorkerMetadataJSON: last.WorkerMetadataJSON}}, now)
				now = now.Add(time.Minute)
				native.reviewed = &yes
				expected := issue.State
				if issue.State == "Rework" {
					expected = "Merging"
				}
				lands := true
				switch test.lifecycle {
				case "review_timeout":
					native.reviewErr = context.DeadlineExceeded
					if orch.retryDeferredCompletions(t.Context(), &state, now) || scheduling.releases != 0 {
						t.Fatal("Hub timeout lost completion")
					}
					now = now.Add(time.Minute)
					native.reviewErr = nil
					native.states = landingRequired
					expected = "Merging"
					prepareLanding(FakeRunner{}, &nativeLandingJourneyExecution{})
					tick.updateErr = context.DeadlineExceeded
					if orch.retryDeferredCompletions(t.Context(), &state, now) || scheduling.releases != 0 {
						t.Fatal("lane timeout lost completion")
					}
					now = now.Add(time.Minute)
					tick.updateErr = nil
				case "review_rework":
					lands = false
					native.reviewState = &connector.ChangeReview{Current: true, ChangesRequested: true}
					expected = "Rework"
				case "review_head":
					lands = false
					native.reviewState = &connector.ChangeReview{}
					expected = issue.State
				case "review_operator":
					lands = false
					tick.stateIssues[0].State = "Blocked"
					expected = "Blocked"
				case "review_expired":
					lands = false
					orch.scheduling = &completionRestartScheduling{hubSchedulingSource: &hubSchedulingSource{}, restoreError: runpkg.ErrExecutionAuthorityUnavailable}
					record := state.deferredCompletions[issue.ID]
					record.AuthorityRestored = false
					state.deferredCompletions[issue.ID] = record
					expected = issue.State
				}
				if lands && orch.supervisor == nil {
					prepareLanding(FakeRunner{}, &nativeLandingJourneyExecution{})
				}
				if !orch.retryDeferredCompletions(t.Context(), &state, now) || len(state.deferredCompletions) != 0 {
					t.Fatal("genuine review result did not settle")
				}
				orch.retryDeferredCompletions(t.Context(), &state, now.Add(time.Minute))
				if lands {
					running := state.Running[issue.ID]
					if running.Mode != runpkg.RunModeMerge || tick.stateIssues[0].State != expected || len(attempts.completions) != 0 || scheduling.releases != 0 {
						t.Fatalf("approved review lost its held attempt: mode=%s lane=%s completions=%d releases=%d", running.Mode, tick.stateIssues[0].State, len(attempts.completions), scheduling.releases)
					}
					defer running.cancel()
					landed := <-orch.runResults
					<-running.done
					if landed.Request.WorkAttemptID != 42 || landed.Request.Generation != 7 || landed.Request.Execution != scheduling.execution {
						t.Fatalf("review replay replaced execution authority: %+v", landed.Request)
					}
					return
				}
				if tick.stateIssues[0].State != expected || len(attempts.completions) != 1 {
					t.Fatalf("review replay: lane=%s want=%s completions=%d", tick.stateIssues[0].State, expected, len(attempts.completions))
				}
				return
			}
			if strings.HasPrefix(test.lifecycle, "review_") {
				retry := state.Retry[issue.ID]
				if len(state.deferredCompletions) != 0 || retry.CompletionDeferred || scheduling.releases != 1 || len(attempts.completions) != 1 || tick.stateIssues[0].State != issue.State {
					t.Fatalf("published review did not hand off: retry=%#v releases=%d completions=%d lane=%s", retry, scheduling.releases, len(attempts.completions), tick.stateIssues[0].State)
				}
				if !strings.Contains(retry.Error, "Review the published Change version") || retry.Attempt != 2 {
					t.Fatalf("review retry lost its source-bound next step: %#v", retry)
				}
				return
			}

			if forwarded, ok := tracker.(*nativeWorkflowConnector); ok {
				for i, code := range forwarded.reasonCodes {
					if code == "" || code == "worker_progress" || strings.TrimSpace(forwarded.reasons[i]) == "" {
						t.Fatalf("native completion lost its transition reason: code=%q detail=%q", code, forwarded.reasons[i])
					}
				}
			}
			if test.preProvider {
				if len(state.Completed) != 0 {
					t.Fatalf("unexpected state after completion: retry=%+v blocked=%+v", state.Retry, state.Blocked)
				}
				if test.change != nil && test.change.VersionCode == workspace.LandRefusalHeadMoved {
					retry := state.Retry[issue.ID]
					if tick.stateIssues[0].State != "Rework" || retry.Issue.State != "Rework" || len(state.Blocked) != 0 {
						t.Fatalf("published history refusal did not retry in Rework: updates=%v, retry lane=%q", tick.updates, retry.Issue.State)
					}
					return
				}
				if test.preInstance {
					retry, retried := state.Retry[issue.ID]
					if tick.stateIssues[0].State != issue.State || len(tick.updates) != 0 || len(tick.comments) != 0 || len(state.Blocked) != 0 || len(state.Claimed) != 0 || scheduling.releases != 1 || !retried || retry.Attempt != 2 || !retry.DueAt.After(now) || !dispatchableState(test.states, retry.Issue.State) {
						t.Fatalf("pre-provider recovery did not retry the instance in its lane: updates=%v retry=%+v releases=%d", tick.updates, retry, scheduling.releases)
					}
					if len(attempts.completions) != 1 {
						t.Fatalf("instance completion receipts = %v", attempts.completions)
					}
					receipt := attempts.completions[0]
					if receipt.TerminalState != store.WorkAttemptTerminalFailure || receipt.ErrorClass != workAttemptErrorWorkspace || !strings.Contains(receipt.ErrorMessage, test.runErr.Error()) || !allowanceInfrastructureAttempt(store.WorkAttempt{TerminalState: receipt.TerminalState, ErrorClass: receipt.ErrorClass, MetricsJSON: receipt.MetricsJSON, WorkerMetadataJSON: receipt.WorkerMetadataJSON}) {
						t.Fatalf("pre-provider recovery lost infrastructure attribution: %+v", receipt)
					}
					return
				}
				if test.wantAuthority {
					if tick.stateIssues[0].State != issue.State || len(tick.comments) != 0 || len(state.deferredCompletions) != 0 || len(state.Retry) != 0 || len(attempts.completions) != 1 || attempts.completions[0].TerminalState != store.WorkAttemptTerminalAbandoned {
						t.Fatal("lost native authority fabricated lane settlement or retained obsolete replay")
					}
					return
				}
				if test.wantDeferred {
					record, retained := state.deferredCompletions[issue.ID]
					if !retained || !record.NativeRecoveryRequired || record.Request.Mode != mode || !state.Retry[issue.ID].CompletionDeferred || scheduling.releases != 0 || len(attempts.completions) != 0 || tick.stateIssues[0].State != issue.State || len(tick.comments) != 0 {
						t.Fatal("refused native handoff lost durable refusal, authority, or lane")
					}
					return
				}
				if len(state.Retry) != 0 || scheduling.releases != 1 || len(attempts.completions) != 1 || attempts.completions[0].TerminalState != store.WorkAttemptTerminalCancelled || attempts.completions[0].ErrorClass != workAttemptErrorWorkspace || tick.stateIssues[0].State != "Blocked" || len(tick.comments) != 0 {
					t.Fatal("permanent native refusal did not settle Blocked without coding retry")
				}
				return
			}
			if test.lifecycle == "refusal" {
				if !state.Retry[issue.ID].CompletionDeferred || scheduling.releases != 0 || len(attempts.completions) != 0 {
					t.Fatal("workflow outage lost retained refusal authority")
				}
				tracker.(*nativeWorkflowConnector).statesErr = nil
				advance()
				if !orch.retryDeferredCompletions(t.Context(), &state, now) || publisher.prepared != 1 {
					t.Fatal("unchanged settled refusal replayed publication instead of settling")
				}
				for range 3 {
					now = now.Add(cfg.Claiming.LeaseTTL)
					orch.retryDeferredCompletions(t.Context(), &state, now)
				}
				if publisher.prepared != 1 || len(state.deferredCompletions) != 0 || len(state.Retry) != 1 || state.Retry[issue.ID].CompletionDeferred || len(state.Claimed) != 0 || len(orch.heartbeats.due(now)) != 0 {
					t.Fatal("settled refusal retained publication replay or lease renewal")
				}
			}
			if test.lifecycle == "release" {
				if !state.Retry[issue.ID].CompletionDeferred || len(attempts.completions) != 0 || len(state.Completed) != 0 {
					t.Fatal("release outage retired the completed source owner")
				}
				advance()
				scheduling.releaseError = nil
				if !orch.retryDeferredCompletions(t.Context(), &state, now) {
					t.Fatal("retained release did not settle")
				}
			}
			if test.lifecycle == "defer" || test.lifecycle == "lost" || test.lifecycle == "interrupted" {
				advance()
				last := attempts.heartbeats[len(attempts.heartbeats)-1]
				record, err := decodeDeferredCompletion(store.WorkAttempt{ID: 42, WorkerMetadataJSON: last.WorkerMetadataJSON})
				if err != nil || record.Result.NativeChange == nil || record.Running.Generation != 7 || record.Running.WorkAttemptID != 42 {
					t.Fatalf("renewal lost deferred source evidence: %#v, %v", record, err)
				}
				if test.lifecycle == "lost" {
					scheduling.renew = func() (Claimed, error) { return Claimed{}, ErrSchedulingClaimLost }
					now = now.Add(cfg.Claiming.HeartbeatInterval)
					due := orch.heartbeats.due(now)
					orch.heartbeats.execute(t.Context(), due[0])
					orch.handleHeartbeatResult(&state, <-orch.heartbeats.results)
					retained, ok := state.deferredCompletions[issue.ID]
					if !ok || !reflect.DeepEqual(retained.Result, record.Result) || !state.Retry[issue.ID].CompletionDeferred || len(orch.heartbeats.due(now.Add(time.Hour))) != 0 || publisher.prepared != 0 || len(attempts.completions) != 0 {
						t.Fatal("lost fence discarded deferred source or retained renewal ownership")
					}
					publisher.validationErr = runpkg.ErrExecutionAuthorityUnavailable
					scheduling.release = nil
					orch.retryDeferredCompletions(t.Context(), &state, now.Add(time.Hour))
					if len(state.deferredCompletions) != 0 || len(state.Claimed) != 0 || len(orch.heartbeats.due(now.Add(time.Hour))) != 0 || publisher.prepared != 0 || len(tick.updates) != 0 || len(attempts.completions) != 1 || attempts.completions[0].TerminalState != store.WorkAttemptTerminalAbandoned {
						t.Fatal("lost fence revived deferred publication")
					}
					return
				}
				if test.lifecycle == "interrupted" {
					publisher.validationErr = test.validationErr
					if orch.retryDeferredCompletions(t.Context(), &state, now) {
						t.Fatal("interrupted validation settled completed provider result")
					}
					retained, ok := state.deferredCompletions[issue.ID]
					if !ok || retained.Error != "" || !reflect.DeepEqual(retained.Result, record.Result) || len(state.Claimed) != 1 || scheduling.releases != 0 || len(attempts.completions) != 0 || publisher.prepared != 0 || len(state.Running) != 0 {
						t.Fatal("interrupted validation abandoned authority or changed completed result")
					}
					last = attempts.heartbeats[len(attempts.heartbeats)-1]
					persisted, err := decodeDeferredCompletion(store.WorkAttempt{ID: 42, WorkerMetadataJSON: last.WorkerMetadataJSON})
					if err != nil || persisted.Error != "" || !reflect.DeepEqual(persisted.Result, record.Result) {
						t.Fatalf("interrupted validation lost durable completed result: %+v, %v", persisted, err)
					}
					publisher.validationErr = nil
					now = state.Retry[issue.ID].DueAt
				}
				if !orch.retryDeferredCompletions(t.Context(), &state, now) || publisher.prepared != 1 {
					t.Fatal("retained completion did not publish exactly once")
				}
				test.change = publisher.change
			}
			if test.lifecycle != "" {
				if len(orch.heartbeats.due(now.Add(time.Hour))) != 0 {
					t.Fatal("renewal continued after terminal release")
				}
			}
			if test.wantDirect {
				var wantUpdates int
				if test.directLane != "" {
					wantUpdates = 1
					if len(tick.updates) != 1 || tick.updates[0].state != test.directLane || state.Running[issue.ID].Issue.State != test.directLane {
						t.Fatalf("continuation did not retain the required lane move: running=%v moves=%v", state.Running, tick.updates)
					}
				}
				if state.Running[issue.ID].Mode != runpkg.RunModeMerge || len(tick.updates) != wantUpdates || len(attempts.completions) != 0 || scheduling.releases != 0 || len(state.deferredCompletions) != 0 || landingGate.tryAcquireCalls != 0 {
					t.Fatalf("direct landing lost source authority: running=%v moves=%v attempts=%v releases=%d", state.Running, tick.updates, attempts.completions, scheduling.releases)
				}
				select {
				case landed := <-orch.runResults:
					if landed.Request.Execution != event.Request.Execution || landed.Request.WorkAttemptID != event.Request.WorkAttemptID || landed.Request.Generation != event.Request.Generation {
						t.Fatalf("landing replaced the implementation attempt: %+v", landed.Request)
					}
					if test.wantComment != "" && (len(tick.comments) != 1 || !strings.Contains(tick.comments[0].body, test.wantComment)) {
						t.Fatalf("held landing lost the source comment: %+v", tick.comments)
					}
					if landed.Err != nil || landed.Result.NativeLanding == nil || !landed.Result.NativeLanding.Landed || journey.execution.started != 1 || len(journey.execution.recorded) != 1 || journey.provider.calls.Load() != 0 {
						t.Fatalf("direct landing failed or restarted provider: %+v, err=%v", landed.Result, landed.Err)
					}
					if nativeLandingGit(t, t.Context(), journey.remote, "rev-parse", "refs/heads/main") != landed.Result.NativeLanding.MergeSHA {
						t.Fatal("direct landing did not push the recorded merge")
					}
					tick.stateIssues[0].State = "Done"
					orch.handleRunResult(t.Context(), &state, landed)
				case <-t.Context().Done():
					t.Fatal(t.Context().Err())
				}
				if len(state.deferredCompletions) != 0 || len(state.Retry) != 0 || len(state.Running) != 0 || len(state.Claimed) != 0 || scheduling.releases != 1 || len(attempts.completions) != 1 || tick.stateIssues[0].State != "Done" {
					t.Fatalf("direct landing did not settle: deferred=%d retry=%d running=%d claims=%d releases=%d attempts=%d", len(state.deferredCompletions), len(state.Retry), len(state.Running), len(state.Claimed), scheduling.releases, len(attempts.completions))
				}
				var metrics struct {
					TokenUSD float64 `json:"token_usd"`
				}
				if err := json.Unmarshal([]byte(attempts.completions[0].MetricsJSON), &metrics); err != nil || metrics.TokenUSD != 0.25 {
					t.Fatalf("landing lost source usage: %s, %v", attempts.completions[0].MetricsJSON, err)
				}
				return
			}

			if test.wantSettled {
				if test.republish && test.runErr == nil && finalState == runpkg.FinalStateCompleted {
					if len(publisher.observations) == 0 || publisher.observations[len(publisher.observations)-1].Completion == nil || publisher.observations[len(publisher.observations)-1].Completion.AcceptanceRecorded || publisher.observations[len(publisher.observations)-1].Completion.ObservedAt.IsZero() {
						t.Fatalf("settled refusal omitted host nonacceptance observation: %+v", publisher.observations)
					}
				}
				wantTransitions := 0
				if test.wantState != "" && !test.wantSameState {
					wantTransitions = 1
				}
				if len(tick.updates) != wantTransitions || test.wantState != "" && tick.stateIssues[0].State != test.wantState || (!test.wantParked && (len(tick.comments) != 0 || len(state.Blocked) != 0)) || len(state.Completed) != 0 || (len(state.Retry) > 0) != test.wantContinue || len(state.deferredCompletions) != 0 || len(state.Claimed) != 0 || scheduling.releases != 1 || len(attempts.completions) != 1 {
					t.Fatalf("native settlement accepted, relaned, or replayed immutable outcome: updates=%v completed=%v retry=%v releases=%d attempts=%v", tick.updates, state.Completed, state.Retry, scheduling.releases, attempts.completions)
				}
				if test.wantParked {
					park := state.Blocked[issue.ID]
					if park.Reason != workAttemptErrorRunner || park.Recovery == nil || park.Recovery.Owner != blockedRecoveryOwnerOperator || !strings.Contains(park.Recovery.OperatorRemedy, head) {
						t.Fatalf("unchanged Rework lost its durable operator hold: %+v", park)
					}
					if test.wantFindings && (!strings.Contains(park.Recovery.OperatorRemedy, "finding-1") || !strings.Contains(park.Recovery.OperatorRemedy, "finding-2") || strings.Contains(park.Recovery.OperatorRemedy, "old-finding")) {
						t.Fatalf("park named the wrong standing findings: %s", park.Recovery.OperatorRemedy)
					}
					if test.auditFindings && (!strings.Contains(park.Recovery.OperatorRemedy, "audit-finding-1") || !strings.Contains(park.Recovery.OperatorRemedy, "audit-finding-2") || strings.Contains(park.Recovery.OperatorRemedy, "resolved-finding")) {
						t.Fatalf("park named the wrong standing audit findings: %s", park.Recovery.OperatorRemedy)
					}
				}
				if test.wantFindings && (!strings.Contains(state.Retry[issue.ID].Error, "finding-1") || !strings.Contains(state.Retry[issue.ID].Error, "finding-2") || strings.Contains(state.Retry[issue.ID].Error, "old-finding")) {
					t.Fatalf("retry omitted current rejection evidence: %+v", state.Retry[issue.ID])
				}
				if test.auditFindings && (!strings.Contains(state.Retry[issue.ID].Error, "audit-finding-1") || !strings.Contains(state.Retry[issue.ID].Error, "audit-finding-2") || strings.Contains(state.Retry[issue.ID].Error, "resolved-finding")) {
					t.Fatalf("retry omitted current audit evidence: %+v", state.Retry[issue.ID])
				}
				for _, detail := range test.retryDetails {
					if !strings.Contains(state.Retry[issue.ID].Error, detail) {
						t.Fatalf("retry omitted %q: %+v", detail, state.Retry[issue.ID])
					}
				}
				wantTerminal := test.wantTerminal
				if wantTerminal == "" {
					wantTerminal = terminalStateForRun(test.runErr, finalState)
				}
				if attempts.completions[0].TerminalState != wantTerminal || wantTerminal == store.WorkAttemptTerminalSuccess && attempts.completions[0].ErrorClass != "" && attempts.completions[0].ErrorClass != terminalAttemptWithoutWorkProductReason || state.TokenTotals.TotalTokens != 42 {
					t.Fatalf("settlement lost provider accounting: %+v", attempts.completions[0])
				}
				var metadata struct {
					ChangeID                  string `json:"native_change_id"`
					VersionID                 string `json:"native_version_id"`
					HeadSHA                   string `json:"native_head_sha"`
					VersionError              string `json:"native_version_error"`
					VersionCode               string `json:"native_version_code"`
					ValidatorAttribution      string `json:"validator_attribution"`
					ImplementationAttribution string `json:"implementation_review_attribution"`
					AuditAttribution          string `json:"security_audit_attribution"`
				}
				if err := json.Unmarshal([]byte(attempts.completions[0].WorkerMetadataJSON), &metadata); err != nil {
					t.Fatal(err)
				}
				if test.change != nil && (metadata.ChangeID != test.change.ChangeID || metadata.VersionID != test.change.VersionID || metadata.HeadSHA != test.change.HeadSHA || metadata.VersionError != test.change.VersionError || metadata.VersionCode != test.change.VersionCode) {
					t.Fatalf("settlement lost genuine source evidence: %+v", metadata)
				}
				for range 3 {
					orch.retryDeferredCompletions(t.Context(), &state, now.Add(time.Hour))
				}
				if len(attempts.completions) != 1 || scheduling.releases != 1 || len(state.deferredCompletions) != 0 {
					t.Fatal("settled immutable outcome replayed completion")
				}
				return
			}
			if test.handoffState != "" {
				if tick.stateIssues[0].State != test.handoffState || len(tick.updates) != 0 || len(state.Running) != 0 || len(state.Claimed) != 0 || len(state.Retry) != 0 || len(state.deferredCompletions) != 0 || scheduling.releases != 1 || len(attempts.completions) != 1 {
					t.Fatalf("finished attempt replaced active handoff: lane=%s updates=%v releases=%d", tick.stateIssues[0].State, tick.updates, scheduling.releases)
				}
				return
			}
			if test.wantInstance {
				lane := issue.State
				for _, update := range tick.updates {
					if update.state == "Blocked" {
						t.Fatalf("instance report parked the issue in Blocked: updates=%v", tick.updates)
					}
					if test.updateErr == nil {
						lane = update.state
					}
				}
				if _, retried := state.Retry[issue.ID]; retried != stateIn(lane, cfg.ActiveStates) || len(tick.comments) != 0 || len(state.Blocked) != 0 || len(state.Completed) != 0 || len(state.Claimed) != 0 || scheduling.releases != 1 {
					t.Fatalf("instance report did not retry in its lane: lane=%s updates=%v blocked=%v retry=%v completed=%v claims=%v releases=%d", lane, tick.updates, state.Blocked, state.Retry, state.Completed, state.Claimed, scheduling.releases)
				}
				if len(attempts.completions) != 1 || attempts.completions[0].TerminalState != store.WorkAttemptTerminalSuccess || attempts.completions[0].ErrorClass != "" {
					t.Fatalf("instance report lost provider success: %#v", attempts.completions)
				}
				var metadata struct {
					Evidence     []telemetry.BlockerEvidence `json:"blocker_evidence"`
					ChangeID     string                      `json:"native_change_id"`
					VersionError string                      `json:"native_version_error"`
					VersionCode  string                      `json:"native_version_code"`
				}
				if err := json.Unmarshal([]byte(attempts.completions[0].WorkerMetadataJSON), &metadata); err != nil {
					t.Fatal(err)
				}

				if len(metadata.Evidence) != 1 || metadata.Evidence[0].Owner != workpad.BlockerOwnerInstance || metadata.Evidence[0].Reference != "instance:worker-loopback" || !strings.Contains(metadata.Evidence[0].Reason, "EPERM") || metadata.Evidence[0].RecordedAt == nil || !metadata.Evidence[0].RecordedAt.Equal(now) || test.change != nil && metadata.ChangeID != test.change.ChangeID {
					t.Fatalf("instance or source evidence lost: %#v", metadata)
				}
				if test.change != nil && (metadata.VersionError != test.change.VersionError || metadata.VersionCode != test.change.VersionCode) {
					t.Fatalf("instance completion lost publication refusal: %#v", metadata)
				}
				var metrics struct {
					Tokens int `json:"total_tokens"`
					Turns  int `json:"turns"`
				}
				if err := json.Unmarshal([]byte(attempts.completions[0].MetricsJSON), &metrics); err != nil || metrics.Tokens != 42 || metrics.Turns != 1 || state.TokenTotals.TotalTokens != 42 || state.DiffStats[issue.ID].HeadSHA != head {
					t.Fatalf("instance report lost genuine usage: %#v, %v", metrics, err)
				}
				for range 3 {
					orch.retryDeferredCompletions(t.Context(), &state, now.Add(time.Hour))
				}
				if len(attempts.completions) != 1 || scheduling.releases != 1 || len(state.deferredCompletions) != 0 {
					t.Fatal("instance completion replayed after settlement")
				}
				return
			}
			if test.wantAbandoned {
				wantError := "final diff unavailable"
				if runpkg.UnretiredProviderSession(test.runErr) {
					wantError = runpkg.ErrProviderSessionUnretired.Error()
					if scheduling.releases != 0 {
						t.Fatal("released claim while validator retirement is unverified")
					}
				}
				if len(attempts.completions) != 1 || attempts.completions[0].TerminalState != store.WorkAttemptTerminalAbandoned || !strings.Contains(attempts.completions[0].ErrorMessage, wantError) {
					t.Fatalf("native authority failure = %#v", attempts.completions)
				}
				if test.updateErr == nil && len(tick.updates) != 0 || tick.stateIssues[0].State != issue.State || len(state.Blocked) != 0 || len(state.Completed) != 0 || len(state.deferredCompletions) != 0 {
					t.Fatal("native authority failure changed the issue or repeated an obsolete completion")
				}
				return
			}
			retry, retried := state.Retry[issue.ID]
			_, deferred := state.deferredCompletions[issue.ID]
			if deferred != test.wantDeferred || test.wantDeferred && !retry.CompletionDeferred {
				t.Fatalf("deferred = %t (retry %#v), want %t", deferred, retry, test.wantDeferred)
			}
			if test.republish && test.lifecycle == "" {
				if len(tick.updates) != 0 || len(attempts.completions) != 0 {
					t.Fatal("publication outage completed or changed issue")
				}
				if !orch.retryDeferredCompletions(t.Context(), &state, state.Retry[issue.ID].DueAt.Add(time.Second)) {
					t.Fatal("publisher retry remained deferred")
				}
				if publisher.prepared != 1 || len(state.deferredCompletions) != 0 || len(tick.updates) != 1 || tick.updates[0].state != "In Review" || len(attempts.completions) != 1 || attempts.completions[0].TerminalState != store.WorkAttemptTerminalSuccess {
					t.Fatalf("retry did not publish same completed result: publisher=%d updates=%+v attempts=%+v", publisher.prepared, tick.updates, attempts.completions)
				}
				return
			}
			machineRetry := !test.wantContinue && !test.wantDeferred && test.wantState != "" && (test.wantState == "Rework" || test.wantState == "Fixing" || test.wantState == "Todo") && test.runErr == nil && !test.wantHuman
			if continued := retried && !retry.CompletionDeferred; continued != (test.wantContinue || machineRetry) {
				t.Fatalf("continuation scheduled = %t, want %t", continued, test.wantContinue)
			}
			if test.wantOrdinary {
				if len(tick.updates) != 0 || len(state.Blocked) != 0 || len(state.deferredCompletions) != 0 {
					t.Fatal("ordinary continuation acquired native completion effects")
				}
				if test.diffStats.Fingerprint != "" {
					if len(attempts.completions) != 1 {
						t.Fatalf("continuation lost attempt receipt: %#v", attempts.completions)
					}
					receipt := attempts.completions[0]
					var metadata struct {
						Progress implementProgressRecord `json:"completion_progress"`
					}
					if err := json.Unmarshal([]byte(receipt.WorkerMetadataJSON), &metadata); err != nil {
						t.Fatal(err)
					}
					if receipt.TerminalState != store.WorkAttemptTerminalSuccess || receipt.ErrorClass != "" || metadata.Progress.Reason != "signature_changed" || metadata.Progress.WorkspaceDiffStats.Fingerprint != test.diffStats.Fingerprint {
						t.Fatalf("host integration conflict lost successful source progress: receipt=%#v metadata=%#v", receipt, metadata)
					}
					if terminalAttemptRetryableFailure(telemetry.WorkAttempt{TerminalState: string(receipt.TerminalState), ErrorClass: receipt.ErrorClass}) || retry.Attempt != 1 {
						t.Fatal("successful host-conflict continuation consumed failure allowance")
					}
					var metrics struct {
						Tokens int `json:"total_tokens"`
						Turns  int `json:"turns"`
					}
					if err := json.Unmarshal([]byte(receipt.MetricsJSON), &metrics); err != nil || metrics.Tokens != 42 || metrics.Turns != 1 || state.TokenTotals.TotalTokens != 42 {
						t.Fatalf("host-conflict continuation lost actual session cost: metrics=%+v error=%v", metrics, err)
					}
				}
				return
			}
			if test.wantReason != "" || test.wantSummary != "" {
				found := false
				for _, comment := range tick.comments {
					found = found || strings.Contains(comment.body, test.wantReason) && strings.Contains(comment.body, test.wantSummary)
				}
				if !found {
					t.Fatalf("comments lost reason %q or summary %q: %#v", test.wantReason, test.wantSummary, tick.comments)
				}
			}
			if test.wantHuman {
				cause := permissionWaitReason
				if test.wantAction != "" {
					cause = "human_action"
				}
				blocked, ok := state.Blocked[issue.ID]
				if !ok || blocked.Reason != cause || blocked.Recovery.HoldReason != cause || blocked.Recovery.Owner != blockedRecoveryOwnerHuman || blocked.Recovery.WorkAttemptID != 42 {
					t.Fatalf("human outcome = %#v, present = %t", blocked, ok)
				}
				if _, completed := state.Completed[issue.ID]; completed || len(tick.updates) != 1 || tick.updates[0].state != "Blocked" {
					t.Fatalf("human attention completed = %t; updates = %#v", completed, tick.updates)
				}
				if _, claimed := state.Claimed[issue.ID]; claimed || scheduling.releases < 1 {
					t.Fatalf("claim retained = %t, releases = %d", claimed, scheduling.releases)
				}
				if len(attempts.completions) != 1 || attempts.completions[0].TerminalState != store.WorkAttemptTerminalNoProgress || attempts.completions[0].ErrorClass != cause {
					t.Fatalf("attempt completions = %#v", attempts.completions)
				}
				var records map[string]json.RawMessage
				if err := json.Unmarshal([]byte(attempts.completions[0].WorkerMetadataJSON), &records); err != nil {
					t.Fatal(err)
				}
				var wait permissionWaitRecord
				if err := json.Unmarshal(records[cause], &wait); err != nil {
					t.Fatal(err)
				}
				if test.wantAction != "" && (wait.Question != test.wantAction || blocked.Recovery.OperatorRemedy != test.wantAction || wait.Source != "terminal_detent_status" || len(records[permissionWaitReason]) != 0) {
					t.Fatalf("human action = %#v, remedy = %q", wait, blocked.Recovery.OperatorRemedy)
				}
				for _, detail := range test.wantHumanDetails {
					if !strings.Contains(wait.Question, detail) || !strings.Contains(blocked.Recovery.OperatorRemedy, detail) {
						t.Fatalf("human remedy lost %q: %+v", detail, blocked.Recovery)
					}
				}
				if test.wantWaitKind != "" && wait.Kind != test.wantWaitKind {
					t.Fatalf("wait kind = %q, want %q", wait.Kind, test.wantWaitKind)
				}
				if wait.WorkAttemptID != 42 || wait.SessionID != "native-session" || wait.Question == "" {
					t.Fatalf("human outcome provenance = %#v", wait)
				}
				if state.TokenTotals.TotalTokens != 42 || state.DiffStats[issue.ID].HeadSHA != head {
					t.Fatalf("telemetry lost: tokens = %#v, diff = %#v", state.TokenTotals, state.DiffStats[issue.ID])
				}
				if len(state.Retry) != 0 {
					t.Fatalf("human outcome scheduled retry: %#v", state.Retry)
				}
				orch.retryDeferredCompletions(t.Context(), &state, now.Add(time.Hour))
				if len(attempts.completions) != 1 || scheduling.releases != 1 {
					t.Fatal("human completion replayed after settlement")
				}
				if orch.recoverBlockedIssue(t.Context(), &state, blocked.Issue, now.Add(24*time.Hour)) {
					t.Fatal("human outcome automatically recovered")
				}
				if test.wantAction != "" && len(tick.comments) > 0 {
					freshState := newState(cfg)
					persistedIssue := issue
					persistedIssue.State = "Blocked"
					for _, c := range tick.comments {
						persistedIssue.Comments = append(persistedIssue.Comments, connector.IssueComment{Body: c.body})
					}
					if orch.recoverBlockedIssue(t.Context(), &freshState, persistedIssue, now.Add(24*time.Hour)) {
						t.Fatal("human outcome automatically recovered from persisted comments on fresh state")
					}
				}
				return
			}
			if test.wantDeferred && test.runErr != nil {
				if scheduling.releases != 0 || len(attempts.completions) != 0 || len(state.Completed) != 0 {
					t.Fatal("failed native completion refusal released authority or fabricated completion")
				}
				return
			}
			if errors.Is(test.runErr, runpkg.ErrValidatorCapabilityUnavailable) {
				if len(attempts.completions) != 1 || attempts.completions[0].TerminalState != store.WorkAttemptTerminalSuccess || !strings.Contains(attempts.completions[0].StatusMessage, test.runErr.Error()) {
					t.Fatalf("capability handoff outcome = %#v", attempts.completions)
				}
				if len(tick.updates) != 0 || scheduling.releases != 1 {
					t.Fatalf("capability handoff mutated lane or held claim: updates=%+v releases=%d", tick.updates, scheduling.releases)
				}
				return
			}
			if (test.runErr != nil || finalState == runpkg.FinalStateFailed) && !test.wantHuman {
				wantTerminal := test.wantTerminal
				if wantTerminal == "" {
					wantTerminal = store.WorkAttemptTerminalFailure
				}
				if len(attempts.completions) != 1 || attempts.completions[0].TerminalState != wantTerminal || attempts.completions[0].ErrorClass == permissionWaitReason || test.runErr != nil && !strings.Contains(attempts.completions[0].ErrorMessage, test.runErr.Error()) {
					t.Fatalf("failure outcome = %#v", attempts.completions)
				}
				if errors.Is(test.runErr, workspace.ErrMergeResolutionInvalid) {
					receipt := attempts.completions[0]
					if allowanceInfrastructureAttempt(store.WorkAttempt{TerminalState: receipt.TerminalState, ErrorClass: receipt.ErrorClass, MetricsJSON: `{"turns":1,"total_tokens":42}`}) || !terminalAttemptRetryableFailure(telemetry.WorkAttempt{TerminalState: string(receipt.TerminalState), ErrorClass: receipt.ErrorClass}) {
						t.Fatal("unresolved model conflict escaped genuine failure accounting")
					}
				}
				if errors.Is(test.runErr, runpkg.ErrReviewConversationsUnavailable) {
					if _, retried := state.Retry[issue.ID]; attempts.completions[0].ErrorClass != workAttemptErrorWorkspace || len(tick.updates) != 0 || !retried {
						t.Fatalf("unreadable review conversations did not retry as an instance failure: class=%s updates=%v", attempts.completions[0].ErrorClass, tick.updates)
					}
				}
				if errors.Is(test.runErr, runpkg.ErrWorkerProcessReap) || errors.Is(test.runErr, runpkg.ErrWorkspacePreparation) {
					receipt := attempts.completions[0]
					if receipt.ErrorClass != workAttemptErrorWorkspace || !allowanceInfrastructureAttempt(store.WorkAttempt{TerminalState: receipt.TerminalState, ErrorClass: receipt.ErrorClass, MetricsJSON: receipt.MetricsJSON}) {
						t.Fatal("native cleanup failure consumed issue failure allowance")
					}
				}
				wantTransitions := 1
				if test.wantSameState {
					wantTransitions = 0
				}
				if test.wantRecovery {
					receipt := attempts.completions[0]
					reasons := tracker.(*nativeWorkflowConnector).reasons
					if len(reasons) != wantTransitions || wantTransitions > 0 && reasons[0] != "terminal attempt without work product" || receipt.ErrorClass != workAttemptErrorWorkspace || !allowanceInfrastructureAttempt(store.WorkAttempt{TerminalState: receipt.TerminalState, ErrorClass: receipt.ErrorClass, MetricsJSON: receipt.MetricsJSON}) || !test.optout && test.humanReview != nil && !*test.humanReview && !dispatchableState(test.states, tick.stateIssues[0].State) {
						t.Fatalf("checkpoint recovery lost mismatch or instance attribution: reasons=%v receipt=%+v state=%s", reasons, receipt, tick.stateIssues[0].State)
					}
					for range 3 {
						orch.retryDeferredCompletions(t.Context(), &state, now.Add(time.Hour))
					}
					if len(tick.updates) != wantTransitions || scheduling.releases != 1 || (len(state.Retry) > 0) != test.wantContinue || len(state.deferredCompletions) != 0 || len(attempts.completions) != 1 {
						t.Fatal("checkpoint refusal repeated completion or lost its retry")
					}
				}
				if test.wantState != "" {
					if len(tick.updates) != wantTransitions || tick.stateIssues[0].State != test.wantState || retried != test.wantContinue || scheduling.releases != 1 || len(tick.comments) != 0 {
						t.Fatalf("failed native handoff: updates=%v retry=%t releases=%d comments=%v", tick.updates, retried, scheduling.releases, tick.comments)
					}
				}
				if _, blocked := state.Blocked[issue.ID]; blocked {
					t.Fatal("mixed failure became a human park")
				}
				if _, completed := state.Completed[issue.ID]; completed {
					t.Fatal("mixed failure completed")
				}
				for _, update := range tick.updates {
					if update.state != firstNonBlank(test.wantState, "Todo") {
						t.Fatalf("failure transition = %#v", update)
					}
				}
				if test.repeatRetry {
					scheduling.release = nil
					transitionCount := len(tick.updates)
					for _, upper := range []time.Duration{160 * time.Second, 300 * time.Second, 300 * time.Second} {
						retry := state.Retry[issue.ID]
						event.CompletedAt = retry.DueAt.Add(time.Second)
						event.Request.Generation++
						event.Request.WorkAttemptID++
						state.Running[issue.ID] = Running{Issue: retry.Issue, Attempt: retry.Attempt, Mode: mode, Generation: event.Request.Generation, WorkAttemptID: event.Request.WorkAttemptID, DispatchSourceState: retry.Issue.State, DispatchTargetState: retry.Issue.State}
						state.Claimed[issue.ID] = Claimed{Issue: retry.Issue, ClaimedAt: retry.DueAt}
						orch.handleRunResult(t.Context(), &state, event)
						assertCompletionMachineRetry(t, orch, state, issue.ID, event.CompletedAt, retry.Attempt+1, upper)
						if state.Retry[issue.ID].Issue.State != test.wantState || len(tick.updates) != transitionCount || len(state.deferredCompletions) != 0 {
							t.Fatalf("repeated failure changed retry routing: lane=%s transitions=%v deferred=%d", state.Retry[issue.ID].Issue.State, tick.updates, len(state.deferredCompletions))
						}
					}
				}
				return
			}
			if test.wantContinue || test.wantDeferred {
				if test.wantDeferred && len(attempts.completions) != 0 {
					t.Fatalf("deferred native completion recorded a terminal outcome: %#v", attempts.completions)
				}
				if test.wantDeferred && (state.deferredCompletions[issue.ID].Result.FinalMessage != event.Result.FinalMessage || state.deferredCompletions[issue.ID].Result.FinalState != event.Result.FinalState) {
					t.Fatal("deferred completion lost the worker disposition")
				}
				if test.wantDeferred && test.change != nil && test.change.VersionError != "" {
					preserved := state.deferredCompletions[issue.ID].Result.NativeChange
					if preserved == nil || preserved.VersionError != test.change.VersionError || preserved.VersionCode != test.change.VersionCode || preserved.ChangeID != test.change.ChangeID || preserved.HeadSHA != test.change.HeadSHA || len(state.Completed) != 0 || len(state.Blocked) != 0 || scheduling.releases != 0 {
						t.Fatalf("publication refusal lost its existing completion owner: %#v", preserved)
					}
				}
				for _, update := range tick.updates {
					if test.updateErr == nil {
						t.Fatalf("the item was moved: %#v", tick.updates)
					}
					if update.state != "In Review" && update.state != test.wantState && (test.finalMessage == "" || update.state != "Blocked") {
						t.Fatalf("refused write targeted %s", update.state)
					}
				}
				if test.wantDeferred && test.finalMessage == "" && len(tick.comments) != 0 {
					t.Fatalf("a handed-off item was commented on: %#v", tick.comments)
				}
				return
			}
			if test.reviewState != nil && test.reviewState.RepairPending {
				if len(tick.updates) != 0 || len(tick.comments) != 0 || len(state.Blocked) != 0 || !retry.DueAt.After(now) || retry.DueAt.After(now.Add(cfg.MaxRetryBackoff)) || retry.Attempt != 2 || len(attempts.completions) != 1 {
					t.Fatalf("repair wait lost retry owner: retry=%+v updates=%v blocked=%v completions=%v", retry, tick.updates, state.Blocked, attempts.completions)
				}
				return
			}
			if test.wantSameState {
				if len(tick.updates) != 0 {
					t.Fatalf("same-state continuation wrote a lane: %#v", tick.updates)
				}
			} else if len(tick.updates) != 1 || tick.updates[0].state != test.wantState {
				t.Fatalf("lane updates = %#v, want one to %s", tick.updates, test.wantState)
			}
			if len(tick.comments) != 1 || !strings.Contains(strings.ToLower(tick.comments[0].body), strings.ToLower(test.wantComment)) {
				t.Fatalf("comments = %#v, want one containing %q", tick.comments, test.wantComment)
			}
			if test.laneReason != "" {
				if len(metrics.events) < 2 || metrics.events[0].Reason != test.laneReason || metrics.events[1].Reason != test.laneReason {
					t.Fatalf("lane events lost transition reason %q", test.laneReason)
				}
				var transition workflowLaneMetadata
				if err := json.Unmarshal([]byte(metrics.events[0].MetadataJSON), &transition); err != nil {
					t.Fatal(err)
				}
				if len(transition.ReasonDetail) > workpad.MaxFinalSummaryBytes {
					t.Fatalf("transition detail exceeds the summary bound: %d bytes", len(transition.ReasonDetail))
				}
				for _, detail := range test.details {
					if !strings.Contains(transition.ReasonDetail, detail) {
						t.Fatalf("transition detail = %q, want %q", transition.ReasonDetail, detail)
					}
				}
				forwarded := tracker.(*nativeWorkflowConnector)
				if len(forwarded.reasonCodes) != 1 || forwarded.reasonCodes[0] != test.laneReason || forwarded.reasons[0] != transition.ReasonDetail {
					t.Fatalf("connector lost transition reason: codes=%v details=%v", forwarded.reasonCodes, forwarded.reasons)
				}
				if !strings.Contains(tick.comments[0].body, transition.ReasonDetail) || strings.Contains(tick.comments[0].body, "The run succeeded") {
					t.Fatalf("comment lost the review reason: %q", tick.comments[0].body)
				}
			}
			wantReleases := 1
			if test.lifecycle == "release" {
				wantReleases = 2
			}
			if _, claimed := state.Claimed[issue.ID]; claimed || scheduling.releases != wantReleases {
				t.Fatalf("claim retained = %t, releases = %d", claimed, scheduling.releases)
			}
			completed, ok := state.Completed[issue.ID]
			if !machineRetry && !test.wantSameState && (!ok || completed.Issue.State != test.wantState) || (test.wantSameState || machineRetry) && ok {
				t.Fatalf("completed = %#v, present = %t", completed, ok)
			}
			if machineRetry && (!retry.DueAt.After(now) || retry.DueAt.After(now.Add(cfg.MaxRetryBackoff)) || retry.Attempt != 2) {
				t.Fatalf("machine disposition lost capped retry: %+v", retry)
			}
			if len(attempts.completions) != 1 || attempts.completions[0].TerminalState != store.WorkAttemptTerminalSuccess {
				t.Fatalf("attempt completions = %#v", attempts.completions)
			}
			if attempts.completions[0].ErrorClass != "" || terminalAttemptRetryableFailure(telemetry.WorkAttempt{TerminalState: string(attempts.completions[0].TerminalState), ErrorClass: attempts.completions[0].ErrorClass}) {
				t.Fatal("successful native review consumed failure allowance")
			}
			var metadata struct {
				ChangeID                  string `json:"native_change_id"`
				VersionID                 string `json:"native_version_id"`
				HeadSHA                   string `json:"native_head_sha"`
				VersionError              string `json:"native_version_error"`
				VersionCode               string `json:"native_version_code"`
				ValidatorAttribution      string `json:"validator_attribution"`
				ImplementationAttribution string `json:"implementation_review_attribution"`
				AuditAttribution          string `json:"security_audit_attribution"`
			}
			if err := json.Unmarshal([]byte(attempts.completions[0].WorkerMetadataJSON), &metadata); err != nil {
				t.Fatal(err)
			}
			if test.wantAttribution != "" {
				got := metadata.ValidatorAttribution
				if got == "" {
					got = metadata.ImplementationAttribution
				}
				if got == "" {
					got = metadata.AuditAttribution
				}
				if got != test.wantAttribution {
					t.Fatalf("outcome attribution = %q, want %q", got, test.wantAttribution)
				}
			}
			wantChange := test.change
			if wantChange == nil {
				wantChange = &runpkg.NativeChange{}
			}
			if metadata.ChangeID != wantChange.ChangeID || metadata.VersionID != wantChange.VersionID || metadata.HeadSHA != wantChange.HeadSHA {
				t.Fatalf("completion lost the published native identity: %+v, want %+v", metadata, test.change)
			}
			if metadata.VersionError != wantChange.VersionError || metadata.VersionCode != wantChange.VersionCode {
				t.Fatalf("completion lost publication diagnostic: %+v", metadata)
			}
			if state.Draining != test.draining || len(state.Running) != 0 {
				t.Fatalf("completion changed drain or started work: draining=%t, running=%+v", state.Draining, state.Running)
			}
			if test.progressCycles {
				scheduling.release = nil
				beforeTree := "dispatch-tree"
				for _, step := range []struct {
					tree string
					want int
				}{
					{"tree-1", 1},
					{"tree-2", 1},
					{"tree-2", 2},
					{"tree-2", 3},
					{"tree-3", 1},
				} {
					current := state.Retry[issue.ID]
					run := Running{Issue: current.Issue, Attempt: current.Attempt, Mode: mode, StartedAt: now,
						CompletionSourceStart: completionSourceStartRecord{Captured: true, Fingerprint: completionSourceFingerprint{WorkspaceTree: beforeTree}}}
					event.CompletedAt = current.DueAt
					event.Result.DiffStats = DiffStats{Status: "clean", HeadSHA: head, TreeSHA: step.tree}
					state.Claimed[issue.ID] = Claimed{Issue: current.Issue}
					releases := scheduling.releases
					if !orch.completeNativeChangeRun(t.Context(), &state, event, run, FinalStateCompleted) {
						t.Fatal("native continuation was not handled")
					}
					next, ok := state.Retry[issue.ID]
					if !ok || next.Attempt != step.want || scheduling.releases != releases+1 {
						t.Fatalf("tree %s to %s: retry=%+v, want attempt %d and one release", beforeTree, step.tree, next, step.want)
					}
					beforeTree = step.tree
				}
			}
			if test.retryCycles {
				scheduling.release = nil
				for _, attempt := range []int{2, 3, 50} {
					current := state.Retry[issue.ID].Issue
					run := Running{Issue: current, Attempt: attempt, Mode: mode, StartedAt: now,
						CompletionSourceStart: completionSourceStartRecord{Captured: true, Fingerprint: completionSourceFingerprint{WorkspaceTree: "dispatch-tree"}}}
					event.Result.DiffStats = DiffStats{Status: "clean", HeadSHA: head, TreeSHA: fmt.Sprintf("changed-tree-%d", attempt)}
					event.CompletedAt = state.Retry[issue.ID].DueAt
					if !orch.completeNativeChangeRun(t.Context(), &state, event, run, FinalStateCompleted) {
						t.Fatal("native retry was not handled")
					}
					next := state.Retry[issue.ID]
					if next.Attempt != attempt+1 || !next.DueAt.After(event.CompletedAt) || next.DueAt.After(event.CompletedAt.Add(cfg.MaxRetryBackoff)) {
						t.Fatalf("repeated disposition lost backoff: %+v", next)
					}
				}
				current := state.Retry[issue.ID].Issue
				event.Result.NativeChange = accepted
				event.Result.FinalMessage = "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"
				event.Result.ReviewConversationsCleared = true
				tracker.(*nativeWorkflowConnector).reviewed = &yes
				state.PriorAttempts[issue.ID] = runpkg.PriorAttempt{}
				prepareLanding(FakeRunner{}, &nativeLandingJourneyExecution{})
				event.Request.Execution = scheduling.execution
				if !orch.completeNativeChangeRun(t.Context(), &state, event, Running{Issue: current, Attempt: 51, Mode: mode}, FinalStateCompleted) {
					t.Fatal("successful native completion was not handled")
				}
				running := state.Running[issue.ID]
				if running.Mode != runpkg.RunModeMerge {
					t.Fatal("successful retry did not proceed to landing under its current attempt")
				}
				defer running.cancel()
				landed := <-orch.runResults
				<-running.done
				landed.Result.NativeLanding = &runpkg.NativeLanding{Landed: true, ChangeID: accepted.ChangeID, VersionID: accepted.VersionID, HeadSHA: accepted.HeadSHA}
				tick.stateIssues[0].State = "Done"
				if !orch.completeNativeLandingRun(t.Context(), &state, landed, running) {
					t.Fatal("successful landing was not handled")
				}
				if _, retry := state.Retry[issue.ID]; retry {
					t.Fatal("successful completion retained retry")
				}
				if _, prior := state.PriorAttempts[issue.ID]; prior {
					t.Fatal("successful completion retained prior attempts")
				}
			}

		})
	}
}

func TestNativeCompletionComment(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		change runpkg.NativeChange
		want   []string
	}{
		{name: "opened", change: runpkg.NativeChange{Changed: true, ChangeID: "change_1", VersionID: "version_1", HeadSHA: "0123456789abcdef", Files: 3}, want: []string{"change_1", "3 files", "head 0123456789ab)", "In Progress to In Review"}},
		{name: "opened and needing no reviewer", change: runpkg.NativeChange{Changed: true, ChangeID: "change_1", VersionID: "version_1", Reviewed: true, HeadSHA: "0123456789abcdef", Files: 3}, want: []string{"needs no further review", "runner lands it next"}},
		{name: "unchanged", change: runpkg.NativeChange{BaseSHA: "abc"}, want: []string{"against abc", "nothing to review"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			to := "In Review"
			if test.change.Reviewed {
				to = "Merging"
			}
			got := nativeCompletionComment(&test.change, "In Progress", to)
			for _, want := range test.want {
				if !strings.Contains(got, want) {
					t.Fatalf("comment %q does not contain %q", got, want)
				}
			}
		})
	}
}

func TestNativePublicationRetryRetainsRecordedWorkProduct(t *testing.T) {
	for _, test := range []struct {
		name, currentChange, sourceState, wantState                    string
		version, sourceVersion, head, recoveryVersion, recoveryAttempt string
		gateFailed                                                     bool
		direct                                                         bool
	}{
		{name: "pending Change", currentChange: "change_pending", sourceState: "In Progress", wantState: "Rework"},
		{name: "pending Change in Rework", currentChange: "change_pending", sourceState: "Rework", wantState: "Rework"},
		{name: "unrelated Change", currentChange: "change_other", sourceState: "In Progress", wantState: "Todo"},
		{name: "published result in Rework", currentChange: "change_pending", sourceState: "Rework", wantState: "Rework", version: "version_current", sourceVersion: "version_current", direct: true},
		{name: "published receipt in Rework", currentChange: "change_pending", sourceState: "Rework", wantState: "Rework", version: "version_current", sourceVersion: "version_current"},
		{name: "published receipt returns to Rework", currentChange: "change_pending", sourceState: "In Progress", wantState: "Rework", version: "version_current", sourceVersion: "version_current"},
		{name: "stale version is not current source", currentChange: "change_pending", sourceState: "Rework", wantState: "Todo", version: "version_current", sourceVersion: "version_old"},
		{name: "different published head is not current source", currentChange: "change_pending", sourceState: "Rework", wantState: "Todo", version: "version_current", sourceVersion: "version_current", head: strings.Repeat("c", 40)},
		{name: "failed gate is not passed work product", currentChange: "change_pending", sourceState: "Rework", wantState: "Todo", version: "version_current", sourceVersion: "version_current", gateFailed: true},
		{name: "foreign published Change is not work product", currentChange: "change_other", sourceState: "Rework", wantState: "Todo", version: "version_current", sourceVersion: "version_current"},
		{name: "replaced recovery source version", currentChange: "change_pending", sourceState: "Rework", wantState: "Todo", version: "version_current", sourceVersion: "version_current", recoveryVersion: "version_replaced"},
		{name: "unrelated recovery source attempt", currentChange: "change_pending", sourceState: "Rework", wantState: "Todo", version: "version_current", sourceVersion: "version_current", recoveryAttempt: "attempt_other"},
	} {
		t.Run(test.name, func(t *testing.T) {
			issue := connector.Issue{ID: "issue", State: test.sourceState}
			tick := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
			native := &nativeWorkflowConnector{autoPromoteTickConnector: tick, states: []connector.WorkflowState{
				{Name: "In Progress", Dispatchable: true, Transitions: []string{"Todo", "Rework"}},
				{Name: "Rework", Dispatchable: true, Transitions: []string{"Todo"}},
				{Name: "Todo", Dispatchable: true},
			}}
			cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress", "Rework"}})
			cfg.AutoPromote.HumanReview = new(false)
			attempts := &recordingWorkAttemptStore{}
			scheduling := &nativeCompletionScheduling{hubSchedulingSource: &hubSchedulingSource{}}
			orch := &Orchestrator{cfg: cfg, connector: native, workAttempts: attempts, scheduling: scheduling}
			state := newState(cfg)
			running := Running{Issue: issue, Mode: RunModeImplement, Attempt: 1, WorkAttemptID: 42, Generation: 7}
			state.Running[issue.ID], state.Claimed[issue.ID] = running, Claimed{Issue: issue}
			execution := &nativeLandingJourneyExecution{recovery: tracker.NativeRecovery{
				SourceVersionID: test.recoveryVersion, SourceAttemptID: test.recoveryAttempt,
				ChangeDetail: &tracker.ChangeDetail{Change: tracker.ChangeRequest{ID: test.currentChange, CurrentVersion: test.version}},
				Attempts: []tracker.NativeAttempt{{Status: "failed", NativeRunData: tracker.NativeRunData{Finalization: &tracker.NativeFinalization{
					Changed: true, ChangeID: "change_pending", VersionID: test.sourceVersion, BaseSHA: strings.Repeat("a", 40), HeadSHA: strings.Repeat("b", 40), VersionCode: "run_sequence_conflict",
				}}}},
			}}
			if test.version != "" {
				head := firstNonBlank(test.head, strings.Repeat("b", 40))
				exit := 0
				if test.gateFailed {
					exit = 1
				}
				execution.recovery.ChangeDetail.Versions = []tracker.ChangeVersion{{ID: test.version, ChangeVersionInput: tracker.ChangeVersionInput{BaseSHA: strings.Repeat("a", 40), HeadSHA: head, Validation: &gate.CommandResult{Command: "make check", ExitCode: exit, HeadSHA: head, TreeSHA: strings.Repeat("d", 40)}}}}
			}
			event := runpkg.Completion{IssueID: issue.ID, CompletedAt: time.Now(), Err: errors.New("native execution identity changed during an attempt"), Request: runpkg.RunRequest{Execution: execution}}
			if test.direct {
				event.Result.NativeChange = &runpkg.NativeChange{Changed: true, ChangeID: "change_pending", VersionID: test.version, BaseSHA: strings.Repeat("a", 40), HeadSHA: strings.Repeat("b", 40)}
			}
			if !orch.completeNativeChangeRun(t.Context(), &state, event, running, runpkg.FinalStateFailed) {
				t.Fatal("failed retry lost completion ownership")
			}
			if retry := state.Retry[issue.ID]; retry.Issue.State != test.wantState || len(attempts.completions) != 1 || len(state.Completed) != 0 {
				t.Fatalf("retry state=%s want=%s receipts=%d completed=%d", retry.Issue.State, test.wantState, len(attempts.completions), len(state.Completed))
			}
			if test.wantState == "Rework" {
				for _, reason := range native.reasonCodes {
					if reason == terminalAttemptWithoutWorkProductReason {
						t.Fatal("recorded Change was classified as without work product")
					}
				}
			}
		})
	}
}

func TestNativeCompletionNoWorkProductRejection(t *testing.T) {
	t.Parallel()
	issue := completionTransitionIssue("Rework", "")
	journey := newNativeLandingJourney(t, issue, "", 200, false, false)
	head := journey.target.HeadSHA
	result, err := (FakeRunner{}).Run(t.Context(), RunRequest{Issue: issue, Mode: RunModeImplement})
	if err != nil {
		t.Fatal(err)
	}
	result.FinalMessage = "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"
	result.DiffStats = DiffStats{Status: "clean", HeadSHA: head}
	result.NativeChange = &runpkg.NativeChange{Changed: true, ChangeID: "change_1", VersionID: "version_1", HeadSHA: head}
	tick := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	native := &nativeWorkflowConnector{autoPromoteTickConnector: tick, states: []connector.WorkflowState{{Name: "Rework", Dispatchable: true, Transitions: []string{"Done", "Blocked"}}, {Name: "Done", Terminal: true}, {Name: "Blocked"}}, reviewState: &connector.ChangeReview{Current: true, ChangesRequested: true}}
	cfg := normalizeConfig(Config{ActiveStates: []string{"Rework"}, TerminalStates: []string{"Done"}})
	cfg.AutoPromote.HumanReview = new(false)
	attempts := &recordingWorkAttemptStore{}
	scheduling := &nativeCompletionScheduling{hubSchedulingSource: &hubSchedulingSource{}}
	orch := &Orchestrator{cfg: cfg, connector: native, workAttempts: attempts, scheduling: scheduling}
	state := newState(cfg)
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	state.Running[issue.ID] = Running{Issue: issue, Mode: RunModeImplement, Attempt: 3, WorkAttemptID: 42, Generation: 7, TurnCount: 1, CompletionSourceStart: completionSourceStartRecord{Captured: true, WorkspaceHeadAvailable: true, Fingerprint: completionSourceFingerprint{WorkspaceHead: head}}}
	state.Claimed[issue.ID] = Claimed{Issue: issue}
	journey.execution.recovery.ChangeDetail = &tracker.ChangeDetail{Change: tracker.ChangeRequest{ID: "change_1", CurrentVersion: "version_1"}, Reviews: []tracker.ChangeReview{{ID: "review_1", VersionID: "version_1", Decision: "changes_requested", Body: "Preserve concurrent updates"}}}
	orch.handleRunResult(t.Context(), &state, runpkg.Completion{IssueID: issue.ID, CompletedAt: now, Request: RunRequest{Mode: RunModeImplement, Execution: journey.execution}, Result: result})
	if len(state.Blocked) != 0 || len(tick.updates) != 0 || len(state.Claimed) != 0 || len(attempts.completions) != 1 {
		t.Fatalf("no-change turn lost completion ownership: state=%+v moves=%+v receipts=%+v", state, tick.updates, attempts.completions)
	}
	if retry := state.Retry[issue.ID]; len(state.Completed) != 0 || retry.Issue.State != "Rework" || retry.Attempt != 4 || !retry.DueAt.After(now) || result.NativeChange.Landing != nil || !strings.Contains(retry.Error, "Preserve concurrent updates") {
		t.Fatalf("undelivered source did not resume implementation: retry=%+v completed=%+v", retry, state.Completed)
	}
}

type nativeCompletionScheduling struct {
	*hubSchedulingSource
	release func()
	renew   func() (Claimed, error)
}

func (s *nativeCompletionScheduling) RenewClaim(ctx context.Context, issueID string, now time.Time) (Claimed, error) {
	if s.renew != nil {
		return s.renew()
	}
	return s.hubSchedulingSource.RenewClaim(ctx, issueID, now)
}

func (s *nativeCompletionScheduling) ReleaseClaim(ctx context.Context, issueID, reason string) error {
	if s.release != nil {
		s.release()
	}
	return s.hubSchedulingSource.ReleaseClaim(ctx, issueID, reason)
}

type nativeCompletionPublisher struct {
	nativeLandingJourneyExecution
	observations  []tracker.NativeRuntimeObservation
	change        *runpkg.NativeChange
	prepared      int
	prepare       func()
	validationErr error
}

func (*nativeCompletionPublisher) PrepareReview(context.Context, tracker.NativeChangeReference) error {
	return nil
}

func (p *nativeCompletionPublisher) ObserveRuntime(_ context.Context, observation tracker.NativeRuntimeObservation) error {
	p.observations = append(p.observations, observation)
	return nil
}

func (*nativeCompletionPublisher) FlushRuntime(context.Context) error { return nil }

func (p *nativeCompletionPublisher) Validate(context.Context) error { return p.validationErr }

func (p *nativeCompletionPublisher) PrepareFinish(context.Context, string, string, *tracker.NativeTerminalFailure) error {
	p.prepared++
	if p.prepare != nil {
		p.prepare()
	}
	return nil
}

func (p *nativeCompletionPublisher) NativeChange() *runpkg.NativeChange {
	return p.change
}

func TestNativeContinuationRetainsWorkerSlot(t *testing.T) {
	t.Parallel()
	cfg := providerWindowTestConfig()
	cfg.MaxConcurrentAgents = 1
	state := newState(cfg)
	issue := dispatchTestIssue("review-owner", "In Progress")
	running := Running{Issue: issue, Mode: runpkg.RunModeImplement, WorkerHost: "worker-a"}
	state.Running[issue.ID] = running
	supervisor, err := runpkg.NewSupervisor(FakeRunner{}, runpkg.SupervisorConfig{})
	if err != nil {
		t.Fatal(err)
	}
	dispatch := &countingProjectDispatchGate{}
	orch := &Orchestrator{cfg: cfg, supervisor: supervisor, runResults: make(chan runpkg.Completion, 1), globalDispatchGate: dispatch}
	source := &runpkg.NativeChange{Changed: true, ChangeID: "change_example", VersionID: "version_example", HeadSHA: "head"}
	event := runpkg.Completion{IssueID: issue.ID, Request: runpkg.RunRequest{Execution: &nativeCompletionPublisher{}}, Result: runpkg.RunResult{NativeChange: source, FinalMessage: "completed source"}}
	reviewCtx := orch.nativeContinuationContext(t.Context(), &running)
	t.Cleanup(running.cancel)
	if err := orch.continueNativeRun(reviewCtx, &state, event, running, true); err != nil {
		t.Fatal(err)
	}
	review := <-orch.runResults
	<-state.Running[issue.ID].done
	continuation := review.Request.NativeReviewContinuation
	if continuation == nil || continuation.Source.VersionID != source.VersionID || continuation.Source.HeadSHA != source.HeadSHA || review.Request.WorkerHost != running.WorkerHost {
		t.Fatalf("deferred review lost its source or worker: %+v", review.Request)
	}
	if err := orch.continueNativeRun(t.Context(), &state, review, state.Running[issue.ID], false); err != nil {
		t.Fatal(err)
	}
	landing := <-orch.runResults
	<-state.Running[issue.ID].done
	defer state.Running[issue.ID].cancel()
	if landing.Request.NativeReviewContinuation != nil || landing.Request.Mode != runpkg.RunModeMerge || landing.Request.WorkerHost != running.WorkerHost || dispatch.tryAcquireCalls != 0 {
		t.Fatalf("landing replaced the worker slot: dispatch acquisitions=%d request=%+v", dispatch.tryAcquireCalls, landing.Request)
	}
}

type deferredNativeReviewer struct {
	*nativeCompletionPublisher
	handoff <-chan struct{}
}

func (r *deferredNativeReviewer) BindReviewHandoff(done <-chan struct{}) {
	r.handoff = done
}

func (r *deferredNativeReviewer) Run(ctx context.Context, request runpkg.RunRequest) (runpkg.RunResult, error) {
	if err := ctx.Err(); err != nil {
		return runpkg.RunResult{}, err
	}
	select {
	case <-r.handoff:
		return runpkg.RunResult{}, errors.New("review handoff ended before review")
	default:
	}
	if r.handoff == nil || request.NativeReviewContinuation == nil || request.NativeReviewContinuation.Source.HeadSHA != r.change.HeadSHA {
		return runpkg.RunResult{}, errors.New("missing bound review handoff")
	}
	change := *r.change
	change.ImplementationReview = &gate.ValidatorResult{VersionID: change.VersionID, HeadSHA: change.HeadSHA, Verdict: "pass"}
	r.change = &change
	return runpkg.RunResult{NativeChange: &change, FinalState: runpkg.FinalStateCompleted}, nil
}

func TestDeferredNativeReviewResumesWithCapacity(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, busyHost          string
		projectSlots, laneSlots int
	}{
		{name: "publication resumes with a live review handoff", projectSlots: 1},
		{name: "project slot occupied", projectSlots: 1, busyHost: "worker-b"},
		{name: "lane slot occupied", projectSlots: 2, laneSlots: 1, busyHost: "worker-b"},
		{name: "retained host occupied with project capacity remaining", projectSlots: 2, busyHost: "worker-a"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := normalizeConfig(Config{MaxConcurrentAgents: test.projectSlots, MaxConcurrentAgentsPerHost: 1, WorkerHosts: []string{"worker-a", "worker-b"}})
			if test.laneSlots > 0 {
				cfg.MaxConcurrentAgentsByState = map[string]int{"in progress": test.laneSlots}
			}
			state := newState(cfg)
			issue := dispatchTestIssue("review-owner", "In Progress")
			running := Running{Issue: issue, Mode: runpkg.RunModeImplement, WorkerHost: "worker-a"}
			change := &runpkg.NativeChange{Changed: true, ChangeID: "change_example", VersionID: "version_example", HeadSHA: "head"}
			reviewer := &deferredNativeReviewer{nativeCompletionPublisher: &nativeCompletionPublisher{change: change}}
			orch := &Orchestrator{
				cfg:        cfg,
				connector:  &nativeWorkflowConnector{reviewState: &connector.ChangeReview{Current: true}},
				scheduling: &hubSchedulingSource{execution: reviewer},
				supervisor: newTestSupervisor(t, reviewer, cfg),
				runResults: make(chan runpkg.Completion, 1),
			}
			now := time.Now()
			event := runpkg.Completion{IssueID: issue.ID, Request: runpkg.RunRequest{Issue: issue, Execution: reviewer, Mode: running.Mode}, Result: runpkg.RunResult{NativeChange: change, FinalState: runpkg.FinalStateCompleted}, CompletedAt: now}
			state.Running[issue.ID] = running
			state.Claimed[issue.ID] = Claimed{Issue: issue}
			orch.deferTrackerUnavailableCompletion(t.Context(), &state, event, running, errNativeReviewPending)
			retry := func() bool {
				return orch.retryDeferredCompletion(t.Context(), &state, issue.ID, state.Retry[issue.ID].DueAt)
			}
			waitForReview := func() runpkg.Completion {
				t.Helper()
				active := state.Running[issue.ID]
				t.Cleanup(active.cancel)
				result := <-orch.runResults
				<-active.done
				return result
			}
			if test.busyHost != "" {
				other := dispatchTestIssue("other-worker", "In Progress")
				state.Running[other.ID] = Running{Issue: other, WorkerHost: test.busyHost}
				if retry() {
					waitForReview()
					t.Fatal("deferred reviewer took an occupied worker slot")
				}
				if _, active := state.Running[issue.ID]; active || !state.deferredCompletions[issue.ID].Running.CompletionOwnershipReleased || !state.Retry[issue.ID].CompletionDeferred {
					t.Fatal("capacity refusal lost deferred review ownership")
				}
				delete(state.Running, other.ID)
			}
			if !retry() {
				t.Fatal("deferred reviewer did not resume when its worker was free")
			}
			result := waitForReview()
			if result.Err != nil || result.Result.NativeChange == nil || result.Result.NativeChange.ImplementationReview == nil ||
				result.Result.NativeChange.ImplementationReview.VersionID != change.VersionID || result.Request.WorkerHost != running.WorkerHost {
				t.Fatalf("resumed reviewer did not publish current source evidence: %+v, error=%v", result.Result.NativeChange, result.Err)
			}
			state.Running[issue.ID].cancel()
			select {
			case <-reviewer.handoff:
			default:
				t.Fatal("running owner did not end the review handoff")
			}
		})
	}
}

func assertCompletionMachineRetry(t *testing.T, orch *Orchestrator, state State, issueID string, at time.Time, attempt int, upper time.Duration) {
	t.Helper()
	retry, ok := state.Retry[issueID]
	if !ok || retry.Attempt != attempt {
		t.Fatalf("retry = %+v, want attempt %d", retry, attempt)
	}
	if delay := retry.DueAt.Sub(at); delay < upper-upper/8 || delay > upper {
		t.Fatalf("delay = %v, want [%v, %v]", delay, upper-upper/8, upper)
	}
	if _, claimed := state.Claimed[issueID]; claimed {
		t.Fatal("retry retained lease")
	}
	restarted := &Orchestrator{cfg: orch.cfg, connector: orch.connector, workflowMetrics: orch.workflowMetrics}
	restored := newState(orch.cfg)
	restarted.restoreMachineRetry(t.Context(), &restored, retry.Issue)
	got, ok := restored.Retry[issueID]
	if !ok || got.Attempt != attempt || !got.DueAt.Equal(retry.DueAt) || got.Error != retry.Error || got.Issue.State != retry.Issue.State || got.WorkerHost != retry.WorkerHost {
		t.Fatalf("persisted retry restoration = %+v, want %+v", got, retry)
	}
}

func TestFindingAttributionSurvivesOutcomeAdapters(t *testing.T) {
	evidence := &failureattribution.Evidence{BaseSHA: strings.Repeat("a", 40), HeadSHA: strings.Repeat("b", 40), Command: "check-input", Diagnostic: "source.go:4: invalid input", BaseExitCode: 1}
	original := []gate.Finding{{Body: "Invalid input", Attribution: "independent", AttributionEvidence: evidence, CheckCommand: evidence.Command, CheckDiagnostic: evidence.Diagnostic}}
	for _, test := range []struct {
		name   string
		result []gate.Finding
	}{
		{"validator store", gateFindingsFromStore(storeFindingsFromGate(original))},
		{"promotion summary", gateFindings(autoPromoteFindingsFromGate(original))},
	} {
		t.Run(test.name, func(t *testing.T) {
			if !reflect.DeepEqual(test.result, original) {
				t.Fatalf("attribution lost in outcome adapter: %#v", test.result)
			}
		})
	}
}

func TestNativeDependencyWaitRequiresCurrentNativeRelations(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name         string
		source       string
		nativeIDs    []string
		external     bool
		unverifiable bool
		human        bool
		want         bool
	}{
		{name: "current native relation", nativeIDs: []string{"wi_prerequisite"}, want: true},
		{name: "alias resolves to native relation", source: "alias", nativeIDs: []string{"wi_prerequisite"}, want: true},
		{name: "holding issue without native relation"},
		{name: "different native relation", nativeIDs: []string{"wi_other"}},
		{name: "native and external holding issues", nativeIDs: []string{"wi_prerequisite"}, external: true},
		{name: "workpad relation is not native authority", source: "workpad", nativeIDs: []string{"wi_prerequisite"}},
		{name: "unverifiable holding condition", nativeIDs: []string{"wi_prerequisite"}, unverifiable: true},
		{name: "human holding condition", nativeIDs: []string{"wi_prerequisite"}, human: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			reference := "prj_example#2"
			if test.source == "alias" {
				reference = "example-org/example-project#2"
			}
			issue := connector.Issue{DependencySource: connector.BlockedRefSourceNative}
			if test.source == "workpad" {
				issue.DependencySource = connector.BlockedRefSourceWorkpad
			}
			for _, id := range test.nativeIDs {
				issue.BlockedBy = append(issue.BlockedBy, connector.BlockedRef{ID: id, Source: connector.BlockedRefSourceNative})
			}
			evidence := recordedBlockerEvaluation{Found: true, Holds: true, Unverifiable: test.unverifiable, HumanOwned: test.human, Evidence: []telemetry.BlockerEvidence{{Type: workpad.PredicateIssueState, Owner: workpad.BlockerOwnerOrchestrator, Status: blockerEvidenceStatusHolds, Reference: reference}}}
			resolved := map[string]connector.Issue{normalizedIssueIdentifier(reference): {ID: "wi_prerequisite", Identifier: "prj_example#2"}}
			if test.external {
				evidence.Evidence = append(evidence.Evidence, telemetry.BlockerEvidence{Type: workpad.PredicateIssueState, Owner: workpad.BlockerOwnerOrchestrator, Status: blockerEvidenceStatusHolds, Reference: "other/project#3"})
				resolved[normalizedIssueIdentifier("other/project#3")] = connector.Issue{ID: "wi_external"}
			}
			if got := nativeDependencyWaitOwned(issue, evidence, resolved); got != test.want {
				t.Fatalf("native owner=%t want=%t", got, test.want)
			}
		})
	}
}

func TestNativeDependencyWaitLaneKeepsConfiguredFallback(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		current  string
		merge    bool
		operator bool
		rework   bool
		todo     bool
		want     string
	}{
		{name: "merging lane remains current", current: "Merging", merge: true, rework: true, todo: true, want: "Merging"},
		{name: "non-dispatchable merging falls back to rework", current: "Merging", rework: true, todo: true, want: "Rework"},
		{name: "operator merging falls back to rework", current: "Merging", merge: true, operator: true, rework: true, todo: true, want: "Rework"},
		{name: "unavailable rework falls back to Todo", current: "Merging", todo: true, want: "Todo"},
		{name: "missing dispatchable lane refuses", current: "Merging"},
		{name: "started work returns to rework", current: "In Progress", rework: true, todo: true, want: "Rework"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			transitions := []string{"Merging", "Rework", "Todo"}
			states := []connector.WorkflowState{{Name: "In Progress", Dispatchable: true, Transitions: transitions}, {Name: "Merging", Dispatchable: test.merge, OperatorOnly: test.operator, Transitions: transitions}, {Name: "Rework", Dispatchable: test.rework, Transitions: transitions}, {Name: "Todo", Dispatchable: test.todo, Transitions: transitions}}
			got, ok := nativeDependencyWaitLane(states, connector.Issue{State: test.current}, "Rework")
			if got != test.want || ok != (test.want != "") {
				t.Fatalf("lane=%s allowed=%t want=%s", got, ok, test.want)
			}
		})
	}
}

func TestStaleFinalizingCommandDeadlineReleasesOwnedNativeClaim(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.December, 18, 12, 0, 0, 0, time.UTC)
	deadlineErr := &sessiontimeout.Error{Kind: sessiontimeout.CommandDeadline, Limit: time.Hour}
	for _, test := range []struct {
		name         string
		runErr       error
		sameOwner    bool
		claimed      bool
		wantReleases int
	}{
		{name: "owned claim releases immediately on command deadline", runErr: deadlineErr, sameOwner: true, wantReleases: 1},
		{name: "successor execution is not released", runErr: deadlineErr, sameOwner: false, wantReleases: 0},
		{name: "active claimed state is not released", runErr: deadlineErr, sameOwner: true, claimed: true, wantReleases: 0},
		{name: "unretired provider session preserves claim", runErr: errors.Join(deadlineErr, runpkg.ErrProviderSessionUnretired), sameOwner: true, wantReleases: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			issue := connector.Issue{ID: "wi_1069", Identifier: "example#1069", State: "In Progress"}
			ownerExec := &nativeCompletionPublisher{}
			activeExec := runpkg.Execution(ownerExec)
			if !test.sameOwner {
				activeExec = &nativeCompletionPublisher{}
			}
			scheduling := &nativeCompletionScheduling{
				hubSchedulingSource: &hubSchedulingSource{execution: activeExec},
			}
			cfg := Config{ActiveStates: []string{"Todo", "In Progress", "Rework"}}
			orch := &Orchestrator{
				cfg:        cfg,
				connector:  &nativeWorkflowConnector{autoPromoteTickConnector: &autoPromoteTickConnector{}},
				scheduling: scheduling,
				now:        func() time.Time { return now },
			}
			state := newState(cfg)
			if test.claimed {
				state.Claimed[issue.ID] = Claimed{Issue: issue}
			}
			event := runpkg.Completion{
				IssueID:     issue.ID,
				CompletedAt: now,
				Err:         test.runErr,
				Request: runpkg.RunRequest{
					Issue:         issue,
					Mode:          runpkg.RunModeImplement,
					Generation:    1,
					WorkAttemptID: 1,
					Execution:     ownerExec,
				},
			}
			orch.handleRunResult(t.Context(), &state, event)
			if scheduling.releases != test.wantReleases {
				t.Fatalf("ReleaseClaim calls = %d, want %d", scheduling.releases, test.wantReleases)
			}
			if len(state.Running) != 0 || len(state.deferredCompletions) != 0 {
				t.Fatalf("runtime state left running=%d deferred=%d", len(state.Running), len(state.deferredCompletions))
			}
		})
	}
}

type staleTestExecution struct {
	nativeCompletionPublisher
	finishCalls int
	finishErr   error
	unretired   bool
}

func (e *staleTestExecution) FinishPrepared(context.Context, string) error {
	e.finishCalls++
	if e.unretired {
		return runpkg.ErrProviderSessionUnretired
	}
	return e.finishErr
}

func TestStaleCompletionEvictedAndUnretiredClaimRelease(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.December, 18, 12, 0, 0, 0, time.UTC)
	deadlineErr := &sessiontimeout.Error{Kind: sessiontimeout.CommandDeadline, Limit: time.Hour}
	unretiredErr := errors.Join(deadlineErr, runpkg.ErrProviderSessionUnretired)

	t.Run("evicted local claim releases exact stale execution and retries transient errors", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name              string
			activeSuccessor   bool
			transientErr      bool
			wantInitialFinish int
			wantRetryFinish   int
			wantSchedReleases int
			wantPendingAfter  int
		}{
			{
				name:              "evicted nil active releases exact stale execution immediately",
				wantInitialFinish: 1,
				wantRetryFinish:   1,
				wantSchedReleases: 0,
				wantPendingAfter:  0,
			},
			{
				name:              "evicted nil active transient error retries and settles",
				transientErr:      true,
				wantInitialFinish: 1,
				wantRetryFinish:   2,
				wantSchedReleases: 0,
				wantPendingAfter:  0,
			},
			{
				name:              "successor execution is never released",
				activeSuccessor:   true,
				wantInitialFinish: 0,
				wantRetryFinish:   0,
				wantSchedReleases: 0,
				wantPendingAfter:  0,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				issue := connector.Issue{ID: "wi_1257", Identifier: "example#1257", State: "In Progress"}
				ownerExec := &staleTestExecution{}
				if tc.transientErr {
					ownerExec.finishErr = errors.New("temporary hub unavailable")
				}
				var activeExec runpkg.Execution
				if tc.activeSuccessor {
					activeExec = &staleTestExecution{}
				}
				scheduling := &nativeCompletionScheduling{
					hubSchedulingSource: &hubSchedulingSource{execution: activeExec},
				}
				cfg := Config{ActiveStates: []string{"Todo", "In Progress", "Rework"}}
				orch := &Orchestrator{
					cfg:        cfg,
					connector:  &nativeWorkflowConnector{autoPromoteTickConnector: &autoPromoteTickConnector{}},
					scheduling: scheduling,
					now:        func() time.Time { return now },
				}
				state := newState(cfg)
				orch.handleRunResult(t.Context(), &state, runpkg.Completion{
					IssueID:     issue.ID,
					CompletedAt: now,
					Err:         deadlineErr,
					Request: runpkg.RunRequest{
						Issue:         issue,
						Mode:          runpkg.RunModeImplement,
						Generation:    1,
						WorkAttemptID: 1,
						Execution:     ownerExec,
					},
				})
				if ownerExec.finishCalls != tc.wantInitialFinish {
					t.Fatalf("initial FinishPrepared calls = %d, want %d", ownerExec.finishCalls, tc.wantInitialFinish)
				}
				if scheduling.releases != tc.wantSchedReleases {
					t.Fatalf("ReleaseClaim calls = %d, want %d", scheduling.releases, tc.wantSchedReleases)
				}
				ownerExec.finishErr = nil
				orch.retryPendingClaimReleases(t.Context(), &state, now.Add(time.Minute))
				if ownerExec.finishCalls != tc.wantRetryFinish {
					t.Fatalf("post-retry FinishPrepared calls = %d, want %d", ownerExec.finishCalls, tc.wantRetryFinish)
				}
				if len(state.pendingClaimReleases) != tc.wantPendingAfter {
					t.Fatalf("pendingClaimReleases = %d, want %d", len(state.pendingClaimReleases), tc.wantPendingAfter)
				}
			})
		}
	})

	t.Run("unretired stale completion holds lease while live and releases once retired", func(t *testing.T) {
		t.Parallel()
		for _, evicted := range []bool{false, true} {
			name := "owned_in_scheduler"
			if evicted {
				name = "evicted_from_scheduler"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				issue := connector.Issue{ID: "wi_1311", Identifier: "example#1311", State: "In Progress"}
				ownerExec := &staleTestExecution{unretired: true}
				var activeExec runpkg.Execution = ownerExec
				if evicted {
					activeExec = nil
				}
				scheduling := &nativeCompletionScheduling{
					hubSchedulingSource: &hubSchedulingSource{
						execution:    activeExec,
						releaseError: runpkg.ErrProviderSessionUnretired,
					},
				}
				cfg := Config{ActiveStates: []string{"Todo", "In Progress", "Rework"}}
				orch := &Orchestrator{
					cfg:        cfg,
					connector:  &nativeWorkflowConnector{autoPromoteTickConnector: &autoPromoteTickConnector{}},
					scheduling: scheduling,
					now:        func() time.Time { return now },
				}
				state := newState(cfg)
				orch.handleRunResult(t.Context(), &state, runpkg.Completion{
					IssueID:     issue.ID,
					CompletedAt: now,
					Err:         unretiredErr,
					Request: runpkg.RunRequest{
						Issue:         issue,
						Mode:          runpkg.RunModeImplement,
						Generation:    1,
						WorkAttemptID: 1,
						Execution:     ownerExec,
					},
				})
				if scheduling.releases != 0 || ownerExec.finishCalls != 0 {
					t.Fatalf("released unretired execution immediately: sched=%d finish=%d", scheduling.releases, ownerExec.finishCalls)
				}
				if pending, ok := state.pendingClaimReleases[issue.ID]; !ok || pending.Execution != ownerExec {
					t.Fatalf("pendingClaimReleases[%s] = %+v (ok=%t), want Execution=ownerExec", issue.ID, pending, ok)
				}

				orch.retryPendingClaimReleases(t.Context(), &state, now.Add(time.Minute))
				if len(state.pendingClaimReleases) != 1 {
					t.Fatalf("pendingClaimReleases while unretired = %d, want 1", len(state.pendingClaimReleases))
				}

				ownerExec.unretired = false
				scheduling.releaseError = nil
				orch.retryPendingClaimReleases(t.Context(), &state, now.Add(2*time.Minute))
				wantSched, wantFinish := 2, 0
				if evicted {
					wantSched, wantFinish = 0, 2
				}
				if scheduling.releases != wantSched || ownerExec.finishCalls != wantFinish {
					t.Fatalf("post-retirement releases sched=%d finish=%d, want sched=%d finish=%d", scheduling.releases, ownerExec.finishCalls, wantSched, wantFinish)
				}
				if len(state.pendingClaimReleases) != 0 {
					t.Fatalf("pendingClaimReleases remaining = %d, want 0", len(state.pendingClaimReleases))
				}
			})
		}
	})

	t.Run("releaseShutdownClaims does not let stale pending entry shadow successor claim", func(t *testing.T) {
		t.Parallel()
		issue := connector.Issue{ID: "wi_1313", Identifier: "example#1313", State: "In Progress"}
		staleExec := &staleTestExecution{unretired: true}
		successorExec := &staleTestExecution{}
		scheduling := &nativeCompletionScheduling{
			hubSchedulingSource: &hubSchedulingSource{execution: successorExec},
		}
		cfg := Config{ActiveStates: []string{"Todo", "In Progress", "Rework"}}
		orch := &Orchestrator{
			cfg:        cfg,
			scheduling: scheduling,
			supervisor: &runpkg.Supervisor{},
			now:        func() time.Time { return now },
		}
		state := newState(cfg)
		state.Claimed[issue.ID] = Claimed{Issue: issue}
		state.pendingClaimReleases[issue.ID] = pendingClaimRelease{
			Issue:     issue,
			Reason:    "orchestrator_release",
			Execution: staleExec,
		}

		orch.releaseShutdownClaims(t.Context(), &state)
		if scheduling.releases != 1 {
			t.Fatalf("shutdown ReleaseClaim calls = %d, want 1 for active successor", scheduling.releases)
		}
		if staleExec.finishCalls != 0 {
			t.Fatalf("stale execution was touched during successor shutdown: finishCalls=%d", staleExec.finishCalls)
		}
	})
}

func TestNativeCompletionIdenticalTreeRetainsBackoffAcrossHandoff(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	t.Run("different commit timestamp message and session with identical tree retains backoff across restart", func(t *testing.T) {
		t.Parallel()
		db := newRuntimeFixture()
		issue := connector.Issue{ID: "wi_tree_handoff", Identifier: "example#101", Title: "Retry test", State: "Rework"}
		tick := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
		native := &nativeWorkflowConnector{
			autoPromoteTickConnector: tick,
			states: []connector.WorkflowState{
				{Name: "Rework", Dispatchable: true, Transitions: []string{"Done", "Blocked"}},
				{Name: "Done", Terminal: true},
				{Name: "Blocked"},
			},
			reviewState: &connector.ChangeReview{Current: true, ChangesRequested: true},
		}
		cfg := normalizeConfig(Config{
			ActiveStates:          []string{"Rework"},
			TerminalStates:        []string{"Done"},
			FailureRetryBaseDelay: time.Second,
			MaxRetryBackoff:       time.Minute,
		})
		cfg.AutoPromote.HumanReview = new(false)
		scheduling := &nativeCompletionScheduling{hubSchedulingSource: &hubSchedulingSource{}}
		orch := &Orchestrator{cfg: cfg, connector: native, workflowMetrics: db, workAttempts: db, scheduling: scheduling}
		state := newState(cfg)
		state.Claimed[issue.ID] = Claimed{Issue: issue}

		running := Running{
			Issue:         issue,
			Mode:          RunModeImplement,
			Attempt:       3,
			SessionID:     "session-new-after-handoff",
			WorkAttemptID: 42,
			Generation:    7,
			TurnCount:     1,
			CompletionSourceStart: completionSourceStartRecord{
				Captured:               true,
				WorkspaceHeadAvailable: true,
				Fingerprint: completionSourceFingerprint{
					WorkspaceHead: "1111111111111111111111111111111111111111",
					WorkspaceTree: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				},
			},
		}
		event := runpkg.Completion{
			IssueID:     issue.ID,
			CompletedAt: now,
			Request:     RunRequest{Mode: RunModeImplement},
			Result: RunResult{
				FinalState:   FinalStateCompleted,
				FinalMessage: "Different agent message on new session\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```",
				DiffStats: DiffStats{
					Status:  "clean",
					HeadSHA: "2222222222222222222222222222222222222222",
					TreeSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				},
				NativeChange: &runpkg.NativeChange{
					Changed:   true,
					ChangeID:  "change_1",
					VersionID: "version_2",
					HeadSHA:   "2222222222222222222222222222222222222222",
				},
			},
		}
		if !orch.completeNativeChangeRun(t.Context(), &state, event, running, FinalStateCompleted) {
			t.Fatal("completeNativeChangeRun() = false, want true")
		}
		got, ok := state.Retry[issue.ID]
		if !ok || got.Attempt != 4 || !got.DueAt.After(now) {
			t.Fatalf("identical tree retry = (%+v, ok=%v), want attempt=4 with backoff after %v", got, ok, now)
		}
		if len(tick.comments) != 0 {
			t.Fatalf("stale rework posted unexpected completion comment: %v", tick.comments)
		}

		restarted := &Orchestrator{cfg: cfg, connector: native, workflowMetrics: db, workAttempts: db}
		restartedState := newState(cfg)
		restarted.restoreWorkAttemptRetryIntents(t.Context(), &restartedState, []connector.Issue{issue}, now)
		restored, ok := restartedState.Retry[issue.ID]
		if !ok || restored.Attempt != 4 || !restored.DueAt.Equal(got.DueAt) {
			t.Fatalf("restarted retry = (%+v, ok=%v), want attempt=4 due=%v", restored, ok, got.DueAt)
		}
	})

	t.Run("ready-for-landing handoff does not write a machine_retry record", func(t *testing.T) {
		t.Parallel()
		db := newRuntimeFixture()
		issue := connector.Issue{ID: "wi_pub_handoff", Identifier: "example#102", Title: "Published handoff", State: "In Progress"}
		tick := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
		native := &nativeWorkflowConnector{
			autoPromoteTickConnector: tick,
			states: []connector.WorkflowState{
				{Name: "In Progress", Dispatchable: true, Transitions: []string{"Rework", "Done"}},
				{Name: "Rework", Dispatchable: true, Transitions: []string{"Done"}},
				{Name: "Done", Terminal: true},
			},
			reviewState: &connector.ChangeReview{Current: true},
		}
		cfg := normalizeConfig(Config{
			ActiveStates:          []string{"In Progress", "Rework"},
			TerminalStates:        []string{"Done"},
			FailureRetryBaseDelay: time.Second,
			MaxRetryBackoff:       time.Minute,
		})
		cfg.AutoPromote.HumanReview = new(false)
		scheduling := &nativeCompletionScheduling{hubSchedulingSource: &hubSchedulingSource{}}
		orch := &Orchestrator{cfg: cfg, connector: native, workflowMetrics: db, workAttempts: db, scheduling: scheduling}
		state := newState(cfg)
		state.Claimed[issue.ID] = Claimed{Issue: issue}

		running := Running{Issue: issue, Mode: RunModeImplement, Attempt: 2, WorkAttemptID: 43, Generation: 8}
		event := runpkg.Completion{
			IssueID:     issue.ID,
			CompletedAt: now,
			Request:     RunRequest{Mode: RunModeImplement},
			Result: RunResult{
				FinalState:   FinalStateCompleted,
				FinalMessage: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```",
				NativeChange: &runpkg.NativeChange{
					Changed:   true,
					ChangeID:  "change_2",
					VersionID: "version_1",
					HeadSHA:   "3333333333333333333333333333333333333333",
				},
			},
		}
		if !orch.completeNativeChangeRun(t.Context(), &state, event, running, FinalStateCompleted) {
			t.Fatal("completeNativeChangeRun() = false, want true")
		}

		restarted := &Orchestrator{cfg: cfg, connector: native, workflowMetrics: db, workAttempts: db}
		restartedState := newState(cfg)
		restarted.restoreWorkAttemptRetryIntents(t.Context(), &restartedState, []connector.Issue{issue}, now)
		if restored, ok := restartedState.Retry[issue.ID]; ok {
			t.Fatalf("ready-for-landing handoff persisted unexpected machine_retry record: %+v", restored)
		}
	})
}
