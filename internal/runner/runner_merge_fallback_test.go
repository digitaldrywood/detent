package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/forgeavailability"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestRunnerMergeModeCleanPrecheckSkipsAgent(t *testing.T) {
	t.Parallel()

	workspacePath := t.TempDir()
	workspaceBackend := &fakeMergeWorkspaceBackend{
		fakeWorkspaceBackend: fakeWorkspaceBackend{
			info: workspace.Info{
				Path:   workspacePath,
				Key:    "digitaldrywood_detent_860",
				Branch: "detent/digitaldrywood_detent_860",
			},
		},
		prepareResult: workspace.MergePrepareResult{Status: workspace.MergePrepareStatusClean, HeadChanged: true},
	}
	codexClient := &fakeCodexClient{}
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow:     config.Workflow{Config: config.Config{}},
		Workspace:    workspaceBackend,
		AgentBackend: codexClient,
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	result, err := runner.Run(context.Background(), RunRequest{
		Issue: connector.Issue{
			ID:         "issue-860",
			Identifier: "digitaldrywood/detent#860",
			BranchName: "detent/digitaldrywood_detent_860",
			PullRequest: &connector.PullRequest{
				BaseRef: " dev ", HeadSHA: "pr-head",
			},
		},
		Mode: RunModeMerge,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.FinalState != FinalStateCompleted {
		t.Fatalf("FinalState = %q, want completed", result.FinalState)
	}
	if !result.PullRequestHeadPushed {
		t.Fatal("PullRequestHeadPushed = false, want true")
	}
	if !workspaceBackend.prepareCalled {
		t.Fatal("PrepareMerge() was not called")
	}
	if workspaceBackend.prepareOptions.TargetBranch != "dev" {
		t.Fatalf("PrepareMerge() TargetBranch = %q, want dev", workspaceBackend.prepareOptions.TargetBranch)
	}
	if workspaceBackend.prepareOptions.ExpectedRemoteHead != "pr-head" || workspaceBackend.prepareOptions.ValidationCommand != "make check" {
		t.Fatalf("PrepareMerge() verification options = %#v, want PR head and configured gate", workspaceBackend.prepareOptions)
	}
	if !workspaceBackend.afterRun {
		t.Fatal("AfterRun() was not called")
	}
	if codexClient.request.Prompt != "" {
		t.Fatalf("agent prompt = %q, want no agent dispatch", codexClient.request.Prompt)
	}
}

func TestMergeFastPathCheckedHead(t *testing.T) {
	t.Parallel()

	base := connector.PullRequest{
		State:          "open",
		MergeableState: "clean",
		CIStatus:       "success",
		HeadSHA:        "checked-head",
	}
	tests := []struct {
		name   string
		mutate func(*connector.PullRequest)
		want   bool
	}{
		{name: "current green head", want: true},
		{name: "normalized current head", mutate: func(pr *connector.PullRequest) { pr.MergeableState = " CLEAN " }, want: true},
		{name: "behind green head requires integration", mutate: func(pr *connector.PullRequest) { pr.MergeableState = "behind" }},
		{name: "required failure despite aggregate green", mutate: func(pr *connector.PullRequest) {
			pr.RequiredCheckFailures = []connector.PullRequestCheck{{Name: "Test", Conclusion: "failure"}}
		}},
		{name: "native queue entry", mutate: func(pr *connector.PullRequest) {
			pr.MergeQueueEntry = &connector.PullRequestMergeQueueEntry{ID: "queue"}
		}},
		{name: "degraded hydration", mutate: func(pr *connector.PullRequest) { pr.HydrationDegradedReason = "unavailable" }},
		{name: "conflict", mutate: func(pr *connector.PullRequest) { pr.MergeableState = "dirty" }},
		{name: "strict base policy", mutate: func(pr *connector.PullRequest) { pr.BaseBranchStrict = true }},
		{name: "pending checks", mutate: func(pr *connector.PullRequest) { pr.CIStatus = "pending" }},
		{name: "draft", mutate: func(pr *connector.PullRequest) { pr.Draft = true }},
		{name: "closed", mutate: func(pr *connector.PullRequest) { pr.State = "closed" }},
		{name: "missing head sha", mutate: func(pr *connector.PullRequest) { pr.HeadSHA = "" }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pullRequest := base
			if tt.mutate != nil {
				tt.mutate(&pullRequest)
			}
			if got := mergeFastPathCheckedHead(connector.Issue{PullRequest: &pullRequest}); got != tt.want {
				t.Fatalf("mergeFastPathCheckedHead() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestRunnerMergeBaseSyncSelection(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		mergeable     string
		ciStatus      string
		strict        bool
		requiredError bool
		refreshHead   string
		wantSync      bool
	}{
		{name: "clean green non-strict head", mergeable: "clean", ciStatus: "success"},
		{name: "strict base", mergeable: "clean", ciStatus: "success", strict: true, wantSync: true},
		{name: "behind base", mergeable: "behind", ciStatus: "success", wantSync: true},
		{name: "conflicting base", mergeable: "dirty", ciStatus: "success", wantSync: true},
		{name: "checks pending", mergeable: "clean", ciStatus: "pending", wantSync: true},
		{name: "required check failed", mergeable: "clean", ciStatus: "success", requiredError: true, wantSync: true},
		{name: "merge API rejected base", mergeable: "clean", ciStatus: "success", refreshHead: "checked-head", wantSync: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			backend := &fakeMergeWorkspaceBackend{prepareResult: workspace.MergePrepareResult{Status: workspace.MergePrepareStatusClean}}
			runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: config.Workflow{Config: config.Config{}}, Workspace: backend, AgentBackend: &fakeCodexClient{}})
			if err != nil {
				t.Fatal(err)
			}
			pr := &connector.PullRequest{State: "open", MergeableState: tt.mergeable, CIStatus: tt.ciStatus, HeadSHA: "checked-head", BaseRef: "main", BaseBranchStrict: tt.strict}
			if tt.requiredError {
				pr.RequiredCheckFailures = []connector.PullRequestCheck{{Name: "Verify", Conclusion: "failure"}}
			}
			result, err := runner.Run(t.Context(), RunRequest{Issue: connector.Issue{ID: "issue", Identifier: "example/repo#1", PullRequest: pr}, Mode: RunModeMerge, MergeRefreshHeadSHA: tt.refreshHead})
			if err != nil {
				t.Fatal(err)
			}
			if backend.prepareCalled != tt.wantSync {
				t.Fatalf("PrepareMerge called = %t, want %t", backend.prepareCalled, tt.wantSync)
			}
			if tt.wantSync && result.Output != RunOutputMergeFastPathClean || !tt.wantSync && result.Output != RunOutputMergeFastPathCheckedHead {
				t.Fatalf("result output = %q, want sync=%t", result.Output, tt.wantSync)
			}
		})
	}
}

func TestRunnerMergeCurrentHeadSkipsWorkspace(t *testing.T) {
	t.Parallel()

	workspaceBackend := &fakeMergeWorkspaceBackend{}
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow:     config.Workflow{Config: config.Config{}},
		Workspace:    workspaceBackend,
		AgentBackend: &fakeCodexClient{},
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	result, err := runner.Run(t.Context(), RunRequest{
		Issue: connector.Issue{
			ID:         "issue-checked-head",
			Identifier: "digitaldrywood/detent#1534",
			BranchName: "detent/checked-head",
			PullRequest: &connector.PullRequest{
				State:          "open",
				MergeableState: "clean",
				CIStatus:       "success",
				HeadSHA:        "checked-head",
			},
		},
		Mode: RunModeMerge,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.FinalState != FinalStateCompleted || result.Output != RunOutputMergeFastPathCheckedHead {
		t.Fatalf("Run() result = %#v, want checked-head completion", result)
	}
	if workspaceBackend.created || workspaceBackend.beforeRun || workspaceBackend.afterRun ||
		workspaceBackend.prepareCalled {
		t.Fatalf("workspace calls = %#v, want none", workspaceBackend)
	}
}

func TestRunnerPublishesWorkspaceCreateStartedBeforeCreate(t *testing.T) {
	t.Parallel()

	createErr := errors.New("stop after workspace progress")
	workspaceBackend := &fakeWorkspaceBackend{createErr: createErr}
	now := time.Date(2026, 7, 30, 18, 0, 0, 0, time.UTC)
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow:     config.Workflow{Config: config.Config{}},
		Workspace:    workspaceBackend,
		AgentBackend: &fakeCodexClient{},
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	var update UsageUpdate
	_, err = runner.Run(t.Context(), RunRequest{
		Issue: connector.Issue{ID: "issue-bootstrap", Identifier: "digitaldrywood/detent#1534"},
		OnUsageUpdate: func(got UsageUpdate) error {
			if workspaceBackend.created {
				t.Fatal("workspace creation started before progress publication")
			}
			update = got
			return nil
		},
	})
	if !errors.Is(err, createErr) {
		t.Fatalf("Run() error = %v, want %v", err, createErr)
	}
	if !errors.Is(err, ErrWorkspacePreparation) {
		t.Fatalf("Run() error = %v, want ErrWorkspacePreparation", err)
	}
	if update.LastEvent != "workspace_create_started" || !update.LastEventAt.Equal(now) {
		t.Fatalf("workspace progress update = %#v, want start event at %v", update, now)
	}
	if len(update.RecentEvents) != 1 ||
		update.RecentEvents[0].Event != "workspace_create_started" ||
		update.RecentEvents[0].Message != "workspace creation started" {
		t.Fatalf("workspace progress events = %#v, want one creation event", update.RecentEvents)
	}
}

func TestRunnerWorkspaceTimeoutIsNotForgeUnavailable(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		failure string
	}{
		{"after_create database", "after_create: workspace db: postgresql://127.0.0.1:5432: timeout: context deadline exceeded"},
		{"workspace fetch", "git fetch https://github.com/acme/repo: context deadline exceeded"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			failure := errors.New(tt.failure)
			runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: config.Workflow{}, Workspace: &fakeWorkspaceBackend{createErr: failure}, AgentBackend: &fakeCodexClient{}})
			if err != nil {
				t.Fatal(err)
			}
			_, err = runner.Run(t.Context(), RunRequest{Issue: connector.Issue{ID: "issue-workspace", Identifier: "acme/repo#1"}})
			if !errors.Is(err, ErrWorkspacePreparation) || !errors.Is(err, failure) {
				t.Fatalf("workspace error = %v", err)
			}
			if _, ok := forgeavailability.As(err); ok {
				t.Fatalf("workspace error entered forge availability: %v", err)
			}
		})
	}
}

