package billing

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestStripeCredits(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, kind, status, customer, mode string
		amount                             int64
		wantError, wantPaid                bool
	}{
		{"confirmed checkout", "checkout.session.completed", "paid", "cus_test", "false", 500, false, true},
		{"unpaid checkout", "checkout.session.completed", "unpaid", "cus_test", "false", 500, false, false},
		{"delayed confirmation", "checkout.session.async_payment_succeeded", "paid", "cus_test", "false", 500, false, true},
		{"intent confirmation", "payment_intent.succeeded", "succeeded", "cus_test", "false", 500, false, true},
		{"declined intent", "payment_intent.payment_failed", "requires_payment_method", "cus_test", "false", 500, false, false},
		{"wrong customer", "payment_intent.succeeded", "succeeded", "cus_other", "false", 500, true, false},
		{"wrong mode", "payment_intent.succeeded", "succeeded", "cus_test", "true", 500, true, false},
		{"wrong amount", "payment_intent.succeeded", "succeeded", "cus_test", "false", 499, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, provider := newStripeFixture(t)
			metadata := `"metadata":{"detent_organization_id":"org_test","detent_credit_key":"credit_test","detent_credit_price":"price_credit","detent_credit_cents":"500"}`
			intent := fmt.Sprintf(`{"id":"pi_credit","customer":%q,"livemode":%s,"currency":"usd","amount":%d,"amount_received":%d,"status":"succeeded","payment_method":"pm_credit",%s}`, test.customer, test.mode, test.amount, test.amount, metadata)
			object := fmt.Sprintf(`{"id":"pi_credit","customer":%q,"livemode":%s,"currency":"usd","amount":%d,"amount_received":%d,"status":%q,%s}`, test.customer, test.mode, test.amount, test.amount, test.status, metadata)
			if test.kind != "payment_intent.succeeded" && test.kind != "payment_intent.payment_failed" {
				object = fmt.Sprintf(`{"id":"cs_test_credit","mode":"payment","payment_status":%q,"payment_intent":"pi_credit",%s}`, test.status, metadata)
			}
			f.responses["/v1/events/evt_credit"] = fmt.Sprintf(`{"id":"evt_credit","type":%q,"livemode":%s,"data":{"object":%s}}`, test.kind, test.mode, object)
			f.responses["/v1/payment_intents/pi_credit"] = intent
			payment, err := provider.(CreditProvider).CreditEvent(t.Context(), Binding{AccountID: "acct_test", CustomerID: "cus_test", OrganizationID: "org_test"}, "evt_credit")
			if (err != nil) != test.wantError || (payment.Status == "succeeded") != test.wantPaid {
				t.Fatalf("payment=%+v err=%v", payment, err)
			}
		})
	}
}

