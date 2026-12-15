package claudecode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

const (
	defaultClaudeUsageURL       = "https://api.anthropic.com/api/oauth/usage"
	claudeOAuthBetaHeader       = "oauth-2025-04-20"
	claudeKeychainServicePrefix = "Claude Code-credentials"
	maxUsageResponseBytes       = 64 * 1024
)

type oauthCredentialsFile struct {
	ClaudeAIOAuth *oauthTokenRecord `json:"claudeAiOauth"`
}

type oauthTokenRecord struct {
	AccessToken string `json:"accessToken"`
	ExpiresAt   int64  `json:"expiresAt"`
}

type oauthUsageResponse struct {
	FiveHour *oauthUsageBucket `json:"five_hour"`
	SevenDay *oauthUsageBucket `json:"seven_day"`
}

type oauthUsageBucket struct {
	Utilization *float64 `json:"utilization"`
	ResetsAt    string   `json:"resets_at"`
}

func (b *AgentBackend) CapacityAccount() string {
	if b == nil {
		return ""
	}
	if b.options.ConfigDir != "" {
		return b.options.ConfigDir
	}
	if account := strings.TrimSpace(b.options.CapacityAccount); account != "" {
		if !b.options.IgnoreAmbientConfigDir {
			if dir := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); dir != "" {
				return dir + "\x00" + account
			}
		}
		return account
	}
	if !b.options.IgnoreAmbientConfigDir {
		if dir := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); dir != "" {
			return dir
		}
	}
	if b.options.HomeDir != "" {
		return filepath.Join(b.options.HomeDir, ".claude")
	}
	return "default"
}

func (b *AgentBackend) ReadCapacity(ctx context.Context) (runner.CapacityObservation, error) {
	if b == nil {
		return runner.CapacityObservation{}, errors.New("claude backend is nil")
	}
	ctx = contextOrBackground(ctx)
	now := time.Now().UTC()
	if b.options.Now != nil {
		now = b.options.Now().UTC()
	}

	info, infoErr := b.AccountInfo(ctx, runner.AgentProcessRequest{})
	if infoErr != nil && (errors.Is(infoErr, exec.ErrNotFound) || errors.Is(infoErr, os.ErrNotExist) || errors.Is(infoErr, os.ErrPermission) || errors.Is(infoErr, context.Canceled) || errors.Is(infoErr, context.DeadlineExceeded)) {
		return runner.CapacityObservation{}, infoErr
	}
	obs := runner.CapacityObservation{
		Billing:       info.Billing,
		AccountLabel:  info.AccountLabel,
		AccountState:  info.AccountState,
		AccountKnown:  info.AccountKnown,
		Authenticated: info.Authenticated,
		Status:        runner.CapacityStatus{Available: true, Detail: "Provider usage is diagnostic only"},
	}
	if infoErr != nil {
		obs.AccountLabel = ""
		obs.AccountState = "unknown"
		obs.AccountKnown = false
		obs.Authenticated = false
	} else if info.Billing == "api_key" || info.AccountState == "signed_out" || (info.AccountKnown && !info.Authenticated) || (info.AccountState == "unknown" && !info.Authenticated) {
		return obs, nil
	}

	if b.options.UnknownCredentialSource {
		return obs, runner.ErrCapacityReadUnsupported
	}

	configDir, customDir, disabled := b.resolveClaudeConfigDirState(ctx)
	if disabled {
		if infoErr == nil {
			return obs, nil
		}
		return runner.CapacityObservation{}, errors.New("claude oauth credentials unavailable")
	}

	token, tokenErr := b.readOAuthAccessTokenFromDir(ctx, configDir, customDir, now)
	if tokenErr != nil {
		if infoErr == nil {
			return obs, tokenErr
		}
		return runner.CapacityObservation{}, tokenErr
	}
	if token == "" {
		err := errors.New("claude oauth credentials unavailable")
		if infoErr == nil {
			return obs, err
		}
		return runner.CapacityObservation{}, err
	}

	usage, usageErr := b.fetchOAuthUsage(ctx, token)
	if usageErr != nil {
		if infoErr == nil {
			return obs, usageErr
		}
		return runner.CapacityObservation{}, usageErr
	}

	fiveHour, exhausted5h := buildClaudeUsageBucket("five_hour", usage.FiveHour, now)
	weekly, exhaustedWk := buildClaudeUsageBucket("weekly", usage.SevenDay, now)
	if fiveHour != nil || weekly != nil {
		obs.RateLimits = &telemetry.RateLimits{
			LimitID:   "claude",
			LimitName: "Claude",
			Primary:   fiveHour,
			Secondary: weekly,
		}
	}
	if exhausted5h || exhaustedWk {
		obs.Status.Available = false
	}
	if obs.Billing == "" || obs.Billing == "unknown" {
		obs.Billing = "subscription"
	}
	return obs, nil
}

func (b *AgentBackend) resolveClaudeConfigDirState(ctx context.Context) (string, bool, bool) {
	configDir := b.options.ConfigDir
	homeDir := b.options.HomeDir
	disableDefault := b.options.DisableDefaultConfigDir
	ignoreAmbient := b.options.IgnoreAmbientConfigDir
	if b.options.ResolveProfile != nil {
		profile := b.options.ResolveProfile(ctx)
		configDir = profile.ConfigDir
		homeDir = profile.HomeDir
		disableDefault = profile.DisableDefaultConfigDir
		ignoreAmbient = profile.IgnoreAmbientConfigDir
	}
	if configDir != "" {
		return configDir, true, false
	}
	if disableDefault {
		return "", false, true
	}
	if !ignoreAmbient {
		if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
			return dir, true, false
		}
	}
	home := homeDir
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil || home == "" {
			return "", false, false
		}
	}
	return filepath.Join(home, ".claude"), false, false
}

