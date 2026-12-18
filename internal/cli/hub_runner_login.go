package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/digitaldrywood/detent/internal/antigravity"
	"github.com/digitaldrywood/detent/internal/cli/codexprofile"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
)

type runnerLoginBackend struct {
	Backend  workflowconfig.AgentBackend
	ID       string
	IDs      []string
	Projects []string
	Identity string
	Provider string
	Home     string
}

type runnerLoginStatusEntry struct {
	ID           string   `json:"id"`
	Provider     string   `json:"provider"`
	Home         string   `json:"home,omitempty"`
	State        string   `json:"state"`
	AccountLabel string   `json:"account_label,omitempty"`
	Projects     []string `json:"projects,omitempty"`
}

type runnerLoginResult struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Home     string `json:"home,omitempty"`
	State    string `json:"state"`
	Action   string `json:"action"`
	Message  string `json:"message,omitempty"`
}

func newHubRunnerLoginCommand() *cobra.Command {
	var configPath string
	var switchAccount, statusOnly, noBrowser bool

	cmd := &cobra.Command{
		Use:   "login [backend]",
		Short: "Sign a runner's configured Codex, Claude or Antigravity backend in or switch its account",
		Long: "Resolves the runner's configured backend and runs the provider's own login in the exact home and " +
			"environment that runner turns use. Accepts a configured backend ID or a provider name: codex, claude, " +
			"or antigravity (alias agy).",
		Example: "detent hub runner login antigravity\n" +
			"detent hub runner login codex --no-browser\n" +
			"detent hub runner login antigravity --switch\n" +
			"detent hub runner login --status",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			runCtx, stop := loginSignalContext(cmd.Context())
			defer stop()
			return runHubRunnerLogin(runCtx, cmd, args, runnerLoginOptions{
				configPath:    configPath,
				switchAccount: switchAccount,
				statusOnly:    statusOnly,
				noBrowser:     noBrowser,
			})
		},
	}

	cmd.Flags().BoolVar(&switchAccount, "switch", false, "sign out of the current account first, then sign in")
	cmd.Flags().BoolVar(&statusOnly, "status", false, "report each configured backend's ID, provider, resolved home, sign-in state and account label without changing sign-in")
	cmd.Flags().BoolVar(&noBrowser, "no-browser", false, "use the provider's URL or device-code login flow for SSH sessions")
	cmd.Flags().StringVar(&configPath, "config", "", "runner configuration file (default: ~/.config/detent-runner/global.yaml)")
	return cmd
}

type runnerLoginOptions struct {
	configPath    string
	switchAccount bool
	statusOnly    bool
	noBrowser     bool
}

