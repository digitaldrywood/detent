package runner

import (
	"context"

	"github.com/digitaldrywood/detent/internal/workspace"
)

func (r *Runner) BlockedRecoveryWorkspace(ctx context.Context, req RunRequest) (present, changed bool) {
	reader, ok := r.workspaceSnapshot().(workspace.IssueRecoveryStateProvider)
	if !ok {
		return false, false
	}
	issue, known := req.workspaceTarget(ctx, r.projectID)
	if !known {
		return false, false
	}
	recovery, err := reader.IssueRecoveryState(ctx, issue)
	if err != nil {
		return false, false
	}
	return true, recovery.DiffStat.Files > 0 || recovery.UnpushedCommits > 0
}
