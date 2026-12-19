package nativechange

import (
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

func mergeEvidenceIDs(previous, supplied []string) []string {
	if len(previous) == 0 && len(supplied) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(previous)+len(supplied))
	ids := make([]string, 0, len(previous)+len(supplied))
	for _, list := range [][]string{previous, supplied} {
		for _, id := range list {
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids
}
