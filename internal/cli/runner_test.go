package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/antigravity"
	"github.com/digitaldrywood/detent/internal/budget"
	"github.com/digitaldrywood/detent/internal/codex"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gobudget"
	"github.com/digitaldrywood/detent/internal/hubclient"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	projectpkg "github.com/digitaldrywood/detent/internal/project"
	runnerpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/serviceapi"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/testutil/projectfixture"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"

	"gopkg.in/yaml.v3"
)

var errProjectFactoryStub = errors.New("project factory stub")

func TestBuildRunnerReturnsRunner(t *testing.T) {
	t.Parallel()

	cfg := workflowconfig.Default()
	cfg.Tracker.Kind = workflowconfig.TrackerHubNative
	cfg.Workspace.Root = t.TempDir()

	run, err := buildRunner(workflowconfig.Workflow{Config: cfg}, "alpha", "", globalconfig.Memory{}, gobudget.Budget{}, nil, nil, serviceapi.Connection{})
	if err != nil {
		t.Fatalf("buildRunner() error = %v", err)
	}
	if run == nil {
		t.Fatal("buildRunner() = nil, want non-nil runner")
	}
	if _, ok := run.(*sshRunner); !ok {
		t.Fatalf("buildRunner() = %T, want SSH-capable runner", run)
	}
}

