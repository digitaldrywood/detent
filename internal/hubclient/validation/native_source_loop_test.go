package validation_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/scenariotest"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type sourceRepairAgent struct {
	mu sync.Mutex
	scenariotest.CommittingAgent
	auditRework    bool
	requests       []runner.AgentTurnRequest
	workspaceHooks *sourceLoopWorkspace
	gateRepair     bool
	roundVerdicts  int
	roundChoices   []string
	roundPrompts   []string
	deadlineRound  string
	deadlineRounds int
	timedOut       int
	timedOutPath   string
	oldWriter      procgroup.Identity
	oldWait        chan error
	oldInput       io.WriteCloser
}

type sourceLoopWorkspace struct {
	*workspace.LocalGit
	mu               sync.Mutex
	beforeRuns       int
	afterRuns        int
	reviewBeforeRuns int
	reviewAfterRuns  int
}

func (w *sourceLoopWorkspace) BeforeRun(ctx context.Context, info workspace.Info, issue workspace.Issue) error {
	w.mu.Lock()
	if issue.ReviewVersionID != "" {
		w.reviewBeforeRuns++
	} else {
		w.beforeRuns++
	}
	w.mu.Unlock()
	return w.LocalGit.BeforeRun(ctx, info, issue)
}

func (w *sourceLoopWorkspace) AfterRun(ctx context.Context, info workspace.Info, issue workspace.Issue) {
	w.mu.Lock()
	if issue.ReviewVersionID != "" {
		w.reviewAfterRuns++
	} else {
		w.afterRuns++
	}
	w.mu.Unlock()
	w.LocalGit.AfterRun(ctx, info, issue)
}

func (*sourceRepairAgent) VerifyResume(_ context.Context, _ runner.AgentProcessRequest, resume runner.AgentResume) error {
	if resume.ThreadID != "thread-native" {
		return errors.New("repair must resume implementer")
	}
	return nil
}

func (a *sourceRepairAgent) RunTurn(ctx context.Context, request runner.AgentTurnRequest, update runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	return a.RunTurnWithTools(ctx, request, nil, nil, update)
}

