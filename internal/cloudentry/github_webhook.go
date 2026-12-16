package cloudentry

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/cloudentry/platformstore"
	"github.com/digitaldrywood/detent/internal/cloudentry/webhooks"
)

const (
	deferredWebhookObjectPrefix  = "platform/github-webhooks/deferred/"
	deferredObjectCleanupTimeout = 5 * time.Second
)

type deferredWebhookRepository interface {
	ListGitHubWebhookUnresolvedOrgs(ctx context.Context) ([]platformstore.GitHubWebhookUnresolvedOrg, error)
	GetGitHubWebhookUnresolvedOrg(ctx context.Context, orgID string) (platformstore.GitHubWebhookUnresolvedOrg, bool, error)
	MarkGitHubWebhookOrgUnresolved(ctx context.Context, orgID string, sinceSeq int64) (platformstore.GitHubWebhookUnresolvedOrg, error)
	DeleteGitHubWebhookUnresolvedOrg(ctx context.Context, orgID string) error
	MaxGitHubWebhookDeferredSeq(ctx context.Context) (int64, error)
	RecordGitHubWebhookDeferredDelivery(ctx context.Context, delivery platformstore.GitHubWebhookDeferredDelivery, deliveredOrgIDs []string, ensureUnresolved []platformstore.GitHubWebhookUnresolvedEnsure) (int64, error)
	GetGitHubWebhookDeferredDeliverySeqByObjectKey(ctx context.Context, objectKey string) (int64, bool, error)
	ListGitHubWebhookDeferredDeliveriesForOrg(ctx context.Context, orgID string, afterSeq, throughSeq int64, repositories []string, limit int) ([]platformstore.GitHubWebhookDeferredDelivery, error)
	MarkGitHubWebhookDeferredDelivered(ctx context.Context, deliverySeq int64, orgID string) error
	CompleteGitHubWebhookUnresolvedOrg(ctx context.Context, orgID string, expectedEventSeq, advanceSinceSeq int64) (bool, error)
	PruneGitHubWebhookDeferredDeliveries(ctx context.Context, cursor platformstore.GitHubWebhookPruneCursor, limit int) (platformstore.GitHubWebhookPruneResult, error)
}

type platformDeferredWebhookStore struct {
	repo   deferredWebhookRepository
	blobs  attachment.Storage
	logger *slog.Logger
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

func (s platformDeferredWebhookStore) MarkUnresolved(ctx context.Context, orgID string, sinceSeq int64) (webhooks.UnresolvedOrg, error) {
	item, err := s.repo.MarkGitHubWebhookOrgUnresolved(ctx, orgID, sinceSeq)
	if err != nil {
		return webhooks.UnresolvedOrg{}, err
	}
	return webhooks.UnresolvedOrg{
		OrganizationID: item.OrganizationID,
		SinceSeq:       item.SinceSeq,
		EventSeq:       item.EventSeq,
	}, nil
}

func (s platformDeferredWebhookStore) DeleteUnresolved(ctx context.Context, orgID string) error {
	return s.repo.DeleteGitHubWebhookUnresolvedOrg(ctx, orgID)
}

func (s platformDeferredWebhookStore) MaxDeferredSeq(ctx context.Context) (int64, error) {
	return s.repo.MaxGitHubWebhookDeferredSeq(ctx)
}

func newDeferredWebhookObjectKey() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate deferred webhook object key: %w", err)
	}
	return deferredWebhookObjectPrefix + hex.EncodeToString(raw[:]) + ".json", nil
}

func (s platformDeferredWebhookStore) RecordDeferred(ctx context.Context, delivery webhooks.DeferredDelivery, deliveredOrgIDs []string, ensureUnresolved []webhooks.UnresolvedEnsure) (int64, error) {
	objectKey, err := newDeferredWebhookObjectKey()
	if err != nil {
		return 0, err
	}
	sum := sha256.Sum256(delivery.Payload)
	digest := hex.EncodeToString(sum[:])
	if err := s.blobs.Put(ctx, objectKey, bytes.NewReader(delivery.Payload), int64(len(delivery.Payload)), "application/json", digest); err != nil {
		return 0, fmt.Errorf("store deferred webhook payload: %w", err)
	}
	ensured := make([]platformstore.GitHubWebhookUnresolvedEnsure, 0, len(ensureUnresolved))
	for _, item := range ensureUnresolved {
		ensured = append(ensured, platformstore.GitHubWebhookUnresolvedEnsure{
			OrganizationID: item.OrganizationID,
			HasSinceSeq:    item.HasSinceSeq,
			SinceSeq:       item.SinceSeq,
		})
	}
	seq, err := s.repo.RecordGitHubWebhookDeferredDelivery(ctx, platformstore.GitHubWebhookDeferredDelivery{
		DeliveryID:       delivery.DeliveryID,
		Repository:       delivery.Repository,
		Path:             delivery.Path,
		PayloadObjectKey: objectKey,
		PayloadSHA256:    digest,
		PayloadBytes:     int64(len(delivery.Payload)),
		ReceivedAt:       delivery.ReceivedAt,
	}, deliveredOrgIDs, ensured)
	if err != nil {
		if errors.Is(err, platformstore.ErrCommitOutcomeUncertain) {
			reconcileCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deferredObjectCleanupTimeout)
			committedSeq, found, lookupErr := s.repo.GetGitHubWebhookDeferredDeliverySeqByObjectKey(reconcileCtx, objectKey)
			cancel()
			if lookupErr == nil && found {
				return committedSeq, nil
			}
			if lookupErr != nil && s.logger != nil {
				s.logger.Warn("reconcile uncertain deferred webhook commit", "object_key", objectKey, "error", lookupErr)
			}
			return 0, err
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deferredObjectCleanupTimeout)
		if delErr := s.blobs.Delete(cleanupCtx, objectKey); delErr != nil && s.logger != nil {
			s.logger.Warn("clean up orphaned deferred webhook payload", "object_key", objectKey, "error", delErr)
		}
		cancel()
		return 0, err
	}
	return seq, nil
}

