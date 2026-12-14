package claudecode

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/toolcache"
)

func TestIsolationSettings(t *testing.T) {
	for _, test := range []struct {
		tier         string
		valid        bool
		localBinding bool
	}{{"sandbox", true, false}, {"sandbox", true, true}, {"native-trusted", true, false}, {"container", false, false}} {
		t.Run(test.tier, func(t *testing.T) {
			p := isolation.Policy{ExtraNetworkDomains: []string{"fonts.googleapis.com", "fonts.gstatic.com"}, AllowLocalBinding: test.localBinding, Tier: test.tier, WritableRoots: []string{"/worktree", "/runtime"}, HostServices: []string{"unix:/var/run/example.sock"}}
			settings, err := IsolationSettings(p)
			if test.tier == isolation.Sandbox && !isolation.SandboxAvailable() {
				if !errors.Is(err, isolation.ErrSandboxUnavailable) {
					t.Fatalf("error = %v, want sandbox unavailable", err)
				}
				return
			}
			if (err == nil) != test.valid {
				t.Fatalf("error = %v", err)
			}
			if !test.valid {
				return
			}
			s := settings["sandbox"].(map[string]any)
			if s["enabled"] != (test.tier == "sandbox") {
				t.Fatalf("sandbox = %#v", s)
			}
			if test.tier == "sandbox" {
				if s["allowUnsandboxedCommands"] != false || s["failIfUnavailable"] != true {
					t.Fatalf("sandbox = %#v", s)
				}
				f := s["filesystem"].(map[string]any)
				if !reflect.DeepEqual(f["allowWrite"], p.WritableRoots) || len(f["denyRead"].([]string)) < 4 {
					t.Fatalf("filesystem = %#v", f)
				}
				n := s["network"].(map[string]any)
				domains := n["allowedDomains"].([]string)
				if !slices.Contains(domains, "fonts.googleapis.com") || !slices.Contains(domains, "fonts.gstatic.com") || slices.Contains(domains, "example.com") {
					t.Fatalf("project domain grants = %#v", domains)
				}
				if !reflect.DeepEqual(n["allowUnixSockets"], []string{"/var/run/example.sock"}) || n["strictAllowlist"] != true || n["allowLocalBinding"] != test.localBinding {
					t.Fatalf("network = %#v", n)
				}
			}
		})
	}
}

