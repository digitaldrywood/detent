package cloudentry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/entryauthority"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/operatoradmin"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/web/templates"
)

type AllocationConfig struct {
	TenantRoot              string
	SocketRoot              string
	MaxConcurrent           int
	Prices                  []hostedplans.HostedBillingPrice
	RetryLimit              int
	MinFreeDiskBytes        uint64
	MinAvailableMemoryBytes uint64
	AllowedEmails           []string
	AllowedDomains          []string
	Launcher                Launcher
	EntitlementAdminToken   []byte
}

func (a *AllocationConfig) validate(sharedHub bool) error {
	if a == nil {
		return nil
	}
	if !sharedHub && (!filepath.IsAbs(a.TenantRoot) || !filepath.IsAbs(a.SocketRoot) || a.Launcher == nil) {
		return errors.New("allocation requires absolute tenant and socket roots and a launcher")
	}
	if a.MaxConcurrent < 1 || a.RetryLimit < 1 {
		return errors.New("allocation limits must be positive")
	}
	return nil
}

var provisioningSteps = []string{"admission", "provider_organization", "owner_membership", "tenant_files", "tenant_start", "owner_bootstrap", "publish"}

var errCapacity = errors.New("no capacity")

type terminalError struct{ code, detail string }

func (e terminalError) Error() string { return e.code }

func (e terminalError) Detail() string { return e.detail }

type detailedError struct {
	detail string
	cause  error
}

func (e detailedError) Error() string { return e.detail }

func (e detailedError) Unwrap() error { return e.cause }

func (e detailedError) Detail() string { return e.detail }

func failureDetail(cause error) string {
	var detailed interface{ Detail() string }
	if !errors.As(cause, &detailed) {
		return ""
	}
	detail := detailed.Detail()
	if len(detail) > 300 {
		detail = detail[:300]
	}
	return detail
}

func nextStep(completed string) string {
	for i, step := range provisioningSteps {
		if step == completed && i+1 < len(provisioningSteps) {
			return provisioningSteps[i+1]
		}
	}
	return provisioningSteps[0]
}

const allocatorTickInterval = 5 * time.Second

func (s *Service) startAllocator(parent context.Context) {
	allocation := s.config.Allocation
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	ctx = entryBackground(ctx)
	s.stopAllocator = cancel
	s.allocatorDone = make(chan struct{})
	s.wake = make(chan struct{}, 1)
	if s.sharedHub == nil && allocation != nil {
		organizations, err := s.registry.List(ctx)
		if err == nil {
			for _, organization := range organizations {
				if organization.Managed && organization.State == "ready" {
					if err := allocation.Launcher.Start(ctx, s.tenantSpec(organization)); err != nil {
						s.config.Logger.Warn("tenant Hub could not start", "organization", organization.ID)
					}
				}
			}
		}
	}
	go func() {
		defer close(s.allocatorDone)
		ticker := time.NewTicker(allocatorTickInterval)
		defer ticker.Stop()
		for {
			if allocation != nil {
				s.resumeDeletions(ctx)
				s.provisionDue(ctx)
			}
			if allocation != nil || s.attachments != nil {
				s.sweepAttachments(ctx)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.cleanupExpiredOAuthDevices(ctx)
				s.cleanupExpiredLoginTransactions(ctx)
			case <-s.wake:
			}
		}
	}()
}

func (s *Service) closeAllocator() error {
	if s.stopAllocator == nil {
		return nil
	}
	s.stopAllocator()
	<-s.allocatorDone
	if s.config.Allocation == nil {
		return nil
	}
	if s.config.Allocation.Launcher == nil {
		return errors.New("allocation launcher is unavailable during shutdown")
	}
	return s.config.Allocation.Launcher.Close()
}

