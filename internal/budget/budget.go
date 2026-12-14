package budget

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/store"
)

type ReasonCode string

const (
	ReasonPerDayMaxUSD   ReasonCode = "per_day_max_usd"
	ReasonPerIssueMaxUSD ReasonCode = "per_issue_max_usd"
)

var ErrMissingSpendStore = errors.New("budget spend store is required")

type Config struct {
	ProjectID       string
	BillingMode     string
	Enabled         bool
	PerDayMaxUSD    float64
	PerIssueMaxUSD  float64
	RefusalCooldown time.Duration
	PricingPath     string
	Overrides       OverrideStore
}

type SpendStore interface {
	ProjectDailyTokenSpend(context.Context, string, time.Time) (store.TokenSpend, error)
	IssueTokenSpend(context.Context, store.IssueIdentity) (store.TokenSpend, error)
}

type Checker struct {
	cfg     Config
	spend   SpendStore
	pricing PricingTable
}

type DispatchRequest struct {
	IssueID    string
	Identifier string
	IssueURL   string
	Model      string
	Now        time.Time
	Estimate   TokenEstimate
	Pricing    PricingTable
}

type TokenEstimate struct {
	InputTokens       int64
	CachedInputTokens int64
	OutputTokens      int64
	TotalTokens       int64
	Sessions          int64
}

type EstimateSource string

const (
	EstimateSourceDefault    EstimateSource = "default"
	EstimateSourceHistorical EstimateSource = "historical"
)

type Decision struct {
	Allowed    bool
	Refusal    *Refusal
	Projection *Projection
}

type Projection struct {
	Estimate TokenEstimate
	CostUSD  float64
}

func (p Projection) EstimateSource() EstimateSource {
	if p.Estimate.Sessions > 0 {
		return EstimateSourceHistorical
	}
	return EstimateSourceDefault
}

type DailyStatus struct {
	Active          bool
	CurrentSpendUSD float64
	MaxUSD          float64
}

type IssueStatus struct {
	Active          bool
	CurrentSpendUSD float64
	MaxUSD          float64
}

type Refusal struct {
	Code              ReasonCode
	Message           string
	IssueID           string
	Identifier        string
	IssueURL          string
	Model             string
	CurrentSpendUSD   float64
	ProjectedCostUSD  float64
	ProjectedSpendUSD float64
	MaxUSD            *float64
	ResetAt           *time.Time
	RefusedAt         time.Time
	CooldownUntil     time.Time
	Cooldown          time.Duration
}

type TrackedRefusal struct {
	Refusal Refusal
	DueAt   time.Time
}

type RefusalTracker struct {
	mu      sync.Mutex
	entries map[string]TrackedRefusal
}

var defaultTokenEstimate = TokenEstimate{
	InputTokens:  150_000,
	OutputTokens: 20_000,
	TotalTokens:  170_000,
}

func NewChecker(cfg Config, spend SpendStore, pricing PricingTable) *Checker {
	if pricing == nil {
		pricing = DefaultPricingTable()
	}

	return &Checker{
		cfg:     cfg,
		spend:   spend,
		pricing: pricing,
	}
}

func NewCheckerFromConfig(cfg Config, spend SpendStore) (*Checker, error) {
	pricing, err := PricingForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return NewChecker(cfg, spend, pricing), nil
}

func (c *Checker) EnforcedConfig() Config {
	return c.cfg
}

