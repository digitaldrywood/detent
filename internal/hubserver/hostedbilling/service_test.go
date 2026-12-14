package hostedbilling

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/billing"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type stubProvider struct {
	mu          sync.Mutex
	customers   map[string]string
	checkouts   []billing.CheckoutRequest
	portals     []billing.Binding
	checkoutErr error
	portalErr   error
}

func (p *stubProvider) Reconcile(context.Context, billing.Binding) (billing.Snapshot, error) {
	return billing.Snapshot{}, nil
}

func (p *stubProvider) EnsureCustomer(_ context.Context, req billing.CustomerRequest) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.customers == nil {
		p.customers = make(map[string]string)
	}
	if id, ok := p.customers[req.OrganizationID]; ok {
		return id, nil
	}
	id := "cus_" + req.OrganizationID
	p.customers[req.OrganizationID] = id
	return id, nil
}

func (p *stubProvider) CustomerOrganization(context.Context, string) (string, error) {
	return "", nil
}

func (p *stubProvider) ChargeCustomer(context.Context, string) (string, error) {
	return "", nil
}

func (p *stubProvider) Checkout(_ context.Context, req billing.CheckoutRequest) (billing.Session, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.checkouts = append(p.checkouts, req)
	if p.checkoutErr != nil {
		return billing.Session{}, p.checkoutErr
	}
	return billing.Session{
		ID:  "cs_" + req.OrganizationID + "_" + req.PriceID,
		URL: "https://billing.example.test/checkout/" + req.OrganizationID,
	}, nil
}

func (p *stubProvider) Portal(_ context.Context, binding billing.Binding, _, _ string) (billing.Session, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.portals = append(p.portals, binding)
	if p.portalErr != nil {
		return billing.Session{}, p.portalErr
	}
	return billing.Session{
		ID:  "bps_" + binding.OrganizationID,
		URL: "https://billing.example.test/portal/" + binding.OrganizationID,
	}, nil
}

type stubReconciler struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (r *stubReconciler) Lock()   { r.mu.Lock() }
func (r *stubReconciler) Unlock() { r.mu.Unlock() }
func (r *stubReconciler) Reconcile(context.Context) error {
	r.calls++
	return r.err
}

func seedOrganization(t *testing.T, repo tenantstore.Repository, org tracker.OrganizationID, now time.Time) {
	t.Helper()
	if err := repo.WriteTenant(t.Context(), org, corestore.Serving, func(writer tenantstore.Writer) error {
		return writer.CreateAccessOrganization(t.Context(), accessstore.Organization{
			OrganizationID: org,
			Name:           "Example " + string(org),
			CreatedAt:      now,
		})
	}); err != nil {
		t.Fatalf("seed organization %s: %v", org, err)
	}
}

