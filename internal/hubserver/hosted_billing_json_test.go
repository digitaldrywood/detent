package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/billing"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (f *browserHostedFixture) billingAPI(t *testing.T, account, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, f.server.URL+"/api/v2/organizations/org_browser_preview"+path, strings.NewReader(body))
	if cookie := f.cookies[account]; cookie != nil {
		request.AddCookie(cookie)
		request.Header.Set("X-CSRF-Token", hostedCSRF(cookie.Value))
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", f.server.URL)
	if path == "/mcp" {
		var envelope struct {
			Method string `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if err := json.Unmarshal([]byte(body), &envelope); err != nil {
			t.Fatal(err)
		}
		request.Header.Set("MCP-Protocol-Version", "2026-07-28")
		request.Header.Set("Mcp-Method", envelope.Method)
		if envelope.Params.Name != "" {
			request.Header.Set("Mcp-Name", envelope.Params.Name)
		}
	}
	response := httptest.NewRecorder()
	f.service.Handler().ServeHTTP(response, request)
	return response
}

func TestHostedBillingJSONForTheClient(t *testing.T) {
	t.Parallel()
	f, provider := newHostedCustomerFixtureWithService(t, withAppClientFS(appClientBundle()))
	report := f.billingAPI(t, "owner", http.MethodGet, "/billing", "")
	if report.Code != http.StatusOK {
		t.Fatalf("billing report = %d %s", report.Code, report.Body.String())
	}
	var view struct {
		OrganizationID  string            `json:"organization_id"`
		Prices          []map[string]any  `json:"prices"`
		CanCheckout     bool              `json:"can_checkout"`
		CanManage       bool              `json:"can_manage"`
		CheckoutPending bool              `json:"checkout_pending"`
		State           map[string]any    `json:"state"`
		Entitlement     map[string]any    `json:"entitlement"`
		Audit           []json.RawMessage `json:"recent_audit"`
	}
	if err := json.Unmarshal(report.Body.Bytes(), &view); err != nil || view.OrganizationID != "org_browser_preview" || len(view.Prices) != 1 || view.Prices[0]["id"] != "price_fixture" || !view.CanCheckout || view.CanManage || view.State == nil || view.Entitlement == nil {
		t.Fatalf("billing view = %+v %v", view, err)
	}
	if portal := f.billingAPI(t, "owner", http.MethodPost, "/billing/portal", `{"idempotency_key":"k1"}`); portal.Code != http.StatusConflict || !strings.Contains(portal.Body.String(), `"code":"billing_conflict"`) {
		t.Fatalf("portal before a customer = %d %s", portal.Code, portal.Body.String())
	}
	checkout := f.billingAPI(t, "owner", http.MethodPost, "/billing/checkout", `{"price":"price_fixture","idempotency_key":"k2"}`)
	var destination struct {
		URL string `json:"url"`
	}
	if checkout.Code != http.StatusOK || json.Unmarshal(checkout.Body.Bytes(), &destination) != nil || !strings.HasPrefix(destination.URL, "https://checkout.stripe.com/") {
		t.Fatalf("checkout = %d %s", checkout.Code, checkout.Body.String())
	}
	if returnURL := provider.checkouts[len(provider.checkouts)-1].ReturnURL; !strings.HasSuffix(returnURL, "/settings/billing") {
		t.Fatalf("client checkout return URL = %q", returnURL)
	}
	form := f.form(t, "owner", "/organization/billing/checkout", map[string][]string{"price": {"price_fixture"}})
	if form.Code != http.StatusSeeOther || form.Header().Get("Location") != destination.URL {
		t.Fatalf("form checkout did not resume the same session: %d %q", form.Code, form.Header().Get("Location"))
	}
	if bad := f.billingAPI(t, "owner", http.MethodPost, "/billing/checkout", `{"price":"price_other","idempotency_key":"k3"}`); bad.Code != http.StatusBadRequest && bad.Code != http.StatusConflict {
		t.Fatalf("unapproved price = %d %s", bad.Code, bad.Body.String())
	}
	after := f.billingAPI(t, "owner", http.MethodGet, "/billing", "")
	if !strings.Contains(after.Body.String(), `"can_manage":true`) || !strings.Contains(after.Body.String(), `"checkout_pending":true`) {
		t.Fatalf("billing after checkout = %s", after.Body.String())
	}
	portal := f.billingAPI(t, "owner", http.MethodPost, "/billing/portal", `{"idempotency_key":"k4"}`)
	if portal.Code != http.StatusOK || !strings.Contains(portal.Body.String(), "billing.stripe.com") {
		t.Fatalf("portal = %d %s", portal.Code, portal.Body.String())
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			requireNativeStatus(t, f.billingAPI(t, "owner", http.MethodPost, "/billing/checkout", `{"price":"price_fixture","idempotency_key":"k2"}`), http.StatusOK)
			requireNativeStatus(t, f.billingAPI(t, "owner", http.MethodPost, "/billing/portal", `{"idempotency_key":"k4"}`), http.StatusOK)
		})
	}
	wg.Wait()
	if len(provider.checkouts) != 1 || len(provider.portals) != 1 {
		t.Fatalf("retry duplicated billing effects: checkout=%d portal=%d", len(provider.checkouts), len(provider.portals))
	}
	// Both choices are approved, so changed content reaches the receipt conflict.
	cfg := f.service.config.Hosted.Billing
	cfg.Prices = append(cfg.Prices, hostedplans.HostedBillingPrice{PriceID: "price_changed", Plan: cfg.Prices[0].Plan})
	requireNativeStatus(t, f.billingAPI(t, "owner", http.MethodPost, "/billing/checkout", `{"price":"price_changed","idempotency_key":"k2"}`), http.StatusConflict)
	previousMode := cfg.Mode
	cfg.Mode = "live"
	requireNativeStatus(t, f.billingAPI(t, "owner", http.MethodPost, "/billing/checkout", `{"price":"price_fixture","idempotency_key":"k2"}`), http.StatusConflict)
	cfg.Mode = previousMode
	for _, account := range []string{"member", "anonymous"} {
		if denied := f.billingAPI(t, account, http.MethodGet, "/billing", ""); denied.Code == http.StatusOK {
			t.Fatalf("%s read billing", account)
		}
	}
	noCSRF := httptest.NewRequest(http.MethodPost, f.server.URL+"/api/v2/organizations/org_browser_preview/billing/checkout", strings.NewReader(`{"price":"price_fixture","idempotency_key":"k5"}`))
	noCSRF.AddCookie(f.cookies["owner"])
	noCSRF.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	f.service.Handler().ServeHTTP(recorder, noCSRF)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("checkout without CSRF = %d", recorder.Code)
	}
	now := f.service.config.Clock()
	for _, test := range []struct {
		name       string
		expiresAt  time.Time
		subscribed bool
		pending    bool
	}{
		{"open checkout", now.Add(time.Hour), false, true},
		{"expired checkout", now, false, false},
		{"subscription reconciled without webhook", now.Add(time.Hour), true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			intent := hostedCheckout{Key: "checkout_fixture", PriceID: "price_fixture", ExpiresAt: test.expiresAt}
			if err := f.service.saveHostedCheckout(t.Context(), "user_browser_owner", intent, "checkout_requested"); err != nil {
				t.Fatal(err)
			}
			if test.subscribed {
				provider.snapshot = activeBillingSnapshot(now)
			}
			if err := f.service.billing.reconcile(t.Context()); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{"/billing", "/billing?view=usage"} {
				report := f.billingAPI(t, "owner", http.MethodGet, path, "")
				requireNativeStatus(t, report, http.StatusOK)
				var view struct {
					CheckoutPending bool `json:"checkout_pending"`
				}
				if err := json.Unmarshal(report.Body.Bytes(), &view); err != nil || view.CheckoutPending != test.pending {
					t.Fatalf("%s checkout pending = %t, want %t: %v", path, view.CheckoutPending, test.pending, err)
				}
			}
		})
	}
}

func TestHostedBillingJSONSubscriptionRestrictions(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		status   string
		cancel   bool
		renews   bool
		cancelAt bool
	}{
		{"multiple subscriptions", "multiple_subscriptions", false, false, false},
		{"active subscription", "active", false, true, false},
		{"canceling subscription", "active", true, false, false},
		{"explicit cancellation date", "active", false, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f, _ := newHostedCustomerFixture(t)
			state := hostedplans.BillingState{Status: test.status}
			if test.status == "active" {
				state.Snapshot = activeBillingSnapshot(f.service.config.Clock().UTC().Truncate(time.Microsecond))
				state.Snapshot.CancelAtPeriodEnd = test.cancel
				if test.cancelAt {
					state.Snapshot.CancelAt = state.Snapshot.PeriodEnd.Add(-time.Minute)
				}
			}
			if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.service.accessOrganization(), corestore.Serving, func(w tenantstore.Writer) error {
				return w.SetBillingAccount(t.Context(), billingstore.Account{OrganizationID: f.service.accessOrganization(), Binding: billing.Binding{OrganizationID: string(f.service.accessOrganization()), AccountID: "acct_fixture", CustomerID: "cus_fixture"}, Mode: billing.ModeTest, Status: state.Status, Snapshot: state.Snapshot, Plan: billingstore.PlanReference(state.Plan), PaidThrough: state.PaidThrough, AccessUntil: state.AccessUntil, GraceUntil: state.GraceUntil})
			}); err != nil {
				t.Fatal(err)
			}
			report := f.billingAPI(t, "owner", http.MethodGet, "/billing", "")
			requireNativeStatus(t, report, http.StatusOK)
			if !strings.Contains(report.Body.String(), `"can_checkout":false`) {
				t.Fatalf("subscription offered checkout: %s", report.Body.String())
			}
			usage := f.billingAPI(t, "owner", http.MethodGet, "/billing?view=usage", "")
			requireNativeStatus(t, usage, http.StatusOK)
			var view hostedBillingUsageView
			if err := json.Unmarshal(usage.Body.Bytes(), &view); err != nil {
				t.Fatal(err)
			}
			if view.CanCheckout || (view.RenewsAt != nil) != test.renews || (view.CancelsAt != nil) != (test.cancel || test.cancelAt) {
				t.Fatalf("subscription usage flags=%+v", view)
			}
			if test.renews && !view.RenewsAt.Equal(state.Snapshot.PeriodEnd) || test.cancel && !view.CancelsAt.Equal(state.Snapshot.PeriodEnd) {
				t.Fatalf("subscription dates=%+v", view)
			}
			if test.cancelAt && !view.CancelsAt.Equal(state.Snapshot.CancelAt) {
				t.Fatalf("cancellation date=%v", view.CancelsAt)
			}
		})
	}
}

func TestHostedBillingUsageJSON(t *testing.T) {
	t.Parallel()
	f, provider := newHostedBillingFixture(t)
	configureTestCredits(t, f, provider, billingstore.CreditAccount{Mode: billing.ModeLive})
	cfg := f.service.config.Hosted
	cfg.Plans.Plans = append(cfg.Plans.Plans, hostedplans.CapacityPlans().Plans...)
	for index := range cfg.Plans.Plans {
		plan := &cfg.Plans.Plans[index]
		if plan.ID == "growth" && plan.Version == 2 {
			plan.Allowances = maps.Clone(plan.Allowances)
			plan.Allowances["history_records"] = 31
		}
	}
	cfg.Billing.Prices = append(cfg.Billing.Prices, hostedplans.HostedBillingPrice{PriceID: "price_growth", Label: "Growth", Plan: hostedplans.PlanReference{ID: "growth", Version: 2}})
	if err := hubapi.FromFeatureError(f.service.database.plansService().ConfigurePlans(t.Context(), hostedplans.PlansInput(cfg))); err != nil {
		t.Fatal(err)
	}
	window := chatBillingWindow(f.service.config.Clock(), hostedplans.BillingState{}.Snapshot)
	for index := range 60 {
		postAICreditFixture(t, f.service.database, billingstore.CreditTransaction{Mode: billing.ModeTest, Source: fmt.Sprintf("period-%d", index), AmountMicros: -1500, Kind: "usage", RecordedAt: window.From.Add(time.Duration(index) * time.Minute)})
	}
	for index, entry := range []struct {
		organization, mode, kind string
		at                       time.Time
		amount                   int64
	}{
		{cfg.OrganizationID, "test", "purchase", window.From, 5000000},
		{cfg.OrganizationID, "test", "usage", window.From.Add(-time.Microsecond), -7000000},
		{cfg.OrganizationID, "test", "usage", window.To, -8000000},
		{cfg.OrganizationID, "live", "usage", window.From, -9000000},
	} {
		postAICreditFixture(t, f.service.database, billingstore.CreditTransaction{OrganizationID: tracker.OrganizationID(entry.organization), Mode: entry.mode, Source: fmt.Sprintf("excluded-%d", index), AmountMicros: entry.amount, Kind: entry.kind, RecordedAt: entry.at})
	}
	for _, role := range []string{"owner", "admin", "member"} {
		t.Run(role, func(t *testing.T) {
			if err := f.provider.SetMembershipRole(t.Context(), "membership_user_browser_owner", role); err != nil {
				t.Fatal(err)
			}
			response := f.billingAPI(t, "owner", http.MethodGet, "/billing?view=usage", "")
			if role == "member" {
				requireNativeStatus(t, response, http.StatusForbidden)
				return
			}
			requireNativeStatus(t, response, http.StatusOK)
			var view hostedBillingUsageView
			if err := json.Unmarshal(response.Body.Bytes(), &view); err != nil {
				t.Fatal(err)
			}
			if view.ChargedAIMicros != 90000 || view.AICredits == nil || len(view.AICredits.History) != 0 || len(view.ComparisonPlans) != 5 {
				t.Fatalf("usage view=%+v", view)
			}
			if view.ComparisonPlans[3].Allowances["history_records"] != 31 || view.ComparisonPlans[3].MonthlyUSDCents == nil || *view.ComparisonPlans[3].MonthlyUSDCents != 24900 || view.ComparisonPlans[3].PriceID != "price_growth" {
				t.Fatalf("comparison plan did not read authoritative catalog: %+v", view.ComparisonPlans[3])
			}
			for index, want := range []struct {
				id                    string
				version, cents, slots int64
			}{{"free", 1, 0, 2}, {"starter", 1, 4900, 8}, {"team", 2, 9900, 20}, {"growth", 2, 24900, 50}, {"scale", 2, -1, 100}} {
				got := view.ComparisonPlans[index]
				cents := int64(-1)
				if got.MonthlyUSDCents != nil {
					cents = *got.MonthlyUSDCents
				}
				if got.ID != want.id || got.Version != want.version || cents != want.cents || got.Allowances["concurrent_work"] != want.slots {
					t.Fatalf("comparison %d = %+v", index, got)
				}
			}
			if view.CanCheckout != (role == "owner") || view.CanBuyCredits != (role == "owner") || view.CanManage != (role == "owner") {
				t.Fatalf("incorrect purchase authority: %+v", view)
			}
			if !view.ChatUsage.Range.From.Equal(window.From) || !view.ChatUsage.Range.To.Equal(window.To) {
				t.Fatalf("incorrect billing period: %+v", view.ChatUsage.Range)
			}
		})
	}
}

func TestHostedBillingUsageComplimentaryPlan(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                          string
		ended, revoked, future, noEnd bool
	}{
		{name: "expiring"}, {name: "no end", noEnd: true}, {name: "expired", ended: true}, {name: "revoked", revoked: true}, {name: "future", future: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f, _ := newHostedBillingFixture(t)
			cfg := f.service.config.Hosted
			cfg.Plans.Plans = append(cfg.Plans.Plans, hostedplans.CapacityPlans().Plans...)
			if err := hubapi.FromFeatureError(f.service.database.plansService().ConfigurePlans(t.Context(), hostedplans.PlansInput(cfg))); err != nil {
				t.Fatal(err)
			}
			now := f.service.config.Clock().UTC().Truncate(time.Microsecond)
			end := now.Add(30 * 24 * time.Hour)
			grant := hostedplans.HostedGrant{ID: "grant_example", Plan: hostedplans.PlanReference{ID: "team", Version: 2}, Scope: []string{"native_execution"}, StartsAt: now.Add(-time.Hour), ExpiresAt: &end}
			if test.noEnd {
				grant.ExpiresAt = nil
			}
			if test.ended {
				end = now.Add(-time.Hour)
			}
			if test.revoked {
				grant.RevokedAt = &now
			}
			if test.future {
				grant.StartsAt = now.Add(time.Hour)
			}
			if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.service.accessOrganization(), corestore.Serving, func(w tenantstore.Writer) error {
				return w.CreateBillingGrant(t.Context(), billingstore.Grant{OrganizationID: f.service.accessOrganization(), ID: grant.ID, Plan: billingstore.PlanReference(grant.Plan), Scope: grant.Scope, StartsAt: grant.StartsAt, ExpiresAt: grant.ExpiresAt, RevokedAt: grant.RevokedAt})
			}); err != nil {
				t.Fatal(err)
			}
			response := f.billingAPI(t, "owner", http.MethodGet, "/billing?view=usage", "")
			requireNativeStatus(t, response, http.StatusOK)
			var view hostedBillingUsageView
			if err := json.Unmarshal(response.Body.Bytes(), &view); err != nil {
				t.Fatal(err)
			}
			active := !test.ended && !test.revoked && !test.future
			if view.Complimentary != active || active && (view.Name != "Team" || view.EffectiveBase != grant.Plan || view.MonthlyUSDCents == nil || *view.MonthlyUSDCents != 9900) {
				t.Fatalf("plan view=%+v", view)
			}
			if active && !test.noEnd {
				if view.ExpiresAt == nil || !view.ExpiresAt.Equal(end) {
					t.Fatalf("expiry=%v", view.ExpiresAt)
				}
			} else if view.ExpiresAt != nil || !strings.Contains(response.Body.String(), `"expires_at":null`) {
				t.Fatalf("unexpected expiry: %s", response.Body.String())
			}
		})
	}
}

func TestHostedBillingChatUsageAutoFundAndViewerAccess(t *testing.T) {
	t.Parallel()
	f, provider := newHostedBillingFixtureWithService(t, browserPreviewConfig)
	f.seedConversation(t)
	configureTestCredits(t, f, provider, billingstore.CreditAccount{
		PaymentMethod: "pm_credit",
		Failure:       "automatic payment failed; update the saved payment method",
	})
	postAICreditFixture(t, f.service.database, billingstore.CreditTransaction{
		Mode:         billing.ModeTest,
		Source:       "fixture-purchase",
		AmountMicros: 1_250_000,
		Kind:         "purchase",
		RecordedAt:   f.service.config.Clock().UTC(),
	})
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), "org_browser_preview", corestore.Serving, func(w tenantstore.Writer) error {
		return w.CreateConversationPrice(t.Context(), billingstore.ConversationPrice{OrganizationID: "org_browser_preview", ID: 1, Provider: "openai", Model: "gpt-6-luna", EffectiveAt: time.Unix(0, 0).UTC(), Input: .1, CachedInput: .01, Output: .5})
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.service.database.RecordConversationUsage(t.Context(), ConversationUsage{
		OrganizationID: "org_browser_preview",
		ProjectID:      tracker.ProjectID(f.project),
		ConversationID: f.conversation,
		TurnID:         "billing-chat-usage",
		Provider:       "openai",
		Model:          "gpt-6-luna",
		Tokens:         runner.AgentTokenCounts{InputTokens: 1_000_000, CachedInputTokens: 400_000, OutputTokens: 100_000, ReasoningOutputTokens: 30_000},
	}); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"viewer GET /billing", http.MethodGet, "/billing", ""},
		{"viewer POST /billing/checkout", http.MethodPost, "/billing/checkout", `{"price":"price_fixture","idempotency_key":"viewer-checkout"}`},
		{"viewer PUT /billing/credits/auto-fund", http.MethodPut, "/billing/credits/auto-fund", `{"enabled":true,"threshold_cents":100,"price":"price_credit"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			requireNativeStatus(t, f.billingAPI(t, "viewer", test.method, test.path, test.body), http.StatusForbidden)
		})
	}

	report := f.billingAPI(t, "owner", http.MethodGet, "/billing", "")
	requireNativeStatus(t, report, http.StatusOK)
	var before struct {
		ChatUsage struct {
			Tokens  int64   `json:"tokens"`
			CostUSD float64 `json:"cost_usd"`
			Turns   int64   `json:"turns"`
		} `json:"chat_usage"`
		AICredits struct {
			AutoEnabled    bool   `json:"auto_enabled"`
			ThresholdCents int64  `json:"threshold_cents"`
			PriceID        string `json:"price_id"`
			Failure        string `json:"failure"`
		} `json:"ai_credits"`
	}
	if err := json.Unmarshal(report.Body.Bytes(), &before); err != nil {
		t.Fatal(err)
	}
	if before.ChatUsage.Tokens != 1_100_000 || before.ChatUsage.Turns != 1 || math.Abs(before.ChatUsage.CostUSD-0.114) > 1e-8 {
		t.Fatalf("chat_usage = %+v", before.ChatUsage)
	}
	if before.AICredits.AutoEnabled || before.AICredits.Failure == "" {
		t.Fatalf("initial ai_credits = %+v", before.AICredits)
	}

	requireNativeStatus(t, f.billingAPI(t, "owner", http.MethodPut, "/billing/credits/auto-fund", `{"enabled":true,"threshold_cents":100,"price":"price_credit"}`), http.StatusNoContent)
	afterReport := f.billingAPI(t, "owner", http.MethodGet, "/billing", "")
	requireNativeStatus(t, afterReport, http.StatusOK)
	var after struct {
		AICredits struct {
			AutoEnabled    bool   `json:"auto_enabled"`
			ThresholdCents int64  `json:"threshold_cents"`
			PriceID        string `json:"price_id"`
			Failure        string `json:"failure"`
		} `json:"ai_credits"`
	}
	if err := json.Unmarshal(afterReport.Body.Bytes(), &after); err != nil {
		t.Fatal(err)
	}
	if !after.AICredits.AutoEnabled || after.AICredits.ThresholdCents != 100 || after.AICredits.PriceID != "price_credit" || after.AICredits.Failure != "" {
		t.Fatalf("persisted ai_credits = %+v", after.AICredits)
	}
}

