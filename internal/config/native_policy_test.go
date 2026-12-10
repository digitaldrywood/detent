package config

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/policy"
)

func TestApplyApprovedNativePolicy(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		change func(*policy.Descriptor, map[string]json.RawMessage)
	}{
		{"stored revision", func(d *policy.Descriptor, _ map[string]json.RawMessage) {
			d.SourceRevision = strings.Repeat("b", 64)
		}},
		{"stored gate metadata", func(d *policy.Descriptor, _ map[string]json.RawMessage) {
			d.Gates.Kind = gate.KindCommand
			d.Gates.AutomatedReview = gate.AutomatedReviewOff
			d.Gates.Validator = false
			d.Gates.SecurityAudit = true
		}},
		{"unknown behavior", func(_ *policy.Descriptor, b map[string]json.RawMessage) {
			b["RetiredBehavior"] = json.RawMessage(`{"Enabled":true}`)
		}},
		{"missing behavior defaults", func(_ *policy.Descriptor, b map[string]json.RawMessage) {
			delete(b, "Gate")
		}},
		{"missing nested gate fields", func(_ *policy.Descriptor, b map[string]json.RawMessage) {
			b["Gate"] = json.RawMessage(`{"SecurityAudit":{},"Validator":{}}`)
		}},
		{"missing runner requirements", func(_ *policy.Descriptor, b map[string]json.RawMessage) {
			delete(b, "Runners")
		}},
		{"missing priority map", func(_ *policy.Descriptor, b map[string]json.RawMessage) {
			delete(b, "PriorityMap")
		}},
		{"older behavior shape", func(d *policy.Descriptor, b map[string]json.RawMessage) {
			d.SourceRevision = strings.Repeat("b", 64)
			b["RetiredBehavior"] = json.RawMessage(`{"Enabled":true}`)
			delete(b, "Gate")
			delete(b, "Runners")
			delete(b, "Plan")
			delete(b, "Review")
			delete(b, "Deliverable")
			delete(b, "Agent")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := Default()
			cfg.Tracker.Kind = TrackerHubNative
			cfg.Plan.Enabled = false
			cfg.Plan.Review = gate.PlanReviewAutomated
			cfg.Review.Human = true
			cfg.Gate.Kind = gate.KindArtifact
			cfg.Gate.AutomatedReview = gate.AutomatedReviewOptional
			cfg.Gate.SecurityAudit.Enabled = false
			cfg.Gate.Validator.Enabled = true
			cfg.Agent.AutoPromote.Enabled = true
			cfg.Deliverable.MergeMethod = "rebase"
			cfg.Deliverable.GitHubPullRequest = true
			cfg.Runners = Runners{Profile: "approved", Profiles: map[string]policy.Requirements{"approved": {RequiredTags: []string{"linux"}}}}
			descriptor, err := ResolvePolicy(Workflow{Config: cfg, Prompt: "Approved instructions."})
			if err != nil {
				t.Fatal(err)
			}
			var behavior map[string]json.RawMessage
			if err := json.Unmarshal(descriptor.Configuration.Behavior, &behavior); err != nil {
				t.Fatal(err)
			}
			test.change(&descriptor, behavior)
			descriptor.Configuration.Behavior, err = json.Marshal(behavior)
			if err != nil {
				t.Fatal(err)
			}
			descriptor = descriptor.WithID()
			applied, err := ApplyNativePolicy(Workflow{Config: Default()}, descriptor)
			if err != nil {
				t.Fatal(err)
			}
			if applied.Prompt != "Approved instructions." || applied.Config.Plan.Enabled || applied.Config.Runners.Profile != "approved" || !reflect.DeepEqual(applied.Config.Runners.Profiles["approved"], policy.Requirements{RequiredTags: []string{"linux"}}) {
				t.Fatalf("approved behavior lost: prompt=%q plan=%+v runners=%+v", applied.Prompt, applied.Config.Plan, applied.Config.Runners)
			}
			if !reflect.DeepEqual(applied.Config.Tracker.PriorityMap, cfg.Tracker.PriorityMap) {
				t.Fatalf("default priority map lost: %+v", applied.Config.Tracker.PriorityMap)
			}
			cached, err := ResolveNativePolicy(descriptor)
			if err != nil {
				t.Fatal(err)
			}
			cachedWorkflow, err := cached.Workflow()
			if err != nil || !reflect.DeepEqual(cachedWorkflow, applied) {
				t.Fatalf("cached workflow differs from application: %v", err)
			}
			execution, err := NewExecutionConfiguration(cachedWorkflow, descriptor, ResolveCloudModelSelection(ModelSelection{}, ModelSelection{}))
			if err != nil {
				t.Fatal(err)
			}
			executed, err := ApplyExecutionConfiguration(Workflow{Config: Default()}, descriptor, execution)
			if err != nil || !reflect.DeepEqual(nativeProjectBehavior(executed.Config), nativeProjectBehavior(applied.Config)) || executed.Prompt != applied.Prompt {
				t.Fatalf("execution configuration changed resolved behavior: %v", err)
			}
			cachedWorkflow.Config.Runners.Profiles["approved"] = policy.Requirements{RequiredTags: []string{"changed"}}
			cachedWorkflow.Config.Tracker.PriorityMap.Map["changed"] = 1
			copyDescriptor := cached.Descriptor()
			copyDescriptor.Configuration.Behavior[0] = '!'
			copyDescriptor.Requirements.RequiredTags[0] = "changed"
			descriptor.Requirements.RequiredTags[0] = "input changed"
			again, err := cached.Workflow()
			if err != nil || !reflect.DeepEqual(again, applied) || cached.Descriptor().Requirements.RequiredTags[0] != "linux" {
				t.Fatalf("cached policy mutated: %v", err)
			}
			descriptor.Requirements.RequiredTags[0] = "linux"
			resolved, err := ResolvePolicy(applied)
			if err != nil || resolved.Gates != descriptor.Gates || !reflect.DeepEqual(resolved.Requirements, descriptor.Requirements) {
				t.Fatalf("approved metadata lost: gates=%+v requirements=%+v error=%v; want gates=%+v requirements=%+v", resolved.Gates, resolved.Requirements, err, descriptor.Gates, descriptor.Requirements)
			}
		})
	}
}

