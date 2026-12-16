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

	"github.com/digitaldrywood/detent/internal/cloudentry/internal/keylock"
	"github.com/digitaldrywood/detent/internal/cloudentry/tenant"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/connector/github"
)

type githubRoutes struct {
	mu               sync.Mutex
	refreshes        keylock.Mutex
	byRepository     map[string]map[string]struct{}
	byOrganization   map[string][]string
	unavailable      map[string]bool
	discoveryPending bool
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

func (s *Service) Refresh(ctx context.Context, organization tenant.Organization) error {
	if len(s.deps.Secret) == 0 {
		return nil
	}
	routes := &s.githubRoutes
	unlock := routes.refreshes.Lock(organization.ID)
	defer unlock()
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
	s.githubRoutes.mu.Lock()
	ids := make([]string, 0, len(s.githubRoutes.byRepository[repository]))
	for id := range s.githubRoutes.byRepository[repository] {
		ids = append(ids, id)
	}
	unavailable := s.githubRoutes.discoveryPending || len(s.githubRoutes.unavailable) != 0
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

const defaultBodyReadTimeout = 10 * time.Second

type Deps struct {
	Secret               []byte
	Logger               *slog.Logger
	BodyReadTimeout      time.Duration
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