func (s platformDeferredWebhookStore) ListDeferredForOrg(ctx context.Context, orgID string, afterSeq, throughSeq int64, repositories []string, limit int) ([]webhooks.DeferredDelivery, error) {
	items, err := s.repo.ListGitHubWebhookDeferredDeliveriesForOrg(ctx, orgID, afterSeq, throughSeq, repositories, limit)
	if err != nil {
		return nil, err
	}
	out := make([]webhooks.DeferredDelivery, 0, len(items))
	for _, item := range items {
		rc, err := s.blobs.Open(ctx, item.PayloadObjectKey)
		if err != nil {
			return nil, fmt.Errorf("open deferred webhook payload %d: %w", item.Seq, err)
		}
		payload, readErr := io.ReadAll(io.LimitReader(rc, cloudassert.MaxBodyBytes+1))
		closeErr := rc.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read deferred webhook payload %d: %w", item.Seq, readErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close deferred webhook payload %d: %w", item.Seq, closeErr)
		}
		if int64(len(payload)) != item.PayloadBytes {
			return nil, fmt.Errorf("deferred webhook payload %d size mismatch", item.Seq)
		}
		sum := sha256.Sum256(payload)
		if hex.EncodeToString(sum[:]) != item.PayloadSHA256 {
			return nil, fmt.Errorf("deferred webhook payload %d digest mismatch", item.Seq)
		}
		out = append(out, webhooks.DeferredDelivery{
			Seq:        item.Seq,
			DeliveryID: item.DeliveryID,
			Repository: item.Repository,
			Path:       item.Path,
			Payload:    payload,
			ReceivedAt: item.ReceivedAt,
		})
	}
	return out, nil
}

func (s platformDeferredWebhookStore) MarkDeferredDelivered(ctx context.Context, deliverySeq int64, orgID string) error {
	return s.repo.MarkGitHubWebhookDeferredDelivered(ctx, deliverySeq, orgID)
}

func (s platformDeferredWebhookStore) CompleteUnresolved(ctx context.Context, orgID string, expectedEventSeq, advanceSinceSeq int64) (bool, error) {
	return s.repo.CompleteGitHubWebhookUnresolvedOrg(ctx, orgID, expectedEventSeq, advanceSinceSeq)
}

