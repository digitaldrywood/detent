package cloudentry

import "context"

const githubRouteDiscoveryPageSize = 16

func (s *Service) startGitHubRouteDiscovery(parent context.Context) error {
	if len(s.config.GitHubWebhookSecret) == 0 {
		return nil
	}
	pageSize := s.config.githubRouteDiscoveryPageSize
	if pageSize <= 0 {
		pageSize = githubRouteDiscoveryPageSize
	}
	firstPage, err := s.registry.ReadyOrganizationsPage(parent, "", pageSize)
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
			nextPage, err := s.registry.ReadyOrganizationsPage(ctx, cursor, pageSize)
			if err != nil {
				s.config.Logger.Warn("page tenant GitHub repository bindings", "error", err)
				return
			}
			if len(nextPage) == 0 {
				s.githubWebhooks.FinishDiscovery()
				return
			}
			page = nextPage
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