func TestServiceMultiTenantPostgresIsolation(t *testing.T) {
	t.Parallel()
	repo := hubtest.Repository(t)
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	orgA := tracker.OrganizationID("org_alpha")
	orgB := tracker.OrganizationID("org_beta")
	seedOrganization(t, repo, orgA, now)
	seedOrganization(t, repo, orgB, now)

	provider := &stubProvider{}
	reconciler := &stubReconciler{}
	cfg := &hostedplans.HostedBillingConfig{
		Mode:                  billing.ModeTest,
		AccountID:             "acct_example",
		PortalConfigurationID: "bpc_example",
		Provider:              provider,
		Prices: []hostedplans.HostedBillingPrice{
			{PriceID: "price_pro", Label: "Pro"},
			{PriceID: "price_team", Label: "Team"},
		},
	}
	var seq int
	svc := New(Deps{
		Repository: repo,
		Details:    hubtest.NewDetails(),
		Clock:      func() time.Time { return now },
		NewID: func() string {
			seq++
			if seq == 1 {
				return "id_alpha"
			}
			return "id_beta"
		},
		Config:     func() *hostedplans.HostedBillingConfig { return cfg },
		ReturnURL:  func() string { return "https://cloud.example.test/settings/billing" },
		Reconciler: reconciler,
	})

	authorize := func(org tracker.OrganizationID, subject string) Authorization {
		return func(context.Context) (hubapi.APICredential, error) {
			return hubapi.APICredential{
				ID:         "cred_" + subject,
				HostedRole: "owner",
				Hosted:     &auth.HostedIdentity{Subject: subject, OrganizationID: string(org)},
			}, nil
		}
	}

	destA, err := svc.Checkout(t.Context(), Scope{Organization: orgA}, authorize(orgA, "owner_a"), "price_pro", "")
	if err != nil {
		t.Fatalf("orgA checkout: %v", err)
	}
	if destA.ID != "cs_org_alpha_price_pro" || destA.URL != "https://billing.example.test/checkout/org_alpha" {
		t.Fatalf("orgA checkout = %+v", destA)
	}

	destB, err := svc.Checkout(t.Context(), Scope{Organization: orgB}, authorize(orgB, "owner_b"), "price_team", "")
	if err != nil {
		t.Fatalf("orgB checkout: %v", err)
	}
	if destB.ID != "cs_org_beta_price_team" || destB.URL != "https://billing.example.test/checkout/org_beta" {
		t.Fatalf("orgB checkout = %+v", destB)
	}

	if _, err := svc.Checkout(t.Context(), Scope{Organization: orgA}, authorize(orgA, "owner_a"), "price_team", ""); err == nil {
		t.Fatal("expected conflict when starting different checkout while one is pending")
	} else {
		var failure *hubapi.NativeError
		if !errors.As(err, &failure) || failure.Status != http.StatusConflict {
			t.Fatalf("pending checkout error = %v, want 409 conflict", err)
		}
	}

	portalA, err := svc.Portal(t.Context(), Scope{Organization: orgA}, authorize(orgA, "owner_a"), "")
	if err != nil {
		t.Fatalf("orgA portal: %v", err)
	}
	if portalA.ID != "bps_org_alpha" {
		t.Fatalf("orgA portal = %+v, want bps_org_alpha", portalA)
	}

	portalB, err := svc.Portal(t.Context(), Scope{Organization: orgB}, authorize(orgB, "owner_b"), "")
	if err != nil {
		t.Fatalf("orgB portal: %v", err)
	}
	if portalB.ID != "bps_org_beta" {
		t.Fatalf("orgB portal = %+v, want bps_org_beta", portalB)
	}

	checkoutsBefore := len(provider.checkouts)
	portalsBefore := len(provider.portals)
	if _, err := svc.Checkout(t.Context(), Scope{Organization: orgA}, authorize(orgB, "owner_b"), "price_pro", ""); !errors.Is(err, auth.ErrHostedIdentity) {
		t.Fatalf("cross-tenant Checkout error = %v, want ErrHostedIdentity", err)
	}
	if _, err := svc.Portal(t.Context(), Scope{Organization: orgA}, authorize(orgB, "owner_b"), ""); !errors.Is(err, auth.ErrHostedIdentity) {
		t.Fatalf("cross-tenant Portal error = %v, want ErrHostedIdentity", err)
	}
	if _, err := svc.Checkout(t.Context(), Scope{Organization: orgA, ProviderOrganization: "provider_org_alpha"}, authorize(orgA, "owner_a"), "price_pro", ""); !errors.Is(err, auth.ErrHostedIdentity) {
		t.Fatalf("provider-org mismatch Checkout error = %v, want ErrHostedIdentity", err)
	}
	if _, err := svc.Portal(t.Context(), Scope{Organization: orgA, ProviderOrganization: "provider_org_alpha"}, authorize(orgA, "owner_a"), ""); !errors.Is(err, auth.ErrHostedIdentity) {
		t.Fatalf("provider-org mismatch Portal error = %v, want ErrHostedIdentity", err)
	}
	if len(provider.checkouts) != checkoutsBefore || len(provider.portals) != portalsBefore {
		t.Fatalf("mismatched scope reached provider: checkouts=%d->%d portals=%d->%d", checkoutsBefore, len(provider.checkouts), portalsBefore, len(provider.portals))
	}

	providerPortalA, err := svc.Portal(t.Context(), Scope{Organization: orgA, ProviderOrganization: "provider_org_alpha"}, func(context.Context) (hubapi.APICredential, error) {
		return hubapi.APICredential{
			ID:         "cred_owner_a_provider",
			HostedRole: "owner",
			Hosted:     &auth.HostedIdentity{Subject: "owner_a", OrganizationID: "provider_org_alpha"},
		}, nil
	}, "")
	if err != nil || providerPortalA.ID != "bps_org_alpha" {
		t.Fatalf("matching provider-org Portal = %+v, %v", providerPortalA, err)
	}

	for _, tc := range []struct {
		org      tracker.OrganizationID
		customer string
		price    string
	}{
		{org: orgA, customer: "cus_org_alpha", price: "price_pro"},
		{org: orgB, customer: "cus_org_beta", price: "price_team"},
	} {
		if err := repo.ReadTenant(t.Context(), tc.org, corestore.Serving, func(reader tenantstore.Reader) error {
			account, err := reader.BillingAccount(t.Context())
			if err != nil {
				return err
			}
			if account.Binding.CustomerID != tc.customer || account.Binding.OrganizationID != string(tc.org) {
				t.Errorf("%s binding = %+v, want customer %s", tc.org, account.Binding, tc.customer)
			}
			if account.Checkout.PriceID != tc.price {
				t.Errorf("%s checkout price = %q, want %q", tc.org, account.Checkout.PriceID, tc.price)
			}
			return nil
		}); err != nil {
			t.Fatalf("read tenant %s: %v", tc.org, err)
		}
	}
}