func TestBuildRunnerDependenciesCarriesServiceConnection(t *testing.T) {
	t.Parallel()

	cfg := workflowconfig.Default()
	cfg.Tracker.Kind = workflowconfig.TrackerHubNative
	cfg.Workspace.Root = testenv.TempDir(t)
	cfg.Workspace.Kind = workspace.KindFilesystem
	cfg.Hooks.AfterCreate = "printf A > hook-marker"
	connection := serviceapi.Connection{Address: "100.111.222.33:4100", DispositionToken: "worker-token"}

	deps, err := buildRunnerDependencies(workflowconfig.Workflow{Config: cfg}, "alpha", "", globalconfig.Memory{}, nil, nil, connection)
	if err != nil {
		t.Fatalf("buildRunnerDependencies() error = %v", err)
	}
	if deps.ServiceConnection != connection {
		t.Fatalf("ServiceConnection = %#v, want %#v", deps.ServiceConnection, connection)
	}
	cfg.Hooks.AfterCreate = "printf B > hook-marker"
	backend, err := deps.WorkspaceFactory(cfg, deps.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	for index, test := range []struct {
		backend workspace.Backend
		marker  string
	}{{deps.Workspace, "A"}, {backend, "B"}} {
		info, err := test.backend.Create(t.Context(), workspace.Issue{ID: strconv.Itoa(index), Identifier: "owner/repository#" + strconv.Itoa(index+1)})
		if err != nil {
			t.Fatal(err)
		}
		content, err := os.ReadFile(filepath.Join(info.Path, "hook-marker"))
		if err != nil || string(content) != test.marker {
			t.Fatalf("hook = %q, want %s, error = %v", content, test.marker, err)
		}
	}
}

func TestServiceConnectionForProjectUsesScopedToken(t *testing.T) {
	t.Parallel()

	base := serviceapi.Connection{Address: "100.111.222.33:4100", DispositionToken: "old-worker-token"}
	got := serviceConnectionForProject(base, "alpha", func(projectID string) string {
		return "worker-token-for-" + projectID
	})
	if got.Address != base.Address || got.DispositionToken != "worker-token-for-alpha" {
		t.Fatalf("serviceConnectionForProject() = %#v, want address %q and project token", got, base.Address)
	}
	if base.DispositionToken != "old-worker-token" {
		t.Fatalf("base connection mutated = %#v", base)
	}
}

func TestBuildRunnerSupportsClaudeCodeBackendRoutes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-git subprocess runner test in -short mode")
	}
	t.Parallel()

	source := initRunnerSourceRepo(t)
	claudeCommand, argsPath, stdinPath, scratchRecordPath := writeRunnerClaudeStub(t)
	sessionStore := &runnerSessionStore{sessionID: 833}
	startedAt := time.Date(2026, 7, 2, 13, 30, 0, 0, time.UTC)

	workflow, err := workflowconfig.ParseWorkflow([]byte(`---
tracker:
  kind: hub_native
workspace:
  root: ` + strconv.Quote(filepath.Join(t.TempDir(), "workspaces")) + `
agents:
  backends:
    - id: codex-main
      kind: codex
      command: codex app-server
    - id: claude-worker
      kind: claude_code
      command: ` + strconv.Quote(runnerShellQuote(claudeCommand)) + `
      provider: custom
      options:
        effort: high
        permission_mode: acceptEdits
        allowed_tools:
          - Bash
          - Edit
        disallowed_tools:
          - WebFetch
        include_partial_messages: true
        turn_timeout_ms: 60000
        stall_timeout_ms: 0
        shell: sh
        extra_args:
          - --custom
          - value
  routes:
    - name: validator-codex
      role: validator
      backend: codex-main
      model: gpt-5-codex
    - name: code-claude
      backend: claude-worker
      model: fable
      default: true
---
Prompt {{ issue.identifier }}
`))
	if err != nil {
		t.Fatalf("ParseWorkflow() error = %v", err)
	}
	if err := workflow.Config.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}

	deps, err := buildRunnerDependencies(workflow, "detent", source, globalconfig.Memory{}, sessionStore, nil, serviceapi.Connection{})
	if err != nil {
		t.Fatalf("buildRunnerDependencies() error = %v", err)
	}
	// The Claude stub leaves no orphan processes. Substitute the existing
	// reaper dependency rather than spawning a PATH stub under a real deadline.
	var reapedPaths []string
	deps.ReapWorkspaceProcesses = func(_ context.Context, path string, _ time.Duration) (int, error) {
		info, err := os.Stat(path)
		if err != nil {
			return 0, fmt.Errorf("inspect reaper target: %w", err)
		}
		if !info.IsDir() {
			return 0, fmt.Errorf("reaper target %q is not a directory", path)
		}
		reapedPaths = append(reapedPaths, path)
		return 0, nil
	}
	run, err := runnerpkg.NewRunner(deps)
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	result, err := run.Run(ctx, runnerpkg.RunRequest{
		Issue: connector.Issue{
			ID:         "issue-833",
			Identifier: "digitaldrywood/detent#833",
			Title:      "Wire claude_code into agent backend factory",
			BranchName: "detent/issue-833",
		},
		StartedAt: startedAt,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	if len(reapedPaths) == 0 {
		t.Fatal("workspace reaper was not called")
	}
	scratchPath := readRunnerFile(t, scratchRecordPath)
	if !filepath.IsAbs(scratchPath) {
		t.Fatalf("Claude scratch path = %q, want an absolute path", scratchPath)
	}
	for _, path := range reapedPaths {
		if path != scratchPath {
			t.Errorf("reaped path = %q, want Claude scratch %q", path, scratchPath)
		}
	}
	if _, err := os.Lstat(scratchPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Claude scratch cleanup: %v", err)
	}

	if result.FinalState != runnerpkg.FinalStateCompleted || result.Output != "claude streamed" {
		t.Fatalf("Run() result = %#v, want completed claude streamed output", result)
	}
	if result.Tokens.InputTokens != 11 || result.Tokens.OutputTokens != 5 || result.Tokens.TotalTokens != 16 {
		t.Fatalf("Run() tokens = %#v, want final claude usage", result.Tokens)
	}
	if sessionStore.started.Model != "" || sessionStore.started.RequestedModel != "fable" || sessionStore.usage.Model != "fable" {
		t.Fatalf("recorded models = start resolved %q requested %q usage %q, want unresolved/fable/fable", sessionStore.started.Model, sessionStore.started.RequestedModel, sessionStore.usage.Model)
	}
	if sessionStore.started.RuntimeIdentity.Provider.Value != "custom" || sessionStore.started.RuntimeIdentity.ReasoningEffort.Value != "high" {
		t.Fatalf("configured runtime identity = %#v, want custom provider and high effort", sessionStore.started.RuntimeIdentity)
	}
	if result.RuntimeIdentity.ResolvedModel.Value != "fable" || result.RuntimeIdentity.ReasoningEffort.Value != "high" {
		t.Fatalf("resolved runtime identity = %#v, want runtime fable and configured high effort", result.RuntimeIdentity)
	}
	if sessionStore.phase.EndpointFamily != workflowconfig.AgentBackendClaudeCode {
		t.Fatalf("WorkflowPhaseEvent EndpointFamily = %q, want claude_code", sessionStore.phase.EndpointFamily)
	}
	if sessionStore.phase.TotalTokens != 16 {
		t.Fatalf("WorkflowPhaseEvent TotalTokens = %d, want 16", sessionStore.phase.TotalTokens)
	}

	args := readRunnerLines(t, argsPath)
	if slices.Contains(args, "--max-turns") {
		t.Fatalf("Claude implementation received a turn limit: %q", args)
	}
	wantPrefix := []string{
		"-p", "--output-format", "stream-json", "--verbose",
		"--model", "fable",
		"--effort", "high",
		"--permission-mode", "acceptEdits",
		"--allowedTools", "Bash", "Edit",
		"--disallowedTools", "WebFetch",
		"--include-partial-messages",
	}
	if len(args) < len(wantPrefix) {
		t.Fatalf("claude args = %#v, want prefix %#v", args, wantPrefix)
	}
	if !runnerStringPrefix(args, wantPrefix) {
		t.Fatalf("claude args = %#v, want prefix %#v", args, wantPrefix)
	}
	if len(args) < 2 || args[len(args)-2] != "--custom" || args[len(args)-1] != "value" {
		t.Fatalf("claude args = %#v, want extra args at end", args)
	}
	stdin := readRunnerFile(t, stdinPath)
	if !strings.Contains(stdin, "Prompt digitaldrywood/detent#833") {
		t.Fatalf("claude stdin = %q, want rendered issue prompt", stdin)
	}
}

func TestBuildAgentBackendUnsupportedKindNamesSupportedKinds(t *testing.T) {
	t.Parallel()

	_, err := buildAgentBackend(workflowconfig.AgentBackend{
		ID:      "local-llama",
		Kind:    "llama",
		Command: "llama",
	})
	if err == nil {
		t.Fatal("buildAgentBackend() error = nil, want unsupported kind")
	}
	for _, want := range []string{"unsupported agent backend kind \"llama\"", "supported kinds: codex, claude_code"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("buildAgentBackend() error = %v, missing %q", err, want)
		}
	}
}

func TestBuildRunnerUsesTopLevelPricingPath(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name, tracker string
		wantLoadError bool
	}{
		{name: "native defers approved pricing", tracker: workflowconfig.TrackerHubNative},
		{name: "non-native loads local pricing", tracker: workflowconfig.TrackerGitHub, wantLoadError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := workflowconfig.Default()
			cfg.Tracker.Kind = tt.tracker
			cfg.Workspace.Root = t.TempDir()
			cfg.Budget.PricingPath = filepath.Join(t.TempDir(), "missing-models.yaml")

			_, err := buildRunner(workflowconfig.Workflow{Config: cfg}, "alpha", "", globalconfig.Memory{}, gobudget.Budget{}, nil, nil, serviceapi.Connection{})
			if tt.wantLoadError {
				if err == nil || !strings.Contains(err.Error(), "load pricing") {
					t.Fatalf("buildRunner() error = %v, want load pricing error", err)
				}
			} else if err != nil {
				t.Fatalf("buildRunner() error = %v, want startup success", err)
			}
		})
	}
}

