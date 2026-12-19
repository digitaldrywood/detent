package access_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/billing"
	chatpkg "github.com/digitaldrywood/detent/internal/chat"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type entryKeyBillingWrite struct {
	operation, organization string
}

type entryKeyBillingProvider struct {
	organization string
	mu           sync.Mutex
	writes       []entryKeyBillingWrite
}

func (p *entryKeyBillingProvider) record(operation, organization string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.writes = append(p.writes, entryKeyBillingWrite{operation, organization})
}

func (p *entryKeyBillingProvider) effects() []entryKeyBillingWrite {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.writes)
}

func (p *entryKeyBillingProvider) Checkout(_ context.Context, request billing.CheckoutRequest) (billing.Session, error) {
	p.record("checkout", request.OrganizationID)
	return billing.Session{ID: "cs_test_fixture", URL: "https://checkout.stripe.com/c/pay/test_fixture", ExpiresAt: request.ExpiresAt}, nil
}

func (p *entryKeyBillingProvider) Portal(_ context.Context, binding billing.Binding, _, _ string) (billing.Session, error) {
	p.record("portal", binding.OrganizationID)
	return billing.Session{ID: "bps_fixture", URL: "https://billing.stripe.com/p/session/test_fixture"}, nil
}

func (p *entryKeyBillingProvider) SavedCreditPaymentMethod(context.Context, billing.Binding) (string, error) {
	return "pm_example", nil
}

func (p *entryKeyBillingProvider) CreditCheckout(_ context.Context, request billing.CreditRequest) (billing.Session, error) {
	p.record("credit checkout", request.OrganizationID)
	return billing.Session{ID: "cs_test_credit", URL: "https://checkout.stripe.com/c/pay/test_credit", ExpiresAt: request.ExpiresAt}, nil
}

func (p *entryKeyBillingProvider) CreditCharge(_ context.Context, request billing.CreditRequest, _ string) (billing.CreditPayment, error) {
	p.record("credit charge", request.OrganizationID)
	return billing.CreditPayment{}, fmt.Errorf("unexpected automatic charge")
}

func (*entryKeyBillingProvider) CreditEvent(context.Context, billing.Binding, string) (billing.CreditPayment, error) {
	return billing.CreditPayment{}, fmt.Errorf("unexpected credit event")
}

func (p *entryKeyBillingProvider) Reconcile(_ context.Context, binding billing.Binding) (billing.Snapshot, error) {
	if binding.OrganizationID != p.organization || binding.CustomerID != "cus_"+p.organization {
		return billing.Snapshot{}, fmt.Errorf("unexpected fixture billing binding")
	}
	return billing.Snapshot{Status: "free"}, nil
}

