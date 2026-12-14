package runner

import "github.com/digitaldrywood/detent/internal/runner/evidence"

type (
	ValidationEvidence          = evidence.ValidationEvidence
	ValidationEvidenceExecution = evidence.ValidationEvidenceExecution
)

var (
	workspaceEvidenceSource = evidence.WorkspaceEvidenceSource
	validationScreenshots   = evidence.ValidationScreenshots
)
