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
	if recoveryReadOmits(recovery.Read, "discussion") {
		const maxCommentPages = 50
		if err := hydrateOmittedDiscussion(ctx, &recovery, maxCommentPages, func(ctx context.Context, cursor string) (tracker.Page[tracker.NativeComment], error) {
			return e.claim.source.NativeClient().Comments(ctx, e.claim.lease.WorkItemID, cursor)
		}); err != nil {
			return tracker.NativeRecovery{}, err
		}
	}
	e.mu.Lock()
	issueCopy := recovery.Issue
	e.stepIssue = &issueCopy
	if recovery.ChangeDetail != nil {
		detailCopy := *recovery.ChangeDetail
		e.stepReviews = &detailCopy
	}
	if recovery.Discussion != nil {
		e.stepDiscussion = slices.Clone(recovery.Discussion)
	}
	e.mu.Unlock()
	return recovery, nil
}

func hydrateOmittedDiscussion(ctx context.Context, recovery *tracker.NativeRecovery, maxPages int, fetch func(context.Context, string) (tracker.Page[tracker.NativeComment], error)) error {
	var discussion []tracker.NativeComment
	cursor := ""
	complete := false
	for range maxPages {
		page, err := fetch(ctx, cursor)
		if err != nil {
			return err
		}
		discussion = append(discussion, page.Items...)
		if page.NextCursor == "" {
			complete = true
			break
		}
		if page.NextCursor == cursor {
			break
		}
		cursor = page.NextCursor
	}
	recovery.Discussion = discussion
	if complete {
		stripRecoveryReadOmitted(recovery.Read, "discussion")
	}
	return nil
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
