package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/cloudentry/tenant"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/connector/github"
)

const (
	maxPendingRepositoriesPerOrg = 64
	deferredReplayPageSize       = 64
	deferredPruneBatchSize       = 256
	maxDeferredPruneBatches      = 16
	deferredStoreTimeout         = 5 * time.Second
)

type UnresolvedOrg struct {
	OrganizationID string
	SinceSeq       int64
	EventSeq       int64
}

type DeferredDelivery struct {
	Seq        int64
	DeliveryID string
	Repository string
	Path       string
	Payload    []byte
	ReceivedAt time.Time
}

type DeferredStore interface {
	ListUnresolved(ctx context.Context) ([]UnresolvedOrg, error)
	GetUnresolved(ctx context.Context, orgID string) (UnresolvedOrg, bool, error)
	MarkUnresolved(ctx context.Context, orgID string) (UnresolvedOrg, error)
	MaxDeferredSeq(ctx context.Context) (int64, error)
	RecordDeferred(ctx context.Context, delivery DeferredDelivery, deliveredOrgIDs []string) (int64, error)
	ListDeferredForOrg(ctx context.Context, orgID string, afterSeq, throughSeq int64, repositories []string, limit int) ([]DeferredDelivery, error)
	MarkDeferredDelivered(ctx context.Context, deliverySeq int64, orgID string) error
	CompleteUnresolved(ctx context.Context, orgID string, expectedEventSeq, advanceSinceSeq int64) (bool, error)
	PruneDeferred(ctx context.Context, limit int) (int64, error)
}

type refreshBatch struct {
	done    chan struct{}
	started bool
	waiters int
	err     error
}

type orgRefresh struct {
	current *refreshBatch
	next    *refreshBatch
}

type deferredBatch struct {
	count int
	done  chan struct{}
}

type githubRoutes struct {
	mu                    sync.Mutex
	orgRefreshes          map[string]*orgRefresh
	byRepository          map[string]map[string]struct{}
	byOrganization        map[string][]string
	pendingByRepository   map[string]map[string]struct{}
	pendingByOrganization map[string]map[string]uint64
	pendingSeq            uint64
	unavailable           map[string]bool
	unresolved            map[string]bool
	deferredActive        *deferredBatch
	discoveryPending      bool
}

func (r *githubRoutes) recordPendingLocked(orgID string, pending []string) bool {
	if r.pendingByRepository == nil {
		r.pendingByRepository = make(map[string]map[string]struct{})
		r.pendingByOrganization = make(map[string]map[string]uint64)
	}
	orgPending := r.pendingByOrganization[orgID]
	if orgPending == nil {
		orgPending = make(map[string]uint64)
		r.pendingByOrganization[orgID] = orgPending
	}
	overflowed := false
	for _, repository := range pending {
		r.pendingSeq++
		seq := r.pendingSeq
		if r.pendingByRepository[repository] == nil {
			r.pendingByRepository[repository] = make(map[string]struct{})
		}
		r.pendingByRepository[repository][orgID] = struct{}{}
		orgPending[repository] = seq
		for len(orgPending) > maxPendingRepositoriesPerOrg {
			var oldestRepo string
			var oldestSeq uint64
			for repo, repoSeq := range orgPending {
				if oldestRepo == "" || repoSeq < oldestSeq {
					oldestRepo = repo
					oldestSeq = repoSeq
				}
			}
			delete(orgPending, oldestRepo)
			delete(r.pendingByRepository[oldestRepo], orgID)
			if len(r.pendingByRepository[oldestRepo]) == 0 {
				delete(r.pendingByRepository, oldestRepo)
			}
			if r.unresolved == nil {
				r.unresolved = make(map[string]bool)
			}
			r.unresolved[orgID] = true
			overflowed = true
		}
	}
	return overflowed
}

func (r *githubRoutes) finishBatchLocked(orgID string, state *orgRefresh, batch *refreshBatch, err error) {
	batch.err = err
	close(batch.done)
	if state.current == batch {
		if state.next == nil {
			delete(r.orgRefreshes, orgID)
		} else {
			state.current = state.next
			state.next = nil
		}
	}
}

func (r *githubRoutes) abandonBatchLocked(orgID string, state *orgRefresh, batch *refreshBatch) {
	batch.waiters--
	if batch.waiters != 0 || batch.started {
		return
	}
	if state.next == batch {
		state.next = nil
		return
	}
	if state.current == batch {
		r.finishBatchLocked(orgID, state, batch, context.Canceled)
	}
}

