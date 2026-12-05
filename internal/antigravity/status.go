package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

var _ runner.AgentBillingProvider = (*AgentBackend)(nil)
var _ runner.AgentStatusProvider = (*AgentBackend)(nil)

func (b *AgentBackend) BillingBasis(ctx context.Context, process runner.AgentProcessRequest) (string, error) {
	status, err := b.ProviderStatus(ctx, process)
	if err != nil {
		return "unknown", err
	}
	return status.Billing, nil
}

func (b *AgentBackend) ProviderStatus(ctx context.Context, process runner.AgentProcessRequest) (runner.AgentProviderStatus, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := b.options.CommandFactory(ctx, []string{"usage", "--json"})
	if cmd == nil {
		return runner.AgentProviderStatus{Billing: "unknown"}, errors.New("antigravity command factory returned nil")
	}
	cmd.Dir = process.Workspace
	procgroup.SetEnvironment(cmd, process.Environment)
	if b.options.Home != "" {
		procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: map[string]string{"HOME": b.options.Home}})
	}
	procgroup.SetTempDir(cmd, process.TempDir)
	procgroup.Configure(ctx, cmd)
	stdout := &tailBuffer{}
	stderr := &tailBuffer{}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := commandshell.RunCommand(ctx, cmd); err != nil {
		combined := strings.ToLower(stdout.String() + " " + stderr.String())
		if strings.Contains(combined, "not logged in") || strings.Contains(combined, "unauthenticated") || strings.Contains(combined, "login required") || strings.Contains(combined, "sign in") {
			return runner.AgentProviderStatus{
				Billing:         "unknown",
				AccountIdentity: providercapacity.AccountIdentityUnauthenticated,
			}, nil
		}
		return runner.AgentProviderStatus{Billing: "unknown"}, errors.New("antigravity usage observation unavailable")
	}
	status, err := parseAntigravityUsage(stdout.String(), b.options.Provider, time.Now().UTC())
	if err != nil {
		return runner.AgentProviderStatus{Billing: "unknown"}, err
	}
	if status.AccountIdentity == "" {
		status.AccountIdentity = readAntigravityGoogleAccount(b.resolveHome(process))
	}
	return status, nil
}

func (b *AgentBackend) resolveHome(process runner.AgentProcessRequest) string {
	if b.options.Home != "" {
		return b.options.Home
	}
	if home := strings.TrimSpace(process.Environment.Variables["HOME"]); home != "" {
		return home
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return home
}

type antigravityUsagePayload struct {
	Status  string `json:"status"`
	Account string `json:"account"`
	Email   string `json:"email"`
	Command *struct {
		Data *struct {
			Account string `json:"account"`
			Email   string `json:"email"`
			Groups  []struct {
				Name    string `json:"name"`
				Buckets []struct {
					ID                string   `json:"id"`
					Window            string   `json:"window"`
					RemainingFraction *float64 `json:"remaining_fraction"`
					ResetTime         string   `json:"reset_time"`
				} `json:"buckets"`
			} `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

func parseAntigravityUsage(raw, provider string, observedAt time.Time) (runner.AgentProviderStatus, error) {
	var payload antigravityUsagePayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return runner.AgentProviderStatus{Billing: "unknown"}, errors.New("antigravity usage observation invalid")
	}
	status := runner.AgentProviderStatus{Billing: "unknown"}
	for _, candidate := range []string{payload.Email, payload.Account} {
		if identity := providercapacity.SanitizeAccountIdentity(candidate); identity != "" {
			status.AccountIdentity = identity
			break
		}
	}
	if payload.Command == nil || payload.Command.Data == nil {
		return status, nil
	}
	if status.AccountIdentity == "" {
		for _, candidate := range []string{payload.Command.Data.Email, payload.Command.Data.Account} {
			if identity := providercapacity.SanitizeAccountIdentity(candidate); identity != "" {
				status.AccountIdentity = identity
				break
			}
		}
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	var primary, secondary *telemetry.RateLimitBucket
	primaryMatchedProvider, secondaryMatchedProvider := false, false
	for _, group := range payload.Command.Data.Groups {
		groupName := strings.ToLower(strings.TrimSpace(group.Name))
		matchesProvider := provider != "" && (strings.Contains(groupName, provider) || (provider == "google" && strings.Contains(groupName, "gemini")))
		for _, b := range group.Buckets {
			kind := normalizeAntigravityWindowKind(b.Window, b.ID)
			if kind == "" {
				continue
			}
			bucket := &telemetry.RateLimitBucket{
				WindowKind: kind,
				ObservedAt: &observedAt,
			}
			if b.RemainingFraction != nil && !math.IsNaN(*b.RemainingFraction) && !math.IsInf(*b.RemainingFraction, 0) {
				percent := min(max((1-*b.RemainingFraction)*100, 0), 100)
				bucket.PercentUsed = &percent
				bucket.Limit = 100
				bucket.Used = min(max(int64(math.Round(percent)), 0), 100)
				bucket.Remaining = 100 - bucket.Used
			}
			if resetStr := strings.TrimSpace(b.ResetTime); resetStr != "" {
				if parsed, err := time.Parse(time.RFC3339Nano, resetStr); err == nil {
					utc := parsed.UTC()
					bucket.ResetAt = &utc
				}
			}
			if kind == "five_hour" {
				if shouldReplaceBucket(primary, primaryMatchedProvider, bucket, matchesProvider) {
					primary = bucket
					primaryMatchedProvider = matchesProvider
				}
			} else {
				if shouldReplaceBucket(secondary, secondaryMatchedProvider, bucket, matchesProvider) {
					secondary = bucket
					secondaryMatchedProvider = matchesProvider
				}
			}
		}
	}
	if primary != nil || secondary != nil {
		status.Billing = "subscription"
		status.RateLimits = &telemetry.RateLimits{
			LimitID:   "antigravity",
			LimitName: "Antigravity",
			Primary:   primary,
			Secondary: secondary,
		}
	}
	return status, nil
}

func normalizeAntigravityWindowKind(window, id string) string {
	switch strings.ToLower(strings.TrimSpace(window)) {
	case "5h", "five_hour", "5_hour":
		return "five_hour"
	case "weekly", "week", "7d", "seven_day":
		return "weekly"
	}
	lowerID := strings.ToLower(strings.TrimSpace(id))
	switch {
	case strings.Contains(lowerID, "5h"), strings.Contains(lowerID, "five_hour"):
		return "five_hour"
	case strings.Contains(lowerID, "weekly"), strings.Contains(lowerID, "7d"):
		return "weekly"
	default:
		return ""
	}
}

func shouldReplaceBucket(current *telemetry.RateLimitBucket, currentMatched bool, candidate *telemetry.RateLimitBucket, candidateMatched bool) bool {
	if current == nil {
		return true
	}
	if candidateMatched && !currentMatched {
		return true
	}
	if !candidateMatched && currentMatched {
		return false
	}
	if candidate.PercentUsed != nil && (current.PercentUsed == nil || *candidate.PercentUsed > *current.PercentUsed) {
		return true
	}
	return false
}

func readAntigravityGoogleAccount(home string) string {
	if home == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(home, ".gemini", "google_accounts.json"))
	if err != nil {
		return ""
	}
	var accounts struct {
		Active string `json:"active"`
	}
	if err := json.Unmarshal(data, &accounts); err != nil {
		return ""
	}
	return providercapacity.SanitizeAccountIdentity(accounts.Active)
}