func TestServiceFailsClosedWithoutScope(t *testing.T) {
	t.Parallel()
	provider := &stubProvider{}
	cfg := &hostedplans.HostedBillingConfig{
		Mode:                  billing.ModeTest,
		AccountID:             "acct_example",
		PortalConfigurationID: "bpc_example",
		Provider:              provider,
		Prices:                []hostedplans.HostedBillingPrice{{PriceID: "price_pro", Label: "Pro"}},
	}
	svc := New(Deps{
		Details:    hubtest.NewDetails(),
		Config:     func() *hostedplans.HostedBillingConfig { return cfg },
		Reconciler: &stubReconciler{},
	})
	authorize := func(context.Context) (hubapi.APICredential, error) {
		return hubapi.APICredential{HostedRole: "owner", Hosted: &auth.HostedIdentity{Subject: "owner"}}, nil
	}

	if _, err := svc.Checkout(t.Context(), Scope{}, authorize, "price_pro", ""); err == nil {
		t.Error("Checkout accepted empty scope")
	}
	if _, err := svc.Portal(t.Context(), Scope{}, authorize, ""); err == nil {
		t.Error("Portal accepted empty scope")
	}
	if _, err := svc.EnsureCustomer(t.Context(), Scope{}, "owner"); err == nil {
		t.Error("EnsureCustomer accepted empty scope")
	}
	if _, err := svc.prepareCheckout(t.Context(), Scope{}, "owner", "price_pro"); err == nil {
		t.Error("prepareCheckout accepted empty scope")
	}
	if err := svc.SaveCheckout(t.Context(), Scope{}, "owner", Checkout{}, "checkout_requested"); err == nil {
		t.Error("SaveCheckout accepted empty scope")
	}
	if err := svc.recordAction(t.Context(), Scope{}, "owner", "portal_requested"); err == nil {
		t.Error("recordAction accepted empty scope")
	}
}

func TestServiceRejectsScopeAndCredentialMismatch(t *testing.T) {
	t.Parallel()
	provider := &stubProvider{}
	cfg := &hostedplans.HostedBillingConfig{
		Mode:                  billing.ModeTest,
		AccountID:             "acct_example",
		PortalConfigurationID: "bpc_example",
		Provider:              provider,
		Prices:                []hostedplans.HostedBillingPrice{{PriceID: "price_pro", Label: "Pro"}},
	}
	svc := New(Deps{
		Details:    hubtest.NewDetails(),
		Config:     func() *hostedplans.HostedBillingConfig { return cfg },
		Reconciler: &stubReconciler{},
	})

	for _, tc := range []struct {
		name      string
		scope     Scope
		authorize Authorization
	}{
		{
			name:      "nil authorizer",
			scope:     Scope{Organization: "org_alpha"},
			authorize: nil,
		},
		{
			name:  "nil hosted identity",
			scope: Scope{Organization: "org_alpha"},
			authorize: func(context.Context) (hubapi.APICredential, error) {
				return hubapi.APICredential{HostedRole: "owner"}, nil
			},
		},
		{
			name:  "empty credential organization",
			scope: Scope{Organization: "org_alpha"},
			authorize: func(context.Context) (hubapi.APICredential, error) {
				return hubapi.APICredential{HostedRole: "owner", Hosted: &auth.HostedIdentity{Subject: "owner_a"}}, nil
			},
		},
		{
			name:  "different organization",
			scope: Scope{Organization: "org_alpha"},
			authorize: func(context.Context) (hubapi.APICredential, error) {
				return hubapi.APICredential{HostedRole: "owner", Hosted: &auth.HostedIdentity{Subject: "owner_b", OrganizationID: "org_beta"}}, nil
			},
		},
		{
			name:  "different provider organization",
			scope: Scope{Organization: "org_alpha", ProviderOrganization: "provider_alpha"},
			authorize: func(context.Context) (hubapi.APICredential, error) {
				return hubapi.APICredential{HostedRole: "owner", Hosted: &auth.HostedIdentity{Subject: "owner_b", OrganizationID: "provider_beta"}}, nil
			},
		},
		{
			name:  "non-owner role",
			scope: Scope{Organization: "org_alpha"},
			authorize: func(context.Context) (hubapi.APICredential, error) {
				return hubapi.APICredential{HostedRole: "admin", Hosted: &auth.HostedIdentity{Subject: "admin_a", OrganizationID: "org_alpha"}}, nil
			},
		},
		{
			name:  "support impersonation",
			scope: Scope{Organization: "org_alpha"},
			authorize: func(context.Context) (hubapi.APICredential, error) {
				return hubapi.APICredential{HostedRole: "owner", Hosted: &auth.HostedIdentity{Subject: "owner_a", OrganizationID: "org_alpha", SupportActor: "staff"}}, nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := svc.Checkout(t.Context(), tc.scope, tc.authorize, "price_pro", ""); !errors.Is(err, auth.ErrHostedIdentity) {
				t.Errorf("Checkout error = %v, want ErrHostedIdentity", err)
			}
			if _, err := svc.Portal(t.Context(), tc.scope, tc.authorize, ""); !errors.Is(err, auth.ErrHostedIdentity) {
				t.Errorf("Portal error = %v, want ErrHostedIdentity", err)
			}
		})
	}
}
