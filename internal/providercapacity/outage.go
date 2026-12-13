package providercapacity

import (
	"cmp"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	DefaultOutageProbeTTL = 10 * time.Minute
	OutageResetJitter     = 5 * time.Second
	OutageProbeDelay      = 5 * time.Minute
	OutageProbeMax        = time.Hour
)

type OutageScope struct {
	BackendID   string `json:"backend_id"`
	BackendKind string `json:"backend_kind"`
	Provider    string `json:"provider"`
}

func (s OutageScope) Normalize() OutageScope {
	return OutageScope{
		BackendID:   strings.ToLower(strings.TrimSpace(s.BackendID)),
		BackendKind: strings.ToLower(strings.TrimSpace(s.BackendKind)),
		Provider:    strings.ToLower(strings.TrimSpace(s.Provider)),
	}
}

func (s OutageScope) Empty() bool {
	s = s.Normalize()
	return s.BackendID == "" && s.BackendKind == "" && s.Provider == ""
}

func (s OutageScope) Validate() error {
	s = s.Normalize()
	if s.Empty() {
		return errors.New("provider outage scope requires at least one of backend_id, backend_kind or provider")
	}
	if len(s.BackendID) > 128 || len(s.BackendKind) > 128 || len(s.Provider) > 128 {
		return errors.New("provider outage scope identifiers must be at most 128 bytes")
	}
	return nil
}

func (s OutageScope) Matches(other OutageScope) bool {
	s = s.Normalize()
	other = other.Normalize()
	if s.BackendID != other.BackendID || s.BackendKind != other.BackendKind {
		return false
	}
	return s.Provider == "" || other.Provider == "" || s.Provider == other.Provider
}

func (s OutageScope) MatchesReport(report Report) bool {
	s = s.Normalize()
	provider := strings.ToLower(strings.TrimSpace(report.Provider))
	backend := strings.ToLower(strings.TrimSpace(report.Backend))
	if s.Provider != "" && provider != "" && s.Provider != provider {
		return false
	}
	if s.BackendKind != "" && backend != "" && s.BackendKind == backend {
		return true
	}
	if s.BackendID != "" && backend != "" && s.BackendID == backend {
		return true
	}
	return s.BackendKind == "" && s.BackendID == "" && s.Provider != "" && s.Provider == provider
}

func outageScopeReportBackendRank(scope OutageScope, backend string) int {
	if backend == "" {
		return 0
	}
	switch {
	case scope.BackendID == backend && scope.BackendKind == backend:
		return 3
	case scope.BackendID == backend:
		return 2
	case scope.BackendKind == backend:
		return 1
	default:
		return 0
	}
}

func outageScopeReportProviderRank(scope OutageScope, provider string) int {
	if provider != "" && scope.Provider == provider {
		return 1
	}
	return 0
}

func CompareOutageScopeForReport(a, b OutageScope, report Report) int {
	a = a.Normalize()
	b = b.Normalize()
	backend := strings.ToLower(strings.TrimSpace(report.Backend))
	provider := strings.ToLower(strings.TrimSpace(report.Provider))
	if diff := cmp.Compare(outageScopeReportBackendRank(b, backend), outageScopeReportBackendRank(a, backend)); diff != 0 {
		return diff
	}
	if diff := cmp.Compare(outageScopeReportProviderRank(b, provider), outageScopeReportProviderRank(a, provider)); diff != 0 {
		return diff
	}
	if diff := cmp.Compare(a.BackendID, b.BackendID); diff != 0 {
		return diff
	}
	if diff := cmp.Compare(a.BackendKind, b.BackendKind); diff != 0 {
		return diff
	}
	return cmp.Compare(a.Provider, b.Provider)
}

func SelectMatchingOutageForReport(outages []Outage, report Report) (Outage, bool) {
	var (
		best    Outage
		matched bool
	)
	for _, outage := range outages {
		if !outage.Scope.MatchesReport(report) {
			continue
		}
		if !matched || CompareOutageScopeForReport(outage.Scope, best.Scope, report) < 0 {
			best = outage
			matched = true
		}
	}
	return best, matched
}

func (s OutageScope) MatchesFilter(filter string) bool {
	filter = strings.ToLower(strings.TrimSpace(filter))
	if filter == "" {
		return true
	}
	s = s.Normalize()
	return filter == s.BackendID ||
		filter == s.BackendKind ||
		filter == s.Provider ||
		(s.BackendID != "" && s.Provider != "" && filter == s.BackendID+"/"+s.Provider)
}

type Outage struct {
	Scope                OutageScope `json:"scope"`
	Kind                 string      `json:"kind"`
	Reason               string      `json:"reason,omitempty"`
	Trigger              string      `json:"trigger,omitempty"`
	DetectedAt           time.Time   `json:"detected_at"`
	LastObservedAt       time.Time   `json:"last_observed_at"`
	ResetAt              time.Time   `json:"reset_at,omitzero"`
	ResumeAt             time.Time   `json:"resume_at,omitzero"`
	NextProbeAt          time.Time   `json:"next_probe_at,omitzero"`
	LastProbeAt          time.Time   `json:"last_probe_at,omitzero"`
	LastProbeResult      string      `json:"last_probe_result,omitempty"`
	LastProbeDetail      string      `json:"last_probe_detail,omitempty"`
	ProbeAttempts        int         `json:"probe_attempts"`
	ProbeClaimID         string      `json:"probe_claim_id,omitempty"`
	ProbeIssueID         string      `json:"probe_issue_id,omitempty"`
	ProbeRunnerID        string      `json:"probe_runner_id,omitempty"`
	ProbeLeaseID         string      `json:"probe_lease_id,omitempty"`
	ProbeFencingToken    int64       `json:"probe_fencing_token,omitempty"`
	ProbeClaimedAt       time.Time   `json:"probe_claimed_at,omitzero"`
	ProbeExpiresAt       time.Time   `json:"probe_expires_at,omitzero"`
	QuotaReadUnsupported bool        `json:"quota_read_unsupported,omitempty"`
	UpdatedAt            time.Time   `json:"updated_at,omitzero"`
	ProbeEligible        bool        `json:"probe_eligible"`
	ProbeDueAt           time.Time   `json:"probe_due_at,omitzero"`
	ProbeDueReason       string      `json:"probe_due_reason,omitempty"`
	ProbeExplanation     string      `json:"probe_explanation,omitempty"`
}