func TestBuildBudgetDispatchGuards(t *testing.T) {
	t.Parallel()

	disabled := workflowconfig.Default().Budget
	checker, estimator, err := buildBudgetDispatchGuards("alpha", disabled, nil, nil)
	if err != nil {
		t.Fatalf("buildBudgetDispatchGuards(disabled) error = %v", err)
	}
	if checker != nil || estimator != nil {
		t.Fatalf("disabled guards = %T/%T, want nil guards", checker, estimator)
	}

	enabled := disabled
	enabled.Enabled = true
	enabled.BillingMode = workflowconfig.BillingModeMetered
	_, _, err = buildBudgetDispatchGuards("alpha", enabled, &runnerSessionStore{}, nil)
	if !errors.Is(err, budget.ErrMissingSpendStore) {
		t.Fatalf("buildBudgetDispatchGuards(missing spend store) error = %v, want ErrMissingSpendStore", err)
	}

	subscription := enabled
	subscription.BillingMode = workflowconfig.BillingModeSubscription
	checker, estimator, err = buildBudgetDispatchGuards("alpha", subscription, &runnerSessionStore{}, nil)
	if err != nil {
		t.Fatalf("buildBudgetDispatchGuards(subscription) error = %v", err)
	}
	if checker == nil || estimator != nil {
		t.Fatalf("subscription guards = %T/%T, want advisory checker and nil estimator", checker, estimator)
	}
	decision, err := checker.CheckDispatch(t.Context(), budget.DispatchRequest{Model: "gpt-5", Estimate: budget.TokenEstimate{TotalTokens: 1_000_000}})
	if err != nil || !decision.Allowed || decision.Refusal != nil {
		t.Fatalf("subscription decision = %#v, error = %v, want allowed", decision, err)
	}

	ctx := context.Background()
	clients := newBudgetPostgresFixture(t, true)
	storeBackend := clients["org_example"]["quiet"]

	checker, estimator, err = buildBudgetDispatchGuards("alpha", enabled, storeBackend, nil)
	if err != nil {
		t.Fatalf("buildBudgetDispatchGuards(enabled) error = %v", err)
	}
	if checker == nil || estimator == nil {
		t.Fatalf("enabled guards = %T/%T, want checker and estimator", checker, estimator)
	}

	estimate, err := estimator.EstimateDispatch(ctx, "gpt-history")
	if err != nil {
		t.Fatalf("EstimateDispatch() error = %v", err)
	}
	if estimate.Sessions != 5 || estimate.InputTokens != 50 {
		t.Fatalf("EstimateDispatch() = %#v, want five-session p90 input 50", estimate)
	}
}

func TestBuildBudgetDispatchGuardsIsolatesProjectDailySpend(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	clients := newBudgetPostgresFixture(t, false)
	now := time.Date(2026, 7, 12, 20, 0, 0, 0, time.UTC)

	cfg := workflowconfig.Default().Budget
	cfg.Enabled = true
	cfg.BillingMode = workflowconfig.BillingModeMetered
	cfg.PerDayMaxUSD = 100
	pricing := budget.PricingTable{"gpt-test": {USDPerInputToken: 1}}
	for _, tt := range []struct {
		projectID string
		wantAllow bool
	}{
		{projectID: "quiet", wantAllow: true},
		{projectID: "busy", wantAllow: false},
	} {
		t.Run(tt.projectID, func(t *testing.T) {
			checker, _, err := buildBudgetDispatchGuards(tt.projectID, cfg, clients["org_example"][tt.projectID], pricing)
			if err != nil {
				t.Fatalf("buildBudgetDispatchGuards() error = %v", err)
			}
			decision, err := checker.CheckDispatch(ctx, budget.DispatchRequest{Model: "gpt-test", Now: now, Estimate: budget.TokenEstimate{InputTokens: 1}})
			if err != nil {
				t.Fatalf("CheckDispatch() error = %v", err)
			}
			if decision.Allowed != tt.wantAllow {
				t.Fatalf("Allowed = %t, want %t; refusal = %#v", decision.Allowed, tt.wantAllow, decision.Refusal)
			}
			if !tt.wantAllow && (decision.Refusal == nil || decision.Refusal.CurrentSpendUSD != 200) {
				t.Fatalf("Refusal = %#v, want project-scoped current spend 200", decision.Refusal)
			}
		})
	}
}

func TestBuildCodexCommandUsesConfiguredShell(t *testing.T) {
	t.Parallel()

	cfg := workflowconfig.Default()
	cfg.Codex.Command = "codex app-server --experimental"
	cfg.Codex.Shell = "bash"

	cmd := buildCodexCommand(context.Background(), cfg)
	if got := strings.Join(cmd.Args, "\x00"); got != "bash\x00-c\x00codex app-server --experimental" {
		t.Fatalf("Args = %#v, want bash -c configured command", cmd.Args)
	}
}

func TestBuildCodexCommandEnablesQuestionsOnlyForConversationTurns(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		conversation bool
		want         string
	}{
		{name: "ordinary turn keeps the configured command", want: "bash\x00-c\x00codex app-server"},
		{name: "conversation turn enables questions", conversation: true, want: "bash\x00-c\x00codex app-server --enable default_mode_request_user_input"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			if test.conversation {
				ctx = codex.WithConversationTurn(ctx)
			}
			cmd := buildCodexCommandFromConfig(ctx, " codex app-server ", "bash")
			if got := strings.Join(cmd.Args, "\x00"); got != test.want {
				t.Fatalf("Args = %q, want %q", got, test.want)
			}
		})
	}
}

