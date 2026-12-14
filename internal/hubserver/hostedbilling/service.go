package hostedbilling

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/billing"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/tenantauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type Scope struct {
	Organization         tracker.OrganizationID
	ProviderOrganization string
}

func (s Scope) expectedIdentityOrganization() string {
	if s.ProviderOrganization != "" {
		return s.ProviderOrganization
	}
	return string(s.Organization)
}

type Checkout struct {
	Key       string          `json:"key"`
	PriceID   string          `json:"price_id"`
	ExpiresAt time.Time       `json:"expires_at"`
	Session   billing.Session `json:"session"`
}

type Destination struct {
	ID        string    `json:"id"`
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

type Authorization func(context.Context) (hubapi.APICredential, error)

type Operation struct {
	Actor     string
	Operation string
	Key       string
	Input     any
}

type Reconciler interface {
	Lock()
	Unlock()
	Reconcile(ctx context.Context) error
}

type Deps struct {
	Repository        tenantstore.Repository
	Details           attachment.DetailStore
	Clock             func() time.Time
	NewID             func() string
	Config            func() *hostedplans.HostedBillingConfig
	ReturnURL         func() string
	Reconciler        Reconciler
	ClaimOperation    func(ctx context.Context, cmd Operation) (bool, json.RawMessage, error)
	CompleteOperation func(ctx context.Context, cmd Operation, value any) (json.RawMessage, error)
	HostedAudit       func(ctx context.Context, identity *auth.HostedIdentity, event, route, project string, status int) error
}

type Service struct {
	repository        tenantstore.Repository
	details           attachment.DetailStore
	clock             func() time.Time
	newID             func() string
	config            func() *hostedplans.HostedBillingConfig
	returnURL         func() string
	reconciler        Reconciler
	claimOperation    func(ctx context.Context, cmd Operation) (bool, json.RawMessage, error)
	completeOperation func(ctx context.Context, cmd Operation, value any) (json.RawMessage, error)
	hostedAudit       func(ctx context.Context, identity *auth.HostedIdentity, event, route, project string, status int) error
}

func New(deps Deps) *Service {
	s := &Service{
		repository:        deps.Repository,
		details:           deps.Details,
		clock:             deps.Clock,
		newID:             deps.NewID,
		config:            deps.Config,
		returnURL:         deps.ReturnURL,
		reconciler:        deps.Reconciler,
		claimOperation:    deps.ClaimOperation,
		completeOperation: deps.CompleteOperation,
		hostedAudit:       deps.HostedAudit,
	}
	if s.clock == nil {
		s.clock = time.Now
	}
	return s
}

func Failure(status int, message string) error {
	return &hubapi.NativeError{Code: "billing_unavailable", Message: message, Status: status}
}

func CheckoutProviderFailure(message string, err error) error {
	status := http.StatusServiceUnavailable
	var failure *billing.StripeError
	if errors.As(err, &failure) && failure.StatusCode >= 400 && failure.StatusCode < 500 {
		status, message = http.StatusBadGateway, "Checkout could not be started; contact support"
	}
	return errors.Join(Failure(status, message), err)
}

func (s *Service) billingConfig() *hostedplans.HostedBillingConfig {
	if s.config == nil {
		return nil
	}
	return s.config()
}

func (s *Service) returnDestination() string {
	if s.returnURL == nil {
		return ""
	}
	return s.returnURL()
}

func (s *Service) validateScope(scope Scope) error {
	if scope.Organization == "" {
		return errors.New("hosted billing tenant scope is required")
	}
	return nil
}

func credentialMatchesScope(credential hubapi.APICredential, scope Scope) bool {
	if credential.Hosted == nil || credential.HostedRole != "owner" || credential.Hosted.SupportActor != "" {
		return false
	}
	expected := scope.expectedIdentityOrganization()
	return expected != "" && credential.Hosted.OrganizationID == expected
}

func (s *Service) authorizeScope(ctx context.Context, scope Scope, authorize Authorization) (hubapi.APICredential, error) {
	if err := s.validateScope(scope); err != nil {
		return hubapi.APICredential{}, err
	}
	if authorize == nil {
		return hubapi.APICredential{}, auth.ErrHostedIdentity
	}
	credential, err := authorize(ctx)
	if err != nil {
		return hubapi.APICredential{}, err
	}
	if !credentialMatchesScope(credential, scope) {
		return hubapi.APICredential{}, auth.ErrHostedIdentity
	}
	return credential, nil
}

func (s *Service) readTenant(ctx context.Context, scope Scope, run func(tenantstore.Reader) error) error {
	if err := s.validateScope(scope); err != nil {
		return err
	}
	if s.repository == nil {
		return errors.New("billing repository is unavailable")
	}
	return hubapi.FromFeatureError(s.repository.ReadTenant(ctx, scope.Organization, corestore.Serving, run))
}

func (s *Service) writeTenant(ctx context.Context, scope Scope, run func(tenantstore.Writer) error) error {
	if err := s.validateScope(scope); err != nil {
		return err
	}
	if s.repository == nil {
		return errors.New("billing repository is unavailable")
	}
	return hubapi.FromFeatureError(s.repository.WriteTenant(ctx, scope.Organization, corestore.Serving, run))
}

func (s *Service) binding(ctx context.Context, scope Scope, cfg *hostedplans.HostedBillingConfig) (billing.Binding, error) {
	var result billing.Binding
	err := s.readTenant(ctx, scope, func(reader tenantstore.Reader) error {
		account, err := reader.BillingAccount(ctx)
		if err != nil {
			return err
		}
		if account.Binding.AccountID != cfg.AccountID || account.Mode != cfg.CreditMode() {
			return errors.New("hosted Stripe binding belongs to a different account or mode")
		}
		result = account.Binding
		return nil
	})
	if errors.Is(err, corestore.ErrNotFound) && !errors.Is(err, tenantauth.ErrUnavailable) {
		return billing.Binding{}, hostedplans.ErrBillingUnbound
	}
	return result, err
}

func (s *Service) readBillingState(ctx context.Context, scope Scope) (hostedplans.BillingState, error) {
	var result hostedplans.BillingState
	err := s.readTenant(ctx, scope, func(reader tenantstore.Reader) error {
		account, err := reader.BillingAccount(ctx)
		if errors.Is(err, corestore.ErrNotFound) {
			result.Status = "free"
			return nil
		}
		if err != nil {
			return err
		}
		result = hostedplans.BillingState{
			Snapshot:    account.Snapshot,
			Status:      account.Status,
			Plan:        hostedplans.PlanReference{ID: account.Plan.ID, Version: account.Plan.Version},
			PaidThrough: account.PaidThrough,
			AccessUntil: account.AccessUntil,
			GraceUntil:  account.GraceUntil,
		}
		return nil
	})
	return result, err
}

func (s *Service) Checkout(ctx context.Context, scope Scope, authorize Authorization, price, key string) (Destination, error) {
	if _, err := s.authorizeScope(ctx, scope, authorize); err != nil {
		return Destination{}, err
	}
	cfg := s.billingConfig()
	if s.reconciler == nil || cfg == nil {
		return Destination{}, Failure(http.StatusServiceUnavailable, "Subscription checkout is unavailable")
	}
	s.reconciler.Lock()
	defer s.reconciler.Unlock()
	credential, err := s.authorizeScope(ctx, scope, authorize)
	if err != nil {
		return Destination{}, err
	}
	if cfg.CheckoutDisabled {
		return Destination{}, Failure(http.StatusServiceUnavailable, "New subscriptions are paused")
	}
	approved := false
	for _, configured := range cfg.Prices {
		approved = approved || configured.PriceID == price
	}
	if !approved {
		return Destination{}, Failure(http.StatusBadRequest, "Choose an approved subscription plan")
	}
	returnURL := s.returnDestination()
	command := Operation{
		Actor:     credential.ID,
		Operation: "billing.checkout",
		Key:       key,
		Input:     struct{ Price, Account, Mode, ReturnURL string }{price, cfg.AccountID, cfg.CreditMode(), returnURL},
	}
	if key != "" && s.claimOperation != nil {
		_, response, err := s.claimOperation(ctx, command)
		if err != nil && !errors.Is(err, mutation.ErrUncertain) {
			return Destination{}, err
		}
		if response != nil {
			var result Destination
			err := json.Unmarshal(response, &result)
			return result, err
		}
	}
	binding, err := s.EnsureCustomer(ctx, scope, credential.Hosted.Subject)
	if errors.Is(err, billing.ErrCustomerConflict) {
		return Destination{}, Failure(http.StatusConflict, "Billing needs operator repair before a purchase")
	}
	if err != nil {
		return Destination{}, CheckoutProviderFailure("Billing is temporarily unavailable; retry the same purchase", fmt.Errorf("ensure billing customer: %w", err))
	}
	if err := s.reconciler.Reconcile(ctx); err != nil {
		return Destination{}, CheckoutProviderFailure("Billing is temporarily unavailable", fmt.Errorf("reconcile billing: %w", err))
	}
	state, err := s.readBillingState(ctx, scope)
	if err != nil {
		return Destination{}, err
	}
	if state.Snapshot.SubscriptionID != "" || state.Status == "multiple_subscriptions" {
		return Destination{}, Failure(http.StatusConflict, "Manage the existing subscription through the billing portal")
	}
	checkout, err := s.prepareCheckout(ctx, scope, credential.Hosted.Subject, price)
	if err != nil {
		return Destination{}, Failure(http.StatusConflict, "A different checkout is pending")
	}
	if checkout.Session.URL == "" {
		providerCtx, cancel := context.WithTimeout(ctx, billing.ProviderCallTimeout)
		session, err := cfg.Provider.Checkout(providerCtx, billing.CheckoutRequest{
			Binding:        binding,
			PriceID:        checkout.PriceID,
			IdempotencyKey: checkout.Key,
			ExpiresAt:      checkout.ExpiresAt,
			ReturnURL:      returnURL,
		})
		cancel()
		if err != nil {
			var stripeErr *billing.StripeError
			if errors.As(err, &stripeErr) && stripeErr.StatusCode >= 400 && stripeErr.StatusCode < 500 && stripeErr.Method == http.MethodPost && stripeErr.Path == "checkout/sessions" {
				err = errors.Join(err, s.SaveCheckout(ctx, scope, credential.Hosted.Subject, Checkout{}, "checkout_rejected"))
			}
			return Destination{}, CheckoutProviderFailure("Checkout is temporarily unavailable; retry the same purchase", fmt.Errorf("create billing checkout: %w", err))
		}
		checkout.Session = session
		if err := s.SaveCheckout(ctx, scope, credential.Hosted.Subject, checkout, "checkout_created"); err != nil {
			return Destination{}, err
		}
	}
	result := Destination{ID: checkout.Session.ID, URL: checkout.Session.URL, ExpiresAt: checkout.ExpiresAt}
	if key != "" && s.completeOperation != nil {
		if _, err := s.completeOperation(ctx, command, result); err != nil {
			return Destination{}, err
		}
	}
	return result, nil
}

func (s *Service) Portal(ctx context.Context, scope Scope, authorize Authorization, key string) (Destination, error) {
	if _, err := s.authorizeScope(ctx, scope, authorize); err != nil {
		return Destination{}, err
	}
	cfg := s.billingConfig()
	if cfg == nil {
		return Destination{}, Failure(http.StatusServiceUnavailable, "Billing portal is unavailable")
	}
	credential, err := s.authorizeScope(ctx, scope, authorize)
	if err != nil {
		return Destination{}, err
	}
	binding, err := s.binding(ctx, scope, cfg)
	if errors.Is(err, hostedplans.ErrBillingUnbound) {
		return Destination{}, Failure(http.StatusConflict, "There is no subscription to manage")
	}
	if err != nil {
		return Destination{}, Failure(http.StatusServiceUnavailable, "Billing is temporarily unavailable")
	}
	returnURL := s.returnDestination()
	command := Operation{
		Actor:     credential.ID,
		Operation: "billing.portal",
		Key:       key,
		Input: struct {
			Configuration, ReturnURL, Mode string
			Binding                        billing.Binding
		}{cfg.PortalConfigurationID, returnURL, cfg.CreditMode(), binding},
	}
	if key != "" && s.claimOperation != nil {
		_, response, err := s.claimOperation(ctx, command)
		if err != nil {
			return Destination{}, err
		}
		if response != nil {
			var result Destination
			err := json.Unmarshal(response, &result)
			return result, err
		}
	}
	if s.hostedAudit != nil {
		if err := s.hostedAudit(ctx, credential.Hosted, "billing_portal_requested", "/organization/billing/portal", "", http.StatusOK); err != nil {
			return Destination{}, err
		}
	}
	if err := s.recordAction(ctx, scope, credential.Hosted.Subject, "portal_requested"); err != nil {
		return Destination{}, err
	}
	providerCtx, cancel := context.WithTimeout(ctx, billing.ProviderCallTimeout)
	session, err := cfg.Provider.Portal(providerCtx, binding, cfg.PortalConfigurationID, returnURL)
	cancel()
	if err != nil {
		return Destination{}, errors.Join(Failure(http.StatusServiceUnavailable, "Billing portal is temporarily unavailable"), fmt.Errorf("create billing portal: %w", err))
	}
	result := Destination{ID: session.ID, URL: session.URL}
	if key != "" && s.completeOperation != nil {
		if _, err := s.completeOperation(ctx, command, result); err != nil {
			return Destination{}, err
		}
	}
	return result, nil
}

func (s *Service) prepareCheckout(ctx context.Context, scope Scope, actor, price string) (Checkout, error) {
	var checkout Checkout
	err := s.readTenant(ctx, scope, func(reader tenantstore.Reader) error {
		account, err := reader.BillingAccount(ctx)
		if err != nil {
			return err
		}
		checkout = Checkout{
			Key:       account.Checkout.Key,
			PriceID:   account.Checkout.PriceID,
			ExpiresAt: account.Checkout.ExpiresAt,
			Session:   account.Checkout.Session,
		}
		return nil
	})
	if err != nil {
		return checkout, err
	}
	now := s.clock()
	if checkout.ExpiresAt.After(now) {
		if checkout.PriceID != price {
			return checkout, errors.New("a different checkout is pending")
		}
		return checkout, nil
	}
	if s.newID == nil {
		return checkout, errors.New("hosted billing checkout id generator is unavailable")
	}
	checkout = Checkout{
		Key:       "detent_" + s.newID(),
		PriceID:   price,
		ExpiresAt: now.Truncate(time.Second).Add(time.Hour),
	}
	return checkout, s.SaveCheckout(ctx, scope, actor, checkout, "checkout_requested")
}

func (s *Service) SaveCheckout(ctx context.Context, scope Scope, actor string, checkout Checkout, action string) error {
	if err := s.validateScope(scope); err != nil {
		return err
	}
	audit, err := json.Marshal(struct {
		Key     string `json:"request_id"`
		PriceID string `json:"price_id"`
	}{checkout.Key, checkout.PriceID})
	if err != nil {
		return err
	}
	if s.details == nil {
		return errors.New("hosted billing audit storage is unavailable")
	}
	archive, err := s.details.StoreDetail(ctx, string(scope.Organization), audit)
	if err != nil {
		return err
	}
	return s.writeTenant(ctx, scope, func(writer tenantstore.Writer) error {
		account, err := writer.BillingAccount(ctx)
		if err != nil {
			return err
		}
		account.Checkout = billingstore.Checkout{
			Key:       checkout.Key,
			PriceID:   checkout.PriceID,
			ExpiresAt: checkout.ExpiresAt,
			Session:   checkout.Session,
		}
		if err := writer.SetBillingAccount(ctx, account); err != nil {
			return err
		}
		return writer.CreateBillingAudit(ctx, billingstore.Audit{
			OrganizationID: scope.Organization,
			ActorID:        actor,
			Action:         action,
			RecordedAt:     s.clock().UTC(),
			Reference:      billingstore.AuditReferenceFromArchive(archive),
		})
	})
}

func (s *Service) recordAction(ctx context.Context, scope Scope, actor, action string) error {
	if err := s.validateScope(scope); err != nil {
		return err
	}
	if s.details == nil {
		return errors.New("hosted billing audit storage is unavailable")
	}
	raw, err := json.Marshal(map[string]string{"action": action})
	if err != nil {
		return err
	}
	archive, err := s.details.StoreDetail(ctx, string(scope.Organization), raw)
	if err != nil {
		return err
	}
	return s.writeTenant(ctx, scope, func(writer tenantstore.Writer) error {
		return writer.CreateBillingAudit(ctx, billingstore.Audit{
			OrganizationID: scope.Organization,
			ActorID:        actor,
			Action:         action,
			RecordedAt:     s.clock().UTC(),
			Reference:      billingstore.AuditReferenceFromArchive(archive),
		})
	})
}

func (s *Service) EnsureCustomer(ctx context.Context, scope Scope, actor string) (billing.Binding, error) {
	if err := s.validateScope(scope); err != nil {
		return billing.Binding{}, err
	}
	cfg := s.billingConfig()
	if cfg == nil {
		return billing.Binding{}, hostedplans.ErrBillingUnbound
	}
	binding, err := s.binding(ctx, scope, cfg)
	if !errors.Is(err, hostedplans.ErrBillingUnbound) {
		return binding, err
	}
	provider, ok := cfg.Provider.(billing.CustomerProvider)
	if !ok {
		return billing.Binding{}, errors.New("billing provider cannot create customers")
	}
	return s.ensureCustomerRecord(ctx, scope, actor, cfg, provider)
}

func (s *Service) ensureCustomerRecord(ctx context.Context, scope Scope, actor string, cfg *hostedplans.HostedBillingConfig, provider billing.CustomerProvider) (billing.Binding, error) {
	organization := string(scope.Organization)
	key := "detent-customer-" + cfg.AccountID + "-" + cfg.CreditMode() + "-" + organization
	now := s.clock().UTC()
	intent := billingstore.CustomerIntent{
		OrganizationID: scope.Organization,
		AccountID:      cfg.AccountID,
		Mode:           cfg.CreditMode(),
		IdempotencyKey: key,
		State:          "pending",
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := s.writeTenant(ctx, scope, func(writer tenantstore.Writer) error {
		return writer.CreateBillingCustomerIntent(ctx, intent)
	}); err != nil {
		return billing.Binding{}, err
	}
	var existing billingstore.CustomerIntent
	if err := s.readTenant(ctx, scope, func(reader tenantstore.Reader) error {
		var err error
		existing, err = reader.BillingCustomerIntent(ctx)
		return err
	}); err != nil {
		return billing.Binding{}, err
	}
	if existing.State == "conflict" {
		return billing.Binding{}, billing.ErrCustomerConflict
	}
	if existing.AccountID != cfg.AccountID || existing.Mode != cfg.CreditMode() || existing.IdempotencyKey != key {
		return billing.Binding{}, errors.New("a pending billing customer belongs to a different account or mode")
	}
	providerCtx, cancel := context.WithTimeout(ctx, billing.ProviderCallTimeout)
	customer, err := provider.EnsureCustomer(providerCtx, billing.CustomerRequest{
		AccountID:      cfg.AccountID,
		OrganizationID: organization,
		IdempotencyKey: key,
	})
	cancel()
	if errors.Is(err, billing.ErrCustomerConflict) {
		existing.State, existing.UpdatedAt = "conflict", s.clock().UTC()
		if updateErr := s.writeTenant(ctx, scope, func(writer tenantstore.Writer) error {
			return writer.SetBillingCustomerIntent(ctx, existing)
		}); updateErr != nil {
			return billing.Binding{}, errors.Join(err, updateErr)
		}
		return billing.Binding{}, err
	}
	if err != nil {
		return billing.Binding{}, err
	}
	audit, err := json.Marshal(map[string]string{"status": "customer_bound", "mode": cfg.CreditMode()})
	if err != nil {
		return billing.Binding{}, err
	}
	if s.details == nil {
		return billing.Binding{}, errors.New("hosted billing audit storage is unavailable")
	}
	archive, err := s.details.StoreDetail(ctx, organization, audit)
	if err != nil {
		return billing.Binding{}, err
	}
	existing.State, existing.CustomerID, existing.UpdatedAt = "bound", customer, s.clock().UTC()
	err = s.writeTenant(ctx, scope, func(writer tenantstore.Writer) error {
		account, err := writer.BillingAccount(ctx)
		if errors.Is(err, corestore.ErrNotFound) {
			account = billingstore.Account{
				OrganizationID: scope.Organization,
				Mode:           cfg.CreditMode(),
				Binding: billing.Binding{
					OrganizationID: organization,
					AccountID:      cfg.AccountID,
					CustomerID:     customer,
				},
				Status: "free",
			}
		} else if err != nil {
			return err
		} else if account.Binding.AccountID != cfg.AccountID || account.Binding.CustomerID != customer || account.Mode != cfg.CreditMode() {
			return billing.ErrCustomerConflict
		}
		if err := writer.SetBillingAccount(ctx, account); err != nil {
			return err
		}
		if err := writer.SetBillingCustomerIntent(ctx, existing); err != nil {
			return err
		}
		return writer.CreateBillingAudit(ctx, billingstore.Audit{
			OrganizationID: scope.Organization,
			ActorID:        actor,
			Action:         "customer_bound",
			RecordedAt:     s.clock().UTC(),
			Reference:      billingstore.AuditReferenceFromArchive(archive),
		})
	})
	if err != nil {
		return billing.Binding{}, err
	}
	return s.binding(ctx, scope, cfg)
}
