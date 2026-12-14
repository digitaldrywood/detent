package hubserver

import (
	"context"
	"encoding/json"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/billing"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedbilling"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type hostedCheckout = hostedbilling.Checkout
type billingDestination = hostedbilling.Destination
type billingAuthorization = hostedbilling.Authorization

type hostedBillingReconciler struct {
	worker *hostedBillingWorker
}

func (r hostedBillingReconciler) Lock()                               { r.worker.mu.Lock() }
func (r hostedBillingReconciler) Unlock()                             { r.worker.mu.Unlock() }
func (r hostedBillingReconciler) Reconcile(ctx context.Context) error { return r.worker.reconcile(ctx) }

func billingFailure(status int, message string) error {
	return hostedbilling.Failure(status, message)
}

func checkoutProviderFailure(message string, err error) error {
	return hostedbilling.CheckoutProviderFailure(message, err)
}

func (s *Service) registerHostedBillingRoutes(e *echo.Echo) {
	hostedbilling.RegisterRoutes(e.Group(""), s.hostedBillingHTTPDeps())
}

func (s *Service) hostedBillingScope() hostedbilling.Scope {
	var scope hostedbilling.Scope
	if s.database != nil && s.database.hostedOrganization != "" {
		scope.Organization = s.database.hostedOrganization
	} else if s.config.Hosted != nil && s.config.Hosted.OrganizationID != "" {
		scope.Organization = tracker.OrganizationID(s.config.Hosted.OrganizationID)
	}
	if s.config.Hosted != nil {
		scope.ProviderOrganization = s.config.Hosted.WorkOSOrganizationID
	}
	return scope
}

func (s *Service) hostedBillingService() *hostedbilling.Service {
	var reconciler hostedbilling.Reconciler
	if s.billing != nil {
		reconciler = hostedBillingReconciler{worker: s.billing}
	}
	deps := hostedbilling.Deps{
		Clock: s.config.Clock,
		NewID: func() string { return s.config.Deps().NewLeaseID() },
		Config: func() *hostedplans.HostedBillingConfig {
			if s.config.Hosted == nil {
				return nil
			}
			return s.hostedBillingConfig()
		},
		ReturnURL:  func() string { return s.hostedBillingReturn(true) },
		Reconciler: reconciler,
		ClaimOperation: func(ctx context.Context, cmd hostedbilling.Operation) (bool, json.RawMessage, error) {
			return s.claimHostedOperation(ctx, hostedCommand{actor: cmd.Actor, operation: cmd.Operation, key: cmd.Key, input: cmd.Input})
		},
		CompleteOperation: func(ctx context.Context, cmd hostedbilling.Operation, value any) (json.RawMessage, error) {
			return s.completeHostedOperation(ctx, hostedCommand{actor: cmd.Actor, operation: cmd.Operation, key: cmd.Key, input: cmd.Input}, value)
		},
		HostedAudit: s.hostedAudit,
	}
	if s.database != nil {
		deps.Repository = s.database.billingRepository
		deps.Details = s.database.billingAuditStore
	}
	return hostedbilling.New(deps)
}

func (s *Service) hostedBillingHTTPDeps() hostedbilling.HTTPDeps {
	return hostedbilling.HTTPDeps{
		Service:          s.hostedBillingService,
		Scope:            func(echo.Context) hostedbilling.Scope { return s.hostedBillingScope() },
		HostedCredential: s.hostedCredential,
		ValidateKey:      func(key string) error { return (hostedIdempotent{IdempotencyKey: key}).validate(true) },
		InvalidRequest:   s.InvalidAPIRequest,
		NativeError:      func(c echo.Context, err error) error { return s.NativeAPIError(c, err) },
		RefusedError: func(c echo.Context, status int, code, message string, body any) error {
			return s.RefusedAPIError(c, status, code, message, body)
		},
		HostedError: s.hostedError,
		LogFailure:  s.logStripeFailure,
	}
}

func (s *Service) hostedBillingOwner(ctx context.Context, c echo.Context) (hubapi.APICredential, error) {
	return hostedbilling.AuthorizeOwner(ctx, c, s.hostedCredential)
}

func (s *Service) checkoutBilling(ctx context.Context, authorize billingAuthorization, price, key string) (billingDestination, error) {
	return s.hostedBillingService().Checkout(ctx, s.hostedBillingScope(), authorize, price, key)
}

func (s *Service) portalBilling(ctx context.Context, authorize billingAuthorization, key string) (billingDestination, error) {
	return s.hostedBillingService().Portal(ctx, s.hostedBillingScope(), authorize, key)
}

func (s *Service) saveHostedCheckout(ctx context.Context, actor string, checkout hostedCheckout, action string) error {
	return s.hostedBillingService().SaveCheckout(ctx, s.hostedBillingScope(), actor, checkout, action)
}

func (s *Service) ensureHostedCustomer(ctx context.Context, actor string) (billing.Binding, error) {
	return s.hostedBillingService().EnsureCustomer(ctx, s.hostedBillingScope(), actor)
}

func (s *Service) hostedBillingReturn(bool) string {
	return hostedbilling.ReturnURL(staticFiles(s.config.StaticFS), conversationClientShell, s.config.Hosted.PublicURL, s.hostedPath)
}

func (s *Service) hostedBillingFailure(c echo.Context, api bool, status int, message string) error {
	return hostedbilling.NewHTTP(s.hostedBillingHTTPDeps()).WriteFailure(c, api, status, message)
}

func (s *Service) hostedBillingDestination(c echo.Context, api bool, url string) error {
	return hostedbilling.WriteDestination(c, api, url)
}
