package budget

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/store"
)

func TestCheckerCheckDispatch(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	now := time.Date(2026, 5, 20, 12, 0, 0, 0, time.UTC)
	pricing := PricingTable{
		"gpt-test": {
			USDPerInputToken:  0.01,
			USDPerOutputToken: 0.02,
		},
	}

	tests := []struct {
		name        string
		cfg         Config
		spend       *fakeSpendStore
		req         DispatchRequest
		wantCode    ReasonCode
		wantSpend   float64
		wantMax     float64
		wantErr     string
		wantAllow   bool
		wantCost    float64
		wantProject bool
		wantDaily   int
		wantIssues  int
	}{
		{
			name:      "disabled budget allows without spend store",
			cfg:       Config{},
			req:       DispatchRequest{Model: "gpt-test", Now: now, Estimate: TokenEstimate{InputTokens: 10}},
			wantAllow: true,
		},
		{
			name: "subscription daily cap is advisory without spend lookup",
			cfg: Config{
				BillingMode:  "subscription",
				Enabled:      true,
				PerDayMaxUSD: 0.01,
			},
			spend:     &fakeSpendStore{},
			req:       DispatchRequest{Model: "gpt-test", Now: now, Estimate: TokenEstimate{InputTokens: 10}},
			wantAllow: true,
		},
		{
			name: "subscription per issue cap is advisory without spend lookup",
			cfg: Config{
				BillingMode:    "subscription",
				Enabled:        true,
				PerIssueMaxUSD: 0.01,
			},
			spend:     &fakeSpendStore{},
			req:       DispatchRequest{IssueID: "issue-subscription", Model: "gpt-test", Now: now, Estimate: TokenEstimate{InputTokens: 10}},
			wantAllow: true,
		},
		{
			name: "unknown model uses fallback pricing",
			cfg: Config{
				Enabled:      true,
				PerDayMaxUSD: 0.01,
			},
			spend:       &fakeSpendStore{},
			req:         DispatchRequest{Model: "missing-model", Now: now, Estimate: TokenEstimate{InputTokens: 10}},
			wantAllow:   true,
			wantCost:    0.00005,
			wantProject: true,
			wantDaily:   1,
		},
		{
			name: "daily cap refuses when projection exceeds limit",
			cfg: Config{
				BillingMode:     "metered",
				Enabled:         true,
				PerDayMaxUSD:    1.0,
				RefusalCooldown: time.Minute,
			},
			spend: &fakeSpendStore{
				daily: store.TokenSpend{
					ByModel: []store.ModelTokenSpend{
						{Model: "gpt-test", InputTokens: 95},
					},
				},
			},
			req: DispatchRequest{
				IssueID:    "issue-daily",
				Identifier: "MT-DAILY",
				Model:      "gpt-test",
				Now:        now,
				Estimate:   TokenEstimate{InputTokens: 10},
			},
			wantCode:    ReasonPerDayMaxUSD,
			wantSpend:   1.05,
			wantMax:     1.0,
			wantCost:    0.1,
			wantProject: true,
			wantDaily:   1,
		},
		{
			name: "per issue cap refuses only matching issue spend",
			cfg: Config{
				BillingMode:    "metered",
				Enabled:        true,
				PerIssueMaxUSD: 0.5,
			},
			spend: &fakeSpendStore{
				issues: map[string]store.TokenSpend{
					"issue-expensive|MT-EXPENSIVE|https://example.com/issue-expensive": {
						ByModel: []store.ModelTokenSpend{
							{Model: "gpt-test", InputTokens: 45},
						},
					},
				},
			},
			req: DispatchRequest{
				IssueID:    "issue-expensive",
				Identifier: "MT-EXPENSIVE",
				IssueURL:   "https://example.com/issue-expensive",
				Model:      "gpt-test",
				Now:        now,
				Estimate:   TokenEstimate{InputTokens: 10},
			},
			wantCode:    ReasonPerIssueMaxUSD,
			wantSpend:   0.55,
			wantMax:     0.5,
			wantCost:    0.1,
			wantProject: true,
			wantIssues:  1,
		},
		{
			name: "per issue cap uses identifier when issue id is missing",
			cfg: Config{
				Enabled:        true,
				PerIssueMaxUSD: 0.5,
			},
			spend: &fakeSpendStore{
				issues: map[string]store.TokenSpend{
					"|MT-FALLBACK|": {
						ByModel: []store.ModelTokenSpend{
							{Model: "gpt-test", InputTokens: 45},
						},
					},
				},
			},
			req: DispatchRequest{
				Identifier: "MT-FALLBACK",
				Model:      "gpt-test",
				Now:        now,
				Estimate:   TokenEstimate{InputTokens: 10},
			},
			wantCode:    ReasonPerIssueMaxUSD,
			wantSpend:   0.55,
			wantMax:     0.5,
			wantCost:    0.1,
			wantProject: true,
			wantIssues:  1,
		},
		{
			name: "caps allow when projected spend is below limits",
			cfg: Config{
				Enabled:        true,
				PerDayMaxUSD:   1.0,
				PerIssueMaxUSD: 1.0,
			},
			spend: &fakeSpendStore{},
			req: DispatchRequest{
				IssueID:  "issue-under",
				Model:    "gpt-test",
				Now:      now,
				Estimate: TokenEstimate{InputTokens: 10},
			},
			wantAllow:   true,
			wantCost:    0.1,
			wantProject: true,
			wantDaily:   1,
			wantIssues:  1,
		},
		{
			name: "enabled cap requires spend store",
			cfg: Config{
				Enabled:      true,
				PerDayMaxUSD: 1.0,
			},
			req:     DispatchRequest{Model: "gpt-test", Now: now, Estimate: TokenEstimate{InputTokens: 10}},
			wantErr: "budget spend store is required",
		},
		{
			name: "spend errors are wrapped",
			cfg: Config{
				Enabled:      true,
				PerDayMaxUSD: 1.0,
			},
			spend: &fakeSpendStore{
				dailyErr: errors.New("database unavailable"),
			},
			req:       DispatchRequest{Model: "gpt-test", Now: now, Estimate: TokenEstimate{InputTokens: 10}},
			wantErr:   "daily token spend",
			wantDaily: 1,
		},
		{
			name: "request pricing overrides startup pricing for projection and spend",
			cfg: Config{
				ProjectID:      "example-project",
				BillingMode:    "metered",
				Enabled:        true,
				PerIssueMaxUSD: 1.0,
			},
			spend: &fakeSpendStore{
				issues: map[string]store.TokenSpend{
					"issue-pricing-override|example-org/example-project#9|": {
						ByModel: []store.ModelTokenSpend{
							{Model: "gpt-test", InputTokens: 2},
						},
					},
				},
			},
			req: DispatchRequest{
				IssueID:    "issue-pricing-override",
				Identifier: "example-org/example-project#9",
				Model:      "gpt-test",
				Now:        now,
				Estimate:   TokenEstimate{InputTokens: 2},
				Pricing: PricingTable{
					"gpt-test": {USDPerInputToken: 0.30},
				},
			},
			wantAllow:   false,
			wantCode:    ReasonPerIssueMaxUSD,
			wantSpend:   1.20,
			wantMax:     1.0,
			wantProject: true,
			wantCost:    0.60,
			wantIssues:  1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			checker := NewChecker(tt.cfg, tt.spend, pricing)
			decision, err := checker.CheckDispatch(ctx, tt.req)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("CheckDispatch() error = %v, want containing %q", err, tt.wantErr)
				}
				if tt.spend != nil {
					assertCallCounts(t, tt.spend, tt.wantDaily, tt.wantIssues)
				}
				return
			}
			if err != nil {
				t.Fatalf("CheckDispatch() error = %v", err)
			}

			if decision.Allowed != tt.wantAllow {
				t.Fatalf("Decision.Allowed = %v, want %v", decision.Allowed, tt.wantAllow)
			}
			if got := decision.Projection != nil; got != tt.wantProject {
				t.Fatalf("Decision.Projection present = %t, want %t", got, tt.wantProject)
			}
			if decision.Projection != nil {
				assertInDelta(t, decision.Projection.CostUSD, tt.wantCost)
			}
			if tt.wantCode == "" {
				if decision.Refusal != nil {
					t.Fatalf("Decision.Refusal = %#v, want nil", decision.Refusal)
				}
				if tt.spend != nil {
					assertCallCounts(t, tt.spend, tt.wantDaily, tt.wantIssues)
				}
				return
			}

			if decision.Refusal == nil {
				t.Fatal("Decision.Refusal = nil, want refusal")
			}
			refusal := *decision.Refusal
			if refusal.Code != tt.wantCode {
				t.Fatalf("Refusal.Code = %q, want %q", refusal.Code, tt.wantCode)
			}
			assertInDelta(t, refusal.ProjectedSpendUSD, tt.wantSpend)
			if refusal.MaxUSD == nil {
				t.Fatal("Refusal.MaxUSD = nil, want cap")
			}
			assertInDelta(t, *refusal.MaxUSD, tt.wantMax)
			if refusal.RefusedAt != now {
				t.Fatalf("Refusal.RefusedAt = %s, want %s", refusal.RefusedAt, now)
			}
			if refusal.CooldownUntil.Before(now) {
				t.Fatalf("Refusal.CooldownUntil = %s, want at or after %s", refusal.CooldownUntil, now)
			}

			comment := refusal.Comment()
			if !strings.Contains(comment, "Detent refused to dispatch this issue") {
				t.Fatalf("Refusal.Comment() = %q, want refusal explanation", comment)
			}
			if !strings.Contains(comment, "notional USD") {
				t.Fatalf("Refusal.Comment() = %q, want notional USD label", comment)
			}
			if !strings.Contains(comment, FormatUSD(tt.wantSpend)) {
				t.Fatalf("Refusal.Comment() = %q, want projected spend %s", comment, FormatUSD(tt.wantSpend))
			}
			if tt.spend != nil {
				assertCallCounts(t, tt.spend, tt.wantDaily, tt.wantIssues)
			}
		})
	}
}