func TestHostedBillingBootstrapBoundProviderOrganization(t *testing.T) {
	t.Parallel()
	f, _ := newHostedCustomerFixtureWithService(t, withAppClientFS(appClientBundle()))
	if f.service.config.Hosted.WorkOSOrganizationID == "" || f.service.config.Hosted.WorkOSOrganizationID == f.service.config.Hosted.OrganizationID {
		t.Fatalf("expected distinct provider org, got config=%q org=%q", f.service.config.Hosted.WorkOSOrganizationID, f.service.config.Hosted.OrganizationID)
	}
	f.service.config.Hosted.WorkOSOrganizationID = ""

	checkout := f.billingAPI(t, "owner", http.MethodPost, "/billing/checkout", `{"price":"price_fixture","idempotency_key":"bootstrap-k1"}`)
	if checkout.Code != http.StatusOK {
		t.Fatalf("API checkout with empty WorkOSOrganizationID = %d %s", checkout.Code, checkout.Body.String())
	}
	formCheckout := f.form(t, "owner", "/organization/billing/checkout", map[string][]string{"price": {"price_fixture"}})
	if formCheckout.Code != http.StatusSeeOther {
		t.Fatalf("form checkout with empty WorkOSOrganizationID = %d %s", formCheckout.Code, formCheckout.Body.String())
	}
	portal := f.billingAPI(t, "owner", http.MethodPost, "/billing/portal", `{"idempotency_key":"bootstrap-k2"}`)
	if portal.Code != http.StatusOK {
		t.Fatalf("API portal with empty WorkOSOrganizationID = %d %s", portal.Code, portal.Body.String())
	}
	formPortal := f.form(t, "owner", "/organization/billing/portal", map[string][]string{})
	if formPortal.Code != http.StatusSeeOther {
		t.Fatalf("form portal with empty WorkOSOrganizationID = %d %s", formPortal.Code, formPortal.Body.String())
	}

	internalIDAuthorizer := func(context.Context) (hubapi.APICredential, error) {
		return hubapi.APICredential{
			ID:         "cred_internal",
			HostedRole: "owner",
			Hosted:     &auth.HostedIdentity{Subject: "owner", OrganizationID: f.service.config.Hosted.OrganizationID},
		}, nil
	}
	if _, err := f.service.checkoutBilling(t.Context(), internalIDAuthorizer, "price_fixture", ""); !errors.Is(err, auth.ErrHostedIdentity) {
		t.Fatalf("checkout with internal org ID instead of bound provider ID = %v, want ErrHostedIdentity", err)
	}
	if _, err := f.service.portalBilling(t.Context(), internalIDAuthorizer, ""); !errors.Is(err, auth.ErrHostedIdentity) {
		t.Fatalf("portal with internal org ID instead of bound provider ID = %v, want ErrHostedIdentity", err)
	}
}

