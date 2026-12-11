package nativechange

import (
	"slices"

	"github.com/digitaldrywood/detent/internal/workpad"
)

func (e *nativeExecution) publicationOutcome() string {
	if !e.ownsIssueCompletion() || e.preparedOutcome != "succeeded" {
		return ""
	}
	if d := e.preparedDisposition; d != nil && d.Status == workpad.StatusComplete && !d.Blockers && !d.HumanAction {
		return d.FinalSummary
	}
	return ""
}

func (e *nativeExecution) uploadedEvidenceIDs() []string {
	if !e.ownsIssueCompletion() || e.preparedOutcome != "succeeded" {
		return nil
	}
	return mergeEvidenceIDs(nil, e.uploadedEvidence)
}

func mergeEvidenceIDs(previous, supplied []string) []string {
	ids := append(slices.Clone(previous), supplied...)
	slices.Sort(ids)
	return slices.Compact(ids)
}
