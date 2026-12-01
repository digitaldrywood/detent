package runner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	githubconnector "github.com/digitaldrywood/detent/internal/connector/github"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/telemetry"
	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/workspace"
)

const (
	workerGitHubRateLimitBodyMaxBytes            = 64 * 1024
	workerGitHubProbeTimeout                     = 10 * time.Second
	workerGitHubTokenResolutionDefaultTimeout    = 15 * time.Second
	workerGitHubTokenResolutionDefaultAttempts   = 3
	workerGitHubTokenResolutionDefaultRetryDelay = 250 * time.Millisecond
)

var (
	ErrWorkerGitHubSharedReserve   = errors.New("worker github shared-budget reserve must be above the orchestrator dispatch floor")
	ErrWorkerGitHubRESTReserved    = errors.New("worker github REST budget reached reserved headroom")
	ErrWorkerGitHubBudgetMonitor   = errors.New("worker github REST budget monitor failed")
	ErrWorkerGitHubTokenResolution = errors.New("worker github token resolution unavailable")
	workerGitHubEnvNamePattern     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

type workerGitHubCredentialMode string

const (
	workerGitHubCredentialDisabled     workerGitHubCredentialMode = "isolated_disabled"
	workerGitHubCredentialUnclassified workerGitHubCredentialMode = "unclassified"
	workerGitHubCredentialShared       workerGitHubCredentialMode = "shared_budget"
	workerGitHubCredentialDistinct     workerGitHubCredentialMode = "distinct_principal"
)

type workerGitHubHTTPClient interface {
	Do(*http.Request) (*http.Response, error)
}

type workerGitHubProbeContextFactory func(context.Context) (context.Context, context.CancelFunc)

type workerGitHubTokenResolver func(context.Context) (string, error)

type workerGitHubTokenResolutionSleeper func(context.Context, time.Duration) error

type workerGitHubTokenResolutionOptions struct {
	Timeout      time.Duration
	MaxAttempts  int
	RetryBackoff time.Duration
	Sleep        workerGitHubTokenResolutionSleeper
}

type WorkerGitHubTokenResolutionError struct {
	Attempts int
	Timeout  time.Duration
	Err      error
}

func (e *WorkerGitHubTokenResolutionError) Error() string {
	if e == nil {
		return ErrWorkerGitHubTokenResolution.Error()
	}
	message := fmt.Sprintf("resolve worker.github_token via gh auth token after %d attempts", e.Attempts)
	if e.Timeout > 0 {
		message += fmt.Sprintf(" with %s per-attempt timeout", e.Timeout)
	}
	if e.Err != nil {
		message += ": " + e.Err.Error()
	}
	return message
}

func (e *WorkerGitHubTokenResolutionError) Unwrap() []error {
	if e == nil || e.Err == nil {
		return []error{ErrWorkerGitHubTokenResolution}
	}
	return []error{ErrWorkerGitHubTokenResolution, e.Err}
}

func AsWorkerGitHubTokenResolutionError(err error) (*WorkerGitHubTokenResolutionError, bool) {
	var resolutionErr *WorkerGitHubTokenResolutionError
	if !errors.As(err, &resolutionErr) || resolutionErr == nil {
		return nil, false
	}
	return resolutionErr, true
}

type workerGitHubPolicy struct {
	Enabled              bool
	CredentialMode       workerGitHubCredentialMode
	Token                string
	OrchestratorToken    string
	CredentialIdentity   string
	Principal            connector.IssueActor
	PrincipalID          int64
	RateLimitURL         string
	GraphQLURL           string
	MinRemaining         int64
	OrchestratorFloor    int64
	PollInterval         time.Duration
	HTTPClient           workerGitHubHTTPClient
	ProbeContext         workerGitHubProbeContextFactory
	Poll                 <-chan time.Time
	Logger               *slog.Logger
	ProjectID            string
	IssueIdentifier      string
	classificationLogged bool
}

type workerGitHubBudget struct {
	Limit      int64
	Used       int64
	Remaining  int64
	ResetAt    time.Time
	ObservedAt time.Time
}

type WorkerGitHubBudgetMonitorError struct {
	CredentialIdentity string
	Consumer           string
	Operation          string
	Err                error
}

func (e *WorkerGitHubBudgetMonitorError) Error() string {
	if e == nil {
		return ErrWorkerGitHubBudgetMonitor.Error()
	}
	message := ErrWorkerGitHubBudgetMonitor.Error()
	if operation := strings.TrimSpace(e.Operation); operation != "" {
		message += ": operation=" + operation
	}
	if consumer := strings.TrimSpace(e.Consumer); consumer != "" {
		message += " consumer=" + consumer
	}
	if credential := strings.TrimSpace(e.CredentialIdentity); credential != "" {
		message += " credential_identity=" + credential
	}
	if e.Err != nil {
		message += ": " + e.Err.Error()
	}
	return message
}

func (e *WorkerGitHubBudgetMonitorError) Unwrap() []error {
	if e == nil || e.Err == nil {
		return []error{ErrWorkerGitHubBudgetMonitor}
	}
	return []error{ErrWorkerGitHubBudgetMonitor, e.Err}
}

func AsWorkerGitHubBudgetMonitorError(err error) (*WorkerGitHubBudgetMonitorError, bool) {
	var monitorErr *WorkerGitHubBudgetMonitorError
	if !errors.As(err, &monitorErr) || monitorErr == nil {
		return nil, false
	}
	return monitorErr, true
}

func (r *Runner) workerGitHubPolicy(ctx context.Context, cfg config.Config, issueIdentifier string) (workerGitHubPolicy, error) {
	policy, err := newWorkerGitHubPolicy(ctx, cfg, r.projectID, issueIdentifier, r.lookupEnv, nil, nil, r.logger)
	if err != nil {
		return workerGitHubPolicy{}, err
	}
	return policy.classifyCredential(ctx)
}

func (r *Runner) logWorkerGitHubPolicyError(issue connector.Issue, err error, attrs ...any) {
	attrs = append(attrs, "scope", "instance")
	resolutionErr, ok := AsWorkerGitHubTokenResolutionError(err)
	if !ok {
		r.logWorkerEvent(issue, "worker_github_credential_refused", append(attrs, "error", err)...)
		return
	}
	attrs = append(attrs,
		"attempts", resolutionErr.Attempts,
		"timeout_ms", resolutionErr.Timeout.Milliseconds(),
		"error", err,
	)
	r.logWorkerEventLevel(slog.LevelWarn, issue, "worker_github_token_resolution_unavailable", attrs...)
}

func (r *Runner) ProbeGitHubRESTBudget(ctx context.Context, issue connector.Issue) (telemetry.RESTBudget, bool, error) {
	workflow, _, _, _ := r.runtimeSnapshot()
	policy, err := newWorkerGitHubPolicy(ctx, workflow.Config, r.projectID, issue.Identifier, r.lookupEnv, nil, nil, r.logger)
	if err != nil {
		return telemetry.RESTBudget{}, true, err
	}
	if !policy.Enabled {
		return telemetry.RESTBudget{}, false, nil
	}
	if policy.CredentialMode == workerGitHubCredentialShared {
		policy, err = policy.validateSharedCredential()
	} else {
		policy, err = policy.classifyCredential(ctx)
	}
	if err != nil {
		return telemetry.RESTBudget{}, true, err
	}
	budget, err := policy.probe(ctx)
	if err != nil {
		return telemetry.RESTBudget{}, true, policy.monitorError("recovery_probe", err)
	}
	return policy.restBudget(budget), true, nil
}

func workerGitHubPolicyName(policy workerGitHubPolicy) string {
	if policy.CredentialMode != "" {
		return string(policy.CredentialMode)
	}
	if policy.Enabled {
		return string(workerGitHubCredentialUnclassified)
	}
	return string(workerGitHubCredentialDisabled)
}

func mergeAgentRateLimits(current *telemetry.RateLimits, incoming *telemetry.RateLimits) *telemetry.RateLimits {
	if incoming == nil {
		return current
	}
	if current == nil {
		cloned := *incoming
		cloned.GitHubRESTBudgets = mergeAgentRESTBudgets(nil, incoming.GitHubRESTBudgets)
		return &cloned
	}
	merged := *current
	if incoming.LimitID != "" {
		merged.LimitID = incoming.LimitID
	}
	if incoming.LimitName != "" {
		merged.LimitName = incoming.LimitName
	}
	if incoming.ReachedType != "" {
		merged.ReachedType = incoming.ReachedType
	}
	if incoming.Primary != nil {
		merged.Primary = incoming.Primary
	}
	if incoming.Secondary != nil {
		merged.Secondary = incoming.Secondary
	}
	if incoming.Credits != nil {
		merged.Credits = incoming.Credits
	}
	if incoming.GitHubGraphQL != nil {
		merged.GitHubGraphQL = incoming.GitHubGraphQL
	}
	if incoming.GitHubREST != nil {
		merged.GitHubREST = incoming.GitHubREST
	}
	merged.GitHubRESTBudgets = mergeAgentRESTBudgets(current.GitHubRESTBudgets, incoming.GitHubRESTBudgets)
	if incoming.GraphQLCost != nil {
		merged.GraphQLCost = incoming.GraphQLCost
	}
	if incoming.RESTUsage != nil {
		merged.RESTUsage = incoming.RESTUsage
	}
	return &merged
}

func mergeAgentRESTBudgets(current []telemetry.RESTBudget, incoming []telemetry.RESTBudget) []telemetry.RESTBudget {
	budgets := make(map[string]telemetry.RESTBudget, len(current)+len(incoming))
	for _, budget := range append(append([]telemetry.RESTBudget(nil), current...), incoming...) {
		consumer := strings.TrimSpace(budget.Consumer)
		if consumer == "" {
			consumer = telemetry.RESTConsumerOrchestrator
		}
		key := consumer + "\x00" + strings.TrimSpace(budget.CredentialIdentity) + "\x00" + strings.TrimSpace(budget.EndpointFamily) + "\x00" + strings.TrimSpace(budget.Resource)
		existing, ok := budgets[key]
		if !ok || budget.ObservedAt == nil || existing.ObservedAt == nil || !budget.ObservedAt.Before(*existing.ObservedAt) {
			budgets[key] = budget
		}
	}
	out := make([]telemetry.RESTBudget, 0, len(budgets))
	for _, budget := range budgets {
		out = append(out, budget)
	}
	sort.Slice(out, func(i, j int) bool {
		left := strings.TrimSpace(out[i].Consumer) + "\x00" + out[i].CredentialIdentity + "\x00" + out[i].EndpointFamily
		right := strings.TrimSpace(out[j].Consumer) + "\x00" + out[j].CredentialIdentity + "\x00" + out[j].EndpointFamily
		return left < right
	})
	return out
}

func newWorkerGitHubPolicy(ctx context.Context, cfg config.Config, projectID string, issueIdentifier string, lookupEnv func(string) string, resolveGHAuthToken workerGitHubTokenResolver, httpClient workerGitHubHTTPClient, logger *slog.Logger) (workerGitHubPolicy, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if lookupEnv == nil {
		lookupEnv = os.Getenv
	}
	if resolveGHAuthToken == nil {
		resolveGHAuthToken = defaultWorkerGitHubToken
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	rawWorkerToken := strings.TrimSpace(cfg.Worker.GitHubToken)
	if rawWorkerToken == "" {
		return workerGitHubPolicy{
			CredentialMode:    workerGitHubCredentialDisabled,
			MinRemaining:      int64(cfg.Worker.GitHubRESTMinReserve),
			OrchestratorFloor: int64(cfg.Tracker.GitHubRESTMinReserve),
			PollInterval:      time.Duration(cfg.Worker.GitHubRESTPollIntervalMS) * time.Millisecond,
			HTTPClient:        httpClient,
			Logger:            logger,
			ProjectID:         strings.TrimSpace(projectID),
			IssueIdentifier:   strings.TrimSpace(issueIdentifier),
		}, nil
	}

	workerToken, err := resolveWorkerGitHubSecret(ctx, rawWorkerToken, lookupEnv, resolveGHAuthToken, workerGitHubTokenResolutionOptions{
		Timeout: time.Duration(cfg.Worker.GitHubTokenResolutionTimeoutMS) * time.Millisecond,
	})
	if err != nil {
		return workerGitHubPolicy{}, err
	}
	orchestratorCredential := ""
	if cfg.Tracker.Kind == config.TrackerGitHub {
		orchestratorCredential = cfg.Tracker.APIKey
	}
	orchestratorToken, err := resolveWorkerGitHubSecretReference(strings.TrimSpace(orchestratorCredential), lookupEnv)
	if err != nil {
		return workerGitHubPolicy{}, fmt.Errorf("resolve orchestrator github credential for worker isolation: %w", err)
	}
	rateLimitURL, graphQLURL, endpointIdentity, err := workerGitHubEndpoints(cfg)
	if err != nil {
		return workerGitHubPolicy{}, err
	}
	sum := sha256.Sum256([]byte(endpointIdentity + "\x00" + workerToken))
	credentialMode := workerGitHubCredentialUnclassified
	if orchestratorToken != "" && workerToken == orchestratorToken {
		credentialMode = workerGitHubCredentialShared
	} else if orchestratorToken == "" {
		credentialMode = workerGitHubCredentialDistinct
	}
	return workerGitHubPolicy{
		Enabled:            true,
		CredentialMode:     credentialMode,
		Token:              workerToken,
		OrchestratorToken:  orchestratorToken,
		CredentialIdentity: fmt.Sprintf("github-rest:%x", sum[:6]),
		RateLimitURL:       rateLimitURL,
		GraphQLURL:         graphQLURL,
		MinRemaining:       int64(cfg.Worker.GitHubRESTMinReserve),
		OrchestratorFloor:  int64(cfg.Tracker.GitHubRESTMinReserve),
		PollInterval:       time.Duration(cfg.Worker.GitHubRESTPollIntervalMS) * time.Millisecond,
		HTTPClient:         httpClient,
		ProbeContext:       withWorkerGitHubProbeTimeout,
		Logger:             logger,
		ProjectID:          strings.TrimSpace(projectID),
		IssueIdentifier:    strings.TrimSpace(issueIdentifier),
	}, nil
}

func withWorkerGitHubProbeTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, workerGitHubProbeTimeout)
}

