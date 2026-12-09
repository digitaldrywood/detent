package dispatch

import (
	"context"
	"errors"

	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Scheduler) ListProviderOutages(ctx context.Context, projectID string) (tracker.ProviderOutageList, error) {
	source := s.nativeProject(projectID)
	if source == nil {
		return tracker.ProviderOutageList{}, nil
	}
	return source.NativeClient().ListProviderOutages(ctx)
}

func (s *Scheduler) MutateProviderOutage(ctx context.Context, projectID string, mutation tracker.ProviderOutageMutation) (tracker.ProviderOutageMutationResponse, error) {
	source := s.nativeProject(projectID)
	if source == nil {
		return tracker.ProviderOutageMutationResponse{}, nil
	}
	return source.NativeClient().MutateProviderOutage(ctx, mutation)
}

func IsProviderOutageProbeConflict(err error) bool {
	var failure *APIError
	return errors.As(err, &failure) && failure != nil && failure.Code == "provider_capacity"
}
