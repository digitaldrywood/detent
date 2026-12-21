package runner

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/budget"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/progresscheck"
	sessionmodel "github.com/digitaldrywood/detent/internal/runnersession/model"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
)

type nativeStageFailureExecution struct {
	readToolTestExecution
	mu            sync.Mutex
	stage         string
	err           error
	prepared      string
	onFailure     func()
	onValidator   func()
	observations  []tracker.NativeRuntimeObservation
	latestVerdict *progresscheck.RoundVerdict
}

func (e *nativeStageFailureExecution) LatestRoundVerdict(context.Context) (*progresscheck.RoundVerdict, error) {
	return e.latestVerdict, nil
}

func (e *nativeStageFailureExecution) RecordRoundVerdict(context.Context, progresscheck.RoundInput) error {
	return nil
}

func (e *nativeStageFailureExecution) ObserveRuntime(_ context.Context, observation tracker.NativeRuntimeObservation) error {
	e.mu.Lock()
	e.observations = append(e.observations, observation)
	e.mu.Unlock()
	return e.readToolTestExecution.ObserveRuntime(context.Background(), observation)
}

func (e *nativeStageFailureExecution) PrepareFinish(ctx context.Context, outcome, body string, failure *tracker.NativeTerminalFailure) error {
	e.prepared = outcome
	if failure != nil && e.onFailure != nil {
		e.onFailure()
	}
	return e.readToolTestExecution.PrepareFinish(ctx, outcome, body, failure)
}

func (e *nativeStageFailureExecution) SecurityAuditVersion(context.Context) (NativeValidation, error) {
	return NativeValidation{}, e.err
}

func (*nativeStageFailureExecution) RecordSecurityAudit(context.Context, tracker.SecurityAuditReview) error {
	return errors.New("no audit result is available")
}

func (e *nativeStageFailureExecution) ReviewVersion(context.Context) (NativeValidation, error) {
	if e.stage == "review" {
		return NativeValidation{}, e.err
	}
	return NativeValidation{}, nil
}

func (*nativeStageFailureExecution) PrepareReview(context.Context, tracker.NativeChangeReference) error {
	return nil
}

func (e *nativeStageFailureExecution) ValidatorVersion(context.Context) (NativeValidation, error) {
	if e.onValidator != nil {
		e.onValidator()
	}
	return NativeValidation{}, e.err
}

func (*nativeStageFailureExecution) RecordValidator(context.Context, gate.ValidatorResult) error {
	return errors.New("no validator result is available")
}

func TestNativeCompletionRetainsPostPublicationFailure(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"audit", "review", "validator"} {
		for _, failure := range []struct {
			name        string
			source      bool
			unavailable bool
			stop        bool
		}{
			{name: "stage"},
			{name: "source", source: true},
			{name: "unavailable", unavailable: true},
			{name: "source_unavailable", source: true, unavailable: true},
			{name: "stopped_source_unavailable", source: true, unavailable: true, stop: true},
		} {
			for _, deferred := range []bool{false, true} {
				name := stage + "/" + failure.name + "/immediate"
				if deferred {
					name = stage + "/" + failure.name + "/deferred"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					stageErr := errors.New("post-publication stage unavailable")
					if failure.source {
						stageErr = errors.Join(stageErr, ErrNativeRecoveryRequired)
					}
					if failure.unavailable {
						stageErr = connector.NewTrackerAvailabilityError(connector.TrackerAvailabilityScope{Connector: "hub", Operation: "native_source_publication"}, connector.TrackerAvailabilityClassTransport, stageErr)
					}
					ctx, cancel := context.WithCancelCause(t.Context())
					defer cancel(nil)
					execution := &nativeStageFailureExecution{stage: stage, err: stageErr}
					if failure.stop {
						execution.onFailure = func() { cancel(ErrOperatorStopped) }
					}
					agent := &fakeCodexClient{updates: []AgentUpdate{{Type: AgentUpdateMessageDelta, Delta: "Source is complete."}, {Type: AgentUpdateTurnCompleted, Status: "completed"}}}
					r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
						Workflow: config.Workflow{Config: config.Config{Gate: gate.Config{
							Run: "true", SecurityAudit: gate.SecurityAuditConfig{Enabled: stage == "audit"},
							AutomatedReview: gate.AutomatedReviewRequired, Validator: gate.ValidatorConfig{Enabled: true},
						}}},
						Workspace:    &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"}},
						AgentBackend: agent,
					})
					if err != nil {
						t.Fatal(err)
					}
					_, err = r.Run(ctx, RunRequest{Execution: execution, Issue: connector.Issue{ID: "native", Identifier: "native#1"}, Mode: RunModeImplement, DeferExecutionFinish: deferred})
					if !errors.Is(err, stageErr) {
						t.Fatalf("run error = %v, want stage failure", err)
					}
					want := "failed"
					if stage == "review" || failure.source || failure.stop {
						want = "interrupted"
					}
					if execution.prepared != want || execution.completionFailure == nil {
						t.Fatalf("prepared outcome = %q, terminal failure = %+v; want %q with stage evidence", execution.prepared, execution.completionFailure, want)
					}
					wantFinish := want
					if failure.stop {
						wantFinish = "interrupted"
					}
					if deferred || failure.source && failure.unavailable && !failure.stop {
						wantFinish = ""
					}
					if execution.finish != wantFinish {
						t.Fatalf("finished outcome = %q, deferred = %v", execution.finish, deferred)
					}
					if execution.finish == "" {
						if err := execution.Finish(t.Context(), "interrupted"); err != nil || execution.finish != "interrupted" {
							t.Fatalf("claim owner finish = %q, error=%v", execution.finish, err)
						}
					}
				})
			}
		}
	}
}

