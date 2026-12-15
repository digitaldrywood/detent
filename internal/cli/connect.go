package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/digitaldrywood/detent/internal/cloudentry/oauth"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	hubclient "github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	servicepkg "github.com/digitaldrywood/detent/internal/service"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const defaultCloudURL = "https://cloud.detent.build"

type connectResult struct {
	OrganizationID   string             `json:"organization_id"`
	OrganizationName string             `json:"organization_name,omitempty"`
	OrganizationURL  string             `json:"organization_url"`
	IsolationTier    string             `json:"isolation_tier"`
	Providers        []string           `json:"providers,omitempty"`
	SelectedProvider string             `json:"selected_provider,omitempty"`
	Registration     runnerRegistration `json:"registration"`
	RunnerScope      string             `json:"runner_scope,omitempty"`
	RunnerProjectIDs []string           `json:"runner_project_ids,omitempty"`
	ProjectID        string             `json:"project_id,omitempty"`
	ProjectName      string             `json:"project_name,omitempty"`
	Repository       string             `json:"repository,omitempty"`
	ProjectURL       string             `json:"project_url,omitempty"`
	Warnings         []string           `json:"warnings,omitempty"`
}

type connectDeps struct {
	version       string
	goos          string
	lookupEnv     func(string) string
	startService  runnerServiceStarter
	httpClient    *http.Client
	openBrowser   func(context.Context, string) error
	approvalTimer func(time.Duration) *time.Timer
	approvalNow   func() time.Time
	approvalRand  func(int64) int64
	hostname      func() (string, error)
	getwd         func() (string, error)
	gitOrigin     func(context.Context, string) (string, error)
	checkCommand  func(context.Context, string, ...string) bool
	probe         func(context.Context, globalconfig.Config) (isolation.Report, []runnerauth.Problem)
	register      func(*cobra.Command, connectRegisterInput) error
	interactive   func(io.Reader) bool
	resolvePaths  func(configPath, workspaceRoot string) (runnerPaths, error)
}

type connectRegisterInput struct {
	hubURL        string
	organization  string
	token         string
	name          string
	capacity      int
	isolationTier string
	configPath    string
	workspaceRoot string
	service       bool
}

func newConnectCommand(version string, lookupEnv func(string) string, startService runnerServiceStarter) *cobra.Command {
	return newConnectCommandWithDeps(connectDeps{
		version:      version,
		goos:         runtime.GOOS,
		lookupEnv:    lookupEnv,
		startService: startService,
		openBrowser:  openSystemBrowser,
		hostname:     os.Hostname,
		getwd:        os.Getwd,
		gitOrigin:    detectGitOriginRepository,
		checkCommand: commandSucceeds,
		probe:        probeRunnerIsolation,
		interactive:  readerIsTerminal,
		resolvePaths: func(configPath, workspaceRoot string) (runnerPaths, error) {
			return resolveRunnerPaths(configPath, workspaceRoot, runnerPrivateLocation)
		},
	})
}

func newConnectCommandWithDeps(deps connectDeps) *cobra.Command {
	var hubURL, name, isolationTier, configPath, workspaceRoot, projectName, provider string
	var capacity int
	var service, noBrowser, remote, noProject, yes, force bool

	cmd := &cobra.Command{
		Use:   "connect",
		Short: "Sign in to Detent Cloud, enroll this computer as a runner, and optionally link this repository",
		Long: "Checks local coding tools, signs in to Detent Cloud in your browser without copy-pasting tokens, " +
			"enrolls this computer as a background runner, and offers to link the current Git repository as a project.",
		Example:      "detent connect\ndetent connect --remote\ndetent connect --force\ndetent connect --yes --name \"Build host\"",
		Args:         NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runConnect(cmd, deps, connectOptions{
				hubURL:        hubURL,
				name:          name,
				isolationTier: isolationTier,
				configPath:    configPath,
				workspaceRoot: workspaceRoot,
				projectName:   projectName,
				provider:      provider,
				capacity:      capacity,
				service:       service,
				noBrowser:     noBrowser,
				remote:        remote,
				noProject:     noProject,
				yes:           yes,
				force:         force,
			})
		},
	}

	cmd.Flags().StringVar(&hubURL, "url", defaultCloudURL, "Detent Cloud base URL")
	cmd.Flags().StringVar(&name, "name", "", "display name shown in Detent (default: host name)")
	cmd.Flags().IntVar(&capacity, "capacity", 1, "independent work items this host may run concurrently")
	cmd.Flags().StringVar(&isolationTier, "isolation-tier", "", "agent access: sandbox or native-trusted (default: auto-detect)")
	cmd.Flags().StringVar(&provider, "provider", "", "preferred AI coding CLI: claude, codex, agy, or opencode (default: auto-detect)")
	cmd.Flags().StringVar(&configPath, "config", "", "runner configuration path (default: ~/.config/detent-runner/global.yaml)")
	cmd.Flags().StringVar(&workspaceRoot, "workspace-root", "", "where project checkouts live (default: ~/detent-runner)")
	cmd.Flags().BoolVar(&service, "service", true, "install and start the runner as a background service")
	cmd.Flags().BoolVar(&noBrowser, "no-browser", false, "print the loopback sign-in URL instead of opening a browser")
	cmd.Flags().BoolVar(&remote, "remote", false, "sign in with a code in a browser on another computer")
	cmd.Flags().StringVar(&projectName, "project", "", "project name to create or link for the current repository")
	cmd.Flags().BoolVar(&noProject, "no-project", false, "skip linking the current Git repository")
	cmd.Flags().BoolVar(&yes, "yes", false, "accept defaults without prompting")
	cmd.Flags().BoolVar(&force, "force", false, "replace any existing local runner identity without prompting")
	return cmd
}

type connectOptions struct {
	hubURL        string
	name          string
	isolationTier string
	configPath    string
	workspaceRoot string
	projectName   string
	provider      string
	capacity      int
	service       bool
	noBrowser     bool
	remote        bool
	noProject     bool
	yes           bool
	force         bool
}