func TestRemoteWriteTimeoutStillClassifiesForgeUnavailable(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"git push", "gh pr create"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			err := classifyForgeOperationError(errors.New("https://github.com/acme/repo: context deadline exceeded"), operation, "github.com")
			availability, ok := forgeavailability.As(err)
			if !ok || availability.Class != forgeavailability.ClassTimeout || availability.Scope.Host != "github.com" {
				t.Fatalf("%s error = %v, want github.com forge timeout", operation, err)
			}
		})
	}
}

func TestRunnerClassifiesWorkspaceBranchHold(t *testing.T) {
	t.Parallel()

	workspaceBackend := &fakeWorkspaceBackend{createErr: &workspace.BranchHeldError{
		Branch: "detent/issue-1965",
		Path:   "/review/PR-1917",
	}}
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow:     config.Workflow{Config: config.Config{}},
		Workspace:    workspaceBackend,
		AgentBackend: &fakeCodexClient{},
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	prNumber := 1917
	_, err = runner.Run(t.Context(), RunRequest{Issue: connector.Issue{
		ID:         "issue-held",
		Identifier: "digitaldrywood/pyroapex#1838",
		BranchName: "detent/issue-1965",
		PRNumber:   &prNumber,
	}})
	if err == nil {
		t.Fatal("Run() succeeded, want WorkspaceBranchHeldError")
	}
	var heldErr *WorkspaceBranchHeldError
	if !errors.As(err, &heldErr) {
		t.Fatalf("Run() error = %v, want WorkspaceBranchHeldError", err)
	}
	if errors.Is(err, ErrWorkspacePreparation) {
		t.Fatalf("Run() error = %v, must be distinct from ErrWorkspacePreparation", err)
	}
	if heldErr.Branch != "detent/issue-1965" || heldErr.WorktreePath != "/review/PR-1917" || heldErr.PRNumber != prNumber {
		t.Fatalf("WorkspaceBranchHeldError = %#v", heldErr)
	}
	want := "branch held by worktree at \"/review/PR-1917\" (PR #1917 checkout) — will resume when released"
	if err.Error() != want {
		t.Fatalf("Run() error = %q, want %q", err, want)
	}
}