func TestStripeCreditRefundEvents(t *testing.T) {
	t.Parallel()
	creditMeta := `"metadata":{"detent_organization_id":"org_test","detent_credit_key":"credit_test","detent_credit_price":"price_credit","detent_credit_cents":"500"}`
	for _, test := range []struct {
		name           string
		kind           string
		object         string
		intent         string
		charge         string
		refunds        string
		wantError      bool
		wantRefunds    []CreditRefund
		wantPaymentKey string
	}{
		{
			name:           "full charge.refunded",
			kind:           "charge.refunded",
			object:         `{"id":"ch_credit","payment_intent":"pi_credit"}`,
			intent:         fmt.Sprintf(`{"id":"pi_credit","customer":"cus_test","livemode":false,"currency":"usd","amount":500,"amount_received":500,"status":"succeeded","latest_charge":"ch_credit",%s}`, creditMeta),
			charge:         `{"id":"ch_credit","customer":"cus_test","livemode":false,"currency":"usd","amount":500,"amount_refunded":500,"payment_intent":"pi_credit"}`,
			refunds:        `{"data":[{"id":"re_full","charge":"ch_credit","payment_intent":"pi_credit","currency":"usd","amount":500,"status":"succeeded"}],"has_more":false}`,
			wantRefunds:    []CreditRefund{{ID: "re_full", USDCents: 500}},
			wantPaymentKey: "credit_test",
		},
		{
			name:           "partial refund.updated",
			kind:           "refund.updated",
			object:         `{"id":"re_part2","charge":"ch_credit","payment_intent":"pi_credit"}`,
			intent:         fmt.Sprintf(`{"id":"pi_credit","customer":"cus_test","livemode":false,"currency":"usd","amount":500,"amount_received":500,"status":"succeeded","latest_charge":"ch_credit",%s}`, creditMeta),
			charge:         `{"id":"ch_credit","customer":"cus_test","livemode":false,"currency":"usd","amount":500,"amount_refunded":350,"payment_intent":"pi_credit"}`,
			refunds:        `{"data":[{"id":"re_part1","charge":"ch_credit","payment_intent":"pi_credit","currency":"usd","amount":200,"status":"succeeded"},{"id":"re_part2","charge":"ch_credit","payment_intent":"pi_credit","currency":"usd","amount":150,"status":"succeeded"}],"has_more":false}`,
			wantRefunds:    []CreditRefund{{ID: "re_part1", USDCents: 200}, {ID: "re_part2", USDCents: 150}},
			wantPaymentKey: "credit_test",
		},
		{
			name:           "refund.created resolves latest charge from payment intent",
			kind:           "refund.created",
			object:         `{"id":"re_part1","payment_intent":"pi_credit"}`,
			intent:         fmt.Sprintf(`{"id":"pi_credit","customer":"cus_test","livemode":false,"currency":"usd","amount":500,"amount_received":500,"status":"succeeded","latest_charge":"ch_credit",%s}`, creditMeta),
			charge:         `{"id":"ch_credit","customer":"cus_test","livemode":false,"currency":"usd","amount":500,"amount_refunded":200,"payment_intent":"pi_credit"}`,
			refunds:        `{"data":[{"id":"re_part1","charge":"ch_credit","payment_intent":"pi_credit","currency":"usd","amount":200,"status":"succeeded"}],"has_more":false}`,
			wantRefunds:    []CreditRefund{{ID: "re_part1", USDCents: 200}},
			wantPaymentKey: "credit_test",
		},
		{
			name:    "pending refund does not reverse yet",
			kind:    "refund.created",
			object:  `{"id":"re_pending","charge":"ch_credit","payment_intent":"pi_credit"}`,
			intent:  fmt.Sprintf(`{"id":"pi_credit","customer":"cus_test","livemode":false,"currency":"usd","amount":500,"amount_received":500,"status":"succeeded","latest_charge":"ch_credit",%s}`, creditMeta),
			charge:  `{"id":"ch_credit","customer":"cus_test","livemode":false,"currency":"usd","amount":500,"amount_refunded":200,"payment_intent":"pi_credit"}`,
			refunds: `{"data":[{"id":"re_pending","charge":"ch_credit","payment_intent":"pi_credit","currency":"usd","amount":200,"status":"pending"}],"has_more":false}`,
		},
		{
			name:    "failed refund with zero amount_refunded is ignored",
			kind:    "refund.failed",
			object:  `{"id":"re_failed","charge":"ch_credit","payment_intent":"pi_credit"}`,
			intent:  fmt.Sprintf(`{"id":"pi_credit","customer":"cus_test","livemode":false,"currency":"usd","amount":500,"amount_received":500,"status":"succeeded","latest_charge":"ch_credit",%s}`, creditMeta),
			charge:  `{"id":"ch_credit","customer":"cus_test","livemode":false,"currency":"usd","amount":500,"amount_refunded":0,"payment_intent":"pi_credit"}`,
			refunds: `{"data":[],"has_more":false}`,
		},
		{
			name:    "subscription invoice refund is ignored by credit handler",
			kind:    "charge.refunded",
			object:  `{"id":"ch_credit","payment_intent":"pi_credit"}`,
			intent:  `{"id":"pi_credit","customer":"cus_test","livemode":false,"currency":"usd","amount":9900,"amount_received":9900,"status":"succeeded","latest_charge":"ch_credit","metadata":{}}`,
			charge:  `{"id":"ch_credit","customer":"cus_test","livemode":false,"currency":"usd","amount":9900,"amount_refunded":9900,"payment_intent":"pi_credit"}`,
			refunds: `{"data":[],"has_more":false}`,
		},
		{
			name:      "wrong customer rejected",
			kind:      "charge.refunded",
			object:    `{"id":"ch_credit","payment_intent":"pi_credit"}`,
			intent:    fmt.Sprintf(`{"id":"pi_credit","customer":"cus_other","livemode":false,"currency":"usd","amount":500,"amount_received":500,"status":"succeeded","latest_charge":"ch_credit",%s}`, creditMeta),
			charge:    `{"id":"ch_credit","customer":"cus_other","livemode":false,"currency":"usd","amount":500,"amount_refunded":500,"payment_intent":"pi_credit"}`,
			refunds:   `{"data":[{"id":"re_full","charge":"ch_credit","payment_intent":"pi_credit","currency":"usd","amount":500,"status":"succeeded"}],"has_more":false}`,
			wantError: true,
		},
		{
			name:      "incomplete refund evidence rejected",
			kind:      "charge.refunded",
			object:    `{"id":"ch_credit","payment_intent":"pi_credit"}`,
			intent:    fmt.Sprintf(`{"id":"pi_credit","customer":"cus_test","livemode":false,"currency":"usd","amount":500,"amount_received":500,"status":"succeeded","latest_charge":"ch_credit",%s}`, creditMeta),
			charge:    `{"id":"ch_credit","customer":"cus_test","livemode":false,"currency":"usd","amount":500,"amount_refunded":500,"payment_intent":"pi_credit"}`,
			refunds:   `{"data":[{"id":"re_part1","charge":"ch_credit","payment_intent":"pi_credit","currency":"usd","amount":200,"status":"succeeded"}],"has_more":false}`,
			wantError: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, provider := newStripeFixture(t)
			f.responses["/v1/events/evt_refund"] = fmt.Sprintf(`{"id":"evt_refund","type":%q,"livemode":false,"data":{"object":%s}}`, test.kind, test.object)
			f.responses["/v1/payment_intents/pi_credit"] = test.intent
			f.responses["/v1/charges/ch_credit"] = test.charge
			f.responses["/v1/refunds"] = test.refunds
			payment, err := provider.(CreditProvider).CreditEvent(t.Context(), Binding{AccountID: "acct_test", CustomerID: "cus_test", OrganizationID: "org_test"}, "evt_refund")
			if (err != nil) != test.wantError {
				t.Fatalf("payment=%+v err=%v", payment, err)
			}
			if test.wantError {
				return
			}
			if payment.Key != test.wantPaymentKey || len(payment.Refunds) != len(test.wantRefunds) {
				t.Fatalf("payment=%+v wantKey=%q wantRefunds=%+v", payment, test.wantPaymentKey, test.wantRefunds)
			}
			for i, want := range test.wantRefunds {
				if payment.Refunds[i] != want {
					t.Fatalf("refund[%d]=%+v want=%+v", i, payment.Refunds[i], want)
				}
			}
		})
	}
}