func (a *sourceRepairAgent) RunTurnWithTools(ctx context.Context, request runner.AgentTurnRequest, tools []runner.AgentTool, handler runner.AgentToolHandler, update runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if strings.HasPrefix(request.Prompt, "Judge the completed Detent round") {
		if !request.ReadOnly || !request.TextOnly || request.Resume != (runner.AgentResume{}) {
			return runner.AgentTurnResult{}, errors.New("round verdict was not an independent read-only turn")
		}
		a.roundPrompts = append(a.roundPrompts, request.Prompt)
		index := a.roundVerdicts
		a.roundVerdicts++
		body := `{"action":"continue","next_phase":"implement","reason":"The failed check needs a source repair."}`
		switch {
		case index < len(a.roundChoices):
			body = a.roundChoices[index]
		case a.deadlineRound != "" && a.WritableCalls == 0:
			body = fmt.Sprintf(`{"action":"continue","next_phase":"implement","reason":"Fixture evaluated the timed-out round %d."}`, a.roundVerdicts)
		case strings.Contains(request.Prompt, "\nPhase: merge\n"):
			body = `{"action":"done","reason":"The reviewed source landed."}`
		case a.Validator == "pass" && (!a.gateRepair || index != 0) && (!a.auditRework || index != 0) && a.SourceVerdict != "rework":
			body = `{"action":"continue","next_phase":"merge","reason":"The independent checks passed for the current source."}`
		}
		return runner.AgentTurnResult{}, update(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: body})
	}
	a.requests = append(a.requests, request)
	a.workspaceHooks.mu.Lock()
	beforeRuns, afterRuns := a.workspaceHooks.beforeRuns, a.workspaceHooks.afterRuns
	a.workspaceHooks.mu.Unlock()
	if beforeRuns != 1 || afterRuns != 0 {
		return runner.AgentTurnResult{}, errors.New("source workspace hooks ran outside the enclosing execution lifecycle")
	}
	review := strings.Contains(request.Prompt, "Detent validator-agent") || strings.Contains(request.Prompt, "independent Detent implementation reviewer")
	if !review && a.deadlineRound != "" && a.WritableCalls == 0 {
		if a.oldWait != nil {
			if alive, err := procgroup.Alive(a.oldWriter); alive || err != nil {
				return runner.AgentTurnResult{}, fmt.Errorf("replacement started while the prior writer could still run: alive=%t error=%v", alive, err)
			}
			<-a.oldWait
			a.oldWait = nil
			if err := a.oldInput.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
				return runner.AgentTurnResult{}, err
			}
		}
		resume := runner.AgentResume{}
		if a.timedOut > 0 {
			resume = runner.AgentResume{ThreadID: "thread-native", SessionID: "session-busy"}
		}
		if a.timedOut > 0 {
			data, err := os.ReadFile(filepath.Join(request.Workspace, "UNFINISHED.md"))
			if err != nil || string(data) != "retained edits\n" || request.Workspace != a.timedOutPath || request.Resume != resume {
				return runner.AgentTurnResult{}, fmt.Errorf("deadline continuation lost source or session: resume=%+v want=%+v error=%v", request.Resume, resume, err)
			}
		}
		if a.timedOut < a.deadlineRounds {
			a.timedOut++
			a.timedOutPath = request.Workspace
			if err := os.WriteFile(filepath.Join(request.Workspace, "UNFINISHED.md"), []byte("retained edits\n"), 0o600); err != nil {
				return runner.AgentTurnResult{}, err
			}
			if a.deadlineRound == "idle" {
				child := exec.CommandContext(context.WithoutCancel(ctx), "cat")
				input, err := child.StdinPipe()
				if err != nil {
					return runner.AgentTurnResult{}, err
				}
				procgroup.Configure(ctx, child)
				if err := procgroup.Start(child); err != nil {
					input.Close()
					return runner.AgentTurnResult{}, err
				}
				a.oldInput = input
				wait := make(chan error, 1)
				a.oldWait = wait
				go func() { wait <- procgroup.Wait(child) }()
				a.oldWriter, err = procgroup.Inspect(child)
				if err != nil {
					return runner.AgentTurnResult{}, err
				}
				if err := update(runner.AgentUpdate{Type: runner.AgentUpdateProcessStarted, WorkerProcess: a.oldWriter}); err != nil {
					return runner.AgentTurnResult{}, err
				}
			}
			if err := update(runner.AgentUpdate{Type: runner.AgentUpdateTurnStarted, ThreadID: "thread-native", TurnID: "deadline-turn", ProviderSessionID: "session-busy"}); err != nil {
				return runner.AgentTurnResult{}, err
			}
			result := runner.AgentTurnResult{ThreadID: "thread-native", TurnID: "deadline-turn", SessionID: "session-busy"}
			if a.deadlineRound == "review" {
				if err := update(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, ThreadID: "thread-native", TurnID: result.TurnID, Delta: "Working."}); err != nil {
					return runner.AgentTurnResult{}, err
				}
				return result, runner.ErrTurnDurationExceeded
			}
			return result, &sessiontimeout.Error{Kind: sessiontimeout.Idle, Limit: 5 * time.Minute}
		}
		stage := exec.CommandContext(ctx, "git", "add", "UNFINISHED.md")
		stage.Dir = request.Workspace
		if output, err := stage.CombinedOutput(); err != nil {
			return runner.AgentTurnResult{}, fmt.Errorf("stage the reviewed edits: %w: %s", err, output)
		}
	}
	if review && (!request.ReadOnly || request.Workspace != a.Workspace) {
		return runner.AgentTurnResult{}, errors.New("independent reviewer did not receive the retained source with read-only access")
	}
	if strings.Contains(request.Prompt, "Detent's independent security auditor") {
		a.Calls++
		if request.Resume.ThreadID != "" || request.Resume.SessionID != "" || request.Workspace == a.Workspace {
			return runner.AgentTurnResult{}, errors.New("audit reused implementer session or workspace")
		}
		body := `{"verdict":"pass","summary":"Checked security","findings":[]}`
		if a.WritableCalls == 1 && a.auditRework {
			body = `{"verdict":"fail","summary":"Checked authorization","findings":[{"id":"auth","certainty":"confirmed","severity":"p1","body":"Missing authorization","status":"unresolved"}]}`
		}
		if err := update(runner.AgentUpdate{Type: runner.AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 1 << 30, GroupID: 1 << 30, StartedAt: time.Now()}}); err != nil {
			return runner.AgentTurnResult{}, err
		}
		if err := update(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: body}); err != nil {
			return runner.AgentTurnResult{}, err
		}
		return runner.AgentTurnResult{ThreadID: "thread-audit", TurnID: "audit-turn", AuthenticationMode: "api_key"}, nil
	}
	if !review && a.WritableCalls > 0 {
		if request.Workspace != a.Workspace || request.Resume.ThreadID != "thread-native" ||
			(!strings.Contains(request.Prompt, "Checked") && !strings.Contains(request.Prompt, "Exercise the missing acceptance case.") && (!a.gateRepair || !strings.Contains(request.Prompt, "repair required"))) {
			return runner.AgentTurnResult{}, errors.New("repair lost implementation resume or review findings")
		}
		repairFile := "REPAIR.md"
		if a.FilePath != "" {
			repairFile = "repair.go"
		}
		if err := os.WriteFile(filepath.Join(request.Workspace, repairFile), []byte("repaired\n"), 0o600); err != nil {
			return runner.AgentTurnResult{}, err
		}
		if output, err := exec.CommandContext(ctx, "git", "-C", request.Workspace, "add", repairFile).CombinedOutput(); err != nil {
			return runner.AgentTurnResult{}, errors.Join(err, errors.New(string(output)))
		}
		if err := update(runner.AgentUpdate{Type: runner.AgentUpdateTurnCompleted, ThreadID: "thread-native", TurnID: "repair-checkpoint", Status: "completed"}); err != nil {
			return runner.AgentTurnResult{}, err
		}
		a.Validator, a.SourceVerdict = "pass", "pass"
	}
	return a.CommittingAgent.RunTurnWithTools(ctx, request, tools, handler, update)
}

