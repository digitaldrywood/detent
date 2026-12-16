package cloudentry

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/cloudentry/platformstore"
	"github.com/digitaldrywood/detent/internal/cloudentry/webhooks"
)

type platformDeferredWebhookStore struct {
	repo *platformstore.Repository
}

func (s platformDeferredWebhookStore) ListUnresolved(ctx context.Context) ([]webhooks.UnresolvedOrg, error) {
	items, err := s.repo.ListGitHubWebhookUnresolvedOrgs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]webhooks.UnresolvedOrg, len(items))
	for i, item := range items {
		out[i] = webhooks.UnresolvedOrg{
			OrganizationID: item.OrganizationID,
			SinceSeq:       item.SinceSeq,
			EventSeq:       item.EventSeq,
		}
	}
	return out, nil
}

func (s platformDeferredWebhookStore) GetUnresolved(ctx context.Context, orgID string) (webhooks.UnresolvedOrg, bool, error) {
	item, found, err := s.repo.GetGitHubWebhookUnresolvedOrg(ctx, orgID)
	if err != nil || !found {
		return webhooks.UnresolvedOrg{}, found, err
	}
	return webhooks.UnresolvedOrg{
		OrganizationID: item.OrganizationID,
		SinceSeq:       item.SinceSeq,
		EventSeq:       item.EventSeq,
	}, true, nil
}

func (s platformDeferredWebhookStore) MarkUnresolved(ctx context.Context, orgID string) (webhooks.UnresolvedOrg, error) {
	item, err := s.repo.MarkGitHubWebhookOrgUnresolved(ctx, orgID)
	if err != nil {
		return webhooks.UnresolvedOrg{}, err
	}
	return webhooks.UnresolvedOrg{
		OrganizationID: item.OrganizationID,
		SinceSeq:       item.SinceSeq,
		EventSeq:       item.EventSeq,
	}, nil
}

func (s platformDeferredWebhookStore) MaxDeferredSeq(ctx context.Context) (int64, error) {
	return s.repo.MaxGitHubWebhookDeferredSeq(ctx)
}

func (s platformDeferredWebhookStore) RecordDeferred(ctx context.Context, delivery webhooks.DeferredDelivery, deliveredOrgIDs []string) (int64, error) {
	return s.repo.RecordGitHubWebhookDeferredDelivery(ctx, platformstore.GitHubWebhookDeferredDelivery{
		DeliveryID: delivery.DeliveryID,
		Repository: delivery.Repository,
		Path:       delivery.Path,
		Payload:    delivery.Payload,
		ReceivedAt: delivery.ReceivedAt,
	}, deliveredOrgIDs)
}

func (s platformDeferredWebhookStore) ListDeferredForOrg(ctx context.Context, orgID string, afterSeq, throughSeq int64, repositories []string, limit int) ([]webhooks.DeferredDelivery, error) {
	items, err := s.repo.ListGitHubWebhookDeferredDeliveriesForOrg(ctx, orgID, afterSeq, throughSeq, repositories, limit)
	if err != nil {
		return nil, err
	}
	out := make([]webhooks.DeferredDelivery, len(items))
	for i, item := range items {
		out[i] = webhooks.DeferredDelivery{
			Seq:        item.Seq,
			DeliveryID: item.DeliveryID,
			Repository: item.Repository,
			Path:       item.Path,
			Payload:    item.Payload,
			ReceivedAt: item.ReceivedAt,
		}
	}
	return out, nil
}

func (s platformDeferredWebhookStore) MarkDeferredDelivered(ctx context.Context, deliverySeq int64, orgID string) error {
	return s.repo.MarkGitHubWebhookDeferredDelivered(ctx, deliverySeq, orgID)
}

func (s platformDeferredWebhookStore) CompleteUnresolved(ctx context.Context, orgID string, expectedEventSeq, advanceSinceSeq int64) (bool, error) {
	return s.repo.CompleteGitHubWebhookUnresolvedOrg(ctx, orgID, expectedEventSeq, advanceSinceSeq)
}

func (s platformDeferredWebhookStore) PruneDeferred(ctx context.Context, limit int) (int64, error) {
	return s.repo.PruneGitHubWebhookDeferredDeliveries(ctx, limit)
}