func (s *Service) wakeAllocator() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) tenantSpec(organization Organization) TenantSpec {
	var directory string
	if s.config.Allocation != nil && s.config.Allocation.TenantRoot != "" {
		directory = filepath.Join(s.config.Allocation.TenantRoot, organization.ID)
	}
	return TenantSpec{
		Icons:           tenantIconStore{service: s, allocation: organization},
		ArchiveContents: attachment.ArchiveContents{Storage: archiveStorage(s.attachments)},
		Organization:    organization, Directory: directory,
		Socket: strings.TrimPrefix(organization.Endpoint, "unix:"), PublicURL: s.config.PublicURL, Issuer: s.config.Issuer,
		PublicKey:     cloudassert.PublicKeyOf(s.config.SigningKey),
		RequestBudget: s.tenantRequestBudget(),
		Content: func(ctx context.Context, request entryauthority.ContentRequest) ([]byte, error) {
			return s.tenantContent(ctx, organization, request)
		},
		RunDetails: tenantDetailStore{service: s, allocation: organization},
		ResolveKey: func(ctx context.Context, origin entryauthority.Origin) (cloudassert.Claims, error) {
			return s.resolveTenantKey(ctx, organization, origin)
		},
		ReadArchive: s.tenantArchiveReader(organization),
		Check: func(ctx context.Context) error {
			return s.checkTenant(ctx, organization)
		},
	}
}

const defaultAllocatorPageSize = 32

func (s *Service) allocatorLimit() int {
	if s.config.allocatorPageSize > 0 {
		return s.config.allocatorPageSize
	}
	return defaultAllocatorPageSize
}

func (s *Service) provisionDue(ctx context.Context) {
	limit := s.allocatorLimit()
	now := s.config.Now().UTC()
	due, err := s.dueOrganizations(ctx, now, s.provisioningCursor, limit)
	if err != nil {
		return
	}
	if len(due) == 0 && s.provisioningCursor != "" {
		s.provisioningCursor = ""
		due, err = s.dueOrganizations(ctx, now, "", limit)
		if err != nil {
			return
		}
	}
	if len(due) == limit {
		s.provisioningCursor = due[len(due)-1].ID
	} else {
		s.provisioningCursor = ""
	}
	for _, organization := range due {
		if ctx.Err() != nil {
			return
		}
		s.provision(ctx, organization)
	}
}

func (s *Service) dueOrganizations(ctx context.Context, now time.Time, afterID string, limit int) (_ []Organization, resultErr error) {
	rows, err := s.registry.store.db.QueryContext(
		ctx,
		organizationSelect+" WHERE managed = true AND state IN ('requested','allocating') AND (next_attempt_at IS NULL OR next_attempt_at <= $1) AND ($2 = '' OR id > $2) ORDER BY id LIMIT $3",
		now.UTC(), afterID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer closeEntryRows(rows, &resultErr)
	var due []Organization
	for rows.Next() {
		organization, err := scanOrganization(rows)
		if err != nil {
			return nil, err
		}
		due = append(due, organization)
	}
	return due, rows.Err()
}

func (s *Service) provision(ctx context.Context, organization Organization) {
	for organization.State == "requested" || organization.State == "allocating" {
		step := nextStep(organization.Step)
		if step == "publish" {
			s.reloadMu.Lock()
			defer s.reloadMu.Unlock()
		}
		err := s.runStep(ctx, &organization, step)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			s.recordFailure(ctx, organization, step, err)
			return
		}
		organization.Step, organization.Attempts = step, 0
		if step == "publish" {
			organization.State = "ready"
		}
		if _, err := s.registry.store.db.ExecOrganizationMutation(ctx, organization.ID, "UPDATE platform.organizations SET state = $1, provider_id = $2, step = $3, attempts = 0, next_attempt_at = NULL, error_code = '', error_detail = '', updated_at = $4 WHERE id = $5",
			organization.State, organization.ProviderID, step, formatTime(s.config.Now()), organization.ID); err != nil {
			return
		}
	}
}