func runHubRunnerLogin(ctx context.Context, cmd *cobra.Command, args []string, opts runnerLoginOptions) error {
	if opts.statusOnly && (opts.switchAccount || opts.noBrowser) {
		return errors.New("--status cannot be combined with --switch or --no-browser")
	}
	target := ""
	if len(args) > 0 {
		target = strings.TrimSpace(args[0])
		if target == "" {
			return errors.New("backend argument must not be empty")
		}
	}
	if !opts.statusOnly && target == "" {
		return errors.New("backend argument is required unless --status is set (pass a configured backend ID or codex, claude, or antigravity)")
	}

	resolvedConfigPath, err := resolveRunnerLoginConfigPath(opts.configPath)
	if err != nil {
		return fmt.Errorf("resolve runner configuration path: %w", err)
	}
	backends, err := loadRunnerLoginBackends(ctx, resolvedConfigPath)
	if err != nil {
		return err
	}

	if opts.statusOnly {
		selected := backends
		if target != "" {
			selected = filterRunnerLoginBackends(backends, target)
			if len(selected) == 0 {
				return fmt.Errorf("backend %q is not configured in %s", target, resolvedConfigPath)
			}
		}
		entries := make([]runnerLoginStatusEntry, 0, len(selected))
		for _, backend := range selected {
			entries = append(entries, probeRunnerLoginStatus(ctx, backend))
		}
		return writeRunnerLoginStatus(cmd, entries)
	}

	selected, err := selectRunnerLoginBackend(backends, target, resolvedConfigPath)
	if err != nil {
		return err
	}
	if !supportsRunnerLoginKind(selected.Backend.Kind) {
		return fmt.Errorf("backend %q uses provider %q, which does not support interactive runner login", selected.ID, selected.Provider)
	}
	loginArgs, err := providerLoginArgs(selected.Backend.Kind, opts.noBrowser)
	if err != nil {
		return fmt.Errorf("backend %q: %w", selected.ID, err)
	}
	if err := verifyProviderBinary(selected.Backend); err != nil {
		return err
	}

	if !opts.switchAccount {
		probeErr := probeBackendSignIn(ctx, selected.Backend)
		if probeErr == nil {
			result := runnerLoginResult{
				ID:       selected.ID,
				Provider: selected.Provider,
				Home:     selected.Home,
				State:    "signed_in",
				Action:   "unchanged",
				Message:  fmt.Sprintf("Backend %s (%s, home %s) is already signed in. Run with --switch to sign out and switch accounts.", selected.ID, selected.Provider, selected.Home),
			}
			return writeRunnerLoginResult(cmd, result)
		}
		if isMissingBinaryError(probeErr) {
			return fmt.Errorf("provider binary for backend %q is missing: %w", selected.ID, probeErr)
		}
	}

	signedOut := false
	if opts.switchAccount {
		logoutArgs := providerLogoutArgs(selected.Backend.Kind)
		if err := runProviderInteractiveCommand(ctx, cmd, selected, logoutArgs); err != nil {
			return fmt.Errorf("sign out backend %q: %w", selected.ID, err)
		}
		signedOut = true
	}

	if err := runProviderInteractiveCommand(ctx, cmd, selected, loginArgs); err != nil {
		if signedOut {
			return fmt.Errorf("sign-in failed for backend %q; the backend is now signed out: %w", selected.ID, err)
		}
		return fmt.Errorf("sign-in failed for backend %q: %w", selected.ID, err)
	}

	if err := probeBackendSignIn(ctx, selected.Backend); err != nil {
		if signedOut {
			return fmt.Errorf("sign-in verification failed for backend %q; the backend is now signed out: %w", selected.ID, err)
		}
		return fmt.Errorf("sign-in verification failed for backend %q: %w", selected.ID, err)
	}

	action := "signed_in"
	if opts.switchAccount {
		action = "switched"
	}
	result := runnerLoginResult{
		ID:       selected.ID,
		Provider: selected.Provider,
		Home:     selected.Home,
		State:    "signed_in",
		Action:   action,
		Message:  fmt.Sprintf("Backend %s (%s, home %s) is signed in.", selected.ID, selected.Provider, selected.Home),
	}
	return writeRunnerLoginResult(cmd, result)
}

func resolveRunnerLoginConfigPath(configPath string) (string, error) {
	if strings.TrimSpace(configPath) != "" {
		return filepath.Clean(configPath), nil
	}
	home, err := resolveProbeHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "detent-runner", "global.yaml"), nil
}

func loadRunnerLoginBackends(ctx context.Context, configPath string) ([]runnerLoginBackend, error) {
	cfg, err := readRunnerSetupConfig(configPath)
	if err != nil {
		return nil, fmt.Errorf("read runner configuration %q: %w", configPath, err)
	}
	if cfg.Client.IdentityFile != "" && cfg.WorkspaceRoot != "" {
		cfg, err = resolveRunnerProjectsReadOnly(ctx, cfg)
		if err != nil {
			return nil, fmt.Errorf("resolve runner projects from %q: %w", configPath, err)
		}
	}
	if len(cfg.Projects) == 0 {
		return nil, fmt.Errorf("runner configuration %q has no available projects", configPath)
	}

	projects := slices.Clone(cfg.Projects)
	slices.SortFunc(projects, func(a, b globalconfig.Project) int {
		return cmp.Compare(a.ID, b.ID)
	})

	byIdentity := make(map[string]int)
	var resolved []runnerLoginBackend
	for _, proj := range projects {
		_, workflow, _, err := resolveRunnerProjectPolicy(ctx, cfg, proj.ID)
		if err != nil {
			return nil, fmt.Errorf("project %q configuration is unavailable: %w", proj.ID, err)
		}
		for _, backend := range workflow.Config.AgentBackendConfigs() {
			if backend.Disabled {
				continue
			}
			identity := workflowconfig.ProviderIdentity(backend)
			if idx, ok := byIdentity[identity]; ok {
				if !slices.Contains(resolved[idx].IDs, backend.ID) {
					resolved[idx].IDs = append(resolved[idx].IDs, backend.ID)
				}
				if !slices.Contains(resolved[idx].Projects, proj.ID) {
					resolved[idx].Projects = append(resolved[idx].Projects, proj.ID)
				}
				continue
			}
			byIdentity[identity] = len(resolved)
			resolved = append(resolved, runnerLoginBackend{
				Backend:  backend,
				ID:       backend.ID,
				IDs:      []string{backend.ID},
				Projects: []string{proj.ID},
				Identity: identity,
				Provider: runnerLoginProviderLabel(backend.Kind),
				Home:     resolveRunnerLoginHome(ctx, backend),
			})
		}
	}
	if len(resolved) == 0 {
		return nil, fmt.Errorf("runner configuration %q has no enabled backends", configPath)
	}
	return resolved, nil
}