func TestProjectionEstimateSource(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		sessions int64
		want     EstimateSource
	}{
		{name: "default estimate has no sessions", want: EstimateSourceDefault},
		{name: "historical estimate records sessions", sessions: 5, want: EstimateSourceHistorical},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			projection := Projection{Estimate: TokenEstimate{Sessions: tt.sessions}}
			if got := projection.EstimateSource(); got != tt.want {
				t.Fatalf("EstimateSource() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCheckerDailyStatus(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 11, 15, 0, 0, 0, time.UTC)
	pricing := PricingTable{"gpt-test": {USDPerInputToken: 0.01}}
	tests := []struct {
		name      string
		cfg       Config
		spend     *fakeSpendStore
		want      DailyStatus
		wantError string
		wantCalls int
	}{
		{
			name:  "disabled budget is inactive",
			spend: &fakeSpendStore{},
		},
		{
			name:  "missing daily cap is inactive",
			cfg:   Config{Enabled: true},
			spend: &fakeSpendStore{},
		},
		{
			name:  "subscription daily cap is inactive",
			cfg:   Config{BillingMode: "subscription", Enabled: true, PerDayMaxUSD: 2.5},
			spend: &fakeSpendStore{},
		},
		{
			name: "active cap reports live spend",
			cfg:  Config{Enabled: true, PerDayMaxUSD: 2.5},
			spend: &fakeSpendStore{daily: store.TokenSpend{
				ByModel: []store.ModelTokenSpend{{Model: "gpt-test", InputTokens: 25}},
			}},
			want:      DailyStatus{Active: true, CurrentSpendUSD: 0.25, MaxUSD: 2.5},
			wantCalls: 1,
		},
		{
			name:      "spend lookup failure is returned",
			cfg:       Config{Enabled: true, PerDayMaxUSD: 2.5},
			spend:     &fakeSpendStore{dailyErr: errors.New("lookup failed")},
			wantError: "daily token spend: lookup failed",
			wantCalls: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			checker := NewChecker(tt.cfg, tt.spend, pricing)
			got, err := checker.DailyStatus(context.Background(), now)
			if tt.wantError != "" {
				if err == nil || err.Error() != tt.wantError {
					t.Fatalf("DailyStatus() error = %v, want %q", err, tt.wantError)
				}
			} else if err != nil {
				t.Fatalf("DailyStatus() error = %v", err)
			}
			if got.Active != tt.want.Active || got.MaxUSD != tt.want.MaxUSD {
				t.Fatalf("DailyStatus() = %#v, want %#v", got, tt.want)
			}
			assertInDelta(t, got.CurrentSpendUSD, tt.want.CurrentSpendUSD)
			if tt.spend.dailyCalls != tt.wantCalls {
				t.Fatalf("DailyTokenSpend calls = %d, want %d", tt.spend.dailyCalls, tt.wantCalls)
			}
		})
	}
}

func TestCheckerUsesDefaultEstimate(t *testing.T) {
	t.Parallel()

	checker := NewChecker(Config{
		Enabled:      true,
		PerDayMaxUSD: 0.01,
	}, &fakeSpendStore{}, PricingTable{
		"gpt-test": {
			USDPerInputToken:  0.000001,
			USDPerOutputToken: 0.000002,
		},
	})

	decision, err := checker.CheckDispatch(context.Background(), DispatchRequest{
		Model: "gpt-test",
		Now:   time.Date(2026, 5, 20, 12, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("CheckDispatch() error = %v", err)
	}
	if decision.Refusal == nil {
		t.Fatal("Decision.Refusal = nil, want default estimate to exceed cap")
	}
	assertInDelta(t, decision.Refusal.ProjectedCostUSD, 0.19)
}

func TestCheckerReportsEnforcedConfig(t *testing.T) {
	t.Parallel()

	want := Config{
		Enabled:         true,
		PerDayMaxUSD:    250,
		PerIssueMaxUSD:  25,
		RefusalCooldown: 45 * time.Second,
		PricingPath:     "pricing.yaml",
	}
	checker := NewChecker(want, &fakeSpendStore{}, nil)
	if got := checker.EnforcedConfig(); got != want {
		t.Fatalf("EnforcedConfig() = %#v, want %#v", got, want)
	}
}

func TestCheckerIssueStatus(t *testing.T) {
	t.Parallel()

	pricing := PricingTable{"gpt-test": {USDPerInputToken: 0.01}}
	identity := store.IssueIdentity{IssueID: "issue-held", Identifier: "DET-1251"}
	tests := []struct {
		name      string
		cfg       Config
		spend     *fakeSpendStore
		want      IssueStatus
		wantError string
	}{
		{
			name: "active cap reports lifetime issue spend",
			cfg:  Config{Enabled: true, PerIssueMaxUSD: 2},
			spend: &fakeSpendStore{issues: map[string]store.TokenSpend{
				issueKey(identity): {ByModel: []store.ModelTokenSpend{{Model: "gpt-test", InputTokens: 125}}},
			}},
			want: IssueStatus{Active: true, CurrentSpendUSD: 1.25, MaxUSD: 2},
		},
		{
			name:  "disabled cap reports inactive",
			cfg:   Config{Enabled: true},
			spend: &fakeSpendStore{},
		},
		{
			name:  "subscription cap reports inactive",
			cfg:   Config{BillingMode: "subscription", Enabled: true, PerIssueMaxUSD: 2},
			spend: &fakeSpendStore{},
		},
		{
			name:      "spend failure is returned",
			cfg:       Config{Enabled: true, PerIssueMaxUSD: 2},
			spend:     &fakeSpendStore{issueErr: errors.New("database unavailable")},
			wantError: "issue token spend",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := NewChecker(tt.cfg, tt.spend, pricing).IssueStatus(context.Background(), identity)
			if tt.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) {
					t.Fatalf("IssueStatus() error = %v, want containing %q", err, tt.wantError)
				}
				return
			}
			if err != nil {
				t.Fatalf("IssueStatus() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("IssueStatus() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestPerIssueRefusalCommentDescribesHardHold(t *testing.T) {
	t.Parallel()

	maxUSD := 5.0
	comment := (Refusal{
		Code:              ReasonPerIssueMaxUSD,
		CurrentSpendUSD:   4.75,
		ProjectedCostUSD:  1,
		ProjectedSpendUSD: 5.75,
		MaxUSD:            &maxUSD,
		RefusedAt:         time.Date(2026, 7, 12, 12, 0, 0, 0, time.UTC),
	}).Comment()
	for _, want := range []string{
		"hard budget hold",
		"needs an operator decision",
		"not a mid-session spend ceiling",
		"Actual session cost can exceed both the estimate and the configured backstop",
		"refusal_cooldown_seconds does not apply",
	} {
		if !strings.Contains(comment, want) {
			t.Fatalf("Refusal.Comment() = %q, want %q", comment, want)
		}
	}
	if strings.Contains(comment, "will be reconsidered after") {
		t.Fatalf("Refusal.Comment() = %q, must not promise automatic reconsideration", comment)
	}
}

func TestRefusalCommentUsesEffectiveDueAt(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 20, 10, 0, 0, 0, time.UTC)
	resetAt := now.Add(14 * time.Hour)
	cooldownUntil := now.Add(time.Hour)
	maxUSD := 1.50
	refusal := Refusal{
		Code:              ReasonPerDayMaxUSD,
		Model:             "gpt-test",
		CurrentSpendUSD:   1.25,
		ProjectedCostUSD:  0.50,
		ProjectedSpendUSD: 1.75,
		MaxUSD:            &maxUSD,
		ResetAt:           &resetAt,
		CooldownUntil:     cooldownUntil,
	}

	comment := refusal.Comment()
	wantDueAt := "This issue will be reconsidered after: " + resetAt.Format(time.RFC3339)
	if !strings.Contains(comment, wantDueAt) {
		t.Fatalf("Refusal.Comment() = %q, want %q", comment, wantDueAt)
	}
	if strings.Contains(comment, "This issue will be reconsidered after: "+cooldownUntil.Format(time.RFC3339)) {
		t.Fatalf("Refusal.Comment() = %q, want reconsideration after reset rather than cooldown", comment)
	}
}

func TestRefusalTrackerRecordsOncePerCooldown(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 20, 12, 0, 0, 0, time.UTC)
	tracker := NewRefusalTracker()
	refusal := Refusal{
		Code:          ReasonPerDayMaxUSD,
		IssueID:       "issue-cooldown",
		RefusedAt:     now,
		CooldownUntil: now.Add(time.Hour),
	}

	first, shouldComment := tracker.Record(refusal)
	if !shouldComment {
		t.Fatal("first Record() shouldComment = false, want true")
	}
	if first.DueAt != now.Add(time.Hour) {
		t.Fatalf("first DueAt = %s, want %s", first.DueAt, now.Add(time.Hour))
	}
	if !tracker.CooldownActive("issue-cooldown", now.Add(30*time.Minute)) {
		t.Fatal("CooldownActive() = false, want true")
	}

	refusal.RefusedAt = now.Add(30 * time.Minute)
	again, shouldComment := tracker.Record(refusal)
	if shouldComment {
		t.Fatal("second Record() shouldComment = true, want false")
	}
	if again.Refusal.RefusedAt != now {
		t.Fatalf("second Record() RefusedAt = %s, want original %s", again.Refusal.RefusedAt, now)
	}

	refusal.RefusedAt = now.Add(time.Hour)
	refusal.CooldownUntil = now.Add(2 * time.Hour)
	third, shouldComment := tracker.Record(refusal)
	if !shouldComment {
		t.Fatal("third Record() shouldComment = false, want true after cooldown")
	}
	if third.DueAt != now.Add(2*time.Hour) {
		t.Fatalf("third DueAt = %s, want %s", third.DueAt, now.Add(2*time.Hour))
	}
}

func TestRefusalTrackerUsesResetAtWhenLaterThanCooldown(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 20, 10, 0, 0, 0, time.UTC)
	resetAt := now.Add(14 * time.Hour)
	refusal := Refusal{
		Code:          ReasonPerDayMaxUSD,
		IssueID:       "issue-daily",
		RefusedAt:     now,
		ResetAt:       &resetAt,
		CooldownUntil: now.Add(time.Hour),
	}
	tracker := NewRefusalTracker()

	tracked, shouldComment := tracker.Record(refusal)
	if !shouldComment {
		t.Fatal("Record() shouldComment = false, want true")
	}
	if tracked.DueAt != resetAt {
		t.Fatalf("DueAt = %s, want reset %s", tracked.DueAt, resetAt)
	}
	if !tracker.CooldownActive("issue-daily", now.Add(2*time.Hour)) {
		t.Fatal("CooldownActive() after cooldown before reset = false, want true")
	}
}

func TestFormatUSD(t *testing.T) {
	t.Parallel()

	tests := []struct {
		value float64
		want  string
	}{
		{value: 1, want: "$1.00"},
		{value: 1.235, want: "$1.24"},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			t.Parallel()

			if got := FormatUSD(tt.value); got != tt.want {
				t.Fatalf("FormatUSD() = %q, want %q", got, tt.want)
			}
		})
	}

	if got := formatOptionalUSD(nil); got != "n/a" {
		t.Fatalf("formatOptionalUSD(nil) = %q, want n/a", got)
	}
}

type fakeSpendStore struct {
	daily        store.TokenSpend
	dailyErr     error
	issues       map[string]store.TokenSpend
	issueErr     error
	dailyCalls   int
	issueCalls   int
	issueLookups []string
}

func (s *fakeSpendStore) ProjectDailyTokenSpend(_ context.Context, _ string, day time.Time) (store.TokenSpend, error) {
	s.dailyCalls++
	if day.IsZero() {
		return store.TokenSpend{}, errors.New("zero day")
	}
	if s.dailyErr != nil {
		return store.TokenSpend{}, s.dailyErr
	}
	return s.daily, nil
}

func (s *fakeSpendStore) IssueTokenSpend(_ context.Context, identity store.IssueIdentity) (store.TokenSpend, error) {
	s.issueCalls++
	s.issueLookups = append(s.issueLookups, issueKey(identity))
	if s.issueErr != nil {
		return store.TokenSpend{}, s.issueErr
	}
	if s.issues == nil {
		return store.TokenSpend{}, nil
	}
	return s.issues[issueKey(identity)], nil
}

func assertCallCounts(t *testing.T, spend *fakeSpendStore, wantDaily int, wantIssues int) {
	t.Helper()

	if spend.dailyCalls != wantDaily {
		t.Fatalf("DailyTokenSpend calls = %d, want %d", spend.dailyCalls, wantDaily)
	}
	if spend.issueCalls != wantIssues {
		t.Fatalf("IssueTokenSpend calls = %d, want %d", spend.issueCalls, wantIssues)
	}
}

func assertInDelta(t *testing.T, got float64, want float64) {
	t.Helper()

	const tolerance = 0.000001
	delta := got - want
	if delta < 0 {
		delta = -delta
	}
	if delta > tolerance {
		t.Fatalf("value = %.12f, want %.12f", got, want)
	}
}

func issueKey(identity store.IssueIdentity) string {
	return identity.IssueID + "|" + identity.Identifier + "|" + identity.IssueURL
}