func claudeKeychainServiceName(configDir string, customDir bool) string {
	if !customDir {
		return claudeKeychainServicePrefix
	}
	sum := sha256.Sum256([]byte(configDir))
	return claudeKeychainServicePrefix + "-" + hex.EncodeToString(sum[:])[:8]
}

func readRegularCredentialsFile(path string) ([]byte, error) {
	file, err := openRegularCredentialsFile(path)
	if err != nil {
		return nil, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(file, maxUsageResponseBytes))
	closeErr := file.Close()
	if readErr != nil {
		return nil, errors.Join(readErr, closeErr)
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return raw, nil
}

func (b *AgentBackend) readOAuthAccessTokenFromDir(ctx context.Context, configDir string, customDir bool, now time.Time) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var fileErr error
	if configDir == "" {
		return "", errors.New("claude oauth credentials unavailable")
	}
	raw, err := readRegularCredentialsFile(filepath.Join(configDir, ".credentials.json"))
	if err == nil {
		if token, ok := parseClaudeOAuthToken(raw, now); ok {
			return token, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		fileErr = err
	}

	readKeychain := b.options.ReadKeychain
	if readKeychain == nil && runtime.GOOS == "darwin" {
		readKeychain = readMacOSKeychainCredentials
	}
	if readKeychain != nil {
		service := claudeKeychainServiceName(configDir, customDir)
		raw, err := readKeychain(ctx, service)
		if err == nil {
			if token, ok := parseClaudeOAuthToken(raw, now); ok {
				return token, nil
			}
		} else {
			return "", fmt.Errorf("read claude oauth credentials: %w", err)
		}
	}

	if fileErr != nil {
		return "", fmt.Errorf("read claude oauth credentials: %w", fileErr)
	}
	return "", errors.New("claude oauth credentials unavailable")
}

func parseClaudeOAuthToken(raw []byte, now time.Time) (string, bool) {
	var creds oauthCredentialsFile
	if err := json.Unmarshal(raw, &creds); err != nil || creds.ClaudeAIOAuth == nil {
		return "", false
	}
	token := strings.TrimSpace(creds.ClaudeAIOAuth.AccessToken)
	if token == "" {
		return "", false
	}
	if creds.ClaudeAIOAuth.ExpiresAt > 0 && now.UnixMilli() >= creds.ClaudeAIOAuth.ExpiresAt {
		return "", false
	}
	return token, true
}

func readMacOSKeychainCredentials(ctx context.Context, service string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(contextOrBackground(ctx), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "security", "find-generic-password")
	cmd.Args = append(cmd.Args, "-s", service, "-w")
	procgroup.Configure(ctx, cmd)
	output := newTailBuffer(maxUsageResponseBytes)
	cmd.Stdout = output
	if err := commandshell.RunCommand(ctx, cmd); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("claude keychain credentials unavailable: %w", ctxErr)
		}
		return nil, errors.New("claude keychain credentials unavailable")
	}
	return []byte(strings.TrimSpace(output.String())), nil
}

func (b *AgentBackend) fetchOAuthUsage(ctx context.Context, token string) (oauthUsageResponse, error) {
	ctx, cancel := context.WithTimeout(contextOrBackground(ctx), 5*time.Second)
	defer cancel()
	usageURL := strings.TrimSpace(b.options.UsageURL)
	if usageURL == "" {
		usageURL = defaultClaudeUsageURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, usageURL, nil)
	if err != nil {
		return oauthUsageResponse{}, fmt.Errorf("build claude usage request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", claudeOAuthBetaHeader)
	req.Header.Set("Content-Type", "application/json")

	client := b.options.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return oauthUsageResponse{}, fmt.Errorf("fetch claude usage: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return oauthUsageResponse{}, fmt.Errorf("fetch claude usage: unexpected status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUsageResponseBytes))
	if err != nil {
		return oauthUsageResponse{}, fmt.Errorf("read claude usage response: %w", err)
	}
	var parsed oauthUsageResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return oauthUsageResponse{}, fmt.Errorf("decode claude usage response: %w", err)
	}
	return parsed, nil
}

func buildClaudeUsageBucket(kind string, raw *oauthUsageBucket, now time.Time) (*telemetry.RateLimitBucket, bool) {
	if raw == nil || raw.Utilization == nil {
		return nil, false
	}
	util := *raw.Utilization
	if math.IsNaN(util) || math.IsInf(util, 0) {
		return nil, false
	}
	percent := min(max(util, 0), 100)
	observed := now.UTC()
	used := int64(math.Round(percent))
	bucket := &telemetry.RateLimitBucket{
		WindowKind:  kind,
		Limit:       100,
		Used:        used,
		Remaining:   100 - used,
		PercentUsed: &percent,
		ObservedAt:  &observed,
	}
	exhausted := percent >= 100
	if exhausted {
		bucket.Status = telemetry.RateLimitStatusExhausted
	}
	if resetText := strings.TrimSpace(raw.ResetsAt); resetText != "" {
		parsed, err := time.Parse(time.RFC3339Nano, resetText)
		if err != nil {
			parsed, err = time.Parse(time.RFC3339, resetText)
		}
		if err == nil && parsed.After(observed) {
			resetAt := parsed.UTC()
			bucket.ResetAt = &resetAt
		}
	}
	return bucket, exhausted
}

func normalizeClaudeWindowKind(kind string) string {
	if strings.EqualFold(strings.TrimSpace(kind), "seven_day") {
		return "weekly"
	}
	return strings.TrimSpace(kind)
}