func runConnect(cmd *cobra.Command, deps connectDeps, opts connectOptions) error {
	ctx := cmd.Context()
	if opts.capacity < 1 {
		return errors.New("--capacity must be at least 1")
	}
	baseURL, err := normalizeCloudBaseURL(opts.hubURL)
	if err != nil {
		return err
	}
	hostname, err := deps.hostname()
	if err != nil || strings.TrimSpace(hostname) == "" {
		hostname = "local-runner"
	}
	prefillName := strings.TrimSpace(firstNonBlankString(opts.name, hostname))
	if _, ok := runnerauth.NormalizeDisplayName(prefillName); !ok {
		return errors.New("the runner name must contain 1 to 200 bytes without control characters")
	}

	var warnings []string
	var providers []string
	if deps.checkCommand != nil {
		providers = detectConnectProviders(ctx, deps.checkCommand)
		if len(providers) == 0 {
			warnings = append(warnings, "No AI coding CLI (claude, codex, agy, or opencode) was found on PATH. Install and sign in to at least one before dispatching work.")
		}
		if !deps.checkCommand(ctx, "gh", "auth", "status") {
			warnings = append(warnings, "GitHub CLI is not signed in. For private repositories, run `gh auth login` or configure Git credentials.")
		}
	}

	errOut := cmd.ErrOrStderr()
	selectedProvider := selectConnectProvider(opts.provider, providers, !opts.yes && deps.interactive != nil && deps.interactive(cmd.InOrStdin()), cmd.InOrStdin(), errOut)
	explicitTier := strings.TrimSpace(opts.isolationTier)
	tier := explicitTier
	detectedTier := ""
	if tier == "" {
		detectedTier = defaultConnectIsolationTier(ctx, deps)
		if detectedTier == isolation.NativeTrusted {
			if deps.interactive != nil && deps.interactive(cmd.InOrStdin()) {
				if !confirmConnectPromptDefaultNo(cmd.InOrStdin(), errOut, "Sandbox is unavailable on this machine. Continue with full host access (native-trusted)? [y/N] ") {
					return errors.New("cancelled: sandbox is unavailable; pass --isolation-tier native-trusted to opt in to full host access")
				}
			} else if !opts.yes {
				return errors.New("sandbox is unavailable on this machine; pass --isolation-tier native-trusted to opt in to full host access")
			}
		}
		tier = detectedTier
	}
	if err := isolation.ValidateTier(tier, deps.goos); err != nil {
		if errors.Is(err, isolation.ErrSandboxUnavailable) {
			return fmt.Errorf("%w; pass --isolation-tier native-trusted", err)
		}
		return fmt.Errorf("--isolation-tier must be sandbox or native-trusted: %w", err)
	}
	isolationNote := detectConnectIsolationNote(deps.goos, detectedTier, selectedProvider, providers)

	var detectedRepo string
	if !opts.noProject && deps.getwd != nil && deps.gitOrigin != nil {
		if cwd, err := deps.getwd(); err == nil {
			if repo, err := deps.gitOrigin(ctx, cwd); err == nil {
				detectedRepo = repo
			}
		}
	}

	fmt.Fprintf(errOut, "Checking this computer (%s, %s/%s)...\n", prefillName, deps.goos, runtime.GOARCH)
	if len(providers) > 0 {
		fmt.Fprintf(errOut, "  AI tools found: %s (using %s)\n", strings.Join(providers, ", "), selectedProvider)
	}
	fmt.Fprintf(errOut, "  Agent access: %s\n", tier)
	if detectedRepo != "" {
		fmt.Fprintf(errOut, "  Repository detected: %s\n", detectedRepo)
	}
	for _, warning := range warnings {
		fmt.Fprintf(errOut, "  Note: %s\n", warning)
	}

	client := deps.httpClient
	if client == nil {
		var transport http.RoundTripper
		if defaultTransport, ok := http.DefaultTransport.(*http.Transport); ok {
			transport = defaultTransport.Clone()
		}
		client = &http.Client{Timeout: 30 * time.Second, Transport: transport}
	}

	in := cmd.InOrStdin()
	ssh := isHeadlessSession(deps.lookupEnv)
	remote := opts.remote
	if !remote && ssh && !opts.yes && deps.interactive != nil && deps.interactive(in) {
		remote = confirmConnectPromptDefaultNo(in, errOut, "Is your browser on a different computer than this one? [y/N] ")
	}
	var tokenResp oauth.TokenResponse
	if remote {
		tokenResp, err = connectOAuthDeviceLogin(ctx, client, baseURL, prefillName, tier, isolationNote, deps.approvalNow, deps.approvalTimer, deps.approvalRand, errOut)
	} else {
		tokenResp, err = connectOAuthLogin(ctx, client, baseURL, prefillName, tier, isolationNote, opts.noBrowser || ssh, deps.openBrowser, deps.approvalTimer, errOut)
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(tokenResp.OrganizationID) == "" {
		return errors.New("sign-in succeeded, but the server did not return an organization; update Detent Cloud and retry")
	}
	orgURL := strings.TrimRight(firstNonBlankString(tokenResp.OrganizationURL, baseURL+"/organizations/"+tokenResp.OrganizationID), "/")
	runnerName := prefillName
	if tokenResp.RunnerName != "" {
		name, valid := runnerauth.NormalizeDisplayName(tokenResp.RunnerName)
		if !valid {
			return errors.New("sign-in returned an invalid runner name")
		}
		runnerName = name
	}
	if explicitTier == "" && tokenResp.RunnerIsolationTier != "" {
		if err := isolation.ValidateTier(tokenResp.RunnerIsolationTier, deps.goos); err != nil {
			if errors.Is(err, isolation.ErrSandboxUnavailable) {
				return fmt.Errorf("%w; choose Full access (native-trusted) in the browser or pass --isolation-tier native-trusted", err)
			}
			return errors.New("sign-in returned an invalid agent access tier, so nothing was enrolled; run detent connect again")
		}
		tier = tokenResp.RunnerIsolationTier
	}

	approved, err := approvedConnectRunnerScope(tokenResp)
	if err != nil {
		return err
	}
	var backups []connectBackup
	restore := func(cause error) error {
		if len(backups) == 0 {
			return cause
		}
		if paths, err := deps.resolvePaths(opts.configPath, opts.workspaceRoot); err == nil {
			if file, err := runnerauth.Load(paths.identity); err == nil && file.Credential != "" {
				probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				state, _, _ := probeExistingRunnerIdentity(probeCtx, client, orgURL, tokenResp.OrganizationID, file)
				cancel()
				if state == existingRunnerActive {
					fmt.Fprintf(errOut, "  Kept the newly registered runner identity at %s\n", paths.identity)
					return cause
				}
			}
		}
		for _, backup := range backups {
			if err := os.Rename(backup.backup, backup.original); err != nil {
				return errors.Join(cause, fmt.Errorf("restore %s from %s: %w", backup.original, backup.backup, err))
			}
			fmt.Fprintf(errOut, "  Restored %s\n", backup.original)
		}
		return fmt.Errorf("%w; this computer's previous registration was kept, so the project access you approved is not in effect. If the workspace is at its runner limit, remove this computer's existing runner in Detent Cloud and run detent connect again", cause)
	}
	action, existingReg, existingWarnings, err := prepareConnectExistingRunner(
		ctx,
		client,
		deps,
		opts,
		approved,
		&backups,
		orgURL,
		tokenResp.OrganizationID,
		tokenResp.OrganizationName,
		runnerName,
		in,
		errOut,
	)
	if err != nil {
		return err
	}
	warnings = append(warnings, existingWarnings...)

	var registration runnerRegistration
	if action == existingRunnerKeep {
		registration = existingReg
		requestedName := ""
		if tokenResp.RunnerName != "" && (runnerName != prefillName || strings.TrimSpace(opts.name) != "") {
			requestedName = runnerName
		}
		requestedTier := ""
		if explicitTier != "" || tokenResp.RunnerIsolationTier != "" {
			requestedTier = tier
		}
		name, savedTier, err := keepConnectRunnerSettings(ctx, client, orgURL, tokenResp, registration, requestedName, requestedTier)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("Could not apply or confirm the runner settings. %v", err))
		}
		tier = savedTier
		if name != "" {
			fmt.Fprintf(errOut, "Runner name: %q\n", name)
		}
	} else {
		enrollmentToken, err := createConnectEnrollment(ctx, client, orgURL, tokenResp.OrganizationID, tokenResp.AccessToken, approved)
		if err != nil {
			return restore(fmt.Errorf("create runner enrollment: %w", err))
		}

		installService := opts.service && deps.startService != nil
		if opts.service && deps.startService == nil && deps.register == nil {
			warnings = append(warnings, fmt.Sprintf("Background service installation is unavailable (%v); start the runner manually.", servicepkg.ErrUnsupported))
		}

		regInput := connectRegisterInput{
			hubURL:        orgURL,
			organization:  tokenResp.OrganizationID,
			token:         enrollmentToken,
			name:          runnerName,
			capacity:      opts.capacity,
			isolationTier: tier,
			configPath:    opts.configPath,
			workspaceRoot: opts.workspaceRoot,
			service:       installService,
		}

		if deps.register != nil {
			if err := deps.register(cmd, regInput); err != nil {
				return restore(err)
			}
		} else {
			registration, err = executeConnectRegistration(cmd, deps, regInput)
			if err != nil {
				return restore(err)
			}
		}
		fmt.Fprintf(errOut, "Runner name: %q\n", runnerName)
	}

	result := connectResult{
		OrganizationID:   tokenResp.OrganizationID,
		OrganizationName: tokenResp.OrganizationName,
		OrganizationURL:  orgURL,
		IsolationTier:    tier,
		Providers:        providers,
		SelectedProvider: selectedProvider,
		Registration:     registration,
		Warnings:         warnings,
	}
	if action != existingRunnerKeep {
		result.RunnerScope, result.RunnerProjectIDs = approved.scope, approved.projects
	}
	if len(backups) > 0 {
		result.Warnings = append(result.Warnings, "This computer was re-registered as a new runner. If its background service was already running, restart that service so it uses the new registration.")
	}

	if detectedRepo != "" && !opts.noProject {
		wantProject := strings.TrimSpace(opts.projectName)
		if wantProject == "" {
			wantProject = path.Base(detectedRepo)
		}
		link := opts.yes
		if !link && deps.interactive != nil && deps.interactive(in) {
			link = confirmConnectPrompt(in, errOut, fmt.Sprintf("Link %s as project %q? [Y/n] ", detectedRepo, wantProject))
		}
		if link {
			projectID, err := linkConnectProject(ctx, client, orgURL, tokenResp.OrganizationID, tokenResp.AccessToken, wantProject, detectedRepo)
			if err != nil {
				result.Warnings = append(result.Warnings, "Could not link repository automatically: "+err.Error())
			} else {
				result.ProjectID = projectID
				result.ProjectName = wantProject
				result.Repository = detectedRepo
				result.ProjectURL = fmt.Sprintf("%s/work/p/%s", orgURL, url.PathEscape(projectID))
				if approved.scope == "projects" && !slices.Contains(approved.projects, projectID) {
					result.Warnings = append(result.Warnings, fmt.Sprintf("This runner serves only the projects you approved, which do not include %s. Run detent connect again and select it to let this runner work on it.", wantProject))
				}
			}
		}
	}

	return writeConnectResult(cmd, result)
}

