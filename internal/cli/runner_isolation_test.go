package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/claudecode"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

func TestProbeBackendTiers(t *testing.T) {
	for _, test := range []struct {
		name, tier                    string
		sprite, native, sandbox, hang bool
		want                          []string
		wantReasons                   map[string]string
	}{
		{name: "machine both", tier: isolation.NativeTrusted, native: true, sandbox: true, want: []string{isolation.NativeTrusted, isolation.Sandbox}},
		{name: "machine native only", native: true, want: []string{isolation.NativeTrusted}, wantReasons: map[string]string{isolation.Sandbox: "backend sandbox tooling is unavailable"}},
		{name: "machine unavailable", want: []string{}, wantReasons: map[string]string{isolation.NativeTrusted: "native version or login failed", isolation.Sandbox: "backend sandbox tooling is unavailable"}},
		{name: "full access Sprite skips hanging optional sandbox", tier: isolation.NativeTrusted, sprite: true, native: true, hang: true, want: []string{isolation.NativeTrusted}},
		{name: "full access Sprite native failure", tier: isolation.NativeTrusted, sprite: true, hang: true, want: []string{}, wantReasons: map[string]string{isolation.NativeTrusted: "native version or login failed"}},
		{name: "sandbox Sprite still probes", tier: isolation.Sandbox, sprite: true, native: true, sandbox: true, want: []string{isolation.NativeTrusted, isolation.Sandbox}},
		{name: "sandbox Sprite failure", tier: isolation.Sandbox, sprite: true, native: true, want: []string{isolation.NativeTrusted}, wantReasons: map[string]string{isolation.Sandbox: "backend sandbox tooling is unavailable"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				got, reasons := probeBackendTiers(ctx, workflowconfig.AgentBackend{}, isolation.Policy{Tier: test.tier}, test.sprite, func(ctx context.Context, _ workflowconfig.AgentBackend, policy isolation.Policy) error {
					if policy.Tier == isolation.NativeTrusted {
						if test.native {
							return nil
						}
						return errors.New("native version or login failed")
					}
					if test.hang {
						<-ctx.Done()
						return ctx.Err()
					}
					if test.sandbox {
						return nil
					}
					return errors.New("backend sandbox tooling is unavailable")
				})
				if ctx.Err() != nil {
					t.Fatalf("optional probe invalidated completed native checks: %v", ctx.Err())
				}
				if len(reasons) != len(test.wantReasons) {
					t.Fatalf("reasons = %#v, want %#v", reasons, test.wantReasons)
				}
				for tier, reason := range test.wantReasons {
					if reasons[tier] != reason {
						t.Fatalf("%s reason = %q, want %q", tier, reasons[tier], reason)
					}
				}
				if !reflect.DeepEqual(got, test.want) {
					t.Fatalf("tiers = %v, want %v", got, test.want)
				}
			})
		})
	}
}

func TestBackendVersionAtLeast(t *testing.T) {
	for _, test := range []struct {
		output string
		want   bool
	}{
		{"codex-cli 0.159.2", true}, {"codex-cli 0.160.0", true},
		{"codex-cli 0.159.1", false}, {"unknown", false}, {"codex-cli 1.0.0", true},
	} {
		t.Run(test.output, func(t *testing.T) {
			if got := backendVersionAtLeast([]byte(test.output), [3]int{0, 159, 2}); got != test.want {
				t.Fatalf("version supported = %v, want %v", got, test.want)
			}
		})
	}
}

func TestProbeBackendRejectsUnsupportedCommand(t *testing.T) {
	backend := workflowconfig.AgentBackend{Kind: workflowconfig.AgentBackendCodex, Command: "codex app-server --dangerously-bypass-approvals-and-sandbox"}
	if err := probeBackendIsolation(t.Context(), backend, isolation.Policy{Tier: isolation.Sandbox}); err == nil {
		t.Fatal("unsafe command advertised sandbox")
	}
}

func TestProbeBackendIsolationCallerDeadlineExpiryReportsIncompleteProbe(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	backend := workflowconfig.AgentBackend{
		Kind:    workflowconfig.AgentBackendClaudeCode,
		Command: "sh -c 'sleep 30 & wait'",
	}
	err := probeBackendIsolation(ctx, backend, isolation.Policy{Tier: isolation.NativeTrusted})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("probeBackendIsolation() error = %v, want context.DeadlineExceeded", err)
	}
	problem := backendReadinessProblem("example-project/claude", backend.Kind, isolation.NativeTrusted, "linux", err)
	if problem.Code != "backend_probe_failed" {
		t.Fatalf("problem.Code = %q, want backend_probe_failed", problem.Code)
	}
}

