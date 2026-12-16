package cloudentry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/digitaldrywood/detent/internal/cloudentry/webhooks"
	"github.com/digitaldrywood/detent/internal/connector/github"
)

type githubDelivery struct {
	ID          int64     `json:"id"`
	GUID        string    `json:"guid"`
	DeliveredAt time.Time `json:"delivered_at"`
	StatusCode  int       `json:"status_code"`
	Event       string    `json:"event"`
}

func (s *Service) githubReplaySince(ctx context.Context, before time.Time) time.Time {
	if s.config.GitHubApp == nil || len(s.config.GitHubWebhookSecret) == 0 {
		return time.Time{}
	}
	pageSize := s.config.githubRouteDiscoveryPageSize
	if pageSize <= 0 {
		pageSize = githubRouteDiscoveryPageSize
	}
	var since time.Time
	cursor := ""
	for {
		page, err := s.readyOrganizationsPage(ctx, cursor, pageSize)
		if err != nil {
			s.config.Logger.Warn("read GitHub replay window", "error", err)
			return time.Time{}
		}
		if len(page) == 0 {
			return since
		}
		for _, organization := range page {
			if ctx.Err() != nil {
				return time.Time{}
			}
			cutoff := before.UTC()
			status, raw, err := s.serviceCall(ctx, organization, "/internal/v1/github/receipt", struct {
				Before *time.Time `json:"before,omitempty"`
			}{Before: &cutoff}, nil)
			if err == nil && status != http.StatusOK {
				err = fmt.Errorf("tenant GitHub receipt returned %d", status)
			}
			var receipt struct {
				ReceivedAt *time.Time `json:"received_at"`
			}
			if err == nil {
				err = json.Unmarshal(raw, &receipt)
			}
			if err != nil {
				s.config.Logger.Warn("read GitHub replay window", "organization", organization.ID, "error", err)
				return time.Time{}
			}
			if receipt.ReceivedAt != nil && receipt.ReceivedAt.After(since) {
				since = *receipt.ReceivedAt
			}
		}
		if len(page) < pageSize {
			return since
		}
		cursor = page[len(page)-1].ID
	}
}

func (s *Service) replayGitHubDeliveries(ctx context.Context, since, before time.Time) {
	if s.config.GitHubApp == nil || len(s.config.GitHubWebhookSecret) == 0 {
		return
	}
	var count int
	var err error
	if !since.IsZero() && since.Before(before) {
		count, err = s.requestGitHubRedeliveries(ctx, since, before)
	}
	if err != nil {
		s.config.Logger.Warn("replay GitHub App deliveries", "requested", count, "since", since, "before", before, "error", err)
		return
	}
	s.config.Logger.Info("replay GitHub App deliveries", "requested", count, "since", since, "before", before)
}

func (s *Service) replayGitHubOverflowDeliveries(ctx context.Context, organization Organization, req webhooks.OverflowReplayRequest) error {
	if !req.FullWindow && len(req.DeliveryGUIDs) == 0 {
		return nil
	}
	if s.config.GitHubApp == nil || len(s.config.GitHubWebhookSecret) == 0 {
		return errors.New("GitHub App overflow replay is not configured")
	}
	if req.Since.IsZero() {
		return errors.New("GitHub overflow replay window is missing start time")
	}
	start := req.Since.UTC().Truncate(time.Second)
	end := req.Before.UTC().Truncate(time.Second).Add(time.Second)
	if !start.Before(end) {
		return errors.New("GitHub overflow replay window is empty")
	}
	var targetGUIDs map[string]struct{}
	if !req.FullWindow {
		targetGUIDs = make(map[string]struct{}, len(req.DeliveryGUIDs))
		for _, guid := range req.DeliveryGUIDs {
			if guid != "" {
				targetGUIDs[guid] = struct{}{}
			}
		}
		if len(targetGUIDs) == 0 {
			return nil
		}
	}
	count, err := s.requestGitHubRedeliveriesFiltered(ctx, start, end, targetGUIDs, req.FullWindow)
	if err != nil {
		return err
	}
	s.config.Logger.Info("replay overflow GitHub App deliveries", "organization", organization.ID, "requested", count, "full_window", req.FullWindow, "since", start, "before", end)
	return nil
}

func (s *Service) requestGitHubRedeliveries(ctx context.Context, since, before time.Time) (int, error) {
	return s.requestGitHubRedeliveriesFiltered(ctx, since, before, nil, false)
}

func (s *Service) requestGitHubRedeliveriesFiltered(ctx context.Context, since, before time.Time, targetGUIDs map[string]struct{}, includeAll bool) (int, error) {
	token, err := github.NewAppTokenSource(*s.config.GitHubApp)
	if err != nil {
		return 0, err
	}
	client, err := github.NewClient(github.ClientConfig{Endpoint: s.config.GitHubApp.Endpoint, TokenSource: token, HTTPClient: s.config.GitHubApp.HTTPClient, DisableConditionalRequests: true, Logger: s.config.Logger})
	if err != nil {
		return 0, err
	}
	latest := make(map[string]githubDelivery)
	for path := "/app/hook/deliveries?per_page=100"; path != ""; {
		var page []githubDelivery
		path, err = client.RESTPage(ctx, path, &page)
		if err != nil {
			return 0, err
		}
		pastWindow := false
		for _, delivery := range page {
			if delivery.DeliveredAt.Before(since) {
				pastWindow = true
				continue
			}
			if !delivery.DeliveredAt.Before(before) || delivery.GUID == "" || delivery.ID <= 0 {
				continue
			}
			if targetGUIDs != nil {
				if _, ok := targetGUIDs[delivery.GUID]; !ok {
					continue
				}
			}
			previous, ok := latest[delivery.GUID]
			if !ok || delivery.DeliveredAt.After(previous.DeliveredAt) || delivery.DeliveredAt.Equal(previous.DeliveredAt) && delivery.ID > previous.ID {
				latest[delivery.GUID] = delivery
			}
		}
		if pastWindow {
			break
		}
	}
	deliveries := make([]int64, 0, len(latest))
	for _, delivery := range latest {
		if targetGUIDs != nil || includeAll {
			deliveries = append(deliveries, delivery.ID)
			continue
		}
		if (delivery.Event == "issues" || delivery.Event == "issue_comment") && (delivery.StatusCode < 200 || delivery.StatusCode >= 300) {
			deliveries = append(deliveries, delivery.ID)
		}
	}
	slices.Sort(deliveries)
	count := 0
	for _, id := range deliveries {
		if err := client.REST(ctx, http.MethodPost, "/app/hook/deliveries/"+strconv.FormatInt(id, 10)+"/attempts", nil, nil); err != nil {
			return count, err
		}
		count++
	}
	if targetGUIDs != nil && len(latest) < len(targetGUIDs) {
		return count, fmt.Errorf("replay overflow GitHub deliveries: found %d of %d requested deliveries", len(latest), len(targetGUIDs))
	}
	if includeAll && len(deliveries) == 0 {
		return count, errors.New("replay overflow GitHub deliveries: no deliveries found in overflow window")
	}
	return count, nil
}
