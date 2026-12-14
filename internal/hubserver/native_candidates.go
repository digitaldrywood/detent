package hubserver

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/claimapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) nativeClaimAnsweredExclusion(_ context.Context, _ hubscope.NativeScope, plan hubrecords.NativeClaimPlan, _ time.Time) (*tracker.NativeAnsweredExclusion, bool, error) {
	if !claimapi.NativeClaimDispatchSatisfied(plan) {
		return nil, false, nil
	}
	kind := *plan.LatestAttempt.ClaimDisposition
	if kind == "" {
		kind = "landed"
	}
	return &tracker.NativeAnsweredExclusion{Kind: kind, AttemptID: plan.LatestAttempt.ID}, true, nil
}