func (s platformDeferredWebhookStore) PruneDeferred(ctx context.Context, cursor webhooks.PruneCursor, limit int) (webhooks.PruneResult, error) {
	result, err := s.repo.PruneGitHubWebhookDeferredDeliveries(ctx, platformstore.GitHubWebhookPruneCursor{
		AfterDeliverySeq: cursor.AfterDeliverySeq,
		AfterOrgID:       cursor.AfterOrgID,
	}, limit)
	if err != nil {
		return webhooks.PruneResult{}, err
	}
	for _, key := range result.DeletedObjectKeys {
		if delErr := s.blobs.Delete(ctx, key); delErr != nil && s.logger != nil {
			s.logger.Warn("delete pruned deferred webhook payload", "object_key", key, "error", delErr)
		}
	}
	return webhooks.PruneResult{
		Deleted: int64(len(result.DeletedObjectKeys)),
		NextCursor: webhooks.PruneCursor{
			AfterDeliverySeq: result.NextCursor.AfterDeliverySeq,
			AfterOrgID:       result.NextCursor.AfterOrgID,
		},
		HasMore: result.HasMore,
	}, nil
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
		var pendingReplay []Organization
		for {
			pendingReplay = append(pendingReplay, s.githubWebhooks.DiscoverOrganizations(ctx, page)...)
			if ctx.Err() != nil {
				return
			}
			if len(page) < pageSize {
				s.githubWebhooks.FinishDiscovery()
				break
			}
			cursor := page[len(page)-1].ID
			doneDiscovery := false
			for {
				nextPage, err := s.readyOrganizationsPage(ctx, cursor, pageSize)
				if err == nil {
					retryDelay = githubRouteDiscoveryRetryInitial
					if len(nextPage) == 0 {
						s.githubWebhooks.FinishDiscovery()
						doneDiscovery = true
						break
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
			if doneDiscovery {
				break
			}
		}
		if len(pendingReplay) != 0 {
			s.githubWebhooks.RecoverDeferred(ctx, pendingReplay)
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

func (s *Service) forgetGitHubRoutes(ctx context.Context, organizationID string) {
	if len(s.config.GitHubWebhookSecret) == 0 || s.githubWebhooks == nil {
		return
	}
	s.githubWebhooks.ForgetOrganization(ctx, organizationID)
}

func (s *Service) scheduleDeferredWebhookPrune() {
	if len(s.config.GitHubWebhookSecret) == 0 || s.githubWebhooks == nil {
		return
	}
	s.routeRefreshMu.Lock()
	if s.routeRefreshClosed || s.deferredPruneRunning {
		s.routeRefreshMu.Unlock()
		return
	}
	if s.routeRefreshStop == nil {
		s.routeRefreshStop = make(chan struct{})
	}
	stop := s.routeRefreshStop
	s.deferredPruneRunning = true
	s.routeRefreshWG.Add(1)
	s.routeRefreshMu.Unlock()

	go func() {
		defer s.routeRefreshWG.Done()
		defer func() {
			s.routeRefreshMu.Lock()
			s.deferredPruneRunning = false
			s.routeRefreshMu.Unlock()
		}()
		ctx, cancel := context.WithCancel(entryBackground(context.Background()))
		done := make(chan struct{})
		watcherDone := make(chan struct{})
		go func() {
			defer close(watcherDone)
			select {
			case <-stop:
				cancel()
			case <-done:
			}
		}()
		s.githubWebhooks.PruneDeferred(ctx)
		close(done)
		<-watcherDone
		cancel()
	}()
}

func (s *Service) enqueueGitHubRouteRefresh(organization Organization) {
	if len(s.config.GitHubWebhookSecret) == 0 {
		return
	}
	s.routeRefreshMu.Lock()
	if s.routeRefreshClosed {
		s.routeRefreshMu.Unlock()
		return
	}
	if _, inFlight := s.routeRefreshInFlight[organization.ID]; inFlight {
		if s.routeRefreshDirty == nil {
			s.routeRefreshDirty = make(map[string]Organization)
		}
		_, alreadyDirty := s.routeRefreshDirty[organization.ID]
		s.routeRefreshDirty[organization.ID] = organization
		s.routeRefreshMu.Unlock()
		if !alreadyDirty {
			s.githubWebhooks.MarkUnresolved(entryBackground(context.Background()), organization.ID)
		}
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
	if len(s.routeRefreshQueued) >= maxQueuedGitHubRouteRefreshes {
		s.githubWebhooks.MarkUnavailable(organization.ID)
		s.routeRefreshMu.Unlock()
		s.githubWebhooks.MarkUnresolved(entryBackground(context.Background()), organization.ID)
		s.config.Logger.Warn("shared entry GitHub route refresh queue full; marking organization unavailable", "organization", organization.ID)
		return
	}
	if s.routeRefreshStop == nil {
		s.routeRefreshStop = make(chan struct{})
	}
	stop := s.routeRefreshStop
	s.routeRefreshQueued[organization.ID] = organization
	s.routeRefreshMu.Unlock()

	s.githubWebhooks.MarkUnresolved(entryBackground(context.Background()), organization.ID)

	s.routeRefreshMu.Lock()
	if s.routeRefreshClosed {
		s.routeRefreshMu.Unlock()
		return
	}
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
					if len(s.routeRefreshQueued) >= maxQueuedGitHubRouteRefreshes {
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

func mayMutateGitHubRepositories(request *http.Request, requestBody []byte) bool {
	if request.Method == http.MethodGet || request.Method == http.MethodHead {
		return false
	}
	path := request.URL.Path
	if strings.HasSuffix(path, "/integration/repository") ||
		strings.HasSuffix(path, "/onboarding/repository") ||
		strings.HasSuffix(path, "/integration") ||
		strings.HasSuffix(path, "/onboarding") ||
		strings.HasSuffix(path, "/onboarding/integration") {
		return true
	}
	if _, rest, ok := strings.Cut(path, "/projects"); ok {
		if rest == "" || rest == "/" {
			return true
		}
		if trimmed, hasSlash := strings.CutPrefix(rest, "/"); hasSlash && trimmed != "" && !strings.Contains(trimmed, "/") {
			return true
		}
	}
	if !strings.HasSuffix(path, "/mcp") {
		return false
	}
	var call struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if json.Unmarshal(requestBody, &call) != nil || call.Method != "tools/call" {
		return false
	}
	switch call.Params.Name {
	case "bind_native_repository",
		"create_native_project",
		"create_hosted_project",
		"update_project_integration",
		"save_onboarding",
		"delete_project",
		"archive_project":
		return true
	default:
		return false
	}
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