func TestWithCodexQuestionFeature(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, command, want string
	}{
		{name: "app-server gains the feature", command: "codex app-server", want: "codex app-server --enable default_mode_request_user_input"},
		{name: "explicit stdio keeps its args", command: "codex app-server --stdio", want: "codex app-server --stdio --enable default_mode_request_user_input"},
		{name: "already enabled", command: "codex app-server --enable default_mode_request_user_input", want: "codex app-server --enable default_mode_request_user_input"},
		{name: "already set through config", command: "codex app-server -c features.default_mode_request_user_input=false", want: "codex app-server -c features.default_mode_request_user_input=false"},
		{name: "other commands untouched", command: "codex exec", want: "codex exec"},
		{name: "empty", command: "", want: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := withCodexQuestionFeature(test.command); got != test.want {
				t.Fatalf("withCodexQuestionFeature(%q) = %q, want %q", test.command, got, test.want)
			}
		})
	}
}

func TestBuildWorkspaceBackendUsesProjectWorkdirAsSourceRoot(t *testing.T) {
	t.Parallel()

	source := initRunnerSourceRepo(t)
	cfg := workflowconfig.Default()
	cfg.Tracker.Kind = workflowconfig.TrackerHubNative
	cfg.Workspace.Root = filepath.Join(t.TempDir(), "workspaces")
	cfg.Workspace.SourceRoot = ""

	backend, err := buildWorkspaceBackend(cfg, source, nil)
	if err != nil {
		t.Fatalf("buildWorkspaceBackend() error = %v", err)
	}

	info, err := backend.Create(context.Background(), workspace.Issue{Identifier: "DD-129"})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	if got := strings.TrimSpace(runRunnerGit(t, info.Path, "branch", "--show-current")); got != "detent/dd-129" {
		t.Fatalf("worktree branch = %q, want detent/dd-129", got)
	}
	if got := readRunnerFile(t, filepath.Join(info.Path, "README.md")); got != "source repo\n" {
		t.Fatalf("README.md = %q, want source repo", got)
	}
}

func TestBuildWorkspaceBackendManagedRemoteRunnerOverridesForeignPaths(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name       string
		root       string
		sourceRoot string
	}{
		{
			name:       "foreign absolute workspace root and source root",
			root:       "/Users/other-user/code/workspaces",
			sourceRoot: "/Users/other-user/code/repo",
		},
		{
			name:       "tilde workspace root and source root",
			root:       "~/code/workspaces",
			sourceRoot: "~/code/repo",
		},
		{
			name:       "relative escape outside checkout",
			root:       "../../outside/workspaces",
			sourceRoot: "../other-repo",
		},
		{
			name:       "relative workspace inside checkout",
			root:       ".detent/workspaces",
			sourceRoot: ".",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			managedRoot := t.TempDir()
			projectWorkdir := filepath.Join(managedRoot, "prj_alpha")
			if err := os.MkdirAll(projectWorkdir, 0o700); err != nil {
				t.Fatal(err)
			}
			runRunnerGit(t, projectWorkdir, "init", "-b", "main")
			if err := os.WriteFile(filepath.Join(projectWorkdir, "README.md"), []byte("managed repo\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			runRunnerGit(t, projectWorkdir, "add", "README.md")
			runRunnerGit(t, projectWorkdir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "init")

			cfg := workflowconfig.Default()
			cfg.Tracker.Kind = workflowconfig.TrackerHubNative
			cfg.Workspace.Root = tt.root
			cfg.Workspace.SourceRoot = tt.sourceRoot

			backend, err := buildWorkspaceBackendWithCurrentContext(t.Context(), cfg, projectWorkdir, managedRoot, nil, nil, workspace.CommitIdentity{}, globalconfig.Hooks{})
			if err != nil {
				t.Fatalf("buildWorkspaceBackendWithCurrentContext() error = %v", err)
			}

			info, err := backend.Create(t.Context(), workspace.Issue{Identifier: "DD-2383"})
			if err != nil {
				t.Fatalf("Create() error = %v", err)
			}

			expectedRoot := filepath.Join(projectWorkdir, ".detent", "workspaces")
			if !projectpkg.PathWithinBase(expectedRoot, info.Path) {
				t.Fatalf("worktree path = %q, want under %q", info.Path, expectedRoot)
			}
			if got := readRunnerFile(t, filepath.Join(info.Path, "README.md")); got != "managed repo\n" {
				t.Fatalf("README.md = %q, want managed repo", got)
			}
		})
	}

	t.Run("symlinked default workspace fallback escaping checkout fails as project definition", func(t *testing.T) {
		t.Parallel()

		managedRoot := t.TempDir()
		projectWorkdir := filepath.Join(managedRoot, "prj_symlink_escape")
		if err := os.MkdirAll(projectWorkdir, 0o700); err != nil {
			t.Fatal(err)
		}
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(projectWorkdir, ".detent")); err != nil {
			t.Fatal(err)
		}

		cfg := workflowconfig.Default()
		cfg.Tracker.Kind = workflowconfig.TrackerHubNative
		cfg.Workspace.Root = "/Users/other-user/code/workspaces"
		cfg.Workspace.SourceRoot = "/Users/other-user/code/repo"

		_, err := buildWorkspaceBackendWithCurrentContext(t.Context(), cfg, projectWorkdir, managedRoot, nil, nil, workspace.CommitIdentity{}, globalconfig.Hooks{})
		if !errors.Is(err, projectpkg.ErrProjectDefinition) {
			t.Fatalf("buildWorkspaceBackendWithCurrentContext() error = %v, want ErrProjectDefinition", err)
		}
		if _, statErr := os.Stat(filepath.Join(outside, "workspaces")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("symlink target should not be created, stat err = %v", statErr)
		}
	})
}