func TestRunnerClassifiesChangeSourceRefusal(t *testing.T) {
	t.Parallel()
	refusal := &workspace.LandRefusal{Kind: workspace.LandRefusalHeadMoved, Reason: "the existing clean worktree differs from the recorded source base and head"}
	transient := errors.New("Hub change read unavailable")
	for _, test := range []struct {
		name         string
		source       bool
		state        string
		published    bool
		recoverError error
		wantRecovery bool
	}{
		{name: "code attempt with retained source requires recovery", source: true, wantRecovery: true},
		{name: "refusal without retained source stays workspace preparation"},
		{name: "superseded transferred version requires recovery", source: true, recoverError: fmt.Errorf("%w (Change %q, selected version %q, current version %q)", ErrChangeSourceVersionSuperseded, "change_example", "version_selected", "version_current"), wantRecovery: true},
		{name: "transient change read retries source recovery", source: true, recoverError: transient, wantRecovery: true},
		{name: "Rework with unavailable published source fails before provider", state: "Rework", published: true, recoverError: transient, wantRecovery: true},
		{name: "code claim with published source restores before provider", published: true, wantRecovery: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			execution := &reworkReviewExecution{}
			execution.Err = test.recoverError
			if test.source {
				execution.recovery.SourceVersionID = "version_1"
				execution.Source = workspace.ChangeSource{Version: tracker.ChangeVersion{ID: "version_1", ChangeID: "change_1"}}
			}
			if test.published {
				execution.recovery.Change = &tracker.NativeChangeReference{ChangeID: "change_1", VersionID: "version_1", HeadSHA: "published-head"}
				execution.Source = workspace.ChangeSource{Version: tracker.ChangeVersion{ID: "version_1", ChangeID: "change_1"}}
			}
			agent := &fakeCodexClient{}
			runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: config.Workflow{Config: config.Config{Tracker: config.Tracker{Kind: config.TrackerHubNative}}}, Workspace: &fakeWorkspaceBackend{createErr: refusal}, AgentBackend: agent})
			if err != nil {
				t.Fatal(err)
			}
			state := cmp.Or(test.state, "In Progress")
			supervisor, err := NewSupervisor(runner, SupervisorConfig{FailureRetryBaseDelay: 10 * time.Second, MaxRetryBackoff: 25 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			request := RunRequest{Execution: execution, Issue: connector.Issue{ID: "native", Identifier: "example-org/example-project#1", State: state}}
			completion := supervisor.Run(t.Context(), request)
			err = completion.Err
			cause := error(refusal)
			if test.recoverError != nil {
				cause = test.recoverError
			}
			if !errors.Is(err, cause) || errors.Is(err, ErrNativeRecoveryRequired) != test.wantRecovery || errors.Is(err, ErrWorkspacePreparation) == (test.wantRecovery || test.recoverError != nil) {
				t.Fatalf("source refusal error = %v", err)
			}
			if agent.calls != 0 {
				t.Fatalf("provider started %d turns before source recovery", agent.calls)
			}
			if test.wantRecovery && (execution.failure == nil || execution.failure.ErrorClass != "source_recovery" || execution.failure.Attribution != "instance" || execution.failure.Stage != "workspace_preparation") {
				t.Fatalf("terminal failure = %#v, want instance source_recovery before provider", execution.failure)
			}
			if test.wantRecovery && (!completion.Retryable || completion.RetryAttempt != 1 || completion.RetryDelay != 10*time.Second) {
				t.Fatalf("source refusal bypassed failure retry owner: retryable=%t attempt=%d delay=%s error=%v", completion.Retryable, completion.RetryAttempt, completion.RetryDelay, completion.Err)
			}
			if errors.Is(test.recoverError, ErrChangeSourceVersionSuperseded) {
				if !strings.Contains(execution.failure.Error, test.recoverError.Error()) {
					t.Fatalf("completion lost source selection identities: %s", execution.failure.Error)
				}
				for i, delay := range []time.Duration{20 * time.Second, 25 * time.Second, 25 * time.Second} {
					request.Attempt = completion.RetryAttempt
					completion = supervisor.Run(t.Context(), request)
					if !errors.Is(completion.Err, ErrChangeSourceVersionSuperseded) || !completion.Retryable || completion.RetryAttempt != i+2 || completion.RetryDelay != delay || agent.calls != 0 {
						t.Fatalf("repeated refusal: retryable=%t attempt=%d delay=%s error=%v provider calls=%d", completion.Retryable, completion.RetryAttempt, completion.RetryDelay, completion.Err, agent.calls)
					}
				}
			}
		})
	}
}