func runnerLoginProviderLabel(kind string) string {
	switch kind {
	case workflowconfig.AgentBackendCodex:
		return "codex"
	case workflowconfig.AgentBackendClaudeCode:
		return "claude"
	case workflowconfig.AgentBackendAntigravity:
		return "antigravity"
	default:
		return kind
	}
}

func normalizeRunnerLoginProviderTarget(target string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(target)) {
	case "codex":
		return workflowconfig.AgentBackendCodex, true
	case "claude", "claude_code", "claude-code":
		return workflowconfig.AgentBackendClaudeCode, true
	case "antigravity", "agy":
		return workflowconfig.AgentBackendAntigravity, true
	default:
		return "", false
	}
}

func supportsRunnerLoginKind(kind string) bool {
	switch kind {
	case workflowconfig.AgentBackendCodex, workflowconfig.AgentBackendClaudeCode, workflowconfig.AgentBackendAntigravity:
		return true
	default:
		return false
	}
}

func filterRunnerLoginBackends(backends []runnerLoginBackend, target string) []runnerLoginBackend {
	var exact []runnerLoginBackend
	for _, b := range backends {
		if slices.Contains(b.IDs, target) {
			exact = append(exact, b)
		}
	}
	if len(exact) > 0 {
		return exact
	}
	kind, ok := normalizeRunnerLoginProviderTarget(target)
	if !ok {
		return nil
	}
	var byKind []runnerLoginBackend
	for _, b := range backends {
		if b.Backend.Kind == kind {
			byKind = append(byKind, b)
		}
	}
	return byKind
}