func resolveWorkerGitHubSecret(
	ctx context.Context,
	value string,
	lookupEnv func(string) string,
	resolveGHAuthToken workerGitHubTokenResolver,
	options workerGitHubTokenResolutionOptions,
) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	if config.IsGitHubTokenSentinel(value) {
		return resolveWorkerGitHubToken(ctx, resolveGHAuthToken, options)
	}
	return resolveWorkerGitHubSecretReference(value, lookupEnv)
}

func resolveWorkerGitHubToken(
	ctx context.Context,
	resolve workerGitHubTokenResolver,
	options workerGitHubTokenResolutionOptions,
) (string, error) {
	if options.Timeout <= 0 {
		options.Timeout = workerGitHubTokenResolutionDefaultTimeout
	}
	if options.MaxAttempts <= 0 {
		options.MaxAttempts = workerGitHubTokenResolutionDefaultAttempts
	}
	if options.RetryBackoff <= 0 {
		options.RetryBackoff = workerGitHubTokenResolutionDefaultRetryDelay
	}
	if options.Sleep == nil {
		options.Sleep = sleepWorkerGitHubTokenResolution
	}
	var lastErr error
	for attempt := 1; attempt <= options.MaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		attemptCtx, cancel := context.WithTimeout(ctx, options.Timeout)
		resolved, err := resolve(attemptCtx)
		attemptErr := attemptCtx.Err()
		cancel()
		if err == nil {
			resolved = strings.TrimSpace(resolved)
			if resolved != "" {
				return resolved, nil
			}
			err = errors.New("gh auth token returned an empty token")
		} else if attemptErr != nil && ctx.Err() == nil {
			err = attemptErr
		}
		lastErr = err
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if attempt == options.MaxAttempts {
			break
		}
		delay := options.RetryBackoff * time.Duration(attempt)
		if err := options.Sleep(ctx, delay); err != nil {
			return "", err
		}
	}
	return "", &WorkerGitHubTokenResolutionError{
		Attempts: options.MaxAttempts,
		Timeout:  options.Timeout,
		Err:      lastErr,
	}
}

