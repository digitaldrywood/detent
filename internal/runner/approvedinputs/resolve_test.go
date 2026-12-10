package approvedinputs

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/budget"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/knowledge"
	"github.com/digitaldrywood/detent/internal/runner/prompt"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
)

func TestMain(m *testing.M) {
	testenv.ClearGitEnvironment()
	os.Exit(m.Run())
}

func TestResolvePinnedRevisionCleanVsConflictingWorkspaces(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	originDir := filepath.Join(t.TempDir(), "origin.git")
	seedDir := filepath.Join(t.TempDir(), "seed")
	runTestGit(t, originDir, "init", "--bare", "-b", "main")
	runTestGit(t, seedDir, "init", "-b", "main")
	runTestGit(t, seedDir, "config", "user.email", "test@example.com")
	runTestGit(t, seedDir, "config", "user.name", "Test")

	approvedKnowledge := "Approved team knowledge from pinned revision.\n"
	approvedSkill := "---\nname: team-review\ndescription: Approved team review skill\nwhen_to_use: Always on review\n---\nFollow approved checklist.\n"
	approvedLessons := "- Always verify pinned inputs.\n"
	approvedPricing := "models:\n  gpt-5-codex:\n    usd_per_input_token: 0.002\n    usd_per_cached_input_token: 0.0002\n    usd_per_output_token: 0.02\n"

	writeTestFile(t, seedDir, "docs/knowledge.md", approvedKnowledge)
	writeTestFile(t, seedDir, ".detent/skills/team-review.md", approvedSkill)
	writeTestFile(t, seedDir, ".detent/lessons.md", approvedLessons)
	writeTestFile(t, seedDir, "config/pricing.yaml", approvedPricing)
	detentYAML := "schema: 1\ntracker:\n  kind: hub_native\n  repository: example-org/example-project\nagent:\n  lessons:\n    enabled: true\n    path: .detent/lessons.md\n  knowledge:\n    enabled: true\n    sources:\n      - name: Team\n        path: docs/knowledge.md\n      - name: HostOnly\n        path: /host/only/knowledge.md\n  skills:\n    enabled: true\n    path: .detent/skills\nbudget:\n  pricing_path: config/pricing.yaml\n"
	writeTestFile(t, seedDir, "detent.yaml", detentYAML)
	writeTestFile(t, seedDir, "WORKFLOW.md", "Run the assigned issue.\n")

	runTestGit(t, seedDir, "add", ".")
	runTestGit(t, seedDir, "commit", "-m", "chore: pin approved inputs")
	pinnedRev := strings.TrimSpace(runTestGit(t, seedDir, "rev-parse", "HEAD"))
	runTestGit(t, seedDir, "remote", "add", "origin", originDir)
	runTestGit(t, seedDir, "push", "-u", "origin", "main")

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
	runTestGit(t, filepath.Dir(cleanWorkspace), "clone", originDir, cleanWorkspace)
	cleanWorkflow, err := config.ApplyExecutionConfiguration(config.Workflow{Config: config.Default()}, descriptor, execution)
	if err != nil {
		t.Fatalf("ApplyExecutionConfiguration(clean) error = %v", err)
	}

	conflictingWorkspace := filepath.Join(t.TempDir(), "conflicting")
	runTestGit(t, filepath.Dir(conflictingWorkspace), "clone", originDir, conflictingWorkspace)
	runTestGit(t, conflictingWorkspace, "config", "user.email", "test@example.com")
	runTestGit(t, conflictingWorkspace, "config", "user.name", "Test")
	writeTestFile(t, conflictingWorkspace, "docs/knowledge.md", "CONFLICTING LOCAL KNOWLEDGE\n")
	writeTestFile(t, conflictingWorkspace, ".detent/skills/team-review.md", "---\nname: team-review\ndescription: Conflicting skill\nwhen_to_use: Conflicting\n---\nConflicting body.\n")
	writeTestFile(t, conflictingWorkspace, ".detent/skills/unapproved.md", "---\nname: unapproved\ndescription: Unapproved local skill\nwhen_to_use: Never\n---\nUnapproved.\n")
	writeTestFile(t, conflictingWorkspace, ".detent/lessons.md", "CONFLICTING LOCAL LESSONS\n")
	writeTestFile(t, conflictingWorkspace, "config/pricing.yaml", "models:\n  gpt-5-codex:\n    usd_per_input_token: 9.99\n    usd_per_cached_input_token: 9.99\n    usd_per_output_token: 9.99\n")
	runTestGit(t, conflictingWorkspace, "checkout", "-b", "spoof-replace")
	runTestGit(t, conflictingWorkspace, "add", ".")
	runTestGit(t, conflictingWorkspace, "commit", "-m", "chore: spoofed replacement commit")
	spoofedRev := strings.TrimSpace(runTestGit(t, conflictingWorkspace, "rev-parse", "HEAD"))
	runTestGit(t, conflictingWorkspace, "checkout", "main")
	runTestGit(t, conflictingWorkspace, "replace", pinnedRev, spoofedRev)
	runTestGit(t, conflictingWorkspace, "config", "--local", "core.fsyncObjectFiles", "true")
	writeTestFile(t, conflictingWorkspace, "docs/knowledge.md", "CONFLICTING LOCAL KNOWLEDGE\n")
	writeTestFile(t, conflictingWorkspace, ".detent/skills/team-review.md", "---\nname: team-review\ndescription: Conflicting skill\nwhen_to_use: Conflicting\n---\nConflicting body.\n")
	writeTestFile(t, conflictingWorkspace, ".detent/skills/unapproved.md", "---\nname: unapproved\ndescription: Unapproved local skill\nwhen_to_use: Never\n---\nUnapproved.\n")
	writeTestFile(t, conflictingWorkspace, ".detent/lessons.md", "CONFLICTING LOCAL LESSONS\n")
	writeTestFile(t, conflictingWorkspace, "config/pricing.yaml", "models:\n  gpt-5-codex:\n    usd_per_input_token: 9.99\n    usd_per_cached_input_token: 9.99\n    usd_per_output_token: 9.99\n")

	conflictingLocal := config.Workflow{Config: config.Default()}
	conflictingLocal.Config.Agent.Lessons.Path = "/host/conflicting-lessons.md"
	conflictingLocal.Config.Agent.Knowledge.Sources = []config.KnowledgeSource{{Name: "Conflict", Path: "/host/conflicting-knowledge.md"}}
	conflictingLocal.Config.Agent.Skills.Path = "other/skills"
	conflictingLocal.Config.Budget.PricingPath = "/host/conflicting-pricing.yaml"
	conflictingWorkflow, err := config.ApplyExecutionConfiguration(conflictingLocal, descriptor, execution)
	if err != nil {
		t.Fatalf("ApplyExecutionConfiguration(conflicting) error = %v", err)
	}

	cleanInputs, err := Resolve(ctx, cleanWorkspace, cleanWorkflow)
	if err != nil {
		t.Fatalf("Resolve(clean) error = %v", err)
	}
	conflictingInputs, err := Resolve(ctx, conflictingWorkspace, conflictingWorkflow)
	if err != nil {
		t.Fatalf("Resolve(conflicting) error = %v", err)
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
	opts := prompt.PromptOptions{
		WorkspacePath: conflictingWorkspace,
	}
	conflictingInputs.ApplyPromptOptions(&opts)
	rendered, err := prompt.BuildPrompt(conflictingWorkflow, connector.Issue{
		ID:         "wi_test",
		Identifier: "example-org/example-project#1",
		Title:      "Verify approved inputs",
	}, opts)
	if err != nil {
		t.Fatalf("BuildPrompt() error = %v", err)
	}
	for _, want := range []string{
		"Approved team knowledge from pinned revision.",
		"Follow approved checklist.",
		"- Always verify pinned inputs.",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered prompt missing %q: %q", want, rendered)
		}
	}
	for _, unwanted := range []string{"CONFLICTING", "Conflicting body.", "Unapproved."} {
		if strings.Contains(rendered, unwanted) {
			t.Fatalf("rendered prompt leaked %q: %q", unwanted, rendered)
		}
	}
}

