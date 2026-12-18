package config

import (
	"encoding/json"
	"reflect"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestBackendOptionsJSONRoundTrip(t *testing.T) {
	t.Parallel()

	t.Run("antigravity", func(t *testing.T) {
		t.Parallel()
		var opts BackendOptions
		if err := yaml.Unmarshal([]byte("home: /var/tmp/detent-agy-home\neffort: high\nturn_timeout_ms: 1200000\nstall_timeout_ms: 300000\nshell: /bin/zsh\n"), &opts); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(opts)
		if err != nil {
			t.Fatal(err)
		}
		var roundTripped BackendOptions
		if err := json.Unmarshal(data, &roundTripped); err != nil {
			t.Fatal(err)
		}
		got := AgentBackend{Kind: AgentBackendAntigravity, Options: roundTripped}.AntigravityOptions()
		want := AntigravityOptions{
			Home:           "/var/tmp/detent-agy-home",
			Effort:         "high",
			TurnTimeoutMS:  1200000,
			StallTimeoutMS: 300000,
			Shell:          "/bin/zsh",
		}
		if got != want {
			t.Fatalf("AntigravityOptions() = %+v, want %+v", got, want)
		}
		if _, err := yaml.Marshal(map[string]BackendOptions{"options": roundTripped}); err != nil {
			t.Fatalf("yaml.Marshal after JSON round-trip failed: %v", err)
		}
	})

	t.Run("claude_code", func(t *testing.T) {
		t.Parallel()
		var opts BackendOptions
		if err := yaml.Unmarshal([]byte("permission_mode: bypassPermissions\neffort: max\nallowed_tools: [Read, Edit]\ndisallowed_tools: [WebFetch]\ninclude_partial_messages: true\nturn_timeout_ms: 900000\nstall_timeout_ms: 180000\nshell: bash\nextra_args: [--verbose]\n"), &opts); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(opts)
		if err != nil {
			t.Fatal(err)
		}
		var roundTripped BackendOptions
		if err := json.Unmarshal(data, &roundTripped); err != nil {
			t.Fatal(err)
		}
		got := AgentBackend{Kind: AgentBackendClaudeCode, Options: roundTripped}.ClaudeCodeOptions()
		want := ClaudeCodeOptions{
			PermissionMode:         "bypassPermissions",
			Effort:                 "max",
			AllowedTools:           []string{"Read", "Edit"},
			DisallowedTools:        []string{"WebFetch"},
			IncludePartialMessages: true,
			TurnTimeoutMS:          900000,
			StallTimeoutMS:         180000,
			Shell:                  "bash",
			ExtraArgs:              []string{"--verbose"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("ClaudeCodeOptions() = %+v, want %+v", got, want)
		}
	})

	t.Run("codex string approval_policy", func(t *testing.T) {
		t.Parallel()
		var opts BackendOptions
		if err := yaml.Unmarshal([]byte("approval_policy: never\nthread_sandbox: danger-full-access\nturn_timeout_ms: 1800000\nread_timeout_ms: 60000\nstall_timeout_ms: 300000\nturn_sandbox_policy:\n  type: workspaceWrite\n  networkAccess: true\n"), &opts); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(opts)
		if err != nil {
			t.Fatal(err)
		}
		var roundTripped BackendOptions
		if err := json.Unmarshal(data, &roundTripped); err != nil {
			t.Fatal(err)
		}
		got := AgentBackend{Kind: AgentBackendCodex, Options: roundTripped}.CodexOptions()
		if !got.ApprovalPolicy.IsString || got.ApprovalPolicy.String != "never" {
			t.Fatalf("ApprovalPolicy = %+v, want string never", got.ApprovalPolicy)
		}
		if got.ThreadSandbox != "danger-full-access" || got.TurnTimeoutMS != 1800000 || got.ReadTimeoutMS != 60000 || got.StallTimeoutMS != 300000 {
			t.Fatalf("CodexOptions() = %+v", got)
		}
		wantSandbox := map[string]any{"type": "workspaceWrite", "networkAccess": true}
		if !reflect.DeepEqual(got.TurnSandboxPolicy, wantSandbox) {
			t.Fatalf("TurnSandboxPolicy = %#v, want %#v", got.TurnSandboxPolicy, wantSandbox)
		}
	})

	t.Run("codex map approval_policy", func(t *testing.T) {
		t.Parallel()
		var opts BackendOptions
		if err := yaml.Unmarshal([]byte("approval_policy:\n  reject:\n    sandbox_approval: true\n    rules: false\n"), &opts); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(opts)
		if err != nil {
			t.Fatal(err)
		}
		var roundTripped BackendOptions
		if err := json.Unmarshal(data, &roundTripped); err != nil {
			t.Fatal(err)
		}
		got := AgentBackend{Kind: AgentBackendCodex, Options: roundTripped}.CodexOptions()
		wantMap := map[string]any{
			"reject": map[string]any{
				"sandbox_approval": true,
				"rules":            false,
			},
		}
		if !got.ApprovalPolicy.IsMap || !reflect.DeepEqual(got.ApprovalPolicy.Map, wantMap) {
			t.Fatalf("ApprovalPolicy = %+v, want map %#v", got.ApprovalPolicy, wantMap)
		}
	})

	t.Run("opencode", func(t *testing.T) {
		t.Parallel()
		var opts BackendOptions
		if err := yaml.Unmarshal([]byte("turn_timeout_ms: 600000\nstall_timeout_ms: 120000\nshell: sh\n"), &opts); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(opts)
		if err != nil {
			t.Fatal(err)
		}
		var roundTripped BackendOptions
		if err := json.Unmarshal(data, &roundTripped); err != nil {
			t.Fatal(err)
		}
		got := AgentBackend{Kind: AgentBackendOpenCode, Options: roundTripped}.OpenCodeOptions()
		want := OpenCodeOptions{TurnTimeoutMS: 600000, StallTimeoutMS: 120000, Shell: "sh"}
		if got != want {
			t.Fatalf("OpenCodeOptions() = %+v, want %+v", got, want)
		}
	})

	t.Run("pi_agent", func(t *testing.T) {
		t.Parallel()
		var opts BackendOptions
		if err := yaml.Unmarshal([]byte("thinking_level: high\ntools: [read, bash, edit]\nsession_dir: /var/tmp/pi\nturn_timeout_ms: 300000\nstall_timeout_ms: 60000\nshell: bash\n"), &opts); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(opts)
		if err != nil {
			t.Fatal(err)
		}
		var roundTripped BackendOptions
		if err := json.Unmarshal(data, &roundTripped); err != nil {
			t.Fatal(err)
		}
		got := AgentBackend{Kind: AgentBackendPiAgent, Options: roundTripped}.PiAgentOptions()
		want := PiAgentOptions{
			ThinkingLevel:  "high",
			Tools:          []string{"read", "bash", "edit"},
			SessionDir:     "/var/tmp/pi",
			TurnTimeoutMS:  300000,
			StallTimeoutMS: 60000,
			Shell:          "bash",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("PiAgentOptions() = %+v, want %+v", got, want)
		}
	})

	t.Run("empty and null", func(t *testing.T) {
		t.Parallel()
		var zero BackendOptions
		data, err := json.Marshal(zero)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != "null" {
			t.Fatalf("json.Marshal(zero) = %s, want null", data)
		}

		var populated BackendOptions
		if err := yaml.Unmarshal([]byte("home: /var/tmp/detent-agy-home\n"), &populated); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte("null"), &populated); err != nil {
			t.Fatal(err)
		}
		if populated.node != nil {
			t.Fatalf("unmarshaling null did not clear BackendOptions: %+v", populated.node)
		}

		var empty BackendOptions
		if err := yaml.Unmarshal([]byte("{}"), &empty); err != nil {
			t.Fatal(err)
		}
		emptyJSON, err := json.Marshal(empty)
		if err != nil {
			t.Fatal(err)
		}
		if string(emptyJSON) != "{}" {
			t.Fatalf("json.Marshal({}) = %s, want {}", emptyJSON)
		}
		var emptyRoundTripped BackendOptions
		if err := json.Unmarshal(emptyJSON, &emptyRoundTripped); err != nil {
			t.Fatal(err)
		}
		if got := (AgentBackend{Kind: AgentBackendAntigravity, Options: emptyRoundTripped}).AntigravityOptions(); got != (AntigravityOptions{}) {
			t.Fatalf("empty options decoded to %+v, want zero", got)
		}
	})

	t.Run("int64 precision", func(t *testing.T) {
		t.Parallel()
		const wantMax int64 = 9223372036854775807
		var opts BackendOptions
		if err := json.Unmarshal([]byte(`{"limit":9223372036854775807}`), &opts); err != nil {
			t.Fatal(err)
		}
		var out struct {
			Limit int64 `yaml:"limit"`
		}
		if err := opts.Decode(&out); err != nil {
			t.Fatal(err)
		}
		if out.Limit != wantMax {
			t.Fatalf("Limit = %d, want %d", out.Limit, wantMax)
		}
	})
}

func TestBackendOptionsUnmarshalJSONErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "malformed object", raw: `{invalid`},
		{name: "yaml not json", raw: `home: /var/tmp/detent-agy-home`},
		{name: "empty", raw: ``},
		{name: "trailing garbage", raw: `{}{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var opts BackendOptions
			if err := yaml.Unmarshal([]byte("home: /var/tmp/detent-agy-home\n"), &opts); err != nil {
				t.Fatal(err)
			}
			if err := opts.UnmarshalJSON([]byte(tc.raw)); err == nil {
				t.Fatalf("UnmarshalJSON(%q) succeeded, want error", tc.raw)
			}
			if got := (AgentBackend{Kind: AgentBackendAntigravity, Options: opts}).AntigravityOptions().Home; got != "/var/tmp/detent-agy-home" {
				t.Fatalf("failed UnmarshalJSON mutated existing options: home = %q", got)
			}
		})
	}
}

func TestWorkflowJSONRoundTripPreservesBackendOptions(t *testing.T) {
	t.Parallel()
	workflow, err := ParseWorkflow([]byte(`---
tracker:
  kind: hub_native
agents:
  backends:
    - id: agy
      kind: antigravity
      provider: google
      options:
        home: /var/tmp/detent-agy-home
        effort: high
        turn_timeout_ms: 1200000
    - id: claude
      kind: claude_code
      provider: anthropic
      options:
        permission_mode: bypassPermissions
        effort: max
    - id: codex
      kind: codex
      provider: openai
      options:
        approval_policy:
          reject:
            sandbox_approval: true
        turn_timeout_ms: 1800000
  routes:
    - name: default-agy
      role: code
      backend: agy
      model: gemini-pro
      default: true
---
Prompt
`))
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(workflow)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Workflow
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}

	byID := make(map[string]AgentBackend, len(decoded.Config.Agents.Backends))
	for _, b := range decoded.Config.Agents.Backends {
		byID[b.ID] = b
	}

	gotAgy := byID["agy"].AntigravityOptions()
	if gotAgy.Home != "/var/tmp/detent-agy-home" || gotAgy.Effort != "high" || gotAgy.TurnTimeoutMS != 1200000 {
		t.Fatalf("antigravity options lost across JSON round-trip: %+v", gotAgy)
	}
	gotClaude := byID["claude"].ClaudeCodeOptions()
	if gotClaude.PermissionMode != "bypassPermissions" || gotClaude.Effort != "max" {
		t.Fatalf("claude options lost across JSON round-trip: %+v", gotClaude)
	}
	gotCodex := byID["codex"].CodexOptions()
	if !gotCodex.ApprovalPolicy.IsMap || gotCodex.TurnTimeoutMS != 1800000 {
		t.Fatalf("codex options lost across JSON round-trip: %+v", gotCodex)
	}
}
