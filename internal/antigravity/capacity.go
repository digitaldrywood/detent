package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

type usageOutput struct {
	Status  string `json:"status"`
	Command struct {
		Name string `json:"name"`
		Data struct {
			Groups []usageGroup `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

type usageGroup struct {
	Name    string        `json:"name"`
	Buckets []usageBucket `json:"buckets"`
}

type usageBucket struct {
	ID                string   `json:"id"`
	Window            string   `json:"window"`
	RemainingFraction *float64 `json:"remaining_fraction"`
	Disabled          bool     `json:"disabled"`
	ResetTime         string   `json:"reset_time"`
}

func (b *AgentBackend) CapacityAccount() string {
	if b == nil {
		return ""
	}
	if home := strings.TrimSpace(b.options.Home); home != "" {
		return home
	}
	if id := strings.TrimSpace(b.options.BackendID); id != "" {
		return id
	}
	return BackendKind
}

func (b *AgentBackend) BillingBasis(ctx context.Context, process runner.AgentProcessRequest) (string, error) {
	if _, err := b.readUsage(ctx, process); err != nil {
		return "unknown", err
	}
	return "subscription", nil
}

func (b *AgentBackend) ReadCapacity(ctx context.Context) (runner.CapacityObservation, error) {
	parsed, err := b.readUsage(ctx, runner.AgentProcessRequest{})
	if err != nil {
		return runner.CapacityObservation{}, err
	}
	now := time.Now().UTC()
	if b.options.Now != nil {
		now = b.options.Now().UTC()
	}
	group, ok := selectGeminiUsageGroup(parsed.Command.Data.Groups)
	if !ok {
		return runner.CapacityObservation{
			Billing: "subscription",
			Status:  runner.CapacityStatus{Available: true, Detail: "Provider usage is diagnostic only"},
		}, nil
	}
	var fiveHour, weekly *telemetry.RateLimitBucket
	exhausted := false
	for _, bucket := range group.Buckets {
		if bucket.Disabled || bucket.RemainingFraction == nil {
			continue
		}
		remaining := *bucket.RemainingFraction
		if math.IsNaN(remaining) || math.IsInf(remaining, 0) {
			continue
		}
		kind := antigravityWindowKind(bucket)
		if kind == "" {
			continue
		}
		bucketStatus := telemetry.RateLimitStatusAvailable
		if remaining <= 0 {
			exhausted = true
			bucketStatus = telemetry.RateLimitStatusExhausted
		}
		percent := antigravityPercentUsed(remaining)
		observed := now
		entry := &telemetry.RateLimitBucket{
			WindowKind:  kind,
			PercentUsed: &percent,
			Status:      bucketStatus,
			ObservedAt:  &observed,
		}
		if resetAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(bucket.ResetTime)); err == nil && resetAt.After(now) {
			resetUTC := resetAt.UTC()
			entry.ResetAt = &resetUTC
		}
		switch kind {
		case "five_hour":
			fiveHour = entry
		case "weekly":
			weekly = entry
		}
	}
	var limits *telemetry.RateLimits
	if fiveHour != nil || weekly != nil {
		limits = &telemetry.RateLimits{
			Primary:   fiveHour,
			Secondary: weekly,
		}
	}
	status := runner.CapacityStatus{Available: !exhausted, Exhausted: exhausted, Detail: "Provider usage is diagnostic only"}
	return runner.CapacityObservation{
		Billing:    "subscription",
		Status:     status,
		RateLimits: limits,
	}, nil
}

func (b *AgentBackend) readUsage(ctx context.Context, process runner.AgentProcessRequest) (usageOutput, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := b.options.CommandFactory(ctx, []string{"usage", "--json"})
	if cmd == nil {
		return usageOutput{}, errors.New("antigravity usage command factory returned nil")
	}
	cmd.Dir = process.Workspace
	procgroup.SetEnvironment(cmd, process.Environment)
	if b.options.Home != "" {
		procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: map[string]string{"HOME": b.options.Home}})
	}
	procgroup.SetTempDir(cmd, process.TempDir)
	procgroup.Configure(ctx, cmd)
	var output bytes.Buffer
	cmd.Stdout = &limitedBuffer{buf: &output, limit: 64 * 1024}
	if err := commandshell.RunCommand(ctx, cmd); err != nil {
		return usageOutput{}, errors.New("antigravity usage observation unavailable")
	}
	var parsed usageOutput
	if err := json.Unmarshal(output.Bytes(), &parsed); err != nil {
		return usageOutput{}, errors.New("antigravity usage observation invalid")
	}
	if !strings.EqualFold(strings.TrimSpace(parsed.Status), "SUCCESS") || len(parsed.Command.Data.Groups) == 0 {
		return usageOutput{}, errors.New("antigravity usage observation unsuccessful")
	}
	return parsed, nil
}

type limitedBuffer struct {
	buf   *bytes.Buffer
	limit int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	remaining := l.limit - l.buf.Len()
	if remaining > 0 {
		if len(p) > remaining {
			l.buf.Write(p[:remaining])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}

func selectGeminiUsageGroup(groups []usageGroup) (usageGroup, bool) {
	for _, group := range groups {
		if strings.EqualFold(strings.TrimSpace(group.Name), "Gemini Models") {
			return group, true
		}
	}
	for _, group := range groups {
		for _, bucket := range group.Buckets {
			if bucket.ID == "gemini-5h" || bucket.ID == "gemini-weekly" {
				return group, true
			}
		}
	}
	return usageGroup{}, false
}

func antigravityWindowKind(bucket usageBucket) string {
	switch strings.ToLower(strings.TrimSpace(bucket.ID)) {
	case "gemini-5h":
		return "five_hour"
	case "gemini-weekly":
		return "weekly"
	}
	switch strings.ToLower(strings.TrimSpace(bucket.Window)) {
	case "5h":
		return "five_hour"
	case "weekly":
		return "weekly"
	default:
		return ""
	}
}

func antigravityPercentUsed(remainingFraction float64) float64 {
	if math.IsNaN(remainingFraction) || math.IsInf(remainingFraction, 0) {
		return 0
	}
	percent := math.Round((1 - remainingFraction) * 100)
	if percent < 0 {
		return 0
	}
	if percent > 100 {
		return 100
	}
	return percent
}
