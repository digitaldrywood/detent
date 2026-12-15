package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/cli/codexprofile"
	"github.com/digitaldrywood/detent/internal/codex"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/hubclient"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/project"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

// collectRunnerLocalChecks reuses doctor and the configured provider's local
// authentication probe. Raw details never cross the runner/Hub boundary.
func collectRunnerLocalChecks(ctx context.Context, cfg globalconfig.Config, name string, diagnose func(context.Context, doctorConfig) doctorReport, auth func(context.Context, workflowconfig.AgentBackend) bool, report ...func(runnerauth.LocalChecks)) runnerauth.LocalChecks {
	checks := runnerauth.LocalChecks{Checkout: "failed", Configuration: "pending", Doctor: "pending", Provider: "pending"}
	publish := func() {
		for _, emit := range report {
			emit(checks)
		}
	}
	defer publish()
	var selected globalconfig.Project
	for _, candidate := range cfg.Projects {
		if candidate.ID == name {
			selected = candidate
			break
		}
	}
	if selected.Workdir == "" {
		return checks
	}
	if _, err := os.Stat(filepath.Join(selected.Workdir, ".git")); err != nil {
		return checks
	}
	checks.Checkout, checks.CheckoutAt = "passed", time.Now().UTC()
	checks.Configuration = "running"
	publish()
	if _, err := os.Stat(selected.Workflow); selected.WorkflowRef == "" && errors.Is(err, os.ErrNotExist) {
		checks.Configuration, checks.ConfigurationAt = "missing", time.Now().UTC()
		return checks
	}
	_, workflow, _, err := resolveRunnerProjectPolicy(ctx, cfg, name)
	checks.ConfigurationAt = time.Now().UTC()
	if err != nil {
		checks.Configuration = "failed"
		checks.ConfigurationMessage = strings.Join(strings.Fields(regexp.MustCompile("\x60[^\x60]*\x60|\x22[^\x22]*\x22|\x27[^\x27]*\x27").ReplaceAllString(err.Error(), "[value]")), " ")
		if len(checks.ConfigurationMessage) > 8000 {
			checks.ConfigurationMessage = checks.ConfigurationMessage[:8000]
		}
		if strings.Contains(checks.ConfigurationMessage, "retired configuration key") {
			checks.ConfigurationFix = "Run detent config migrate detent.yaml in the repository, review and commit the changes, then retry."
		}
		if errors.Is(err, workflowconfig.ErrNoProjectDefinition) || errors.Is(err, os.ErrNotExist) {
			checks.Configuration = "missing"
		}
		return checks
	}
	checks.Configuration = "passed"
	checks.RunnerSetupDeclared = new(workflow.Config.Hooks.RunnerSetup != "")
	checks.Doctor = "running"
	publish()
	diagnosis := diagnose(ctx, doctorConfig{ConfigPath: cfg.Path, ProjectID: name, Output: io.Discard, CheckTimeout: doctorCheckTimeout, Flags: runtimeFlags{Port: runtimeIntFlag{Value: 0, Set: true}}})
	checks.Doctor = "passed"
	for _, check := range diagnosis.Checks {
		if check.Status == doctorFail {
			checks.Doctor = "failed"
			break
		}
		if check.Status == doctorWarn {
			checks.Doctor = "warning"
		}
	}
	checks.DoctorAt = time.Now().UTC()
	checks.Provider = "running"
	publish()
	collectRunnerProviderChecks(ctx, workflow.Config, auth, &checks)
	return checks
}

func collectRunnerProviderChecks(ctx context.Context, cfg workflowconfig.Config, auth func(context.Context, workflowconfig.AgentBackend) bool, checks *runnerauth.LocalChecks) {
	checks.Provider = "passed"
	checks.ProviderKinds, checks.BackendSignIn = nil, nil
	for _, backend := range cfg.AgentBackendConfigs() {
		if backend.Disabled {
			continue
		}
		if !slices.Contains(checks.ProviderKinds, backend.Kind) {
			checks.ProviderKinds = append(checks.ProviderKinds, backend.Kind)
		}
		result := runnerauth.BackendSignIn{ID: backend.ID, Kind: backend.Kind, Status: runnerauth.BackendSignInUnknown}
		if backend.Kind == workflowconfig.AgentBackendAntigravity {
			result.Home = strings.TrimSpace(backend.AntigravityOptions().Home)
		}
		switch backend.Kind {
		case workflowconfig.AgentBackendCodex, workflowconfig.AgentBackendClaudeCode, workflowconfig.AgentBackendAntigravity:
			probeCtx, cancel := context.WithTimeout(ctx, doctorCheckTimeout)
			signedIn := auth(probeCtx, backend)
			switch {
			case signedIn:
				result.Status = runnerauth.BackendSignedIn
			case probeCtx.Err() == nil:
				result.Status = runnerauth.BackendSignInFailed
			}
			cancel()
		}
		checks.BackendSignIn = append(checks.BackendSignIn, result)
		switch result.Status {
		case runnerauth.BackendSignInFailed:
			checks.Provider = "failed"
		case runnerauth.BackendSignInUnknown:
			if checks.Provider == "passed" {
				checks.Provider = "pending"
			}
		}
	}
	if len(checks.ProviderKinds) == 0 {
		checks.Provider = "pending"
	}
	checks.ProviderAt = time.Now().UTC()
}

