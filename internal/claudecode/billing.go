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
		commandText := strings.TrimSpace(b.options.Command)
		if commandText == "" {
			commandText = shellCommandFromArgs(cmd.Args)
		}
		effectiveEnv, homeOverridden := effectiveCommandEnv(cmd.Environ(), commandText)
		if strings.TrimSpace(process.Environment.Variables["HOME"]) != "" {
			homeOverridden = true
		}
		if token := resolveClaudeOAuthTokenWith(ctx, status.ConfigDirectory, b.options.ConfigDir, effectiveEnv, homeOverridden, b.options.KeychainLookup); token != "" {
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

func shellCommandFromArgs(args []string) string {
	if len(args) >= 3 && (args[1] == "-c" || args[1] == "-lc") {
		return args[2]
	}
	return ""
}

func effectiveCommandEnv(baseEnv []string, command string) ([]string, bool) {
	envMap := make(map[string]string, len(baseEnv))
	for _, entry := range baseEnv {
		if key, value, ok := strings.Cut(entry, "="); ok {
			envMap[key] = value
		}
	}
	command = strings.TrimSpace(command)
	if command == "" {
		return mapToEnvSlice(envMap), false
	}
	homeOverridden := false
	expand := func(raw string) string {
		return os.Expand(raw, func(name string) string {
			return envMap[name]
		})
	}
	for _, statement := range splitShellStatements(command) {
		tokens := tokenizeShellWords(statement)
		if len(tokens) == 0 {
			continue
		}
		if tokens[0] == "unset" {
			for _, name := range tokens[1:] {
				if strings.HasPrefix(name, "-") {
					continue
				}
				if name == "HOME" {
					homeOverridden = true
				}
				delete(envMap, name)
			}
			continue
		}
		idx := 0
		if tokens[0] == "export" {
			idx = 1
		}
		for idx < len(tokens) {
			if key, val, ok := splitEnvAssignment(tokens[idx]); ok {
				if key == "HOME" {
					homeOverridden = true
				}
				envMap[key] = expand(val)
				idx++
				continue
			}
			break
		}
		if idx < len(tokens) && (tokens[idx] == "env" || strings.HasSuffix(tokens[idx], "/env")) {
			idx++
			for idx < len(tokens) {
				tok := tokens[idx]
				switch {
				case tok == "-i" || tok == "-" || tok == "--ignore-environment":
					clear(envMap)
					homeOverridden = true
					idx++
				case tok == "-u" || tok == "--unset":
					if idx+1 < len(tokens) {
						if tokens[idx+1] == "HOME" {
							homeOverridden = true
						}
						delete(envMap, tokens[idx+1])
						idx += 2
					} else {
						idx++
					}
				case strings.HasPrefix(tok, "--unset="):
					name := strings.TrimPrefix(tok, "--unset=")
					if name == "HOME" {
						homeOverridden = true
					}
					delete(envMap, name)
					idx++
				default:
					if key, val, ok := splitEnvAssignment(tok); ok {
						if key == "HOME" {
							homeOverridden = true
						}
						envMap[key] = expand(val)
						idx++
						continue
					}
					idx = len(tokens)
				}
			}
		}
	}
	return mapToEnvSlice(envMap), homeOverridden
}

func mapToEnvSlice(envMap map[string]string) []string {
	out := make([]string, 0, len(envMap))
	for k, v := range envMap {
		out = append(out, k+"="+v)
	}
	return out
}

func splitEnvAssignment(token string) (string, string, bool) {
	key, val, ok := strings.Cut(token, "=")
	if !ok || key == "" {
		return "", "", false
	}
	for i, r := range key {
		if i == 0 && !(r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
			return "", "", false
		}
		if i > 0 && !(r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			return "", "", false
		}
	}
	return key, val, true
}

func splitShellStatements(command string) []string {
	var statements []string
	var cur strings.Builder
	var quote rune
	escaped := false
	runes := []rune(command)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if escaped {
			cur.WriteRune(r)
			escaped = false
			continue
		}
		if quote == '\'' {
			if r == '\'' {
				quote = 0
			}
			cur.WriteRune(r)
			continue
		}
		if r == '\\' {
			escaped = true
			cur.WriteRune(r)
			continue
		}
		if quote == '"' {
			if r == '"' {
				quote = 0
			}
			cur.WriteRune(r)
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			cur.WriteRune(r)
			continue
		}
		if r == ';' || r == '\n' {
			if s := strings.TrimSpace(cur.String()); s != "" {
				statements = append(statements, s)
			}
			cur.Reset()
			continue
		}
		if (r == '&' || r == '|') && i+1 < len(runes) && runes[i+1] == r {
			if s := strings.TrimSpace(cur.String()); s != "" {
				statements = append(statements, s)
			}
			cur.Reset()
			i++
			continue
		}
		cur.WriteRune(r)
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		statements = append(statements, s)
	}
	return statements
}

