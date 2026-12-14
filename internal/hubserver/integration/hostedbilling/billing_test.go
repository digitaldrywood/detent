package hostedbilling_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/billing"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
)

func TestHostedBillingAuthorizationAndCheckout(t *testing.T) {
	t.Parallel()
	f, p := newHostedBillingFixture(t)
	for _, account := range []string{"owner", "viewer", "staff", "support-viewer", "wrong-organization", "revoked", "expired", "missing"} {
		t.Run(account, func(t *testing.T) {
			p.mu.Lock()
			calls, checkouts, portals := p.calls, len(p.checkouts), len(p.portals)
			p.mu.Unlock()
			for _, path := range []string{"/organization/billing", "/api/cloud/billing/subscription"} {
				response := f.page(t, account, path)
				if (response.Code == http.StatusOK) != (account == "owner") {
					t.Fatalf("%s response=%d", path, response.Code)
				}
			}
			if account == "missing" {
				return
			}
			for _, path := range []string{"/organization/billing/checkout", "/organization/billing/portal"} {
				response := f.form(t, account, path, url.Values{"price": {"price_fixture"}, "customer": {"cus_attacker"}, "organization": {"org_attacker"}})
				if (response.Code == http.StatusSeeOther) != (account == "owner") {
					t.Fatalf("%s response=%d %s", path, response.Code, response.Body.String())
				}
			}
			p.mu.Lock()
			gotCalls, gotCheckouts, gotPortals := p.calls, len(p.checkouts), len(p.portals)
			var firstCheckoutCustomer, firstPortalCustomer string
			if gotCheckouts > 0 {
				firstCheckoutCustomer = p.checkouts[0].CustomerID
			}
			if gotPortals > 0 {
				firstPortalCustomer = p.portals[0].CustomerID
			}
			p.mu.Unlock()
			if account != "owner" && (gotCalls != calls || gotCheckouts != checkouts || gotPortals != portals) {
				t.Fatal("unauthorized action reached Stripe")
			}
			if account == "owner" && (firstCheckoutCustomer != "cus_fixture" || firstPortalCustomer != "cus_fixture") {
				t.Fatal("client supplied customer was trusted")
			}
		})
	}
	f, p = newHostedBillingFixture(t)
	p.checkoutFail = true
	requireStatus(t, f.billingAPI(t, "owner", http.MethodPost, "/billing/checkout", `{"price":"price_fixture","idempotency_key":"uncertain-checkout"}`), http.StatusServiceUnavailable)
	p.checkoutFail = false
	requireStatus(t, f.billingAPI(t, "owner", http.MethodPost, "/billing/checkout", `{"price":"price_fixture","idempotency_key":"uncertain-checkout"}`), http.StatusOK)
	if len(p.checkouts) != 2 || p.checkouts[0].IdempotencyKey != p.checkouts[1].IdempotencyKey || !p.checkouts[0].ExpiresAt.Equal(p.checkouts[1].ExpiresAt) {
		t.Fatal("uncertain checkout retry changed operation identity")
	}
	requireStatus(t, f.form(t, "owner", "/organization/billing/checkout", url.Values{"price": {"price_fixture"}}), http.StatusSeeOther)
	if len(p.checkouts) != 2 {
		t.Fatal("duplicate checkout created a new session")
	}
	requireStatus(t, f.form(t, "owner", "/organization/billing/checkout", url.Values{"price": {"price_attacker"}}), http.StatusBadRequest)
	r := httptest.NewRequest(http.MethodPost, "/organization/billing/checkout", strings.NewReader("price=price_fixture"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(f.cookies["owner"])
	w := httptest.NewRecorder()
	f.service.Handler().ServeHTTP(w, r)
	requireStatus(t, w, http.StatusForbidden)
	p.mu.Lock()
	p.snapshot = activeBillingSnapshot(time.Now())
	p.mu.Unlock()
	requireStatus(t, f.form(t, "owner", "/organization/billing/checkout", url.Values{"price": {"price_fixture"}}), http.StatusConflict)
}

func TestHostedBillingCustomerConflictNeedsRepair(t *testing.T) {
	t.Parallel()
	f, provider := newHostedCustomerFixture(t, nil, billing.ErrCustomerConflict)
	for range 2 {
		requireStatus(t, f.form(t, "owner", "/organization/billing/checkout", url.Values{"price": {"price_fixture"}}), http.StatusConflict)
	}
	if len(provider.keys) != 1 || len(provider.checkouts) != 0 {
		t.Fatalf("conflict retried the provider: keys %v checkouts %d", provider.keys, len(provider.checkouts))
	}
}

func TestHostedBillingCheckoutCanBePaused(t *testing.T) {
	t.Parallel()
	f, provider := newHostedCustomerFixture(t, func(cfg *hostedplans.HostedBillingConfig) {
		cfg.CheckoutDisabled = true
	})
	requireStatus(t, f.form(t, "owner", "/organization/billing/checkout", url.Values{"price": {"price_fixture"}}), http.StatusServiceUnavailable)
	if len(provider.keys) != 0 || len(provider.checkouts) != 0 {
		t.Fatal("paused checkout contacted Stripe")
	}
}

func TestHostedBillingLegacyWebhookFollowsMode(t *testing.T) {
	t.Parallel()
	f, _ := newHostedBillingFixture(t, func(cfg *hostedplans.HostedBillingConfig, _ *hostedBillingProvider) {
		cfg.Mode = billing.ModeLive
	})
	post := func(id, livemode string) int {
		body := `{"id":"` + id + `","type":"invoice.paid","livemode":` + livemode + `,"data":{"object":{"customer":"cus_fixture"}}}`
		stamp := strconv.FormatInt(f.clock().Unix(), 10)
		mac := hmac.New(sha256.New, f.webhookSecret)
		mac.Write([]byte(stamp + "." + body))
		request := httptest.NewRequest(http.MethodPost, "/webhooks/stripe", strings.NewReader(body))
		request.Header.Set("Stripe-Signature", "t="+stamp+",v1="+hex.EncodeToString(mac.Sum(nil)))
		recorder := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(recorder, request)
		return recorder.Code
	}
	if code := post("evt_live", "true"); code != http.StatusOK {
		t.Fatalf("live event on a live tenant = %d", code)
	}
	if code := post("evt_test", "false"); code != http.StatusBadRequest {
		t.Fatalf("test event on a live tenant = %d", code)
	}
}