func sleepWorkerGitHubTokenResolution(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func resolveWorkerGitHubSecretReference(value string, lookupEnv func(string) string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	name, referenced := strings.CutPrefix(value, "$")
	if !referenced || !workerGitHubEnvNamePattern.MatchString(name) {
		return value, nil
	}
	resolved := strings.TrimSpace(lookupEnv(name))
	if resolved == "" {
		return "", fmt.Errorf("worker github credential environment variable %s is empty", name)
	}
	return resolved, nil
}

func defaultWorkerGitHubToken(ctx context.Context) (string, error) {
	path, err := exec.LookPath("gh")
	if err != nil {
		return "", errors.New("gh was not found on PATH")
	}
	cmd := exec.CommandContext(ctx, path, "auth", "token") // #nosec G204 -- gh path is PATH-resolved and arguments are fixed.
	cmd.Env = hostGitHubCLIEnviron()
	output, err := commandshell.CommandOutput(ctx, cmd, true)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		if detail := strings.TrimSpace(string(output)); detail != "" {
			return "", fmt.Errorf("gh auth token failed: %w: %s", err, detail)
		}
		return "", fmt.Errorf("gh auth token failed: %w", err)
	}
	token := strings.TrimSpace(string(output))
	if token == "" {
		return "", errors.New("gh auth token returned an empty token")
	}
	return token, nil
}

