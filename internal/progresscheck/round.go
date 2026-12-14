package progresscheck

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	RoundContinue    = "continue"
	RoundDone        = "done"
	RoundHumanAction = "human_action"
	RoundBlocked     = "blocked"
)

func CriteriaRevision(criteria []string) (string, error) {
	encoded, err := json.Marshal(criteria)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

type RoundInput struct {
	ChecklistRevision string                   `json:"checklist_revision,omitempty"`
	CriteriaRevision  string                   `json:"criteria_revision,omitempty"`
	RoundID           string                   `json:"round_id,omitempty"`
	Phase             string                   `json:"phase,omitempty"`
	HeadSHA           string                   `json:"head_sha,omitempty"`
	TreeSHA           string                   `json:"tree_sha,omitempty"`
	ProviderTimeout   *sessiontimeout.Error    `json:"provider_timeout,omitempty"`
	FailureSignature  string                   `json:"failure_signature,omitempty"`
	Criteria          []gate.CriterionEvidence `json:"criterion_evidence,omitempty"`
	Action            string                   `json:"action,omitempty"`
	NextPhase         string                   `json:"next_phase,omitempty"`
	Reason            string                   `json:"reason,omitempty"`
	HumanAction       string                   `json:"human_action,omitempty"`
}

type RoundVerdict struct {
	RoundInput
	LeaseID           tracker.LeaseID      `json:"lease_id"`
	FencingToken      tracker.FencingToken `json:"fencing_token,string"`
	AttemptID         string               `json:"attempt_id"`
	PolicyID          string               `json:"policy_id"`
	PreviousRoundID   string               `json:"previous_round_id,omitempty"`
	FailedCriteria    []string             `json:"failed_criteria,omitempty"`
	VerifiedCriteria  []string             `json:"verified_criteria,omitempty"`
	Regressed         bool                 `json:"regressed"`
	Advanced          bool                 `json:"advanced"`
	ObservedAt        time.Time            `json:"observed_at,omitzero"`
	RecentFailures    []string             `json:"recent_failures,omitempty"`
	CirclingCandidate bool                 `json:"circling_candidate,omitempty"`
	DiagnosticReceipt string               `json:"diagnostic_receipt_id,omitempty"`
	RecentDiagnostics []string             `json:"recent_diagnostics,omitempty"`
	Disposition       string               `json:"disposition,omitempty"`
}
