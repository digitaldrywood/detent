package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/digitaldrywood/detent/internal/cloudentry/tenant"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/connector/github"
)

const maxPendingRepositoriesPerOrg = 64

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

type githubRoutes struct {
	mu                    sync.Mutex
	orgRefreshes          map[string]*orgRefresh
	byRepository          map[string]map[string]struct{}
	byOrganization        map[string][]string
	pendingByRepository   map[string]map[string]struct{}
	pendingByOrganization map[string]map[string]uint64
	pendingSeq            uint64
	unavailable           map[string]bool
	discoveryPending      bool
}

func (r *githubRoutes) recordPendingLocked(orgID string, pending []string) {
	if r.pendingByRepository == nil {
		r.pendingByRepository = make(map[string]map[string]struct{})
		r.pendingByOrganization = make(map[string]map[string]uint64)
	}
	orgPending := r.pendingByOrganization[orgID]
	if orgPending == nil {
		orgPending = make(map[string]uint64)
		r.pendingByOrganization[orgID] = orgPending
	}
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
		}
	}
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
			s.githubRoutes.mu.Unlock()
			err = s.deps.StartTenant(ctx, &organization)
		} else {
			err = s.Refresh(ctx, organization)
		}
		if err != nil && ctx.Err() == nil {
			s.deps.Logger.Warn("read tenant GitHub repository bindings", "organization", organization.ID, "error", err)
		}
	}
}

func (s *Service) Initialize(ctx context.Context) error {
	if len(s.deps.Secret) == 0 {
		return nil
	}
	organizations, err := s.deps.List(ctx)
	if err != nil {
		return err
	}
	s.DiscoverOrganizations(ctx, organizations)
	return nil
}

func (s *Service) Refresh(ctx context.Context, organization tenant.Organization, pendingRepositories ...string) error {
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
	if len(pending) != 0 {
		routes.recordPendingLocked(organization.ID, pending)
	}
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
	if _, loaded := routes.byOrganization[organization.ID]; !loaded {
		routes.unavailable[organization.ID] = true
	}
	refreshSeq := routes.pendingSeq
	routes.mu.Unlock()
	status, raw, err := s.deps.ServiceCall(ctx, organization, "/internal/v1/github/repositories", struct{}{}, nil)
	if err == nil && status != http.StatusOK {
		err = fmt.Errorf("tenant GitHub repository bindings returned %d", status)
	}
	var repositories []string
	if err == nil {
		err = json.Unmarshal(raw, &repositories)
	}
	routes.mu.Lock()
	defer routes.mu.Unlock()
	if err != nil {
		routes.unavailable[organization.ID] = true
		return err
	}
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
	delete(routes.unavailable, organization.ID)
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
	return nil
}

func (s *Service) Webhook(c echo.Context) error {
	fail := func(status int, code, message string) error {
		return c.JSON(status, map[string]string{"code": code, "message": message})
	}
	if len(s.deps.Secret) == 0 {
		return fail(http.StatusServiceUnavailable, "webhook_unavailable", "GitHub webhook verification is not configured")
	}
	request := c.Request()
	request.Body = http.MaxBytesReader(c.Response(), request.Body, cloudassert.MaxBodyBytes)
	payload, err := io.ReadAll(request.Body)
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			return fail(http.StatusRequestEntityTooLarge, "payload_too_large", "GitHub webhook payload is too large")
		}
		return fail(http.StatusBadRequest, "invalid_payload", "GitHub webhook payload is invalid")
	}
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
	s.githubRoutes.mu.Lock()
	ids := make([]string, 0, len(s.githubRoutes.byRepository[repository]))
	targetUnavailable := len(s.githubRoutes.pendingByRepository[repository]) != 0
	for id := range s.githubRoutes.byRepository[repository] {
		ids = append(ids, id)
		if s.githubRoutes.unavailable[id] {
			targetUnavailable = true
		}
	}
	unavailable := s.githubRoutes.discoveryPending || targetUnavailable || (len(ids) == 0 && len(s.githubRoutes.unavailable) != 0)
	s.githubRoutes.mu.Unlock()
	if unavailable {
		return fail(http.StatusServiceUnavailable, "tenant_unavailable", "GitHub repository routing is temporarily unavailable")
	}
	query := url.Values{
		"delivery_id": {deliveryID}, "event_type": {eventType},
		"hook_id":             {request.Header.Get("X-GitHub-Hook-ID")},
		"installation_target": {request.Header.Get("X-GitHub-Hook-Installation-Target-ID")},
		"user_agent":          {request.Header.Get("User-Agent")},
	}
	path := "/internal/v1/github/webhook?" + query.Encode()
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
		claims, err := s.deps.Claims(organization, cloudassert.KindService, http.MethodPost, path, payload)
		if err != nil {
			deliveryErr = errors.Join(deliveryErr, err)
			continue
		}
		status, raw, err := s.deps.SignedCall(request.Context(), organization, claims, payload, "")
		if err != nil || status != http.StatusAccepted {
			deliveryErr = errors.Join(deliveryErr, fmt.Errorf("tenant %s GitHub webhook returned %d", id, status), err)
			continue
		}
		var result struct {
			Duplicate bool `json:"duplicate"`
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			deliveryErr = errors.Join(deliveryErr, err)
			continue
		}
		duplicate = duplicate && result.Duplicate
	}
	if deliveryErr != nil {
		s.deps.Logger.Warn("deliver hosted GitHub webhook", "delivery_id", deliveryID, "error", deliveryErr)
		return fail(http.StatusServiceUnavailable, "tenant_unavailable", "GitHub webhook delivery could not reach every matching organization")
	}
	return c.JSON(http.StatusAccepted, struct {
		DeliveryID string `json:"delivery_id"`
		Duplicate  bool   `json:"duplicate"`
	}{deliveryID, duplicate})
}

type Deps struct {
	Secret               []byte
	Logger               *slog.Logger
	List                 func(context.Context) ([]tenant.Organization, error)
	ReadyOrganization    func(context.Context, string) (tenant.Organization, error)
	StartManaged         bool
	StartTenant          func(context.Context, *tenant.Organization) error
	ServiceCall          func(context.Context, tenant.Organization, string, any, func(*cloudassert.Claims)) (int, []byte, error)
	Claims               func(tenant.Organization, string, string, string, []byte) (cloudassert.Claims, error)
	SignedCall           func(context.Context, tenant.Organization, cloudassert.Claims, []byte, string) (int, []byte, error)
	OrganizationNotFound error
}

type Service struct {
	deps         Deps
	githubRoutes githubRoutes
}

func New(deps Deps) *Service { return &Service{deps: deps} }