func detectConnectProviders(ctx context.Context, check func(context.Context, string, ...string) bool) []string {
	supported := []struct {
		name      string
		authArgs  []string
		probeArgs []string
	}{
		{name: "claude", authArgs: []string{"auth", "status"}, probeArgs: []string{"--version"}},
		{name: "codex", authArgs: []string{"login", "status"}, probeArgs: []string{"--version"}},
		{name: "agy", probeArgs: []string{"--version"}},
		{name: "opencode", probeArgs: []string{"--version"}},
	}
	var ready []string
	var installed []string
	for _, entry := range supported {
		if len(entry.authArgs) > 0 && check(ctx, entry.name, entry.authArgs...) {
			ready = append(ready, entry.name)
			continue
		}
		if check(ctx, entry.name, entry.probeArgs...) {
			installed = append(installed, entry.name)
		}
	}
	return append(ready, installed...)
}

func selectConnectProvider(requested string, available []string, interactive bool, in io.Reader, out io.Writer) string {
	if trimmed := strings.TrimSpace(requested); trimmed != "" {
		return trimmed
	}
	if len(available) == 0 {
		return ""
	}
	if len(available) == 1 || !interactive {
		return available[0]
	}
	fmt.Fprintf(out, "Multiple AI coding CLIs found (%s). Only one is needed.\n", strings.Join(available, ", "))
	for i, name := range available {
		suffix := ""
		if i == 0 {
			suffix = " (default)"
		}
		fmt.Fprintf(out, "  [%d] %s%s\n", i+1, name, suffix)
	}
	if _, err := io.WriteString(out, "Choose one [1]: "); err != nil {
		return available[0]
	}
	scanner := bufio.NewScanner(in)
	if !scanner.Scan() {
		return available[0]
	}
	choice := strings.TrimSpace(scanner.Text())
	if choice == "" {
		return available[0]
	}
	for i, name := range available {
		if strings.EqualFold(choice, name) || choice == strconv.Itoa(i+1) {
			return name
		}
	}
	return available[0]
}

func defaultConnectIsolationTier(ctx context.Context, deps connectDeps) string {
	if deps.goos == "windows" {
		return isolation.NativeTrusted
	}
	if deps.probe != nil {
		report, _ := deps.probe(ctx, globalconfig.Config{})
		if len(report) > 0 {
			allSandbox := true
			for _, tiers := range report {
				if !slices.Contains(tiers, isolation.Sandbox) {
					allSandbox = false
					break
				}
			}
			if !allSandbox {
				return isolation.NativeTrusted
			}
		}
	}
	return isolation.Sandbox
}

func detectConnectIsolationNote(goos, detectedTier, selectedProvider string, providers []string) string {
	if isolation.ValidateTier(isolation.Sandbox, goos) != nil {
		return oauth.RunnerIsolationNotePlatform
	}
	if selectedProvider == "agy" || slices.Contains(providers, "agy") {
		return oauth.RunnerIsolationNoteAntigravity
	}
	if selectedProvider == "opencode" || slices.Contains(providers, "opencode") {
		return oauth.RunnerIsolationNoteOpenCode
	}
	if detectedTier == isolation.NativeTrusted {
		return oauth.RunnerIsolationNoteBackend
	}
	return ""
}

func normalizeCloudBaseURL(raw string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", errors.New("--url is required")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("--url must be a valid Detent Cloud URL, for example https://cloud.detent.build")
	}
	if idx := strings.Index(parsed.Path, "/organizations/"); idx >= 0 {
		parsed.Path = strings.TrimRight(parsed.Path[:idx], "/")
	}
	return strings.TrimRight(parsed.String(), "/"), nil
}