const (
	githubRouteDiscoveryPageSize        = 16
	githubRouteDiscoveryRetryInitial    = time.Second
	githubRouteDiscoveryRetryMaxBackoff = 30 * time.Second
	githubRouteRefreshTimeout           = 15 * time.Second
	maxAsyncGitHubRouteRefreshes        = 8
	maxQueuedGitHubRouteRefreshes       = 1024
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
	if err := s.githubWebhooks.LoadUnresolved(parent); err != nil {
		return err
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

func (s *Service) refreshGitHubRoutes(ctx context.Context, organization Organization, pendingRepositories ...string) error {
	if len(s.config.GitHubWebhookSecret) == 0 {
		return nil
	}
	return s.githubWebhooks.Refresh(ctx, organization, pendingRepositories...)
}

func (s *Service) enqueueGitHubRouteRefresh(organization Organization) {
	if len(s.config.GitHubWebhookSecret) == 0 {
		return
	}
	s.routeRefreshMu.Lock()
	closed := s.routeRefreshClosed
	s.routeRefreshMu.Unlock()
	if closed {
		return
	}
	s.githubWebhooks.MarkUnresolved(entryBackground(context.Background()), organization.ID)
	s.routeRefreshMu.Lock()
	if s.routeRefreshClosed {
		s.routeRefreshMu.Unlock()
		return
	}
	if _, inFlight := s.routeRefreshInFlight[organization.ID]; inFlight {
		if s.routeRefreshDirty == nil {
			s.routeRefreshDirty = make(map[string]Organization)
		}
		s.routeRefreshDirty[organization.ID] = organization
		s.routeRefreshMu.Unlock()
		return
	}
	if s.routeRefreshQueued == nil {
		s.routeRefreshQueued = make(map[string]Organization)
	}
	if _, alreadyQueued := s.routeRefreshQueued[organization.ID]; alreadyQueued {
		s.routeRefreshQueued[organization.ID] = organization
		s.routeRefreshMu.Unlock()
		return
	}
	if len(s.routeRefreshOrder) >= maxQueuedGitHubRouteRefreshes {
		s.githubWebhooks.MarkUnavailable(organization.ID)
		s.routeRefreshMu.Unlock()
		s.config.Logger.Warn("shared entry GitHub route refresh queue full; marking organization unavailable", "organization", organization.ID)
		return
	}
	if s.routeRefreshStop == nil {
		s.routeRefreshStop = make(chan struct{})
	}
	stop := s.routeRefreshStop
	s.routeRefreshQueued[organization.ID] = organization
	s.routeRefreshOrder = append(s.routeRefreshOrder, organization.ID)
	if s.routeRefreshWorkers < maxAsyncGitHubRouteRefreshes {
		s.routeRefreshWorkers++
		s.routeRefreshWG.Add(1)
		go s.runAsyncGitHubRouteRefreshWorker(stop)
	}
	s.routeRefreshMu.Unlock()
}

func (s *Service) runAsyncGitHubRouteRefreshWorker(stop <-chan struct{}) {
	defer s.routeRefreshWG.Done()
	baseCtx, stopBase := context.WithCancel(entryBackground(context.Background()))
	workerDone := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-stop:
			stopBase()
		case <-workerDone:
		}
	}()
	defer func() {
		close(workerDone)
		<-watcherDone
		stopBase()
	}()
	for {
		s.routeRefreshMu.Lock()
		if s.routeRefreshClosed || len(s.routeRefreshOrder) == 0 {
			s.routeRefreshWorkers--
			s.routeRefreshMu.Unlock()
			return
		}
		orgID := s.routeRefreshOrder[0]
		s.routeRefreshOrder[0] = ""
		s.routeRefreshOrder = s.routeRefreshOrder[1:]
		if len(s.routeRefreshOrder) == 0 {
			s.routeRefreshOrder = nil
		}
		organization := s.routeRefreshQueued[orgID]
		delete(s.routeRefreshQueued, orgID)
		if s.routeRefreshInFlight == nil {
			s.routeRefreshInFlight = make(map[string]struct{})
		}
		s.routeRefreshInFlight[orgID] = struct{}{}
		s.routeRefreshMu.Unlock()

		refreshCtx, cancel := context.WithTimeout(baseCtx, githubRouteRefreshTimeout)
		err := s.refreshGitHubRoutes(refreshCtx, organization)
		cancel()
		if err != nil && baseCtx.Err() == nil {
			s.config.Logger.Warn("shared entry GitHub route refresh failed after proxy error", "organization", organization.ID, "error", err)
		}

		s.routeRefreshMu.Lock()
		delete(s.routeRefreshInFlight, orgID)
		if dirtyOrg, dirty := s.routeRefreshDirty[orgID]; dirty {
			delete(s.routeRefreshDirty, orgID)
			if !s.routeRefreshClosed {
				if _, alreadyQueued := s.routeRefreshQueued[orgID]; !alreadyQueued {
					if len(s.routeRefreshOrder) >= maxQueuedGitHubRouteRefreshes {
						s.githubWebhooks.MarkUnavailable(orgID)
						s.routeRefreshMu.Unlock()
						s.config.Logger.Warn("shared entry GitHub route refresh queue full; marking organization unavailable", "organization", orgID)
						continue
					}
					if s.routeRefreshQueued == nil {
						s.routeRefreshQueued = make(map[string]Organization)
					}
					s.routeRefreshQueued[orgID] = dirtyOrg
					s.routeRefreshOrder = append(s.routeRefreshOrder, orgID)
				} else {
					s.routeRefreshQueued[orgID] = dirtyOrg
				}
			}
		}
		s.routeRefreshMu.Unlock()
	}
}