func TestHostedBillingAndCreditMutationsRejectAuthorizationCSRFBypass(t *testing.T) {
	t.Parallel()
	f, baseProvider := newHostedBillingFixture(t)
	provider := configureTestCredits(t, f, baseProvider, billingstore.CreditAccount{PaymentMethod: "pm_example"})
	provider.savedMethod = "pm_example"
	if _, err := f.service.ensureHostedCustomer(t.Context(), "user_browser_owner"); err != nil {
		t.Fatal(err)
	}

	routes := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"billing checkout", http.MethodPost, "/billing/checkout", `{"price":"price_fixture","idempotency_key":"csrf-bypass-checkout"}`},
		{"billing portal", http.MethodPost, "/billing/portal", `{"idempotency_key":"csrf-bypass-portal"}`},
		{"credit checkout", http.MethodPost, "/billing/credits/checkout", `{"price":"price_credit","idempotency_key":"csrf-bypass-credit-checkout"}`},
		{"credit auto-fund", http.MethodPut, "/billing/credits/auto-fund", `{"enabled":true,"threshold_cents":100,"price":"price_credit"}`},
	}

	for _, tc := range routes {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, f.server.URL+"/api/v2/organizations/org_browser_preview"+tc.path, strings.NewReader(tc.body))
			req.AddCookie(f.cookies["owner"])
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "x")
			rec := httptest.NewRecorder()
			f.service.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s %s with session cookie and dummy Authorization header = %d %s, want %d", tc.method, tc.path, rec.Code, rec.Body.String(), http.StatusForbidden)
			}
		})
	}
	if len(baseProvider.checkouts) != 0 || len(baseProvider.portals) != 0 || len(provider.creditCheckouts) != 0 {
		t.Fatalf("rejected requests reached provider: checkouts=%d portals=%d creditCheckouts=%d", len(baseProvider.checkouts), len(baseProvider.portals), len(provider.creditCheckouts))
	}
}