var hostGitHubCLIVariables = []string{"GH_CONFIG_DIR", "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}

var hostGitHubCLI struct {
	mu       sync.Mutex
	captured bool
	values   map[string]*string
}

func captureHostGitHubCLIEnvironment() {
	hostGitHubCLI.mu.Lock()
	defer hostGitHubCLI.mu.Unlock()
	if hostGitHubCLI.captured {
		return
	}
	hostGitHubCLI.values = make(map[string]*string, len(hostGitHubCLIVariables))
	for _, name := range hostGitHubCLIVariables {
		if value, ok := os.LookupEnv(name); ok {
			hostGitHubCLI.values[name] = &value
		} else {
			hostGitHubCLI.values[name] = nil
		}
	}
	hostGitHubCLI.captured = true
}

func hostGitHubCLIEnviron() []string {
	hostGitHubCLI.mu.Lock()
	defer hostGitHubCLI.mu.Unlock()
	environ := os.Environ()
	if !hostGitHubCLI.captured {
		return environ
	}
	result := make([]string, 0, len(environ))
	for _, entry := range environ {
		name, _, _ := strings.Cut(entry, "=")
		if _, overridden := hostGitHubCLI.values[name]; !overridden {
			result = append(result, entry)
		}
	}
	for _, name := range hostGitHubCLIVariables {
		if value := hostGitHubCLI.values[name]; value != nil {
			result = append(result, name+"="+*value)
		}
	}
	return result
}

func workerGitHubEndpoints(cfg config.Config) (string, string, string, error) {
	graphQLEndpoint := ""
	if cfg.Tracker.Kind == config.TrackerGitHub {
		graphQLEndpoint = strings.TrimSpace(cfg.Tracker.Endpoint)
	}
	if graphQLEndpoint == "" {
		graphQLEndpoint = "https://api.github.com/graphql"
	}
	parsed, err := url.Parse(graphQLEndpoint)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", "", "", fmt.Errorf("invalid worker github endpoint %q", graphQLEndpoint)
	}
	parsed.RawQuery = ""
	parsed.Fragment = ""
	graphQLURL := parsed.String()
	parsed.Path = strings.TrimSuffix(strings.TrimRight(parsed.Path, "/"), "/graphql")
	endpointIdentity := strings.TrimRight(parsed.String(), "/")
	parsed.Path += "/rate_limit"
	rateLimitURL := parsed.String()
	return rateLimitURL, graphQLURL, endpointIdentity, nil
}