func TestClassifyWorkspaceBackendError(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name           string
		err            error
		ownedRoots     []string
		wantDefinition bool
	}{
		{name: "missing source root", err: &os.PathError{Op: "lstat", Path: "/missing/source", Err: syscall.ENOENT}, wantDefinition: true},
		{name: "non-directory workspace ancestor", err: &os.PathError{Op: "mkdir", Path: "/home/user", Err: syscall.ENOTDIR}, wantDefinition: true},
		{name: "unsupported workspace path", err: &os.PathError{Op: "mkdir", Path: "/home/user", Err: syscall.ENOTSUP}, wantDefinition: true},
		{name: "symlink loop", err: &os.PathError{Op: "lstat", Path: "/loop/source", Err: syscall.ELOOP}, wantDefinition: true},
		{name: "path too long", err: &os.PathError{Op: "mkdir", Path: "/long/workspace", Err: syscall.ENAMETOOLONG}, wantDefinition: true},
		{name: "storage exhausted", err: &os.PathError{Op: "mkdir", Path: "/home/user", Err: syscall.ENOSPC}},
		{name: "storage I/O failure", err: &os.PathError{Op: "lstat", Path: "/home/user", Err: syscall.EIO}},
		{name: "host permission failure on owned root", err: &os.PathError{Op: "mkdir", Path: "/home/user", Err: syscall.EACCES}, ownedRoots: []string{"/home/user"}},
		{name: "host permission failure inside owned root", err: &os.PathError{Op: "mkdir", Path: "/home/user/prj_a/.detent", Err: syscall.EACCES}, ownedRoots: []string{"/home/user"}},
		{name: "host permission failure on owned root ancestor", err: &os.PathError{Op: "mkdir", Path: "/srv/runner", Err: syscall.EACCES}, ownedRoots: []string{"/srv/runner/work", "/srv/runner/work/prj_a"}},
		{name: "foreign permission failure EACCES", err: &os.PathError{Op: "mkdir", Path: "/Users/other-user", Err: syscall.EACCES}, ownedRoots: []string{"/home/runner/work", "/home/runner/work/prj_a"}, wantDefinition: true},
		{name: "foreign permission failure EPERM", err: &os.PathError{Op: "mkdir", Path: "/Users/other-user", Err: syscall.EPERM}, ownedRoots: []string{"/home/runner/work", "/home/runner/work/prj_a"}, wantDefinition: true},
		{name: "unowned permission failure without owned roots", err: &os.PathError{Op: "mkdir", Path: "/Users/other-user", Err: syscall.EACCES}, wantDefinition: true},
		{name: "backend failure", err: workspace.ErrUnsupportedBackend},
		{name: "unscoped path errno", err: syscall.ENOTDIR},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := classifyWorkspaceBackendError("create workspace backend", tt.err, tt.ownedRoots...)
			if gotDefinition := errors.Is(got, projectpkg.ErrProjectDefinition); gotDefinition != tt.wantDefinition {
				t.Fatalf("classified as project definition = %v, want %v: %v", gotDefinition, tt.wantDefinition, got)
			}
			if !errors.Is(got, tt.err) {
				t.Fatalf("error %v does not wrap original error %v", got, tt.err)
			}
		})
	}
}

