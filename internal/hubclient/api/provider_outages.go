package api

import (
	"context"
	"net/http"

	"github.com/digitaldrywood/detent/internal/tracker"
)

func (c *NativeClient) ListProviderOutages(ctx context.Context) (tracker.ProviderOutageList, error) {
	var list tracker.ProviderOutageList
	if err := c.client.request(ctx, http.MethodGet, c.base()+"/provider-outages", nil, &list); err != nil {
		return tracker.ProviderOutageList{}, err
	}
	return list, nil
}

func (c *NativeClient) MutateProviderOutage(ctx context.Context, mutation tracker.ProviderOutageMutation) (tracker.ProviderOutageMutationResponse, error) {
	var response tracker.ProviderOutageMutationResponse
	if err := c.client.request(ctx, http.MethodPost, c.base()+"/provider-outages", mutation, &response); err != nil {
		return tracker.ProviderOutageMutationResponse{}, err
	}
	return response, nil
}
