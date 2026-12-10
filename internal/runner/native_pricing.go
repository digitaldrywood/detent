package runner

import (
	"context"
	"strings"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/runner/approvedinputs"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type projectSourceProvider interface {
	ProjectSourcePath() string
}

func approvedInputRepository(backend workspace.Backend, workflow config.Workflow, fallback string) string {
	if source, ok := backend.(projectSourceProvider); ok {
		if path := strings.TrimSpace(source.ProjectSourcePath()); path != "" {
			return path
		}
	}
	if path := strings.TrimSpace(workflow.Config.Workspace.SourceRoot); path != "" {
		return path
	}
	return strings.TrimSpace(fallback)
}

func withNativePricing(ctx context.Context, workflow config.Workflow, backend workspace.Backend, checkout string) (context.Context, error) {
	if workflow.Config.Tracker.Kind != config.TrackerHubNative || approvedinputs.PricingFromContext(ctx) != nil {
		return ctx, nil
	}
	repository := approvedInputRepository(backend, workflow, checkout)
	pricing, err := approvedinputs.ResolvePricing(ctx, repository, workflow)
	if err != nil {
		return ctx, err
	}
	return approvedinputs.WithPricing(ctx, pricing), nil
}