func (c *Checker) CheckDispatch(ctx context.Context, req DispatchRequest) (Decision, error) {
	if !c.usdEnforcementEnabled() {
		return Decision{Allowed: true}, nil
	}

	pricing := req.Pricing
	if pricing == nil {
		pricing = c.pricing
	}

	model := normalizeModel(req.Model)
	modelPricing, ok := pricing.Lookup(model)
	if !ok {
		return Decision{Allowed: true}, nil
	}

	now := req.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	effective, err := EffectiveConfig(ctx, c.cfg, now)
	if err != nil {
		return Decision{}, err
	}

	estimate := req.Estimate.normalized()
	projectedCost := tokenCostUSD(estimate, modelPricing)
	projection := &Projection{Estimate: estimate, CostUSD: projectedCost}
	if capActive(effective.PerDayMaxUSD) {
		if missingSpendStore(c.spend) {
			return Decision{}, ErrMissingSpendStore
		}
		dailySpend, err := c.spend.ProjectDailyTokenSpend(ctx, c.cfg.ProjectID, now)
		if err != nil {
			return Decision{}, fmt.Errorf("daily token spend: %w", err)
		}
		currentSpend := SpendUSD(dailySpend, pricing)
		if currentSpend+projectedCost > effective.PerDayMaxUSD {
			return Decision{
				Refusal:    c.refusal(ReasonPerDayMaxUSD, req, now, currentSpend, projectedCost, effective.PerDayMaxUSD, nextDailyReset(now)),
				Projection: projection,
			}, nil
		}
	}

	if capActive(effective.PerIssueMaxUSD) {
		currentSpend := 0.0
		identity := store.IssueIdentity{
			ProjectID:  c.cfg.ProjectID,
			IssueID:    req.IssueID,
			Identifier: req.Identifier,
			IssueURL:   req.IssueURL,
		}
		if issueIdentityPresent(identity) {
			if missingSpendStore(c.spend) {
				return Decision{}, ErrMissingSpendStore
			}
			issueSpend, err := c.spend.IssueTokenSpend(ctx, identity)
			if err != nil {
				return Decision{}, fmt.Errorf("issue token spend: %w", err)
			}
			currentSpend = SpendUSD(issueSpend, pricing)
		}
		if currentSpend+projectedCost > effective.PerIssueMaxUSD {
			return Decision{
				Refusal:    c.refusal(ReasonPerIssueMaxUSD, req, now, currentSpend, projectedCost, effective.PerIssueMaxUSD, nil),
				Projection: projection,
			}, nil
		}
	}

	return Decision{Allowed: true, Projection: projection}, nil
}

func (c *Checker) DailyStatus(ctx context.Context, now time.Time) (DailyStatus, error) {
	if !c.usdEnforcementEnabled() || !capActive(c.cfg.PerDayMaxUSD) {
		return DailyStatus{}, nil
	}
	if missingSpendStore(c.spend) {
		return DailyStatus{}, ErrMissingSpendStore
	}

	now = now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	dailySpend, err := c.spend.ProjectDailyTokenSpend(ctx, c.cfg.ProjectID, now)
	if err != nil {
		return DailyStatus{}, fmt.Errorf("daily token spend: %w", err)
	}

	return DailyStatus{
		Active:          true,
		CurrentSpendUSD: SpendUSD(dailySpend, c.pricing),
		MaxUSD:          c.cfg.PerDayMaxUSD,
	}, nil
}

func (c *Checker) IssueStatus(ctx context.Context, identity store.IssueIdentity) (IssueStatus, error) {
	if !c.usdEnforcementEnabled() || !capActive(c.cfg.PerIssueMaxUSD) {
		return IssueStatus{}, nil
	}
	if !issueIdentityPresent(identity) {
		return IssueStatus{Active: true, MaxUSD: c.cfg.PerIssueMaxUSD}, nil
	}
	if missingSpendStore(c.spend) {
		return IssueStatus{}, ErrMissingSpendStore
	}
	if strings.TrimSpace(identity.ProjectID) == "" {
		identity.ProjectID = c.cfg.ProjectID
	}

	issueSpend, err := c.spend.IssueTokenSpend(ctx, identity)
	if err != nil {
		return IssueStatus{}, fmt.Errorf("issue token spend: %w", err)
	}
	return IssueStatus{
		Active:          true,
		CurrentSpendUSD: SpendUSD(issueSpend, c.pricing),
		MaxUSD:          c.cfg.PerIssueMaxUSD,
	}, nil
}

