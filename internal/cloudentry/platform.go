package cloudentry

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/cloudentry/tenant"
	"github.com/digitaldrywood/detent/internal/hubserver"
)

const (
	platformPath            = "/platform"
	platformCallTimeout     = tenant.CallTimeout
	platformRequestDeadline = 8 * time.Second
	platformTenantWorkers   = 8
)

func (s *Service) platformIdentity(ctx context.Context, email string, identity auth.HostedIdentity) bool {
	return s.platformRole(ctx, email) != "" && identity.SupportActor == ""
}

func (s *Service) platformSession(c echo.Context, event string) (accountSession, bool, error) {
	session, err := s.session(c)
	if err != nil {
		if entryAuthStatus(err, http.StatusUnauthorized) == http.StatusServiceUnavailable {
			return accountSession{}, false, c.NoContent(http.StatusServiceUnavailable)
		}
		return accountSession{}, false, c.JSON(http.StatusUnauthorized, map[string]string{"code": "unauthenticated", "message": "Sign in to continue"})
	}
	role, err := s.readPlatformRole(c.Request().Context(), session.Email)
	if err != nil {
		return accountSession{}, false, c.NoContent(http.StatusServiceUnavailable)
	}
	if role == "" || session.Identity.SupportActor != "" {
		return accountSession{}, false, c.JSON(http.StatusForbidden, map[string]string{"code": "forbidden", "message": "The platform console is limited to Detent staff"})
	}
	if err := s.auth.audit(c.Request().Context(), session.Subject, "", event); err != nil {
		return accountSession{}, false, c.JSON(http.StatusServiceUnavailable, map[string]string{"code": "unavailable", "message": "The platform console is temporarily unavailable"})
	}
	return session, true, nil
}

func (s *Service) platformPage(c echo.Context) error {
	session, err := s.session(c)
	if err != nil {
		if entryAuthStatus(err, http.StatusUnauthorized) == http.StatusServiceUnavailable {
			return c.NoContent(http.StatusServiceUnavailable)
		}
		return c.Redirect(http.StatusSeeOther, "/auth/oidc/start?return=%2Fplatform")
	}
	role, err := s.readPlatformRole(c.Request().Context(), session.Email)
	if err != nil {
		return c.NoContent(http.StatusServiceUnavailable)
	}
	if role == "" || session.Identity.SupportActor != "" {
		return s.denied(c, http.StatusForbidden, "The platform console is limited to Detent staff")
	}
	if err := s.auth.audit(c.Request().Context(), session.Subject, "", "platform_opened"); err != nil {
		return s.denied(c, http.StatusServiceUnavailable, "The platform console is temporarily unavailable")
	}
	if served, err := s.clientShell(c); served || err != nil {
		return err
	}
	return s.denied(c, http.StatusServiceUnavailable, "The platform console needs the Detent Cloud client, which this build does not include")
}

type platformBilling struct {
	Available  bool   `json:"available"`
	Status     string `json:"status,omitempty"`
	CustomerID string `json:"customer_id,omitempty"`
	Plan       string `json:"plan,omitempty"`
	PriceLabel string `json:"price_label,omitempty"`
}

type platformOrganization struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	State        string          `json:"state"`
	Step         string          `json:"step"`
	Attempts     int             `json:"attempts"`
	ErrorCode    string          `json:"error_code"`
	ErrorDetail  string          `json:"error_detail"`
	Managed      bool            `json:"managed"`
	CreatorEmail string          `json:"creator_email"`
	CreatedAt    string          `json:"created_at"`
	UpdatedAt    string          `json:"updated_at"`
	Billing      platformBilling `json:"billing"`
	CanSupport   bool            `json:"can_support"`
	Plan         *string         `json:"plan"`
	Grants       *int            `json:"grants"`
	MemberCount  *int            `json:"member_count"`
	RunnerCount  *int            `json:"runner_count"`
}

var platformUnavailable = []string{"plan", "grants", "member_count", "runner_count"}