func IsProviderOutageKind(kind string) bool {
	return kind == "http_404" || (len(kind) == len("http_500") && strings.HasPrefix(kind, "http_5"))
}

func (o Outage) Canary() bool {
	return IsProviderOutageKind(o.Kind) || o.QuotaReadUnsupported
}

func (o Outage) ProbeClaimActive(now time.Time) bool {
	return strings.TrimSpace(o.ProbeIssueID) != "" && (o.ProbeExpiresAt.IsZero() || now.Before(o.ProbeExpiresAt))
}

func (o Outage) ProbeClaimExpired(now time.Time) bool {
	return strings.TrimSpace(o.ProbeIssueID) != "" && !o.ProbeExpiresAt.IsZero() && !now.Before(o.ProbeExpiresAt)
}

func (o Outage) EvaluateProbe(now time.Time) Outage {
	evaluated := o
	dueAt := o.NextProbeAt
	if dueAt.IsZero() {
		dueAt = o.ResumeAt
	}
	switch {
	case !o.Canary():
		evaluated.ProbeEligible = false
		evaluated.ProbeDueAt = dueAt
		evaluated.ProbeDueReason = "waiting_for_provider_status"
		evaluated.ProbeExplanation = "Provider outage is waiting for live capacity status or reset"
	case o.ProbeClaimActive(now):
		evaluated.ProbeEligible = false
		evaluated.ProbeDueAt = o.ProbeExpiresAt
		evaluated.ProbeDueReason = "probe_claimed"
		if !o.ProbeExpiresAt.IsZero() {
			evaluated.ProbeExplanation = fmt.Sprintf("Probe already claimed for %s until %s", strings.TrimSpace(o.ProbeIssueID), o.ProbeExpiresAt.UTC().Format(time.RFC3339))
		} else {
			evaluated.ProbeExplanation = "Probe already claimed for " + strings.TrimSpace(o.ProbeIssueID)
		}
	case o.ProbeClaimExpired(now):
		evaluated.ProbeEligible = true
		evaluated.ProbeDueAt = o.ProbeExpiresAt
		evaluated.ProbeDueReason = "probe_claim_expired"
		evaluated.ProbeExplanation = fmt.Sprintf("Previous probe claim for %s expired at %s", strings.TrimSpace(o.ProbeIssueID), o.ProbeExpiresAt.UTC().Format(time.RFC3339))
	case !dueAt.IsZero() && now.Before(dueAt):
		evaluated.ProbeEligible = false
		evaluated.ProbeDueAt = dueAt
		evaluated.ProbeDueReason = "waiting_for_next_probe"
		evaluated.ProbeExplanation = fmt.Sprintf("Next probe is due at %s after %d attempt(s)", dueAt.UTC().Format(time.RFC3339), o.ProbeAttempts)
	case o.NextProbeAt.IsZero() && !o.ResumeAt.IsZero():
		evaluated.ProbeEligible = true
		evaluated.ProbeDueAt = o.ResumeAt
		evaluated.ProbeDueReason = "resume_at_due"
		evaluated.ProbeExplanation = fmt.Sprintf("Provider resume deadline %s reached after %d attempt(s)", o.ResumeAt.UTC().Format(time.RFC3339), o.ProbeAttempts)
	default:
		evaluated.ProbeEligible = true
		evaluated.ProbeDueAt = dueAt
		evaluated.ProbeDueReason = "next_probe_due"
		if !dueAt.IsZero() {
			evaluated.ProbeExplanation = fmt.Sprintf("Next probe deadline %s reached after %d attempt(s)", dueAt.UTC().Format(time.RFC3339), o.ProbeAttempts)
		} else {
			evaluated.ProbeExplanation = "Provider probe is due immediately"
		}
	}
	return evaluated
}

func OutageProbeDelayForAttempt(attempt int) time.Duration {
	delay := OutageProbeDelay
	for range max(attempt, 0) {
		if delay >= OutageProbeMax/2 {
			return OutageProbeMax
		}
		delay *= 2
	}
	return min(delay, OutageProbeMax)
}

func OutageBoundedProbeAt(resumeAt, probeAt, now time.Time) time.Time {
	if resumeAt.After(now) && resumeAt.Before(probeAt) {
		return resumeAt
	}
	return probeAt
}

func OutageResumeAt(resetAt, now time.Time) time.Time {
	if resetAt.IsZero() {
		return now.Add(OutageProbeDelay)
	}
	resumeAt := resetAt.Add(OutageResetJitter)
	minimum := now.Add(OutageResetJitter)
	if resumeAt.Before(minimum) {
		return minimum
	}
	return resumeAt
}