func TestProjectDependenciesInjectsNonNilRunner(t *testing.T) {
	t.Parallel()

	var captured projectpkg.Dependencies
	base := projectpkg.Dependencies{Logger: nil}
	factory := withRunnerFactory(t.Context(), base, nil, func(d projectpkg.Dependencies) (*projectpkg.Project, error) {
		captured = d
		return nil, errProjectFactoryStub
	}, serviceapi.Connection{}, nil)

	workflowPath := writeWorkflowFile(t)
	raw, err := os.ReadFile(workflowPath)
	if err != nil {
		t.Fatal(err)
	}
	raw = []byte(strings.Replace(string(raw), filepath.Join(filepath.Dir(workflowPath), "workspaces"), ".detent/workspaces", 1))
	if err := os.WriteFile(workflowPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	workdir := t.TempDir()
	_, err = factory(globalconfig.Project{
		ID:       "alpha",
		Workflow: workflowPath,
		Workdir:  workdir,
		Weight:   1,
	})
	if !errors.Is(err, errProjectFactoryStub) {
		t.Fatalf("ProjectFactory() error = %v, want stub", err)
	}
	if captured.Runner == nil {
		t.Fatal("project dependencies Runner = nil, want non-nil injected runner")
	}
	run, ok := captured.Runner.(*sshRunner)
	if !ok {
		t.Fatalf("injected Runner = %T, want *sshRunner", captured.Runner)
	}
	if run.Runner == nil {
		t.Fatal("SSH runner has no local runner")
	}
	if info, err := os.Stat(filepath.Join(workdir, ".detent", "workspaces")); err != nil || !info.IsDir() {
		t.Fatalf("runner did not provision its workdir-relative workspace root: %v", err)
	}
}

func TestProjectDependenciesUseRuntimeGitHubTokenSource(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name       string
		tracker    string
		worker     string
		wantWorker string
		appID      string
	}{
		{name: "plain GitHub definition", tracker: "github", wantWorker: "runtime"},
		{name: "explicit worker credential", tracker: "github", worker: "worker-token", wantWorker: "worker-token"},
		{name: "GitHub App tracker", tracker: "github", wantWorker: "runtime", appID: "123"},
		{name: "native project excludes inherited credential", tracker: "hub_native"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var captured projectpkg.Dependencies
			token := "first-token"
			factory := withRunnerFactory(t.Context(), projectpkg.Dependencies{}, nil, func(d projectpkg.Dependencies) (*projectpkg.Project, error) {
				captured = d
				return nil, errProjectFactoryStub
			}, serviceapi.Connection{}, nil, func() string { return token })

			workflowPath := writeWorkflowFile(t)
			raw, err := os.ReadFile(workflowPath)
			if err != nil {
				t.Fatal(err)
			}
			tracker := "tracker:\n  kind: " + tt.tracker + "\n"
			if tt.tracker == "github" {
				tracker += "  repository: example/repo\n"
			}
			if tt.appID != "" {
				tracker += "  github_app_id: '" + tt.appID + "'\n  github_app_installation_id: '456'\n  github_app_private_key_path: /example/app.pem\n"
			}
			raw = []byte(strings.Replace(string(raw), "tracker:\n  kind: hub_native\n", tracker, 1))
			if tt.worker != "" {
				raw = []byte(strings.Replace(string(raw), "codex:\n", "worker:\n  github_token: "+tt.worker+"\ncodex:\n", 1))
			}
			if err := os.WriteFile(workflowPath, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := globalconfig.Project{ID: "alpha", Workflow: workflowPath, Workdir: filepath.Dir(workflowPath), Weight: 1}
			for _, nextToken := range []string{"first-token", "second-token"} {
				token = nextToken
				_, err := factory(cfg)
				if !errors.Is(err, errProjectFactoryStub) {
					t.Fatalf("ProjectFactory() error = %v, want stub", err)
				}
				if captured.GitHubToken != nextToken {
					t.Fatal("project dependencies did not use the current runtime credential")
				}
				run, ok := captured.Runner.(*sshRunner)
				if !ok {
					t.Fatalf("injected Runner = %T, want *sshRunner", captured.Runner)
				}
				workflow, _, _, err := run.SSHWorkflow(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				wantWorker := tt.wantWorker
				if wantWorker == "runtime" {
					wantWorker = nextToken
				}
				if workflow.Config.Worker.GitHubToken != wantWorker {
					t.Fatal("runner did not receive the selected worker credential before construction")
				}
				if tt.appID != "" && (workflow.Config.Tracker.GitHubAppID != tt.appID || workflow.Config.Tracker.GitHubAppInstallationID != "456" || workflow.Config.Tracker.GitHubAppPrivateKeyPath != "/example/app.pem") {
					t.Fatal("runtime credential propagation changed the configured GitHub App identity")
				}
			}
		})
	}
}

func writeWorkflowFile(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	path := filepath.Join(dir, "WORKFLOW.md")
	content := "---\n" +
		"tracker:\n  kind: hub_native\n" +
		"codex:\n  command: codex app-server\n" +
		"workspace:\n  root: " + filepath.Join(dir, "workspaces") + "\n" +
		"---\n\nTest workflow prompt.\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write workflow file: %v", err)
	}
	return path
}

func initRunnerSourceRepo(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	runRunnerCommand(t, dir, "git", "init", "-b", "main")
	runRunnerGit(t, dir, "config", "core.autocrlf", "false")
	runRunnerGit(t, dir, "config", "user.name", "Test User")
	runRunnerGit(t, dir, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("source repo\n"), 0o600); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	runRunnerGit(t, dir, "add", "README.md")
	runRunnerGit(t, dir, "commit", "-m", "initial")

	return dir
}

func runRunnerGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return runRunnerCommand(t, dir, "git", args...)
}

func runRunnerCommand(t *testing.T, dir string, name string, args ...string) string {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), name, args...)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s failed: %v\n%s", name, strings.Join(args, " "), err, output)
	}
	return string(output)
}

func readRunnerFile(t *testing.T, path string) string {
	t.Helper()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}

func readRunnerLines(t *testing.T, path string) []string {
	t.Helper()

	raw := strings.TrimSuffix(readRunnerFile(t, path), "\n")
	if raw == "" {
		return []string{}
	}
	return strings.Split(raw, "\n")
}

func runnerStringPrefix(values []string, prefix []string) bool {
	if len(values) < len(prefix) {
		return false
	}
	for index, want := range prefix {
		if values[index] != want {
			return false
		}
	}
	return true
}

func writeRunnerClaudeStub(t *testing.T) (string, string, string, string) {
	t.Helper()

	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "claude-stub")
	argsPath := filepath.Join(dir, "claude-args.txt")
	stdinPath := filepath.Join(dir, "claude-stdin.txt")
	scratchRecordPath := filepath.Join(dir, "claude-scratch.txt")
	lines := []string{
		"#!/bin/sh",
		"printf '%s\\n' \"$@\" > " + runnerShellQuote(argsPath),
		"printf '%s' \"$DETENT_WORKER_SCRATCH\" > " + runnerShellQuote(scratchRecordPath),
		"cat > " + runnerShellQuote(stdinPath),
		"printf '%s\\n' " + runnerShellQuote(`{"type":"system","subtype":"init","session_id":"session-cli","model":"fable"}`),
		"printf '%s\\n' " + runnerShellQuote(`{"type":"stream_event","session_id":"session-cli","event":{"type":"message_start","message":{"id":"msg-cli","type":"message","role":"assistant","model":"fable","content":[]}}}`),
		"printf '%s\\n' " + runnerShellQuote(`{"type":"stream_event","session_id":"session-cli","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"claude "}}}`),
		"printf '%s\\n' " + runnerShellQuote(`{"type":"stream_event","session_id":"session-cli","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"streamed"}}}`),
		"printf '%s\\n' " + runnerShellQuote(`{"type":"assistant","session_id":"session-cli","message":{"id":"msg-cli","type":"message","role":"assistant","model":"fable","content":[{"type":"text","text":"ignored full text"}],"usage":{"input_tokens":7,"output_tokens":3}}}`),
		"printf '%s\\n' " + runnerShellQuote(`{"type":"result","subtype":"success","session_id":"session-cli","usage":{"input_tokens":11,"output_tokens":5}}`),
	}
	if err := os.WriteFile(scriptPath, []byte(strings.Join(lines, "\n")+"\n"), 0o700); err != nil {
		t.Fatalf("write claude stub: %v", err)
	}
	return scriptPath, argsPath, stdinPath, scratchRecordPath
}

func runnerShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

type runnerSessionStore struct {
	sessionID int64
	started   store.SessionStart
	finished  store.SessionFinish
	usage     store.UsageEvent
	phase     store.WorkflowPhaseEvent
}

func (s *runnerSessionStore) StartSession(_ context.Context, attrs store.SessionStart) (int64, error) {
	s.started = attrs
	return s.sessionID, nil
}

func (s *runnerSessionStore) FinishSession(_ context.Context, _ int64, attrs store.SessionFinish) error {
	s.finished = attrs
	return nil
}

func (s *runnerSessionStore) RecordUsageEvent(_ context.Context, attrs store.UsageEvent) (int64, error) {
	s.usage = attrs
	return 1, nil
}

func (s *runnerSessionStore) RecordWorkflowPhaseEvent(_ context.Context, attrs store.WorkflowPhaseEvent) (int64, error) {
	s.phase = attrs
	return 1, nil
}

func newRefreshProjectWithConnector(t *testing.T, id string, projectConnector connector.Connector) *projectpkg.Project {
	t.Helper()

	cfg := workflowconfig.Default()
	cfg.Tracker.Kind = workflowconfig.TrackerHubNative
	project, err := projectfixture.New(projectpkg.Config{
		Project: globalconfig.Project{
			ID:      id,
			Workdir: t.TempDir(),
			Weight:  1,
		},
		Workflow: workflowconfig.Workflow{Config: cfg, Prompt: "Test workflow prompt."},
	}, projectpkg.Dependencies{Connector: projectConnector})
	if err != nil {
		t.Fatalf("projectfixture.New() error = %v", err)
	}
	return project
}

func waitForProjectDataSeq(t *testing.T, project *projectpkg.Project, wantAtLeast uint64) uint64 {
	t.Helper()

	orch := project.Orchestrator()
	if orch == nil {
		t.Fatal("Project.Orchestrator() = nil")
	}

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		state, err := orch.State(ctx)
		cancel()
		if err == nil && state.DataSeq >= wantAtLeast {
			return state.DataSeq
		}
		time.Sleep(time.Millisecond)
	}

	t.Fatalf("timed out waiting for DataSeq >= %d", wantAtLeast)
	return 0
}

func TestHostGoBudgetUsesSharedHostLocation(t *testing.T) {
	tests := []struct {
		slots, jobs int
		want, procs int
	}{
		{slots: 0, want: runtime.NumCPU()},
		{slots: 6, want: 6},
		{slots: 16, jobs: 6, want: 16, procs: 2},
	}
	for _, tt := range tests {
		budget := hostGoBudget(tt.slots, tt.jobs)
		if budget.Slots != tt.want || budget.TestProcs() != tt.procs || budget.Dir != gobudget.HostDir() || budget.Executable == "" {
			t.Fatalf("hostGoBudget(%d, %d) = %+v, want %d slots and %d test processes in %s with an executable", tt.slots, tt.jobs, budget, tt.want, tt.procs, gobudget.HostDir())
		}
	}
}

func TestSSHRunnerJobSlotsReachLaterWorkerBootstraps(t *testing.T) {
	r := &sshRunner{Runner: &runnerpkg.Runner{}}
	r.goJobSlots.Store(1)
	r.SetGoJobSlots(6)
	if got := r.goJobSlots.Load(); got != 6 {
		t.Fatalf("worker bootstrap job slots = %d, want the reloaded 6", got)
	}
}

type runnerHeartbeatFunc func(context.Context) error

func (f runnerHeartbeatFunc) Heartbeat(ctx context.Context) error {
	return f(ctx)
}

