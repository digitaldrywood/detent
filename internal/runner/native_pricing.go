package runner

import (
	"context"
	"strings"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/runner/approvedinputs"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func withNativePricing(ctx context.Context, workflow config.Workflow, backend workspace.Backend, checkout string) (context.Context, error) {
	if workflow.Config.Tracker.Kind != config.TrackerHubNative || approvedinputs.PricingFromContext(ctx) != nil {
		return ctx, nil
	}
	repository := strings.TrimSpace(checkout)
	if repository == "" {
		if source, ok := backend.(*workspace.LocalGit); ok {
			repository = source.ProjectSourcePath()
		}
	}
	pricing, err := approvedinputs.ResolvePricing(ctx, repository, workflow)
	if err != nil {
		return ctx, err
	}
	return approvedinputs.WithPricing(ctx, pricing), nil
}