func (c *Checker) usdEnforcementEnabled() bool {
	return c.cfg.Enabled && strings.ToLower(strings.TrimSpace(c.cfg.BillingMode)) != "subscription"
}

func SpendUSD(spend store.TokenSpend, pricing PricingTable) float64 {
	total := 0.0
	for _, row := range spend.ByModel {
		modelPricing, ok := pricing.Lookup(row.Model)
		cachedInputTokens := row.CachedInputTokens
		if row.Model == store.OverflowTokenModel {
			modelPricing, ok = pricing.upperBound()
			cachedInputTokens = 0
		}
		if !ok {
			continue
		}
		total += tokenCostUSD(TokenEstimate{
			InputTokens:       row.InputTokens,
			CachedInputTokens: cachedInputTokens,
			OutputTokens:      row.OutputTokens,
			TotalTokens:       row.TotalTokens,
			Sessions:          row.Sessions,
		}, modelPricing)
	}
	return total
}

func FormatUSD(value float64) string {
	return fmt.Sprintf("$%.2f", value)
}

func formatOptionalUSD(value *float64) string {
	if value == nil {
		return "n/a"
	}
	return FormatUSD(*value)
}

func NewRefusalTracker() *RefusalTracker {
	return &RefusalTracker{
		entries: map[string]TrackedRefusal{},
	}
}

func (t *RefusalTracker) Record(refusal Refusal) (TrackedRefusal, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.entries == nil {
		t.entries = map[string]TrackedRefusal{}
	}

	key := refusalKey(refusal.IssueID, refusal.Identifier, refusal.IssueURL)
	now := refusal.RefusedAt.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
		refusal.RefusedAt = now
	}

	if tracked, ok := t.entries[key]; ok && tracked.DueAt.After(now) {
		return tracked, false
	}

	tracked := TrackedRefusal{
		Refusal: refusal,
		DueAt:   refusal.dueAt(),
	}
	t.entries[key] = tracked
	return tracked, true
}

func (t *RefusalTracker) CooldownActive(key string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.entries == nil {
		return false
	}

	tracked, ok := t.entries[strings.TrimSpace(key)]
	return ok && tracked.DueAt.After(now.UTC())
}

func (r Refusal) Comment() string {
	max := formatOptionalUSD(r.MaxUSD)
	projectedCost := FormatUSD(r.ProjectedCostUSD)
	currentSpend := FormatUSD(r.CurrentSpendUSD)
	projectedSpend := FormatUSD(r.ProjectedSpendUSD)
	model := r.Model
	if strings.TrimSpace(model) == "" {
		model = "unknown"
	}
	dueAt := r.dueAt().Format(time.RFC3339)

	switch r.Code {
	case ReasonPerDayMaxUSD:
		resetAt := "n/a"
		if r.ResetAt != nil {
			resetAt = r.ResetAt.UTC().Format(time.RFC3339)
		}
		return strings.TrimSpace(fmt.Sprintf(`
Detent refused to dispatch this issue because the projected dispatch would exceed the daily notional USD budget.

Current daily notional USD: %s
Projected dispatch notional USD: %s
Projected daily notional USD: %s / %s
Model: %s
Daily budget resets at: %s
This issue will be reconsidered after: %s
`, currentSpend, projectedCost, projectedSpend, max, model, resetAt, dueAt))
	case ReasonPerIssueMaxUSD:
		return strings.TrimSpace(fmt.Sprintf(`
Detent refused to dispatch this issue because the preflight estimate would exceed the per-issue notional USD budget backstop.

Current issue notional USD: %s
Projected dispatch notional USD: %s
Projected issue notional USD: %s / %s
Model: %s
This is an estimate-based admission check, not a mid-session spend ceiling. Actual session cost can exceed both the estimate and the configured backstop.
The per-issue budget has no automatic reset, and refusal_cooldown_seconds does not apply.
This issue is parked on a hard budget hold and needs an operator decision. Raise or disable the per-issue cap, or explicitly retry the issue after resetting its budget hold.
`, currentSpend, projectedCost, projectedSpend, max, model))
	default:
		return strings.TrimSpace(fmt.Sprintf(`
Detent refused to dispatch this issue because the notional USD budget check failed.

Current notional USD: %s
Projected dispatch notional USD: %s
Projected notional USD: %s / %s
Model: %s
This issue will be reconsidered after: %s
`, currentSpend, projectedCost, projectedSpend, max, model, dueAt))
	}
}