func (s *Service) BeginDiscovery() {
	s.githubRoutes.mu.Lock()
	s.githubRoutes.discoveryPending = true
	s.githubRoutes.mu.Unlock()
}

func (s *Service) FinishDiscovery() {
	s.githubRoutes.mu.Lock()
	s.githubRoutes.discoveryPending = false
	s.githubRoutes.mu.Unlock()
}

func (s *Service) LoadUnresolved(ctx context.Context) error {
	if len(s.deps.Secret) == 0 || s.deps.DeferredStore == nil {
		return nil
	}
	items, err := s.deps.DeferredStore.ListUnresolved(ctx)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	s.githubRoutes.mu.Lock()
	if s.githubRoutes.unresolved == nil {
		s.githubRoutes.unresolved = make(map[string]bool, len(items))
	}
	if s.githubRoutes.unavailable == nil {
		s.githubRoutes.unavailable = make(map[string]bool, len(items))
	}
	for _, item := range items {
		s.githubRoutes.unresolved[item.OrganizationID] = true
		if _, loaded := s.githubRoutes.byOrganization[item.OrganizationID]; !loaded {
			s.githubRoutes.unavailable[item.OrganizationID] = true
		}
	}
	s.githubRoutes.mu.Unlock()
	return nil
}

func (s *Service) DiscoverOrganizations(ctx context.Context, organizations []tenant.Organization) {
	if len(s.deps.Secret) == 0 {
		return
	}
	for _, organization := range organizations {
		if ctx.Err() != nil {
			return
		}
		if organization.State != "ready" {
			continue
		}
		var err error
		if organization.Managed && s.deps.StartManaged {
			s.githubRoutes.mu.Lock()
			if s.githubRoutes.unavailable == nil {
				s.githubRoutes.unavailable = make(map[string]bool)
			}
			s.githubRoutes.unavailable[organization.ID] = true
			_, loaded := s.githubRoutes.byOrganization[organization.ID]
			if !loaded {
				if s.githubRoutes.unresolved == nil {
					s.githubRoutes.unresolved = make(map[string]bool)
				}
				s.githubRoutes.unresolved[organization.ID] = true
			}
			s.githubRoutes.mu.Unlock()
			if !loaded {
				s.persistUnresolved(ctx, organization.ID)
			}
			err = s.deps.StartTenant(ctx, &organization)
		} else {
			err = s.Refresh(ctx, organization)
		}
		if err != nil && ctx.Err() == nil && s.deps.Logger != nil {
			s.deps.Logger.Warn("read tenant GitHub repository bindings", "organization", organization.ID, "error", err)
		}
	}
}

func (s *Service) Initialize(ctx context.Context) error {
	if len(s.deps.Secret) == 0 {
		return nil
	}
	if err := s.LoadUnresolved(ctx); err != nil {
		return err
	}
	organizations, err := s.deps.List(ctx)
	if err != nil {
		return err
	}
	s.DiscoverOrganizations(ctx, organizations)
	return nil
}

func (s *Service) persistUnresolved(ctx context.Context, orgID string) {
	if s.deps.DeferredStore == nil || orgID == "" {
		return
	}
	storeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deferredStoreTimeout)
	defer cancel()
	if _, err := s.deps.DeferredStore.MarkUnresolved(storeCtx, orgID); err != nil && s.deps.Logger != nil {
		s.deps.Logger.Warn("persist unresolved GitHub webhook organization", "organization", orgID, "error", err)
	}
}

func (s *Service) MarkUnresolved(ctx context.Context, orgID string) {
	if len(s.deps.Secret) == 0 || orgID == "" {
		return
	}
	s.githubRoutes.mu.Lock()
	if s.githubRoutes.unresolved == nil {
		s.githubRoutes.unresolved = make(map[string]bool)
	}
	s.githubRoutes.unresolved[orgID] = true
	s.githubRoutes.mu.Unlock()
	s.persistUnresolved(ctx, orgID)
}

func (s *Service) MarkUnavailable(orgID string) {
	if len(s.deps.Secret) == 0 || orgID == "" {
		return
	}
	s.githubRoutes.mu.Lock()
	if s.githubRoutes.unavailable == nil {
		s.githubRoutes.unavailable = make(map[string]bool)
	}
	s.githubRoutes.unavailable[orgID] = true
	s.githubRoutes.mu.Unlock()
}