func runNativeSourceReviewLoop(t *testing.T, factories scenariotest.Constructors) {
	scenariotest.RepositoryRootOnce.Do(func() { scenariotest.NativeChangeFixtureRoot = os.Getenv("TMPDIR") })
	t.Parallel()
	for _, test := range []struct {
		name           string
		sourceReview   bool
		audit          bool
		auditRework    bool
		ssh            bool
		verdict        string
		gateRepair     bool
		loseReceipt    bool
		land           bool
		roundChoice    string
		wantReason     string
		wantVersions   int
		wantCalls      int
		wantReviewed   bool
		deadlineRound  string
		deadlineRounds int
	}{
		{name: "audit repair before acceptance", audit: true, auditRework: true, verdict: "pass", wantVersions: 2, wantCalls: 5, wantReviewed: true},
		{name: "old audit approval cannot approve repaired head", audit: true, verdict: "rework", wantVersions: 2, wantCalls: 6, wantReviewed: true},
		{name: "accepted source lands and records completion", land: true, verdict: "pass", wantVersions: 1, wantCalls: 2, wantReviewed: true},
		{name: "gate repair", gateRepair: true, verdict: "pass", wantVersions: 2, wantCalls: 4, wantReviewed: true},
		{name: "validator repair", loseReceipt: true, verdict: "rework", wantVersions: 2, wantCalls: 4, wantReviewed: true},
		{name: "quiet session restart", deadlineRound: "idle", deadlineRounds: 2, verdict: "pass", wantVersions: 1, wantCalls: 2, wantReviewed: true},
		{name: "busy round review", deadlineRound: "review", deadlineRounds: 1, verdict: "pass", wantVersions: 1, wantCalls: 2, wantReviewed: true},
		{name: "SSH validator repair", ssh: true, verdict: "rework", wantVersions: 2, wantCalls: 4, wantReviewed: true},
		{name: "implementation repair before acceptance", sourceReview: true, verdict: "pass", wantVersions: 2, wantCalls: 5, wantReviewed: true},
		{name: "wait retains routing", verdict: "wait", wantVersions: 1, wantCalls: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h := scenariotest.NewPlannerHub(t, "In Review", []tracker.NativeState{{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}}, {Name: "In Progress", Dispatchable: true, Transitions: []string{"In Review", "Done", "Todo"}}, {Name: "In Review", Transitions: []string{"In Progress", "Done"}}, {Name: "Done", Terminal: true, Transitions: []string{"Todo"}}}, factories)
			next := h.Descriptor
			next.Gates.Validator = true
			next.Gates.SecurityAudit = test.audit
			if test.sourceReview {
				next.Gates.AutomatedReview = gate.AutomatedReviewRequired
			}
			next = next.WithID()
			if _, err := h.Admin.ApproveProjectPolicy(t.Context(), policy.Change{ExpectedID: h.Descriptor.ID, Policy: next}); err != nil {
				t.Fatal(err)
			}
			h.Descriptor = next
			issue := h.CreateInProgress(t, "Repair review findings")
			candidate := h.Claim(t, issue.ID)
			stopHeartbeat := h.StartLeaseHeartbeat(t, issue.ID)
			execution := h.Scheduler.RunExecution(issue.ID)
			lease := execution.Recovery().Lease
			phasesSupported, err := h.Native.PhaseReceiptRoute(t.Context(), tracker.NativeWorkItemID(issue.ID))
			if err != nil {
				t.Fatal(err)
			}
			h.FailChanges.DropPhaseReceipt.Store(phasesSupported && test.loseReceipt)
			source := scenariotest.NativeChangeSourceRepo(t)
			remote := filepath.Join(t.TempDir(), "origin.git")
			scenariotest.NativeChangeGit(t, source, "init", "--bare", "-b", "main", remote)
			h.ConfigureCloneURL(remote)
			scenariotest.NativeChangeGit(t, source, "remote", "add", "origin", remote)
			testenv.UseGitHubFixtureRemote(t, source, remote, scenariotest.NativeChangeRepository)
			scenariotest.NativeChangeGit(t, source, "push", "-u", "origin", "main")
			backend, err := workspace.NewBackend(workspace.KindLocalGit, workspace.LocalGitOptions{ProcessSource: scenariotest.EmptyProcessSource, Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: source, AutoBranch: true})
			if err != nil {
				t.Fatal(err)
			}
			loopWorkspace := &sourceLoopWorkspace{LocalGit: backend.(*workspace.LocalGit)}
			sessions := api.NewRunnerSessions(h.Native)
			committing := scenariotest.CommittingAgent{Staged: true, Complete: true, Validator: test.verdict}
			if test.audit {
				committing.FilePath = "change.go"
			}
			provider := &sourceRepairAgent{deadlineRound: test.deadlineRound, deadlineRounds: test.deadlineRounds, gateRepair: test.gateRepair, workspaceHooks: loopWorkspace, auditRework: test.auditRework, CommittingAgent: committing}
			t.Cleanup(func() {
				if provider.oldWait != nil {
					if err := provider.oldInput.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
						t.Error(err)
					}
					<-provider.oldWait
				}
			})
			if test.roundChoice != "" {
				provider.roundChoices = []string{test.roundChoice}
			}
			if test.sourceReview {
				provider.SourceVerdict = "rework"
			}
			gateRuns := filepath.Join(t.TempDir(), "gate-runs")
			command := "printf '%s\\n' checked >> '" + strings.ReplaceAll(gateRuns, "'", "'\\''") + "'"
			if test.gateRepair {
				command += " && { test -f REPAIR.md || { printf '%s\\n' 'repair required'; exit 1; }; }"
			}
			agent, err := runner.NewRunner(runner.Dependencies{ProcessSource: scenariotest.EmptyProcessSource, Store: sessions, ProjectID: "local", Workflow: config.Workflow{Config: config.Config{Agent: config.Agent{MaxTurns: 1, MaxRetryBackoffMS: 1}, Gate: gate.Config{Run: command, SecurityAudit: gate.SecurityAuditConfig{Enabled: test.audit}, AutomatedReview: next.Gates.AutomatedReview, Validator: gate.ValidatorConfig{Enabled: true}}}, Prompt: "Complete the issue"}, Workspace: loopWorkspace, AgentBackend: provider, ReapWorkspaceProcesses: func(context.Context, string, time.Duration) (int, error) { return 0, nil }})
			if err != nil {
				t.Fatal(err)
			}
			runExecution := execution
			if test.ssh {
				remote, closePeers := scenariotest.NativeSSHExecution(t, t.Context(), execution, t.TempDir())
				defer closePeers()
				runExecution = remote
			}
			request := runner.RunRequest{Execution: runExecution, ProjectID: "local", Issue: candidate, Mode: runner.RunModeImplement, DeferExecutionFinish: test.land}
			result, err := agent.Run(t.Context(), request)
			if err != nil {
				t.Fatal(err)
			}
			if loopWorkspace.beforeRuns != 1 || loopWorkspace.afterRuns > 1 {
				t.Fatalf("workspace lifecycle: before=%d after=%d", loopWorkspace.beforeRuns, loopWorkspace.afterRuns)
			}
			if loopWorkspace.reviewBeforeRuns != 0 || loopWorkspace.reviewAfterRuns != 0 {
				t.Errorf("independent checks recreated the source worktree: before=%d after=%d", loopWorkspace.reviewBeforeRuns, loopWorkspace.reviewAfterRuns)
			}
			gateLog, err := os.ReadFile(gateRuns)
			wantGateRuns := 1
			if test.gateRepair {
				wantGateRuns = 2
			}
			if !test.wantReviewed {
				wantGateRuns = 0
			}
			if wantGateRuns == 0 {
				if err == nil || !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("gate ran on unreviewed version: %q (%v)", string(gateLog), err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if n := strings.Count(string(gateLog), "checked\n"); n != wantGateRuns {
					t.Errorf("gate ran %d times across %d checked heads, want %d", n, test.wantVersions, wantGateRuns)
				}
			}
			if phasesSupported && test.loseReceipt {
				branch := sourceLoopGitOutput(t, provider.Workspace, "branch", "--show-current")
				if branch == "" {
					t.Fatal("implementation lost its item branch")
				}
				want := sourceLoopGitOutput(t, provider.Workspace, "rev-parse", "HEAD")
				if got := sourceLoopGitOutput(t, provider.Workspace, "ls-remote", "origin", "refs/heads/"+branch); !strings.HasPrefix(got, want+"\t") {
					t.Errorf("item branch on origin = %q, want head %s", got, want)
				}
			}
			for index, request := range provider.requests {
				if request.MaxTurns != 0 {
					t.Fatalf("phase %d inherited the legacy session turn cap: %d", index, request.MaxTurns)
				}
			}
			if phasesSupported && test.loseReceipt && h.FailChanges.PhaseReceiptDrops.Load() != 1 {
				t.Error("runner never reconciled the lost response after recording a pushed phase")
			}
			if phasesSupported && (test.gateRepair || test.loseReceipt || test.deadlineRound != "") {
				receipt, err := h.Native.LatestRoundVerdict(t.Context(), tracker.NativeWorkItemID(issue.ID))
				if err != nil {
					t.Fatal(err)
				}
				if receipt == nil || receipt.RoundID == "" || receipt.Action != "continue" || receipt.NextPhase != "merge" {
					t.Errorf("round history lost the accepted round or next phase: %+v %v", receipt, err)
				}
			}
			if test.roundChoice != "" {
				if provider.WritableCalls != 2 || len(provider.roundPrompts) != 2 {
					t.Fatalf("round decision did not drive a second implementation turn: writable=%d verdicts=%d", provider.WritableCalls, len(provider.roundPrompts))
				}
				_, prior, ok := strings.Cut(provider.roundPrompts[1], "\nPrior verdict:\n")
				if !ok || !strings.Contains(prior, `"next_phase":"implement"`) || !strings.Contains(prior, test.wantReason) {
					t.Errorf("round history did not record the decision and reason: %s", prior)
				}
			}
			change := result.NativeChange
			validCalls := provider.Calls == test.wantCalls
			if test.auditRework || test.sourceReview {
				validCalls = provider.Calls >= test.wantCalls && provider.Calls <= test.wantCalls+1
			}
			if change == nil || change.Reviewed != test.wantReviewed || !validCalls || execution.Recovery().Lease.ID != lease.ID || execution.Recovery().Lease.FencingToken != lease.FencingToken {
				t.Fatalf("loop lost result or lease: change=%+v calls=%d lease=%+v", change, provider.Calls, execution.Recovery().Lease)
			}
			detail, err := h.Admin.Change(t.Context(), tracker.NativeWorkItemID(issue.ID), change.ChangeID)
			if err != nil {
				t.Fatal(err)
			}
			if len(detail.Versions) != test.wantVersions {
				t.Fatalf("versions=%d want=%d", len(detail.Versions), test.wantVersions)
			}
			owner := execution.(*scenariotest.OwnedExecution)
			reviewSessions := map[int64]bool{}
			for _, review := range detail.Reviews {
				session := int64(0)
				if review.Validator != nil {
					session = review.Validator.SessionID
				}
				if review.ImplementationReview != nil {
					session = review.ImplementationReview.SessionID
				}
				if review.SecurityAudit != nil {
					session = review.SecurityAudit.SessionID
				}
				if session == 0 || reviewSessions[session] || owner.CompletionData().Runtime != nil && owner.CompletionData().Runtime.Activity != nil && session == owner.CompletionData().Runtime.Activity.SessionID {
					t.Fatalf("review reused a session: %+v", review)
				}
				reviewSessions[session] = true
			}
			for _, version := range detail.Versions {
				if version.AttemptID != owner.CompletionData().AttemptID || version.RunID != owner.CompletionData().RunID || version.Validation != nil && version.Validation.HeadSHA != version.HeadSHA {
					t.Fatalf("version lost source-run provenance: %+v", version)
				}
				for _, review := range detail.Reviews {
					if review.VersionID != version.ID {
						continue
					}
					verdict := review.Validator
					if verdict == nil {
						verdict = review.ImplementationReview
					}
					if review.SecurityAudit != nil {
						if review.SecurityAudit.VersionID != version.ID || review.SecurityAudit.Run.HeadSHA != version.HeadSHA {
							t.Fatalf("audit escaped immutable version: %+v", review)
						}
						continue
					}
					if verdict == nil || verdict.VersionID != version.ID || verdict.HeadSHA != version.HeadSHA {
						t.Fatalf("review escaped immutable version: %+v", review)
					}
					for _, receipt := range verdict.Commands {
						if receipt.HeadSHA != version.HeadSHA || version.Validation != nil && receipt.TreeSHA != version.Validation.TreeSHA {
							t.Fatalf("earlier head receipt carried forward: %+v", receipt)
						}
					}
				}
			}
			if test.wantVersions == 2 && detail.Versions[0].HeadSHA == detail.Versions[1].HeadSHA {
				t.Fatal("repair did not publish a new head")
			}
			if test.wantReviewed {
				wantReviews := 2
				if test.audit {
					wantReviews = 3
					if !test.auditRework {
						wantReviews = 4
					}
				}
				if test.sourceReview {
					wantReviews = 3
				}
				if test.land || test.deadlineRound != "" {
					wantReviews = 1
				}
				if len(detail.Reviews) != wantReviews {
					t.Fatalf("reviews=%d want=%d", len(detail.Reviews), wantReviews)
				}
				if change.SecurityAudit != nil && change.SecurityAudit.Run.HeadSHA != change.HeadSHA || change.ImplementationReview != nil && change.ImplementationReview.HeadSHA != change.HeadSHA || change.Validator == nil || change.Validator.HeadSHA != change.HeadSHA {
					t.Fatalf("old verdict carried into completion: %+v", change)
				}
			}
			if test.land {
				attempt := owner.CompletionData().AttemptID
				landed, err := agent.Run(t.Context(), runner.RunRequest{Execution: runExecution, ProjectID: "local", Issue: candidate, Mode: runner.RunModeMerge, RetainItemWorkspace: true, DeferExecutionFinish: true})
				if err != nil || landed.NativeLanding == nil || !landed.NativeLanding.Landed {
					t.Fatalf("retained source did not land under the current lease: %+v %v", landed.NativeLanding, err)
				}
				if owner.CompletionData().AttemptID != attempt || loopWorkspace.beforeRuns != 1 || loopWorkspace.afterRuns > 1 || sourceLoopGitOutput(t, remote, "rev-parse", "refs/heads/main") != landed.NativeLanding.MergeSHA {
					t.Fatal("landing changed execution ownership or workspace lifecycle")
				}
				if phasesSupported {
					receipt, err := h.Native.LatestRoundVerdict(t.Context(), tracker.NativeWorkItemID(issue.ID))
					if err != nil || receipt == nil || receipt.Action != "done" || receipt.Disposition != "landed" || receipt.PreviousRoundID == "" {
						t.Fatalf("landing did not record one verified completion verdict: %+v %v", receipt, err)
					}
				}
			}
			wantLane := "In Progress"
			if test.land {
				wantLane = "Done"
			}
			if state := h.State(t, issue.ID); state != wantLane {
				t.Fatalf("item lane = %s, want %s", state, wantLane)
			}
			stopHeartbeat()
			if err := h.Scheduler.ReleaseClaim(t.Context(), issue.ID, "completed"); err != nil {
				t.Fatal(err)
			}
			runtime, err := h.Admin.RuntimeEvidence(t.Context(), tracker.NativeWorkItemID(issue.ID), owner.CompletionData().AttemptID)
			if err != nil || runtime.Attempt == nil || runtime.Attempt.LeaseID != lease.ID || runtime.Attempt.Status != "succeeded" {
				t.Fatalf("single run did not finish under original lease: %+v %v", runtime.Attempt, err)
			}
		})
	}
}

func sourceLoopGitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSuffix(string(out), "\n")
}

type phaseRecoveryAgent struct {
	scenariotest.CommittingAgent
	head       string
	gateRuns   string
	workspace  string
	repair     bool
	writeTurns int
}

func (a *phaseRecoveryAgent) RunTurnWithTools(ctx context.Context, request runner.AgentTurnRequest, _ []runner.AgentTool, handler runner.AgentToolHandler, update runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	if strings.Contains(request.Prompt, "Detent validator-agent") && !strings.Contains(request.Prompt, `receipt_id="`) && handler != nil {
		arguments, _ := json.Marshal(map[string]string{"command": "test -f CHANGE.md"})
		if result, err := handler(ctx, runner.AgentToolCall{Name: "detent_run_validation", Arguments: arguments}); err == nil {
			var receipt gate.CommandResult
			if json.Unmarshal([]byte(result.Content), &receipt) == nil && receipt.ReceiptID != "" && receipt.ExitCode == 0 {
				request.Prompt += fmt.Sprintf("\nreceipt_id=%q command=%q head=%s tree=%s exit=0\n", receipt.ReceiptID, receipt.Command, receipt.HeadSHA, receipt.TreeSHA)
			}
		}
	}
	return a.RunTurn(ctx, request, update)
}