func TestNativeReviewContinuationValidatorRecoveryInterrupts(t *testing.T) {
	t.Parallel()
	stageErr := connector.NewTrackerAvailabilityError(
		connector.TrackerAvailabilityScope{Connector: "hub", Operation: "native_source_publication"},
		connector.TrackerAvailabilityClassTransport,
		errors.Join(ErrNativeRecoveryRequired, errors.New("source publication unavailable")),
	)
	var prepared []string
	var lastFailure *tracker.NativeTerminalFailure
	execution := &nativeStageFailureExecution{
		stage: "validator",
		err:   stageErr,
	}
	wrapped := &recordingPrepareExecution{
		nativeStageFailureExecution: execution,
		onPrepare: func(outcome string, failure *tracker.NativeTerminalFailure) {
			prepared = append(prepared, outcome)
			lastFailure = failure
		},
	}
	r, err := NewRunner(Dependencies{
		ProcessSource: emptyProcessSource,
		Workflow: config.Workflow{Config: config.Config{Gate: gate.Config{
			Validator: gate.ValidatorConfig{Enabled: true},
		}}},
		Workspace:    &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"}},
		AgentBackend: &fakeCodexClient{},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.Run(t.Context(), RunRequest{
		Execution:                wrapped,
		Issue:                    connector.Issue{ID: "native", Identifier: "native#1"},
		Mode:                     RunModeImplement,
		DeferExecutionFinish:     true,
		NativeReviewContinuation: &NativeReviewContinuation{Source: tracker.NativeChangeReference{ChangeID: "chg_1", VersionID: "ver_1", HeadSHA: "head_1"}, FinalMessage: "Source is complete."},
	})
	if !errors.Is(err, ErrNativeRecoveryRequired) {
		t.Fatalf("Run() error = %v, want ErrNativeRecoveryRequired", err)
	}
	if len(prepared) != 2 || prepared[0] != "succeeded" || prepared[1] != "interrupted" {
		t.Fatalf("PrepareFinish outcomes = %v, want [succeeded interrupted]", prepared)
	}
	if lastFailure == nil || !strings.Contains(lastFailure.Error, ErrNativeRecoveryRequired.Error()) {
		t.Fatalf("second PrepareFinish failure = %+v, want recovery cause", lastFailure)
	}
}

type recordingPrepareExecution struct {
	*nativeStageFailureExecution
	onPrepare func(string, *tracker.NativeTerminalFailure)
}

func (e *recordingPrepareExecution) PrepareFinish(ctx context.Context, outcome, body string, failure *tracker.NativeTerminalFailure) error {
	if e.onPrepare != nil {
		e.onPrepare(outcome, failure)
	}
	return e.nativeStageFailureExecution.PrepareFinish(ctx, outcome, body, failure)
}

type approvedInputTestBackend struct {
	calls       int
	firstPrompt string
}

func (b *approvedInputTestBackend) RunTurn(_ context.Context, req AgentTurnRequest, onUpdate AgentUpdateHandler) (AgentTurnResult, error) {
	b.calls++
	if b.firstPrompt == "" {
		b.firstPrompt = req.Prompt
	}
	if onUpdate != nil {
		if err := onUpdate(AgentUpdate{
			Type: AgentUpdateTokenUsage,
			Tokens: AgentTokenUsage{
				InputTokens:       321,
				CachedInputTokens: 300,
				OutputTokens:      45,
				TotalTokens:       366,
			},
		}); err != nil {
			return AgentTurnResult{}, err
		}
	}
	return AgentTurnResult{
		ThreadID:  "thread-approved",
		TurnID:    "turn-approved",
		SessionID: "session-approved",
	}, nil
}

func runApprovedInputGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := gitexec.Run(t.Context(), dir, args...)
	if err != nil {
		t.Fatalf("git %v failed: %v", args, err)
	}
	return out
}

func writeApprovedInputFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerRunApprovedInputsCleanVsConflictingAndMissing(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-git approved inputs integration test in -short mode")
	}
	t.Parallel()

	ctx := t.Context()
	originDir := filepath.Join(t.TempDir(), "origin.git")
	seedDir := filepath.Join(t.TempDir(), "seed")
	runApprovedInputGit(t, originDir, "init", "--bare", "-b", "main")
	runApprovedInputGit(t, seedDir, "init", "-b", "main")
	runApprovedInputGit(t, seedDir, "config", "user.email", "test@example.com")
	runApprovedInputGit(t, seedDir, "config", "user.name", "Test")

	writeApprovedInputFile(t, seedDir, "docs/knowledge.md", "Approved pinned knowledge.\n")
	writeApprovedInputFile(t, seedDir, "-team-skills/review.md", "---\nname: review\ndescription: Pinned skill\nwhen_to_use: Always\n---\nPinned skill.\n")
	writeApprovedInputFile(t, seedDir, ".detent/lessons.md", "- Approved lesson.\n")
	writeApprovedInputFile(t, seedDir, "config/pricing.yaml", "models:\n  gpt-5-codex:\n    usd_per_input_token: 0.002\n    usd_per_cached_input_token: 0.0002\n    usd_per_output_token: 0.02\n")
	detentYAML := "schema: 1\ntracker:\n  kind: hub_native\n  repository: example-org/example-project\nagent:\n  lessons:\n    enabled: true\n    path: .detent/lessons.md\n  knowledge:\n    enabled: true\n    sources:\n      - name: Team\n        path: docs/knowledge.md\n  skills:\n    enabled: true\n    path: -team-skills\nbudget:\n  pricing_path: config/pricing.yaml\n"
	writeApprovedInputFile(t, seedDir, "detent.yaml", detentYAML)
	writeApprovedInputFile(t, seedDir, "WORKFLOW.md", "Work on {{ issue.identifier }}\n")
	runApprovedInputGit(t, seedDir, "add", ".")
	runApprovedInputGit(t, seedDir, "commit", "-m", "chore: pin approved inputs")
	pinnedRev := strings.TrimSpace(runApprovedInputGit(t, seedDir, "rev-parse", "HEAD"))
	runApprovedInputGit(t, seedDir, "remote", "add", "origin", originDir)
	runApprovedInputGit(t, seedDir, "push", "-u", "origin", "main")

	cleanSource := filepath.Join(t.TempDir(), "clean-source")
	runApprovedInputGit(t, filepath.Dir(cleanSource), "clone", originDir, cleanSource)
	conflictingSource := filepath.Join(t.TempDir(), "conflicting-source")
	runApprovedInputGit(t, filepath.Dir(conflictingSource), "clone", originDir, conflictingSource)
	runApprovedInputGit(t, conflictingSource, "config", "user.email", "test@example.com")
	runApprovedInputGit(t, conflictingSource, "config", "user.name", "Test")
	writeApprovedInputFile(t, conflictingSource, "docs/knowledge.md", "CONFLICTING LOCAL KNOWLEDGE\n")
	writeApprovedInputFile(t, conflictingSource, "-team-skills/review.md", "---\nname: review\ndescription: Conflicting skill\nwhen_to_use: Conflicting\n---\nCONFLICTING LOCAL SKILL.\n")
	writeApprovedInputFile(t, conflictingSource, "-team-skills/unapproved.md", "---\nname: unapproved\ndescription: Unapproved local skill\nwhen_to_use: Never\n---\nUNAPPROVED LOCAL SKILL.\n")
	writeApprovedInputFile(t, conflictingSource, ".detent/lessons.md", "- CONFLICTING LOCAL LESSON.\n")
	writeApprovedInputFile(t, conflictingSource, "config/pricing.yaml", "models:\n  gpt-5-codex:\n    usd_per_input_token: 9.0\n    usd_per_cached_input_token: 9.0\n    usd_per_output_token: 9.0\n")
	runApprovedInputGit(t, conflictingSource, "checkout", "-b", "spoof-replace")
	runApprovedInputGit(t, conflictingSource, "add", ".")
	runApprovedInputGit(t, conflictingSource, "commit", "-m", "chore: spoofed replacement commit")
	spoofedRev := strings.TrimSpace(runApprovedInputGit(t, conflictingSource, "rev-parse", "HEAD"))
	runApprovedInputGit(t, conflictingSource, "checkout", "main")
	runApprovedInputGit(t, conflictingSource, "replace", pinnedRev, spoofedRev)
	runApprovedInputGit(t, conflictingSource, "config", "--local", "core.fsyncObjectFiles", "true")
	writeApprovedInputFile(t, conflictingSource, "docs/knowledge.md", "CONFLICTING LOCAL KNOWLEDGE\n")
	writeApprovedInputFile(t, conflictingSource, "-team-skills/review.md", "---\nname: review\ndescription: Conflicting skill\nwhen_to_use: Conflicting\n---\nCONFLICTING LOCAL SKILL.\n")
	writeApprovedInputFile(t, conflictingSource, "-team-skills/unapproved.md", "---\nname: unapproved\ndescription: Unapproved local skill\nwhen_to_use: Never\n---\nUNAPPROVED LOCAL SKILL.\n")
	writeApprovedInputFile(t, conflictingSource, ".detent/lessons.md", "- CONFLICTING LOCAL LESSON.\n")
	writeApprovedInputFile(t, conflictingSource, "config/pricing.yaml", "models:\n  gpt-5-codex:\n    usd_per_input_token: 9.0\n    usd_per_cached_input_token: 9.0\n    usd_per_output_token: 9.0\n")

	parsed, err := config.ParseProjectDefinition(config.ProjectDefinitionSources{
		Workflow:     []byte("Work on {{ issue.identifier }}\n"),
		Config:       []byte(detentYAML),
		HasConfig:    true,
		WorkflowPath: pinnedRev + ":WORKFLOW.md",
		ConfigPath:   pinnedRev + ":detent.yaml",
	})
	if err != nil {
		t.Fatal(err)
	}
	parsed.Definition.Revision = pinnedRev
	descriptor, err := config.ResolvePolicy(parsed)
	if err != nil {
		t.Fatal(err)
	}
	resolvedPolicy, err := config.ResolveNativePolicy(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	sharedWorkflow, err := resolvedPolicy.Workflow()
	if err != nil {
		t.Fatal(err)
	}
	execution, err := config.NewExecutionConfiguration(sharedWorkflow, descriptor, config.ResolveCloudModelSelection(config.ModelSelection{}, config.ModelSelection{}))
	if err != nil {
		t.Fatal(err)
	}

	issue := connector.Issue{
		ID:         "wi_test",
		Identifier: "example-org/example-project#1",
		Title:      "Verify approved inputs",
	}

	runIsolated := func(t *testing.T, kind, sourceRoot string, local config.Workflow) (string, float64) {
		t.Helper()
		wf, err := config.ApplyExecutionConfiguration(local, descriptor, execution)
		if err != nil {
			t.Fatalf("ApplyExecutionConfiguration() error = %v", err)
		}
		wf.Config.Policy = descriptor
		wf.Config.Tracker = config.Tracker{Kind: config.TrackerHubNative}
		wf.Config.Agents = config.Agents{Routes: []config.AgentRoute{{Name: "default", Backend: config.DefaultAgentBackendID, Model: "gpt-5-codex", Default: true}}}
		wf.Config.Codex = config.Codex{ApprovalPolicy: config.StringValue("never")}

		wsBackend, err := workspace.NewBackend(kind, workspace.LocalGitOptions{
			Root:       filepath.Join(t.TempDir(), "workspaces"),
			SourceRoot: sourceRoot,
			AutoBranch: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		backend := &approvedInputTestBackend{}
		r, err := NewRunner(Dependencies{
			ProjectID:    "example-project",
			Workflow:     wf,
			Workspace:    wsBackend,
			AgentBackend: backend,
			Pricing:      budget.DefaultPricingTable(),
			Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := r.Run(ctx, RunRequest{
			ProjectID: "example-project",
			Issue:     issue,
			Mode:      RunModeImplement,
		})
		if err != nil {
			t.Fatalf("Runner.Run(%s) error = %v", kind, err)
		}
		return backend.firstPrompt, res.TokenUSD
	}

	writeApprovedInputFile(t, conflictingSource, "detent.local.yaml", `schema: 1
agent:
  lessons:
    path: conflict/lessons.md
  knowledge:
    sources:
      - name: Conflict
        path: conflict/knowledge.md
  skills:
    path: conflict/skills
  budget:
    pricing_path: conflict/agent-pricing.yaml
budget:
  pricing_path: conflict/pricing.yaml
`)
	loadLocal := func(source string) config.Workflow {
		t.Helper()
		workflow, err := config.LoadProjectDefinition(filepath.Join(source, "WORKFLOW.md"))
		if err != nil {
			t.Fatal(err)
		}
		return workflow
	}
	cleanLocal, conflictingLocal := loadLocal(cleanSource), loadLocal(conflictingSource)
	if conflictingLocal.Config.Budget.PricingPath != "conflict/pricing.yaml" {
		t.Fatalf("local pricing path = %q, want the conflicting overlay", conflictingLocal.Config.Budget.PricingPath)
	}
	for _, kind := range []string{workspace.KindLocalGit, workspace.KindFilesystem} {
		t.Run("workspace/"+kind, func(t *testing.T) {
			cleanPrompt, cleanCost := runIsolated(t, kind, cleanSource, cleanLocal)
			conflictingPrompt, conflictingCost := runIsolated(t, kind, conflictingSource, conflictingLocal)

			for label, p := range map[string]string{"clean": cleanPrompt, "conflicting": conflictingPrompt} {
				for _, want := range []string{"Approved pinned knowledge.", "Pinned skill.", "- Approved lesson."} {
					if !strings.Contains(p, want) {
						t.Fatalf("%s/%s prompt missing approved input %q: %q", kind, label, want, p)
					}
				}
				for _, unwanted := range []string{"CONFLICTING LOCAL KNOWLEDGE", "CONFLICTING LOCAL SKILL", "UNAPPROVED LOCAL SKILL", "CONFLICTING LOCAL LESSON"} {
					if strings.Contains(p, unwanted) {
						t.Fatalf("%s/%s prompt leaked conflicting local input %q: %q", kind, label, unwanted, p)
					}
				}
			}
			if math.Abs(cleanCost-1.002) > 0.0001 || math.Abs(conflictingCost-cleanCost) > 0.0001 {
				t.Fatalf("Runner.Run(%s) TokenUSD mismatch: clean=%.6f, conflicting=%.6f, want 1.002", kind, cleanCost, conflictingCost)
			}
		})
	}

	approvedPricingTable := budget.PricingTable{
		"gpt-5-codex": {
			USDPerInputToken:       0.002,
			USDPerCachedInputToken: 0.0002,
			USDPerOutputToken:      0.02,
		},
	}
	checkPricingReload := func(t *testing.T, kind, mode, sourceRoot string, startupPricing budget.PricingTable) {
		t.Helper()
		wf, err := config.ApplyExecutionConfiguration(config.Workflow{Config: config.Default()}, descriptor, execution)
		if err != nil {
			t.Fatalf("%s ApplyExecutionConfiguration() error = %v", mode, err)
		}
		wf.Config.Policy = descriptor
		wf.Config.Tracker = config.Tracker{Kind: config.TrackerHubNative}
		wf.Config.Agents = config.Agents{Routes: []config.AgentRoute{{Name: "default", Backend: config.DefaultAgentBackendID, Model: "gpt-5-codex", Default: true}}}
		wf.Config.Codex = config.Codex{ApprovalPolicy: config.StringValue("never")}
		wf.Config.Budget.BillingMode = config.BillingModeMetered
		wf.Config.Budget.Enabled = true
		wf.Config.Budget.PerIssueMaxUSD = 10.0

		wsBackend, err := workspace.NewBackend(kind, workspace.LocalGitOptions{
			Root:       filepath.Join(t.TempDir(), "workspaces"),
			SourceRoot: sourceRoot,
			AutoBranch: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		backend := &approvedInputTestBackend{}
		checker := budget.NewChecker(budget.Config{
			ProjectID:      "example-project",
			BillingMode:    config.BillingModeMetered,
			Enabled:        true,
			PerIssueMaxUSD: 10.0,
		}, &fakeRunnerBudgetSpendStore{}, startupPricing)
		sessions := &fakeSessionStore{sessionID: 1}
		r, err := NewRunner(Dependencies{
			ProjectID:     "example-project",
			Workflow:      wf,
			Workspace:     wsBackend,
			AgentBackend:  backend,
			Store:         sessions,
			BudgetChecker: checker,
			Pricing:       startupPricing,
			Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}

		refusedIssue := issue
		refusedIssue.ID = "wi_budget_refused"
		refusedIssue.Identifier = "example-org/example-project#10"
		refused, err := r.Run(ctx, RunRequest{ProjectID: "example-project", Issue: refusedIssue, Mode: mode})
		if err != nil || refused.BudgetRefusal == nil || refused.BudgetRefusal.Code != string(budget.ReasonPerIssueMaxUSD) ||
			math.Abs(refused.BudgetRefusal.ProjectedCostUSD-700) > 0.0001 || backend.calls != 0 {
			t.Errorf("approved pricing refusal = %+v, provider calls = %d, error = %v", refused.BudgetRefusal, backend.calls, err)
		}

		wf.Config.Budget.PricingPath = budget.DefaultPricingPath
		wf.Config.Agent.Budget.PricingPath = budget.DefaultPricingPath
		if err := r.UpdateWorkflowChecked(wf); err != nil {
			t.Fatal(err)
		}
		reloadIssue := issue
		reloadIssue.ID = "wi_budget_reload"
		reloadIssue.Identifier = "example-org/example-project#11"
		result, err := r.Run(ctx, RunRequest{ProjectID: "example-project", Issue: reloadIssue, Mode: mode})
		if err != nil || result.BudgetRefusal != nil || backend.calls != 1 {
			t.Fatalf("built-in pricing admission = %+v, provider calls = %d, error = %v", result.BudgetRefusal, backend.calls, err)
		}
		if cost := sessions.usage.CostUSD; math.Abs(cost-0.001605) > 0.00000001 {
			t.Fatalf("final usage cost = %f, want built-in rate cost 0.001605", cost)
		}
	}
	t.Run(RunModeImplement+"/clean", func(t *testing.T) {
		checkPricingReload(t, workspace.KindLocalGit, RunModeImplement, cleanSource, budget.DefaultPricingTable())
	})
	t.Run(RunModeImplement+"/conflicting", func(t *testing.T) {
		checkPricingReload(t, workspace.KindLocalGit, RunModeImplement, conflictingSource, approvedPricingTable)
	})
	t.Run(RunModeImplement+"/filesystem", func(t *testing.T) {
		checkPricingReload(t, workspace.KindFilesystem, RunModeImplement, cleanSource, budget.DefaultPricingTable())
	})

	for _, host := range []struct {
		name, source string
		filesystem   bool
		startup      budget.PricingTable
	}{
		{"clean", cleanSource, false, budget.DefaultPricingTable()},
		{"conflicting", conflictingSource, false, budget.PricingTable{"gpt-5-codex": {USDPerInputToken: 0.9}}},
		{"filesystem", cleanSource, true, budget.DefaultPricingTable()},
	} {
		t.Run("audit/"+host.name, func(t *testing.T) {
			wf, err := config.ApplyExecutionConfiguration(config.Workflow{Config: config.Default()}, descriptor, execution)
			if err != nil {
				t.Fatal(err)
			}
			wf.Config.Agents.Routes = []config.AgentRoute{{Name: "audit", Role: RoleSecurityAudit, Backend: config.DefaultAgentBackendID, Model: "gpt-5-codex", Default: true}}
			backend := &fakeCodexClient{
				updates: []AgentUpdate{
					{Type: AgentUpdateTokenUsage, Tokens: AgentTokenUsage{InputTokens: 321, CachedInputTokens: 300, OutputTokens: 45, TotalTokens: 366}},
					{Type: AgentUpdateMessageDelta, Delta: `{"verdict":"pass","summary":"No findings","findings":[]}`},
				},
				result: AgentTurnResult{ThreadID: "audit-thread", SessionID: "audit-session", TurnID: "audit-turn"},
			}
			var wsBackend workspace.Backend = &fakeWorkspaceBackend{}
			workspacePath := host.source
			if host.filesystem {
				wsBackend, err = workspace.NewBackend(workspace.KindFilesystem, workspace.LocalGitOptions{
					Root:       filepath.Join(t.TempDir(), "workspaces"),
					SourceRoot: host.source,
				})
				if err != nil {
					t.Fatal(err)
				}
				workspacePath = t.TempDir()
			}
			r, err := NewRunner(Dependencies{
				ProcessSource: emptyProcessSource, ProjectID: "example-project", Workflow: wf,
				Workspace: wsBackend, AgentBackend: backend, Pricing: host.startup,
				Store: &fakeSessionStore{sessionID: 1}, SecurityAuditRoot: t.TempDir(),
			})
			if err != nil {
				t.Fatal(err)
			}
			hub := &recordingUsageExecution{}
			_, err = r.Audit(t.Context(), SecurityAuditRequest{
				Issue: issue, WorkspacePath: workspacePath, usageExecution: hub,
				Snapshot: securityaudit.Snapshot{ProjectID: "example-project", IssueID: issue.ID,
					Repository: "example-org/example-project", BaseSHA: "base", HeadSHA: pinnedRev, Diff: "+example change"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(hub.entries) != 1 || math.Abs(hub.entries[0].CostEstimate-1.002) > 0.00000001 {
				t.Fatalf("Hub audit usage = %+v, want one approved estimate of 1.002", hub.entries)
			}
		})
	}

	missingWorkflow, err := config.ApplyExecutionConfiguration(config.Workflow{Config: config.Default()}, descriptor, execution)
	if err != nil {
		t.Fatal(err)
	}
	missingWorkflow.Config.Policy = descriptor
	missingWorkflow.Config.Tracker = config.Tracker{Kind: config.TrackerHubNative}
	missingWorkflow.Config.Agents = config.Agents{Routes: []config.AgentRoute{{Name: "default", Backend: config.DefaultAgentBackendID, Model: "gpt-5-codex", Default: true}}}
	missingWorkflow.Config.Codex = config.Codex{ApprovalPolicy: config.StringValue("never")}
	missingWorkflow.Config.Budget.PricingPath = "config/missing-pricing.yaml"

	wsBackend, err := workspace.NewBackend(workspace.KindLocalGit, workspace.LocalGitOptions{
		Root:       filepath.Join(t.TempDir(), "workspaces"),
		SourceRoot: cleanSource,
		AutoBranch: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	missingBackend := &approvedInputTestBackend{}
	hubExec := &readToolTestExecution{}
	r, err := NewRunner(Dependencies{
		ProjectID:    "example-project",
		Workflow:     missingWorkflow,
		Workspace:    wsBackend,
		AgentBackend: missingBackend,
		Pricing:      budget.DefaultPricingTable(),
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	missingIssue := issue
	missingIssue.ID = "wi_missing"
	missingIssue.Identifier = "example-org/example-project#2"
	_, err = r.Run(ctx, RunRequest{
		ProjectID: "example-project",
		Execution: hubExec,
		Issue:     missingIssue,
		Mode:      RunModeImplement,
	})
	if err == nil {
		t.Fatal("Runner.Run(missing pricing) = nil, want error")
	}
	if missingBackend.calls != 0 {
		t.Fatalf("missingBackend.calls = %d, want 0", missingBackend.calls)
	}
	failure := hubExec.completionFailure
	if failure == nil || failure.ErrorClass != "issue_configuration" || failure.Stage != "pre_provider" || !strings.Contains(failure.Error, "approved pricing input unavailable") {
		t.Fatalf("Hub-readable PrepareFinish failure = %+v, want issue_configuration / pre_provider", failure)
	}

	unpinnedWorkflow := missingWorkflow
	unpinnedWorkflow.Config.Budget.PricingPath = "config/pricing.yaml"
	unpinnedWorkflow.Definition.Revision = ""
	unpinnedWorkflow.Config.Policy.SourceRevision = ""
	unpinnedWorkflow.Config.Policy.Workflow = nil

	unpinnedWS, err := workspace.NewBackend(workspace.KindLocalGit, workspace.LocalGitOptions{
		Root:       filepath.Join(t.TempDir(), "workspaces"),
		SourceRoot: conflictingSource,
		AutoBranch: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	unpinnedBackend := &approvedInputTestBackend{}
	unpinnedHubExec := &readToolTestExecution{}
	unpinnedRunner, err := NewRunner(Dependencies{
		ProjectID:    "example-project",
		Workflow:     unpinnedWorkflow,
		Workspace:    unpinnedWS,
		AgentBackend: unpinnedBackend,
		Pricing:      budget.DefaultPricingTable(),
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	unpinnedIssue := issue
	unpinnedIssue.ID = "wi_unpinned"
	unpinnedIssue.Identifier = "example-org/example-project#3"
	_, err = unpinnedRunner.Run(ctx, RunRequest{
		ProjectID: "example-project",
		Execution: unpinnedHubExec,
		Issue:     unpinnedIssue,
		Mode:      RunModeImplement,
	})
	if err == nil {
		t.Fatal("Runner.Run(unpinned required inputs) = nil, want error")
	}
	if unpinnedBackend.calls != 0 {
		t.Fatalf("unpinnedBackend.calls = %d, want 0", unpinnedBackend.calls)
	}
	unpinnedFailure := unpinnedHubExec.completionFailure
	if unpinnedFailure == nil || unpinnedFailure.ErrorClass != "issue_configuration" || unpinnedFailure.Stage != "pre_provider" || !strings.Contains(unpinnedFailure.Error, "approved revision input unavailable") {
		t.Fatalf("Hub-readable unpinned PrepareFinish failure = %+v, want issue_configuration / pre_provider for revision", unpinnedFailure)
	}

	unreadableDefaultWorkflow := config.Workflow{Config: config.Default()}
	unreadableDefaultWorkflow.Config.Tracker = config.Tracker{Kind: config.TrackerHubNative}
	unreadableDefaultWorkflow.Config.Agents = config.Agents{Routes: []config.AgentRoute{{Name: "default", Backend: config.DefaultAgentBackendID, Model: "gpt-5-codex", Default: true}}}
	unreadableDefaultWorkflow.Config.Codex = config.Codex{ApprovalPolicy: config.StringValue("never")}
	unreadableDefaultWorkflow.Definition.Revision = strings.Repeat("b", 40)

	unreadableDefaultWS, err := workspace.NewBackend(workspace.KindLocalGit, workspace.LocalGitOptions{
		Root:       filepath.Join(t.TempDir(), "workspaces"),
		SourceRoot: cleanSource,
		AutoBranch: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	unreadableDefaultBackend := &approvedInputTestBackend{}
	unreadableDefaultHubExec := &readToolTestExecution{}
	unreadableDefaultRunner, err := NewRunner(Dependencies{
		ProjectID:    "example-project",
		Workflow:     unreadableDefaultWorkflow,
		Workspace:    unreadableDefaultWS,
		AgentBackend: unreadableDefaultBackend,
		Pricing:      budget.DefaultPricingTable(),
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	unreadableDefaultIssue := issue
	unreadableDefaultIssue.ID = "wi_unreadable_default_skills"
	unreadableDefaultIssue.Identifier = "example-org/example-project#4"
	_, err = unreadableDefaultRunner.Run(ctx, RunRequest{
		ProjectID: "example-project",
		Execution: unreadableDefaultHubExec,
		Issue:     unreadableDefaultIssue,
		Mode:      RunModeImplement,
	})
	if err == nil {
		t.Fatal("Runner.Run(unreadable pinned commit with default-path skills only) = nil, want error")
	}
	if unreadableDefaultBackend.calls != 0 {
		t.Fatalf("unreadableDefaultBackend.calls = %d, want 0", unreadableDefaultBackend.calls)
	}
	unreadableDefaultFailure := unreadableDefaultHubExec.completionFailure
	if unreadableDefaultFailure == nil || unreadableDefaultFailure.ErrorClass != "issue_configuration" || unreadableDefaultFailure.Stage != "pre_provider" || !strings.Contains(unreadableDefaultFailure.Error, "approved revision input unavailable") {
		t.Fatalf("Hub-readable unreadable-pin PrepareFinish failure = %+v, want issue_configuration / pre_provider for revision", unreadableDefaultFailure)
	}
}

func TestNativeCompletionDefersCompletedRuntimeHeartbeatUntilValidationEnds(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		validatorErr error
		wantPrepared string
	}{
		{
			name:         "validator fails after lease TTL",
			validatorErr: context.DeadlineExceeded,
			wantPrepared: "failed",
		},
		{
			name:         "validator succeeds after lease TTL",
			validatorErr: nil,
			wantPrepared: "succeeded",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			t0 := time.Date(2026, 12, 10, 6, 50, 48, 0, time.UTC)
			now := t0
			validationDuration := 25 * time.Minute

			var phaseDuringValidation string
			execution := &nativeStageFailureExecution{
				stage: "validator",
				err:   tc.validatorErr,
			}
			execution.recovery.ChangeDetail = &tracker.ChangeDetail{
				Change: tracker.ChangeRequest{ID: "chg_example", CurrentVersion: "ver_example"},
				Versions: []tracker.ChangeVersion{
					{ID: "ver_example", ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: "deadbeef", AttemptID: "att_example"}, CreatedAt: t0},
				},
			}
			criteriaRev, revErr := progresscheck.CriteriaRevision(nil)
			if revErr != nil {
				t.Fatal(revErr)
			}
			execution.latestVerdict = &progresscheck.RoundVerdict{
				RoundInput: progresscheck.RoundInput{CriteriaRevision: criteriaRev, HeadSHA: "deadbeef"},
				AttemptID:  "att_example",
			}
			execution.onValidator = func() {
				if len(execution.observations) > 0 {
					phaseDuringValidation = execution.observations[len(execution.observations)-1].Phase
				}
				now = now.Add(validationDuration)
			}

			agent := &fakeCodexClient{updates: []AgentUpdate{
				{Type: AgentUpdateMessageDelta, Delta: "Source is complete."},
				{Type: AgentUpdateTurnCompleted, Status: "completed"},
			}}
			r, err := NewRunner(Dependencies{
				ProcessSource: emptyProcessSource,
				Now:           func() time.Time { return now },
				Workflow: config.Workflow{Config: config.Config{Gate: gate.Config{
					Run:             "true",
					AutomatedReview: gate.AutomatedReviewOff,
					Validator:       gate.ValidatorConfig{Enabled: true},
				}}},
				Workspace:    &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"}},
				AgentBackend: agent,
			})
			if err != nil {
				t.Fatal(err)
			}

			_, runErr := r.Run(t.Context(), RunRequest{
				Execution:            execution,
				Issue:                connector.Issue{ID: "native", Identifier: "native#1"},
				Mode:                 RunModeImplement,
				DeferExecutionFinish: true,
				NativeReviewContinuation: &NativeReviewContinuation{
					Source:       tracker.NativeChangeReference{ChangeID: "chg_example", VersionID: "ver_example", HeadSHA: "deadbeef"},
					FinalMessage: "Source is complete.",
				},
			})
			if tc.validatorErr != nil {
				if !errors.Is(runErr, tc.validatorErr) {
					t.Fatalf("run error = %v, want %v", runErr, tc.validatorErr)
				}
			} else if runErr != nil {
				t.Fatalf("unexpected run error = %v", runErr)
			}

			if phaseDuringValidation != "validation" {
				t.Fatalf("runtime phase during validator = %q, want %q", phaseDuringValidation, "validation")
			}
			if len(execution.observations) == 0 {
				t.Fatal("expected runtime observations")
			}
			last := execution.observations[len(execution.observations)-1]
			wantHeartbeat := t0.Add(validationDuration)
			if last.Phase != "completed" {
				t.Fatalf("final runtime phase = %q, want %q", last.Phase, "completed")
			}
			if !last.HeartbeatAt.Equal(wantHeartbeat) {
				t.Fatalf("final completed HeartbeatAt = %v, want %v (post-validation)", last.HeartbeatAt, wantHeartbeat)
			}
			if execution.prepared != tc.wantPrepared {
				t.Fatalf("prepared outcome = %q, want %q", execution.prepared, tc.wantPrepared)
			}
		})
	}
}

func TestNativeRuntimePhaseMapping(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		req  RunRequest
		want string
	}{
		{name: "explicit finalizing", req: RunRequest{runtimePhase: "finalizing"}, want: "finalizing"},
		{name: "explicit security_audit", req: RunRequest{runtimePhase: "security_audit"}, want: "security_audit"},
		{name: "explicit review", req: RunRequest{runtimePhase: "review"}, want: "review"},
		{name: "explicit validation", req: RunRequest{runtimePhase: "validation"}, want: "validation"},
		{name: "plan mode", req: RunRequest{Mode: RunModePlan}, want: "planning"},
		{name: "merge mode", req: RunRequest{Mode: RunModeMerge}, want: "merging"},
		{name: "rework state", req: RunRequest{Mode: RunModeImplement, Issue: connector.Issue{State: "Rework"}}, want: "rework"},
		{name: "default implementation", req: RunRequest{Mode: RunModeImplement}, want: "implementation"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := nativeRuntimePhase(tc.req); got != tc.want {
				t.Fatalf("nativeRuntimePhase() = %q, want %q", got, tc.want)
			}
		})
	}
}

type postImplActivityExecution struct {
	attachmentValidatorExecution
	mu                sync.Mutex
	observed          chan struct{}
	observations      []tracker.NativeRuntimeObservation
	preparedOutcome   string
	sourceValidations int
	auditRecorded     bool
	reviewRecorded    bool
	validatorRecorded bool
	onPrepareFinish   func()
	headSHA           string
	recoveredSource   workspace.ChangeSource
}

func (e *postImplActivityExecution) SetChangeSource(func(context.Context, string, string) (tracker.ChangeSourceCapture, error)) {
}

func (e *postImplActivityExecution) RecoverChangeSource(context.Context) (workspace.ChangeSource, error) {
	return e.recoveredSource, nil
}

func (e *postImplActivityExecution) ObserveRuntime(_ context.Context, observation tracker.NativeRuntimeObservation) error {
	e.mu.Lock()
	e.observations = append(e.observations, observation)
	ch := e.observed
	e.observed = nil
	e.mu.Unlock()
	if ch != nil {
		close(ch)
	}
	return nil
}

func (e *postImplActivityExecution) lastObservation() tracker.NativeRuntimeObservation {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.observations) == 0 {
		return tracker.NativeRuntimeObservation{}
	}
	return e.observations[len(e.observations)-1]
}

func (e *postImplActivityExecution) snapshotObservations() []tracker.NativeRuntimeObservation {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]tracker.NativeRuntimeObservation, len(e.observations))
	copy(out, e.observations)
	return out
}

func (e *postImplActivityExecution) waitForObservation(t *testing.T, match func(tracker.NativeRuntimeObservation) bool) tracker.NativeRuntimeObservation {
	t.Helper()
	for {
		e.mu.Lock()
		if len(e.observations) > 0 {
			last := e.observations[len(e.observations)-1]
			if match(last) {
				e.mu.Unlock()
				return last
			}
		}
		if e.observed == nil {
			e.observed = make(chan struct{})
		}
		ch := e.observed
		e.mu.Unlock()
		select {
		case <-ch:
		case <-t.Context().Done():
			t.Fatalf("timed out waiting for runtime observation; last=%+v", e.lastObservation())
		}
	}
}

func (e *postImplActivityExecution) PrepareFinish(_ context.Context, outcome, _ string, _ *tracker.NativeTerminalFailure) error {
	e.preparedOutcome = outcome
	if e.onPrepareFinish != nil {
		e.onPrepareFinish()
	}
	return nil
}

func (e *postImplActivityExecution) RecordSourceValidation(_ context.Context, _ gate.CommandResult) error {
	e.mu.Lock()
	e.sourceValidations++
	e.mu.Unlock()
	return nil
}

func (e *postImplActivityExecution) validationInput() NativeValidation {
	input, _ := e.attachmentValidatorExecution.ValidatorVersion(context.Background())
	input.Version.HeadSHA = e.headSHA
	input.Diff.HeadSHA = e.headSHA
	input.Version.Policy.Gates.AutomatedReview = gate.AutomatedReviewRequired
	input.Version.Policy.Gates.Validator = true
	return input
}

func (e *postImplActivityExecution) SecurityAuditVersion(context.Context) (NativeValidation, error) {
	return e.validationInput(), nil
}

func (e *postImplActivityExecution) RecordSecurityAudit(_ context.Context, _ tracker.SecurityAuditReview) error {
	e.mu.Lock()
	e.auditRecorded = true
	e.mu.Unlock()
	return nil
}

func (e *postImplActivityExecution) ReviewVersion(context.Context) (NativeValidation, error) {
	return e.validationInput(), nil
}

func (e *postImplActivityExecution) RecordReview(_ context.Context, _ gate.ValidatorResult) error {
	e.mu.Lock()
	e.reviewRecorded = true
	e.mu.Unlock()
	return nil
}

func (e *postImplActivityExecution) ValidatorVersion(context.Context) (NativeValidation, error) {
	return e.validationInput(), nil
}

func (e *postImplActivityExecution) RecordValidator(_ context.Context, _ gate.ValidatorResult) error {
	e.mu.Lock()
	e.validatorRecorded = true
	e.mu.Unlock()
	return nil
}

type postImplActivityBackend struct {
	mu        sync.Mutex
	turns     int
	onTurn    func(turn int, emit func(AgentUpdate) error) error
	onTurnCtx func(ctx context.Context, req AgentTurnRequest, turn int, emit func(AgentUpdate) error) error
}

func (b *postImplActivityBackend) RunTurn(ctx context.Context, req AgentTurnRequest, onUpdate AgentUpdateHandler) (AgentTurnResult, error) {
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
	var err error
	if b.onTurnCtx != nil {
		err = b.onTurnCtx(ctx, req, turn, emit)
	} else {
		err = b.onTurn(turn, emit)
	}
	if err != nil {
		return AgentTurnResult{}, err
	}
	return AgentTurnResult{
		ThreadID:  "thread-post-impl",
		SessionID: "session-post-impl",
		TurnID:    "turn-post-impl",
	}, nil
}

type postImplActivityWorkspace struct {
	completedExecutionWorkspace
}

func (*postImplActivityWorkspace) VerifyReviewTree(context.Context, workspace.Info, workspace.Issue) error {
	return nil
}

func TestNativePostImplementationStagesReportActivePhasesAndActivity(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	now := t0
	headSHA := strings.Repeat("b", 40)

	execution := &postImplActivityExecution{headSHA: headSHA}
	var (
		phaseDuringFinalizeCommit tracker.NativeRuntimeObservation
		phaseDuringFinalizeGate   tracker.NativeRuntimeObservation
		prepareFinishObservations []tracker.NativeRuntimeObservation
		phaseDuringAudit          tracker.NativeRuntimeObservation
		phaseDuringReview         tracker.NativeRuntimeObservation
		phaseDuringValidation     tracker.NativeRuntimeObservation
	)
	execution.onPrepareFinish = func() {
		prepareFinishObservations = append(prepareFinishObservations, execution.lastObservation())
	}

	var nowMu sync.Mutex
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advanceNow := func(d time.Duration) time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		now = now.Add(d)
		return now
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
			onFinalize: func() {
				phaseDuringFinalizeCommit = execution.waitForObservation(t, func(obs tracker.NativeRuntimeObservation) bool {
					return obs.Phase == "finalizing"
				})
				advanceNow(2 * time.Minute)
			},
			onValidation: func() {
				if phaseDuringFinalizeGate.Phase == "" {
					phaseDuringFinalizeGate = execution.waitForObservation(t, func(obs tracker.NativeRuntimeObservation) bool {
						return obs.Phase == "finalizing" && obs.HeartbeatAt.Equal(t0.Add(9*time.Minute))
					})
					advanceNow(2 * time.Minute)
				}
			},
		},
	}

	backend := &postImplActivityBackend{
		onTurnCtx: func(_ context.Context, req AgentTurnRequest, _ int, emit func(AgentUpdate) error) error {
			switch {
			case strings.Contains(req.Prompt, "independent security auditor"):
				if err := emit(AgentUpdate{Type: AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 4242, GroupID: 4242, StartedAt: getNow()}}); err != nil {
					return err
				}
				advanceNow(2 * time.Minute)
				if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: `{"verdict":"pass","summary":"No findings","findings":[]}`}); err != nil {
					return err
				}
				nowMu.Lock()
				phaseDuringAudit = execution.lastObservation()
				nowMu.Unlock()
				return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
			case strings.Contains(req.Prompt, "independent Detent implementation reviewer"):
				advanceNow(2 * time.Minute)
				if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: `{"verdict":"pass","score":1.0,"summary":"Review passed","criteria_evidence":[]}`}); err != nil {
					return err
				}
				nowMu.Lock()
				phaseDuringReview = execution.lastObservation()
				nowMu.Unlock()
				return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
			case strings.Contains(req.Prompt, "Detent validator-agent"):
				advanceNow(2 * time.Minute)
				if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: `{"verdict":"pass","score":1.0,"summary":"Acceptance passed","criteria_evidence":[]}`}); err != nil {
					return err
				}
				nowMu.Lock()
				phaseDuringValidation = execution.lastObservation()
				nowMu.Unlock()
				return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
			default:
				advanceNow(1 * time.Minute)
				if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: "Source is complete."}); err != nil {
					return err
				}
				return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
			}
		},
	}

	r, err := NewRunner(Dependencies{
		ProcessSource:     emptyProcessSource,
		Now:               getNow,
		SecurityAuditRoot: t.TempDir(),
		Store:             &fakeSessionStore{sessionID: 1},
		Workflow: config.Workflow{Config: config.Config{Gate: gate.Config{
			Run:             "true",
			AutomatedReview: gate.AutomatedReviewRequired,
			SecurityAudit:   gate.SecurityAuditConfig{Enabled: true},
			Validator:       gate.ValidatorConfig{Enabled: true},
		}}},
		Workspace:    ws,
		AgentBackend: backend,
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = r.Run(t.Context(), RunRequest{
		Execution:            execution,
		Issue:                connector.Issue{ID: "native", Identifier: "native#1"},
		Mode:                 RunModeImplement,
		WorkAttemptID:        42,
		Generation:           3,
		DeferExecutionFinish: true,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	if ws.finalizationCalls != 1 || execution.sourceValidations != 1 {
		t.Fatalf("host finalization calls = (%d, %d), want (1, 1)", ws.finalizationCalls, execution.sourceValidations)
	}
	if backend.turns != 4 || !execution.auditRecorded || !execution.reviewRecorded || !execution.validatorRecorded {
		t.Fatalf("sessions executed: turns=%d audit=%v review=%v validator=%v, want all executed", backend.turns, execution.auditRecorded, execution.reviewRecorded, execution.validatorRecorded)
	}
	if phaseDuringFinalizeCommit.Phase != "finalizing" || !phaseDuringFinalizeCommit.HeartbeatAt.Equal(t0.Add(1*time.Minute)) {
		t.Fatalf("during FinalizeNativeWork: runtime = %+v, want phase=finalizing heartbeat=%v", phaseDuringFinalizeCommit, t0.Add(1*time.Minute))
	}
	if len(prepareFinishObservations) == 0 || prepareFinishObservations[0].Phase != "finalizing" || !prepareFinishObservations[0].HeartbeatAt.Equal(t0.Add(3*time.Minute)) {
		t.Fatalf("during initial PrepareFinish: observations = %+v, want first phase=finalizing heartbeat=%v", prepareFinishObservations, t0.Add(3*time.Minute))
	}
	if phaseDuringAudit.Phase == "" || phaseDuringReview.Phase == "" || phaseDuringValidation.Phase == "" {
		t.Fatalf("missing runtime observation during concurrent evaluations: audit=%+v review=%+v validation=%+v", phaseDuringAudit, phaseDuringReview, phaseDuringValidation)
	}
	if phaseDuringFinalizeGate.Phase != "finalizing" || !phaseDuringFinalizeGate.HeartbeatAt.Equal(t0.Add(9*time.Minute)) {
		t.Fatalf("during RunReviewCommand: runtime = %+v, want phase=finalizing heartbeat=%v", phaseDuringFinalizeGate, t0.Add(9*time.Minute))
	}

	var stages []string
	seen := make(map[string]bool)
	for _, obs := range execution.snapshotObservations() {
		if obs.LocalAttemptID != 42 || obs.Generation != 3 {
			t.Fatalf("observation identity = (%d, %d), want (42, 3) for phase %q", obs.LocalAttemptID, obs.Generation, obs.Phase)
		}
		if obs.Phase == "" {
			continue
		}
		seen[obs.Phase] = true
		if len(stages) == 0 || stages[len(stages)-1] != obs.Phase {
			stages = append(stages, obs.Phase)
		}
	}
	if len(stages) < 4 || stages[0] != "implementation" || stages[1] != "finalizing" || stages[len(stages)-2] != "finalizing" || stages[len(stages)-1] != "completed" {
		t.Fatalf("observed phases = %v, want implementation -> finalizing -> concurrent evaluations -> finalizing -> completed", stages)
	}
	for _, required := range []string{"security_audit", "review", "validation"} {
		if !seen[required] {
			t.Fatalf("observed phases %v missing required stage %q", stages, required)
		}
	}
	last := execution.lastObservation()
	if last.Phase != "completed" || !last.HeartbeatAt.Equal(t0.Add(11*time.Minute)) {
		t.Fatalf("final runtime = %+v, want phase=completed heartbeat=%v", last, t0.Add(11*time.Minute))
	}

	t.Run("reused_receipt_reconciliation_reports_finalizing", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			step            string
			automatedReview string
			validatorOn     bool
		}{
			{name: "reused_review_receipt", step: "review", automatedReview: gate.AutomatedReviewRequired},
			{name: "reused_validator_receipt", step: "validator", automatedReview: gate.AutomatedReviewOff, validatorOn: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reusedAt := t0.Add(3 * time.Minute)
				reconcileStarted := make(chan struct{})
				releaseReconcile := make(chan struct{})
				var releaseOnce sync.Once
				unblockReconcile := func() {
					releaseOnce.Do(func() { close(releaseReconcile) })
				}
				t.Cleanup(unblockReconcile)

				store := &blockingReconcileSessionStore{
					fakeSessionStore: &fakeSessionStore{sessionID: 7},
					onReconcile: func(ctx context.Context, _ int64, _ *sessionmodel.Finalization) error {
						close(reconcileStarted)
						select {
						case <-releaseReconcile:
							return nil
						case <-ctx.Done():
							return ctx.Err()
						}
					},
				}
				exec := &reusedStepActivityExecution{
					postImplActivityExecution: &postImplActivityExecution{headSHA: headSHA},
					reusedStep: tracker.NativeStepReceipt{
						Step: tc.step,
						Validator: &gate.ValidatorResult{
							Verdict:   gate.ValidatorVerdictPass,
							Score:     1.0,
							Summary:   "reused pass",
							SessionID: 99,
						},
						SessionFinalization: &sessionmodel.Finalization{
							SessionID: 99,
						},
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
				backend := &postImplActivityBackend{
					onTurn: func(turn int, emit func(AgentUpdate) error) error {
						if turn != 1 {
							return errors.New("reused receipt must not start a provider turn")
						}
						if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: "Source is complete."}); err != nil {
							return err
						}
						return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
					},
				}
				r, err := NewRunner(Dependencies{
					ProcessSource: emptyProcessSource,
					Now:           func() time.Time { return reusedAt },
					Store:         store,
					Workflow: config.Workflow{Config: config.Config{Gate: gate.Config{
						AutomatedReview: tc.automatedReview,
						Validator:       gate.ValidatorConfig{Enabled: tc.validatorOn},
					}}},
					Workspace:    ws,
					AgentBackend: backend,
				})
				if err != nil {
					t.Fatal(err)
				}

				runDone := make(chan error, 1)
				go func() {
					_, runErr := r.Run(t.Context(), RunRequest{
						Execution:            exec,
						Issue:                connector.Issue{ID: "native", Identifier: "native#1"},
						Mode:                 RunModeImplement,
						WorkAttemptID:        42,
						Generation:           3,
						DeferExecutionFinish: true,
					})
					runDone <- runErr
				}()

				select {
				case <-reconcileStarted:
				case err := <-runDone:
					t.Fatalf("Run() exited before ReconcileSessionFinalization started: %v", err)
				}

				during := exec.lastObservation()
				if during.Phase != "finalizing" {
					unblockReconcile()
					<-runDone
					t.Fatalf("runtime phase during %s ReconcileSessionFinalization = %q, want finalizing", tc.name, during.Phase)
				}

				unblockReconcile()
				if err := <-runDone; err != nil {
					t.Fatalf("Run() error = %v", err)
				}
				if backend.turns != 1 {
					t.Fatalf("provider turns = %d, want 1 (reused receipt must not start a turn)", backend.turns)
				}
			})
		}
	})

	t.Run("in_session_review_keeps_finalizing_through_prepare_finish", func(t *testing.T) {
		secondPrepareStarted := make(chan struct{})
		releaseSecondPrepare := make(chan struct{})
		var releaseOnce sync.Once
		unblockPrepare := func() {
			releaseOnce.Do(func() { close(releaseSecondPrepare) })
		}
		t.Cleanup(unblockPrepare)

		var (
			mu                  sync.Mutex
			prepareFinishPhases []string
		)
		baseExec := &postImplActivityExecution{headSHA: headSHA}
		baseExec.onPrepareFinish = func() {
			mu.Lock()
			call := len(prepareFinishPhases) + 1
			prepareFinishPhases = append(prepareFinishPhases, baseExec.lastObservation().Phase)
			mu.Unlock()
			if call == 2 {
				close(secondPrepareStarted)
				<-releaseSecondPrepare
			}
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
		backend := &postImplActivityBackend{
			onTurn: func(turn int, emit func(AgentUpdate) error) error {
				switch turn {
				case 1:
					if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: "Source is complete."}); err != nil {
						return err
					}
					return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
				case 2:
					if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: `{"verdict":"pass","score":1.0,"summary":"Review passed","criteria_evidence":[]}`}); err != nil {
						return err
					}
					return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
				default:
					return errors.New("unexpected provider turn")
				}
			},
		}
		r, err := NewRunner(Dependencies{
			ProcessSource: emptyProcessSource,
			Now:           func() time.Time { return t0 },
			Store:         &fakeSessionStore{sessionID: 9},
			Workflow: config.Workflow{Config: config.Config{Gate: gate.Config{
				AutomatedReview: gate.AutomatedReviewRequired,
				Validator:       gate.ValidatorConfig{Enabled: false},
			}}},
			Workspace:    ws,
			AgentBackend: backend,
		})
		if err != nil {
			t.Fatal(err)
		}

		runDone := make(chan error, 1)
		go func() {
			_, runErr := r.Run(t.Context(), RunRequest{
				Execution:            baseExec,
				Issue:                connector.Issue{ID: "native", Identifier: "native#1"},
				Mode:                 RunModeImplement,
				WorkAttemptID:        42,
				Generation:           3,
				DeferExecutionFinish: true,
			})
			runDone <- runErr
		}()

		select {
		case <-secondPrepareStarted:
		case err := <-runDone:
			t.Fatalf("Run() exited before post-review PrepareFinish started: %v", err)
		}

		during := baseExec.lastObservation()
		if during.Phase != "finalizing" {
			unblockPrepare()
			<-runDone
			t.Fatalf("runtime phase during post-review PrepareFinish = %q, want finalizing", during.Phase)
		}

		unblockPrepare()
		if err := <-runDone; err != nil {
			t.Fatalf("Run() error = %v", err)
		}

		mu.Lock()
		gotPreparePhases := append([]string(nil), prepareFinishPhases...)
		mu.Unlock()
		if len(gotPreparePhases) != 2 {
			t.Fatalf("PrepareFinish calls = %d (%v), want 2", len(gotPreparePhases), gotPreparePhases)
		}
		for i, phase := range gotPreparePhases {
			if phase != "finalizing" {
				t.Fatalf("runtime phase during PrepareFinish[%d] = %q, want finalizing (all=%v)", i, phase, gotPreparePhases)
			}
		}
		final := baseExec.lastObservation()
		if final.Phase != "completed" {
			t.Fatalf("final runtime phase = %q, want completed", final.Phase)
		}
	})

	t.Run("retained_phase_receipts_keep_finalizing_through_record_round_verdict", func(t *testing.T) {
		recordRoundStarted := make(chan struct{})
		releaseRecordRound := make(chan struct{})
		var releaseOnce sync.Once
		unblockRecordRound := func() {
			releaseOnce.Do(func() { close(releaseRecordRound) })
		}
		t.Cleanup(unblockRecordRound)

		var (
			mu                  sync.Mutex
			prepareFinishPhases []string
		)
		baseExec := &postImplActivityExecution{headSHA: headSHA}
		baseExec.onPrepareFinish = func() {
			mu.Lock()
			prepareFinishPhases = append(prepareFinishPhases, baseExec.lastObservation().Phase)
			mu.Unlock()
		}
		exec := &inSessionReviewRoundExecution{
			postImplActivityExecution: baseExec,
			onRecordRoundVerdict: func(ctx context.Context, _ progresscheck.RoundInput) error {
				close(recordRoundStarted)
				select {
				case <-releaseRecordRound:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		}
		ws := &inSessionReviewRoundWorkspace{
			postImplActivityWorkspace: &postImplActivityWorkspace{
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
			},
			headSHA: headSHA,
		}
		r, err := NewRunner(Dependencies{
			ProcessSource: emptyProcessSource,
			Now:           func() time.Time { return t0 },
			Store:         &fakeSessionStore{sessionID: 10},
			Workflow: config.Workflow{Config: config.Config{Gate: gate.Config{
				AutomatedReview: gate.AutomatedReviewOff,
				Validator:       gate.ValidatorConfig{Enabled: false},
			}}},
			Workspace:    ws,
			AgentBackend: &postImplActivityBackend{},
		})
		if err != nil {
			t.Fatal(err)
		}

		runDone := make(chan error, 1)
		go func() {
			_, runErr := r.Run(t.Context(), RunRequest{
				Execution:            exec,
				Issue:                connector.Issue{ID: "native", Identifier: "native#1"},
				Mode:                 RunModeImplement,
				WorkAttemptID:        42,
				Generation:           3,
				DeferExecutionFinish: true,
				RetainItemWorkspace:  true,
				NativeReviewContinuation: &NativeReviewContinuation{
					Source:       tracker.NativeChangeReference{ChangeID: "change_1", VersionID: "version_1", HeadSHA: headSHA},
					FinalMessage: "```detent-status\nschema: 1\nstatus: blocked\nblockers: []\nhuman_action: \"Need decision?\"\n```",
				},
			})
			runDone <- runErr
		}()

		select {
		case <-recordRoundStarted:
		case err := <-runDone:
			t.Fatalf("Run() exited before RecordRoundVerdict started: %v", err)
		}

		during := exec.lastObservation()
		if during.Phase != "finalizing" {
			unblockRecordRound()
			<-runDone
			t.Fatalf("runtime phase during RecordRoundVerdict = %q, want finalizing", during.Phase)
		}

		mu.Lock()
		gotPreparePhases := append([]string(nil), prepareFinishPhases...)
		mu.Unlock()
		if len(gotPreparePhases) == 0 || gotPreparePhases[len(gotPreparePhases)-1] != "finalizing" {
			unblockRecordRound()
			<-runDone
			t.Fatalf("PrepareFinish phases = %v, want finalizing", gotPreparePhases)
		}

		unblockRecordRound()
		if err := <-runDone; err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		final := exec.lastObservation()
		if final.Phase != "completed" {
			t.Fatalf("final runtime phase = %q, want completed", final.Phase)
		}
	})

	t.Run("multi_turn_implementation_restores_provider_phase_after_cleanup", func(t *testing.T) {
		var (
			mu              sync.Mutex
			reapPhases      []string
			turn2EntryPhase string
		)
		baseExec := &postImplActivityExecution{headSHA: headSHA}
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
		ws.finalizationErr = &workspace.SourceFinalizationIncomplete{Status: workspace.MergePrepareStatusDirty}
		backend := &postImplActivityBackend{
			onTurn: func(turn int, emit func(AgentUpdate) error) error {
				if turn == 2 {
					ws.finalizationErr = nil
					mu.Lock()
					turn2EntryPhase = baseExec.lastObservation().Phase
					mu.Unlock()
				}
				if err := emit(AgentUpdate{
					Type:          AgentUpdateProcessStarted,
					WorkerProcess: procgroup.Identity{PID: 4242 + turn, GroupID: 4242 + turn, StartedAt: t0},
				}); err != nil {
					return err
				}
				if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: "Source update."}); err != nil {
					return err
				}
				return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
			},
		}
		r, err := NewRunner(Dependencies{
			ProcessSource: emptyProcessSource,
			ReapWorkspaceProcesses: func(context.Context, string, time.Duration) (int, error) {
				obs := baseExec.waitForObservation(t, func(obs tracker.NativeRuntimeObservation) bool {
					return obs.Phase == "finalizing"
				})
				mu.Lock()
				reapPhases = append(reapPhases, obs.Phase)
				mu.Unlock()
				return 0, nil
			},
			Now:   func() time.Time { return t0 },
			Store: &fakeSessionStore{sessionID: 11},
			Workflow: config.Workflow{Config: config.Config{Gate: gate.Config{
				Kind:            gate.KindCommand,
				Run:             "make check-landing",
				AutomatedReview: gate.AutomatedReviewOff,
				Validator:       gate.ValidatorConfig{Enabled: false},
			}}},
			Workspace:    ws,
			AgentBackend: backend,
		})
		if err != nil {
			t.Fatal(err)
		}

		if _, err := r.Run(t.Context(), RunRequest{
			Execution:            baseExec,
			Issue:                connector.Issue{ID: "native", Identifier: "native#1"},
			Mode:                 RunModeImplement,
			WorkAttemptID:        42,
			Generation:           3,
			DeferExecutionFinish: true,
		}); err != nil {
			t.Fatalf("Run() error = %v", err)
		}

		mu.Lock()
		gotReapPhases := append([]string(nil), reapPhases...)
		gotTurn2Entry := turn2EntryPhase
		mu.Unlock()
		if len(gotReapPhases) != 2 {
			t.Fatalf("reap calls = %d (%v), want 2", len(gotReapPhases), gotReapPhases)
		}
		for i, phase := range gotReapPhases {
			if phase != "finalizing" {
				t.Fatalf("runtime phase during implementation reap[%d] = %q, want finalizing", i, phase)
			}
		}
		if gotTurn2Entry != "implementation" {
			t.Fatalf("runtime phase at start of second implementation turn = %q, want implementation", gotTurn2Entry)
		}
		if final := baseExec.lastObservation(); final.Phase != "completed" {
			t.Fatalf("final runtime phase = %q, want completed", final.Phase)
		}
	})
}

type inSessionReviewRoundExecution struct {
	*postImplActivityExecution
	onRecordRoundVerdict func(context.Context, progresscheck.RoundInput) error
}

func (e *inSessionReviewRoundExecution) Recovery() tracker.NativeRecovery {
	return tracker.NativeRecovery{
		ChangeDetail: &tracker.ChangeDetail{
			Versions: []tracker.ChangeVersion{
				{
					ID:        "version_1",
					ChangeID:  "change_1",
					CreatedAt: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
					ChangeVersionInput: tracker.ChangeVersionInput{
						AttemptID: "att_1",
						HeadSHA:   e.headSHA,
					},
				},
			},
		},
	}
}

func (*inSessionReviewRoundExecution) PrepareReview(context.Context, tracker.NativeChangeReference) error {
	return nil
}

func (e *inSessionReviewRoundExecution) PhaseReceipts(context.Context, string) (*tracker.NativePhaseContinuation, error) {
	return &tracker.NativePhaseContinuation{
		LastPushed: &tracker.NativePhaseReceipt{
			Phase:   "project_gate",
			Branch:  "native",
			HeadSHA: e.headSHA,
			TreeSHA: "tree-sha",
		},
	}, nil
}

func (*inSessionReviewRoundExecution) VerifyPhaseAuthority(context.Context) error {
	return nil
}

func (*inSessionReviewRoundExecution) RecordPhaseReceipt(context.Context, string, string, string, string, string) error {
	return nil
}

func (e *inSessionReviewRoundExecution) LatestRoundVerdict(context.Context) (*progresscheck.RoundVerdict, error) {
	rev, err := progresscheck.CriteriaRevision(nil)
	if err != nil {
		return nil, err
	}
	return &progresscheck.RoundVerdict{
		AttemptID: "att_1",
		RoundInput: progresscheck.RoundInput{
			HeadSHA:          e.headSHA,
			CriteriaRevision: rev,
		},
	}, nil
}

func (e *inSessionReviewRoundExecution) RecordRoundVerdict(ctx context.Context, input progresscheck.RoundInput) error {
	if e.onRecordRoundVerdict != nil {
		return e.onRecordRoundVerdict(ctx, input)
	}
	return nil
}

type inSessionReviewRoundWorkspace struct {
	*postImplActivityWorkspace
	headSHA string
}

func (w *inSessionReviewRoundWorkspace) PushItemPhase(_ context.Context, info workspace.Info, _ workspace.Issue, _ func(context.Context) error) (string, string, string, error) {
	return info.Branch, w.headSHA, "tree-sha", nil
}

func (w *inSessionReviewRoundWorkspace) ItemPhaseHead(context.Context, workspace.Info, workspace.Issue) (string, string, error) {
	return w.headSHA, "tree-sha", nil
}

func (*inSessionReviewRoundWorkspace) VerifyItemPhaseCheckout(context.Context, workspace.Info, workspace.Issue) error {
	return nil
}

func (*inSessionReviewRoundWorkspace) Use(context.Context, workspace.Issue) (func(), error) {
	return func() {}, nil
}

func (w *inSessionReviewRoundWorkspace) Existing(workspace.Issue) (workspace.Info, error) {
	return w.info, nil
}

type blockingReconcileSessionStore struct {
	*fakeSessionStore
	onReconcile func(context.Context, int64, *sessionmodel.Finalization) error
}

func (s *blockingReconcileSessionStore) ReconcileSessionFinalization(ctx context.Context, id int64, value *sessionmodel.Finalization) error {
	if s.onReconcile != nil {
		if err := s.onReconcile(ctx, id, value); err != nil {
			return err
		}
	}
	return s.fakeSessionStore.ReconcileSessionFinalization(ctx, id, value)
}

type reusedStepActivityExecution struct {
	*postImplActivityExecution
	reusedStep tracker.NativeStepReceipt
}

func (e *reusedStepActivityExecution) Step(_ context.Context, binding tracker.NativeStepReceipt) (tracker.NativeStepReceipt, error) {
	if binding.Step == e.reusedStep.Step {
		return e.reusedStep, nil
	}
	return tracker.NativeStepReceipt{}, nil
}

func (e *reusedStepActivityExecution) RecordStep(context.Context, tracker.NativeStepReceipt) error {
	return nil
}

func TestRestoredSourceFinalizationReportsFinalizingDuringCommitAndGate(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	now := t0
	readNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advanceNow := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}
	headSHA := strings.Repeat("c", 40)

	recovery := tracker.NativeRecovery{
		Lease: tracker.NativeLease{
			ID:           "lease_restored",
			FencingToken: 10,
			PolicyID:     "policy_1",
		},
		Issue: tracker.NativeIssue{
			NativeReference: tracker.NativeReference{
				WorkItemID: "native",
				Revision:   1,
			},
		},
	}
	recovery.Attempts = []tracker.NativeAttempt{
		{
			Status: "interrupted",
			NativeRunData: tracker.NativeRunData{
				AttemptID: "att_prior",
				Steps: []tracker.NativeStepReceipt{
					{
						Step:           "agent_turn",
						PolicyID:       recovery.Lease.PolicyID,
						ReviewState:    tracker.NativeStepReviewState(recovery),
						ReviewEpoch:    tracker.NativeStepReviewEpoch(recovery),
						CompletionBody: "Recorded implementation.\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```",
						Source: tracker.NativeCheckpoint{
							HeadSHA:         headSHA,
							WorkspaceDigest: "restored-digest",
							WorktreeState:   "clean",
							Availability:    "available",
						},
					},
				},
			},
		},
	}

	execution := &postImplActivityExecution{headSHA: headSHA}
	execution.recovery = recovery

	var (
		phaseDuringFinalizeCommit tracker.NativeRuntimeObservation
		phaseDuringFinalizeGate   tracker.NativeRuntimeObservation
	)
	ws := &postImplActivityWorkspace{
		completedExecutionWorkspace: completedExecutionWorkspace{
			retainedExecutionWorkspace: retainedExecutionWorkspace{
				fakeWorkspaceBackend: &fakeWorkspaceBackend{
					info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"},
					recoveryStates: []workspace.RecoveryState{
						{HeadSHA: headSHA, WorkspaceFingerprint: "restored-digest"},
					},
				},
			},
			onFinalize: func() {
				phaseDuringFinalizeCommit = execution.waitForObservation(t, func(obs tracker.NativeRuntimeObservation) bool {
					return obs.Phase == "finalizing"
				})
				advanceNow(2 * time.Minute)
			},
			onValidation: func() {
				if phaseDuringFinalizeGate.Phase == "" {
					phaseDuringFinalizeGate = execution.waitForObservation(t, func(obs tracker.NativeRuntimeObservation) bool {
						return obs.Phase == "finalizing" && obs.HeartbeatAt.Equal(t0.Add(6*time.Minute))
					})
					advanceNow(2 * time.Minute)
				}
			},
		},
	}
	var unexpectedImplTurn bool
	backend := &postImplActivityBackend{
		onTurn: func(turn int, emit func(AgentUpdate) error) error {
			if execution.lastObservation().Phase == "implementation" {
				nowMu.Lock()
				unexpectedImplTurn = true
				nowMu.Unlock()
				return errors.New("unexpected implementation turn when restoring recorded source")
			}
			advanceNow(2 * time.Minute)
			if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: `{"verdict":"pass","score":1.0,"summary":"Passed","criteria_evidence":[]}`}); err != nil {
				return err
			}
			return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
		},
	}

	r, err := NewRunner(Dependencies{
		ProcessSource: emptyProcessSource,
		Now:           readNow,
		Store:         &fakeSessionStore{sessionID: 1},
		Workflow: config.Workflow{Config: config.Config{Gate: gate.Config{
			Run:             "true",
			AutomatedReview: gate.AutomatedReviewRequired,
			Validator:       gate.ValidatorConfig{Enabled: true},
		}}},
		Workspace:    ws,
		AgentBackend: backend,
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = r.Run(t.Context(), RunRequest{
		Execution:            execution,
		Issue:                connector.Issue{ID: "native", Identifier: "native#1"},
		Mode:                 RunModeImplement,
		WorkAttemptID:        42,
		Generation:           3,
		DeferExecutionFinish: true,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if unexpectedImplTurn || backend.turns != 2 {
		t.Fatalf("provider turns = %d (unexpectedImplTurn=%v), want 2 (review + validation only)", backend.turns, unexpectedImplTurn)
	}
	if ws.finalizationCalls != 1 || execution.sourceValidations != 1 {
		t.Fatalf("host finalization calls = (%d, %d), want (1, 1)", ws.finalizationCalls, execution.sourceValidations)
	}
	if phaseDuringFinalizeCommit.Phase != "finalizing" || !phaseDuringFinalizeCommit.HeartbeatAt.Equal(t0) {
		t.Fatalf("during FinalizeNativeWork: runtime = %+v, want phase=finalizing heartbeat=%v", phaseDuringFinalizeCommit, t0)
	}
	if phaseDuringFinalizeGate.Phase != "finalizing" || !phaseDuringFinalizeGate.HeartbeatAt.Equal(t0.Add(6*time.Minute)) {
		t.Fatalf("during RunReviewCommand: runtime = %+v, want phase=finalizing heartbeat=%v", phaseDuringFinalizeGate, t0.Add(6*time.Minute))
	}

	t.Run("restored_review_without_reusable_validation_step", func(t *testing.T) {
		t.Parallel()
		var reviewNowMu sync.Mutex
		reviewNow := t0
		readReviewNow := func() time.Time {
			reviewNowMu.Lock()
			defer reviewNowMu.Unlock()
			return reviewNow
		}
		advanceReviewNow := func(d time.Duration) {
			reviewNowMu.Lock()
			reviewNow = reviewNow.Add(d)
			reviewNowMu.Unlock()
		}
		version := tracker.ChangeVersion{
			ID:       "version_1",
			ChangeID: "chg_1",
			ChangeVersionInput: tracker.ChangeVersionInput{
				HeadSHA:   headSHA,
				BaseSHA:   strings.Repeat("a", 40),
				RunID:     "run_1",
				AttemptID: "att_prior",
				PolicyID:  "policy_1",
				Source: &tracker.ChangeSource{
					Format:  "git-bundle",
					BaseSHA: strings.Repeat("a", 40),
					HeadSHA: headSHA,
				},
				Validation: &gate.CommandResult{
					Command:  "true",
					ExitCode: 0,
					HeadSHA:  headSHA,
					TreeSHA:  "tree_1",
				},
			},
		}
		version.Policy.ID = version.PolicyID
		version.Policy.Gates.AutomatedReview = gate.AutomatedReviewRequired
		version.Policy.Gates.Validator = true
		reviewRecovery := tracker.NativeRecovery{
			Lease: tracker.NativeLease{
				ID:           "lease_restored_review",
				FencingToken: 11,
				PolicyID:     "policy_1",
			},
			Issue: tracker.NativeIssue{
				NativeReference: tracker.NativeReference{
					WorkItemID: "native",
					Revision:   1,
				},
			},
			Change: &tracker.NativeChangeReference{
				ChangeID:  "chg_1",
				VersionID: "version_1",
				HeadSHA:   headSHA,
			},
			ChangeDetail: &tracker.ChangeDetail{
				Change: tracker.ChangeRequest{
					ID:             "chg_1",
					CurrentVersion: "version_1",
				},
				Versions: []tracker.ChangeVersion{version},
			},
			Attempts: []tracker.NativeAttempt{
				{
					Status: "interrupted",
					NativeRunData: tracker.NativeRunData{
						RunID:          "run_1",
						AttemptID:      "att_prior",
						PolicyID:       "policy_1",
						CompletionBody: "Recorded implementation.\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```",
						Disposition: &tracker.NativeDisposition{
							Status: "complete",
						},
						Finalization: &tracker.NativeFinalization{
							Changed:   true,
							Reviewed:  false,
							ChangeID:  "chg_1",
							VersionID: "version_1",
							HeadSHA:   headSHA,
						},
					},
				},
			},
		}

		reviewExec := &postImplActivityExecution{
			headSHA:         headSHA,
			recoveredSource: workspace.ChangeSource{Version: version, VerifiedGit: true},
		}
		reviewExec.recovery = reviewRecovery

		var reviewGateObs tracker.NativeRuntimeObservation
		reviewWS := &postImplActivityWorkspace{
			completedExecutionWorkspace: completedExecutionWorkspace{
				retainedExecutionWorkspace: retainedExecutionWorkspace{
					fakeWorkspaceBackend: &fakeWorkspaceBackend{
						info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"},
						recoveryStates: []workspace.RecoveryState{
							{HeadSHA: headSHA, WorkspaceFingerprint: "restored-review-digest"},
						},
					},
				},
				onValidation: func() {
					if reviewGateObs.Phase == "" {
						reviewGateObs = reviewExec.waitForObservation(t, func(obs tracker.NativeRuntimeObservation) bool {
							return obs.Phase == "finalizing"
						})
						advanceReviewNow(2 * time.Minute)
					}
				},
			},
		}
		var unexpectedImpl bool
		reviewBackend := &postImplActivityBackend{
			onTurn: func(_ int, emit func(AgentUpdate) error) error {
				if reviewExec.lastObservation().Phase == "implementation" {
					reviewNowMu.Lock()
					unexpectedImpl = true
					reviewNowMu.Unlock()
					return errors.New("unexpected implementation turn during restored review")
				}
				advanceReviewNow(2 * time.Minute)
				if err := emit(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: `{"verdict":"pass","score":1.0,"summary":"Passed","criteria_evidence":[]}`}); err != nil {
					return err
				}
				return emit(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
			},
		}

		reviewRunner, err := NewRunner(Dependencies{
			ProcessSource: emptyProcessSource,
			Now:           readReviewNow,
			Store:         &fakeSessionStore{sessionID: 1},
			Workflow: config.Workflow{Config: config.Config{Gate: gate.Config{
				Run:             "true",
				AutomatedReview: gate.AutomatedReviewRequired,
				Validator:       gate.ValidatorConfig{Enabled: true},
			}}},
			Workspace:    reviewWS,
			AgentBackend: reviewBackend,
		})
		if err != nil {
			t.Fatal(err)
		}

		_, err = reviewRunner.Run(t.Context(), RunRequest{
			Execution:            reviewExec,
			Issue:                connector.Issue{ID: "native", Identifier: "native#1", State: "In Progress"},
			Mode:                 RunModeImplement,
			WorkAttemptID:        43,
			Generation:           4,
			DeferExecutionFinish: true,
		})
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		if unexpectedImpl || reviewBackend.turns != 2 {
			t.Fatalf("provider turns = %d (unexpectedImpl=%v), want 2 (review + validation only)", reviewBackend.turns, unexpectedImpl)
		}
		if reviewWS.finalizationCalls != 0 {
			t.Fatalf("FinalizeNativeWork calls = %d, want 0 for reviewOnly recovery", reviewWS.finalizationCalls)
		}
		if reviewExec.sourceValidations != 1 {
			t.Fatalf("source validations = %d, want 1 when no reusable validation step exists", reviewExec.sourceValidations)
		}
		if reviewGateObs.Phase != "finalizing" {
			t.Fatalf("during restored review RunReviewCommand: runtime = %+v, want phase=finalizing", reviewGateObs)
		}
	})
}