func (s *Service) Refresh(ctx context.Context, organization tenant.Organization, pendingRepositories ...string) error {
	return s.refresh(ctx, organization, false, pendingRepositories)
}

func (s *Service) RefreshUncertain(ctx context.Context, organization tenant.Organization) error {
	return s.refresh(ctx, organization, true, nil)
}

func (s *Service) refresh(ctx context.Context, organization tenant.Organization, uncertain bool, pendingRepositories []string) error {
	if len(s.deps.Secret) == 0 {
		return nil
	}
	routes := &s.githubRoutes
	pending := make([]string, 0, len(pendingRepositories))
	for _, repository := range pendingRepositories {
		if normalized := strings.ToLower(strings.TrimSpace(repository)); normalized != "" {
			pending = append(pending, normalized)
		}
	}
	routes.mu.Lock()
	needPersistUnresolved := len(pending) != 0 && routes.recordPendingLocked(organization.ID, pending)
	if uncertain {
		if routes.unresolved == nil {
			routes.unresolved = make(map[string]bool)
		}
		routes.unresolved[organization.ID] = true
		needPersistUnresolved = true
	}
	routes.mu.Unlock()
	if needPersistUnresolved {
		s.persistUnresolved(ctx, organization.ID)
	}

	routes.mu.Lock()
	if routes.orgRefreshes == nil {
		routes.orgRefreshes = make(map[string]*orgRefresh)
	}
	state := routes.orgRefreshes[organization.ID]
	if state == nil {
		batch := &refreshBatch{done: make(chan struct{}), started: true}
		state = &orgRefresh{current: batch}
		routes.orgRefreshes[organization.ID] = state
		routes.mu.Unlock()
		return s.executeRefreshBatch(ctx, organization, state, batch)
	}
	prev := state.current
	batch := state.next
	if batch == nil {
		batch = &refreshBatch{done: make(chan struct{})}
		state.next = batch
	}
	batch.waiters++
	routes.mu.Unlock()

	select {
	case <-prev.done:
	case <-ctx.Done():
		routes.mu.Lock()
		routes.abandonBatchLocked(organization.ID, state, batch)
		routes.mu.Unlock()
		return ctx.Err()
	}

	routes.mu.Lock()
	if !batch.started {
		if ctx.Err() != nil {
			routes.abandonBatchLocked(organization.ID, state, batch)
			routes.mu.Unlock()
			return ctx.Err()
		}
		batch.started = true
		routes.mu.Unlock()
		return s.executeRefreshBatch(ctx, organization, state, batch)
	}
	routes.mu.Unlock()

	select {
	case <-batch.done:
		return batch.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) executeRefreshBatch(ctx context.Context, organization tenant.Organization, state *orgRefresh, batch *refreshBatch) error {
	var err error
	defer func() {
		s.githubRoutes.mu.Lock()
		s.githubRoutes.finishBatchLocked(organization.ID, state, batch, err)
		s.githubRoutes.mu.Unlock()
	}()
	err = s.runRefresh(ctx, organization)
	return err
}

func (s *Service) pruneDeferred(ctx context.Context) {
	if s.deps.DeferredStore == nil {
		return
	}
	pruneCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deferredStoreTimeout)
	defer cancel()
	for range maxDeferredPruneBatches {
		deleted, err := s.deps.DeferredStore.PruneDeferred(pruneCtx, deferredPruneBatchSize)
		if err != nil {
			if s.deps.Logger != nil {
				s.deps.Logger.Warn("prune deferred GitHub webhook deliveries", "error", err)
			}
			return
		}
		if deleted < deferredPruneBatchSize {
			return
		}
	}
}