func probeRunnerProviderAuth(ctx context.Context, backend workflowconfig.AgentBackend) bool {
	switch backend.Kind {
	case workflowconfig.AgentBackendCodex:
		factory, _, err := codexprofile.NewTransportFactoryContext(ctx, backend.Command, backend.CodexOptions().Shell, buildCodexCommandFromConfig, codexprofile.PrepareCommandForRuntimeContext)
		if err != nil {
			return false
		}
		server, err := codex.NewAppServer(factory)
		if err != nil {
			return false
		}
		account, err := server.Account(ctx)
		return err == nil && strings.TrimSpace(account.Type) != ""
	case workflowconfig.AgentBackendClaudeCode:
		// Run auth status under the configured command's shell and environment.
		// The response may contain account information; only loggedIn leaves here.
		cmd := backendProbeCommand(ctx, backend.Command, backend.ClaudeCodeOptions().Shell, []string{"auth", "status", "--json"})
		cmd.Env = os.Environ()
		var output boundedProbeOutput
		cmd.Stdout = &output
		runErr, cleanupErr := procgroup.RunOwned(ctx, cmd)
		if runErr != nil || cleanupErr != nil {
			return false
		}
		var status struct {
			LoggedIn bool `json:"loggedIn"`
		}
		return json.Unmarshal(output.data, &status) == nil && status.LoggedIn
	case workflowconfig.AgentBackendAntigravity:
		return probeBackendSignIn(ctx, backend) == nil
	default:
		return false
	}
}

// reportRunnerSetup sends registration observations through the same negotiated
// heartbeat encoder used by the scheduler. Startup uses the scheduler's owner.
func reportRunnerSetup(ctx context.Context, cfg globalconfig.Config, version string) error {
	if cfg.Client.IdentityFile == "" || cfg.Path == "" {
		return nil
	}
	client, err := hubclient.New(hubclient.Config{URL: cfg.Client.URL, IdentityFile: cfg.Client.IdentityFile})
	if err != nil {
		return err
	}
	reports, err := collectRunnerSetupReports(ctx, cfg, client)
	if err != nil {
		return err
	}
	file, err := runnerauth.Load(cfg.Client.IdentityFile)
	if err != nil {
		return err
	}
	for name, checks := range reports {
		source := ""
		for _, selected := range cfg.Projects {
			if selected.ID == name && checks.Checkout == "passed" {
				source = selected.Workdir
				break
			}
		}
		report, err := workspace.ProbeCommitReport(ctx, source, workspace.CommitIdentity{Name: "Detent runner", Email: string(file.Identity.MachineID) + "@runners.detent.invalid"})
		if err != nil {
			return err
		}
		checks.CommitName, checks.CommitEmail, checks.CommitSigning = report.Identity.Name, report.Identity.Email, report.Signing
		native, err := client.Native(file.Identity.OrganizationID, tracker.ProjectID(cfg.Client.NativeProjects[name]))
		if err != nil {
			return err
		}
		if err := native.HeartbeatMachine(ctx, hubclient.Machine{ID: file.Identity.MachineID, DisplayName: cfg.Client.DisplayName, Capacity: cfg.Client.Capacity, Version: firstNonBlankString(version, "dev"), AntigravityHome: globalAntigravityHome(cfg), LocalChecks: &checks, Problems: report.Problems()}); err != nil {
			return err
		}
	}
	return nil
}