func connectOAuthLogin(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	runnerName string,
	isolationTier string,
	isolationNote string,
	noBrowser bool,
	openBrowser func(context.Context, string) error,
	newTimer func(time.Duration) *time.Timer,
	statusOut io.Writer,
) (oauth.TokenResponse, error) {
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return oauth.TokenResponse{}, fmt.Errorf("listen for sign-in callback: %w", err)
	}
	serverStarted := false
	defer func() {
		if !serverStarted {
			if closeErr := listener.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
				slog.Warn("close oauth callback listener", "error", closeErr)
			}
		}
	}()

	redirect := url.URL{Scheme: "http", Host: listener.Addr().String(), Path: "/callback"}
	redirectURI := redirect.String()
	registered, err := registerConnectOAuthClient(ctx, client, baseURL, runnerName, redirectURI, "authorization_code")
	if err != nil {
		return oauth.TokenResponse{}, err
	}

	state, err := randomURLToken(24)
	if err != nil {
		return oauth.TokenResponse{}, fmt.Errorf("generate oauth state: %w", err)
	}
	verifier, err := randomURLToken(48)
	if err != nil {
		return oauth.TokenResponse{}, fmt.Errorf("generate pkce verifier: %w", err)
	}
	digest := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(digest[:])

	resource := baseURL + "/cli"
	authParams := url.Values{
		"client_id":                        {registered.ID},
		"redirect_uri":                     {redirectURI},
		"response_type":                    {"code"},
		"state":                            {state},
		"code_challenge":                   {challenge},
		"code_challenge_method":            {"S256"},
		"runner_scope":                     {"choose"},
		oauth.RunnerNameEditParameter:      {"true"},
		oauth.RunnerIsolationTierParameter: {isolationTier},
		"resource":                         {resource},
		"scope":                            {oauth.ScopeCLI},
	}
	if isolationNote != "" {
		authParams.Set(oauth.RunnerIsolationNoteParameter, isolationNote)
	}
	authURL := baseURL + "/oauth/authorize?" + authParams.Encode()

	results := make(chan connectCallback, 1)
	mux := http.NewServeMux()
	mux.HandleFunc(redirect.Path, func(w http.ResponseWriter, r *http.Request) {
		result, valid := validateConnectCallback(r.URL.Query(), state, baseURL)
		if !valid {
			writeConnectCallbackPage(w, http.StatusBadRequest, "This approval could not be completed", connectCallbackReturn)
			return
		}
		if result.err != nil {
			writeConnectCallbackPage(w, http.StatusOK, "Approval cancelled", connectCallbackReturn)
		} else {
			writeConnectCallbackPage(w, http.StatusOK, "Approval received", "Return to your terminal to finish connecting.")
		}
		select {
		case results <- result:
		default:
		}
	})

	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	serveDone := make(chan struct{})
	serveErrCh := make(chan error, 1)
	serverStarted = true
	go func() {
		defer close(serveDone)
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErrCh <- err
		}
	}()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Warn("shutdown oauth callback server", "error", err)
		}
		<-serveDone
	}()

	instructions := "Open this URL in your browser to sign in and approve this computer."
	if !noBrowser && openBrowser != nil && openBrowser(ctx, authURL) == nil {
		instructions = "Opened your browser to sign in and approve this computer. If it did not open, use this URL."
	}
	fmt.Fprintf(statusOut, "\n%s\n%s\n\nApprove only once. This link expires in 10 minutes.\nIf your browser is on a different computer, stop this and run detent connect --remote.\n\nWaiting for approval...\n", instructions, authURL)

	if newTimer == nil {
		newTimer = time.NewTimer
	}
	waitTimer := newTimer(10 * time.Minute)
	defer waitTimer.Stop()

	var cb connectCallback
	select {
	case cb = <-results:
	case serveErr := <-serveErrCh:
		return oauth.TokenResponse{}, fmt.Errorf("serve sign-in callback: %w", serveErr)
	case <-waitTimer.C:
		return oauth.TokenResponse{}, errors.New("approval was not received. Run detent connect again")
	case <-ctx.Done():
		return oauth.TokenResponse{}, ctx.Err()
	}

	if cb.err != nil {
		return oauth.TokenResponse{}, cb.err
	}

	token, err := exchangeConnectOAuthCode(ctx, client, baseURL, registered.ID, redirectURI, cb.code, verifier, resource)
	if err != nil {
		return oauth.TokenResponse{}, err
	}
	if cb.runnerScope != "" && token.RunnerScope != cb.runnerScope {
		return oauth.TokenResponse{}, errors.New("the project choice you approved was not returned by Detent Cloud, so nothing was enrolled; run detent connect again")
	}
	if cb.runnerName != "" && token.RunnerName != "" && token.RunnerName != cb.runnerName {
		return oauth.TokenResponse{}, errors.New("the runner name returned by Detent Cloud did not match the browser approval")
	}
	if cb.runnerIsolationTier != "" && token.RunnerIsolationTier != cb.runnerIsolationTier {
		return oauth.TokenResponse{}, errors.New("the agent access choice you approved was not returned by Detent Cloud, so nothing was enrolled; run detent connect again")
	}
	return token, nil
}

type connectCallback struct {
	code                string
	runnerScope         string
	runnerName          string
	runnerIsolationTier string
	err                 error
}

func validateConnectCallback(query url.Values, state, issuer string) (connectCallback, bool) {
	if query.Get("state") != state {
		return connectCallback{}, false
	}
	if iss := strings.TrimRight(query.Get("iss"), "/"); iss != "" && iss != issuer {
		return connectCallback{}, false
	}
	if errCode := query.Get("error"); errCode != "" {
		return connectCallback{err: fmt.Errorf("sign-in cancelled (%s)", errCode)}, true
	}
	code := query.Get("code")
	if code == "" {
		return connectCallback{}, false
	}
	return connectCallback{
		code:                code,
		runnerScope:         query.Get("runner_scope"),
		runnerName:          query.Get("runner_name"),
		runnerIsolationTier: query.Get(oauth.RunnerIsolationTierParameter),
	}, true
}

const connectCallbackReturn = "You can close this tab and return to your terminal."