func TestNativePolicyPriorityMaps(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		priorityMap StringOrMap
	}{
		{"partial map", MapValue(map[string]any{"P0": 1, "P1": 2})},
		{"overridden rank", MapValue(map[string]any{"High": 1})},
		{"unranked priority", MapValue(map[string]any{"P0": 1, "Unranked": nil})},
		{"string", StringOrMap{IsString: true, String: "priority"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			cfg := Default()
			cfg.Tracker.Kind = TrackerHubNative
			cfg.Tracker.PriorityMap = test.priorityMap
			descriptor, err := ResolvePolicy(Workflow{Config: cfg})
			if err != nil {
				t.Fatal(err)
			}
			applied, err := ApplyNativePolicy(Workflow{Config: Default()}, descriptor)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(applied.Config.Tracker.PriorityMap, test.priorityMap) {
				t.Errorf("applied priority map = %+v; want %+v", applied.Config.Tracker.PriorityMap, test.priorityMap)
			}
			resolved, err := ResolveSharedPolicy(descriptor)
			if err != nil {
				t.Fatal(err)
			}
			if err := resolved.Match(descriptor); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestNativePolicyBindsApprovedInputsAndExcludesHostPaths(t *testing.T) {
	t.Parallel()

	pinnedRev := strings.Repeat("a", 40)
	detentYAML := strings.Join([]string{
		"schema: 1",
		"tracker:",
		"  kind: hub_native",
		"  repository: example-org/example-project",
		"  api_key: secret-token-value",
		"agent:",
		"  lessons:",
		"    enabled: true",
		"    path: ./docs/lessons.md",
		"  knowledge:",
		"    enabled: true",
		"    # knowledge-collection-credential-sentinel",
		"    sources:",
		"      - name: Team Guide",
		"        path: ./docs/knowledge.md",
		"        api_key: knowledge-credential-sentinel",
		"      - name: Host Absolute",
		"        path: /host/only/secret.md",
		"      - name: Home Relative",
		"        path: ~/private/notes.md",
		"      - name: Parent Escape",
		"        path: ../outside/repo.md",
		"  skills:",
		"    enabled: true",
		"    path: .detent/custom-skills",
		"  budget:",
		"    pricing_path: https://user:url-credential-sentinel@example.invalid/prices.yaml",
		"# budget-parent-credential-sentinel",
		"budget:",
		"  pricing_path: ./config/pricing.yaml # inline-credential-sentinel",
	}, "\n") + "\n"

	parsed, err := ParseProjectDefinition(ProjectDefinitionSources{
		Workflow:     []byte("Run the approved workflow.\n"),
		Config:       []byte(detentYAML),
		HasConfig:    true,
		WorkflowPath: pinnedRev + ":WORKFLOW.md",
		ConfigPath:   pinnedRev + ":detent.yaml",
	})
	if err != nil {
		t.Fatalf("ParseProjectDefinition() error = %v", err)
	}
	parsed.Definition.Revision = pinnedRev

	descriptor, err := ResolvePolicy(parsed)
	if err != nil {
		t.Fatalf("ResolvePolicy() error = %v", err)
	}
	raw, err := json.Marshal(descriptor)
	if err != nil {
		t.Fatalf("json.Marshal(descriptor) error = %v", err)
	}
	published := string(raw)
	for _, want := range []string{"docs/lessons.md", "docs/knowledge.md", ".detent/custom-skills", "config/pricing.yaml", pinnedRev} {
		if !strings.Contains(published, want) {
			t.Fatalf("published descriptor missing approved input %q: %s", want, published)
		}
	}
	for _, forbidden := range []string{"/host/only/secret.md", "~/private/notes.md", "../outside/repo.md", "secret-token-value", "knowledge-credential-sentinel", "knowledge-collection-credential-sentinel", "url-credential-sentinel", "budget-parent-credential-sentinel", "inline-credential-sentinel"} {
		if strings.Contains(published, forbidden) {
			t.Errorf("published descriptor leaked forbidden host value %q", forbidden)
		}
	}

	resolvedPolicy, err := ResolveNativePolicy(descriptor)
	if err != nil {
		t.Fatalf("ResolveNativePolicy() error = %v", err)
	}
	sharedWorkflow, err := resolvedPolicy.Workflow()
	if err != nil {
		t.Fatalf("resolvedPolicy.Workflow() error = %v", err)
	}
	selection := ResolveCloudModelSelection(ModelSelection{}, ModelSelection{})
	execution, err := NewExecutionConfiguration(sharedWorkflow, descriptor, selection)
	if err != nil {
		t.Fatalf("NewExecutionConfiguration() error = %v", err)
	}

	localSources := *parsed.DefinitionSources
	localSources.HasLocalConfig = true
	localSources.LocalConfig = []byte(`schema: 1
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
	conflicting, err := ParseProjectDefinition(localSources)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		local Workflow
	}{
		{"clean host", Workflow{Config: Default()}},
		{"conflicting host", conflicting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			applied, err := ApplyNativePolicy(tc.local, descriptor)
			if err != nil {
				t.Fatalf("ApplyNativePolicy() error = %v", err)
			}
			executed, err := ApplyExecutionConfiguration(tc.local, descriptor, execution)
			if err != nil {
				t.Fatalf("ApplyExecutionConfiguration() error = %v", err)
			}
			for label, got := range map[string]Workflow{"ApplyNativePolicy": applied, "ApplyExecutionConfiguration": executed} {
				if got.Definition.Revision != pinnedRev {
					t.Errorf("%s Revision = %q, want %q", label, got.Definition.Revision, pinnedRev)
				}
				if got.Config.Agent.Lessons.Path != "docs/lessons.md" {
					t.Errorf("%s Lessons.Path = %q, want docs/lessons.md", label, got.Config.Agent.Lessons.Path)
				}
				wantSources := []KnowledgeSource{{Name: "Team Guide", Path: "docs/knowledge.md"}}
				if !reflect.DeepEqual(got.Config.Agent.Knowledge.Sources, wantSources) {
					t.Errorf("%s Knowledge.Sources = %#v, want %#v", label, got.Config.Agent.Knowledge.Sources, wantSources)
				}
				if got.Config.Agent.Skills.Path != ".detent/custom-skills" {
					t.Errorf("%s Skills.Path = %q, want .detent/custom-skills", label, got.Config.Agent.Skills.Path)
				}
				if got.Config.Budget.PricingPath != "config/pricing.yaml" {
					t.Errorf("%s Budget.PricingPath = %q, want config/pricing.yaml", label, got.Config.Budget.PricingPath)
				}
			}
		})
	}

	localSources.LocalConfig = append(localSources.LocalConfig, []byte("gate:\n  run: make unapproved\n")...)
	unapproved, err := ParseProjectDefinition(localSources)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyExecutionConfiguration(unapproved, descriptor, execution); err == nil || !strings.Contains(err.Error(), "policy_mismatch") {
		t.Fatalf("ApplyExecutionConfiguration(unapproved gate) error = %v, want policy_mismatch", err)
	}

	hostPricingCfg := Default()
	hostPricingCfg.Tracker.Kind = TrackerHubNative
	hostPricingCfg.Budget.PricingPath = "/host/only/pricing.yaml"
	hostPricingDesc, err := ResolvePolicy(Workflow{Config: hostPricingCfg})
	if err != nil {
		t.Fatalf("ResolvePolicy(host pricing) error = %v", err)
	}
	if strings.Contains(string(hostPricingDesc.Configuration.Behavior), "/host/only/pricing.yaml") {
		t.Fatal("host-only pricing path leaked into published behavior")
	}
	appliedDefault, err := ApplyNativePolicy(conflicting, hostPricingDesc)
	if err != nil {
		t.Fatalf("ApplyNativePolicy(host pricing) error = %v", err)
	}
	if appliedDefault.Config.Budget.PricingPath != Default().Budget.PricingPath {
		t.Fatalf("PricingPath = %q, want built-in default %q", appliedDefault.Config.Budget.PricingPath, Default().Budget.PricingPath)
	}

	rejectedBudgetCommentParsed, err := ParseProjectDefinition(ProjectDefinitionSources{
		Workflow: []byte("Run the approved workflow.\n"),
		Config: []byte(strings.Join([]string{
			"schema: 1",
			"tracker:",
			"  kind: hub_native",
			"  repository: example-org/example-project",
			"# rejected-budget-parent-credential-sentinel",
			"budget:",
			"  enabled: true",
			"  pricing_path: /host/only/pricing.yaml",
		}, "\n") + "\n"),
		HasConfig:    true,
		WorkflowPath: pinnedRev + ":WORKFLOW.md",
		ConfigPath:   pinnedRev + ":detent.yaml",
	})
	if err != nil {
		t.Fatalf("ParseProjectDefinition(rejected budget comment) error = %v", err)
	}
	rejectedBudgetCommentParsed.Definition.Revision = pinnedRev
	rejectedBudgetCommentDesc, err := ResolvePolicy(rejectedBudgetCommentParsed)
	if err != nil {
		t.Fatalf("ResolvePolicy(rejected budget comment) error = %v", err)
	}
	rejectedBudgetRaw, err := json.Marshal(rejectedBudgetCommentDesc)
	if err != nil {
		t.Fatalf("json.Marshal(rejectedBudgetCommentDesc) error = %v", err)
	}
	for _, forbidden := range []string{"/host/only/pricing.yaml", "rejected-budget-parent-credential-sentinel"} {
		if strings.Contains(string(rejectedBudgetRaw), forbidden) {
			t.Errorf("published descriptor leaked forbidden host value %q", forbidden)
		}
	}
}
