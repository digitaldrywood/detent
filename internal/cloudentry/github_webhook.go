package cloudentry

import (
	"context"
	"time"
)

const (
	githubRouteDiscoveryPageSize        = 16
	githubRouteDiscoveryRetryInitial    = time.Second
	githubRouteDiscoveryRetryMaxBackoff = 30 * time.Second
	githubRouteRefreshTimeout           = 15 * time.Second
)

func (s *Service) waitGitHubRouteDiscoveryRetry(ctx context.Context, delay time.Duration) error {
	if s.config.githubRouteDiscoveryRetry != nil {
		return s.config.githubRouteDiscoveryRetry(ctx, delay)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s *Service) startGitHubRouteDiscovery(parent context.Context) error {
	if len(s.config.GitHubWebhookSecret) == 0 {
		return nil
	}
	pageSize := s.config.githubRouteDiscoveryPageSize
	if pageSize <= 0 {
		pageSize = githubRouteDiscoveryPageSize
	}
	firstPage, err := s.readyOrganizationsPage(parent, "", pageSize)
	if err != nil {
		return err
	}
	if len(firstPage) == 0 {
		return nil
	}
	s.githubWebhooks.BeginDiscovery()
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	ctx = entryBackground(ctx)
	s.stopWebhookDiscovery = cancel
	s.webhookDiscoveryDone = make(chan struct{})
	go func() {
		defer close(s.webhookDiscoveryDone)
		page := firstPage
		retryDelay := githubRouteDiscoveryRetryInitial
		for {
			s.githubWebhooks.DiscoverOrganizations(ctx, page)
			if ctx.Err() != nil {
				return
			}
			if len(page) < pageSize {
				s.githubWebhooks.FinishDiscovery()
				return
			}
			cursor := page[len(page)-1].ID
			for {
				nextPage, err := s.readyOrganizationsPage(ctx, cursor, pageSize)
				if err == nil {
					retryDelay = githubRouteDiscoveryRetryInitial
					if len(nextPage) == 0 {
						s.githubWebhooks.FinishDiscovery()
						return
					}
					page = nextPage
					break
				}
				if ctx.Err() != nil {
					return
				}
				s.config.Logger.Warn("page tenant GitHub repository bindings", "error", err)
				if err := s.waitGitHubRouteDiscoveryRetry(ctx, retryDelay); err != nil {
					return
				}
				retryDelay = min(retryDelay*2, githubRouteDiscoveryRetryMaxBackoff)
			}
		}
	}()
	return nil
}

func (s *Service) refreshGitHubRoutes(ctx context.Context, organization Organization) error {
	if len(s.config.GitHubWebhookSecret) == 0 {
		return nil
	}
	return s.githubWebhooks.Refresh(ctx, organization)
}
