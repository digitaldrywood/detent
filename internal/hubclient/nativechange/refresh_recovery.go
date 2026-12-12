package nativechange

import (
	"context"
	"slices"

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
	recovery.Lease = e.claim.lease
	needDetail := recovery.ChangeDetail == nil || recoveryReadOmits(recovery.Read, "change_detail.discussion", "change_detail.reviews")
	if needDetail && recovery.Change != nil && recovery.Change.ChangeID != "" {
		detail, err := e.claim.source.NativeClient().RuntimeChange(ctx, e.claim.lease.WorkItemID, recovery.Change.ChangeID)
		if err != nil {
			return tracker.NativeRecovery{}, err
		}
		recovery.ChangeDetail = &detail
		stripRecoveryReadOmitted(recovery.Read, "change_detail.discussion", "change_detail.reviews")
	}
	return recovery, nil
}

func recoveryReadOmits(read *tracker.NativeRecoveryRead, keys ...string) bool {
	if read == nil {
		return false
	}
	for _, key := range keys {
		if slices.Contains(read.Omitted, key) {
			return true
		}
	}
	return false
}

func stripRecoveryReadOmitted(read *tracker.NativeRecoveryRead, keys ...string) {
	if read == nil || len(read.Omitted) == 0 {
		return
	}
	filtered := read.Omitted[:0]
	for _, item := range read.Omitted {
		if slices.Contains(keys, item) {
			continue
		}
		filtered = append(filtered, item)
	}
	read.Omitted = filtered
}