func (r Refusal) dueAt() time.Time {
	dueAt := r.CooldownUntil.UTC()
	if r.ResetAt != nil {
		resetAt := r.ResetAt.UTC()
		if dueAt.IsZero() || resetAt.After(dueAt) {
			dueAt = resetAt
		}
	}
	return dueAt
}

func (c *Checker) refusal(code ReasonCode, req DispatchRequest, now time.Time, currentSpend float64, projectedCost float64, maxUSD float64, resetAt *time.Time) *Refusal {
	message := "budget exceeded"
	switch code {
	case ReasonPerDayMaxUSD:
		message = "daily budget exceeded"
	case ReasonPerIssueMaxUSD:
		message = "per-issue budget exceeded"
	}

	projectedSpend := currentSpend + projectedCost
	return &Refusal{
		Code:              code,
		Message:           message,
		IssueID:           strings.TrimSpace(req.IssueID),
		Identifier:        strings.TrimSpace(req.Identifier),
		IssueURL:          strings.TrimSpace(req.IssueURL),
		Model:             normalizeModel(req.Model),
		CurrentSpendUSD:   currentSpend,
		ProjectedCostUSD:  projectedCost,
		ProjectedSpendUSD: projectedSpend,
		MaxUSD:            &maxUSD,
		ResetAt:           resetAt,
		RefusedAt:         now,
		CooldownUntil:     now.Add(c.cfg.RefusalCooldown),
		Cooldown:          c.cfg.RefusalCooldown,
	}
}

func (e TokenEstimate) normalized() TokenEstimate {
	out := TokenEstimate{
		InputTokens:       nonNegative(e.InputTokens),
		CachedInputTokens: nonNegative(e.CachedInputTokens),
		OutputTokens:      nonNegative(e.OutputTokens),
		TotalTokens:       nonNegative(e.TotalTokens),
		Sessions:          nonNegative(e.Sessions),
	}
	if out.InputTokens == 0 && out.OutputTokens == 0 && out.TotalTokens == 0 {
		return defaultTokenEstimate
	}
	if out.TotalTokens == 0 {
		out.TotalTokens = out.InputTokens + out.OutputTokens
	}
	return out
}

func tokenCostUSD(tokens TokenEstimate, pricing ModelPricing) float64 {
	inputTokens := nonNegative(tokens.InputTokens)
	cachedInputTokens := min(nonNegative(tokens.CachedInputTokens), inputTokens)
	return float64(inputTokens-cachedInputTokens)*pricing.USDPerInputToken +
		float64(cachedInputTokens)*pricing.USDPerCachedInputToken +
		float64(tokens.OutputTokens)*pricing.USDPerOutputToken
}

func capActive(maxUSD float64) bool {
	return maxUSD > 0
}

func issueIdentityPresent(identity store.IssueIdentity) bool {
	return strings.TrimSpace(identity.IssueID) != "" ||
		strings.TrimSpace(identity.Identifier) != "" ||
		strings.TrimSpace(identity.IssueURL) != ""
}

func missingSpendStore(spend SpendStore) bool {
	if spend == nil {
		return true
	}

	value := reflect.ValueOf(spend)
	return value.Kind() == reflect.Pointer && value.IsNil()
}

func nextDailyReset(now time.Time) *time.Time {
	year, month, day := now.UTC().Date()
	reset := time.Date(year, month, day+1, 0, 0, 0, 0, time.UTC)
	return &reset
}

func nonNegative(value int64) int64 {
	if value < 0 {
		return 0
	}
	return value
}

func refusalKey(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return "unknown"
}