func selectRunnerLoginBackend(backends []runnerLoginBackend, target, configPath string) (runnerLoginBackend, error) {
	matches := filterRunnerLoginBackends(backends, target)
	if len(matches) == 0 {
		return runnerLoginBackend{}, fmt.Errorf("backend %q is not configured in %s", target, configPath)
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	var lines []string
	for _, m := range matches {
		home := m.Home
		if home == "" {
			home = "(default)"
		}
		lines = append(lines, fmt.Sprintf("  - %s (home: %s)", m.ID, home))
	}
	return runnerLoginBackend{}, fmt.Errorf("multiple %s backends are configured with different provider identities; pass a backend ID:\n%s", target, strings.Join(lines, "\n"))
}

func resolveRunnerLoginHome(ctx context.Context, backend workflowconfig.AgentBackend) string {
	switch backend.Kind {
	case workflowconfig.AgentBackendAntigravity:
		if home := strings.TrimSpace(backend.AntigravityOptions().Home); home != "" {
			return filepath.Clean(home)
		}
		if home, ok := os.LookupEnv("HOME"); ok && strings.TrimSpace(home) != "" {
			return filepath.Clean(home)
		}
		if home, err := resolveProbeHomeDir(); err == nil {
			return filepath.Clean(home)
		}
		return ""
	case workflowconfig.AgentBackendCodex:
		credPath, err := codexprofile.CredentialPath(backend.Command, os.LookupEnv, resolveProbeHomeDir)
		if err != nil {
			return ""
		}
		return filepath.Dir(credPath)
	case workflowconfig.AgentBackendClaudeCode:
		profile := parseClaudeCommandProfileWithResolver(
			backend.Command,
			os.LookupEnv,
			resolveProbeHomeDir,
			resolveLeadingAssignmentsWithShell(ctx, backend.ClaudeCodeOptions().Shell),
		)
		if profile.configDir != "" {
			return filepath.Clean(profile.configDir)
		}
		if dir := claudeConfigDirFromCommand(backend.Command, os.LookupEnv, resolveProbeHomeDir); dir != "" {
			return filepath.Clean(dir)
		}
		if !profile.ignoreAmbientConfigDir {
			if dir, ok := os.LookupEnv("CLAUDE_CONFIG_DIR"); ok && strings.TrimSpace(dir) != "" {
				return filepath.Clean(dir)
			}
		}
		if profile.homeDir != "" {
			return filepath.Join(filepath.Clean(profile.homeDir), ".claude")
		}
		if home, ok := os.LookupEnv("HOME"); ok && strings.TrimSpace(home) != "" {
			return filepath.Join(filepath.Clean(home), ".claude")
		}
		if home, err := resolveProbeHomeDir(); err == nil {
			return filepath.Join(filepath.Clean(home), ".claude")
		}
		return ""
	default:
		return ""
	}
}

func providerLoginArgs(kind string, noBrowser bool) ([]string, error) {
	switch kind {
	case workflowconfig.AgentBackendCodex:
		if noBrowser {
			return []string{"login", "--device-auth"}, nil
		}
		return []string{"login"}, nil
	case workflowconfig.AgentBackendClaudeCode:
		if noBrowser {
			return nil, errors.New("claude does not support --no-browser; run without --no-browser")
		}
		return []string{"auth", "login"}, nil
	case workflowconfig.AgentBackendAntigravity:
		if noBrowser {
			return []string{"login", "--no-browser"}, nil
		}
		return []string{"login"}, nil
	default:
		return nil, fmt.Errorf("provider %q does not support interactive login", kind)
	}
}

func providerLogoutArgs(kind string) []string {
	switch kind {
	case workflowconfig.AgentBackendCodex:
		return []string{"logout"}
	case workflowconfig.AgentBackendClaudeCode:
		return []string{"auth", "logout"}
	case workflowconfig.AgentBackendAntigravity:
		return []string{"logout"}
	default:
		return nil
	}
}

func providerBaseCommandAndShell(backend workflowconfig.AgentBackend) (string, string) {
	switch backend.Kind {
	case workflowconfig.AgentBackendCodex:
		command := strings.TrimSpace(backend.Command)
		if command == "" {
			command = "codex"
		}
		command, _, _ = strings.Cut(command, " app-server")
		return strings.TrimSpace(command), backend.CodexOptions().Shell
	case workflowconfig.AgentBackendClaudeCode:
		command := strings.TrimSpace(backend.Command)
		if command == "" {
			command = "claude"
		}
		return command, backend.ClaudeCodeOptions().Shell
	case workflowconfig.AgentBackendAntigravity:
		command := strings.TrimSpace(backend.Command)
		if command == "" {
			command = "agy"
		}
		return command, backend.AntigravityOptions().Shell
	default:
		return strings.TrimSpace(backend.Command), ""
	}
}

func prepareProviderCommand(ctx context.Context, selected runnerLoginBackend, args []string, ensureDirs bool) (*exec.Cmd, error) {
	baseCommand, shell := providerBaseCommandAndShell(selected.Backend)
	switch selected.Backend.Kind {
	case workflowconfig.AgentBackendCodex:
		credPath, err := codexprofile.CredentialPath(selected.Backend.Command, os.LookupEnv, resolveProbeHomeDir)
		if err != nil {
			return nil, fmt.Errorf("resolve Codex source home: %w", err)
		}
		sourceHome := filepath.Dir(credPath)
		if ensureDirs {
			if err := os.MkdirAll(sourceHome, 0o700); err != nil {
				return nil, fmt.Errorf("create Codex home %q: %w", sourceHome, err)
			}
		}
		baseCommand = codexprofile.ReplaceCodexHomeAssignment(baseCommand, sourceHome)
		cmd := commandshell.CommandWithArgs(ctx, baseCommand, shell, args)
		env := probeBackendEnvironment(map[string]string{"CODEX_HOME": sourceHome}, os.LookupEnv, resolveProbeHomeDir)
		procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: env})
		return cmd, nil
	case workflowconfig.AgentBackendClaudeCode:
		cmd := commandshell.CommandWithArgs(ctx, baseCommand, shell, args)
		env := probeBackendEnvironment(nil, os.LookupEnv, resolveProbeHomeDir)
		if len(env) > 0 {
			procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: env})
		}
		return cmd, nil
	case workflowconfig.AgentBackendAntigravity:
		home := strings.TrimSpace(selected.Backend.AntigravityOptions().Home)
		cmd := commandshell.CommandWithArgs(ctx, baseCommand, shell, args)
		if home != "" {
			if ensureDirs {
				if err := os.MkdirAll(home, 0o700); err != nil {
					return nil, fmt.Errorf("create Antigravity home %q: %w", home, err)
				}
			}
			if err := antigravity.ApplyHomeEnvironment(cmd, home); err != nil {
				return nil, err
			}
		} else {
			env := probeBackendEnvironment(nil, os.LookupEnv, resolveProbeHomeDir)
			if len(env) > 0 {
				procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: env})
			}
		}
		return cmd, nil
	default:
		return nil, fmt.Errorf("provider %q is not supported", selected.Provider)
	}
}

