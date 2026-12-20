package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
)

func TestDoctorReviewFlowPhraseMatches(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		text    string
		phrases []string
		want    int
	}{
		{
			name:    "affirmative enter review instruction",
			text:    "When done, move the issue to Human Review.",
			phrases: reviewFlowEnterReviewPhrases("Human Review"),
			want:    1,
		},
		{
			name:    "affirmative enter review instruction wrapped across lines",
			text:    "When done, move the issue to\nHuman Review.",
			phrases: reviewFlowEnterReviewPhrases("Human Review"),
			want:    1,
		},
		{
			name:    "conditional enter review instruction",
			text:    "Do not move the issue to Human Review until validation passes.",
			phrases: reviewFlowEnterReviewPhrases("Human Review"),
			want:    1,
		},
		{
			name:    "do not enter review instruction",
			text:    "Do NOT move the issue to Human Review.",
			phrases: reviewFlowEnterReviewPhrases("Human Review"),
		},
		{
			name:    "never enter review instruction",
			text:    "Never move the issue to Human Review.",
			phrases: reviewFlowEnterReviewPhrases("Human Review"),
		},
		{
			name:    "negated skip review instruction",
			text:    "Do not skip Human Review.",
			phrases: reviewFlowSkipReviewPhrases("Human Review"),
		},
		{
			name:    "negated direct promotion instruction",
			text:    "Do not promote the issue directly to Merging.",
			phrases: reviewFlowDirectPromotePhrases("Merging"),
		},
		{
			name: "mixed document",
			text: "Do not move the issue to Human Review.\n" +
				"When explicitly requested, move the issue to Human Review.",
			phrases: reviewFlowEnterReviewPhrases("Human Review"),
			want:    1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := reviewFlowPhraseMatches(tt.text, tt.phrases); got != tt.want {
				t.Fatalf("doctorReviewFlowPhraseMatches() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestDoctorWorkflowWorkerModelChoiceMode(t *testing.T) {
	t.Parallel()

	pinned := workflowconfig.Config{}
	pinned.Agents.Routes = []workflowconfig.AgentRoute{{
		Name:    "default",
		Backend: workflowconfig.DefaultAgentBackendID,
		Model:   "gpt-5.6-sol",
		Default: true,
	}}
	for _, tc := range []struct {
		name string
		cfg  workflowconfig.Config
		want string
	}{
		{name: "pinned", cfg: pinned, want: "pinned"},
		{name: "unpinned", cfg: workflowconfig.Config{}, want: "provider_default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := WorkflowWorkerModelChoice(tc.cfg).Mode; got != tc.want {
				t.Fatalf("model choice = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDoctorWorkflowDefaultRouteModelConfigSources(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		raw        string
		wantOK     bool
		wantModel  string
		wantSource string
	}{
		{
			name: "route model",
			raw: `---
tracker:
  kind: hub_native
  api_key: fixture-token
  repository: example-org/example-project
agents:
  backends:
    - id: codex-main
      kind: codex
      command: codex app-server
  routes:
    - name: default
      backend: codex-main
      model: gpt-5-route
      default: true
---
Prompt
`,
			wantOK:     true,
			wantModel:  "gpt-5-route",
			wantSource: "agents.routes.model",
		},
		{
			name: "backend command config model",
			raw: `---
tracker:
  kind: hub_native
  api_key: fixture-token
  repository: example-org/example-project
agents:
  backends:
    - id: codex-main
      kind: codex
      command: codex --config=model=\"gpt-5.5\" app-server
  routes:
    - name: default
      backend: codex-main
      default: true
---
Prompt
`,
			wantOK:     true,
			wantModel:  "gpt-5.5",
			wantSource: "agents.backends.command",
		},
		{
			name: "backend command config model with issue field overrides",
			raw: `---
tracker:
  kind: hub_native
  api_key: fixture-token
  repository: example-org/example-project
agents:
  backends:
    - id: codex-main
      kind: codex
      command: codex --config=model="gpt-5.5" app-server
  routes:
    - name: default
      backend: codex-main
      model_field: Model
      default: true
---
Prompt
`,
			wantOK:     true,
			wantModel:  "gpt-5.5",
			wantSource: "agents.backends.command",
		},
		{
			name: "route model field",
			raw: `---
tracker:
  kind: hub_native
  api_key: fixture-token
  repository: example-org/example-project
agents:
  backends:
    - id: codex-main
      kind: codex
      command: codex app-server
  routes:
    - name: default
      backend: codex-main
      model_field: Model
      default: true
---
Prompt
`,
			wantOK:     true,
			wantSource: "agents.routes.model_field",
		},
		{
			name: "no model source",
			raw: `---
tracker:
  kind: hub_native
  api_key: fixture-token
  repository: example-org/example-project
codex:
  command: codex app-server
---
Prompt
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			workflow, err := workflowconfig.ParseWorkflow([]byte(tt.raw))
			if err != nil {
				t.Fatalf("ParseWorkflow() error = %v", err)
			}
			got, ok := workflowDefaultRouteModelConfig(workflow.Config)
			if ok != tt.wantOK {
				t.Fatalf("doctorWorkflowDefaultRouteModelConfig() ok = %v, want %v; config = %#v", ok, tt.wantOK, got)
			}
			if got.Model != tt.wantModel {
				t.Fatalf("doctorWorkflowDefaultRouteModelConfig() model = %q, want %q", got.Model, tt.wantModel)
			}
			if got.Source != tt.wantSource {
				t.Fatalf("doctorWorkflowDefaultRouteModelConfig() source = %q, want %q", got.Source, tt.wantSource)
			}
		})
	}
}

func TestObsoleteGateLimitFindingsAndWriteFix(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		filename      string
		initial       string
		wantKeys      []string
		wantPreserved []string
		wantRemoved   []string
	}{
		{
			name:     "split detent.yaml removes obsolete turn and attempt caps",
			filename: "detent.yaml",
			initial: `schema: 1
tracker:
  kind: hub_native
agent:
  max_turns: 20
  max_session_duration_ms: 5400000
gate:
  validator:
    enabled: true
    min_score: 0.8
    max_attempts: 3
    turn_timeout_ms: 2700000
  security_audit:
    enabled: true
    max_attempts: 3
    turn_timeout_ms: 600000
`,
			wantKeys:      []string{"agent.max_turns", "gate.validator.max_attempts", "gate.security_audit.max_attempts", "gate.validator.min_score"},
			wantPreserved: []string{"max_session_duration_ms: 5400000", "turn_timeout_ms: 2700000", "turn_timeout_ms: 600000"},
			wantRemoved:   []string{"max_turns", "max_attempts", "min_score"},
		},
		{
			name:     "split detent.yaml with document marker preserves 2-space indent, comments, blank lines, and custom max_turns",
			filename: "detent.yaml",
			initial: `---
# Keep this comment
schema: 1

tracker:
  kind: hub_native

agent:
  max_turns: 10
  max_session_duration_ms: 5400000

gate:
  validator:
    enabled: true
    min_score: 0.8
    max_attempts: 3
    turn_timeout_ms: 2700000
`,
			wantKeys:      []string{"gate.validator.max_attempts", "gate.validator.min_score"},
			wantPreserved: []string{"---\n# Keep this comment\nschema: 1\n\ntracker:\n  kind: hub_native\n\nagent:\n  max_turns: 10\n  max_session_duration_ms: 5400000\n\ngate:\n  validator:\n    enabled: true\n    turn_timeout_ms: 2700000\n"},
			wantRemoved:   []string{"max_attempts", "min_score"},
		},
		{
			name:     "flow-style mapping falls back to node delete without losing sibling keys",
			filename: "detent.yaml",
			initial: `schema: 1
tracker:
  kind: hub_native
agent: {max_turns: 20, max_session_duration_ms: 5400000}
`,
			wantKeys:      []string{"agent.max_turns"},
			wantPreserved: []string{"max_session_duration_ms: 5400000"},
			wantRemoved:   []string{"max_turns"},
		},
		{
			name:     "legacy WORKFLOW.md frontmatter removes agent.max_turns and preserves prompt",
			filename: "WORKFLOW.md",
			initial: `---
tracker:
  kind: hub_native
agent:
  max_turns: 20
  max_session_duration_ms: 5400000
---
Keep this prompt body intact.
`,
			wantKeys:      []string{"agent.max_turns"},
			wantPreserved: []string{"max_session_duration_ms: 5400000", "Keep this prompt body intact."},
			wantRemoved:   []string{"max_turns"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			target := filepath.Join(dir, tc.filename)
			if err := os.WriteFile(target, []byte(tc.initial), 0o600); err != nil {
				t.Fatal(err)
			}
			findings := ObsoleteGateLimitFindings("prj_example", target, []byte(tc.initial))
			if len(findings) != 1 || findings[0].RuleID != WorkflowRuleObsoleteGateLimits {
				t.Fatalf("findings = %+v, want 1 %s finding", findings, WorkflowRuleObsoleteGateLimits)
			}
			if len(findings[0].Patch) != len(tc.wantKeys) {
				t.Fatalf("patches = %+v, want %d keys %v", findings[0].Patch, len(tc.wantKeys), tc.wantKeys)
			}
			report := WorkflowOptimizationReport{Findings: findings}
			diff := WorkflowOptimizationDiff(report)
			if diff == "" {
				t.Fatal("WorkflowOptimizationDiff() returned empty diff")
			}
			written, err := WriteDoctorWorkflowOptimizationPatches(report)
			if err != nil {
				t.Fatalf("WriteWorkflowOptimizationPatches() error = %v", err)
			}
			if len(written) != 1 || written[0] != target {
				t.Fatalf("written = %v, want [%s]", written, target)
			}
			updated, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			text := string(updated)
			for _, keep := range tc.wantPreserved {
				if !strings.Contains(text, keep) {
					t.Fatalf("updated %s missing %q:\n%s", tc.filename, keep, text)
				}
			}
			for _, gone := range tc.wantRemoved {
				if strings.Contains(text, gone) {
					t.Fatalf("updated %s still contains %q:\n%s", tc.filename, gone, text)
				}
			}
			if again := ObsoleteGateLimitFindings("prj_example", target, updated); len(again) != 0 {
				t.Fatalf("second pass findings = %+v, want none", again)
			}
		})
	}
}