func TestRunnerMergeModeConflictUsesFocusedPrompt(t *testing.T) {
	t.Parallel()

	workspacePath := t.TempDir()
	workspaceBackend := &fakeMergeWorkspaceBackend{
		fakeWorkspaceBackend: fakeWorkspaceBackend{
			info: workspace.Info{
				Path:   workspacePath,
				Key:    "digitaldrywood_detent_860",
				Branch: "detent/digitaldrywood_detent_860",
			},
		},
		prepareResult: workspace.MergePrepareResult{
			Status:               workspace.MergePrepareStatusConflict,
			Message:              "CONFLICT (content): Merge conflict in README.md",
			TargetCommitSubjects: []string{"fix: preserve the target feature"},
		},
	}
	codexClient := &fakeCodexClient{
		result: AgentTurnResult{ThreadID: "thread-merge", TurnID: "turn-1"},
	}
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow: config.Workflow{
			Config: config.Config{Agent: config.Agent{MaxSessionDurationMS: 20 * 60 * 1000}},
			Prompt: "Full implement workflow playbook for {{ issue.identifier }}",
		},
		Workspace:    workspaceBackend,
		AgentBackend: codexClient,
		lookupEnv: func(name string) string {
			if name == "GIT_CONFIG_PARAMETERS" {
				return "'merge.renames'='false'"
			}
			return os.Getenv(name)
		},
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	_, err = runner.Run(context.Background(), RunRequest{
		Issue: connector.Issue{
			ID:          "issue-860",
			Identifier:  "digitaldrywood/detent#860",
			Title:       "Deterministic merge fast-path",
			Description: "Acceptance: keep both behaviors.",
			BranchName:  "detent/digitaldrywood_detent_860",
			PullRequest: &connector.PullRequest{
				URL: "https://github.com/digitaldrywood/detent/pull/900",
			},
		},
		Mode: RunModeMerge,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	if got := codexClient.request.Environment.Variables["GIT_CONFIG_PARAMETERS"]; got != "'merge.renames'='false' 'merge.conflictStyle'='zdiff3'" {
		t.Fatalf("merge conflict style override = %q", got)
	}
	styleCommand := exec.CommandContext(t.Context(), "git", "config", "--get", "merge.conflictStyle")
	styleCommand.Dir = workspacePath
	procgroup.SetEnvironment(styleCommand, codexClient.request.Environment)
	style, styleErr := styleCommand.CombinedOutput()
	if styleErr != nil || strings.TrimSpace(string(style)) != "zdiff3" {
		t.Fatalf("Git conflict style = %q, %v", style, styleErr)
	}
	prompt := codexClient.request.Prompt
	for _, want := range []string{
		"merge-worker fallback",
		"Acceptance: keep both behaviors.",
		"fix: preserve the target feature",
		"Deterministic merge pre-check status: conflict",
		"CONFLICT (content): Merge conflict in README.md",
		"Do not perform general code review",
		"do not run the local gate, push, watch CI, or wait for checks",
		"DETENT_MERGE_FALLBACK: resolved",
		"DETENT_MERGE_FALLBACK: rework",
		"https://github.com/digitaldrywood/detent/pull/900",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "Full implement workflow playbook") {
		t.Fatalf("prompt included full workflow playbook:\n%s", prompt)
	}
	if codexClient.request.MaxDuration != 20*time.Minute {
		t.Fatalf("merge fallback MaxDuration = %s, want 20m", codexClient.request.MaxDuration)
	}
	if !strings.HasSuffix(prompt, "Otherwise end with `DETENT_MERGE_FALLBACK: rework`.") {
		t.Fatalf("prompt does not end with merge-fallback enforcement:\n%s", prompt)
	}
}

func TestRunnerMergeFallbackOutcomes(t *testing.T) {
	t.Parallel()

	findings := make([]string, 60)
	for i := range findings {
		findings[i] = fmt.Sprintf("missing declaration %02d", i+1)
	}

	tests := []struct {
		name             string
		agentOutput      string
		verification     workspace.MergePrepareResult
		verificationErr  error
		wantOutput       string
		wantFinding      string
		unwantedFinding  string
		wantSummary      string
		wantFindingCount int
		wantError        string
		wantPrepareCalls int
		wantHeadPushed   bool
	}{
		{
			name:         "findings at the limit",
			agentOutput:  "DETENT_MERGE_FALLBACK: resolved",
			verification: workspace.MergePrepareResult{Status: workspace.MergePrepareStatusConflict, Findings: findings[:50]},
			wantOutput:   RunOutputMergeFallbackRework, wantPrepareCalls: 2,
			wantFinding: "missing declaration 50", unwantedFinding: "more findings", wantFindingCount: 50,
		},
		{
			name:         "excess findings are summarized",
			agentOutput:  "DETENT_MERGE_FALLBACK: resolved",
			verification: workspace.MergePrepareResult{Status: workspace.MergePrepareStatusConflict, Findings: findings},
			wantOutput:   RunOutputMergeFallbackRework, wantPrepareCalls: 2,
			wantFinding: "missing declaration 50", unwantedFinding: "missing declaration 51", wantSummary: "10 more findings", wantFindingCount: 50,
		},
		{
			name:         "missing declaration goes to rework with findings",
			agentOutput:  "DETENT_MERGE_FALLBACK: resolved",
			verification: workspace.MergePrepareResult{Status: workspace.MergePrepareStatusConflict, Message: "merge resolution removes unexplained Go declarations", Findings: []string{"example.go: Widget.Save"}},
			wantOutput:   RunOutputMergeFallbackRework, wantPrepareCalls: 2, wantFinding: "example.go: Widget.Save",
		},
		{
			name:             "resolved conflict is deterministically reverified",
			agentOutput:      "Resolved the README conflict and passed make check.\nDETENT_MERGE_FALLBACK: resolved",
			verification:     workspace.MergePrepareResult{Status: workspace.MergePrepareStatusClean, HeadChanged: true, HeadSHA: "validated-head"},
			wantOutput:       RunOutputMergeFallbackResolved,
			wantPrepareCalls: 2,
			wantHeadPushed:   true,
		},
		{
			name:             "clean claim without verified head exits to rework",
			agentOutput:      "DETENT_MERGE_FALLBACK: resolved",
			verification:     workspace.MergePrepareResult{Status: workspace.MergePrepareStatusClean},
			wantOutput:       RunOutputMergeFallbackRework,
			wantPrepareCalls: 2,
		},
		{
			name:             "gate failure fails resolved attempt",
			agentOutput:      "DETENT_MERGE_FALLBACK: resolved",
			verificationErr:  errors.New("merge-fallback verification gate failed: exit status 1"),
			wantOutput:       RunOutputMergeFallbackResolved,
			wantError:        "merge-fallback verification gate failed",
			wantPrepareCalls: 2,
		},
		{
			name:             "push failure fails resolved attempt",
			agentOutput:      "DETENT_MERGE_FALLBACK: resolved",
			verificationErr:  errors.New("push validated merge resolution: rejected"),
			wantOutput:       RunOutputMergeFallbackResolved,
			wantError:        "push validated merge resolution",
			wantPrepareCalls: 2,
		},
		{
			name:             "review finding exits to rework without investigation",
			agentOutput:      "Found an unrelated authorization defect; no investigation performed.\nDETENT_MERGE_FALLBACK: rework",
			wantOutput:       RunOutputMergeFallbackRework,
			wantPrepareCalls: 1,
		},
		{
			name:             "missing structured outcome exits to rework",
			agentOutput:      "I completed another review pass.",
			wantOutput:       RunOutputMergeFallbackRework,
			wantPrepareCalls: 1,
		},
		{
			name:             "ambiguous structured outcome exits to rework",
			agentOutput:      "DETENT_MERGE_FALLBACK: rework\nDETENT_MERGE_FALLBACK: resolved",
			wantOutput:       RunOutputMergeFallbackRework,
			wantPrepareCalls: 1,
		},
		{
			name:             "still-conflicted branch exits to rework",
			agentOutput:      "Resolved the conflict.\nDETENT_MERGE_FALLBACK: resolved",
			verification:     workspace.MergePrepareResult{Status: workspace.MergePrepareStatusConflict, Message: "README.md still conflicts"},
			wantOutput:       RunOutputMergeFallbackRework,
			wantPrepareCalls: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			workspaceBackend := &fakeMergeWorkspaceBackend{
				fakeWorkspaceBackend: fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Branch: "detent/fallback"}},
				prepareResults: []workspace.MergePrepareResult{
					{Status: workspace.MergePrepareStatusConflict, Message: "README.md conflicts"},
					tt.verification,
				},
			}
			if tt.verificationErr != nil {
				workspaceBackend.prepareFunc = func(_ context.Context, call int) (workspace.MergePrepareResult, error) {
					if call == 0 {
						return workspace.MergePrepareResult{Status: workspace.MergePrepareStatusConflict}, nil
					}
					return workspace.MergePrepareResult{}, tt.verificationErr
				}
			}
			agentBackend := &fakeCodexClient{updates: []AgentUpdate{{Type: AgentUpdateMessageDelta, Delta: tt.agentOutput}}}
			runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
				Workflow:     config.Workflow{Config: config.Config{Agent: config.Agent{MaxSessionDurationMS: 20 * 60 * 1000}}},
				Workspace:    workspaceBackend,
				AgentBackend: agentBackend,
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}

			result, err := runner.Run(t.Context(), RunRequest{
				Issue: connector.Issue{
					ID:         "issue-fallback",
					Identifier: "digitaldrywood/detent#1809",
					BranchName: "detent/fallback",
					PullRequest: &connector.PullRequest{
						State:   "open",
						BaseRef: "main",
					},
				},
				Mode: RunModeMerge,
			})
			if tt.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) || result.FinalState != FinalStateFailed {
					t.Fatalf("Run() = %#v, %v; want failed attempt containing %q", result, err, tt.wantError)
				}
			} else if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if result.Output != tt.wantOutput {
				t.Fatalf("Run().Output = %q, want %q", result.Output, tt.wantOutput)
			}
			if !strings.HasPrefix(result.MergeFallbackFindings, tt.agentOutput) {
				t.Fatalf("MergeFallbackFindings = %q, want agent output", result.MergeFallbackFindings)
			}
			if tt.wantFinding != "" && !strings.Contains(result.MergeFallbackFindings, tt.wantFinding) {
				t.Fatalf("missing finding: %q", result.MergeFallbackFindings)
			}
			if tt.unwantedFinding != "" && strings.Contains(result.MergeFallbackFindings, tt.unwantedFinding) {
				t.Fatalf("unexpected finding: %q", result.MergeFallbackFindings)
			}
			if tt.wantSummary != "" && !strings.Contains(result.MergeFallbackFindings, tt.wantSummary) {
				t.Fatalf("missing findings summary: %q", result.MergeFallbackFindings)
			}
			if tt.wantFindingCount > 0 && strings.Count(result.MergeFallbackFindings, "missing declaration ") != tt.wantFindingCount {
				t.Fatalf("findings = %q, want %d declarations", result.MergeFallbackFindings, tt.wantFindingCount)
			}
			if workspaceBackend.prepareCalls != tt.wantPrepareCalls {
				t.Fatalf("PrepareMerge() calls = %d, want %d", workspaceBackend.prepareCalls, tt.wantPrepareCalls)
			}
			if result.PullRequestHeadPushed != tt.wantHeadPushed {
				t.Fatalf("PullRequestHeadPushed = %t, want %t", result.PullRequestHeadPushed, tt.wantHeadPushed)
			}
			if tt.wantPrepareCalls == 2 && (!workspaceBackend.prepareOptions.VerifyResolution || workspaceBackend.prepareOptions.ValidationCommand != "make check") {
				t.Fatalf("verification options = %#v, want trusted resolution validation", workspaceBackend.prepareOptions)
			}
			if workspaceBackend.prepareOptions.TargetBranch != "main" {
				t.Fatalf("verification target branch = %q, want main", workspaceBackend.prepareOptions.TargetBranch)
			}
		})
	}
}