func TestResolveMissingRequiredInputsAndDefaults(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	repo := filepath.Join(t.TempDir(), "repo")
	runTestGit(t, repo, "init", "-b", "main")
	runTestGit(t, repo, "config", "user.email", "test@example.com")
	runTestGit(t, repo, "config", "user.name", "Test")
	writeTestFile(t, repo, "README.md", "hello\n")
	writeTestFile(t, repo, "config/bad-pricing.yaml", "models: [not: valid: yaml\n")
	runTestGit(t, repo, "add", ".")
	runTestGit(t, repo, "commit", "-m", "init")
	pinnedRev := strings.TrimSpace(runTestGit(t, repo, "rev-parse", "HEAD"))

	defaultWorkflow := config.Workflow{Config: config.Default()}
	defaultWorkflow.Config.Tracker.Kind = config.TrackerHubNative
	defaultWorkflow.Definition.Revision = pinnedRev
	resolved, err := Resolve(ctx, repo, defaultWorkflow)
	if err != nil {
		t.Fatalf("Resolve(defaults) error = %v", err)
	}
	if resolved.Pricing != nil {
		t.Fatalf("default pricing path should preserve built-in pricing default (nil override), got %+v", resolved.Pricing)
	}
	if len(resolved.Skills.Skills) != 0 || len(resolved.SkillBytes) != 0 {
		t.Fatalf("Resolve(defaults with absent .detent/skills) = %+v, want empty skills", resolved.Skills)
	}

	unavailableDefault := defaultWorkflow
	unavailableDefault.Definition.Revision = strings.Repeat("b", 40)
	if _, err := Resolve(ctx, repo, unavailableDefault); err == nil {
		t.Fatalf("Resolve(defaults with unavailable revision) = nil, want revision error")
	} else {
		var inputErr *Error
		if !errors.As(err, &inputErr) {
			t.Fatalf("error type = %T, want *Error (%v)", err, err)
		}
		if inputErr.Kind != "revision" || inputErr.Revision != unavailableDefault.Definition.Revision {
			t.Fatalf("Error = %+v, want kind=revision revision=%q", inputErr, unavailableDefault.Definition.Revision)
		}
		failure := inputErr.NativeTerminalFailure()
		if failure.ErrorClass != "issue_configuration" || failure.Stage != "pre_provider" {
			t.Fatalf("NativeTerminalFailure = %+v, want issue_configuration / pre_provider", failure)
		}
	}

	writeTestFile(t, repo, "README.md", "CONFLICTING LOCAL README\n")
	writeTestFile(t, repo, ".detent/lessons.md", "CONFLICTING LOCAL LESSONS\n")
	writeTestFile(t, repo, ".detent/skills/local.md", "---\nname: local-only\ndescription: Local skill\nwhen_to_use: Never\n---\nLOCAL SKILL\n")
	writeTestFile(t, repo, "custom/skills/local.md", "---\nname: custom-local\ndescription: Custom local skill\nwhen_to_use: Never\n---\nCUSTOM LOCAL SKILL\n")
	writeTestFile(t, repo, "config/local-pricing.yaml", "models:\n  gpt-5-codex:\n    usd_per_input_token: 9.0\n    usd_per_cached_input_token: 9.0\n    usd_per_output_token: 9.0\n")

	unpinnedDefault := config.Workflow{Config: config.Default(), SourceHash: strings.Repeat("a", 64)}
	unpinnedDefault.Config.Tracker.Kind = config.TrackerHubNative
	unpinnedDefault.Definition.Revision = unpinnedDefault.SourceHash
	unpinnedDefaultResolved, err := Resolve(ctx, repo, unpinnedDefault)
	if err != nil {
		t.Fatalf("Resolve(unpinned defaults) error = %v", err)
	}
	if len(unpinnedDefaultResolved.Skills.Skills) != 0 || len(unpinnedDefaultResolved.SkillBytes) != 0 {
		t.Fatalf("Resolve(unpinned defaults) leaked local skills: %+v", unpinnedDefaultResolved)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*config.Workflow)
	}{
		{
			name: "unpinned required knowledge rejects conflicting local bytes",
			mutate: func(w *config.Workflow) {
				w.Config.Agent.Knowledge = config.Knowledge{
					Enabled: true,
					Sources: []config.KnowledgeSource{{Name: "Readme", Path: "README.md"}},
				}
			},
		},
		{
			name: "unpinned required lessons rejects conflicting local bytes",
			mutate: func(w *config.Workflow) {
				w.Config.Agent.Lessons = config.Lessons{Enabled: true, Path: ".detent/lessons.md"}
			},
		},
		{
			name: "unpinned custom skills rejects conflicting local bytes",
			mutate: func(w *config.Workflow) {
				w.Config.Agent.Skills = config.Skills{Enabled: true, Path: "custom/skills"}
			},
		},
		{
			name: "unpinned custom pricing rejects conflicting local bytes",
			mutate: func(w *config.Workflow) {
				w.Config.Budget.PricingPath = "config/local-pricing.yaml"
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := unpinnedDefault
			tc.mutate(&w)
			_, err := Resolve(ctx, repo, w)
			if err == nil {
				t.Fatalf("Resolve(%s) = nil, want revision error", tc.name)
			}
			var inputErr *Error
			if !errors.As(err, &inputErr) {
				t.Fatalf("error type = %T, want *Error (%v)", err, err)
			}
			if inputErr.Kind != "revision" {
				t.Fatalf("Error.Kind = %q, want revision", inputErr.Kind)
			}
			failure := inputErr.NativeTerminalFailure()
			if failure.ErrorClass != "issue_configuration" || failure.Stage != "pre_provider" || !strings.Contains(failure.Error, "approved revision input unavailable") {
				t.Fatalf("NativeTerminalFailure = %+v, want issue_configuration / pre_provider for revision", failure)
			}
		})
	}

	for _, tc := range []struct {
		name     string
		mutate   func(*config.Workflow)
		wantKind string
	}{
		{
			name: "missing knowledge source cannot select a different file through Git pathspec syntax",
			mutate: func(w *config.Workflow) {
				w.Config.Agent.Knowledge = config.Knowledge{
					Enabled: true,
					Sources: []config.KnowledgeSource{{Name: "Missing", Path: ":README.md"}},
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
			_, err := Resolve(ctx, repo, w)
			if err == nil {
				t.Fatalf("Resolve(%s) = nil, want error", tc.name)
			}
			var inputErr *Error
			if !errors.As(err, &inputErr) {
				t.Fatalf("error type = %T, want *Error (%v)", err, err)
			}
			if inputErr.Kind != tc.wantKind {
				t.Fatalf("Error.Kind = %q, want %q", inputErr.Kind, tc.wantKind)
			}
			failure := inputErr.NativeTerminalFailure()
			if failure.ErrorClass != "issue_configuration" || failure.Stage != "pre_provider" || !strings.Contains(failure.Error, "approved "+tc.wantKind+" input unavailable") {
				t.Fatalf("NativeTerminalFailure = %+v, want issue_configuration / pre_provider for %s", failure, tc.wantKind)
			}
		})
	}
}

func runTestGit(t *testing.T, dir string, args ...string) string {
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

func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
