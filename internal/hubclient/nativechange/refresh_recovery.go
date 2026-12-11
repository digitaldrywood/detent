package nativechange

import (
	"context"

	"github.com/digitaldrywood/detent/internal/tracker"
)

func (e *nativeExecution) RefreshRecovery(ctx context.Context) (tracker.NativeRecovery, error) {
	if err := e.Validate(ctx); err != nil {
		return tracker.NativeRecovery{}, err
	}
	recovery, err := e.claim.source.NativeClient().Recovery(ctx, e.claim.lease.WorkItemID)
	if err != nil {
		return tracker.NativeRecovery{}, err
	}
	if recovery.ChangeDetail == nil && recovery.Change != nil && recovery.Change.ChangeID != "" {
		if detail, detailErr := e.claim.source.NativeClient().RuntimeChange(ctx, e.claim.lease.WorkItemID, recovery.Change.ChangeID); detailErr == nil {
			recovery.ChangeDetail = &detail
		}
	}
	return recovery, nil
}