func TestRunnerClassifiesReportedCredentialBlocker(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		trackerKind string
		priorOutput string
		output      string
		wantError   bool
	}{
		{name: "credential blocker", output: "Blocked by missing GitHub authentication.\n\n`gh issue view` and `gh pr view` fail.", wantError: true},
		{name: "credential detail after generic blocker heading", output: "Blocked.\n\nGitHub authentication is unavailable, so `gh issue view` fails.", wantError: true},
		{name: "completed credential fix", output: "Fixed the path that previously reported Blocked by missing GitHub authentication."},
		{name: "earlier blocker followed by success", priorOutput: "Blocked by missing GitHub authentication.", output: "Configured the worker credential and completed the requested change."},
		{name: "native project skips pull request credential blocker", trackerKind: config.TrackerHubNative, output: "Blocked by missing GitHub authentication.\n\n`gh auth login` fails."},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			workspaceBackend := &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}}
			updates := make([]AgentUpdate, 0, 2)
			if tt.priorOutput != "" {
				updates = append(updates, AgentUpdate{
					Type:   AgentUpdateMessageDelta,
					ItemID: "prior-message",
					Delta:  tt.priorOutput,
				})
			}
			updates = append(updates, AgentUpdate{
				Type:   AgentUpdateMessageDelta,
				ItemID: "final-message",
				Delta:  tt.output,
			})
			agentBackend := &fakeCodexClient{updates: updates}
			cfg := config.Default()
			if tt.trackerKind != "" {
				cfg.Tracker.Kind = tt.trackerKind
			}
			runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
				Workflow:     config.Workflow{Config: cfg},
				Workspace:    workspaceBackend,
				AgentBackend: agentBackend,
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}

			result, runErr := runner.Run(t.Context(), RunRequest{Issue: connector.Issue{
				ID:         "issue-2020",
				Identifier: "digitaldrywood/detent#2020",
				State:      "Rework",
			}})
			if (runErr != nil) != tt.wantError {
				t.Fatalf("Run() error = %v, want error %t", runErr, tt.wantError)
			}
			if tt.wantError {
				if !IsDeliverableConfigurationError(runErr) {
					t.Fatalf("IsDeliverableConfigurationError(%v) = false, want true", runErr)
				}
				if result.FinalState != FinalStateFailed {
					t.Fatalf("FinalState = %q, want %q", result.FinalState, FinalStateFailed)
				}
			} else if result.FinalState != FinalStateCompleted {
				t.Fatalf("FinalState = %q, want %q", result.FinalState, FinalStateCompleted)
			}
		})
	}
}

