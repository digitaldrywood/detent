package progresscheck

import (
	"github.com/digitaldrywood/detent/internal/tracker"
)

const InvestigationCapability = "progress_investigation"

const RetrievedEvidenceCapability = "progress_retrieved_evidence"

type Publication struct {
	tracker.Mutation
	RoundInput
	Checklist        *tracker.ExecutionChecklist `json:"checklist,omitempty"`
	AttemptID        string                      `json:"attempt_id,omitempty"`
	EvidenceRevision string                      `json:"evidence_revision,omitempty"`
	ExpectedRevision tracker.Revision            `json:"expected_revision,string,omitempty"`
	RequestID        string                      `json:"request_id"`
	PolicyID         string                      `json:"policy_id"`
	Instance         string                      `json:"instance"`
	Decision         Decision                    `json:"decision"`
}

type TerminalEvidence struct {
	OrganizationID string `json:"organization_id"`
	AttemptID      string `json:"attempt_id"`
	Step           string `json:"step"`
	Outcome        string `json:"outcome"`
	Basis          string `json:"basis"`
	NextStep       string `json:"next_step,omitempty"`
	Disposition    string `json:"disposition,omitempty"`
}

const (
	LandedDisposition   = "landed"
	NoChangeDisposition = "accepted_no_change"
	StoppedDisposition  = "stopped"
)