func (s *Service) closeGitHubRouteRefreshes() {
	s.routeRefreshMu.Lock()
	if !s.routeRefreshClosed {
		s.routeRefreshClosed = true
		if s.routeRefreshStop != nil {
			close(s.routeRefreshStop)
		}
		s.routeRefreshQueued = nil
		s.routeRefreshDirty = nil
		s.routeRefreshOrder = nil
	}
	s.routeRefreshMu.Unlock()
	s.routeRefreshWG.Wait()
}

func requestedGitHubRepositories(request *http.Request, requestBody []byte) ([]string, bool) {
	if request.Method != http.MethodPost {
		return nil, false
	}
	path := request.URL.Path
	if strings.HasSuffix(path, "/integration/repository") || strings.HasSuffix(path, "/onboarding/repository") {
		var input struct {
			Repository string `json:"repository"`
		}
		if json.Unmarshal(requestBody, &input) == nil {
			if repository := strings.ToLower(strings.TrimSpace(input.Repository)); repository != "" {
				return []string{repository}, false
			}
		}
		return nil, false
	}
	if !strings.HasSuffix(path, "/mcp") {
		return nil, false
	}
	var call struct {
		Method string `json:"method"`
		Params struct {
			Name      string `json:"name"`
			Arguments struct {
				Input struct {
					Repository string `json:"repository"`
				} `json:"input"`
			} `json:"arguments"`
		} `json:"params"`
	}
	if json.Unmarshal(requestBody, &call) != nil || call.Method != "tools/call" || call.Params.Name != "bind_native_repository" {
		return nil, false
	}
	repository := strings.ToLower(strings.TrimSpace(call.Params.Arguments.Input.Repository))
	if repository == "" {
		return nil, false
	}
	return []string{repository}, true
}

func pendingGitHubRepositories(request *http.Request, requestBody []byte, response *http.Response) ([]string, error) {
	if response == nil || response.StatusCode >= http.StatusBadRequest {
		return nil, nil
	}
	repositories, mcpBind := requestedGitHubRepositories(request, requestBody)
	if len(repositories) == 0 || !mcpBind {
		return repositories, nil
	}
	if response.StatusCode != http.StatusOK {
		return nil, nil
	}
	const maxMCPBindInspectBytes = 1 << 20
	origBody := response.Body
	raw, err := io.ReadAll(io.LimitReader(origBody, maxMCPBindInspectBytes+1))
	if err != nil {
		_ = origBody.Close()
		return repositories, err
	}
	if len(raw) > maxMCPBindInspectBytes {
		response.Body = struct {
			io.Reader
			io.Closer
		}{
			Reader: io.MultiReader(bytes.NewReader(raw), origBody),
			Closer: origBody,
		}
		return repositories, nil
	}
	if err := origBody.Close(); err != nil {
		return repositories, err
	}
	response.Body = io.NopCloser(bytes.NewReader(raw))
	var frame struct {
		Error  json.RawMessage `json:"error"`
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &frame) != nil {
		return repositories, nil
	}
	trimmedError := bytes.TrimSpace(frame.Error)
	if (len(trimmedError) != 0 && string(trimmedError) != "null") || frame.Result.IsError {
		return nil, nil
	}
	return repositories, nil
}