func configureWorkerGitHubEnvironment(request *AgentTurnRequest) error {
	if request == nil || strings.TrimSpace(request.TempDir) == "" {
		return nil
	}
	configDir := filepath.Join(request.TempDir, "github-cli")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return fmt.Errorf("create worker github config directory: %w", err)
	}
	variables := make(map[string]string, len(request.Environment.Variables)+5)
	for key, value := range request.Environment.Variables {
		variables[key] = value
	}
	variables["GH_CONFIG_DIR"] = configDir
	// Clear inherited credentials; the private config file is the sole token channel.
	variables["GH_TOKEN"] = ""
	variables["GITHUB_TOKEN"] = ""
	variables["GH_ENTERPRISE_TOKEN"] = ""
	variables["GITHUB_ENTERPRISE_TOKEN"] = ""
	request.Environment.Variables = variables
	hostsPath := filepath.Join(configDir, "hosts.yml")
	if request.workerGitHub.Token == "" {
		if err := os.Remove(hostsPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove worker github credentials: %w", err)
		}
		return nil
	}
	// JSON is valid YAML and quotes credentials and host names without interpolation.
	hosts := map[string]map[string]string{request.workerGitHub.cliHost(): {
		"oauth_token":  request.workerGitHub.Token,
		"user":         request.workerGitHub.Principal.Login,
		"git_protocol": "https",
	}}
	data, err := json.Marshal(hosts)
	if err != nil {
		return fmt.Errorf("encode worker github credentials: %w", err)
	}
	if err := os.WriteFile(hostsPath, data, 0o600); err != nil {
		return fmt.Errorf("write worker github credentials: %w", err)
	}
	return nil
}

func (p workerGitHubPolicy) cliHost() string {
	endpoint, err := url.Parse(p.GraphQLURL)
	if err != nil || endpoint.Host == "" || endpoint.Host == "api.github.com" {
		return "github.com"
	}
	return endpoint.Host
}

// Verify the file handoff without a network request or token-bearing diagnostics.
// API validity is already checked by the worker credential policy.
func (p workerGitHubPolicy) verifyCLIAuthentication(ctx context.Context, environment procgroup.Environment) error {
	if p.Token == "" {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, workerGitHubProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, "gh", "auth", "token", "--hostname", p.cliHost()) // #nosec G204 -- fixed executable/subcommand; configured host is a separate flag value, never shell code.
	procgroup.SetEnvironment(cmd, environment)
	output, err := commandshell.CommandOutput(probeCtx, cmd, false)
	if err != nil || strings.TrimSpace(string(output)) != p.Token {
		return p.monitorError("credential_handoff", errors.New("instance worker.github_token resolved but worker gh cannot read the selected credential from GH_CONFIG_DIR"))
	}
	return nil
}

func (r *Runner) agentPreflightError(preflightErr, cleanupErr error) error {
	if cleanupErr == nil {
		return preflightErr
	}
	// Cleanup failures belong to the instance. Keep the preceding error in
	// logs only: joining it or embedding its message can classify the cleanup
	// failure as issue configuration in the orchestrator.
	if preflightErr != nil {
		r.logger.Warn("agent preflight failed before scratch cleanup", "error", preflightErr, "cleanup_error", cleanupErr)
	}
	return cleanupErr
}