func tokenizeShellWords(statement string) []string {
	var words []string
	var cur strings.Builder
	var quote rune
	escaped := false
	inWord := false
	for _, r := range statement {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			inWord = true
			continue
		}
		if quote == '\'' {
			if r == '\'' {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
			inWord = true
			continue
		}
		if r == '\\' {
			escaped = true
			inWord = true
			continue
		}
		if quote == '"' {
			if r == '"' {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
			inWord = true
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			inWord = true
			continue
		}
		if r == ' ' || r == '\t' {
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
			continue
		}
		cur.WriteRune(r)
		inWord = true
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words
}

func resolveClaudeOAuthToken(ctx context.Context, statusConfigDir, optionConfigDir string, process runner.AgentProcessRequest, effectiveEnv []string) string {
	homeOverridden := strings.TrimSpace(process.Environment.Variables["HOME"]) != ""
	mergedEnv := effectiveEnv
	if len(process.Environment.Variables) > 0 {
		envMap := make(map[string]string, len(effectiveEnv)+len(process.Environment.Variables))
		for _, entry := range effectiveEnv {
			if k, v, ok := strings.Cut(entry, "="); ok {
				envMap[k] = v
			}
		}
		for k, v := range process.Environment.Variables {
			envMap[k] = v
		}
		mergedEnv = mapToEnvSlice(envMap)
	}
	return resolveClaudeOAuthTokenWith(ctx, statusConfigDir, optionConfigDir, mergedEnv, homeOverridden, nil)
}

func resolveClaudeOAuthTokenWith(ctx context.Context, statusConfigDir, optionConfigDir string, effectiveEnv []string, homeOverridden bool, keychainLookup func(context.Context, string) string) string {
	if token, ok := lookupEnvList(effectiveEnv, "CLAUDE_CODE_OAUTH_TOKEN"); ok {
		if trimmed := strings.TrimSpace(token); trimmed != "" {
			return trimmed
		}
	}
	dir := resolveClaudeConfigDir(statusConfigDir, optionConfigDir, effectiveEnv)
	if dir != "" {
		if token := readClaudeCredentialsFile(filepath.Join(dir, ".credentials.json")); token != "" {
			return token
		}
	}
	if !homeOverridden {
		lookup := keychainLookup
		if lookup == nil {
			lookup = readClaudeKeychainToken
		}
		if token := lookup(ctx, dir); token != "" {
			return token
		}
	}
	return ""
}

func resolveClaudeConfigDir(statusConfigDir, optionConfigDir string, effectiveEnv []string) string {
	lookupEnv := func(name string) (string, bool) {
		if effectiveEnv != nil {
			return lookupEnvList(effectiveEnv, name)
		}
		return os.LookupEnv(name)
	}
	resolveHome := func() string {
		if home, ok := lookupEnv("HOME"); ok && strings.TrimSpace(home) != "" {
			return strings.TrimSpace(home)
		}
		if effectiveEnv != nil {
			return ""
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
	if envDir, ok := lookupEnv("CLAUDE_CONFIG_DIR"); ok {
		if dir := expandDir(envDir); dir != "" {
			return dir
		}
	}
	if dir := expandDir(optionConfigDir); dir != "" {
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