func TestBackendProbeReapsDescendantPipes(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	cmd := backendProbeCommand(ctx, "sh -c 'sleep 30 & wait'", "sh", nil)
	_, err := runBackendProbe(ctx, cmd)
	if err == nil {
		t.Fatal("probe ignored cancellation")
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("probe pipe cleanup took %v", elapsed)
	}
}

func TestBackendReadinessProblem(t *testing.T) {
	for _, test := range []struct {
		name, subject, kind, tier, goos, command, output, fix string
		signedOut                                             bool
	}{
		{"codex signed out", "codex", workflowconfig.AgentBackendCodex, "", "linux", "codex login status", "Not logged in", "detent hub runner login codex", true},
		{"claude signed out", "prj_example/claude-work", workflowconfig.AgentBackendClaudeCode, "", "linux", "claude auth status --json", `{"loggedIn":false}`, "detent hub runner login claude-work", true},
		{"antigravity signed out", "prj_example/agy", workflowconfig.AgentBackendAntigravity, "", "linux", "agy models", "Error: Please sign in to view available models.", "detent hub runner login agy", true},
		{"signed out backend ID quoted", "prj_example/my 'agy' backend", workflowconfig.AgentBackendAntigravity, "", "linux", "agy models", "Error: Please sign in to view available models.", `detent hub runner login 'my '\''agy'\'' backend'`, true},
		{"antigravity missing", "codex", workflowconfig.AgentBackendAntigravity, isolation.NativeTrusted, "linux", "agy --version", "sh: 1: agy: not found", "", false},
		{"codex killed", "codex", workflowconfig.AgentBackendCodex, isolation.NativeTrusted, "darwin", "codex login status", "signal: killed", "", false},
		{"claude killed", "codex", workflowconfig.AgentBackendClaudeCode, isolation.NativeTrusted, "linux", "claude auth status --json", "signal: killed", "", false},
		{"codex missing", "codex", workflowconfig.AgentBackendCodex, isolation.NativeTrusted, "linux", "codex --version", "codex: command not found", "npm install -g @openai/codex", false},
		{"codex missing default shell", "codex", workflowconfig.AgentBackendCodex, isolation.NativeTrusted, "linux", "codex --version", "sh: 1: codex: not found", "npm install -g @openai/codex", false},
		{"claude missing default shell", "codex", workflowconfig.AgentBackendClaudeCode, isolation.NativeTrusted, "linux", "claude --version", "sh: 1: claude: not found", "npm install -g @anthropic-ai/claude-code", false},
		{"sandbox", "codex", workflowconfig.AgentBackendCodex, isolation.Sandbox, "linux", "codex sandbox", "operation not permitted", "", false},
		{"app-server tooling missing", "codex", workflowconfig.AgentBackendCodex, isolation.NativeTrusted, "linux", "codex app-server", "Codex could not find bubblewrap on PATH", "sudo apt-get install bubblewrap socat", false},
		{"sandbox tooling missing", "codex", workflowconfig.AgentBackendCodex, isolation.Sandbox, "linux", "codex sandbox", "bwrap: command not found", "sudo apt-get install bubblewrap socat", false},
		{"sandbox tooling missing default shell", "codex", workflowconfig.AgentBackendCodex, isolation.Sandbox, "linux", "codex sandbox", "sh: 1: bwrap: not found", "sudo apt-get install bubblewrap socat", false},
		{"sandbox socket tooling missing", "codex", workflowconfig.AgentBackendClaudeCode, isolation.Sandbox, "linux", "claude --print", "socat: no such file or directory", "sudo apt-get install bubblewrap socat", false},
		{"host repair", "codex", workflowconfig.AgentBackendCodex, isolation.Sandbox, "darwin", "codex sandbox", "bwrap: command not found", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := backendReadinessProblem(test.subject, test.kind, test.tier, test.goos, &backendCheckError{Check: test.command, Err: errors.New(test.output), SignedOut: test.signedOut})
			if p.Check != test.command || p.ErrorOutput != test.output || p.FixCommand != test.fix || !strings.HasPrefix(p.Subject, test.subject) {
				t.Fatalf("problem=%+v", p)
			}
			if test.output == "signal: killed" && p.Code != "backend_probe_failed" {
				t.Fatalf("killed probe reported missing backend: %+v", p)
			}
			if test.goos == "linux" && (strings.Contains(test.output, "bwrap") || strings.Contains(test.output, "bubblewrap") || strings.Contains(test.output, "socat")) {
				if p.Code != "backend_missing" || !strings.Contains(p.Message, "missing from PATH") {
					t.Fatalf("missing prerequisite was not identified: %+v", p)
				}
			}
			if test.signedOut && p.Message != "not signed in" {
				t.Fatalf("message=%q", p.Message)
			}
			if err := runnerauth.ValidateReportedProblems([]runnerauth.Problem{p}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestProbeRunnerIsolationWorkflowFailures(t *testing.T) {
	for _, test := range []struct {
		name, content, ref            string
		cancel, deadline, wantProblem bool
	}{
		{name: "canceled git load", ref: "origin/HEAD", cancel: true},
		{name: "expired git load", ref: "origin/HEAD", deadline: true},
		{name: "missing workflow", wantProblem: true},
		{name: "parse error", content: "---\ntracker: [\n---\n", wantProblem: true},
		{name: "parse error despite cancellation", content: "---\ntracker: [\n---\n", cancel: true, wantProblem: true},
		{name: "missing workflow despite deadline", deadline: true, wantProblem: true},
		{name: "git failure", ref: "HEAD^{invalid}", wantProblem: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			workflow := filepath.Join(root, "WORKFLOW.md")
			if test.content != "" {
				if err := os.WriteFile(workflow, []byte(test.content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if test.cancel {
				cancel()
			}
			if test.deadline {
				var stop context.CancelFunc
				ctx, stop = context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer stop()
			}
			report, problems := probeRunnerIsolation(ctx, globalconfig.Config{Projects: []globalconfig.Project{{ID: "example-project", Workdir: root, Workflow: workflow, WorkflowRef: test.ref}}})
			if len(report) != 0 || (len(problems) != 0) != test.wantProblem {
				t.Fatalf("report=%v problems=%+v", report, problems)
			}
			if test.wantProblem && (len(problems) != 1 || problems[0].Code != "settings_invalid" || problems[0].Check != "load workflow") {
				t.Fatalf("workflow failure was lost: %+v", problems)
			}
		})
	}
}

func TestProbeRunnerIsolationNativeProjectMapping(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	workflow := filepath.Join(root, "WORKFLOW.md")
	missingClaude := filepath.Join(root, "missing-claude")
	content := "---\ntracker:\n  kind: hub_native\nagents:\n  backends:\n  - id: design\n    kind: claude_code\n    command: " + strconv.Quote(missingClaude) + "\n---\nWork the issue.\n"
	if err := os.WriteFile(workflow, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := globalconfig.Config{
		Projects: []globalconfig.Project{{ID: "local", Workdir: root, Workflow: workflow}},
		Client:   globalconfig.HubClient{NativeProjects: map[string]string{"local": "prj_example"}},
	}

	report, problems := probeRunnerIsolation(t.Context(), cfg)
	if _, ok := report["prj_example/design"]; !ok {
		t.Fatalf("report keys = %v, want prj_example/design", report)
	}
	if !runnerauth.BackendExecutableMissing(problems, "prj_example", "design") {
		t.Fatalf("BackendExecutableMissing(prj_example, design) = false for problems %+v", problems)
	}
	if runnerauth.BackendExecutableMissing(problems, "prj_other", "design") {
		t.Fatalf("BackendExecutableMissing matched unrelated project for problems %+v", problems)
	}
	for _, extra := range api.IsolationProblems(report, isolation.NativeTrusted, problems) {
		if extra.Code == "backend_missing" && extra.ProjectID == "" {
			t.Fatalf("IsolationProblems emitted unscoped duplicate backend_missing: %+v", extra)
		}
	}

	now := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	signInFailure := runnerauth.Problem{
		Code:       "backend_missing",
		ProjectID:  "prj_example",
		Subject:    "design",
		Check:      runnerauth.ProviderSignInCheck,
		Message:    "not signed in",
		FixHint:    "Sign in on this runner, then wait for its next heartbeat.",
		FixCommand: "claude auth login",
	}
	runner := runnerauth.Runner{
		Health:          "online",
		LastHeartbeatAt: now,
		Problems:        append(slices.Clone(problems), signInFailure),
	}
	runnerfleet.ApplyProblemView(&runner, "example-sprite", now)

	visible := map[string]bool{"prj_example": true}
	filtered := slices.DeleteFunc(slices.Clone(runner.Problems), func(p runnerauth.Problem) bool {
		return p.ProjectID != "" && !visible[p.ProjectID]
	})
	var hasInstall, hasLogin bool
	for _, p := range filtered {
		if p.ProjectID == "prj_example" && p.FixCommand == "npm install -g @anthropic-ai/claude-code" {
			hasInstall = true
		}
		if p.FixCommand == "claude auth login" {
			hasLogin = true
		}
	}
	if !hasInstall || hasLogin {
		t.Fatalf("filtered Sprite problems = %+v, want install action visible and login action absent", filtered)
	}

	hidden := slices.DeleteFunc(slices.Clone(runner.Problems), func(p runnerauth.Problem) bool {
		return p.ProjectID != "" && p.ProjectID != "prj_other"
	})
	for _, p := range hidden {
		if p.FixCommand == "npm install -g @anthropic-ai/claude-code" {
			t.Fatalf("install action leaked past project grant filter: %+v", hidden)
		}
	}

	_, wfProblems := probeRunnerIsolation(t.Context(), globalconfig.Config{
		Projects: []globalconfig.Project{{ID: "local", Workdir: root, Workflow: filepath.Join(root, "missing-workflow.md")}},
		Client:   globalconfig.HubClient{NativeProjects: map[string]string{"local": "prj_example"}},
	})
	if len(wfProblems) != 1 || wfProblems[0].ProjectID != "prj_example" || wfProblems[0].Subject != "prj_example/workflow" {
		t.Fatalf("workflow load problems = %+v, want project prj_example and subject prj_example/workflow", wfProblems)
	}
}

type stubIsolationTierScheduling string

func (s stubIsolationTierScheduling) IsolationTier() string { return string(s) }

func TestAllowsNativeTrustedRemoteChecks(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		scheduling any
		policy     func() (isolation.Policy, error)
		want       bool
	}{
		{
			name:       "explicit native-trusted policy allows",
			scheduling: stubIsolationTierScheduling(isolation.Sandbox),
			policy:     func() (isolation.Policy, error) { return isolation.Policy{Tier: isolation.NativeTrusted}, nil },
			want:       true,
		},
		{
			name:       "explicit sandbox policy denies even if scheduling reports native-trusted",
			scheduling: stubIsolationTierScheduling(isolation.NativeTrusted),
			policy:     func() (isolation.Policy, error) { return isolation.Policy{Tier: isolation.Sandbox}, nil },
			want:       false,
		},
		{
			name:       "enrolled runner stub falls back to scheduling native-trusted tier",
			scheduling: stubIsolationTierScheduling(isolation.NativeTrusted),
			policy:     runnerIsolationPolicy("/tmp/identity.json"),
			want:       true,
		},
		{
			name:       "enrolled runner stub denies scheduling sandbox tier",
			scheduling: stubIsolationTierScheduling(isolation.Sandbox),
			policy:     runnerIsolationPolicy("/tmp/identity.json"),
			want:       false,
		},
		{
			name:       "enrolled runner stub denies missing tier",
			scheduling: stubIsolationTierScheduling(""),
			policy:     runnerIsolationPolicy("/tmp/identity.json"),
			want:       false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := allowsNativeTrustedRemoteChecks(tc.scheduling, tc.policy); got != tc.want {
				t.Fatalf("allowsNativeTrustedRemoteChecks() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClaudeMismatchVerifySandboxCommandClassifiesAsTierUnavailable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture requires Unix")
	}
	t.Parallel()
	settings, err := claudecode.IsolationSettings(isolation.Policy{
		Tier:          isolation.Sandbox,
		WritableRoots: []string{t.TempDir()},
	})
	if err != nil {
		t.Fatalf("claudecode.IsolationSettings() error = %v", err)
	}
	script := `
IFS= read -r _
printf '%s\n' '{"type":"control_response","response":{"subtype":"success","request_id":"initialize","response":{}}}'
IFS= read -r _
printf '%s\n' '{"type":"control_response","response":{"subtype":"success","request_id":"get_settings","response":{"effective":{"sandbox":{"enabled":false}}}}}'
sleep 30
`
	cmd := exec.CommandContext(t.Context(), "sh", "-c", script)
	verifyErr := claudecode.VerifySandboxCommand(t.Context(), cmd, settings)
	if verifyErr == nil {
		t.Fatal("VerifySandboxCommand() error = nil, want definitive settings mismatch")
	}
	if !strings.Contains(verifyErr.Error(), "claude effective settings do not enforce runner isolation") {
		t.Fatalf("VerifySandboxCommand() error = %v, want settings mismatch", verifyErr)
	}
	problem := backendReadinessProblem("example-project/claude", workflowconfig.AgentBackendClaudeCode, isolation.Sandbox, runtime.GOOS, &backendCheckError{
		Check: "claude --print",
		Err:   verifyErr,
	})
	if problem.Code != "tier_unavailable" {
		t.Fatalf("backendReadinessProblem().Code = %q (problem=%+v), want tier_unavailable", problem.Code, problem)
	}
}