func prepareAgentProcessRequest(ctx context.Context, process AgentProcessRequest, policy workerGitHubPolicy) (AgentProcessRequest, func() error, error) {
	tempDir, err := workspace.PrepareWorkerScratch(ctx, process.Workspace)
	var owner workspace.ValidationProcessOwner
	if workspace.AttemptWorkspaceFromContext(ctx).Key() == "" {
		owner = workspace.ValidationProcessOwnerFromContext(ctx)
	}
	var reservation workspace.ValidationProcess
	cleanup := func() error {
		cleanupCtx := context.WithoutCancel(ctx)
		var cleanupErr error
		if reservation != nil {
			_, cleanupErr = workspace.ReapWorkerArtifactPathProcesses(cleanupCtx, process.Workspace, tempDir, procgroup.DefaultTerminationGrace)
		}
		if cleanupErr == nil {
			cleanupErr = workspace.CleanupWorkerScratch(cleanupCtx, process.Workspace, tempDir)
		}
		var finishErr error
		if reservation != nil {
			finishErr = reservation.Finished(cleanupCtx, gate.CommandResult{ExitCode: 0}, cleanupErr)
		}
		if err := errors.Join(cleanupErr, finishErr); err != nil {
			return fmt.Errorf("cleanup agent preflight scratch: %w", err)
		}
		return nil
	}
	if workspace.IsMissingWorkspaceError(err) && toolcache.ManagedBuildFromContext(ctx) == "" {
		owner = nil
		tempDir, err = os.MkdirTemp("", "detent-agent-preflight-")
		cleanup = func() error {
			if err := os.RemoveAll(tempDir); err != nil {
				return fmt.Errorf("cleanup agent preflight temp directory: %w", err)
			}
			return nil
		}
	}
	if err != nil {
		return AgentProcessRequest{}, nil, fmt.Errorf("prepare agent preflight scratch: %w", err)
	}
	if owner != nil {
		reservation, err = owner(ctx, workspace.Info{Path: process.Workspace}, workspace.Issue{}, tempDir)
		if err == nil {
			if reserver, ok := reservation.(interface{ reserveScratch(context.Context) error }); ok {
				err = reserver.reserveScratch(ctx)
			}
		}
		if err != nil {
			return AgentProcessRequest{}, nil, errors.Join(fmt.Errorf("reserve agent preflight scratch: %w", err), cleanup())
		}
	}
	turn := AgentTurnRequest{
		TempDir:      tempDir,
		Environment:  process.Environment,
		workerGitHub: policy,
	}
	if err := configureWorkerGitHubEnvironment(&turn); err != nil {
		return AgentProcessRequest{}, nil, errors.Join(fmt.Errorf("prepare agent preflight github environment: %w", err), cleanup())
	}
	if err := policy.verifyCLIAuthentication(ctx, turn.Environment); err != nil {
		return AgentProcessRequest{}, nil, errors.Join(err, cleanup())
	}
	process.TempDir = tempDir
	process.Environment = turn.Environment
	return process, cleanup, nil
}

func startWorkerGitHubGovernor(ctx context.Context, policy workerGitHubPolicy, onUpdate AgentUpdateHandler) (context.Context, func() error, error) {
	if !policy.Enabled {
		return ctx, func() error { return nil }, nil
	}
	classified, err := policy.classifyCredential(ctx)
	if err != nil {
		return ctx, func() error { return nil }, err
	}
	policy = classified
	budget, err := policy.probe(ctx)
	if err != nil {
		policy.logProbeFailure("launch_probe", err)
	} else {
		if err := policy.observe(budget, onUpdate); err != nil {
			policy.logProbeFailure("launch_observation", err)
		}
		if err := policy.reserveError(budget); err != nil {
			return ctx, func() error { return nil }, err
		}
	}

	governedCtx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	pollInterval := policy.PollInterval
	if pollInterval <= 0 {
		pollInterval = time.Minute
	}
	poll := policy.Poll
	stopPoll := func() {}
	if poll == nil {
		ticker := time.NewTicker(pollInterval)
		poll = ticker.C
		stopPoll = ticker.Stop
	}
	go func() {
		defer close(done)
		defer stopPoll()
		for {
			select {
			case <-governedCtx.Done():
				return
			case <-poll:
				budget, probeErr := policy.probe(governedCtx)
				if probeErr != nil {
					if governedCtx.Err() == nil {
						policy.logProbeFailure("periodic_probe", probeErr)
					}
					continue
				}
				if observeErr := policy.observe(budget, onUpdate); observeErr != nil {
					policy.logProbeFailure("periodic_observation", observeErr)
				}
				if reserveErr := policy.reserveError(budget); reserveErr != nil {
					cancel(reserveErr)
					return
				}
			}
		}
	}()

	stop := func() error {
		cause := context.Cause(governedCtx)
		cancel(context.Canceled)
		<-done
		if errors.Is(cause, ErrWorkerGitHubRESTReserved) {
			return cause
		}
		return nil
	}
	return governedCtx, stop, nil
}

func (p workerGitHubPolicy) logProbeFailure(operation string, err error) {
	if p.Logger == nil {
		return
	}
	p.Logger.Warn("worker github REST budget observation unavailable",
		"scope", "instance",
		"project_id", p.ProjectID,
		"credential_identity", p.CredentialIdentity,
		"operation", operation,
		"error", err,
	)
}

