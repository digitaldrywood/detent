package runner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/budget"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/knowledge"
	"github.com/digitaldrywood/detent/internal/runner/prompt"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestResolveApprovedInputsPinnedRevisionCleanVsConflictingWorkspaces(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	originDir := filepath.Join(t.TempDir(), "origin.git")
	seedDir := filepath.Join(t.TempDir(), "seed")
	runApprovedInputGit(t, "", "init", "--bare", "-b", "main", originDir)
	runApprovedInputGit(t, "", "init", "-b", "main", seedDir)
	runApprovedInputGit(t, seedDir, "config", "user.email", "test@example.com")
	runApprovedInputGit(t, seedDir, "config", "user.name", "Test")

	approvedKnowledge := "Approved team knowledge from pinned revision.\n"
	approvedSkill := "---\nname: team-review\ndescription: Approved team review skill\nwhen_to_use: Always on review\n---\nFollow approved checklist.\n"
	approvedLessons := "- Always verify pinned inputs.\n"
	approvedPricing := "models:\n  gpt-5-codex:\n    usd_per_input_token: 0.002\n    usd_per_cached_input_token: 0.0002\n    usd_per_output_token: 0.02\n"

	writeApprovedInputFile(t, seedDir, "docs/knowledge.md", approvedKnowledge)
	writeApprovedInputFile(t, seedDir, ".detent/skills/team-review.md", approvedSkill)
	writeApprovedInputFile(t, seedDir, ".detent/lessons.md", approvedLessons)
	writeApprovedInputFile(t, seedDir, "config/pricing.yaml", approvedPricing)
	detentYAML := "schema: 1\ntracker:\n  kind: hub_native\n  repository: example-org/example-project\nagent:\n  lessons:\n    enabled: true\n    path: .detent/lessons.md\n  knowledge:\n    enabled: true\n    sources:\n      - name: Team\n        path: docs/knowledge.md\n      - name: HostOnly\n        path: /host/only/knowledge.md\n  skills:\n    enabled: true\n    path: .detent/skills\nbudget:\n  pricing_path: config/pricing.yaml\n"
	writeApprovedInputFile(t, seedDir, "detent.yaml", detentYAML)
	writeApprovedInputFile(t, seedDir, "WORKFLOW.md", "Run the assigned issue.\n")

	runApprovedInputGit(t, seedDir, "add", ".")
	runApprovedInputGit(t, seedDir, "commit", "-m", "chore: pin approved inputs")
	pinnedRev := strings.TrimSpace(runApprovedInputGit(t, seedDir, "rev-parse", "HEAD"))
	runApprovedInputGit(t, seedDir, "remote", "add", "origin", originDir)
	runApprovedInputGit(t, seedDir, "push", "-u", "origin", "main")

	parsed, err := config.ParseProjectDefinition(config.ProjectDefinitionSources{
		Workflow:     []byte("Run the assigned issue.\n"),
		Config:       []byte(detentYAML),
		HasConfig:    true,
		WorkflowPath: pinnedRev + ":WORKFLOW.md",
		ConfigPath:   pinnedRev + ":detent.yaml",
	})
	if err != nil {
		t.Fatalf("ParseProjectDefinition() error = %v", err)
	}
	parsed.Definition.Revision = pinnedRev
	descriptor, err := config.ResolvePolicy(parsed)
	if err != nil {
		t.Fatalf("ResolvePolicy() error = %v", err)
	}
	selection := config.ResolveCloudModelSelection(config.ModelSelection{}, config.ModelSelection{})
	resolvedPolicy, err := config.ResolveNativePolicy(descriptor)
	if err != nil {
		t.Fatalf("ResolveNativePolicy() error = %v", err)
	}
	sharedWorkflow, err := resolvedPolicy.Workflow()
	if err != nil {
		t.Fatalf("resolvedPolicy.Workflow() error = %v", err)
	}
	execution, err := config.NewExecutionConfiguration(sharedWorkflow, descriptor, selection)
	if err != nil {
		t.Fatalf("NewExecutionConfiguration() error = %v", err)
	}

	cleanWorkspace := filepath.Join(t.TempDir(), "clean")
	runApprovedInputGit(t, "", "clone", originDir, cleanWorkspace)
	cleanWorkflow, err := config.ApplyExecutionConfiguration(config.Workflow{Config: config.Default()}, descriptor, execution)
	if err != nil {
		t.Fatalf("ApplyExecutionConfiguration(clean) error = %v", err)
	}

	conflictingWorkspace := filepath.Join(t.TempDir(), "conflicting")
	runApprovedInputGit(t, "", "clone", originDir, conflictingWorkspace)
	writeApprovedInputFile(t, conflictingWorkspace, "docs/knowledge.md", "CONFLICTING LOCAL KNOWLEDGE\n")
	writeApprovedInputFile(t, conflictingWorkspace, ".detent/skills/team-review.md", "---\nname: team-review\ndescription: Conflicting skill\nwhen_to_use: Conflicting\n---\nConflicting body.\n")
	writeApprovedInputFile(t, conflictingWorkspace, ".detent/skills/unapproved.md", "---\nname: unapproved\ndescription: Unapproved local skill\nwhen_to_use: Never\n---\nUnapproved.\n")
	writeApprovedInputFile(t, conflictingWorkspace, ".detent/lessons.md", "CONFLICTING LOCAL LESSONS\n")
	writeApprovedInputFile(t, conflictingWorkspace, "config/pricing.yaml", "models:\n  gpt-5-codex:\n    usd_per_input_token: 9.99\n    usd_per_cached_input_token: 9.99\n    usd_per_output_token: 9.99\n")

	conflictingLocal := config.Workflow{Config: config.Default()}
	conflictingLocal.Config.Agent.Lessons.Path = "/host/conflicting-lessons.md"
	conflictingLocal.Config.Agent.Knowledge.Sources = []config.KnowledgeSource{{Name: "Conflict", Path: "/host/conflicting-knowledge.md"}}
	conflictingLocal.Config.Agent.Skills.Path = "other/skills"
	conflictingLocal.Config.Budget.PricingPath = "/host/conflicting-pricing.yaml"
	conflictingWorkflow, err := config.ApplyExecutionConfiguration(conflictingLocal, descriptor, execution)
	if err != nil {
		t.Fatalf("ApplyExecutionConfiguration(conflicting) error = %v", err)
	}

	cleanInputs, err := ResolveApprovedInputs(ctx, cleanWorkspace, cleanWorkflow)
	if err != nil {
		t.Fatalf("ResolveApprovedInputs(clean) error = %v", err)
	}
	conflictingInputs, err := ResolveApprovedInputs(ctx, conflictingWorkspace, conflictingWorkflow)
	if err != nil {
		t.Fatalf("ResolveApprovedInputs(conflicting) error = %v", err)
	}

	if !reflect.DeepEqual(cleanInputs.Knowledge, conflictingInputs.Knowledge) {
		t.Fatalf("knowledge mismatch:\nclean=%+v\nconflicting=%+v", cleanInputs.Knowledge, conflictingInputs.Knowledge)
	}
	if len(cleanInputs.Knowledge) != 1 || cleanInputs.Knowledge[0].Content != approvedKnowledge {
		t.Fatalf("knowledge content = %+v, want %q", cleanInputs.Knowledge, approvedKnowledge)
	}
	if !reflect.DeepEqual(cleanInputs.SkillBytes, conflictingInputs.SkillBytes) || !reflect.DeepEqual(cleanInputs.Skills, conflictingInputs.Skills) {
		t.Fatalf("skills mismatch:\nclean=%+v\nconflicting=%+v", cleanInputs.Skills, conflictingInputs.Skills)
	}
	if len(cleanInputs.Skills.Skills) != 1 || cleanInputs.Skills.Skills[0].Name != "team-review" || string(cleanInputs.SkillBytes[".detent/skills/team-review.md"]) != approvedSkill {
		t.Fatalf("skills = %+v, bytes = %v", cleanInputs.Skills, cleanInputs.SkillBytes)
	}
	if !bytes.Equal(cleanInputs.Lessons, conflictingInputs.Lessons) || string(cleanInputs.Lessons) != approvedLessons {
		t.Fatalf("lessons = %q / %q, want %q", cleanInputs.Lessons, conflictingInputs.Lessons, approvedLessons)
	}
	if !bytes.Equal(cleanInputs.PricingBytes, conflictingInputs.PricingBytes) || string(cleanInputs.PricingBytes) != approvedPricing {
		t.Fatalf("pricing bytes mismatch")
	}

	cleanPrice, okClean := cleanInputs.Pricing.Lookup("gpt-5-codex")
	conflictingPrice, okConflict := conflictingInputs.Pricing.Lookup("gpt-5-codex")
	if !okClean || !okConflict || cleanPrice != conflictingPrice {
		t.Fatalf("custom price mismatch: clean=%+v (%t), conflicting=%+v (%t)", cleanPrice, okClean, conflictingPrice, okConflict)
	}
	wantPrice := budget.ModelPricing{USDPerInputToken: 0.002, USDPerCachedInputToken: 0.0002, USDPerOutputToken: 0.02}
	if cleanPrice != wantPrice {
		t.Fatalf("custom price = %+v, want %+v", cleanPrice, wantPrice)
	}

	cleanBlock := knowledge.BuildBlockFromResolved(cleanInputs.Knowledge, knowledge.Options{MaxBytes: cleanWorkflow.Config.Agent.Knowledge.MaxBytes})
	conflictingBlock := knowledge.BuildBlockFromResolved(conflictingInputs.Knowledge, knowledge.Options{MaxBytes: conflictingWorkflow.Config.Agent.Knowledge.MaxBytes})
	if cleanBlock != conflictingBlock || !strings.Contains(cleanBlock, "Approved team knowledge from pinned revision.") || strings.Contains(cleanBlock, "CONFLICTING") {
		t.Fatalf("rendered knowledge block mismatch:\nclean=%q\nconflicting=%q", cleanBlock, conflictingBlock)
	}
	rendered, err := prompt.BuildPrompt(conflictingWorkflow, testApprovedInputIssue(), prompt.PromptOptions{
		WorkspacePath:        conflictingWorkspace,
		UseResolvedKnowledge: true,
		ResolvedKnowledge:    conflictingInputs.Knowledge,
	})
	if err != nil {
		t.Fatalf("BuildPrompt() error = %v", err)
	}
	if !strings.Contains(rendered, "Approved team knowledge from pinned revision.") || strings.Contains(rendered, "CONFLICTING") {
		t.Fatalf("rendered prompt leaked conflicting knowledge: %q", rendered)
	}
}

