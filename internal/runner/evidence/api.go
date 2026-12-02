package evidence

import (
	"context"

	"github.com/digitaldrywood/detent/internal/tracker"
)

func WorkspaceEvidenceSource(directory string) func(context.Context, string) (ValidationEvidence, error) {
	return workspaceEvidenceSource(directory)
}

func ValidationScreenshots(directory string, files []tracker.AttemptDiffFile) ([]ValidationEvidence, error) {
	return validationScreenshots(directory, files)
}