func (a *phaseRecoveryAgent) RunTurn(ctx context.Context, request runner.AgentTurnRequest, update runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	if strings.HasPrefix(request.Prompt, "Judge the completed Detent round") {
		next := "merge"
		if a.repair && a.writeTurns == 0 {
			next = "implement"
		}
		message := fmt.Sprintf(`{"action":"continue","next_phase":%q,"reason":"The recorded gate result determines the next phase."}`, next)
		return runner.AgentTurnResult{}, update(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: message})
	}
	if request.Resume != (runner.AgentResume{}) {
		return runner.AgentTurnResult{}, errors.New("replacement reused the retired implementation session")
	}
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "HEAD")
	cmd.Dir = request.Workspace
	head, err := cmd.Output()
	if err != nil {
		return runner.AgentTurnResult{}, err
	}
	if !request.ReadOnly {
		if !a.repair || a.writeTurns != 0 || strings.TrimSpace(string(head)) != a.head || !strings.Contains(request.Prompt, "gate repair required") {
			return runner.AgentTurnResult{}, errors.New("replacement restarted a completed implementation phase")
		}
		if err := os.WriteFile(filepath.Join(request.Workspace, "REPAIR.md"), []byte("repaired\n"), 0o600); err != nil {
			return runner.AgentTurnResult{}, err
		}
		stage := exec.CommandContext(ctx, "git", "add", "REPAIR.md")
		stage.Dir = request.Workspace
		if err := stage.Run(); err != nil {
			return runner.AgentTurnResult{}, err
		}
		a.writeTurns++
		return a.CommittingAgent.RunTurn(ctx, request, update)
	}
	if a.writeTurns == 0 {
		if strings.TrimSpace(string(head)) != a.head {
			return runner.AgentTurnResult{}, errors.New("replacement reviewed a different commit")
		}
		if _, err := os.Stat(a.gateRuns); !errors.Is(err, os.ErrNotExist) {
			return runner.AgentTurnResult{}, errors.New("project gate ran before validator approval")
		}
	} else {
		if !a.repair || strings.TrimSpace(string(head)) == a.head {
			return runner.AgentTurnResult{}, errors.New("replacement did not review the repaired commit")
		}
		data, err := os.ReadFile(a.gateRuns)
		if err != nil || len(strings.Fields(string(data))) != 1 {
			return runner.AgentTurnResult{}, errors.New("repaired commit gate ran before validator approval")
		}
	}
	a.workspace = request.Workspace
	return a.CommittingAgent.RunTurn(ctx, request, update)
}