// collectRunnerSetupReports preserves real startup observations without sending
// a second startup heartbeat or repeating local probes at each heartbeat tick.
func collectRunnerSetupReports(ctx context.Context, cfg globalconfig.Config, client *hubclient.Client, report ...func(string, runnerauth.LocalChecks, error)) (map[string]runnerauth.LocalChecks, error) {
	reports := make(map[string]runnerauth.LocalChecks)
	if cfg.Client.IdentityFile == "" {
		for name := range cfg.Client.NativeProjects {
			reports[name] = runnerProjectLocalChecks(ctx, cfg, name)
		}
		return reports, nil
	}
	if cfg.Path == "" {
		return reports, nil
	}
	file, err := runnerauth.Load(cfg.Client.IdentityFile)
	if err != nil {
		return nil, err
	}
	for name, id := range cfg.Client.NativeProjects {
		native, err := client.Native(file.Identity.OrganizationID, tracker.ProjectID(id))
		if err != nil {
			return nil, err
		}
		checks := collectRunnerLocalChecks(ctx, cfg, name, func(ctx context.Context, cfg doctorConfig) doctorReport {
			return runDoctorStartupPreflight(ctx, cfg, options{}, doctorDeps{})
		}, probeRunnerProviderAuth)
		var setupErr error
		switch checks.Configuration {
		case "passed":
			var descriptor policy.Descriptor
			_, _, descriptor, setupErr = resolveRunnerProjectPolicy(ctx, cfg, name)
			if setupErr == nil {
				setupErr = native.ReportObservedPolicy(ctx, descriptor)
			}
			if setupErr != nil {
				var apiErr *hubclient.APIError
				if ctx.Err() != nil || errors.As(setupErr, &apiErr) && (apiErr.Status == http.StatusUnauthorized || apiErr.Status == http.StatusForbidden) {
					return nil, setupErr
				}
				checks.Configuration, checks.ConfigurationAt = "failed", time.Now().UTC()
				checks.ConfigurationMessage = "Project policy could not be resolved or reported."
			}
		case "failed":
			setupErr = errors.New(checks.ConfigurationMessage)
		}
		for _, emit := range report {
			emit(name, checks, setupErr)
		}
		reports[name] = checks
	}
	return reports, nil
}

// Registration must report missing checkout paths before the normal config
// loader can accept them. Keep the normal loader's expansion, defaults, and
// validation of everything except absent project paths.
func readRunnerSetupConfig(path string) (globalconfig.Config, error) {
	return globalconfig.Read(path, globalconfig.WithMissingProjectPaths())
}

func resolveRunnerProjectPolicy(ctx context.Context, cfg globalconfig.Config, name string) (globalconfig.Config, workflowconfig.Workflow, policy.Descriptor, error) {
	for _, selected := range cfg.Projects {
		if selected.ID == name {
			cfg.Projects = []globalconfig.Project{selected}
			break
		}
	}
	if len(cfg.Projects) != 1 || cfg.Projects[0].ID != name {
		return cfg, workflowconfig.Workflow{}, policy.Descriptor{}, errors.New("runner project is unavailable")
	}
	selected := project.ManagerConfigFromGlobal(cfg).Projects[0]
	workflow, err := project.LoadWorkflowContext(ctx, selected)
	if err != nil {
		return cfg, workflow, policy.Descriptor{}, err
	}
	enabled := 0
	for _, backend := range workflow.Config.AgentBackendConfigs() {
		if backend.Disabled {
			continue
		}
		if len(backend.ID) > runnerauth.MaxBackendIDBytes || strings.ContainsRune(backend.ID, 0) {
			return cfg, workflow, policy.Descriptor{}, fmt.Errorf("enabled backend IDs must be at most %d bytes and contain no NUL characters", runnerauth.MaxBackendIDBytes)
		}
		enabled++
		if enabled > runnerauth.MaxBackendSignIns {
			return cfg, workflow, policy.Descriptor{}, fmt.Errorf("runner configuration permits at most %d enabled backends", runnerauth.MaxBackendSignIns)
		}
	}
	descriptor, err := project.ResolvePolicy(selected, workflow)
	return cfg, workflow, descriptor, err
}

func runnerProjectLocalChecks(ctx context.Context, cfg globalconfig.Config, name string, report ...func(runnerauth.LocalChecks)) runnerauth.LocalChecks {
	return collectRunnerLocalChecks(ctx, cfg, name, func(ctx context.Context, doctor doctorConfig) doctorReport {
		opts := options{readDoctorProject: func(string, string) (globalconfig.Config, []string, error) {
			resolved, _, _, err := resolveRunnerProjectPolicy(ctx, cfg, name)
			return resolved, nil, err
		}}
		return runDoctorStartupPreflight(ctx, doctor, opts, doctorDeps{})
	}, probeRunnerProviderAuth, report...)
}
