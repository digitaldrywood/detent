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
	"testing"

	"github.com/digitaldrywood/detent/internal/budget"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
)

type nativeStageFailureExecution struct {
	readToolTestExecution
	stage     string
	err       error
	prepared  string
	onFailure func()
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

func (e *nativeStageFailureExecution) ValidatorVersion(context.Context) (NativeValidation, error) {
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
	t.Parallel()

	ctx := t.Context()
	originDir := filepath.Join(t.TempDir(), "origin.git")
	seedDir := filepath.Join(t.TempDir(), "seed")
	runApprovedInputGit(t, originDir, "init", "--bare", "-b", "main")
	runApprovedInputGit(t, seedDir, "init", "-b", "main")
	runApprovedInputGit(t, seedDir, "config", "user.email", "test@example.com")
	runApprovedInputGit(t, seedDir, "config", "user.name", "Test")

	writeApprovedInputFile(t, seedDir, "docs/knowledge.md", "Approved pinned knowledge.\n")
	writeApprovedInputFile(t, seedDir, ".detent/skills/review.md", "---\nname: review\ndescription: Pinned skill\nwhen_to_use: Always\n---\nPinned skill.\n")
	writeApprovedInputFile(t, seedDir, ".detent/lessons.md", "- Approved lesson.\n")
	writeApprovedInputFile(t, seedDir, "config/pricing.yaml", "models:\n  gpt-5-codex:\n    usd_per_input_token: 0.002\n    usd_per_cached_input_token: 0.0002\n    usd_per_output_token: 0.02\n")
	detentYAML := "schema: 1\ntracker:\n  kind: hub_native\n  repository: example-org/example-project\nagent:\n  lessons:\n    enabled: true\n    path: .detent/lessons.md\n  knowledge:\n    enabled: true\n    sources:\n      - name: Team\n        path: docs/knowledge.md\n  skills:\n    enabled: true\n    path: .detent/skills\nbudget:\n  pricing_path: config/pricing.yaml\n"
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
	writeApprovedInputFile(t, conflictingSource, ".detent/skills/review.md", "---\nname: review\ndescription: Conflicting skill\nwhen_to_use: Conflicting\n---\nCONFLICTING LOCAL SKILL.\n")
	writeApprovedInputFile(t, conflictingSource, ".detent/skills/unapproved.md", "---\nname: unapproved\ndescription: Unapproved local skill\nwhen_to_use: Never\n---\nUNAPPROVED LOCAL SKILL.\n")
	writeApprovedInputFile(t, conflictingSource, ".detent/lessons.md", "- CONFLICTING LOCAL LESSON.\n")
	writeApprovedInputFile(t, conflictingSource, "config/pricing.yaml", "models:\n  gpt-5-codex:\n    usd_per_input_token: 9.0\n    usd_per_cached_input_token: 9.0\n    usd_per_output_token: 9.0\n")
	runApprovedInputGit(t, conflictingSource, "checkout", "-b", "spoof-replace")
	runApprovedInputGit(t, conflictingSource, "add", ".")
	runApprovedInputGit(t, conflictingSource, "commit", "-m", "chore: spoofed replacement commit")
	spoofedRev := strings.TrimSpace(runApprovedInputGit(t, conflictingSource, "rev-parse", "HEAD"))
	runApprovedInputGit(t, conflictingSource, "checkout", "main")
	runApprovedInputGit(t, conflictingSource, "replace", pinnedRev, spoofedRev)
	writeApprovedInputFile(t, conflictingSource, "docs/knowledge.md", "CONFLICTING LOCAL KNOWLEDGE\n")
	writeApprovedInputFile(t, conflictingSource, ".detent/skills/review.md", "---\nname: review\ndescription: Conflicting skill\nwhen_to_use: Conflicting\n---\nCONFLICTING LOCAL SKILL.\n")
	writeApprovedInputFile(t, conflictingSource, ".detent/skills/unapproved.md", "---\nname: unapproved\ndescription: Unapproved local skill\nwhen_to_use: Never\n---\nUNAPPROVED LOCAL SKILL.\n")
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

	runIsolated := func(t *testing.T, sourceRoot string, local config.Workflow) (string, float64) {
		t.Helper()
		wf, err := config.ApplyExecutionConfiguration(local, descriptor, execution)
		if err != nil {
			t.Fatalf("ApplyExecutionConfiguration() error = %v", err)
		}
		wf.Config.Policy = descriptor
		wf.Config.Tracker = config.Tracker{Kind: config.TrackerHubNative}
		wf.Config.Agents = config.Agents{Routes: []config.AgentRoute{{Name: "default", Backend: config.DefaultAgentBackendID, Model: "gpt-5-codex", Default: true}}}
		wf.Config.Codex = config.Codex{ApprovalPolicy: config.StringValue("never")}

		wsBackend, err := workspace.NewBackend(workspace.KindLocalGit, workspace.LocalGitOptions{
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
			t.Fatalf("Runner.Run() error = %v", err)
		}
		return backend.firstPrompt, res.TokenUSD
	}

	conflictingLocal := config.Workflow{Config: config.Default()}
	conflictingLocal.Config.Agent.Lessons.Path = "/host/conflict-lessons.md"
	conflictingLocal.Config.Agent.Knowledge.Sources = []config.KnowledgeSource{{Name: "Conflict", Path: "/host/conflict.md"}}
	conflictingLocal.Config.Agent.Skills.Path = "conflict/skills"
	conflictingLocal.Config.Budget.PricingPath = "/host/conflict-pricing.yaml"

	cleanPrompt, cleanCost := runIsolated(t, cleanSource, config.Workflow{Config: config.Default()})
	conflictingPrompt, conflictingCost := runIsolated(t, conflictingSource, conflictingLocal)

	for label, p := range map[string]string{"clean": cleanPrompt, "conflicting": conflictingPrompt} {
		for _, want := range []string{"Approved pinned knowledge.", "Pinned skill.", "- Approved lesson."} {
			if !strings.Contains(p, want) {
				t.Fatalf("%s prompt missing approved input %q: %q", label, want, p)
			}
		}
		for _, unwanted := range []string{"CONFLICTING LOCAL KNOWLEDGE", "CONFLICTING LOCAL SKILL", "UNAPPROVED LOCAL SKILL", "CONFLICTING LOCAL LESSON"} {
			if strings.Contains(p, unwanted) {
				t.Fatalf("%s prompt leaked conflicting local input %q: %q", label, unwanted, p)
			}
		}
	}
	if math.Abs(cleanCost-1.002) > 0.0001 || math.Abs(conflictingCost-cleanCost) > 0.0001 {
		t.Fatalf("Runner.Run TokenUSD mismatch: clean=%.6f, conflicting=%.6f, want 1.002", cleanCost, conflictingCost)
	}

	approvedPricingTable := budget.PricingTable{
		"gpt-5-codex": {
			USDPerInputToken:       0.002,
			USDPerCachedInputToken: 0.0002,
			USDPerOutputToken:      0.02,
		},
	}
	runBudgetAdmission := func(t *testing.T, label, sourceRoot string, startupPricing budget.PricingTable) (*BudgetRefusal, int) {
		t.Helper()
		wf, err := config.ApplyExecutionConfiguration(config.Workflow{Config: config.Default()}, descriptor, execution)
		if err != nil {
			t.Fatalf("%s ApplyExecutionConfiguration() error = %v", label, err)
		}
		wf.Config.Policy = descriptor
		wf.Config.Tracker = config.Tracker{Kind: config.TrackerHubNative}
		wf.Config.Agents = config.Agents{Routes: []config.AgentRoute{{Name: "default", Backend: config.DefaultAgentBackendID, Model: "gpt-5-codex", Default: true}}}
		wf.Config.Codex = config.Codex{ApprovalPolicy: config.StringValue("never")}
		wf.Config.Budget.BillingMode = config.BillingModeMetered
		wf.Config.Budget.Enabled = true
		wf.Config.Budget.PerIssueMaxUSD = 10.0

		wsBackend, err := workspace.NewBackend(workspace.KindLocalGit, workspace.LocalGitOptions{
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
		r, err := NewRunner(Dependencies{
			ProjectID:     "example-project",
			Workflow:      wf,
			Workspace:     wsBackend,
			AgentBackend:  backend,
			BudgetChecker: checker,
			Pricing:       startupPricing,
			Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		budgetIssue := issue
		budgetIssue.ID = "wi_budget_" + label
		budgetIssue.Identifier = "example-org/example-project#10"
		res, err := r.Run(ctx, RunRequest{
			ProjectID: "example-project",
			Issue:     budgetIssue,
			Mode:      RunModeImplement,
		})
		if err != nil {
			t.Fatalf("%s Runner.Run() error = %v", label, err)
		}
		return res.BudgetRefusal, backend.calls
	}
	cleanRefusal, cleanCalls := runBudgetAdmission(t, "clean-startup-default", cleanSource, budget.DefaultPricingTable())
	preloadedRefusal, preloadedCalls := runBudgetAdmission(t, "preloaded-startup-approved", conflictingSource, approvedPricingTable)
	if cleanRefusal == nil || preloadedRefusal == nil {
		t.Fatalf("budget refusal = clean:%+v preloaded:%+v, want both refused under approved pricing cap", cleanRefusal, preloadedRefusal)
	}
	if cleanCalls != 0 || preloadedCalls != 0 {
		t.Fatalf("provider calls after budget refusal = clean:%d preloaded:%d, want 0", cleanCalls, preloadedCalls)
	}
	if cleanRefusal.Code != string(budget.ReasonPerIssueMaxUSD) || preloadedRefusal.Code != cleanRefusal.Code {
		t.Fatalf("refusal codes = clean:%q preloaded:%q, want %q", cleanRefusal.Code, preloadedRefusal.Code, budget.ReasonPerIssueMaxUSD)
	}
	if math.Abs(cleanRefusal.ProjectedCostUSD-700.0) > 0.0001 || math.Abs(preloadedRefusal.ProjectedCostUSD-cleanRefusal.ProjectedCostUSD) > 0.0001 {
		t.Fatalf("refusal projected cost = clean:%.4f preloaded:%.4f, want 700.0", cleanRefusal.ProjectedCostUSD, preloadedRefusal.ProjectedCostUSD)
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
}