func (s *Service) platformOrganizations(ctx context.Context) (_ []platformOrganization, resultErr error) {
	rows, err := s.registry.store.db.QueryContext(ctx, "SELECT id,name,state,step,attempts,error_code,error_detail,managed,creator_email,created_at,updated_at FROM platform.organizations WHERE state != 'deleted' ORDER BY created_at, id")
	if err != nil {
		return nil, err
	}
	defer closeEntryRows(rows, &resultErr)
	result := []platformOrganization{}
	for rows.Next() {
		var item platformOrganization
		if err := rows.Scan(&item.ID, &item.Name, &item.State, &item.Step, &item.Attempts, &item.ErrorCode, &item.ErrorDetail, &item.Managed, &item.CreatorEmail, &item.CreatedAt, &item.UpdatedAt); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

type readyTenantTarget struct {
	index        int
	organization Organization
}

func (s *Service) eachReadyTenant(parent context.Context, ids []string, visit func(context.Context, int, Organization)) {
	var targets []readyTenantTarget
	for index, id := range ids {
		if organization, err := s.readyOrganization(parent, id); err == nil {
			targets = append(targets, readyTenantTarget{index: index, organization: organization})
		}
	}
	s.eachReadyTenantTargets(parent, targets, visit)
}

func (s *Service) eachReadyTenantTargets(parent context.Context, targets []readyTenantTarget, visit func(context.Context, int, Organization)) {
	deadline := s.config.platformDeadline
	if deadline == 0 {
		deadline = platformRequestDeadline
	}
	ctx, cancel := context.WithTimeout(parent, deadline)
	defer cancel()
	work := make(chan readyTenantTarget)
	var wait sync.WaitGroup
	for range min(platformTenantWorkers, len(targets)) {
		wait.Go(func() {
			for item := range work {
				call, stop := context.WithTimeout(ctx, platformCallTimeout)
				visit(call, item.index, item.organization)
				stop()
			}
		})
	}
feed:
	for _, item := range targets {
		select {
		case work <- item:
		case <-ctx.Done():
			break feed
		}
	}
	close(work)
	wait.Wait()
}

func (s *Service) platformOrganizationsJSON(c echo.Context) error {
	session, allowed, err := s.platformSession(c, "platform_organizations_viewed")
	if !allowed {
		return err
	}
	ctx := c.Request().Context()
	organizations, err := s.platformOrganizations(ctx)
	if err != nil {
		return c.JSON(http.StatusServiceUnavailable, map[string]string{"code": "registry_unavailable", "message": "The organization registry is temporarily unavailable"})
	}
	canSupport := s.supportActor(c.Request().Context(), session.Email)
	ids := make([]string, len(organizations))
	for index, organization := range organizations {
		ids[index] = organization.ID
		organizations[index].CanSupport = canSupport && organization.State == "ready"
	}
	s.eachReadyTenant(ctx, ids, func(call context.Context, index int, organization Organization) {
		sections, billing := s.platformTenantSections(call, organization, false)
		organizations[index].applySections(sections, billing)
	})
	unavailable := []string{}
	for _, field := range platformUnavailable {
		for _, organization := range organizations {
			missing := field == "plan" && organization.Plan == nil || field == "grants" && organization.Grants == nil || field == "member_count" && organization.MemberCount == nil || field == "runner_count" && organization.RunnerCount == nil
			if missing {
				unavailable = append(unavailable, field)
				break
			}
		}
	}
	return c.JSON(http.StatusOK, map[string]any{
		"email": session.Email, "csrf": cloudassert.CSRFToken(session.CSRFSecret, ""), "can_support": canSupport, "can_grant": s.entitlementAdministrator(ctx, session),
		"organizations": organizations, "unavailable": unavailable,
	})
}

func (s *Service) platformAllowlistJSON(c echo.Context) error {
	if _, allowed, err := s.platformSession(c, "platform_allowlist_viewed"); !allowed {
		return err
	}
	result := map[string]any{
		"self_service": s.config.Allocation != nil, "allowed_emails": []string{}, "allowed_domains": []string{},
		"source": map[string]any{"file": s.config.ConfigPath, "keys": []string{"allocation.allowed_emails", "allocation.allowed_domains"}},
	}
	if s.config.Allocation != nil {
		allowlist := s.currentSignupAllowlist()
		if allowlist.emails != nil {
			result["allowed_emails"] = allowlist.emails
		}
		if allowlist.domains != nil {
			result["allowed_domains"] = allowlist.domains
		}
		result["open"] = len(allowlist.emails) == 0 && len(allowlist.domains) == 0
	}
	return c.JSON(http.StatusOK, result)
}

type platformAdmission struct {
	Tenants                 int    `json:"tenants"`
	MaxTenants              int    `json:"max_tenants"`
	Allocating              int    `json:"allocating"`
	MaxConcurrent           int    `json:"max_concurrent"`
	DiskMeasured            bool   `json:"disk_measured"`
	FreeDiskBytes           uint64 `json:"free_disk_bytes"`
	MinFreeDiskBytes        uint64 `json:"min_free_disk_bytes"`
	MemoryMeasured          bool   `json:"memory_measured"`
	AvailableMemoryBytes    uint64 `json:"available_memory_bytes"`
	MinAvailableMemoryBytes uint64 `json:"min_available_memory_bytes"`
}

func (s *Service) platformHealthJSON(c echo.Context) error {
	if _, allowed, err := s.platformSession(c, "platform_health_viewed"); !allowed {
		return err
	}
	ctx := c.Request().Context()
	var hubs []platformTenantHealth
	var sharedHealth hubserver.MigrationHealth
	var sharedErr error
	var err error
	if host := s.sharedHub; host != nil {
		err = s.registry.store.db.PingContext(ctx)
		if err == nil {
			sharedHealth, sharedErr = host.runtime.Health(ctx)
			hubs = []platformTenantHealth{{ID: "shared", Name: "Shared Hub", Running: sharedErr == nil}}
		}
	} else {
		var organizations []Organization
		organizations, err = s.registry.List(ctx)
		if err == nil {
			hubs = s.tenantHealth(ctx, organizations)
		}
	}
	registry := map[string]any{"ok": err == nil}
	result := map[string]any{"registry": registry}
	if err != nil {
		result["release_health"] = s.unavailableHealthSnapshot().body
		return c.JSON(http.StatusOK, result)
	}
	result["release_health"] = s.operatorReleaseHealth(ctx, sharedHealth, sharedErr, hubs)
	running := 0
	for _, hub := range hubs {
		if hub.Running {
			running++
		}
	}
	result["tenants"] = map[string]int{"expected": len(hubs), "running": running}
	result["tenant_hubs"] = hubs
	if allocation := s.config.Allocation; allocation != nil {
		holding, allocating, err := s.admissionLoad(ctx, "")
		if err != nil {
			registry["ok"] = false
			return c.JSON(http.StatusOK, result)
		}
		admission := platformAdmission{Tenants: holding, Allocating: allocating, MaxConcurrent: allocation.MaxConcurrent,
			MinFreeDiskBytes: allocation.MinFreeDiskBytes, MinAvailableMemoryBytes: allocation.MinAvailableMemoryBytes}
		root := allocation.TenantRoot
		if root == "" {
			root = s.config.StateDir
		}
		admission.FreeDiskBytes, admission.DiskMeasured = freeDiskBytes(root)
		admission.AvailableMemoryBytes, admission.MemoryMeasured = availableMemoryBytes()
		result["admission"] = admission
	}
	return c.JSON(http.StatusOK, result)
}