func (p workerGitHubPolicy) classifyCredential(ctx context.Context) (workerGitHubPolicy, error) {
	if !p.Enabled {
		p.CredentialMode = workerGitHubCredentialDisabled
		return p, nil
	}
	if p.CredentialMode == "" {
		p.CredentialMode = workerGitHubCredentialUnclassified
	}
	if p.PrincipalID <= 0 || strings.TrimSpace(p.Principal.Login) == "" {
		principalID, principal, err := p.authenticatedPrincipal(ctx, p.Token)
		if err != nil {
			if ctx.Err() != nil {
				return workerGitHubPolicy{}, ctx.Err()
			}
			return workerGitHubPolicy{}, p.monitorError("credential_classification_worker", err)
		}
		p.PrincipalID = principalID
		p.Principal = principal
	}
	if p.CredentialMode == workerGitHubCredentialUnclassified && strings.TrimSpace(p.OrchestratorToken) == "" {
		p.CredentialMode = workerGitHubCredentialDistinct
	}
	if p.CredentialMode == workerGitHubCredentialUnclassified {
		orchestratorID, _, err := p.authenticatedPrincipal(ctx, p.OrchestratorToken)
		if err != nil {
			if ctx.Err() != nil {
				return workerGitHubPolicy{}, ctx.Err()
			}
			return workerGitHubPolicy{}, p.monitorError("credential_classification_orchestrator", err)
		}
		if p.PrincipalID == orchestratorID {
			p.CredentialMode = workerGitHubCredentialShared
		} else {
			p.CredentialMode = workerGitHubCredentialDistinct
		}
	}
	return p.validateSharedCredential()
}

func (p workerGitHubPolicy) validateSharedCredential() (workerGitHubPolicy, error) {
	if p.CredentialMode != workerGitHubCredentialShared {
		return p, nil
	}
	if p.MinRemaining <= p.OrchestratorFloor {
		return workerGitHubPolicy{}, fmt.Errorf("%w: worker reserve=%d orchestrator floor=%d", ErrWorkerGitHubSharedReserve, p.MinRemaining, p.OrchestratorFloor)
	}
	if !p.classificationLogged {
		if p.Logger == nil {
			p.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
		}
		p.Logger.Warn(
			"worker github credential uses shared REST budget",
			"credential_mode", p.CredentialMode,
			"project_id", p.ProjectID,
			"issue_identifier", p.IssueIdentifier,
			"credential_identity", p.CredentialIdentity,
			"usage_attribution", "indeterminate",
			"worker_reserve", p.MinRemaining,
			"orchestrator_dispatch_floor", p.OrchestratorFloor,
		)
		p.classificationLogged = true
	}
	return p, nil
}

func (p workerGitHubPolicy) authenticatedPrincipal(ctx context.Context, token string) (int64, connector.IssueActor, error) {
	client, err := githubconnector.NewClient(githubconnector.ClientConfig{
		Endpoint:    p.GraphQLURL,
		Project:     "worker",
		TokenSource: githubconnector.StaticTokenSource(token),
		HTTPClient:  p.HTTPClient,
		Logger:      p.Logger,
	})
	if err != nil {
		return 0, connector.IssueActor{}, err
	}
	var payload struct {
		Viewer struct {
			DatabaseID int64  `json:"databaseId"`
			Login      string `json:"login"`
			TypeName   string `json:"__typename"`
		} `json:"viewer"`
	}
	for {
		// Bound each HTTP probe, not the credential's shared cooldown wait.
		probeCtx, cancel := p.probeContext(ctx)
		err = client.GraphQLWithType(probeCtx, "audit", "query WorkerCredentialIdentity { viewer { databaseId login __typename } rateLimit { limit used remaining cost resetAt } }", nil, &payload)
		cancel()
		if !errors.Is(err, githubconnector.ErrRateLimited) {
			break
		}
		var statusErr *githubconnector.StatusError
		delay := time.Minute
		if errors.As(err, &statusErr) && statusErr.RetryAfter > 0 {
			delay = statusErr.RetryAfter
		}
		if err := sleepWorkerGitHubTokenResolution(ctx, delay); err != nil {
			return 0, connector.IssueActor{}, err
		}
	}
	if err != nil {
		return 0, connector.IssueActor{}, err
	}
	if payload.Viewer.DatabaseID <= 0 || strings.TrimSpace(payload.Viewer.Login) == "" {
		return 0, connector.IssueActor{}, errors.New("github authenticated user graphql probe omitted the principal identity")
	}
	return payload.Viewer.DatabaseID, connector.IssueActor{
		Login: strings.TrimSpace(payload.Viewer.Login),
		Kind:  strings.TrimSpace(payload.Viewer.TypeName),
	}, nil
}

