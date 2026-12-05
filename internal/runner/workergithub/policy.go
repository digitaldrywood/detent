package workergithub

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
	rateLimitBodyMaxBytes            = 64 * 1024
	probeTimeout                     = 10 * time.Second
	TokenResolutionDefaultTimeout    = 15 * time.Second
	TokenResolutionDefaultAttempts   = 3
	TokenResolutionDefaultRetryDelay = 250 * time.Millisecond
)

var (
	ErrSharedReserve   = errors.New("worker github shared-budget reserve must be above the orchestrator dispatch floor")
	ErrRESTReserved    = errors.New("worker github REST budget reached reserved headroom")
	ErrBudgetMonitor   = errors.New("worker github REST budget monitor failed")
	ErrTokenResolution = errors.New("worker github token resolution unavailable")
	envNamePattern     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

type CredentialMode string

const (
	CredentialDisabled     CredentialMode = "isolated_disabled"
	CredentialUnclassified CredentialMode = "unclassified"
	CredentialShared       CredentialMode = "shared_budget"
	CredentialDistinct     CredentialMode = "distinct_principal"
)

type HTTPClient interface {
	Do(*http.Request) (*http.Response, error)
}

type ProbeContextFactory func(context.Context) (context.Context, context.CancelFunc)

type TokenResolver func(context.Context) (string, error)

type TokenResolutionSleeper func(context.Context, time.Duration) error

type TokenResolutionOptions struct {
	Timeout      time.Duration
	MaxAttempts  int
	RetryBackoff time.Duration
	Sleep        TokenResolutionSleeper
}

type TokenResolutionError struct {
	Attempts int
	Timeout  time.Duration
	Err      error
}

func (e *TokenResolutionError) Error() string {
	if e == nil {
		return ErrTokenResolution.Error()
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

func (e *TokenResolutionError) Unwrap() []error {
	if e == nil || e.Err == nil {
		return []error{ErrTokenResolution}
	}
	return []error{ErrTokenResolution, e.Err}
}

func AsTokenResolutionError(err error) (*TokenResolutionError, bool) {
	var resolutionErr *TokenResolutionError
	if !errors.As(err, &resolutionErr) || resolutionErr == nil {
		return nil, false
	}
	return resolutionErr, true
}

type Provider struct {
	Logger    *slog.Logger
	LookupEnv func(string) string
	ProjectID string
	Workflow  func() config.Workflow
	LogEvent  func(level slog.Level, issue connector.Issue, event string, attrs ...any)
}

func (p Provider) Policy(ctx context.Context, cfg config.Config, issueIdentifier string) (Policy, error) {
	policy, err := NewPolicy(ctx, cfg, p.ProjectID, issueIdentifier, p.LookupEnv, nil, nil, p.Logger)
	if err != nil {
		return Policy{}, err
	}
	return policy.ClassifyCredential(ctx)
}

func (p Provider) LogPolicyError(issue connector.Issue, err error, attrs ...any) {
	if p.LogEvent == nil {
		return
	}
	attrs = append(attrs, "scope", "instance")
	resolutionErr, ok := AsTokenResolutionError(err)
	if !ok {
		p.LogEvent(slog.LevelDebug, issue, "worker_github_credential_refused", append(attrs, "error", err)...)
		return
	}
	attrs = append(attrs,
		"attempts", resolutionErr.Attempts,
		"timeout_ms", resolutionErr.Timeout.Milliseconds(),
		"error", err,
	)
	p.LogEvent(slog.LevelWarn, issue, "worker_github_token_resolution_unavailable", attrs...)
}

func (p Provider) ProbeRESTBudget(ctx context.Context, issue connector.Issue) (telemetry.RESTBudget, bool, error) {
	var cfg config.Config
	if p.Workflow != nil {
		cfg = p.Workflow().Config
	}
	policy, err := NewPolicy(ctx, cfg, p.ProjectID, issue.Identifier, p.LookupEnv, nil, nil, p.Logger)
	if err != nil {
		return telemetry.RESTBudget{}, true, err
	}
	if !policy.Enabled {
		return telemetry.RESTBudget{}, false, nil
	}
	if policy.CredentialMode == CredentialShared {
		policy, err = policy.validateSharedCredential()
	} else {
		policy, err = policy.ClassifyCredential(ctx)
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

func (p Provider) PreflightError(preflightErr, cleanupErr error) error {
	if cleanupErr == nil {
		return preflightErr
	}
	// Cleanup failures belong to the instance. Keep the preceding error in
	// logs only: joining it or embedding its message can classify the cleanup
	// failure as issue configuration in the orchestrator.
	if preflightErr != nil && p.Logger != nil {
		p.Logger.Warn("agent preflight failed before scratch cleanup", "error", preflightErr, "cleanup_error", cleanupErr)
	}
	return cleanupErr
}

type Policy struct {
	Enabled              bool
	CredentialMode       CredentialMode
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
	HTTPClient           HTTPClient
	ProbeContext         ProbeContextFactory
	Poll                 <-chan time.Time
	Logger               *slog.Logger
	ProjectID            string
	IssueIdentifier      string
	classificationLogged bool
}

type budgetSnapshot struct {
	Limit      int64
	Used       int64
	Remaining  int64
	ResetAt    time.Time
	ObservedAt time.Time
}

type BudgetMonitorError struct {
	CredentialIdentity string
	Consumer           string
	Operation          string
	Err                error
}

func (e *BudgetMonitorError) Error() string {
	if e == nil {
		return ErrBudgetMonitor.Error()
	}
	message := ErrBudgetMonitor.Error()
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

func (e *BudgetMonitorError) Unwrap() []error {
	if e == nil || e.Err == nil {
		return []error{ErrBudgetMonitor}
	}
	return []error{ErrBudgetMonitor, e.Err}
}

func AsBudgetMonitorError(err error) (*BudgetMonitorError, bool) {
	var monitorErr *BudgetMonitorError
	if !errors.As(err, &monitorErr) || monitorErr == nil {
		return nil, false
	}
	return monitorErr, true
}

func PolicyName(policy Policy) string {
	if policy.CredentialMode != "" {
		return string(policy.CredentialMode)
	}
	if policy.Enabled {
		return string(CredentialUnclassified)
	}
	return string(CredentialDisabled)
}

func MergeRateLimits(current *telemetry.RateLimits, incoming *telemetry.RateLimits) *telemetry.RateLimits {
	if incoming == nil {
		return current
	}
	if current == nil {
		cloned := *incoming
		cloned.GitHubRESTBudgets = mergeRESTBudgets(nil, incoming.GitHubRESTBudgets)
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
	merged.GitHubRESTBudgets = mergeRESTBudgets(current.GitHubRESTBudgets, incoming.GitHubRESTBudgets)
	if incoming.GraphQLCost != nil {
		merged.GraphQLCost = incoming.GraphQLCost
	}
	if incoming.RESTUsage != nil {
		merged.RESTUsage = incoming.RESTUsage
	}
	return &merged
}

func mergeRESTBudgets(current []telemetry.RESTBudget, incoming []telemetry.RESTBudget) []telemetry.RESTBudget {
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

func NewPolicy(ctx context.Context, cfg config.Config, projectID string, issueIdentifier string, lookupEnv func(string) string, resolveGHAuthToken TokenResolver, httpClient HTTPClient, logger *slog.Logger) (Policy, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if lookupEnv == nil {
		lookupEnv = os.Getenv
	}
	if resolveGHAuthToken == nil {
		resolveGHAuthToken = DefaultToken
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	rawWorkerToken := strings.TrimSpace(cfg.Worker.GitHubToken)
	if rawWorkerToken == "" {
		return Policy{
			CredentialMode:    CredentialDisabled,
			MinRemaining:      int64(cfg.Worker.GitHubRESTMinReserve),
			OrchestratorFloor: int64(cfg.Tracker.GitHubRESTMinReserve),
			PollInterval:      time.Duration(cfg.Worker.GitHubRESTPollIntervalMS) * time.Millisecond,
			HTTPClient:        httpClient,
			Logger:            logger,
			ProjectID:         strings.TrimSpace(projectID),
			IssueIdentifier:   strings.TrimSpace(issueIdentifier),
		}, nil
	}

	workerToken, err := ResolveSecret(ctx, rawWorkerToken, lookupEnv, resolveGHAuthToken, TokenResolutionOptions{
		Timeout: time.Duration(cfg.Worker.GitHubTokenResolutionTimeoutMS) * time.Millisecond,
	})
	if err != nil {
		return Policy{}, err
	}
	orchestratorCredential := ""
	if cfg.Tracker.Kind == config.TrackerGitHub {
		orchestratorCredential = cfg.Tracker.APIKey
	}
	orchestratorToken, err := ResolveSecretReference(strings.TrimSpace(orchestratorCredential), lookupEnv)
	if err != nil {
		return Policy{}, fmt.Errorf("resolve orchestrator github credential for worker isolation: %w", err)
	}
	rateLimitURL, graphQLURL, endpointIdentity, err := Endpoints(cfg)
	if err != nil {
		return Policy{}, err
	}
	sum := sha256.Sum256([]byte(endpointIdentity + "\x00" + workerToken))
	credentialMode := CredentialUnclassified
	if orchestratorToken != "" && workerToken == orchestratorToken {
		credentialMode = CredentialShared
	} else if orchestratorToken == "" {
		credentialMode = CredentialDistinct
	}
	return Policy{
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
		ProbeContext:       withProbeTimeout,
		Logger:             logger,
		ProjectID:          strings.TrimSpace(projectID),
		IssueIdentifier:    strings.TrimSpace(issueIdentifier),
	}, nil
}

func withProbeTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, probeTimeout)
}

func ResolveSecret(
	ctx context.Context,
	value string,
	lookupEnv func(string) string,
	resolveGHAuthToken TokenResolver,
	options TokenResolutionOptions,
) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	if config.IsGitHubTokenSentinel(value) {
		return ResolveToken(ctx, resolveGHAuthToken, options)
	}
	return ResolveSecretReference(value, lookupEnv)
}

func ResolveToken(
	ctx context.Context,
	resolve TokenResolver,
	options TokenResolutionOptions,
) (string, error) {
	if options.Timeout <= 0 {
		options.Timeout = TokenResolutionDefaultTimeout
	}
	if options.MaxAttempts <= 0 {
		options.MaxAttempts = TokenResolutionDefaultAttempts
	}
	if options.RetryBackoff <= 0 {
		options.RetryBackoff = TokenResolutionDefaultRetryDelay
	}
	if options.Sleep == nil {
		options.Sleep = sleepTokenResolution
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
	return "", &TokenResolutionError{
		Attempts: options.MaxAttempts,
		Timeout:  options.Timeout,
		Err:      lastErr,
	}
}

func sleepTokenResolution(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func ResolveSecretReference(value string, lookupEnv func(string) string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	name, referenced := strings.CutPrefix(value, "$")
	if !referenced || !envNamePattern.MatchString(name) {
		return value, nil
	}
	resolved := strings.TrimSpace(lookupEnv(name))
	if resolved == "" {
		return "", fmt.Errorf("worker github credential environment variable %s is empty", name)
	}
	return resolved, nil
}

func DefaultToken(ctx context.Context) (string, error) {
	path, err := exec.LookPath("gh")
	if err != nil {
		return "", errors.New("gh was not found on PATH")
	}
	cmd := exec.CommandContext(ctx, path, "auth", "token") // #nosec G204 -- gh path is PATH-resolved and arguments are fixed.
	cmd.Env = HostCLIEnviron()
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

var hostCLIVariables = []string{"GH_CONFIG_DIR", "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}

var hostCLI struct {
	mu       sync.Mutex
	captured bool
	values   map[string]*string
}

func CaptureHostCLIEnvironment() {
	hostCLI.mu.Lock()
	defer hostCLI.mu.Unlock()
	if hostCLI.captured {
		return
	}
	hostCLI.values = make(map[string]*string, len(hostCLIVariables))
	for _, name := range hostCLIVariables {
		if value, ok := os.LookupEnv(name); ok {
			hostCLI.values[name] = &value
		} else {
			hostCLI.values[name] = nil
		}
	}
	hostCLI.captured = true
}

func HostCLIEnviron() []string {
	hostCLI.mu.Lock()
	defer hostCLI.mu.Unlock()
	environ := os.Environ()
	if !hostCLI.captured {
		return environ
	}
	result := make([]string, 0, len(environ))
	for _, entry := range environ {
		name, _, _ := strings.Cut(entry, "=")
		if _, overridden := hostCLI.values[name]; !overridden {
			result = append(result, entry)
		}
	}
	for _, name := range hostCLIVariables {
		if value := hostCLI.values[name]; value != nil {
			result = append(result, name+"="+*value)
		}
	}
	return result
}

func Endpoints(cfg config.Config) (string, string, string, error) {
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

func ConfigureEnvironment(tempDir string, env *procgroup.Environment, policy Policy) error {
	if env == nil || strings.TrimSpace(tempDir) == "" {
		return nil
	}
	configDir := filepath.Join(tempDir, "github-cli")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return fmt.Errorf("create worker github config directory: %w", err)
	}
	variables := make(map[string]string, len(env.Variables)+5)
	for key, value := range env.Variables {
		variables[key] = value
	}
	variables["GH_CONFIG_DIR"] = configDir
	// Clear inherited credentials; the private config file is the sole token channel.
	variables["GH_TOKEN"] = ""
	variables["GITHUB_TOKEN"] = ""
	variables["GH_ENTERPRISE_TOKEN"] = ""
	variables["GITHUB_ENTERPRISE_TOKEN"] = ""
	env.Variables = variables
	hostsPath := filepath.Join(configDir, "hosts.yml")
	if policy.Token == "" {
		if err := os.Remove(hostsPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove worker github credentials: %w", err)
		}
		return nil
	}
	// JSON is valid YAML and quotes credentials and host names without interpolation.
	hosts := map[string]map[string]string{policy.cliHost(): {
		"oauth_token":  policy.Token,
		"user":         policy.Principal.Login,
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

func (p Policy) cliHost() string {
	endpoint, err := url.Parse(p.GraphQLURL)
	if err != nil || endpoint.Host == "" || endpoint.Host == "api.github.com" {
		return "github.com"
	}
	return endpoint.Host
}

// Verify the file handoff without a network request or token-bearing diagnostics.
// API validity is already checked by the worker credential policy.
func (p Policy) verifyCLIAuthentication(ctx context.Context, environment procgroup.Environment) error {
	if p.Token == "" {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, "gh", "auth", "token", "--hostname", p.cliHost()) // #nosec G204 -- fixed executable/subcommand; configured host is a separate flag value, never shell code.
	procgroup.SetEnvironment(cmd, environment)
	output, err := commandshell.CommandOutput(probeCtx, cmd, false)
	if err != nil || strings.TrimSpace(string(output)) != p.Token {
		return p.monitorError("credential_handoff", errors.New("instance worker.github_token resolved but worker gh cannot read the selected credential from GH_CONFIG_DIR"))
	}
	return nil
}

func PrepareProcessEnvironment(ctx context.Context, workspacePath string, env procgroup.Environment, policy Policy) (string, procgroup.Environment, func() error, error) {
	tempDir, err := workspace.PrepareWorkerScratch(ctx, workspacePath)
	var owner workspace.ValidationProcessOwner
	if workspace.AttemptWorkspaceFromContext(ctx).Key() == "" {
		owner = workspace.ValidationProcessOwnerFromContext(ctx)
	}
	var reservation workspace.ValidationProcess
	cleanup := func() error {
		cleanupCtx := context.WithoutCancel(ctx)
		var cleanupErr error
		if reservation != nil {
			_, cleanupErr = workspace.ReapWorkerArtifactPathProcesses(cleanupCtx, workspacePath, tempDir, procgroup.DefaultTerminationGrace)
		}
		if cleanupErr == nil {
			cleanupErr = workspace.CleanupWorkerScratch(cleanupCtx, workspacePath, tempDir)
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
		return "", procgroup.Environment{}, nil, fmt.Errorf("prepare agent preflight scratch: %w", err)
	}
	if owner != nil {
		reservation, err = owner(ctx, workspace.Info{Path: workspacePath}, workspace.Issue{}, tempDir)
		if err == nil {
			if reserver, ok := reservation.(interface{ ReserveScratch(context.Context) error }); ok {
				err = reserver.ReserveScratch(ctx)
			}
		}
		if err != nil {
			return "", procgroup.Environment{}, nil, errors.Join(fmt.Errorf("reserve agent preflight scratch: %w", err), cleanup())
		}
	}
	if err := ConfigureEnvironment(tempDir, &env, policy); err != nil {
		return "", procgroup.Environment{}, nil, errors.Join(fmt.Errorf("prepare agent preflight github environment: %w", err), cleanup())
	}
	if err := policy.verifyCLIAuthentication(ctx, env); err != nil {
		return "", procgroup.Environment{}, nil, errors.Join(err, cleanup())
	}
	return tempDir, env, cleanup, nil
}

func StartGovernor(ctx context.Context, policy Policy, onRateLimits func(*telemetry.RateLimits) error) (context.Context, func() error, error) {
	if !policy.Enabled {
		return ctx, func() error { return nil }, nil
	}
	classified, err := policy.ClassifyCredential(ctx)
	if err != nil {
		return ctx, func() error { return nil }, err
	}
	policy = classified
	budget, err := policy.probe(ctx)
	if err != nil {
		policy.logProbeFailure("launch_probe", err)
	} else {
		if err := policy.observe(budget, onRateLimits); err != nil {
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
				if observeErr := policy.observe(budget, onRateLimits); observeErr != nil {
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
		if errors.Is(cause, ErrRESTReserved) {
			return cause
		}
		return nil
	}
	return governedCtx, stop, nil
}

func (p Policy) logProbeFailure(operation string, err error) {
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

func (p Policy) ClassifyCredential(ctx context.Context) (Policy, error) {
	if !p.Enabled {
		p.CredentialMode = CredentialDisabled
		return p, nil
	}
	if p.CredentialMode == "" {
		p.CredentialMode = CredentialUnclassified
	}
	if p.PrincipalID <= 0 || strings.TrimSpace(p.Principal.Login) == "" {
		principalID, principal, err := p.authenticatedPrincipal(ctx, p.Token)
		if err != nil {
			if ctx.Err() != nil {
				return Policy{}, ctx.Err()
			}
			return Policy{}, p.monitorError("credential_classification_worker", err)
		}
		p.PrincipalID = principalID
		p.Principal = principal
	}
	if p.CredentialMode == CredentialUnclassified && strings.TrimSpace(p.OrchestratorToken) == "" {
		p.CredentialMode = CredentialDistinct
	}
	if p.CredentialMode == CredentialUnclassified {
		orchestratorID, _, err := p.authenticatedPrincipal(ctx, p.OrchestratorToken)
		if err != nil {
			if ctx.Err() != nil {
				return Policy{}, ctx.Err()
			}
			return Policy{}, p.monitorError("credential_classification_orchestrator", err)
		}
		if p.PrincipalID == orchestratorID {
			p.CredentialMode = CredentialShared
		} else {
			p.CredentialMode = CredentialDistinct
		}
	}
	return p.validateSharedCredential()
}

func (p Policy) validateSharedCredential() (Policy, error) {
	if p.CredentialMode != CredentialShared {
		return p, nil
	}
	if p.MinRemaining <= p.OrchestratorFloor {
		return Policy{}, fmt.Errorf("%w: worker reserve=%d orchestrator floor=%d", ErrSharedReserve, p.MinRemaining, p.OrchestratorFloor)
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

func (p Policy) authenticatedPrincipal(ctx context.Context, token string) (int64, connector.IssueActor, error) {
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
		if err := sleepTokenResolution(ctx, delay); err != nil {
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

func (p Policy) probe(ctx context.Context) (budgetSnapshot, error) {
	ctx, cancel := p.probeContext(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.RateLimitURL, nil)
	if err != nil {
		return budgetSnapshot{}, err
	}
	req.Header.Set("Authorization", "Bearer "+p.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	req.Header.Set("User-Agent", "detent-worker-github-governor")
	resp, err := p.HTTPClient.Do(req)
	if err != nil {
		return budgetSnapshot{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, rateLimitBodyMaxBytes))
	if err != nil {
		return budgetSnapshot{}, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return budgetSnapshot{}, fmt.Errorf("github rate limit probe returned HTTP %d", resp.StatusCode)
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
		return budgetSnapshot{}, fmt.Errorf("decode github rate limit probe: %w", err)
	}
	if payload.Resources.Core.Limit <= 0 {
		return budgetSnapshot{}, errors.New("github rate limit probe omitted the core budget")
	}
	return budgetSnapshot{
		Limit:      payload.Resources.Core.Limit,
		Used:       payload.Resources.Core.Used,
		Remaining:  payload.Resources.Core.Remaining,
		ResetAt:    time.Unix(payload.Resources.Core.Reset, 0).UTC(),
		ObservedAt: time.Now().UTC(),
	}, nil
}

func (p Policy) probeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if p.ProbeContext != nil {
		return p.ProbeContext(ctx)
	}
	return withProbeTimeout(ctx)
}

func (p Policy) observe(budget budgetSnapshot, onRateLimits func(*telemetry.RateLimits) error) error {
	consumer := telemetry.RESTConsumerWorker
	usageAttribution := "worker"
	if p.CredentialMode == CredentialShared {
		consumer = telemetry.RESTConsumerSharedPool
		usageAttribution = "indeterminate"
	}
	if p.Logger != nil {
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
	}
	if onRateLimits == nil {
		return nil
	}
	return onRateLimits(&telemetry.RateLimits{GitHubRESTBudgets: []telemetry.RESTBudget{p.restBudget(budget)}})
}

func (p Policy) restBudget(budget budgetSnapshot) telemetry.RESTBudget {
	resetAt := budget.ResetAt
	observedAt := budget.ObservedAt
	endpointFamily := "worker credential"
	if p.CredentialMode == CredentialShared {
		endpointFamily = "shared credential pool"
	}
	return telemetry.RESTBudget{
		Consumer:            p.BudgetConsumer(),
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

func (p Policy) reserveError(budget budgetSnapshot) error {
	if p.MinRemaining <= 0 || budget.Remaining > p.MinRemaining {
		return nil
	}
	if p.Logger != nil {
		p.Logger.Warn(
			"worker github rest budget reached reserved headroom",
			"consumer", p.BudgetConsumer(),
			"project_id", p.ProjectID,
			"issue_identifier", p.IssueIdentifier,
			"credential_identity", p.CredentialIdentity,
			"remaining", budget.Remaining,
			"worker_reserved_headroom", p.MinRemaining,
			"orchestrator_dispatch_floor", p.OrchestratorFloor,
			"limit", budget.Limit,
			"reset_at", budget.ResetAt,
		)
	}
	return fmt.Errorf(
		"%w: consumer=%s credential_identity=%s remaining=%s reserve=%s reset_at=%s",
		ErrRESTReserved,
		p.BudgetConsumer(),
		p.CredentialIdentity,
		strconv.FormatInt(budget.Remaining, 10),
		strconv.FormatInt(p.MinRemaining, 10),
		budget.ResetAt.Format(time.RFC3339),
	)
}

func (p Policy) BudgetConsumer() string {
	if p.CredentialMode == CredentialShared {
		return telemetry.RESTConsumerSharedPool
	}
	return telemetry.RESTConsumerWorker
}

func (p Policy) monitorError(operation string, err error) error {
	return &BudgetMonitorError{
		CredentialIdentity: strings.TrimSpace(p.CredentialIdentity),
		Consumer:           p.BudgetConsumer(),
		Operation:          strings.TrimSpace(operation),
		Err:                err,
	}
}