func (s *Service) runRefresh(ctx context.Context, organization tenant.Organization) error {
	routes := &s.githubRoutes
	routes.mu.Lock()
	if routes.byRepository == nil {
		routes.byRepository = make(map[string]map[string]struct{})
		routes.byOrganization = make(map[string][]string)
	}
	if routes.unavailable == nil {
		routes.unavailable = make(map[string]bool)
	}
	if routes.unresolved == nil {
		routes.unresolved = make(map[string]bool)
	}
	_, loaded := routes.byOrganization[organization.ID]
	if !loaded {
		routes.unavailable[organization.ID] = true
	}
	wasUnresolved := routes.unresolved[organization.ID]
	refreshSeq := routes.pendingSeq
	routes.mu.Unlock()

	var unresolved UnresolvedOrg
	var isUnresolved bool
	var startSeq int64
	if wasUnresolved {
		if s.deps.DeferredStore == nil {
			routes.mu.Lock()
			routes.unavailable[organization.ID] = true
			routes.mu.Unlock()
			return errors.New("GitHub webhook deferred delivery store is not configured")
		}
		var err error
		unresolved, isUnresolved, err = s.deps.DeferredStore.GetUnresolved(ctx, organization.ID)
		if err != nil {
			routes.mu.Lock()
			routes.unavailable[organization.ID] = true
			routes.mu.Unlock()
			return err
		}
		if isUnresolved {
			startSeq, err = s.deps.DeferredStore.MaxDeferredSeq(ctx)
			if err != nil {
				routes.mu.Lock()
				routes.unavailable[organization.ID] = true
				routes.mu.Unlock()
				return err
			}
		} else {
			routes.mu.Lock()
			delete(routes.unresolved, organization.ID)
			routes.mu.Unlock()
		}
	}

	status, raw, err := s.deps.ServiceCall(ctx, organization, "/internal/v1/github/repositories", struct{}{}, nil)
	if err == nil && status != http.StatusOK {
		err = fmt.Errorf("tenant GitHub repository bindings returned %d", status)
	}
	var repositories []string
	if err == nil {
		err = json.Unmarshal(raw, &repositories)
	}
	if err != nil {
		routes.mu.Lock()
		routes.unavailable[organization.ID] = true
		_, stillUnloaded := routes.byOrganization[organization.ID]
		needPersistUnresolved := !stillUnloaded
		if needPersistUnresolved {
			routes.unresolved[organization.ID] = true
		}
		routes.mu.Unlock()
		if needPersistUnresolved {
			s.persistUnresolved(ctx, organization.ID)
		}
		return err
	}

	routes.mu.Lock()
	for _, repository := range routes.byOrganization[organization.ID] {
		delete(routes.byRepository[repository], organization.ID)
		if len(routes.byRepository[repository]) == 0 {
			delete(routes.byRepository, repository)
		}
	}
	for _, repository := range repositories {
		if routes.byRepository[repository] == nil {
			routes.byRepository[repository] = make(map[string]struct{})
		}
		routes.byRepository[repository][organization.ID] = struct{}{}
	}
	routes.byOrganization[organization.ID] = repositories
	if orgPending := routes.pendingByOrganization[organization.ID]; len(orgPending) != 0 {
		for repository, seq := range orgPending {
			if seq > refreshSeq {
				continue
			}
			delete(orgPending, repository)
			delete(routes.pendingByRepository[repository], organization.ID)
			if len(routes.pendingByRepository[repository]) == 0 {
				delete(routes.pendingByRepository, repository)
			}
		}
		if len(orgPending) == 0 {
			delete(routes.pendingByOrganization, organization.ID)
		}
	}
	waitBatch := routes.deferredActive
	if waitBatch != nil && isUnresolved {
		routes.deferredActive = nil
	}
	if !isUnresolved {
		delete(routes.unavailable, organization.ID)
		routes.mu.Unlock()
		return nil
	}
	routes.mu.Unlock()

	if s.deps.DeferredStore == nil {
		routes.mu.Lock()
		routes.unavailable[organization.ID] = true
		routes.mu.Unlock()
		return errors.New("GitHub webhook deferred delivery store is not configured")
	}
	if waitBatch != nil {
		select {
		case <-waitBatch.done:
		case <-ctx.Done():
			routes.mu.Lock()
			routes.unavailable[organization.ID] = true
			routes.mu.Unlock()
			return ctx.Err()
		}
	}
	endSeq, err := s.deps.DeferredStore.MaxDeferredSeq(ctx)
	if err != nil {
		routes.mu.Lock()
		routes.unavailable[organization.ID] = true
		routes.mu.Unlock()
		return err
	}

	afterSeq := unresolved.SinceSeq
	for afterSeq < endSeq && len(repositories) > 0 {
		page, err := s.deps.DeferredStore.ListDeferredForOrg(ctx, organization.ID, afterSeq, endSeq, repositories, deferredReplayPageSize)
		if err != nil {
			routes.mu.Lock()
			routes.unavailable[organization.ID] = true
			routes.mu.Unlock()
			return err
		}
		if len(page) == 0 {
			break
		}
		for _, delivery := range page {
			if _, err := s.deliverToOrganization(ctx, organization, delivery.Path, delivery.Payload); err != nil {
				routes.mu.Lock()
				routes.unavailable[organization.ID] = true
				routes.mu.Unlock()
				return err
			}
			if err := s.deps.DeferredStore.MarkDeferredDelivered(ctx, delivery.Seq, organization.ID); err != nil {
				routes.mu.Lock()
				routes.unavailable[organization.ID] = true
				routes.mu.Unlock()
				return err
			}
			afterSeq = delivery.Seq
		}
		if len(page) < deferredReplayPageSize {
			break
		}
	}

	resolved, err := s.deps.DeferredStore.CompleteUnresolved(ctx, organization.ID, unresolved.EventSeq, startSeq)
	if err != nil {
		routes.mu.Lock()
		routes.unavailable[organization.ID] = true
		routes.mu.Unlock()
		return err
	}
	s.pruneDeferred(ctx)

	routes.mu.Lock()
	if resolved {
		delete(routes.unresolved, organization.ID)
	}
	delete(routes.unavailable, organization.ID)
	routes.mu.Unlock()
	return nil
}