func (p workerGitHubPolicy) probe(ctx context.Context) (workerGitHubBudget, error) {
	ctx, cancel := p.probeContext(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.RateLimitURL, nil)
	if err != nil {
		return workerGitHubBudget{}, err
	}
	req.Header.Set("Authorization", "Bearer "+p.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	req.Header.Set("User-Agent", "detent-worker-github-governor")
	resp, err := p.HTTPClient.Do(req)
	if err != nil {
		return workerGitHubBudget{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, workerGitHubRateLimitBodyMaxBytes))
	if err != nil {
		return workerGitHubBudget{}, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return workerGitHubBudget{}, fmt.Errorf("github rate limit probe returned HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Resources struct {
			Core struct {
				Limit     int64 `json:"limit"`
				Used      int64 `json:"used"`
				Remaining int64 `json:"remaining"`
				Reset     int64 `json:"reset"`
			} `json:"core"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return workerGitHubBudget{}, fmt.Errorf("decode github rate limit probe: %w", err)
	}
	if payload.Resources.Core.Limit <= 0 {
		return workerGitHubBudget{}, errors.New("github rate limit probe omitted the core budget")
	}
	return workerGitHubBudget{
		Limit:      payload.Resources.Core.Limit,
		Used:       payload.Resources.Core.Used,
		Remaining:  payload.Resources.Core.Remaining,
		ResetAt:    time.Unix(payload.Resources.Core.Reset, 0).UTC(),
		ObservedAt: time.Now().UTC(),
	}, nil
}

func (p workerGitHubPolicy) probeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if p.ProbeContext != nil {
		return p.ProbeContext(ctx)
	}
	return withWorkerGitHubProbeTimeout(ctx)
}

func (p workerGitHubPolicy) observe(budget workerGitHubBudget, onUpdate AgentUpdateHandler) error {
	consumer := telemetry.RESTConsumerWorker
	usageAttribution := "worker"
	if p.CredentialMode == workerGitHubCredentialShared {
		consumer = telemetry.RESTConsumerSharedPool
		usageAttribution = "indeterminate"
	}
	p.Logger.Info(
		"github rest budget summary",
		"consumer", consumer,
		"project_id", p.ProjectID,
		"issue_identifier", p.IssueIdentifier,
		"credential_identity", p.CredentialIdentity,
		"remaining", budget.Remaining,
		"used", budget.Used,
		"limit", budget.Limit,
		"reserve", p.MinRemaining,
		"usage_attribution", usageAttribution,
		"reset_at", budget.ResetAt,
	)
	if onUpdate == nil {
		return nil
	}
	return onUpdate(AgentUpdate{
		Type:       AgentUpdateRateLimits,
		RateLimits: &telemetry.RateLimits{GitHubRESTBudgets: []telemetry.RESTBudget{p.restBudget(budget)}},
	})
}

func (p workerGitHubPolicy) restBudget(budget workerGitHubBudget) telemetry.RESTBudget {
	resetAt := budget.ResetAt
	observedAt := budget.ObservedAt
	endpointFamily := "worker credential"
	if p.CredentialMode == workerGitHubCredentialShared {
		endpointFamily = "shared credential pool"
	}
	return telemetry.RESTBudget{
		Consumer:            p.budgetConsumer(),
		CredentialIdentity:  p.CredentialIdentity,
		EndpointFamily:      endpointFamily,
		Resource:            "core",
		Remaining:           budget.Remaining,
		Used:                budget.Used,
		Limit:               budget.Limit,
		MinRemainingReserve: p.MinRemaining,
		ResetAt:             &resetAt,
		ObservedAt:          &observedAt,
	}
}

func (p workerGitHubPolicy) reserveError(budget workerGitHubBudget) error {
	if p.MinRemaining <= 0 || budget.Remaining > p.MinRemaining {
		return nil
	}
	p.Logger.Warn(
		"worker github rest budget reached reserved headroom",
		"consumer", p.budgetConsumer(),
		"project_id", p.ProjectID,
		"issue_identifier", p.IssueIdentifier,
		"credential_identity", p.CredentialIdentity,
		"remaining", budget.Remaining,
		"worker_reserved_headroom", p.MinRemaining,
		"orchestrator_dispatch_floor", p.OrchestratorFloor,
		"limit", budget.Limit,
		"reset_at", budget.ResetAt,
	)
	return fmt.Errorf(
		"%w: consumer=%s credential_identity=%s remaining=%s reserve=%s reset_at=%s",
		ErrWorkerGitHubRESTReserved,
		p.budgetConsumer(),
		p.CredentialIdentity,
		strconv.FormatInt(budget.Remaining, 10),
		strconv.FormatInt(p.MinRemaining, 10),
		budget.ResetAt.Format(time.RFC3339),
	)
}

func (p workerGitHubPolicy) budgetConsumer() string {
	if p.CredentialMode == workerGitHubCredentialShared {
		return telemetry.RESTConsumerSharedPool
	}
	return telemetry.RESTConsumerWorker
}

func (p workerGitHubPolicy) monitorError(operation string, err error) error {
	return &WorkerGitHubBudgetMonitorError{
		CredentialIdentity: strings.TrimSpace(p.CredentialIdentity),
		Consumer:           p.budgetConsumer(),
		Operation:          strings.TrimSpace(operation),
		Err:                err,
	}
}