func (s *Service) recordFailure(ctx context.Context, organization Organization, step string, cause error) {
	var terminal terminalError
	attempts := organization.Attempts + 1
	state, code, next := organization.State, "", formatTime(s.config.Now().Add(min(time.Duration(1<<min(attempts, 6))*5*time.Second, 5*time.Minute)))
	switch {
	case errors.Is(cause, errCapacity):
		state, code, next = "failed", "capacity", ""
	case errors.As(cause, &terminal):
		state, code, next = "failed", terminal.code, ""
	case attempts >= s.config.Allocation.RetryLimit:
		state, code, next = "failed", step+"_failed", ""
	}
	if state == "failed" && step == "tenant_start" {
		cause = errors.Join(cause, s.config.Allocation.Launcher.Stop(organization.ID))
	}
	detail := failureDetail(cause)
	s.config.Logger.Warn("organization provisioning step failed", "organization", organization.ID, "step", step, "attempt", attempts, "retry_limit", s.config.Allocation.RetryLimit, "state", state, "detail", detail)
	if _, err := s.registry.store.db.ExecOrganizationMutation(ctx, organization.ID, "UPDATE platform.organizations SET state = $1, attempts = $2, next_attempt_at = NULLIF($3, '')::timestamptz, error_code = $4, error_detail = $5, updated_at = $6 WHERE id = $7",
		state, attempts, next, code, detail, formatTime(s.config.Now()), organization.ID); err != nil {
		s.config.Logger.Warn("organization provisioning state could not be recorded", "organization", organization.ID)
	}
}