const connectCallbackPage = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>%s · Detent</title>
<style>
:root { color-scheme: dark; --background: #0b0d10; --foreground: #edf0f4; --card: #11151b; --border: #262b33; --accent: #2dd4bf; }
@media (prefers-color-scheme: light) {
  :root { color-scheme: light; --background: #f7f8fa; --foreground: #1a1f27; --card: #ffffff; --border: #e4e7ec; --accent: #0f766e; }
}
body { box-sizing: border-box; margin: 0; min-height: 100vh; display: grid; place-items: center; padding: 1rem; background: var(--background); color: var(--foreground); font: 1rem/1.5 system-ui, -apple-system, "Segoe UI", sans-serif; }
main { max-width: 26rem; padding: 1.75rem; border: 1px solid var(--border); border-radius: .75rem; background: var(--card); }
svg { display: block; width: 2rem; height: 2rem; color: var(--accent); }
h1 { margin: .75rem 0 .5rem; font-size: 1.5rem; line-height: 1.25; }
p { margin: 0; }
</style>
</head>
<body>
<main>
<svg viewBox="0 0 100 100" aria-hidden="true" fill="currentColor"><path fill-rule="evenodd" d="M22 15 H50 C73 15 87 31 87 50 C87 69 73 85 50 85 H22 Z M41 32 H50 C63 32 70 41 70 50 C70 59 63 68 50 68 H41 Z"/><circle cx="51.5" cy="55.5" r="7.4"/></svg>
<h1>%s</h1>
<p>%s</p>
</main>
</body>
</html>`

func writeConnectCallbackPage(w http.ResponseWriter, status int, title, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if _, err := fmt.Fprintf(w, connectCallbackPage, title, title, message); err != nil {
		slog.Warn("write oauth callback response", "error", err)
	}
}

func registerConnectOAuthClient(ctx context.Context, client *http.Client, baseURL, runnerName, redirectURI, grantType string) (oauth.Client, error) {
	payload, err := json.Marshal(oauth.Client{
		Name:          oauth.RunnerClientName(runnerName),
		RunnerName:    runnerName,
		RedirectURIs:  []string{redirectURI},
		AuthMethod:    "none",
		GrantTypes:    []string{grantType, "refresh_token"},
		ResponseTypes: []string{"code"},
	})
	if err != nil {
		return oauth.Client{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/oauth/register", bytes.NewReader(payload))
	if err != nil {
		return oauth.Client{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return oauth.Client{}, fmt.Errorf("register oauth client: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return oauth.Client{}, fmt.Errorf("read oauth client registration: %w", err)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return oauth.Client{}, fmt.Errorf("register oauth client: %s", formatConnectHTTPError(resp.StatusCode, body))
	}
	var out oauth.Client
	if err := json.Unmarshal(body, &out); err != nil {
		return oauth.Client{}, fmt.Errorf("decode oauth client registration: %w", err)
	}
	return out, nil
}

func exchangeConnectOAuthCode(ctx context.Context, client *http.Client, baseURL, clientID, redirectURI, code, verifier, resource string) (oauth.TokenResponse, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {clientID},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"resource":      {resource},
		"scope":         {oauth.ScopeCLI},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return oauth.TokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return oauth.TokenResponse{}, fmt.Errorf("exchange oauth code: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return oauth.TokenResponse{}, fmt.Errorf("read oauth token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return oauth.TokenResponse{}, fmt.Errorf("exchange oauth code: %s", formatConnectHTTPError(resp.StatusCode, body))
	}
	var out oauth.TokenResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return oauth.TokenResponse{}, fmt.Errorf("decode oauth token response: %w", err)
	}
	return out, nil
}

type existingRunnerAction int

const (
	existingRunnerProceed existingRunnerAction = iota
	existingRunnerKeep
)

type existingRunnerProbeState int

const (
	existingRunnerUnknown existingRunnerProbeState = iota
	existingRunnerActive
	existingRunnerExpiredOrRevoked
)

type connectBackup struct {
	original string
	backup   string
}

type connectRunnerScope struct {
	scope    string
	projects []string
	explicit bool
}

func approvedConnectRunnerScope(response oauth.TokenResponse) (connectRunnerScope, error) {
	switch {
	case response.RunnerScope == "projects" && len(response.RunnerProjectIDs) > 0:
		return connectRunnerScope{scope: "projects", projects: slices.Clone(response.RunnerProjectIDs), explicit: true}, nil
	case response.RunnerScope == "" || response.RunnerScope == "organization":
		if len(response.RunnerProjectIDs) == 0 {
			return connectRunnerScope{scope: "organization", projects: []string{}, explicit: response.RunnerScope == "organization"}, nil
		}
	}
	return connectRunnerScope{}, errors.New("sign-in returned an unusable project choice, so nothing was enrolled; update detent and run detent connect again")
}

func (s connectRunnerScope) differsFrom(identity runnerauth.Identity) bool {
	if !s.explicit {
		return false
	}
	if s.scope == "organization" {
		return identity.Scope == "projects"
	}
	if identity.Scope != "projects" || len(identity.ProjectIDs) != len(s.projects) {
		return true
	}
	for _, project := range identity.ProjectIDs {
		if !slices.Contains(s.projects, string(project)) {
			return true
		}
	}
	return false
}

func prepareConnectExistingRunner(
	ctx context.Context,
	client *http.Client,
	deps connectDeps,
	opts connectOptions,
	approved connectRunnerScope,
	backups *[]connectBackup,
	orgURL, orgID, orgName, runnerName string,
	in io.Reader,
	errOut io.Writer,
) (existingRunnerAction, runnerRegistration, []string, error) {
	if deps.resolvePaths == nil {
		return existingRunnerProceed, runnerRegistration{}, nil, nil
	}
	paths, err := deps.resolvePaths(opts.configPath, opts.workspaceRoot)
	if err != nil {
		return existingRunnerProceed, runnerRegistration{}, nil, err
	}

	_, idStatErr := os.Lstat(paths.identity)
	identityExists := idStatErr == nil
	if idStatErr != nil && !errors.Is(idStatErr, os.ErrNotExist) {
		return existingRunnerProceed, runnerRegistration{}, nil, idStatErr
	}

	_, cfgStatErr := os.Lstat(paths.config)
	configExists := cfgStatErr == nil
	if cfgStatErr != nil && !errors.Is(cfgStatErr, os.ErrNotExist) {
		return existingRunnerProceed, runnerRegistration{}, nil, cfgStatErr
	}

	org := tracker.OrganizationID(orgID)
	configMismatch := false
	if configExists {
		wantCfg := runnerConfig(orgURL, org, runnerName, opts.capacity, paths)
		configMismatch = existingRunnerConfigMatches(paths.config, wantCfg) != nil
	}

	if !identityExists {
		if !configMismatch {
			return existingRunnerProceed, runnerRegistration{}, nil, nil
		}
		return handleConnectConfigMismatchOnly(paths, opts, deps, in, errOut)
	}

	isInteractive := deps.interactive != nil && deps.interactive(in)
	backupAndProceed := func(backupConfig bool) (existingRunnerAction, runnerRegistration, []string, error) {
		idBackup, err := backupConnectFile(paths.identity)
		if err != nil {
			return existingRunnerProceed, runnerRegistration{}, nil, fmt.Errorf("back up previous runner identity: %w", err)
		}
		if idBackup != "" {
			fmt.Fprintf(errOut, "  Backed up previous runner identity to %s\n", idBackup)
			if backups != nil {
				*backups = append(*backups, connectBackup{original: paths.identity, backup: idBackup})
			}
		}
		if backupConfig && configExists {
			cfgBackup, err := backupConnectFile(paths.config)
			if err != nil {
				err = fmt.Errorf("back up previous runner config: %w", err)
				if idBackup != "" {
					if restoreErr := os.Rename(idBackup, paths.identity); restoreErr != nil {
						err = errors.Join(err, fmt.Errorf("restore %s from %s: %w", paths.identity, idBackup, restoreErr))
					}
				}
				return existingRunnerProceed, runnerRegistration{}, nil, err
			}
			if cfgBackup != "" {
				fmt.Fprintf(errOut, "  Backed up previous runner config to %s\n", cfgBackup)
				if backups != nil {
					*backups = append(*backups, connectBackup{original: paths.config, backup: cfgBackup})
				}
			}
		}
		return existingRunnerProceed, runnerRegistration{}, nil, nil
	}

	file, loadErr := runnerauth.Load(paths.identity)
	if loadErr != nil || strings.TrimSpace(file.Identity.RunnerID) == "" || strings.TrimSpace(file.Credential) == "" {
		if opts.force || opts.yes {
			return backupAndProceed(configMismatch)
		}
		if isInteractive {
			if confirmConnectPrompt(in, errOut, "This computer has an unreadable runner identity. Re-register as a fresh runner? [Y/n] ") {
				return backupAndProceed(configMismatch)
			}
			return existingRunnerProceed, runnerRegistration{}, nil, errors.New("cancelled: existing runner identity was left unchanged")
		}
		return existingRunnerProceed, runnerRegistration{}, nil, errors.New("existing runner identity is unreadable; re-run with detent connect --force to re-register")
	}

	sameOrg := (file.Identity.OrganizationID == "" || file.Identity.OrganizationID == org) &&
		runnerHubMatches(file.HubURL, orgURL, org)
	if !sameOrg {
		existingTarget := firstNonBlankString(string(file.Identity.OrganizationID), file.HubURL)
		newTarget := firstNonBlankString(orgName, orgID)
		if opts.force {
			return backupAndProceed(true)
		}
		if isInteractive && !opts.yes {
			prompt := fmt.Sprintf("This computer is currently registered to %s (%s). Replace it and connect to %s? [y/N] ", existingTarget, file.Identity.RunnerID, newTarget)
			if confirmConnectPromptDefaultNo(in, errOut, prompt) {
				return backupAndProceed(true)
			}
			return existingRunnerProceed, runnerRegistration{}, nil, errors.New("cancelled: existing runner registration was left unchanged")
		}
		return existingRunnerProceed, runnerRegistration{}, nil, fmt.Errorf("this computer is already registered to %s (%s); re-run with detent connect --force to replace it, or pass --config with another path", existingTarget, file.Identity.RunnerID)
	}

	state, current, verified := probeExistingRunnerIdentity(ctx, client, orgURL, orgID, file)
	switch state {
	case existingRunnerExpiredOrRevoked:
		if opts.force || opts.yes {
			return backupAndProceed(configMismatch)
		}
		if isInteractive {
			prompt := fmt.Sprintf("This computer has an expired or revoked runner identity (%s). Re-register as a fresh runner? [Y/n] ", file.Identity.RunnerID)
			if confirmConnectPrompt(in, errOut, prompt) {
				return backupAndProceed(configMismatch)
			}
			return existingRunnerProceed, runnerRegistration{}, nil, errors.New("cancelled: existing runner identity was left unchanged")
		}
		return existingRunnerProceed, runnerRegistration{}, nil, fmt.Errorf("existing runner identity %s is expired or revoked; re-run with detent connect --force to re-register", file.Identity.RunnerID)

	case existingRunnerActive:
		if opts.force {
			return backupAndProceed(configMismatch)
		}
		if approved.differsFrom(current) || approved.scope == "projects" && !verified {
			fmt.Fprintln(errOut, "  The project access you approved differs from this computer's current registration; re-registering it.")
			return backupAndProceed(configMismatch)
		}
		if !configExists {
			fmt.Fprintln(errOut, "  This computer's runner configuration is missing; re-registering it.")
			return backupAndProceed(false)
		}
		if isInteractive && !opts.yes {
			prompt := fmt.Sprintf("This computer is already connected to %s (%s). Re-register as a fresh runner? [y/N] ", firstNonBlankString(orgName, orgID), file.Identity.RunnerID)
			if confirmConnectPromptDefaultNo(in, errOut, prompt) {
				return backupAndProceed(configMismatch)
			}
			return existingRunnerKeep, runnerRegistration{
				RunnerID:  file.Identity.RunnerID,
				MachineID: file.Identity.MachineID,
				Config:    paths.config,
				Identity:  paths.identity,
			}, nil, nil
		}
		return existingRunnerKeep, runnerRegistration{
			RunnerID:  file.Identity.RunnerID,
			MachineID: file.Identity.MachineID,
			Config:    paths.config,
			Identity:  paths.identity,
		}, []string{fmt.Sprintf("Already connected as %s; pass --force to re-register as a fresh runner.", file.Identity.RunnerID)}, nil

	default:
		if opts.force || approved.differsFrom(file.Identity) || approved.scope == "projects" {
			return backupAndProceed(configMismatch)
		}
		return existingRunnerProceed, runnerRegistration{}, nil, nil
	}
}

func handleConnectConfigMismatchOnly(
	paths runnerPaths,
	opts connectOptions,
	deps connectDeps,
	in io.Reader,
	errOut io.Writer,
) (existingRunnerAction, runnerRegistration, []string, error) {
	isInteractive := deps.interactive != nil && deps.interactive(in)
	if opts.force || (isInteractive && !opts.yes && confirmConnectPromptDefaultNo(in, errOut, paths.config+" points to a different runner configuration. Replace it? [y/N] ")) {
		cfgBackup, err := backupConnectFile(paths.config)
		if err != nil {
			return existingRunnerProceed, runnerRegistration{}, nil, fmt.Errorf("back up previous runner config: %w", err)
		}
		if cfgBackup != "" {
			fmt.Fprintf(errOut, "  Backed up previous runner config to %s\n", cfgBackup)
		}
		return existingRunnerProceed, runnerRegistration{}, nil, nil
	}
	if isInteractive && !opts.yes {
		return existingRunnerProceed, runnerRegistration{}, nil, errors.New("cancelled: existing runner configuration was left unchanged")
	}
	return existingRunnerProceed, runnerRegistration{}, nil, fmt.Errorf("%s points to a different runner configuration; re-run with detent connect --force to replace it, or pass --config with another path", paths.config)
}

func probeExistingRunnerIdentity(ctx context.Context, client *http.Client, orgURL, orgID string, file runnerauth.File) (existingRunnerProbeState, runnerauth.Identity, bool) {
	endpoint := fmt.Sprintf("%s/api/v2/organizations/%s/runners/%s", strings.TrimRight(orgURL, "/"), url.PathEscape(orgID), url.PathEscape(file.Identity.RunnerID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return existingRunnerUnknown, file.Identity, false
	}
	req.Header.Set("Authorization", "Bearer "+file.Credential)
	resp, err := client.Do(req)
	if err != nil {
		return existingRunnerUnknown, file.Identity, false
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		var current runnerauth.Identity
		if readErr != nil || json.Unmarshal(body, &current) != nil || current.Scope == "" {
			return existingRunnerActive, file.Identity, false
		}
		return existingRunnerActive, current, true
	case http.StatusUnauthorized, http.StatusForbidden:
		return existingRunnerExpiredOrRevoked, file.Identity, false
	default:
		return existingRunnerUnknown, file.Identity, false
	}
}

func backupConnectFile(path string) (string, error) {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	candidate := path + ".bak"
	if _, err := os.Lstat(candidate); err == nil {
		candidate = filepath.Join(filepath.Dir(path), filepath.Base(path)+".bak."+strconv.FormatInt(time.Now().UTC().UnixNano(), 10))
	}
	if err := os.Rename(path, candidate); err != nil {
		return "", err
	}
	return candidate, nil
}

func keepConnectRunnerSettings(ctx context.Context, client *http.Client, orgURL string, token oauth.TokenResponse, registration runnerRegistration, requestedName, requestedTier string) (string, string, error) {
	authorized, err := hubclient.New(hubclient.Config{
		URL: orgURL, HTTPClient: client, TokenSource: func() string { return token.AccessToken },
	})
	if err != nil {
		return "", "", err
	}
	fleet, err := hubclient.NewFleetClient(authorized, tracker.OrganizationID(token.OrganizationID), nil)
	if err != nil {
		return "", "", err
	}
	runner, err := fleet.RunnerRouting(ctx, registration.RunnerID)
	if err != nil {
		return "", "", fmt.Errorf("read runner routing: %w", err)
	}
	if runner.RunnerID != registration.RunnerID || runner.OrganizationID != tracker.OrganizationID(token.OrganizationID) {
		return "", "", errors.New("the Hub returned routing for a different runner")
	}
	nameChanged := requestedName != "" && requestedName != runner.DisplayName
	tierChanged := requestedTier != "" && requestedTier != runner.IsolationTier
	if !nameChanged && !tierChanged {
		return runner.DisplayName, runner.IsolationTier, nil
	}
	if nameChanged && !tierChanged {
		if err := fleet.RenameRunner(ctx, registration.RunnerID, runner.Revision, requestedName); err != nil {
			return runner.DisplayName, runner.IsolationTier, fmt.Errorf("save runner name: %w", err)
		}
		return requestedName, runner.IsolationTier, nil
	}
	updated := runner.Routing
	if nameChanged {
		updated.DisplayName = requestedName
	}
	updated.IsolationTier = requestedTier
	if err := fleet.UpdateRunner(ctx, registration.RunnerID, runnerauth.RoutingChange{
		Routing:          updated,
		ExpectedRevision: runner.Revision,
	}); err != nil {
		return runner.DisplayName, runner.IsolationTier, fmt.Errorf("save runner access tier: %w", err)
	}
	return updated.DisplayName, updated.IsolationTier, nil
}

func createConnectEnrollment(ctx context.Context, client *http.Client, orgURL, orgID, accessToken string, approved connectRunnerScope) (string, error) {
	payload, err := json.Marshal(map[string]any{
		"scope":       approved.scope,
		"project_ids": approved.projects,
		"operations":  []string{"read", "collaborate", "claim", "heartbeat", "events"},
		"ttl_seconds": 900,
	})
	if err != nil {
		return "", err
	}
	endpoint := fmt.Sprintf("%s/api/v2/organizations/%s/runner-enrollments", orgURL, url.PathEscape(orgID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", errors.New(formatConnectHTTPError(resp.StatusCode, body))
	}
	var created struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		return "", err
	}
	if strings.TrimSpace(created.Token) == "" {
		return "", errors.New("server returned an empty enrollment token")
	}
	return created.Token, nil
}

func executeConnectRegistration(cmd *cobra.Command, deps connectDeps, input connectRegisterInput) (runnerRegistration, error) {
	var out bytes.Buffer
	regCmd := newHubRunnerRegisterCommand(deps.version, deps.lookupEnv, deps.startService)
	regCmd.SetContext(cmd.Context())
	regCmd.SetOut(&out)
	regCmd.SetErr(cmd.ErrOrStderr())
	regCmd.SetIn(strings.NewReader(input.token + "\n"))
	args := []string{
		"--url", input.hubURL,
		"--organization", input.organization,
		"--enrollment-token-stdin",
		"--name", input.name,
		"--capacity", strconv.Itoa(input.capacity),
		"--isolation-tier", input.isolationTier,
		"--format", "json",
	}
	if input.configPath != "" {
		args = append(args, "--config", input.configPath)
	}
	if input.workspaceRoot != "" {
		args = append(args, "--workspace-root", input.workspaceRoot)
	}
	if input.service {
		args = append(args, "--service")
	}
	var format string
	AddFormatFlag(regCmd, &format)
	regCmd.SetArgs(args)
	if err := regCmd.Execute(); err != nil {
		return runnerRegistration{}, err
	}
	var registration runnerRegistration
	if err := json.Unmarshal(out.Bytes(), &registration); err != nil {
		return runnerRegistration{}, fmt.Errorf("parse runner registration output: %w", err)
	}
	return registration, nil
}

func linkConnectProject(ctx context.Context, client *http.Client, orgURL, orgID, accessToken, projectName, repository string) (string, error) {
	projectsURL := fmt.Sprintf("%s/api/v2/organizations/%s/projects", orgURL, url.PathEscape(orgID))
	projectID := findExistingConnectProject(ctx, client, projectsURL, accessToken, projectName, repository)

	if projectID == "" {
		createPayload, err := json.Marshal(map[string]any{
			"name":            projectName,
			"grant_access":    true,
			"idempotency_key": deterministicConnectKey("connect-create", orgID, strings.ToLower(projectName)),
		})
		if err != nil {
			return "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, projectsURL, bytes.NewReader(createPayload))
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		if readErr != nil {
			return "", readErr
		}
		if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("create project: %s", formatConnectHTTPError(resp.StatusCode, body))
		}
		var created struct {
			ProjectID string `json:"project_id"`
			ID        string `json:"id"`
		}
		if err := json.Unmarshal(body, &created); err != nil {
			return "", err
		}
		projectID = firstNonBlankString(created.ProjectID, created.ID)
		if projectID == "" {
			return "", errors.New("create project: server returned no project ID")
		}
	}

	intURL := fmt.Sprintf("%s/api/v2/organizations/%s/projects/%s/integration", orgURL, url.PathEscape(orgID), url.PathEscape(projectID))
	intReq, err := http.NewRequestWithContext(ctx, http.MethodGet, intURL, nil)
	if err != nil {
		return projectID, err
	}
	intReq.Header.Set("Authorization", "Bearer "+accessToken)
	intResp, err := client.Do(intReq)
	if err != nil {
		return projectID, err
	}
	intBody, readErr := io.ReadAll(io.LimitReader(intResp.Body, 64<<10))
	_ = intResp.Body.Close()
	if readErr != nil {
		return projectID, readErr
	}
	if intResp.StatusCode != http.StatusOK {
		return projectID, fmt.Errorf("read project integration: %s", formatConnectHTTPError(intResp.StatusCode, intBody))
	}
	var integration struct {
		Revision           string `json:"revision"`
		CheckoutRepository string `json:"checkout_repository"`
		Repository         string `json:"repository"`
	}
	if err := json.Unmarshal(intBody, &integration); err != nil {
		return projectID, err
	}
	if strings.EqualFold(firstNonBlankString(integration.CheckoutRepository, integration.Repository), repository) {
		return projectID, nil
	}

	bindPayload, err := json.Marshal(map[string]any{
		"expected_revision": integration.Revision,
		"repository":        repository,
		"source":            "runner_checkout",
		"idempotency_key":   deterministicConnectKey("connect-bind", orgID, projectID, strings.ToLower(repository)),
	})
	if err != nil {
		return projectID, err
	}
	bindURL := fmt.Sprintf("%s/api/v2/organizations/%s/projects/%s/onboarding/repository", orgURL, url.PathEscape(orgID), url.PathEscape(projectID))
	bindReq, err := http.NewRequestWithContext(ctx, http.MethodPost, bindURL, bytes.NewReader(bindPayload))
	if err != nil {
		return projectID, err
	}
	bindReq.Header.Set("Authorization", "Bearer "+accessToken)
	bindReq.Header.Set("Content-Type", "application/json")
	bindResp, err := client.Do(bindReq)
	if err != nil {
		return projectID, err
	}
	defer func() { _ = bindResp.Body.Close() }()
	if bindResp.StatusCode == http.StatusOK || bindResp.StatusCode == http.StatusCreated {
		return projectID, nil
	}
	bindBody, readErr := io.ReadAll(io.LimitReader(bindResp.Body, 64<<10))
	if readErr != nil {
		return projectID, fmt.Errorf("bind repository: server returned %d (read response: %w)", bindResp.StatusCode, readErr)
	}
	return projectID, fmt.Errorf("bind repository: %s", formatConnectHTTPError(bindResp.StatusCode, bindBody))
}

func findExistingConnectProject(ctx context.Context, client *http.Client, projectsURL, accessToken, projectName, repository string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, projectsURL, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	_ = resp.Body.Close()
	if readErr != nil || resp.StatusCode != http.StatusOK {
		return ""
	}
	var listing struct {
		Projects []struct {
			ID         string `json:"id"`
			ProjectID  string `json:"project_id"`
			Name       string `json:"name"`
			Repository string `json:"repository"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(body, &listing); err != nil {
		return ""
	}
	for _, p := range listing.Projects {
		if repository != "" && strings.EqualFold(p.Repository, repository) {
			return firstNonBlankString(p.ProjectID, p.ID)
		}
	}
	for _, p := range listing.Projects {
		if strings.EqualFold(p.Name, projectName) {
			return firstNonBlankString(p.ProjectID, p.ID)
		}
	}
	return ""
}

func deterministicConnectKey(prefix string, parts ...string) string {
	sum := sha256.Sum256([]byte(prefix + "\x00" + strings.Join(parts, "\x00")))
	return prefix + "-" + hex.EncodeToString(sum[:16])
}

func formatConnectHTTPError(status int, body []byte) string {
	var parsed struct {
		Error   string `json:"error"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &parsed) == nil {
		detail := firstNonBlankString(parsed.Message, parsed.Error, parsed.Code)
		if detail != "" {
			return fmt.Sprintf("server returned %d (%s)", status, detail)
		}
	}
	return fmt.Sprintf("server returned %d", status)
}

func writeConnectResult(cmd *cobra.Command, result connectResult) error {
	output, err := OutputForCommand(cmd)
	if err != nil {
		return err
	}
	return output.Write(func(w io.Writer) error {
		lines := []string{
			fmt.Sprintf("Connected runner %s to %s.", result.Registration.RunnerID, firstNonBlankString(result.OrganizationName, result.OrganizationID)),
		}
		switch result.RunnerScope {
		case "organization":
			lines = append(lines, "This runner serves all current and future projects.")
		case "projects":
			lines = append(lines, fmt.Sprintf("This runner serves only the %d approved project(s).", len(result.RunnerProjectIDs)))
		}
		if result.Registration.ServiceRun {
			lines = append(lines, "Started background service "+result.Registration.Service+".")
		} else if result.Registration.Config != "" {
			lines = append(lines, "Configuration: "+result.Registration.Config)
		}
		if result.ProjectID != "" {
			lines = append(lines, fmt.Sprintf("Linked project %s (%s).", result.ProjectName, result.Repository))
			lines = append(lines, "Open: "+result.ProjectURL)
		} else {
			lines = append(lines, "Open: "+result.OrganizationURL+"/work")
		}
		lines = append(lines, "Manage model routing and runner capacity in Detent Cloud: "+result.OrganizationURL+"/fleet")
		for _, step := range result.Registration.NextSteps {
			lines = append(lines, "Next: "+step)
		}
		for _, warning := range result.Warnings {
			lines = append(lines, "Note: "+warning)
		}
		_, err := fmt.Fprintln(w, strings.Join(lines, "\n"))
		return err
	}, result)
}

func detectGitOriginRepository(ctx context.Context, dir string) (string, error) {
	commandCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(commandCtx, "git", "-C", dir, "remote", "get-url", "origin").Output()
	if err != nil {
		return "", err
	}
	return parseGitHubRepositoryURL(strings.TrimSpace(string(out)))
}

func parseGitHubRepositoryURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("empty git remote")
	}
	var repoPath string
	switch {
	case strings.HasPrefix(raw, "git@"):
		_, rest, ok := strings.Cut(raw, ":")
		if !ok {
			return "", errors.New("invalid ssh remote")
		}
		repoPath = rest
	default:
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Host == "" {
			return "", errors.New("invalid remote url")
		}
		repoPath = strings.TrimPrefix(parsed.Path, "/")
	}
	repoPath = strings.TrimSuffix(strings.Trim(repoPath, "/"), ".git")
	parts := strings.Split(repoPath, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", errors.New("remote is not owner/name")
	}
	return parts[0] + "/" + parts[1], nil
}

func commandSucceeds(ctx context.Context, name string, args ...string) bool {
	commandCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return exec.CommandContext(commandCtx, name, args...).Run() == nil
}

func openSystemBrowser(ctx context.Context, rawURL string) error {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return errors.New("refusing to open non-http(s) URL in browser")
	}
	if port := parsed.Port(); port != "" {
		n, portErr := strconv.Atoi(port)
		if portErr != nil || n < 0 || n > 65535 {
			return errors.New("refusing to open URL with invalid port in browser")
		}
	}
	targetURL := parsed.String()
	var name string
	var args []string
	switch runtime.GOOS {
	case "darwin":
		name, args = "open", []string{targetURL}
	case "windows":
		name, args = "rundll32", []string{"url.dll,FileProtocolHandler", targetURL}
	default:
		name, args = "xdg-open", []string{targetURL}
	}
	return exec.CommandContext(ctx, name, args...).Start()
}

func isHeadlessSession(lookupEnv func(string) string) bool {
	if lookupEnv == nil {
		return false
	}
	return strings.TrimSpace(lookupEnv("SSH_CONNECTION")) != "" || strings.TrimSpace(lookupEnv("SSH_TTY")) != ""
}

func readerIsTerminal(r io.Reader) bool {
	file, ok := r.(*os.File)
	if !ok {
		return false
	}
	info, err := file.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

func confirmConnectPrompt(in io.Reader, out io.Writer, prompt string) bool {
	if _, err := io.WriteString(out, prompt); err != nil {
		return false
	}
	scanner := bufio.NewScanner(in)
	if !scanner.Scan() {
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(scanner.Text()))
	return answer == "" || answer == "y" || answer == "yes"
}

func confirmConnectPromptDefaultNo(in io.Reader, out io.Writer, prompt string) bool {
	if _, err := io.WriteString(out, prompt); err != nil {
		return false
	}
	scanner := bufio.NewScanner(in)
	if !scanner.Scan() {
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(scanner.Text()))
	return answer == "y" || answer == "yes"
}

func randomURLToken(bytesLen int) (string, error) {
	buf := make([]byte, bytesLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