func TestCommandAppliesRunnerIsolation(t *testing.T) {
	cacheNamespace := filepath.Join(t.TempDir(), "cache")
	cacheRoot := filepath.Join(cacheNamespace, "project")
	scratchRoot := t.TempDir()
	pinScratch := filepath.Join(scratchRoot, "own-execution")
	t.Setenv(toolcache.BuildCacheNamespaceEnvironment, cacheNamespace)
	t.Setenv("GOCACHE", cacheRoot)
	t.Setenv("GOCACHEPROG", "cache-program")
	t.Setenv(toolcache.PinScratchEnvironment, pinScratch)
	t.Setenv(toolcache.PinScratchRootEnvironment, scratchRoot)
	for _, test := range []struct {
		name, tier string
		disabled   bool
	}{{"sandbox", isolation.Sandbox, false}, {"trusted", isolation.NativeTrusted, false}, {"native Go cache", isolation.Sandbox, true}} {
		t.Run(test.name, func(t *testing.T) {
			tier := test.tier
			if test.disabled {
				t.Setenv(toolcache.PinScratchEnvironment, "")
				t.Setenv("GOCACHEPROG", "operator-program")
			}
			backend, err := NewAgentBackend(Options{CommandFactoryWithArgs: func(ctx context.Context, args []string) *exec.Cmd { return exec.CommandContext(ctx, "claude", args...) }, IsolationPolicy: func() (isolation.Policy, error) {
				return isolation.Policy{Tier: tier, HostServices: []string{"unix:/var/run/example.sock"}}, nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			cmd, err := backend.command(t.Context(), runner.AgentTurnRequest{Workspace: "/worktree", TempDir: "/runtime"})
			if tier == isolation.Sandbox && !isolation.SandboxAvailable() {
				if !errors.Is(err, isolation.ErrSandboxUnavailable) {
					t.Fatalf("error = %v, want sandbox unavailable", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var settings map[string]any
			if err := json.Unmarshal([]byte(cmd.Args[len(cmd.Args)-1]), &settings); err != nil {
				t.Fatal(err)
			}
			sandbox := settings["sandbox"].(map[string]any)
			if sandbox["enabled"] != (tier == isolation.Sandbox) {
				t.Fatalf("sandbox = %#v", sandbox)
			}
			if tier == isolation.Sandbox && (!slices.Contains(cmd.Args, "Bash") || !slices.Contains(cmd.Args, "--strict-mcp-config")) {
				t.Fatalf("unbounded tools: %v", cmd.Args)
			}
			if tier == isolation.Sandbox && sandbox["allowUnsandboxedCommands"] != false {
				t.Fatalf("sandbox = %#v", sandbox)
			}
			if tier == isolation.Sandbox {
				fs := sandbox["filesystem"].(map[string]any)
				denied := fs["denyRead"].([]any)
				var allowed any
				if !test.disabled {
					allowed = []any{cacheRoot, pinScratch}
				}
				if !slices.Contains(denied, any(cacheNamespace)) || !slices.Contains(denied, any(scratchRoot)) || !reflect.DeepEqual(fs["allowRead"], allowed) {
					t.Fatalf("sandbox exposed other project caches or maintenance: %v", fs)
				}
				for _, tool := range []string{"Read", "Glob", "Grep"} {
					if !slices.Contains(settings["permissions"].(map[string]any)["deny"].([]any), any(tool)) {
						t.Fatalf("%s bypasses cache filesystem isolation", tool)
					}
				}
			}
		})
	}
}

func TestCommandRejectsIsolationFailures(t *testing.T) {
	for _, test := range []struct {
		name   string
		extra  []string
		policy isolation.Policy
		err    error
	}{
		{"missing policy", nil, isolation.Policy{}, errors.New("routing unavailable")},
		{"unsupported tier", nil, isolation.Policy{Tier: "container"}, nil},
		{"extra settings", []string{"--settings", "{}"}, isolation.Policy{Tier: isolation.Sandbox}, nil},
		{"extra dangerously skip permissions", []string{"--dangerously-skip-permissions"}, isolation.Policy{Tier: isolation.Sandbox}, nil},
		{"extra permission mode", []string{"--permission-mode", "bypassPermissions"}, isolation.Policy{Tier: isolation.Sandbox}, nil},
		{"extra allowed tools", []string{"--allowedTools", "Bash"}, isolation.Policy{Tier: isolation.Sandbox}, nil},
		{"extra disallowed tools", []string{"--disallowedTools", "Read"}, isolation.Policy{Tier: isolation.Sandbox}, nil},
		{"extra tools", []string{"--tools", "Bash"}, isolation.Policy{Tier: isolation.Sandbox}, nil},
		{"mixed safe and unsafe extra args", []string{"--max-turns", "30", "--dangerously-skip-permissions"}, isolation.Policy{Tier: isolation.Sandbox}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			called := false
			backend, err := NewAgentBackend(Options{ExtraArgs: test.extra, CommandFactory: func(ctx context.Context) *exec.Cmd { called = true; return exec.CommandContext(ctx, "claude") }, IsolationPolicy: func() (isolation.Policy, error) { return test.policy, test.err }})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := backend.command(t.Context(), runner.AgentTurnRequest{Workspace: "/worktree"}); err == nil || called {
				t.Fatalf("error = %v, factory called = %v", err, called)
			}
		})
	}
}

func TestSandboxAllowsSafeExtraArgs(t *testing.T) {
	if !isolation.SandboxAvailable() {
		t.Skip("sandbox unavailable on this host")
	}
	for _, readOnly := range []bool{false, true} {
		t.Run(map[bool]string{false: "writable", true: "readonly"}[readOnly], func(t *testing.T) {
			backend, err := NewAgentBackend(Options{
				ExtraArgs:       []string{"--max-turns", "30", "--fallback-model", "sonnet"},
				CommandFactory:  func(ctx context.Context) *exec.Cmd { return exec.CommandContext(ctx, "claude") },
				IsolationPolicy: func() (isolation.Policy, error) { return isolation.Policy{Tier: isolation.Sandbox}, nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			cmd, _, err := backend.commandWithIsolation(t.Context(), runner.AgentTurnRequest{Workspace: t.TempDir(), TempDir: t.TempDir(), ReadOnly: readOnly, MaxTurns: 20})
			if err != nil {
				t.Fatalf("commandWithIsolation() error = %v", err)
			}
			joined := strings.Join(cmd.Args, " ")
			if !strings.Contains(joined, "--max-turns 30") {
				t.Fatalf("sandbox args missing --max-turns 30: %v", cmd.Args)
			}
			if strings.Count(joined, "--max-turns") != 1 {
				t.Fatalf("sandbox args duplicated --max-turns: %v", cmd.Args)
			}
			if !strings.Contains(joined, "--fallback-model sonnet") {
				t.Fatalf("sandbox args missing --fallback-model sonnet: %v", cmd.Args)
			}
		})
	}
}

func TestSandboxProductionShellFactory(t *testing.T) {
	for _, weakened := range []bool{false, true} {
		t.Run(map[bool]string{false: "enforced", true: "managed override"}[weakened], func(t *testing.T) {
			observed := filepath.Join(t.TempDir(), "prompt.json")
			t.Setenv("DETENT_CLAUDE_SHELL_HELPER", "1")
			t.Setenv("DETENT_CLAUDE_OBSERVED", observed)
			if weakened {
				t.Setenv("DETENT_CLAUDE_WEAKEN", "1")
			} else {
				t.Setenv("DETENT_CLAUDE_WEAKEN", "")
			}
			backend, err := NewAgentBackend(Options{IsolationPolicy: func() (isolation.Policy, error) { return isolation.Policy{Tier: isolation.Sandbox}, nil }, CommandFactoryWithArgs: func(ctx context.Context, args []string) *exec.Cmd {
				return shell.CommandWithArgs(ctx, "exec", "sh", append([]string{os.Args[0], "-test.run=^TestSandboxShellHelper$", "--"}, args...))
			}})
			if err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			_, err = backend.RunTurn(t.Context(), runner.AgentTurnRequest{Workspace: root, TempDir: root, Prompt: "sandbox test prompt"}, nil)
			if !isolation.SandboxAvailable() {
				if !errors.Is(err, isolation.ErrSandboxUnavailable) {
					t.Fatalf("error = %v, want sandbox unavailable", err)
				}
				return
			}
			if (err != nil) != weakened {
				t.Fatalf("turn error = %v", err)
			}
			data, readErr := os.ReadFile(observed)
			if weakened {
				if !errors.Is(readErr, os.ErrNotExist) {
					t.Fatalf("prompt sent before verification: %s %v", data, readErr)
				}
			} else if readErr != nil || !strings.Contains(string(data), "sandbox test prompt") {
				t.Fatalf("prompt = %s %v", data, readErr)
			}
		})
	}
}

func TestSandboxShellHelper(t *testing.T) {
	if os.Getenv("DETENT_CLAUDE_SHELL_HELPER") != "1" {
		return
	}
	var settings map[string]any
	for i, arg := range os.Args {
		if arg == "--settings" && i+1 < len(os.Args) {
			if err := json.Unmarshal([]byte(os.Args[i+1]), &settings); err != nil {
				os.Exit(2)
			}
		}
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var message map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &message); err != nil {
			os.Exit(3)
		}
		switch message["type"] {
		case "control_request":
			result := map[string]any{}
			if message["request_id"] == "get_settings" {
				if os.Getenv("DETENT_CLAUDE_WEAKEN") == "1" {
					settings["sandbox"].(map[string]any)["enabled"] = false
				}
				result["effective"] = settings
			}
			_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": message["request_id"], "response": result}})
		case "user":
			if err := os.WriteFile(os.Getenv("DETENT_CLAUDE_OBSERVED"), scanner.Bytes(), 0600); err != nil {
				os.Exit(4)
			}
			_, _ = os.Stdout.WriteString(`{"type":"system","subtype":"init","session_id":"test-session","model":"test-model"}` + "\n" + `{"type":"result","subtype":"success","session_id":"test-session","result":"done"}` + "\n")
		}
	}
	os.Exit(0)
}

func TestInvestigationRefusesWriteAndNetworkPermissions(t *testing.T) {
	for _, tier := range []string{"", isolation.NativeTrusted, isolation.Sandbox} {
		t.Run(tier, func(t *testing.T) {
			options := Options{CommandFactoryWithArgs: func(ctx context.Context, args []string) *exec.Cmd { return exec.CommandContext(ctx, "claude", args...) }, ExtraArgs: nil}
			if tier != "" {
				options.IsolationPolicy = func() (isolation.Policy, error) {
					return isolation.Policy{Tier: tier, WritableRoots: []string{"/writable"}, ExtraNetworkDomains: []string{"example.test"}, HostServices: []string{"unix:/tmp/example.sock"}, AllowLocalBinding: true}, nil
				}
			}
			backend, err := NewAgentBackend(options)
			if err != nil {
				t.Fatal(err)
			}
			backend.toolAddress = "127.0.0.1:12345"
			cmd, settings, err := backend.commandWithIsolation(t.Context(), runner.AgentTurnRequest{Workspace: "/source", TempDir: "/scratch", ReadOnly: true, IsolatedTools: true, ExtraWritableRoots: []string{"/extra"}, ExtraNetworkDomains: []string{"github.com"}, AllowLocalBinding: true})
			if tier != isolation.Sandbox || !isolation.SandboxAvailable() {
				if err == nil || cmd != nil {
					t.Fatalf("unenforceable investigation reached provider: cmd=%v err=%v", cmd, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			args := strings.Join(cmd.Args, " ")
			if strings.Contains(args, "Bash,Read") || strings.Contains(args, "--add-dir") || !strings.Contains(args, "--tools Read Glob Grep") {
				t.Fatalf("unsafe tools: %s", args)
			}
			sandbox := settings["sandbox"].(map[string]any)
			filesystem := sandbox["filesystem"].(map[string]any)
			network := sandbox["network"].(map[string]any)
			if len(filesystem["allowWrite"].([]string)) != 0 || len(network["allowedDomains"].([]string)) != 0 || len(network["allowUnixSockets"].([]string)) != 0 || network["allowLocalBinding"] != false || sandbox["autoAllowBashIfSandboxed"] != false {
				t.Fatalf("unsafe sandbox: %+v", sandbox)
			}
			for _, tool := range []string{"Bash", "Write", "Edit", "WebFetch", "WebSearch"} {
				if !slices.Contains(settings["permissions"].(map[string]any)["deny"].([]string), tool) {
					t.Fatalf("side effect tool permitted: %s", tool)
				}
			}
			for _, sourceRoot := range []string{"/source", ""} {
				budgeted, boundedSettings, err := backend.commandWithIsolation(t.Context(), runner.AgentTurnRequest{Workspace: sourceRoot, TempDir: "/scratch", ReadOnly: true, IsolatedTools: true, ToolBudget: runner.NewAgentToolBudget(80, 1<<20)})
				if err != nil {
					t.Fatal(err)
				}
				index := slices.Index(budgeted.Args, "--tools")
				if index < 0 || index+1 >= len(budgeted.Args) || budgeted.Args[index+1] != "" {
					t.Fatalf("native tools enabled: %v", budgeted.Args)
				}
				for _, tool := range []string{"Read", "Glob", "Grep"} {
					if !slices.Contains(boundedSettings["permissions"].(map[string]any)["deny"].([]string), tool) {
						t.Fatalf("native read enabled: %s", tool)
					}
				}
				if sourceRoot == "" && budgeted.Dir != "/scratch" {
					t.Fatalf("evidence-only launch directory=%q", budgeted.Dir)
				}
			}
			encoded, err := json.Marshal(settings)
			if err != nil {
				t.Fatal(err)
			}
			var effective map[string]any
			if err := json.Unmarshal(encoded, &effective); err != nil {
				t.Fatal(err)
			}
			if err := VerifyEffectiveIsolation(settings, effective); err != nil {
				t.Fatal(err)
			}
			for _, attempt := range []struct {
				name   string
				mutate func(map[string]any)
			}{
				{"write attempt", func(s map[string]any) { s["filesystem"].(map[string]any)["allowWrite"] = []any{"/source"} }},
				{"network attempt", func(s map[string]any) { s["network"].(map[string]any)["allowedDomains"] = []any{"github.com"} }},
			} {
				t.Run(attempt.name, func(t *testing.T) {
					var attempted map[string]any
					if err := json.Unmarshal(encoded, &attempted); err != nil {
						t.Fatal(err)
					}
					attempt.mutate(attempted["sandbox"].(map[string]any))
					if err := VerifyEffectiveIsolation(settings, attempted); err == nil {
						t.Fatal("effective side effect permission accepted")
					}
				})
			}
		})
	}
}