func runProviderInteractiveCommand(ctx context.Context, cobraCmd *cobra.Command, selected runnerLoginBackend, args []string) error {
	cmd, err := prepareProviderCommand(ctx, selected, args, true)
	if err != nil {
		return err
	}
	cmd.Stdin = cobraCmd.InOrStdin()
	cmd.Stdout = cobraCmd.OutOrStdout()
	cmd.Stderr = cobraCmd.ErrOrStderr()
	runErr, cleanupErr := procgroup.RunInteractive(ctx, cmd)
	if runErr != nil {
		return runErr
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return cleanupErr
}

func verifyProviderBinary(backend workflowconfig.AgentBackend) error {
	baseCommand, _ := providerBaseCommandAndShell(backend)
	binary, customPath := extractCommandBinary(baseCommand)
	if binary == "" {
		return fmt.Errorf("provider command for backend %q is empty", backend.ID)
	}
	if customPath != "" && !strings.ContainsAny(binary, `/\`) {
		for _, dir := range filepath.SplitList(customPath) {
			if dir == "" {
				continue
			}
			candidate := filepath.Join(dir, binary)
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return nil
			}
		}
		return fmt.Errorf("provider binary %q for backend %q is missing from PATH", binary, backend.ID)
	}
	if _, err := exec.LookPath(binary); err != nil {
		return fmt.Errorf("provider binary %q for backend %q is missing: %w", binary, backend.ID, err)
	}
	return nil
}

func extractCommandBinary(command string) (binary string, customPath string) {
	fields := doctorWorkflowCommandFields(command)
	i := 0
	for i < len(fields) {
		name, value, isAssign := splitEnvAssignment(fields[i])
		if !isAssign {
			break
		}
		if name == "PATH" {
			customPath = value
		}
		i++
	}
	if i < len(fields) && isEnvCommand(fields[i]) {
		i++
		for i < len(fields) {
			token := fields[i]
			if token == "--" {
				i++
				break
			}
			if token == "-u" && i+1 < len(fields) {
				i += 2
				continue
			}
			if strings.HasPrefix(token, "-") {
				i++
				continue
			}
			if name, value, isAssign := splitEnvAssignment(token); isAssign {
				if name == "PATH" {
					customPath = value
				}
				i++
				continue
			}
			break
		}
	}
	if i >= len(fields) {
		return "", customPath
	}
	return fields[i], customPath
}

func splitEnvAssignment(token string) (string, string, bool) {
	name, value, ok := strings.Cut(token, "=")
	if !ok || !validEnvName(name) {
		return "", "", false
	}
	return name, value, true
}

func isMissingBinaryError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, exec.ErrNotFound) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "command not found") ||
		strings.Contains(lower, ": not found") ||
		strings.Contains(lower, "executable file not found") ||
		strings.Contains(lower, "no such file or directory")
}

func probeRunnerLoginStatus(ctx context.Context, backend runnerLoginBackend) runnerLoginStatusEntry {
	entry := runnerLoginStatusEntry{
		ID:       backend.ID,
		Provider: backend.Provider,
		Home:     backend.Home,
		State:    "unsupported",
		Projects: backend.Projects,
	}
	if !supportsRunnerLoginKind(backend.Backend.Kind) {
		return entry
	}
	if err := verifyProviderBinary(backend.Backend); err != nil {
		entry.State = "missing_binary"
		return entry
	}
	switch backend.Backend.Kind {
	case workflowconfig.AgentBackendClaudeCode:
		cmd := backendProbeCommand(ctx, backend.Backend.Command, backend.Backend.ClaudeCodeOptions().Shell, []string{"auth", "status", "--json"})
		env := probeBackendEnvironment(nil, os.LookupEnv, resolveProbeHomeDir)
		procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: env})
		output, err := runBackendProbe(ctx, cmd)
		var status struct {
			LoggedIn *bool  `json:"loggedIn"`
			Email    string `json:"email"`
		}
		if json.Unmarshal(output, &status) == nil && status.LoggedIn != nil {
			if *status.LoggedIn {
				entry.State = "signed_in"
				if label := strings.TrimSpace(status.Email); providercapacity.ValidAccountEmail(label) {
					entry.AccountLabel = label
				}
				return entry
			}
			entry.State = "signed_out"
			return entry
		}
		if err != nil {
			if looksSignedOut(string(output)) {
				entry.State = "signed_out"
			} else {
				entry.State = "error"
			}
			return entry
		}
		entry.State = "error"
		return entry
	case workflowconfig.AgentBackendCodex:
		prepared, err := codexprofile.PrepareCommandForRuntimeContext(ctx, backend.Backend.Command)
		if err != nil {
			entry.State = "error"
			return entry
		}
		command, _, _ := strings.Cut(prepared.Command, " app-server")
		env := probeBackendEnvironment(prepared.Environment, os.LookupEnv, resolveProbeHomeDir)
		cmd := backendProbeCommand(ctx, command, backend.Backend.CodexOptions().Shell, []string{"login", "status"})
		procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: env})
		output, err := runBackendProbe(ctx, cmd)
		if err == nil {
			entry.State = "signed_in"
			entry.AccountLabel = extractAccountEmailFromOutput(string(output))
			return entry
		}
		if looksSignedOut(string(output)) {
			entry.State = "signed_out"
			return entry
		}
		entry.State = "error"
		return entry
	case workflowconfig.AgentBackendAntigravity:
		options := backend.Backend.AntigravityOptions()
		var env map[string]string
		if home := strings.TrimSpace(options.Home); home != "" {
			env = map[string]string{
				"HOME":                               home,
				antigravity.ForceFileTokenStorageEnv: "1",
			}
		}
		env = probeBackendEnvironment(env, os.LookupEnv, resolveProbeHomeDir)
		baseCommand, shell := providerBaseCommandAndShell(backend.Backend)
		cmd := backendProbeCommand(ctx, baseCommand, shell, []string{"login", "--status"})
		procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: env})
		output, err := runBackendProbe(ctx, cmd)
		if err == nil {
			entry.State = "signed_in"
			entry.AccountLabel = extractAccountEmailFromOutput(string(output))
			return entry
		}
		if looksSignedOut(string(output)) {
			entry.State = "signed_out"
			return entry
		}
		probeErr := probeBackendSignIn(ctx, backend.Backend)
		if probeErr == nil {
			entry.State = "signed_in"
			return entry
		}
		var check *backendCheckError
		if errors.As(probeErr, &check) && check.SignedOut {
			entry.State = "signed_out"
			return entry
		}
		entry.State = "error"
		return entry
	default:
		return entry
	}
}

func looksSignedOut(output string) bool {
	lower := strings.ToLower(output)
	return strings.Contains(lower, "not logged in") ||
		strings.Contains(lower, "not signed in") ||
		strings.Contains(lower, "please sign in") ||
		strings.Contains(output, `"loggedIn":false`) ||
		strings.Contains(output, `"loggedIn": false`)
}

func extractAccountEmailFromOutput(output string) string {
	for _, field := range strings.Fields(output) {
		candidate := strings.Trim(field, "()<>[]{},;:\"'")
		if idx := strings.Index(candidate, "="); idx >= 0 {
			candidate = strings.Trim(candidate[idx+1:], "()<>[]{},;:\"'")
		}
		if providercapacity.ValidAccountEmail(candidate) {
			return candidate
		}
	}
	return ""
}

func writeRunnerLoginStatus(cmd *cobra.Command, entries []runnerLoginStatusEntry) error {
	output, err := OutputForCommand(cmd)
	if err != nil {
		return err
	}
	return output.Write(func(w io.Writer) error {
		tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
		if _, err := fmt.Fprintln(tw, "BACKEND\tPROVIDER\tHOME\tSTATUS\tACCOUNT"); err != nil {
			return err
		}
		for _, entry := range entries {
			home := entry.Home
			if home == "" {
				home = "-"
			}
			account := entry.AccountLabel
			if account == "" {
				account = "-"
			}
			if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", entry.ID, entry.Provider, home, entry.State, account); err != nil {
				return err
			}
		}
		return tw.Flush()
	}, entries)
}

func writeRunnerLoginResult(cmd *cobra.Command, result runnerLoginResult) error {
	output, err := OutputForCommand(cmd)
	if err != nil {
		return err
	}
	return output.Write(func(w io.Writer) error {
		_, err := fmt.Fprintln(w, result.Message)
		return err
	}, result)
}