func (s *Service) runStep(ctx context.Context, organization *Organization, step string) error {
	allocation := s.config.Allocation
	switch step {
	case "admission":
		if err := s.admit(ctx, organization.ID); err != nil {
			return err
		}
		organization.State = "allocating"
		return nil
	case "provider_organization":
		if organization.ProviderID != "" {
			return nil
		}
		created, err := s.config.Provider.CreateOrganization(ctx, organization.ID, organization.Name)
		if err != nil {
			return err
		}
		if created.ExternalID != "" && created.ExternalID != organization.ID || !safeID(created.ID) {
			return terminalError{code: "provider_organization_conflict"}
		}
		organization.ProviderID = created.ID
		return nil
	case "owner_membership":
		memberships, err := s.config.Provider.Memberships(ctx, organization.CreatorSubject, organization.ProviderID)
		if err != nil {
			return err
		}
		for _, membership := range memberships {
			if membership.UserID == organization.CreatorSubject && membership.OrganizationID == organization.ProviderID && membership.Status == "active" {
				if membership.Role.Slug != "owner" {
					return terminalError{code: "owner_conflict"}
				}
				return nil
			}
		}
		_, err = s.config.Provider.CreateMembership(ctx, organization.CreatorSubject, organization.ProviderID, "owner")
		return err
	case "tenant_files":
		if s.sharedHub != nil {
			return s.sharedHub.ProvisionTenant(ctx, *organization)
		}
		for _, directory := range []string{allocation.TenantRoot, allocation.SocketRoot, filepath.Join(allocation.TenantRoot, organization.ID)} {
			if err := os.MkdirAll(directory, 0o700); err != nil {
				return err
			}
			err := os.Chmod(directory, 0o700) // #nosec G302 -- directories need the owner execute bit and stay private to the service user.
			if err != nil {
				return err
			}
		}
		return nil
	case "tenant_start":
		if err := allocation.Launcher.Start(ctx, s.tenantSpec(*organization)); err != nil {
			return err
		}
		deadline := time.Now().Add(s.config.tenantStartTimeout)
		for {
			err := s.checkTenant(ctx, *organization)
			if err == nil {
				return s.refreshGitHubRoutes(ctx, *organization)
			}
			if failure := allocation.Launcher.Failure(organization.ID); failure != nil {
				return terminalError{code: "tenant_start_failed", detail: failure.Error()}
			}
			if time.Now().After(deadline) {
				detail := fmt.Sprintf("the tenant Hub did not become healthy within %s", s.config.tenantStartTimeout)
				return detailedError{detail: detail, cause: err}
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
	case "owner_bootstrap":
		status, err := s.serviceRequest(ctx, *organization, "/internal/v1/owner/bootstrap", map[string]string{"organization_name": organization.Name}, func(claims *cloudassert.Claims) {
			claims.Subject, claims.Email = organization.CreatorSubject, organization.CreatorEmail
		})
		switch {
		case err != nil:
			return err
		case status == http.StatusConflict || status == http.StatusForbidden:
			return terminalError{code: "owner_bootstrap_conflict"}
		case status != http.StatusNoContent:
			return errors.New("owner bootstrap failed")
		}
		return nil
	case "publish":
		if err := s.publishTenantRuntime(ctx, *organization); err != nil {
			return err
		}
		organization.State = "ready"
		return nil
	}
	return errors.New("unknown provisioning step")
}

func (s *Service) admissionLoad(ctx context.Context, id string) (holding, allocating int, err error) {
	err = s.registry.store.db.QueryRowContext(ctx, `SELECT
  (SELECT count(*) FROM platform.organizations WHERE managed = true AND id != $1 AND (state IN ('allocating','ready','disabled','deleting') OR state = 'failed' AND step NOT IN ('', 'admission'))),
  (SELECT count(*) FROM platform.organizations WHERE managed = true AND id != $2 AND state = 'allocating')`, id, id).Scan(&holding, &allocating)
	return holding, allocating, err
}

func (s *Service) admit(ctx context.Context, id string) error {
	allocation := s.config.Allocation
	_, allocating, err := s.admissionLoad(ctx, id)
	if err != nil {
		return err
	}
	if allocating >= allocation.MaxConcurrent {
		return errCapacity
	}
	if allocation.MinFreeDiskBytes > 0 {
		root := allocation.TenantRoot
		if root == "" {
			root = s.config.StateDir
		}
		if err := os.MkdirAll(root, 0o700); err != nil {
			return err
		}
		if free, ok := freeDiskBytes(root); !ok || free < allocation.MinFreeDiskBytes {
			return errCapacity
		}
	}
	if allocation.MinAvailableMemoryBytes > 0 {
		if available, ok := availableMemoryBytes(); !ok || available < allocation.MinAvailableMemoryBytes {
			return errCapacity
		}
	}
	return nil
}

type signupAllowlist struct {
	emails  []string
	domains []string
}

func (s *Service) currentSignupAllowlist() signupAllowlist {
	if allowlist := s.allowlist.Load(); allowlist != nil {
		return *allowlist
	}
	if allocation := s.config.Allocation; allocation != nil {
		return signupAllowlist{emails: allocation.AllowedEmails, domains: allocation.AllowedDomains}
	}
	return signupAllowlist{}
}

func (s *Service) signupAllowed(email string) bool {
	allowlist := s.currentSignupAllowlist()
	if len(allowlist.emails) == 0 && len(allowlist.domains) == 0 {
		return true
	}
	if listed(allowlist.emails, email) {
		return true
	}
	_, domain, ok := strings.Cut(strings.ToLower(email), "@")
	return ok && listed(allowlist.domains, domain)
}

func (s *Service) newOrganizationPage(c echo.Context) error {
	if s.config.Allocation == nil {
		return c.JSON(http.StatusNotFound, map[string]string{"code": "not_found", "message": "Resource was not found"})
	}
	session, err := s.session(c)
	if err != nil {
		if entryAuthStatus(err, http.StatusUnauthorized) == http.StatusServiceUnavailable {
			return c.NoContent(http.StatusServiceUnavailable)
		}
		return c.Redirect(http.StatusSeeOther, "/auth/oidc/start?return=%2Forganizations")
	}
	key, err := cloudassert.NewID()
	if err != nil {
		return s.denied(c, http.StatusServiceUnavailable, "Organization creation is temporarily unavailable")
	}
	used, prices, err := s.creationPlans(c.Request().Context(), session)
	if err != nil {
		return s.denied(c, http.StatusServiceUnavailable, "Organization plans are temporarily unavailable")
	}
	if served, err := s.clientShell(c); served || err != nil {
		return err
	}
	return s.render(c, http.StatusOK, templates.HostedPageData{FreeSlotUsed: used, BillingPrices: prices, Mode: "create", Title: "Create organization", Email: session.Email, CSRF: cloudassert.CSRFToken(session.CSRFSecret, ""), CreationKey: key})
}

func (s *Service) createOrganization(c echo.Context) error {
	if s.config.Allocation == nil {
		return c.JSON(http.StatusNotFound, map[string]string{"code": "not_found", "message": "Resource was not found"})
	}
	wantJSON := wantsJSON(c)
	session, err := s.session(c)
	if err != nil {
		if entryAuthStatus(err, http.StatusUnauthorized) == http.StatusServiceUnavailable {
			return c.NoContent(http.StatusServiceUnavailable)
		}
		return s.refuse(c, http.StatusUnauthorized, "unauthenticated", "Sign in to create an organization")
	}
	if !s.csrfValid(c, session, "") {
		return s.refuse(c, http.StatusForbidden, "invalid_csrf", "Reload the page and try again")
	}
	if err := parseForm(c); err != nil {
		if isRequestBodyTooLarge(err) {
			return s.refuse(c, http.StatusRequestEntityTooLarge, "payload_too_large", "Request body is too large")
		}
		return s.refuse(c, http.StatusBadRequest, "invalid_request", "The form submission could not be read")
	}
	name, key := strings.TrimSpace(c.FormValue("name")), c.FormValue("creation_key")
	price := c.FormValue("price")
	id, err := s.createOrganizationFor(c.Request().Context(), session, name, key, price)
	switch {
	case errors.Is(err, errIntentConflict):
		return s.refuse(c, http.StatusConflict, "intent_conflict", "This creation request was already used with a different name")
	case errors.Is(err, errPaidPlanRequired):
		return s.refuse(c, http.StatusUnprocessableEntity, "paid_plan_required", "Your Free organization slot is used. Choose a paid plan for this organization.")
	case errors.Is(err, operatortool.ErrAccessDenied):
		if session.Identity.SupportActor != "" {
			return s.refuse(c, http.StatusForbidden, "staff_session", "Support sessions cannot create customer organizations")
		}
		return s.refuse(c, http.StatusForbidden, "not_eligible", "This account cannot create customer organizations")
	case errors.Is(err, operatortool.ErrInvalidArguments):
		return s.refuse(c, http.StatusUnprocessableEntity, "invalid_name", "Enter an organization name of at most 120 characters")
	case err != nil:
		return s.refuse(c, http.StatusServiceUnavailable, "unavailable", "Organization creation is temporarily unavailable")
	}

	if wantJSON {
		return s.next(c, http.StatusCreated, "/organizations/"+id+"/provisioning", map[string]any{"organization": map[string]string{"id": id, "name": name}})
	}
	return c.Redirect(http.StatusSeeOther, "/organizations/"+id+"/provisioning")
}

var (
	errIntentConflict   = errors.New("creation intent conflict")
	errPaidPlanRequired = errors.New("paid plan required")
)

func (s *Service) recordIntent(ctx context.Context, session accountSession, key, fingerprint, name, price string) (_ string, resultErr error) {
	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	bypass, err := s.readEntitlementAdministrator(ctx, session)
	if err != nil {
		return "", err
	}
	plan := ""
	if s.notifications != nil {
		plan = s.platformNotificationPlan(ctx, price)
	}
	tx, err := s.registry.store.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.cleanup(ctx, &resultErr)
	var existing, existingFingerprint string
	err = tx.QueryRowContext(ctx, "SELECT organization_id, fingerprint FROM platform.organization_intents WHERE subject = $1 AND idempotency_key = $2", session.Subject, key).Scan(&existing, &existingFingerprint)
	if err == nil {
		if existingFingerprint != fingerprint {
			return "", errIntentConflict
		}
		return existing, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if !bypass && price == "" {
		used, err := s.freeSlotUsed(ctx, tx, session)
		if err != nil {
			return "", err
		}
		if used {
			return "", errPaidPlanRequired
		}
	}
	random, err := cloudassert.NewID()
	if err != nil {
		return "", err
	}
	id := "org_" + random[:20]
	now := formatTime(s.config.Now())
	if _, err := tx.ExecOrganizationMutation(ctx, id, "INSERT INTO platform.organizations(id,provider_id,name,state,endpoint,generation,managed,creator_subject,creator_email,checkout_price,created_at,updated_at) VALUES ($1,'',$2,'requested',$3,1,true,$4,$5,$6,$7,$8)",
		id, name, "unix:"+filepath.Join(s.config.Allocation.SocketRoot, id+".sock"), session.Subject, strings.ToLower(session.Email), price, now, now); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO platform.organization_intents(subject,idempotency_key,fingerprint,organization_id,created_at) VALUES ($1,$2,$3,$4,$5)", session.Subject, key, fingerprint, id, now); err != nil {
		return "", err
	}
	if s.notifications != nil {
		if err := enqueuePlatformNotification(ctx, tx, "organization", id, session.Email, name, plan, now); err != nil {
			return "", err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	s.wakePlatformNotifications()
	return id, nil
}

func (s *Service) canCreate(_ context.Context, session accountSession) (bool, error) {
	return s.config.Allocation != nil && session.Identity.SupportActor == "" && s.signupAllowed(session.Email), nil
}

func (s *Service) creatorOrganization(c echo.Context) (accountSession, Organization, error) {
	session, err := s.session(c)
	if err != nil {
		return accountSession{}, Organization{}, err
	}
	organization, err := s.creatorOrganizationFor(c.Request().Context(), session, c.Param("organization"))
	return session, organization, err
}

func (s *Service) creatorOrganizationFor(ctx context.Context, session accountSession, id string) (Organization, error) {
	if s.config.Allocation == nil {
		return Organization{}, operatoradmin.ErrUnavailable
	}
	organization, err := s.registry.OrganizationFresh(ctx, id)
	if err != nil {
		return Organization{}, err
	}
	if !organization.Managed || organization.CreatorSubject != session.Subject || organization.State == "deleted" {
		return Organization{}, operatortool.ErrAccessDenied
	}
	return organization, nil
}

// provisioningResult deliberately excludes allocation diagnostics, provider
// payloads and credentials. Browser diagnostics remain in provisioningStatus.
type provisioningResult struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	State     string `json:"state"`
	Step      string `json:"step"`
	CanResume bool   `json:"can_resume"`
	Next      string `json:"next,omitempty"`
}

func (s *Service) provisioningResult(organization Organization) (provisioningResult, error) {
	if !ValidOrganizationID(organization.ID) || len(organization.Name) > 120 || len(organization.State) > 64 || len(organization.Step) > 64 {
		return provisioningResult{}, operatoradmin.ErrUnavailable
	}
	result := provisioningResult{ID: organization.ID, Name: organization.Name, State: organization.State, Step: organization.Step, CanResume: provisioningRetryable(organization)}
	if organization.State == "ready" {
		result.Next = s.creationDestination(organization)
	}
	return result, nil
}

func (s *Service) resumeProvisioningFor(ctx context.Context, session accountSession, id string) (Organization, error) {
	organization, err := s.creatorOrganizationFor(ctx, session, id)
	if err != nil {
		return Organization{}, err
	}
	return s.resumeOrganization(ctx, organization)
}

func (s *Service) resumeOrganization(ctx context.Context, organization Organization) (Organization, error) {
	if !provisioningRetryable(organization) {
		return organization, nil
	}
	state := "allocating"
	if organization.Step == "" {
		state = "requested"
	}
	if _, err := s.registry.store.db.ExecOrganizationMutation(ctx, organization.ID, "UPDATE platform.organizations SET state = $1, attempts = 0, next_attempt_at = NULL, error_code = '', error_detail = '', updated_at = $2 WHERE id = $3 AND state = 'failed'", state, formatTime(s.config.Now()), organization.ID); err != nil {
		return Organization{}, err
	}
	s.wakeAllocator()
	return s.registry.OrganizationFresh(ctx, organization.ID)
}

func provisioningRetryable(organization Organization) bool {
	return organization.State == "failed" && (organization.ErrorCode == "capacity" || strings.HasSuffix(organization.ErrorCode, "_failed"))
}

func (s *Service) retryLimit() int {
	if s.config.Allocation == nil {
		return 0
	}
	return s.config.Allocation.RetryLimit
}

func provisioningStatus(organization Organization, retryLimit int) templates.HostedProvisioning {
	status := templates.HostedProvisioning{ID: organization.ID, Name: organization.Name, State: organization.State, Step: organization.Step, CanResume: provisioningRetryable(organization)}
	reason := ""
	if organization.ErrorDetail != "" {
		reason = ": " + organization.ErrorDetail
	}
	switch {
	case organization.ErrorCode == "capacity":
		status.Error = "The service is at capacity. Your request is saved; resume it later without creating another organization."
	case organization.State == "failed":
		status.Error = "Setup stopped (" + organization.ErrorCode + ")" + reason + ". Your request and any completed steps are kept."
	case organization.Attempts > 0 && reason != "":
		status.Error = fmt.Sprintf("Attempt %d of %d failed%s. Retrying automatically.", organization.Attempts, retryLimit, reason)
	}
	return status
}

func (s *Service) provisioningPage(c echo.Context) error {
	session, organization, err := s.creatorOrganization(c)
	if err != nil {
		if entryAuthStatus(err, http.StatusNotFound) == http.StatusServiceUnavailable {
			return c.NoContent(http.StatusServiceUnavailable)
		}
		return s.denied(c, http.StatusNotFound, "This organization is unavailable")
	}
	if organization.State == "ready" {
		return c.Redirect(http.StatusSeeOther, s.creationDestination(organization))
	}
	if served, err := s.clientShell(c); served || err != nil {
		return err
	}
	return s.render(c, http.StatusOK, templates.HostedPageData{Mode: "provisioning", Title: "Setting up " + organization.Name, Email: session.Email, CSRF: cloudassert.CSRFToken(session.CSRFSecret, ""), Provisioning: provisioningStatus(organization, s.retryLimit())})
}

func (s *Service) provisioningJSON(c echo.Context) error {
	_, organization, err := s.creatorOrganization(c)
	if err != nil {
		if entryAuthStatus(err, http.StatusNotFound) == http.StatusServiceUnavailable {
			return c.NoContent(http.StatusServiceUnavailable)
		}
		return c.JSON(http.StatusNotFound, map[string]string{"code": "not_found", "message": "Resource was not found"})
	}
	status := provisioningStatus(organization, s.retryLimit())
	result, err := s.provisioningResult(organization)
	if err != nil {
		return c.JSON(http.StatusServiceUnavailable, map[string]string{"code": "unavailable", "message": "Setup status is unavailable"})
	}
	return c.JSON(http.StatusOK, struct {
		provisioningResult
		Error string `json:"error"`
	}{result, status.Error})
}

func (s *Service) resumeProvisioning(c echo.Context) error {
	session, organization, err := s.creatorOrganization(c)
	if err != nil {
		if entryAuthStatus(err, http.StatusNotFound) == http.StatusServiceUnavailable {
			return c.NoContent(http.StatusServiceUnavailable)
		}
		return s.refuse(c, http.StatusNotFound, "not_found", "This organization is unavailable")
	}
	if !s.csrfValid(c, session, "") {
		return s.refuse(c, http.StatusForbidden, "invalid_csrf", "Reload the page and try again")
	}
	if _, err := s.resumeProvisioningFor(c.Request().Context(), session, organization.ID); err != nil {
		return s.refuse(c, http.StatusServiceUnavailable, "unavailable", "Setup could not be resumed")
	}
	return s.next(c, http.StatusOK, "/organizations/"+organization.ID+"/provisioning", nil)
}

func (s *Service) pendingOrganizations(ctx context.Context, subject string) (_ []templates.HostedOrganizationChoice, resultErr error) {
	rows, err := s.registry.store.db.QueryContext(ctx, organizationSelect+" WHERE managed = true AND creator_subject = $1 AND state IN ('requested','allocating','failed') ORDER BY created_at", subject)
	if err != nil {
		return nil, err
	}
	defer closeEntryRows(rows, &resultErr)
	var result []templates.HostedOrganizationChoice
	for rows.Next() {
		organization, err := scanOrganization(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, templates.HostedOrganizationChoice{ID: organization.ID, Name: organization.Name, Status: organization.State})
	}
	return result, rows.Err()
}

func (s *Service) deleteOrganizationPage(c echo.Context) error {
	session, organization, err := s.ownerOrganization(c)
	if err != nil {
		if entryAuthStatus(err, http.StatusForbidden) == http.StatusServiceUnavailable {
			return c.NoContent(http.StatusServiceUnavailable)
		}
		return s.denied(c, http.StatusForbidden, "Only a current owner can delete this organization")
	}
	return s.render(c, http.StatusOK, templates.HostedPageData{Mode: "delete", Title: "Delete " + organization.Name, Email: session.Email, CSRF: cloudassert.CSRFToken(session.CSRFSecret, organization.ID),
		OrganizationID: organization.ID, OrganizationName: organization.Name})
}

func (s *Service) ownerOrganization(c echo.Context) (accountSession, Organization, error) {
	ctx := c.Request().Context()
	session, err := s.session(c)
	if err != nil {
		return accountSession{}, Organization{}, err
	}
	organization, err := s.ownerOrganizationFor(ctx, session, c.Param("organization"))
	return session, organization, err
}

func (s *Service) deleteOrganization(c echo.Context) error {
	ctx := c.Request().Context()
	session, organization, err := s.ownerOrganization(c)
	if err != nil {
		if entryAuthStatus(err, http.StatusForbidden) == http.StatusServiceUnavailable {
			return c.NoContent(http.StatusServiceUnavailable)
		}
		return s.denied(c, http.StatusForbidden, "Only a current owner can delete this organization")
	}
	if !s.csrfValid(c, session, organization.ID) {
		return s.denied(c, http.StatusUnprocessableEntity, "Type the organization name exactly to confirm deletion")
	}
	if err := parseForm(c); err != nil {
		if isRequestBodyTooLarge(err) {
			return s.denied(c, http.StatusRequestEntityTooLarge, "Request body is too large")
		}
		return s.denied(c, http.StatusBadRequest, "The form submission could not be read")
	}
	confirm := c.FormValue("confirm")
	if confirm != organization.Name {
		return s.denied(c, http.StatusUnprocessableEntity, "Type the organization name exactly to confirm deletion")
	}
	if err := s.deleteOrganizationFor(ctx, session, organization, confirm); err != nil {
		return s.denied(c, http.StatusServiceUnavailable, "Deletion could not be completed")
	}

	return c.Redirect(http.StatusSeeOther, "/organizations")
}

func (s *Service) finishDeletion(ctx context.Context, id string) error {
	unlock := s.attachmentLocks.lock(id, true)
	organization, err := s.registry.OrganizationFresh(ctx, id)
	unlock()
	if err != nil {
		return err
	}
	if organization.State == "deleted" {
		return nil
	}
	if organization.State != "deleting" {
		return ErrOrganizationConflict
	}
	if err := s.eraseOrganizationStorage(ctx, id); err != nil {
		return err
	}

	revoked, err := s.auth.revokeOrganization(ctx, id)
	if err != nil {
		return err
	}
	s.revokeAtTenants(ctx, revoked)
	if err := s.config.Allocation.Launcher.Stop(id); err != nil {
		return err
	}
	_, err = s.registry.store.db.ExecOrganizationMutation(ctx, id, "UPDATE platform.organizations SET state = 'deleted', updated_at = $1 WHERE id = $2 AND state = 'deleting'", formatTime(s.config.Now()), id)
	return err
}

func (s *Service) deletingOrganizations(ctx context.Context, afterID string, limit int) (_ []string, resultErr error) {
	rows, err := s.registry.store.db.QueryContext(
		ctx,
		"SELECT id FROM platform.organizations WHERE managed = true AND state = 'deleting' AND ($1 = '' OR id > $1) ORDER BY id LIMIT $2",
		afterID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer closeEntryRows(rows, &resultErr)
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Service) resumeDeletions(ctx context.Context) {
	limit := s.allocatorLimit()
	ids, err := s.deletingOrganizations(ctx, s.deletionCursor, limit)
	if err != nil {
		return
	}
	if len(ids) == 0 && s.deletionCursor != "" {
		s.deletionCursor = ""
		ids, err = s.deletingOrganizations(ctx, "", limit)
		if err != nil {
			return
		}
	}
	if len(ids) == limit {
		s.deletionCursor = ids[len(ids)-1]
	} else {
		s.deletionCursor = ""
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if err := s.finishDeletion(ctx, id); err != nil {
			s.config.Logger.Warn("organization deletion is still pending", "organization", id)
		}
	}
}

func (a *authStore) revokeOrganization(ctx context.Context, organization string) (_ []authorization, resultErr error) {
	tx, err := a.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.cleanup(ctx, &resultErr)
	items, err := postgresAuthorizations(ctx, tx, authorizationSelector{Kind: lookupOrganization, Organization: organization})
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE platform.authorizations SET revoked_at = $1 WHERE organization_id = $2 AND revoked_at IS NULL", formatTime(a.now()), organization); err != nil {
		return nil, err
	}
	return items, tx.Commit(ctx)
}