func TestBuildOpenCodeBackend(t *testing.T) {
	backend, err := buildAgentBackend(workflowconfig.AgentBackend{ID: "open", Kind: workflowconfig.AgentBackendOpenCode, Protocol: "acp", Command: "opencode"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := backend.(runnerpkg.AgentToolBackend); !ok {
		t.Fatal("OpenCode backend does not expose native worker tools")
	}
}

func TestBuildAntigravityBackend(t *testing.T) {
	backend, err := buildAgentBackend(workflowconfig.AgentBackend{ID: "agy", Kind: workflowconfig.AgentBackendAntigravity, Protocol: "stream-json", Command: "agy", Options: antigravityHomeOptions(t)})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := backend.(*antigravity.AgentBackend); !ok {
		t.Fatalf("backend = %T, want Antigravity", backend)
	}
}

func antigravityHomeOptions(t *testing.T) workflowconfig.BackendOptions {
	t.Helper()
	var options workflowconfig.BackendOptions
	if err := yaml.Unmarshal([]byte("home: "+t.TempDir()), &options); err != nil {
		t.Fatal(err)
	}
	return options
}

func newBudgetPostgresFixture(t *testing.T, history bool) map[string]map[string]*api.RunnerSessions {
	t.Helper()
	const token = "fixture-budget-admin"
	var config hubserver.Config
	seed := func(repository *postgres.Repository) error {
		for _, organization := range []tracker.OrganizationID{"org_example", "org_other"} {
			if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
				for _, project := range []tracker.ProjectID{"prj_quiet", "prj_busy"} {
					if _, err := w.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: organization, ID: project, Name: string(project), Slug: strings.TrimPrefix(string(project), "prj_"), Profile: "native"}, States: []tracker.NativeState{{Name: "Todo", Dispatchable: true}}}); err != nil {
						return err
					}
					tokens := []int64{5, 5}
					model := "gpt-test"
					if project == "prj_busy" {
						tokens = []int64{100, 100}
					}
					if history {
						tokens, model = []int64{10, 20, 30, 40, 50}, "gpt-history"
					}
					for index, input := range tokens {
						id := fmt.Sprintf("%s_%s_%d", organization, project, index)
						if history && (organization == "org_other" || project == "prj_busy") {
							input *= 100
						}
						item, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: organization, ProjectID: project, NativeID: tracker.NativeWorkItemID("wi_" + id), Number: int64(index + 1), Title: "Example"})
						if err != nil {
							return err
						}
						lease, err := w.Claim(t.Context(), leasestore.Claim{IssueID: item.ID, ExpectedRevision: item.Revision, MachineID: string(clihangBinding(organization).MachineID), SessionID: "session_" + id, LeaseID: "lease_" + id, TTL: time.Hour})
						if err != nil {
							return err
						}
						at := time.Date(2026, 7, 12, 20, 0, 0, 0, time.UTC).Add(time.Duration(index) * time.Minute)
						fence := leasestore.Fence{LeaseID: lease.LeaseID, FencingToken: lease.FencingToken}
						if _, err := w.RecordAttempt(t.Context(), leasestore.AttemptEvent{ID: "attempt_" + id, Fence: fence, RunID: "run_" + id, Sequence: 1, Status: "succeeded", StartedAt: at, PayloadObjectKey: "fixture/" + id, Usage: []tracker.NativeUsage{{Provider: "example", Model: model, Input: input, To: at}}}); err != nil {
							return err
						}
						if _, err := w.Release(t.Context(), fence, "finished"); err != nil {
							return err
						}
					}
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	}
	service, _ := clihangPostgresHub(t, token, nil, clihangPostgresOptions{seed: seed, config: &config})
	open := func(service *hubserver.Service, organization string) map[string]map[string]*api.RunnerSessions {
		server := httptest.NewServer(service.Handler())
		t.Cleanup(server.Close)
		credential := token
		foreign := "org_other"
		if organization == "org_other" {
			credential += "-other"
			foreign = "org_example"
		}
		for _, auth := range []string{"", credential} {
			path := "/api/v2/organizations/" + foreign + "/projects/prj_quiet/runner-model-quantiles?model=gpt-history&limit=20"
			if auth == "" {
				path = "/api/v2/organizations/" + organization + "/projects/prj_quiet/runner-model-quantiles?model=gpt-history&limit=20"
			}
			request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			if auth != "" {
				request.Header.Set("Authorization", "Bearer "+auth)
			}
			response, err := server.Client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			if err := response.Body.Close(); err != nil {
				t.Fatal(err)
			}
			want := http.StatusNotFound
			if auth == "" {
				want = http.StatusUnauthorized
			}
			if response.StatusCode != want {
				t.Fatalf("authorization status=%d, want %d", response.StatusCode, want)
			}
		}
		clients := make(map[string]map[string]*api.RunnerSessions)
		client, err := hubclient.New(hubclient.Config{URL: server.URL, HTTPClient: server.Client(), TokenSource: func() string { return credential }})
		if err != nil {
			t.Fatal(err)
		}
		clients[organization] = make(map[string]*api.RunnerSessions)
		for _, project := range []string{"quiet", "busy"} {
			native, err := client.Native(tracker.OrganizationID(organization), tracker.ProjectID("prj_"+project))
			if err != nil {
				t.Fatal(err)
			}
			clients[organization][project] = api.NewRunnerSessions(native)
			if history {
				q, err := native.RecentModelTokenQuantiles(t.Context(), store.ModelTokenQuantileQuery{Model: "gpt-history", Limit: 20})
				want := int64(50)
				if organization == "org_other" || project == "busy" {
					want *= 100
				}
				if err != nil || q.Sessions != 5 || q.P90InputTokens != want {
					t.Fatalf("scoped historical quantiles = %+v error=%v want=%d", q, err, want)
				}
			} else {
				spend, err := native.ProjectDailyTokenSpend(t.Context(), project, time.Date(2026, 7, 12, 0, 0, 0, 0, time.UTC))
				want := int64(10)
				if project == "busy" {
					want = 200
				}
				if err != nil || spend.InputTokens != want || spend.Sessions != 2 {
					t.Fatalf("scoped daily spend = %+v error=%v want=%d", spend, err, want)
				}
			}
		}
		return clients
	}
	open(service, "org_example")
	if err := service.Close(); err != nil {
		t.Fatal(err)
	}
	otherConfig := config
	otherHosted := *config.Hosted
	otherHosted.OrganizationID = "org_other"
	otherHosted.WorkOSOrganizationID = "provider_org_other"
	otherConfig.Hosted = &otherHosted
	other, err := hubserver.Open(t.Context(), otherConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := other.Close(); err != nil {
			t.Error(err)
		}
	})
	open(other, "org_other")
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := hubserver.Open(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	})
	return open(reopened, "org_example")
}