func TestResolveApprovedInputsMissingRequiredInputsAndDefaults(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	repo := filepath.Join(t.TempDir(), "repo")
	runApprovedInputGit(t, "", "init", "-b", "main", repo)
	runApprovedInputGit(t, repo, "config", "user.email", "test@example.com")
	runApprovedInputGit(t, repo, "config", "user.name", "Test")
	writeApprovedInputFile(t, repo, "README.md", "hello\n")
	writeApprovedInputFile(t, repo, "config/bad-pricing.yaml", "models: [not: valid: yaml\n")
	runApprovedInputGit(t, repo, "add", ".")
	runApprovedInputGit(t, repo, "commit", "-m", "init")
	pinnedRev := strings.TrimSpace(runApprovedInputGit(t, repo, "rev-parse", "HEAD"))

	defaultWorkflow := config.Workflow{Config: config.Default()}
	defaultWorkflow.Config.Tracker.Kind = config.TrackerHubNative
	defaultWorkflow.Definition.Revision = pinnedRev
	resolved, err := ResolveApprovedInputs(ctx, repo, defaultWorkflow)
	if err != nil {
		t.Fatalf("ResolveApprovedInputs(defaults) error = %v", err)
	}
	if resolved.Pricing != nil {
		t.Fatalf("default pricing path should preserve built-in pricing default (nil override), got %+v", resolved.Pricing)
	}

	unpinnedHashWorkflow := config.Workflow{Config: config.Default(), SourceHash: strings.Repeat("a", 64)}
	unpinnedHashWorkflow.Config.Tracker.Kind = config.TrackerHubNative
	unpinnedHashWorkflow.Definition.Revision = unpinnedHashWorkflow.SourceHash
	unpinnedHashWorkflow.Config.Agent.Knowledge = config.Knowledge{
		Enabled: true,
		Sources: []config.KnowledgeSource{{Name: "Readme", Path: "README.md"}},
	}
	unpinnedResolved, err := ResolveApprovedInputs(ctx, repo, unpinnedHashWorkflow)
	if err != nil {
		t.Fatalf("ResolveApprovedInputs(unpinned source hash) error = %v", err)
	}
	if unpinnedResolved.Revision != "" || len(unpinnedResolved.Knowledge) != 1 || unpinnedResolved.Knowledge[0].Content != "hello\n" {
		t.Fatalf("ResolveApprovedInputs(unpinned source hash) = %+v", unpinnedResolved)
	}

	for _, tc := range []struct {
		name     string
		mutate   func(*config.Workflow)
		wantKind string
	}{
		{
			name: "missing knowledge source",
			mutate: func(w *config.Workflow) {
				w.Config.Agent.Knowledge = config.Knowledge{
					Enabled: true,
					Sources: []config.KnowledgeSource{{Name: "Missing", Path: "docs/missing.md"}},
				}
			},
			wantKind: "knowledge",
		},
		{
			name: "missing lessons file",
			mutate: func(w *config.Workflow) {
				w.Config.Agent.Lessons = config.Lessons{Enabled: true, Path: ".detent/lessons.md"}
			},
			wantKind: "lessons",
		},
		{
			name: "missing custom skills directory",
			mutate: func(w *config.Workflow) {
				w.Config.Agent.Skills = config.Skills{Enabled: true, Path: "custom/skills"}
			},
			wantKind: "skills",
		},
		{
			name: "missing custom pricing file",
			mutate: func(w *config.Workflow) {
				w.Config.Budget.PricingPath = "config/missing-pricing.yaml"
			},
			wantKind: "pricing",
		},
		{
			name: "invalid custom pricing yaml",
			mutate: func(w *config.Workflow) {
				w.Config.Budget.PricingPath = "config/bad-pricing.yaml"
			},
			wantKind: "pricing",
		},
		{
			name: "host absolute pricing path rejected",
			mutate: func(w *config.Workflow) {
				w.Config.Budget.PricingPath = "/etc/host-pricing.yaml"
			},
			wantKind: "pricing",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := defaultWorkflow
			tc.mutate(&w)
			_, err := ResolveApprovedInputs(ctx, repo, w)
			if err == nil {
				t.Fatalf("ResolveApprovedInputs(%s) = nil, want error", tc.name)
			}
			var inputErr *ApprovedInputError
			if !errors.As(err, &inputErr) {
				t.Fatalf("error type = %T, want *ApprovedInputError (%v)", err, err)
			}
			if inputErr.Kind != tc.wantKind {
				t.Fatalf("ApprovedInputError.Kind = %q, want %q", inputErr.Kind, tc.wantKind)
			}
			failure := nativeTerminalFailure(err, testFixedTime(), false)
			if failure == nil || failure.ErrorClass != "issue_configuration" || failure.Stage != "pre_provider" || !strings.Contains(failure.Error, "approved "+tc.wantKind+" input unavailable") {
				t.Fatalf("nativeTerminalFailure = %+v, want issue_configuration / pre_provider for %s", failure, tc.wantKind)
			}
		})
	}
}

func runApprovedInputGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmdArgs := args
	if dir != "" {
		cmdArgs = append([]string{"-C", dir}, args...)
	}
	cmd := exec.CommandContext(t.Context(), "git", cmdArgs...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return string(out)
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

func testApprovedInputIssue() connector.Issue {
	return connector.Issue{
		ID:         "wi_test",
		Identifier: "example-org/example-project#1",
		Title:      "Verify approved inputs",
	}
}

func testFixedTime() time.Time {
	return time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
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

func TestRunnerRunApprovedInputsCleanVsConflictingAndMissing(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	originDir := filepath.Join(t.TempDir(), "origin.git")
	seedDir := filepath.Join(t.TempDir(), "seed")
	runApprovedInputGit(t, "", "init", "--bare", "-b", "main", originDir)
	runApprovedInputGit(t, "", "init", "-b", "main", seedDir)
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
	runApprovedInputGit(t, "", "clone", originDir, cleanSource)
	conflictingSource := filepath.Join(t.TempDir(), "conflicting-source")
	runApprovedInputGit(t, "", "clone", originDir, conflictingSource)
	writeApprovedInputFile(t, conflictingSource, "docs/knowledge.md", "CONFLICTING LOCAL KNOWLEDGE\n")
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
			Issue:     testApprovedInputIssue(),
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
		if !strings.Contains(p, "Approved pinned knowledge.") {
			t.Fatalf("%s prompt missing approved knowledge: %q", label, p)
		}
		if strings.Contains(p, "CONFLICTING LOCAL KNOWLEDGE") {
			t.Fatalf("%s prompt leaked conflicting knowledge: %q", label, p)
		}
	}
	if math.Abs(cleanCost-1.002) > 0.0001 || math.Abs(conflictingCost-cleanCost) > 0.0001 {
		t.Fatalf("Runner.Run TokenUSD mismatch: clean=%.6f, conflicting=%.6f, want 1.002", cleanCost, conflictingCost)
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
	missingIssue := testApprovedInputIssue()
	missingIssue.ID = "wi_missing"
	missingIssue.Identifier = "example-org/example-project#2"
	_, err = r.Run(ctx, RunRequest{
		ProjectID: "example-project",
		Issue:     missingIssue,
		Mode:      RunModeImplement,
	})
	if err == nil {
		t.Fatal("Runner.Run(missing pricing) = nil, want error")
	}
	if missingBackend.calls != 0 {
		t.Fatalf("missingBackend.calls = %d, want 0", missingBackend.calls)
	}
	failure := nativeTerminalFailure(err, testFixedTime(), false)
	if failure == nil || failure.ErrorClass != "issue_configuration" || failure.Stage != "pre_provider" || !strings.Contains(failure.Error, "approved pricing input unavailable") {
		t.Fatalf("Hub-readable failure = %+v, want issue_configuration / pre_provider", failure)
	}
}
