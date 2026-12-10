package dispatch

import (
	"context"
	"errors"
	"fmt"

	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Scheduler) ListProviderOutages(ctx context.Context, projectID string) (tracker.ProviderOutageList, error) {
	source := s.nativeProject(projectID)
	if source == nil || source.NativeClient() == nil {
		return tracker.ProviderOutageList{}, fmt.Errorf("list provider outages: project %q has no native Hub connection", projectID)
	}
	return source.NativeClient().ListProviderOutages(ctx)
}

func (s *Scheduler) MutateProviderOutage(ctx context.Context, projectID string, mutation tracker.ProviderOutageMutation) (tracker.ProviderOutageMutationResponse, error) {
	source := s.nativeProject(projectID)
	if source == nil || source.NativeClient() == nil {
		return tracker.ProviderOutageMutationResponse{}, fmt.Errorf("mutate provider outage: project %q has no native Hub connection", projectID)
	}
	return source.NativeClient().MutateProviderOutage(ctx, mutation)
}

func IsProviderOutageProbeConflict(err error) bool {
	var failure *APIError
	return errors.As(err, &failure) && failure != nil && failure.Code == "provider_capacity"
}
