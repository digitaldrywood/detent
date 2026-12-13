package tracker

import (
	"time"

	"github.com/digitaldrywood/detent/internal/providercapacity"
)

type ProviderOutageList struct {
	Items      []providercapacity.Outage `json:"items"`
	ServerTime time.Time                 `json:"server_time"`
}

type ProviderOutageMutation struct {
	Action                string                       `json:"action"`
	Scope                 providercapacity.OutageScope `json:"scope"`
	ScopeFilter           string                       `json:"scope_filter,omitempty"`
	Kind                  string                       `json:"kind,omitempty"`
	ErrorType             string                       `json:"error_type,omitempty"`
	Billing               string                       `json:"billing,omitempty"`
	Reason                string                       `json:"reason,omitempty"`
	Trigger               string                       `json:"trigger,omitempty"`
	ResetAt               *time.Time                   `json:"reset_at,omitempty"`
	ResumeAt              *time.Time                   `json:"resume_at,omitempty"`
	NextProbeAt           *time.Time                   `json:"next_probe_at,omitempty"`
	ObservedAt            *time.Time                   `json:"observed_at,omitempty"`
	ReportedAt            *time.Time                   `json:"reported_at,omitempty"`
	CapacityProbe         bool                         `json:"capacity_probe,omitempty"`
	QuotaReadUnsupported  bool                         `json:"quota_read_unsupported,omitempty"`
	ProbeClaimID          string                       `json:"probe_claim_id,omitempty"`
	ProbeIssueID          string                       `json:"probe_issue_id,omitempty"`
	LeaseID               LeaseID                      `json:"lease_id,omitempty"`
	FencingToken          int64                        `json:"fencing_token,omitempty"`
	ProbeAttempt          int                          `json:"probe_attempt,omitempty"`
	ProbeTTLSeconds       int                          `json:"probe_ttl_seconds,omitempty"`
	LastProbeResult       string                       `json:"last_probe_result,omitempty"`
	LastProbeDetail       string                       `json:"last_probe_detail,omitempty"`
	ExpectedDetectedAt    *time.Time                   `json:"expected_detected_at,omitempty"`
	ExpectedProbeAttempts *int                         `json:"expected_probe_attempts,omitempty"`
	ExpectedUpdatedAt     *time.Time                   `json:"expected_updated_at,omitempty"`
}

type ProviderOutageMutationResponse struct {
	Outage     *providercapacity.Outage  `json:"outage,omitempty"`
	Cleared    []providercapacity.Outage `json:"cleared,omitempty"`
	ServerTime time.Time                 `json:"server_time"`
}