func TestStripeCreditRefundPaginationAndReplay(t *testing.T) {
	t.Parallel()
	const creditMeta = `"metadata":{"detent_organization_id":"org_test","detent_credit_key":"credit_test","detent_credit_price":"price_credit","detent_credit_cents":"500"}`
	f, provider := newStripeFixture(t)
	f.responses["/v1/events/evt_refund_paged"] = `{"id":"evt_refund_paged","type":"charge.refunded","livemode":false,"data":{"object":{"id":"ch_credit","payment_intent":"pi_credit"}}}`
	f.responses["/v1/payment_intents/pi_credit"] = fmt.Sprintf(`{"id":"pi_credit","customer":"cus_test","livemode":false,"currency":"usd","amount":500,"amount_received":500,"status":"succeeded","latest_charge":"ch_credit",%s}`, creditMeta)
	f.responses["/v1/charges/ch_credit"] = `{"id":"ch_credit","customer":"cus_test","livemode":false,"currency":"usd","amount":500,"amount_refunded":350,"payment_intent":"pi_credit"}`

	var page1 strings.Builder
	page1.WriteString(`{"data":[`)
	for i := 1; i <= 100; i++ {
		if i > 1 {
			page1.WriteByte(',')
		}
		status := "failed"
		if i%2 == 0 {
			status = "canceled"
		}
		fmt.Fprintf(&page1, `{"id":"re_ignored_%03d","charge":"ch_credit","payment_intent":"pi_credit","currency":"usd","amount":50,"status":%q}`, i, status)
	}
	page1.WriteString(`],"has_more":true}`)

	f.responses["/v1/refunds?charge=ch_credit&limit=100"] = page1.String()
	f.responses["/v1/refunds?charge=ch_credit&limit=100&starting_after=re_ignored_100"] = `{"data":[` +
		`{"id":"re_ok_1","charge":"ch_credit","payment_intent":"pi_credit","currency":"usd","amount":200,"status":"succeeded"},` +
		`{"id":"re_ok_2","charge":"ch_credit","payment_intent":"pi_credit","currency":"usd","amount":150,"status":"succeeded"}` +
		`],"has_more":false}`

	binding := Binding{AccountID: "acct_test", CustomerID: "cus_test", OrganizationID: "org_test"}
	wantRefunds := []CreditRefund{{ID: "re_ok_1", USDCents: 200}, {ID: "re_ok_2", USDCents: 150}}
	for attempt := range 2 {
		payment, err := provider.(CreditProvider).CreditEvent(t.Context(), binding, "evt_refund_paged")
		if err != nil {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
		if payment.Key != "credit_test" || len(payment.Refunds) != len(wantRefunds) {
			t.Fatalf("attempt %d: payment=%+v wantRefunds=%+v", attempt, payment, wantRefunds)
		}
		for i, want := range wantRefunds {
			if payment.Refunds[i] != want {
				t.Fatalf("attempt %d refund[%d]=%+v want=%+v", attempt, i, payment.Refunds[i], want)
			}
		}
	}

	f.responses["/v1/refunds?charge=ch_credit&limit=100&starting_after=re_ignored_100"] = `{"data":[],"has_more":true}`
	if _, err := provider.(CreditProvider).CreditEvent(t.Context(), binding, "evt_refund_paged"); err == nil {
		t.Fatal("expected error when has_more=true with empty refund page")
	}
}

func TestStripeCreditPurchaseAndCharge(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, priceType, currency string
		cents                     int64
		automatic, wantError      bool
	}{
		{"checkout", "one_time", "usd", 500, false, false},
		{"saved method charge", "one_time", "usd", 500, true, false},
		{"recurring price rejected", "recurring", "usd", 500, false, true},
		{"other currency rejected", "one_time", "eur", 500, false, true},
		{"price mismatch rejected", "one_time", "usd", 499, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, provider := newStripeFixture(t)
			f.responses["/v1/prices/price_credit"] = fmt.Sprintf(`{"id":"price_credit","livemode":false,"active":true,"type":%q,"billing_scheme":"per_unit","currency":%q,"unit_amount":%d}`, test.priceType, test.currency, test.cents)
			f.responses["/v1/payment_intents"] = `{"id":"pi_credit","customer":"cus_test","livemode":false,"currency":"usd","amount":500,"amount_received":500,"status":"succeeded","payment_method":"pm_credit","metadata":{"detent_organization_id":"org_test","detent_credit_key":"credit_test","detent_credit_price":"price_credit","detent_credit_cents":"500"}}`
			request := CreditRequest{CheckoutRequest: CheckoutRequest{Binding: Binding{AccountID: "acct_test", CustomerID: "cus_test", OrganizationID: "org_test"}, PriceID: "price_credit", IdempotencyKey: "credit_test", ReturnURL: "https://cloud.detent.ai/settings/billing", ExpiresAt: time.Unix(1900000000, 0)}, USDCents: 500}
			var err error
			if test.automatic {
				_, err = provider.(CreditProvider).CreditCharge(t.Context(), request, "pm_credit")
			} else {
				_, err = provider.(CreditProvider).CreditCheckout(t.Context(), request)
			}
			if (err != nil) != test.wantError {
				t.Fatalf("err=%v", err)
			}
			if test.wantError {
				return
			}
			f.responses["/v1/customers/cus_test"] = `{"id":"cus_test","livemode":false,"metadata":{"detent_organization_id":"org_test"},"invoice_settings":{"default_payment_method":"pm_subscription"}}`
			method, err := provider.(CreditProvider).SavedCreditPaymentMethod(t.Context(), fixtureBinding())
			if err != nil || method != "pm_subscription" {
				t.Fatalf("saved method=%s err=%v", method, err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			form := f.posts[len(f.posts)-1]
			if f.keys[len(f.keys)-1] != "credit_test" {
				t.Fatal("missing durable key")
			}
			if test.automatic {
				if form.Get("off_session") != "true" || form.Get("confirm") != "true" || form.Get("payment_method") != "pm_credit" || form.Get("amount") != "500" {
					t.Fatalf("charge=%v", form)
				}
			}
			if !test.automatic {
				want := url.Values{
					"mode": {"payment"}, "customer": {"cus_test"}, "client_reference_id": {"org_test"},
					"line_items[0][price]": {"price_credit"}, "line_items[0][quantity]": {"1"},
					"success_url": {"https://cloud.detent.ai/settings/billing?credits=returned"},
					"cancel_url":  {"https://cloud.detent.ai/settings/billing"}, "expires_at": {"1900000000"},
					"payment_intent_data[setup_future_usage]": {"off_session"}, "payment_method_types[0]": {"card"},
					"metadata[detent_organization_id]": {"org_test"}, "metadata[detent_credit_key]": {"credit_test"},
					"metadata[detent_credit_price]": {"price_credit"}, "metadata[detent_credit_cents]": {"500"},
					"payment_intent_data[metadata][detent_organization_id]": {"org_test"},
					"payment_intent_data[metadata][detent_credit_key]":      {"credit_test"},
					"payment_intent_data[metadata][detent_credit_price]":    {"price_credit"},
					"payment_intent_data[metadata][detent_credit_cents]":    {"500"},
				}
				if form.Encode() != want.Encode() {
					t.Fatalf("credit checkout parameters changed: got %v, want %v", form, want)
				}
			}
		})
	}
}