func runNativeReplacementResumesProjectGate(t *testing.T, factories scenariotest.Constructors) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		repair bool
	}{
		{name: "gate passes"},
		{name: "gate needs repair", repair: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			runNativeReplacementProjectGate(t, factories, test.repair)
		})
	}
}

func runNativeReplacementProjectGate(t *testing.T, factories scenariotest.Constructors, repair bool) {
	t.Helper()
	var clockMu sync.Mutex
	now := time.Now().UTC()
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}
	h := scenariotest.NewNativeChangeHubConfigured(t, "In Review", []tracker.NativeState{
		{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress"}},
		{Name: "In Progress", Dispatchable: true, Transitions: []string{"In Review", "Done", "Todo"}},
		{Name: "In Review", Transitions: []string{"In Progress", "Done"}},
		{Name: "Done", Terminal: true},
	}, true, false, hubserver.Config{
		InitialAdminToken: []byte(scenariotest.NativeChangeAdminToken),
		Conversation:      &hubserver.ConversationConfig{Enabled: true},
		Clock:             clock,
	}, factories)
	next := h.Descriptor
	next.Gates.Validator = true
	next = next.WithID()
	if _, err := h.Admin.ApproveProjectPolicy(t.Context(), policy.Change{ExpectedID: h.Descriptor.ID, Policy: next}); err != nil {
		t.Fatal(err)
	}
	h.Descriptor = next
	issue := h.CreateInProgress(t, "Resume source at the first missing gate")
	candidate := h.Claim(t, issue.ID)
	owner := h.Scheduler.RunExecution(issue.ID).(*scenariotest.OwnedExecution)
	oldLease := owner.Recovery().Lease
	if err := owner.Start(t.Context(), tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "test"}); err != nil {
		t.Fatal(err)
	}
	origin := scenariotest.NativeChangeSourceRepo(t)
	remote := filepath.Join(t.TempDir(), "origin.git")
	scenariotest.NativeChangeGit(t, origin, "init", "--bare", "-b", "main", remote)
	h.ConfigureCloneURL(remote)
	scenariotest.NativeChangeGit(t, origin, "remote", "add", "origin", remote)
	testenv.UseGitHubFixtureRemote(t, origin, remote, scenariotest.NativeChangeRepository)
	scenariotest.NativeChangeGit(t, origin, "push", "-u", "origin", "main")
	first, err := workspace.NewLocalGit(workspace.LocalGitOptions{Root: filepath.Join(t.TempDir(), "first"), SourceRoot: origin, AutoBranch: true})
	if err != nil {
		t.Fatal(err)
	}
	workspaceIssue := workspace.Issue{ProjectID: "local", ID: issue.ID, Identifier: issue.Identifier, BranchName: candidate.BranchName}
	info, err := first.Create(t.Context(), workspaceIssue)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(info.Path, "CHANGE.md"), []byte("recorded implementation\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	scenariotest.NativeChangeGit(t, info.Path, "add", "CHANGE.md")
	scenariotest.NativeChangeGit(t, info.Path, "commit", "-m", "Record implementation")
	workspaceIssue.PublicationRepository = remote
	branch, head, tree, err := first.PushItemPhase(t.Context(), info, workspaceIssue, owner.VerifyPhaseAuthority)
	if err != nil {
		t.Fatal(err)
	}
	state, err := first.RecoveryState(t.Context(), info, workspaceIssue)
	if err != nil {
		t.Fatal(err)
	}
	source := tracker.NativeCheckpoint{Resume: "fresh_checkout", Availability: "available", Storage: "local_only", WorktreeState: "clean", ExternalEffect: "none", EffectState: "none", HeadSHA: head, WorkspaceDigest: state.WorkspaceFingerprint}
	body := "Recorded implementation\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"
	if err := owner.RecordStep(t.Context(), tracker.NativeStepReceipt{Step: "agent_turn", CompletedAt: time.Now(), CompletionBody: body, Source: source}); err != nil {
		t.Fatal(err)
	}
	if err := owner.RecordPhaseReceipt(t.Context(), "implement", branch, head, tree, ""); err != nil {
		t.Fatal(err)
	}
	if err := owner.Finish(t.Context(), "failed"); err != nil {
		t.Fatal(err)
	}
	if err := h.Scheduler.ReleaseClaim(t.Context(), issue.ID, "failed"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Native.ValidateLease(t.Context(), oldLease); err == nil {
		t.Fatal("original owner still holds the lease")
	}
	advance(15 * time.Second)
	candidate = h.Claim(t, issue.ID)
	stopHeartbeat := h.StartLeaseHeartbeat(t, issue.ID)
	defer stopHeartbeat()
	execution := h.Scheduler.RunExecution(issue.ID).(*scenariotest.OwnedExecution)
	if lease := execution.Recovery().Lease; lease.ID == oldLease.ID || lease.FencingToken <= oldLease.FencingToken {
		t.Fatalf("replacement did not obtain a new fence: %+v", lease)
	}
	checkout := filepath.Join(t.TempDir(), "replacement")
	scenariotest.NativeChangeGit(t, origin, "clone", "--", remote, checkout)
	testenv.UseGitHubFixtureRemote(t, checkout, remote, scenariotest.NativeChangeRepository)
	backend, err := workspace.NewLocalGit(workspace.LocalGitOptions{Root: filepath.Join(t.TempDir(), "second"), SourceRoot: checkout, AutoBranch: true})
	if err != nil {
		t.Fatal(err)
	}
	gateRuns := filepath.Join(t.TempDir(), "gate-runs")
	command := "test -f CHANGE.md && printf '%s\\n' gate >> '" + strings.ReplaceAll(gateRuns, "'", "'\\''") + "'"
	if repair {
		command += " && { test -f REPAIR.md || { printf '%s\\n' 'gate repair required'; exit 1; }; }"
	}
	continuation, err := execution.PhaseReceipts(t.Context(), command)
	if err != nil || continuation == nil || continuation.NextPhase != "acceptance" || continuation.LastPushed == nil || continuation.LastPushed.HeadSHA != head {
		t.Fatalf("replacement lost the phase pointer: %+v %v", continuation, err)
	}
	provider := &phaseRecoveryAgent{head: head, gateRuns: gateRuns, repair: repair, CommittingAgent: scenariotest.CommittingAgent{Validator: "pass", Complete: true}}
	workflow := config.Workflow{Config: config.Config{Gate: gate.Config{Run: command, Validator: gate.ValidatorConfig{Enabled: true}}}, Prompt: "Complete the issue"}
	agent, err := runner.NewRunner(runner.Dependencies{ProcessSource: scenariotest.EmptyProcessSource, Store: api.NewRunnerSessions(h.Native), ProjectID: "local", Workflow: workflow, Workspace: backend, AgentBackend: provider})
	if err != nil {
		t.Fatal(err)
	}
	result, err := agent.Run(t.Context(), runner.RunRequest{Execution: execution, ProjectID: "local", Issue: candidate, Mode: runner.RunModeImplement})
	if err != nil || result.NativeChange == nil || !result.NativeChange.Reviewed || (result.NativeChange.HeadSHA == head) == repair || provider.workspace == "" || provider.workspace == info.Path {
		t.Fatalf("replacement failed to resume at the gate: %+v %v", result.NativeChange, err)
	}
	receipts, err := h.Native.ItemPhaseReceipts(t.Context(), tracker.NativeWorkItemID(issue.ID))
	if err != nil {
		t.Fatal(err)
	}
	var implementation, projectGate int
	for _, receipt := range receipts {
		switch receipt.Phase {
		case "implement":
			implementation++
		case "project_gate":
			projectGate++
		}
	}
	wantImplementation := 1
	if repair {
		wantImplementation++
	}
	if implementation != wantImplementation || projectGate != 1 || provider.writeTurns != wantImplementation-1 {
		t.Fatalf("replacement repeated a completed phase: implementation=%d project_gate=%d writable_turns=%d", implementation, projectGate, provider.writeTurns)
	}
}
