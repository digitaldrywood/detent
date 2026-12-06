package claudecode

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

const (
	defaultClaudeUsageEndpoint = "https://api.anthropic.com/api/oauth/usage"
	claudeOAuthBetaHeader      = "oauth-2025-04-20"
	claudeUsageUserAgent       = "claude-code/2.1.0"
	maxClaudeUsageResponseSize = 256 * 1024
)

func (b *AgentBackend) BillingBasis(ctx context.Context, process runner.AgentProcessRequest) (string, error) {
	status, err := b.ProviderStatus(ctx, process)
	if err != nil {
		return "unknown", err
	}
	return status.Billing, nil
}

func (b *AgentBackend) ProviderStatus(ctx context.Context, process runner.AgentProcessRequest) (runner.AgentProviderStatus, error) {
	ctx, cancel := context.WithTimeout(contextOrBackground(ctx), 10*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	if b.options.CommandFactoryWithArgs != nil {
		cmd = b.options.CommandFactoryWithArgs(ctx, []string{"auth", "status"})
	} else {
		cmd = b.options.CommandFactory(ctx)
		if cmd != nil {
			cmd.Args = append(cmd.Args, "auth", "status")
		}
	}
	if cmd == nil {
		return runner.AgentProviderStatus{Billing: "unknown"}, ErrNilCommand
	}
	cmd.Dir = process.Workspace
	procgroup.SetEnvironment(cmd, process.Environment)
	procgroup.SetTempDir(cmd, process.TempDir)
	procgroup.Configure(ctx, cmd)
	output := newTailBuffer(16 * 1024)
	cmd.Stdout = output
	if err := commandshell.RunCommand(ctx, cmd); err != nil {
		return runner.AgentProviderStatus{Billing: "unknown"}, errors.New("claude authentication observation unavailable")
	}
	var status struct {
		LoggedIn        *bool  `json:"loggedIn"`
		AuthMethod      string `json:"authMethod"`
		APIKeySource    string `json:"apiKeySource"`
		Email           string `json:"email"`
		OrgName         string `json:"orgName"`
		ConfigDirectory string `json:"configDirectory"`
	}
	if err := json.Unmarshal([]byte(output.String()), &status); err != nil {
		return runner.AgentProviderStatus{Billing: "unknown"}, errors.New("claude authentication observation invalid")
	}
	if status.LoggedIn == nil {
		return runner.AgentProviderStatus{Billing: "unknown"}, nil
	}
	if !*status.LoggedIn {
		return runner.AgentProviderStatus{
			Billing:         "unknown",
			AccountIdentity: providercapacity.AccountIdentityUnauthenticated,
		}, nil
	}
	identity := providercapacity.SanitizeAccountIdentity(status.Email)
	if identity == "" {
		identity = providercapacity.SanitizeAccountIdentity(status.OrgName)
	}
	billing := claudeBilling(claudeEvent{APIKeySource: status.APIKeySource, AuthSource: status.AuthMethod})
	result := runner.AgentProviderStatus{
		Billing:         billing,
		AccountIdentity: identity,
	}
	if billing == "subscription" {
		if token := resolveClaudeOAuthToken(ctx, status.ConfigDirectory, b.options.ConfigDir, process, cmd.Environ()); token != "" {
			if limits := b.fetchOAuthUsage(ctx, token); limits != nil {
				result.RateLimits = limits
			}
		}
	}
	return result, nil
}

type claudeCredentialsFile struct {
	ClaudeAIOAuth *struct {
		AccessToken string `json:"accessToken"`
	} `json:"claudeAiOauth"`
}

var (
	claudeConfigDirAssignmentPattern = regexp.MustCompile(`(?:^|[[:space:];])CLAUDE_CONFIG_DIR=(?:"([^"]*)"|'([^']*)'|([^[:space:];|&]+))`)
	claudeHomeAssignmentPattern      = regexp.MustCompile(`(?:^|[[:space:];])HOME=(?:"([^"]*)"|'([^']*)'|([^[:space:];|&]+))`)
)

func ConfigDirFromCommand(command string) string {
	if dir := envAssignmentFromCommand(claudeConfigDirAssignmentPattern, command); dir != "" {
		return dir
	}
	if home := envAssignmentFromCommand(claudeHomeAssignmentPattern, command); home != "" {
		return filepath.Join(home, ".claude")
	}
	return ""
}

func envAssignmentFromCommand(pattern *regexp.Regexp, command string) string {
	match := pattern.FindStringSubmatch(command)
	if len(match) == 0 {
		return ""
	}
	for _, value := range match[1:] {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func lookupEnvList(env []string, name string) (string, bool) {
	prefix := name + "="
	for i := len(env) - 1; i >= 0; i-- {
		if value, ok := strings.CutPrefix(env[i], prefix); ok {
			return value, true
		}
	}
	return "", false
}

func lookupEffectiveEnv(process runner.AgentProcessRequest, effectiveEnv []string, name string) (string, bool) {
	if value, ok := process.Environment.Variables[name]; ok {
		return value, true
	}
	if len(effectiveEnv) > 0 {
		return lookupEnvList(effectiveEnv, name)
	}
	return os.LookupEnv(name)
}

func resolveClaudeOAuthToken(ctx context.Context, statusConfigDir, optionConfigDir string, process runner.AgentProcessRequest, effectiveEnv []string) string {
	if token, ok := lookupEffectiveEnv(process, effectiveEnv, "CLAUDE_CODE_OAUTH_TOKEN"); ok {
		if trimmed := strings.TrimSpace(token); trimmed != "" {
			return trimmed
		}
	}
	dir := resolveClaudeConfigDir(statusConfigDir, optionConfigDir, process, effectiveEnv)
	if dir != "" {
		if token := readClaudeCredentialsFile(filepath.Join(dir, ".credentials.json")); token != "" {
			return token
		}
	}
	if strings.TrimSpace(process.Environment.Variables["HOME"]) == "" {
		if token := readClaudeKeychainToken(ctx, dir); token != "" {
			return token
		}
	}
	return ""
}

func resolveClaudeConfigDir(statusConfigDir, optionConfigDir string, process runner.AgentProcessRequest, effectiveEnv []string) string {
	lookupEnv := func(name string) (string, bool) {
		return lookupEffectiveEnv(process, effectiveEnv, name)
	}
	resolveHome := func() string {
		if home, ok := lookupEnv("HOME"); ok && strings.TrimSpace(home) != "" {
			return strings.TrimSpace(home)
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(home)
	}
	expandDir := func(raw string) string {
		expanded := strings.TrimSpace(os.Expand(strings.TrimSpace(raw), func(name string) string {
			value, _ := lookupEnv(name)
			return value
		}))
		if expanded == "" {
			return ""
		}
		if expanded == "~" || strings.HasPrefix(expanded, "~/") {
			home := resolveHome()
			if home == "" {
				return ""
			}
			expanded = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(expanded, "~"), "/"))
		}
		return filepath.Clean(expanded)
	}
	if dir := expandDir(statusConfigDir); dir != "" {
		return dir
	}
	if dir := expandDir(process.Environment.Variables["CLAUDE_CONFIG_DIR"]); dir != "" {
		return dir
	}
	if dir := expandDir(optionConfigDir); dir != "" {
		return dir
	}
	if home := strings.TrimSpace(process.Environment.Variables["HOME"]); home != "" {
		return filepath.Join(filepath.Clean(home), ".claude")
	}
	if dir := expandDir(os.Getenv("CLAUDE_CONFIG_DIR")); dir != "" {
		return dir
	}
	home := resolveHome()
	if home == "" {
		return ""
	}
	return filepath.Join(filepath.Clean(home), ".claude")
}

func readClaudeCredentialsFile(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return parseClaudeCredentialsToken(data)
}

func parseClaudeCredentialsToken(raw []byte) string {
	var creds claudeCredentialsFile
	if err := json.Unmarshal(raw, &creds); err != nil || creds.ClaudeAIOAuth == nil {
		return ""
	}
	return strings.TrimSpace(creds.ClaudeAIOAuth.AccessToken)
}

func (b *AgentBackend) fetchOAuthUsage(ctx context.Context, token string) *telemetry.RateLimits {
	endpoint := strings.TrimSpace(b.options.UsageEndpoint)
	if endpoint == "" {
		endpoint = defaultClaudeUsageEndpoint
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", claudeOAuthBetaHeader)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", claudeUsageUserAgent)

	client := b.options.HTTPClient
	if client == nil {
		transport := &http.Transport{DisableKeepAlives: true}
		if base, ok := http.DefaultTransport.(*http.Transport); ok {
			transport = base.Clone()
			transport.DisableKeepAlives = true
		}
		client = &http.Client{Transport: transport}
		defer transport.CloseIdleConnections()
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxClaudeUsageResponseSize))
	if err != nil {
		return nil
	}
	return parseClaudeOAuthUsage(body, time.Now().UTC())
}

type claudeOAuthUsageWindow struct {
	Utilization *float64 `json:"utilization"`
	ResetsAt    string   `json:"resets_at"`
}

type claudeOAuthUsagePayload struct {
	FiveHour       *claudeOAuthUsageWindow `json:"five_hour"`
	SevenDay       *claudeOAuthUsageWindow `json:"seven_day"`
	SevenDaySonnet *claudeOAuthUsageWindow `json:"seven_day_sonnet"`
	SevenDayOpus   *claudeOAuthUsageWindow `json:"seven_day_opus"`
}

func parseClaudeOAuthUsage(raw []byte, observedAt time.Time) *telemetry.RateLimits {
	var payload claudeOAuthUsagePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil
	}
	primary := buildClaudeOAuthBucket("five_hour", payload.FiveHour, observedAt)
	secondary := buildClaudeOAuthBucket("seven_day", payload.SevenDay, observedAt)
	if secondary == nil {
		secondary = buildClaudeOAuthBucket("seven_day_sonnet", payload.SevenDaySonnet, observedAt)
	}
	if secondary == nil {
		secondary = buildClaudeOAuthBucket("seven_day_opus", payload.SevenDayOpus, observedAt)
	}
	if primary == nil && secondary == nil {
		return nil
	}
	return &telemetry.RateLimits{
		LimitID:   "claude",
		LimitName: "Claude",
		Primary:   primary,
		Secondary: secondary,
	}
}

func buildClaudeOAuthBucket(kind string, window *claudeOAuthUsageWindow, observedAt time.Time) *telemetry.RateLimitBucket {
	if window == nil || window.Utilization == nil {
		return nil
	}
	if math.IsNaN(*window.Utilization) || math.IsInf(*window.Utilization, 0) {
		return nil
	}
	percent := min(max(*window.Utilization, 0), 100)
	used := min(max(int64(math.Round(percent)), 0), 100)
	bucket := &telemetry.RateLimitBucket{
		WindowKind:  kind,
		PercentUsed: &percent,
		Limit:       100,
		Used:        used,
		Remaining:   100 - used,
		ObservedAt:  &observedAt,
	}
	if resetStr := strings.TrimSpace(window.ResetsAt); resetStr != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, resetStr); err == nil {
			utc := parsed.UTC()
			bucket.ResetAt = &utc
		}
	}
	return bucket
}
