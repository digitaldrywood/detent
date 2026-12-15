package providercapacity

import (
	"strings"
	"testing"
	"time"
)

func TestOutageEvaluateProbe(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	scope := OutageScope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}

	tests := []struct {
		name           string
		outage         Outage
		now            time.Time
		wantEligible   bool
		wantDueAt      time.Time
		wantReason     string
		wantExplainSub string
	}{
		{
			name:           "non-canary waits for provider status",
			outage:         Outage{Scope: scope, Kind: "usage_limit", NextProbeAt: base.Add(5 * time.Minute)},
			now:            base.Add(10 * time.Minute),
			wantEligible:   false,
			wantDueAt:      base.Add(5 * time.Minute),
			wantReason:     "waiting_for_provider_status",
			wantExplainSub: "live capacity status",
		},
		{
			name:           "provider outage waits until next probe deadline",
			outage:         Outage{Scope: scope, Kind: "http_503", NextProbeAt: base.Add(5 * time.Minute), ProbeAttempts: 1},
			now:            base.Add(2 * time.Minute),
			wantEligible:   false,
			wantDueAt:      base.Add(5 * time.Minute),
			wantReason:     "waiting_for_next_probe",
			wantExplainSub: "1 attempt(s)",
		},
		{
			name:           "provider outage becomes due at next probe deadline",
			outage:         Outage{Scope: scope, Kind: "http_503", NextProbeAt: base.Add(5 * time.Minute), ProbeAttempts: 2},
			now:            base.Add(5 * time.Minute),
			wantEligible:   true,
			wantDueAt:      base.Add(5 * time.Minute),
			wantReason:     "next_probe_due",
			wantExplainSub: "2 attempt(s)",
		},
		{
			name:           "resume deadline used when next probe unset",
			outage:         Outage{Scope: scope, Kind: "http_404", ResumeAt: base.Add(5 * time.Minute)},
			now:            base.Add(5 * time.Minute),
			wantEligible:   true,
			wantDueAt:      base.Add(5 * time.Minute),
			wantReason:     "resume_at_due",
			wantExplainSub: "resume deadline",
		},
		{
			name:           "active claimed probe blocks before expiry",
			outage:         Outage{Scope: scope, Kind: "http_503", ProbeIssueID: "issue-1", ProbeExpiresAt: base.Add(10 * time.Minute)},
			now:            base.Add(4 * time.Minute),
			wantEligible:   false,
			wantDueAt:      base.Add(10 * time.Minute),
			wantReason:     "probe_claimed",
			wantExplainSub: "issue-1",
		},
		{
			name:           "expired claimed probe allows progress and explains why",
			outage:         Outage{Scope: scope, Kind: "http_503", ProbeIssueID: "issue-1", ProbeExpiresAt: base.Add(10 * time.Minute)},
			now:            base.Add(10 * time.Minute),
			wantEligible:   true,
			wantDueAt:      base.Add(10 * time.Minute),
			wantReason:     "probe_claim_expired",
			wantExplainSub: "expired",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := tc.outage.EvaluateProbe(tc.now)
			if got.ProbeEligible != tc.wantEligible {
				t.Fatalf("ProbeEligible = %t, want %t (reason=%q explanation=%q)", got.ProbeEligible, tc.wantEligible, got.ProbeDueReason, got.ProbeExplanation)
			}
			if !got.ProbeDueAt.Equal(tc.wantDueAt) {
				t.Fatalf("ProbeDueAt = %s, want %s", got.ProbeDueAt, tc.wantDueAt)
			}
			if got.ProbeDueReason != tc.wantReason {
				t.Fatalf("ProbeDueReason = %q, want %q", got.ProbeDueReason, tc.wantReason)
			}
			if !strings.Contains(got.ProbeExplanation, tc.wantExplainSub) {
				t.Fatalf("ProbeExplanation = %q, want substring %q", got.ProbeExplanation, tc.wantExplainSub)
			}
		})
	}
}

func TestOutageScopeMatchesReport(t *testing.T) {
	t.Parallel()

	codex := Report{Provider: "openai", Backend: "codex"}
	claude := Report{Provider: "anthropic", Backend: "claude_code"}

	scope := OutageScope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	if !scope.MatchesReport(codex) {
		t.Fatal("codex outage scope did not match codex/openai report")
	}
	if scope.MatchesReport(claude) {
		t.Fatal("codex outage scope matched unrelated claude_code/anthropic report")
	}
}

func TestSelectMatchingOutageForReportPrecedence(t *testing.T) {
	t.Parallel()

	exact := Outage{Scope: OutageScope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}, Reason: "exact"}
	wide := Outage{Scope: OutageScope{BackendID: "codex", BackendKind: "codex"}, Reason: "wide"}
	providerOnly := Outage{Scope: OutageScope{Provider: "openai"}, Reason: "provider-only"}
	idOnlyAlpha := Outage{Scope: OutageScope{BackendID: "codex", BackendKind: "alpha", Provider: "openai"}, Reason: "id-alpha"}
	idOnlyBeta := Outage{Scope: OutageScope{BackendID: "codex", BackendKind: "beta"}, Reason: "id-beta"}

	tests := []struct {
		name      string
		outages   []Outage
		report    Report
		wantFound bool
		wantScope OutageScope
	}{
		{
			name:      "advertised_provider_prefers_exact_over_wide",
			outages:   []Outage{providerOnly, wide, exact},
			report:    Report{Backend: "codex", Provider: "openai"},
			wantFound: true,
			wantScope: exact.Scope,
		},
		{
			name:      "empty_provider_prefers_wide_over_specific",
			outages:   []Outage{exact, wide, providerOnly},
			report:    Report{Backend: "codex"},
			wantFound: true,
			wantScope: wide.Scope,
		},
		{
			name:      "backend_wide_beats_provider_only",
			outages:   []Outage{providerOnly, wide},
			report:    Report{Backend: "codex", Provider: "openai"},
			wantFound: true,
			wantScope: wide.Scope,
		},
		{
			name:      "empty_provider_tie_breaks_by_backend_kind_asc",
			outages:   []Outage{idOnlyBeta, idOnlyAlpha},
			report:    Report{Backend: "codex"},
			wantFound: true,
			wantScope: idOnlyAlpha.Scope,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := SelectMatchingOutageForReport(tc.outages, tc.report)
			if ok != tc.wantFound || got.Scope != tc.wantScope {
				t.Fatalf("SelectMatchingOutageForReport() = (%+v, %t), want (%+v, %t)", got.Scope, ok, tc.wantScope, tc.wantFound)
			}
		})
	}
}