func TestPostgresEntryKeyBillingCatalog(t *testing.T) {
	t.Parallel()
	providers := map[string]*entryKeyBillingProvider{}
	f := openEntryCatalog(t, func(cfg *hubfixture.Config) {
		org := cfg.Hosted.OrganizationID
		provider := &entryKeyBillingProvider{organization: org}
		providers[org] = provider
		plans := hostedplans.PilotPlans()
		cfg.Hosted.Plans = &plans
		cfg.Hosted.Billing = &hostedplans.HostedBillingConfig{
			Mode: "test", AccountID: "acct_fixture", CustomerID: "cus_" + org,
			PortalConfigurationID: "bpc_fixture", WebhookSecret: []byte("whsec_fixture_2196_secret"), GraceSeconds: 3600, ReconcileSeconds: 3600,
			Provider:    provider,
			Prices:      []hostedplans.HostedBillingPrice{{PriceID: "price_fixture", Label: "Example", Plan: plans.Plans[1].PlanReference}},
			CreditPacks: []hostedplans.HostedCreditPack{{PriceID: "price_credit", Label: "AI credits", USDCents: 500}},
		}
		cfg.Hosted.SharedEntry.ResolveKey = entryCatalogKeyResolver(org)
	})
	for _, org := range f.organizations {
		t.Run(org, func(t *testing.T) {
			keyClaims := entryCatalogKey{"personal", "all"}.claims(org)
			definitions := f.catalog(t, org, keyClaims)
			provider := providers[org]
			for _, test := range []struct {
				name, arguments, marker string
				write                   bool
			}{
				{operatortool.BillingUsage, `{}`, `"usage"`, false},
				{operatortool.HostedPlan, `{}`, `"plan"`, false},
				{operatortool.BillingStatus, `{}`, `"organization_id":"` + org + `"`, false},
				{operatortool.BillingExport, `{}`, `"export_id"`, false},
				{operatortool.BillingCheckout, fmt.Sprintf(`{"request_id":%q,"price":"price_fixture"}`, org+"_checkout"), "https://checkout.stripe.com/c/pay/test_fixture", true},
				{operatortool.BillingPortal, fmt.Sprintf(`{"request_id":%q}`, org+"_portal"), "https://billing.stripe.com/p/session/test_fixture", true},
				{operatortool.CreditCheckout, fmt.Sprintf(`{"request_id":%q,"price":"price_credit"}`, org+"_credit"), "https://checkout.stripe.com/c/pay/test_credit", true},
				{operatortool.CreditAutoFund, fmt.Sprintf(`{"request_id":%q,"enabled":true,"threshold_cents":100,"price":"price_credit"}`, org+"_autofund"), `"threshold_cents":100`, true},
			} {
				t.Run(test.name, func(t *testing.T) {
					arguments := json.RawMessage(test.arguments)
					beforeEffects := provider.effects()
					beforeAccount := entryCatalogCreditAccount(t, f, org)
					for _, kind := range []string{"personal", "service"} {
						for _, access := range []string{"selected", "project", "blocked"} {
							t.Run(kind+"/"+access, func(t *testing.T) {
								claims := entryCatalogKey{kind, access}.claims(org)
								definitions := f.catalog(t, org, claims)
								if catalogContains(definitions, test.name) {
									t.Error("organization billing tool advertised to restricted key")
								}
								requireEntryCatalogRefusal(t, f.call(t, org, test.name, org+"_"+kind+"_"+access, arguments, claims))
							})
						}
					}
					serviceClaims := entryCatalogKey{"service", "all"}.claims(org)
					serviceDefinitions := f.catalog(t, org, serviceClaims)
					serviceResponse := f.call(t, org, test.name, org+"_service_all", arguments, serviceClaims)
					if test.name == operatortool.HostedPlan {
						hubfixture.RequireStatus(t, serviceResponse, http.StatusOK)
						if !catalogContains(serviceDefinitions, test.name) || !strings.Contains(serviceResponse.Body.String(), test.marker) {
							t.Error("unrestricted service key lost organization plan access")
						}
					} else {
						if catalogContains(serviceDefinitions, test.name) {
							t.Error("owner-only tool advertised to unrestricted service key")
						}
						requireEntryCatalogRefusal(t, serviceResponse)
					}
					if !slices.Equal(beforeEffects, provider.effects()) || !reflect.DeepEqual(beforeAccount, entryCatalogCreditAccount(t, f, org)) {
						t.Error("restricted billing calls changed provider or credit account state")
					}
					for _, denied := range []struct {
						name, role string
						permission apikey.Scope
					}{
						{"read_key", "owner", apikey.ScopeRead},
						{"admin", "admin", apikey.ScopeAdmin},
						{"member", "member", apikey.ScopeAdmin},
					} {
						if denied.name == "read_key" && !test.write || denied.name == "admin" && test.name == operatortool.HostedPlan {
							continue
						}
						t.Run(denied.name, func(t *testing.T) {
							claims := func(c *cloudassert.Claims) {
								keyClaims(c)
								c.Role, c.Key.Permission = denied.role, denied.permission
							}
							before := provider.effects()
							hidden := f.catalog(t, org, claims)
							for _, definition := range hidden {
								if definition.Name == test.name {
									t.Fatalf("billing tool visible to %s", denied.name)
								}
							}
							hubfixture.RequireStatus(t, f.call(t, org, test.name, org+"_"+denied.name, arguments, claims), http.StatusForbidden)
							if after := provider.effects(); !slices.Equal(before, after) {
								t.Fatalf("denied billing call reached provider: before=%v after=%v", before, after)
							}
						})
					}
					response := f.call(t, org, test.name, org+"_personal_all", arguments, keyClaims)
					hubfixture.RequireStatus(t, response, http.StatusOK)
					if !catalogContains(definitions, test.name) || !strings.Contains(response.Body.String(), test.marker) {
						t.Fatalf("billing tool missing or unexpected result: %s", response.Body)
					}
					if test.write {
						var result struct {
							Status chatpkg.ActionStatus `json:"status"`
						}
						hubfixture.Decode(t, response, &result)
						if result.Status != chatpkg.ActionSucceeded {
							t.Fatalf("billing mutation did not complete: %s", response.Body)
						}
						replay := f.call(t, org, test.name, org+"_personal_all", arguments, keyClaims)
						hubfixture.RequireStatus(t, replay, http.StatusOK)
						if replay.Body.String() != response.Body.String() {
							t.Fatalf("billing replay changed: %s", replay.Body)
						}
					}
				})
			}
			want := []entryKeyBillingWrite{{"checkout", org}, {"portal", org}, {"credit checkout", org}}
			if effects := provider.effects(); !slices.Equal(effects, want) {
				t.Fatalf("provider writes = %v, want %v", effects, want)
			}
			if err := f.repository.ReadTenant(t.Context(), tracker.OrganizationID(org), corestore.Serving, func(r tenantstore.Reader) error {
				account, err := r.BillingCreditAccount(t.Context(), billing.ModeTest)
				if err == nil && (!account.AutoEnabled || account.ThresholdCents != 100 || account.PriceID != "price_credit") {
					t.Fatalf("auto funding not persisted: %+v", account)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func entryCatalogCreditAccount(t *testing.T, f entryCatalogFixture, org string) *billingstore.CreditAccount {
	t.Helper()
	var account billingstore.CreditAccount
	err := f.repository.ReadTenant(t.Context(), tracker.OrganizationID(org), corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		account, err = r.BillingCreditAccount(t.Context(), billing.ModeTest)
		return err
	})
	if errors.Is(err, corestore.ErrNotFound) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return &account
}