func TestRunnerMergeFallbackModelPermit(t *testing.T) {
	t.Parallel()

	precheck := &MergePrecheck{
		Status:  string(workspace.MergePrepareStatusConflict),
		Message: "CONFLICT (content): Merge conflict in README.md",
	}
	tests := []struct {
		name          string
		savedPrecheck *MergePrecheck
		permit        ModelPermitAcquirer
		wantPermit    int
		wantPrepare   bool
		wantAgent     int
		wantDeferred  bool
	}{
		{
			name: "unavailable permit defers fresh precheck",
			permit: func(context.Context) error {
				return ErrModelPermitUnavailable
			},
			wantPermit:   1,
			wantPrepare:  true,
			wantDeferred: true,
		},
		{
			name: "available permit starts fallback",
			permit: func(context.Context) error {
				return nil
			},
			wantPermit:  1,
			wantPrepare: true,
			wantAgent:   1,
		},
		{
			name:          "prechecked retry starts fallback without repeating preparation",
			savedPrecheck: precheck,
			wantAgent:     1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			workspaceBackend := &fakeMergeWorkspaceBackend{
				fakeWorkspaceBackend: fakeWorkspaceBackend{
					info: workspace.Info{
						Path:   t.TempDir(),
						Key:    "digitaldrywood_detent_1659",
						Branch: "detent/provider-window-admission",
					},
				},
				prepareResult: workspace.MergePrepareResult{
					Status:  workspace.MergePrepareStatusConflict,
					Message: precheck.Message,
				},
			}
			agentBackend := &fakeCodexClient{}
			runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
				Workflow:     config.Workflow{Config: config.Config{}},
				Workspace:    workspaceBackend,
				AgentBackend: agentBackend,
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}
			permitCalls := 0
			var acquire ModelPermitAcquirer
			if tt.permit != nil {
				acquire = func(ctx context.Context) error {
					permitCalls++
					return tt.permit(ctx)
				}
			}

			result, runErr := runner.Run(t.Context(), RunRequest{
				Issue: connector.Issue{
					ID:         "issue-1659",
					Identifier: "digitaldrywood/detent#1659",
					BranchName: "detent/provider-window-admission",
				},
				Mode:               RunModeMerge,
				AcquireModelPermit: acquire,
				MergePrecheck:      tt.savedPrecheck,
			})
			if got := errors.Is(runErr, ErrModelPermitUnavailable); got != tt.wantDeferred {
				t.Fatalf("Run() error = %v, deferred=%t want %t", runErr, got, tt.wantDeferred)
			}
			if permitCalls != tt.wantPermit {
				t.Fatalf("model permit calls = %d, want %d", permitCalls, tt.wantPermit)
			}
			if workspaceBackend.prepareCalled != tt.wantPrepare {
				t.Fatalf("PrepareMerge() called = %t, want %t", workspaceBackend.prepareCalled, tt.wantPrepare)
			}
			if agentBackend.calls != tt.wantAgent {
				t.Fatalf("AgentBackend.RunTurn() calls = %d, want %d", agentBackend.calls, tt.wantAgent)
			}
			if tt.wantDeferred {
				if result.Output != RunOutputMergeFallbackDeferred || result.MergePrecheck == nil || result.MergePrecheck.Status != precheck.Status || result.MergePrecheck.Message != precheck.Message {
					t.Fatalf("Run() result = %#v, want deferred result with preserved precheck", result)
				}
			}
		})
	}
}