func (s *Service) deliverToOrganization(ctx context.Context, organization tenant.Organization, path string, payload []byte) (bool, error) {
	claims, err := s.deps.Claims(organization, cloudassert.KindService, http.MethodPost, path, payload)
	if err != nil {
		return false, err
	}
	status, raw, err := s.deps.SignedCall(ctx, organization, claims, payload, "")
	if err != nil || status != http.StatusAccepted {
		return false, errors.Join(fmt.Errorf("tenant %s GitHub webhook returned %d", organization.ID, status), err)
	}
	var result struct {
		Duplicate bool `json:"duplicate"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return false, err
	}
	return result.Duplicate, nil
}

func (s *Service) Webhook(c echo.Context) error {
	fail := func(status int, code, message string) error {
		return c.JSON(status, map[string]string{"code": code, "message": message})
	}
	if len(s.deps.Secret) == 0 {
		return fail(http.StatusServiceUnavailable, "webhook_unavailable", "GitHub webhook verification is not configured")
	}
	request := c.Request()
	clearDeadline := s.setBodyReadDeadline(c)
	request.Body = http.MaxBytesReader(c.Response(), request.Body, cloudassert.MaxBodyBytes)
	payload, err := io.ReadAll(request.Body)
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			return fail(http.StatusRequestEntityTooLarge, "payload_too_large", "GitHub webhook payload is too large")
		}
		if isBodyReadTimeout(err) {
			c.Response().Header().Set("Connection", "close")
			return fail(http.StatusRequestTimeout, "request_timeout", "GitHub webhook payload read timed out")
		}
		return fail(http.StatusBadRequest, "invalid_payload", "GitHub webhook payload is invalid")
	}
	clearDeadline()
	if !github.ValidWebhookSignature(s.deps.Secret, payload, request.Header.Get("X-Hub-Signature-256")) {
		return fail(http.StatusUnauthorized, "invalid_signature", "GitHub webhook signature is invalid")
	}
	deliveryID := strings.TrimSpace(request.Header.Get("X-GitHub-Delivery"))
	eventType := strings.TrimSpace(request.Header.Get("X-GitHub-Event"))
	if deliveryID == "" || eventType == "" {
		return fail(http.StatusBadRequest, "invalid_headers", "GitHub webhook delivery and event headers are required")
	}
	var metadata struct {
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
	}
	if err := json.Unmarshal(payload, &metadata); err != nil {
		return fail(http.StatusBadRequest, "invalid_payload", "GitHub webhook payload is invalid")
	}
	repository := strings.ToLower(metadata.Repository.FullName)
	query := url.Values{
		"delivery_id": {deliveryID}, "event_type": {eventType},
		"hook_id":             {request.Header.Get("X-GitHub-Hook-ID")},
		"installation_target": {request.Header.Get("X-GitHub-Hook-Installation-Target-ID")},
		"user_agent":          {request.Header.Get("User-Agent")},
	}
	path := "/internal/v1/github/webhook?" + query.Encode()

	routes := &s.githubRoutes
	routes.mu.Lock()
	ids := make([]string, 0, len(routes.byRepository[repository]))
	targetUnavailable := len(routes.pendingByRepository[repository]) != 0
	for id := range routes.byRepository[repository] {
		ids = append(ids, id)
		if routes.unavailable[id] {
			targetUnavailable = true
		}
	}
	unavailable := routes.discoveryPending || targetUnavailable || (len(ids) == 0 && (len(routes.unavailable) != 0 || len(routes.unresolved) != 0))
	var activeBatch *deferredBatch
	if !unavailable && len(ids) != 0 && len(routes.unresolved) != 0 {
		if s.deps.DeferredStore == nil {
			unavailable = true
		} else {
			if routes.deferredActive == nil {
				routes.deferredActive = &deferredBatch{done: make(chan struct{})}
			}
			activeBatch = routes.deferredActive
			activeBatch.count++
		}
	}
	routes.mu.Unlock()

	if activeBatch != nil {
		_, recordErr := s.deps.DeferredStore.RecordDeferred(request.Context(), DeferredDelivery{
			DeliveryID: deliveryID,
			Repository: repository,
			Path:       path,
			Payload:    payload,
			ReceivedAt: s.now(),
		}, ids)
		routes.mu.Lock()
		activeBatch.count--
		if activeBatch.count == 0 {
			close(activeBatch.done)
			if routes.deferredActive == activeBatch {
				routes.deferredActive = nil
			}
		}
		routes.mu.Unlock()
		if recordErr != nil {
			if s.deps.Logger != nil {
				s.deps.Logger.Warn("record deferred GitHub webhook delivery", "delivery_id", deliveryID, "error", recordErr)
			}
			return fail(http.StatusServiceUnavailable, "tenant_unavailable", "GitHub webhook delivery durability storage is temporarily unavailable")
		}
	}

	if unavailable {
		return fail(http.StatusServiceUnavailable, "tenant_unavailable", "GitHub repository routing is temporarily unavailable")
	}
	duplicate := len(ids) != 0
	var deliveryErr error
	for _, id := range ids {
		organization, err := s.deps.ReadyOrganization(request.Context(), id)
		if errors.Is(err, s.deps.OrganizationNotFound) {
			continue
		}
		if err != nil {
			deliveryErr = errors.Join(deliveryErr, err)
			continue
		}
		orgDuplicate, err := s.deliverToOrganization(request.Context(), organization, path, payload)
		if err != nil {
			deliveryErr = errors.Join(deliveryErr, err)
			continue
		}
		duplicate = duplicate && orgDuplicate
	}
	if deliveryErr != nil {
		if s.deps.Logger != nil {
			s.deps.Logger.Warn("deliver hosted GitHub webhook", "delivery_id", deliveryID, "error", deliveryErr)
		}
		return fail(http.StatusServiceUnavailable, "tenant_unavailable", "GitHub webhook delivery could not reach every matching organization")
	}
	return c.JSON(http.StatusAccepted, struct {
		DeliveryID string `json:"delivery_id"`
		Duplicate  bool   `json:"duplicate"`
	}{deliveryID, duplicate})
}

const defaultBodyReadTimeout = 10 * time.Second

type Deps struct {
	Secret               []byte
	Logger               *slog.Logger
	BodyReadTimeout      time.Duration
	Now                  func() time.Time
	List                 func(context.Context) ([]tenant.Organization, error)
	ReadyOrganization    func(context.Context, string) (tenant.Organization, error)
	StartManaged         bool
	StartTenant          func(context.Context, *tenant.Organization) error
	ServiceCall          func(context.Context, tenant.Organization, string, any, func(*cloudassert.Claims)) (int, []byte, error)
	Claims               func(tenant.Organization, string, string, string, []byte) (cloudassert.Claims, error)
	SignedCall           func(context.Context, tenant.Organization, cloudassert.Claims, []byte, string) (int, []byte, error)
	DeferredStore        DeferredStore
	OrganizationNotFound error
}

type Service struct {
	deps         Deps
	githubRoutes githubRoutes
}

func New(deps Deps) *Service { return &Service{deps: deps} }

func (s *Service) now() time.Time {
	if s.deps.Now != nil {
		return s.deps.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) bodyReadTimeout() time.Duration {
	if s.deps.BodyReadTimeout > 0 {
		return s.deps.BodyReadTimeout
	}
	return defaultBodyReadTimeout
}

func (s *Service) setBodyReadDeadline(c echo.Context) func() {
	timeout := s.bodyReadTimeout()
	if timeout <= 0 {
		return func() {}
	}
	controller := http.NewResponseController(c.Response().Writer)
	if err := controller.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return func() {}
	}
	return func() {
		if err := controller.SetReadDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) && s.deps.Logger != nil {
			s.deps.Logger.WarnContext(c.Request().Context(), "clear GitHub webhook body read deadline", "error", err)
		}
	}
}

func isBodyReadTimeout(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}