func TestRunnerRunDoesNotResumeMergeRole(t *testing.T) {
	t.Parallel()

	workspaceBackend := &fakeWorkspaceBackend{
		info: workspace.Info{Path: t.TempDir(), Key: "issue-903", Branch: "detent/issue-903"},
	}
	agentBackend := &fakeCodexClient{
		result: AgentTurnResult{ThreadID: "thread-merge", TurnID: "turn-merge", SessionID: "session-merge"},
	}
	sessionStore := &fakeSessionStore{
		sessionID: 903,
		resumeStates: map[string]store.AgentResumeState{
			RoleCode: {
				DetentSessionID:   100,
				ProviderThreadID:  "thread-code",
				ProviderSessionID: "session-code",
			},
		},
	}

	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow: config.Workflow{
			Config: config.Config{
				Agent: config.Agent{ExperimentalThreadResume: true},
				Agents: config.Agents{
					Backends: []config.AgentBackend{{
						ID:       "codex-code",
						Kind:     "codex",
						Protocol: "app-server",
						Command:  "codex app-server",
					}},
					Routes: []config.AgentRoute{{
						Name:    "default",
						Backend: "codex-code",
						Model:   "gpt-5-code",
						Default: true,
					}},
				},
			},
			Prompt: "work {{ issue.identifier }}",
		},
		Workspace:     workspaceBackend,
		AgentBackends: map[string]AgentBackend{"codex-code": agentBackend},
		Store:         sessionStore,
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	_, err = runner.Run(context.Background(), RunRequest{
		Issue: connector.Issue{
			ID:         "issue-903",
			Identifier: "digitaldrywood/detent#903",
			State:      "Merging",
		},
		Mode: RunModeMerge,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if sessionStore.resumeLookups != 0 {
		t.Fatalf("resume lookups = %d, want none for merge", sessionStore.resumeLookups)
	}
	if !agentResumeEmpty(agentBackend.request.Resume) {
		t.Fatalf("AgentTurnRequest.Resume = %#v, want no implement resume state for merge", agentBackend.request.Resume)
	}
	if sessionStore.started.AgentRole != RoleMerge {
		t.Fatalf("SessionStart.AgentRole = %q, want %q", sessionStore.started.AgentRole, RoleMerge)
	}
	if sessionStore.started.Model != "" || sessionStore.started.RequestedModel != "gpt-5-code" {
		t.Fatalf("SessionStart = %#v, want unresolved model and fallback code request", sessionStore.started)
	}
}

func TestRunnerMergeFastPathValidatesTheHeadForALocalStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		localStatus  string
		result       workspace.MergePrepareResult
		wantValidate bool
		wantHead     string
	}{
		{name: "local status configured", localStatus: "local-gate", result: workspace.MergePrepareResult{Status: workspace.MergePrepareStatusClean, HeadSHA: "validated-head", Validated: true}, wantValidate: true, wantHead: "validated-head"},
		{name: "no local status", result: workspace.MergePrepareResult{Status: workspace.MergePrepareStatusClean, HeadSHA: "rebased-head"}, wantValidate: false, wantHead: ""},
		{name: "clean but not validated", localStatus: "local-gate", result: workspace.MergePrepareResult{Status: workspace.MergePrepareStatusClean, HeadSHA: "rebased-head"}, wantValidate: true, wantHead: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			backend := &fakeMergeWorkspaceBackend{prepareResult: tt.result}
			cfg := config.Config{}
			cfg.Gate = gate.Config{Kind: gate.KindCommand, Run: "make check-fast", LocalStatus: tt.localStatus}
			runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: config.Workflow{Config: cfg}, Workspace: backend, AgentBackend: &fakeCodexClient{}})
			if err != nil {
				t.Fatal(err)
			}
			pr := &connector.PullRequest{State: "open", MergeableState: "behind", CIStatus: "success", HeadSHA: "published-head", BaseRef: "develop"}
			result, err := runner.Run(t.Context(), RunRequest{Issue: connector.Issue{ID: "issue", Identifier: "example/repo#1", PullRequest: pr}, Mode: RunModeMerge})
			if err != nil {
				t.Fatal(err)
			}
			if backend.prepareOptions.ValidateHead != tt.wantValidate || backend.prepareOptions.ValidationCommand != "make check-fast" {
				t.Fatalf("PrepareMerge options = %+v, want ValidateHead %v", backend.prepareOptions, tt.wantValidate)
			}
			if result.Output != RunOutputMergeFastPathClean || result.GateValidatedHead != tt.wantHead {
				t.Fatalf("result = output %q validated head %q, want %q", result.Output, result.GateValidatedHead, tt.wantHead)
			}
			if wantRun := map[bool]string{true: "make check-fast"}[tt.wantHead != ""]; result.GateValidatedRun != wantRun {
				t.Fatalf("GateValidatedRun = %q, want %q", result.GateValidatedRun, wantRun)
			}
		})
	}
}
