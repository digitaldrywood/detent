package billing

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var ErrPaymentFailed = errors.New("automatic payment failed; update the saved payment method")

type CreditRequest struct {
	CheckoutRequest
	USDCents int64
}

type CreditRefund struct {
	ID       string
	USDCents int64
}

type CreditPayment struct {
	Key           string
	ID            string
	PriceID       string
	USDCents      int64
	Status        string
	PaymentMethod string
	Refunds       []CreditRefund
}

type CreditProvider interface {
	SavedCreditPaymentMethod(context.Context, Binding) (string, error)
	CreditCheckout(context.Context, CreditRequest) (Session, error)
	CreditCharge(context.Context, CreditRequest, string) (CreditPayment, error)
	CreditEvent(context.Context, Binding, string) (CreditPayment, error)
}

func (s *stripeProvider) SavedCreditPaymentMethod(ctx context.Context, binding Binding) (string, error) {
	if err := s.verifyBinding(ctx, binding); err != nil {
		return "", err
	}
	var customer struct {
		InvoiceSettings struct {
			DefaultPaymentMethod string `json:"default_payment_method"`
		} `json:"invoice_settings"`
	}
	if err := s.request(ctx, http.MethodGet, "customers/"+binding.CustomerID, "", nil, &customer); err != nil {
		return "", err
	}
	if !validID(customer.InvoiceSettings.DefaultPaymentMethod, "pm_") {
		return "", ErrPaymentFailed
	}
	return customer.InvoiceSettings.DefaultPaymentMethod, nil
}

func (s *stripeProvider) creditPrice(ctx context.Context, request CreditRequest) error {
	if err := s.verifyBinding(ctx, request.Binding); err != nil {
		return err
	}
	if !validID(request.PriceID, "price_") || request.IdempotencyKey == "" || request.USDCents <= 0 {
		return errors.New("invalid AI credit pack")
	}
	var price struct {
		stripePrice
		Currency   string
		UnitAmount int64 `json:"unit_amount"`
	}
	if err := s.request(ctx, http.MethodGet, "prices/"+request.PriceID, "", nil, &price); err != nil {
		return err
	}
	if price.ID != request.PriceID || !s.mode(price.Livemode) || !price.Active || price.Type != "one_time" || price.BillingScheme != "per_unit" || price.Currency != "usd" || price.UnitAmount != request.USDCents {
		return errors.New("AI credit pack requires a matching active USD one-time price")
	}
	return nil
}

func creditMetadata(form url.Values, prefix string, request CreditRequest) {
	form.Set(prefix+"[detent_organization_id]", request.OrganizationID)
	form.Set(prefix+"[detent_credit_key]", request.IdempotencyKey)
	form.Set(prefix+"[detent_credit_price]", request.PriceID)
	form.Set(prefix+"[detent_credit_cents]", strconv.FormatInt(request.USDCents, 10))
}

func (s *stripeProvider) CreditCheckout(ctx context.Context, request CreditRequest) (Session, error) {
	if err := s.creditPrice(ctx, request); err != nil {
		return Session{}, err
	}
	form := url.Values{
		"mode": {"payment"}, "customer": {request.CustomerID}, "client_reference_id": {request.OrganizationID},
		"line_items[0][price]": {request.PriceID}, "line_items[0][quantity]": {"1"},
		"success_url": {request.ReturnURL + "?credits=returned"}, "cancel_url": {request.ReturnURL},
		"expires_at": {strconv.FormatInt(request.ExpiresAt.Unix(), 10)},
		"payment_intent_data[setup_future_usage]": {"off_session"},
		"payment_method_types[0]":                 {"card"},
	}
	creditMetadata(form, "metadata", request)
	creditMetadata(form, "payment_intent_data[metadata]", request)
	var response struct {
		ID, URL, Customer string
		Livemode          *bool
		ExpiresAt         int64 `json:"expires_at"`
	}
	if err := s.request(ctx, http.MethodPost, "checkout/sessions", request.IdempotencyKey, form, &response); err != nil {
		return Session{}, err
	}
	if !validID(response.ID, s.sessionPrefix()) || !s.mode(response.Livemode) || response.Customer != request.CustomerID || !sessionURL(response.URL, "checkout.stripe.com") || response.ExpiresAt != request.ExpiresAt.Unix() {
		return Session{}, errors.New("invalid AI credit checkout response")
	}
	return Session{ID: response.ID, URL: response.URL, ExpiresAt: time.Unix(response.ExpiresAt, 0).UTC()}, nil
}

type stripeCreditIntent struct {
	ID, Customer, Currency, Status string
	Livemode                       *bool
	Amount                         int64
	AmountReceived                 int64  `json:"amount_received"`
	PaymentMethod                  string `json:"payment_method"`
	LatestCharge                   string `json:"latest_charge"`
	Metadata                       map[string]string
}

func (s *stripeProvider) creditPayment(binding Binding, intent stripeCreditIntent) (CreditPayment, error) {
	if !validID(intent.ID, "pi_") || !s.mode(intent.Livemode) || intent.Customer != binding.CustomerID || intent.Metadata["detent_organization_id"] != binding.OrganizationID {
		return CreditPayment{}, errors.New("AI credit payment binding mismatch")
	}
	cents, err := strconv.ParseInt(intent.Metadata["detent_credit_cents"], 10, 64)
	if err != nil || cents <= 0 || intent.Currency != "usd" || intent.Amount != cents || intent.Status == "succeeded" && intent.AmountReceived != cents {
		return CreditPayment{}, errors.New("AI credit payment amount mismatch")
	}
	return CreditPayment{Key: intent.Metadata["detent_credit_key"], ID: intent.ID, PriceID: intent.Metadata["detent_credit_price"], USDCents: cents, Status: intent.Status, PaymentMethod: intent.PaymentMethod}, nil
}

func (s *stripeProvider) CreditCharge(ctx context.Context, request CreditRequest, method string) (CreditPayment, error) {
	if err := s.creditPrice(ctx, request); err != nil {
		return CreditPayment{}, err
	}
	if !validID(method, "pm_") {
		return CreditPayment{}, ErrPaymentFailed
	}
	form := url.Values{"customer": {request.CustomerID}, "amount": {strconv.FormatInt(request.USDCents, 10)}, "currency": {"usd"}, "payment_method": {method}, "off_session": {"true"}, "confirm": {"true"}, "payment_method_types[0]": {"card"}}
	creditMetadata(form, "metadata", request)
	var intent stripeCreditIntent
	if err := s.request(ctx, http.MethodPost, "payment_intents", request.IdempotencyKey, form, &intent); err != nil {
		return CreditPayment{}, err
	}
	payment, err := s.creditPayment(request.Binding, intent)
	if err != nil {
		return CreditPayment{}, err
	}
	if payment.Key != request.IdempotencyKey || payment.PriceID != request.PriceID || payment.USDCents != request.USDCents {
		return CreditPayment{}, errors.New("automatic AI credit payment does not match the purchase")
	}
	return payment, nil
}

func (s *stripeProvider) CreditEvent(ctx context.Context, binding Binding, id string) (CreditPayment, error) {
	if err := s.verifyBinding(ctx, binding); err != nil {
		return CreditPayment{}, err
	}
	if !validID(id, "evt_") {
		return CreditPayment{}, errors.New("invalid AI credit event")
	}
	var event struct {
		ID, Type string
		Livemode *bool
		Data     struct {
			Object struct {
				stripeCreditIntent
				Mode          string
				PaymentStatus string `json:"payment_status"`
				PaymentIntent string `json:"payment_intent"`
				Charge        string
			}
		}
	}
	if err := s.request(ctx, http.MethodGet, "events/"+id, "", nil, &event); err != nil {
		return CreditPayment{}, err
	}
	if event.ID != id || !s.mode(event.Livemode) {
		return CreditPayment{}, errors.New("AI credit event mode mismatch")
	}
	object := event.Data.Object
	if event.Type == "charge.refunded" || strings.HasPrefix(event.Type, "refund.") {
		return s.creditRefundEvent(ctx, binding, event.Type, object.ID, object.Charge, object.PaymentIntent)
	}
	if object.Metadata["detent_credit_key"] == "" {
		return CreditPayment{}, nil
	}
	if event.Type == "checkout.session.completed" || event.Type == "checkout.session.async_payment_succeeded" {
		if object.Mode != "payment" || object.PaymentStatus != "paid" {
			return CreditPayment{}, nil
		}
		if !validID(object.PaymentIntent, "pi_") {
			return CreditPayment{}, errors.New("invalid AI credit payment intent")
		}
		var intent stripeCreditIntent
		if err := s.request(ctx, http.MethodGet, "payment_intents/"+object.PaymentIntent, "", nil, &intent); err != nil {
			return CreditPayment{}, err
		}
		if intent.Status != "succeeded" {
			return CreditPayment{}, nil
		}
		return s.creditPayment(binding, intent)
	}
	if event.Type == "payment_intent.succeeded" || event.Type == "payment_intent.payment_failed" || event.Type == "payment_intent.canceled" {
		return s.creditPayment(binding, object.stripeCreditIntent)
	}
	return CreditPayment{}, nil
}

type stripeCreditCharge struct {
	ID             string
	Customer       string
	Livemode       *bool
	Currency       string
	Amount         int64
	AmountRefunded int64  `json:"amount_refunded"`
	PaymentIntent  string `json:"payment_intent"`
}

func (s *stripeProvider) creditRefundEvent(ctx context.Context, binding Binding, kind, objectID, chargeID, paymentIntentID string) (CreditPayment, error) {
	if kind == "charge.refunded" {
		if !validID(objectID, "ch_") {
			return CreditPayment{}, errors.New("invalid AI credit refund charge")
		}
		chargeID = objectID
	} else {
		if !validID(objectID, "re_") {
			return CreditPayment{}, errors.New("invalid AI credit refund")
		}
		if chargeID != "" && !validID(chargeID, "ch_") {
			return CreditPayment{}, errors.New("invalid AI credit refund charge")
		}
	}
	if paymentIntentID != "" && !validID(paymentIntentID, "pi_") {
		return CreditPayment{}, errors.New("invalid AI credit payment intent")
	}
	var charge stripeCreditCharge
	hasCharge := false
	if chargeID != "" {
		if err := s.request(ctx, http.MethodGet, "charges/"+chargeID, "", nil, &charge); err != nil {
			return CreditPayment{}, err
		}
		hasCharge = true
		if paymentIntentID == "" && charge.PaymentIntent != "" {
			if !validID(charge.PaymentIntent, "pi_") {
				return CreditPayment{}, errors.New("invalid AI credit payment intent")
			}
			paymentIntentID = charge.PaymentIntent
		}
	}
	if paymentIntentID == "" {
		return CreditPayment{}, nil
	}
	var intent stripeCreditIntent
	if err := s.request(ctx, http.MethodGet, "payment_intents/"+paymentIntentID, "", nil, &intent); err != nil {
		return CreditPayment{}, err
	}
	if intent.Metadata["detent_credit_key"] == "" {
		return CreditPayment{}, nil
	}
	payment, err := s.creditPayment(binding, intent)
	if err != nil {
		return CreditPayment{}, err
	}
	if !hasCharge {
		if !validID(intent.LatestCharge, "ch_") {
			return CreditPayment{}, errors.New("invalid AI credit refund charge")
		}
		chargeID = intent.LatestCharge
		if err := s.request(ctx, http.MethodGet, "charges/"+chargeID, "", nil, &charge); err != nil {
			return CreditPayment{}, err
		}
	}
	if charge.ID != chargeID || charge.Customer != binding.CustomerID || !s.mode(charge.Livemode) || charge.PaymentIntent != payment.ID || charge.Currency != "usd" || charge.Amount != payment.USDCents || charge.AmountRefunded < 0 || charge.AmountRefunded > charge.Amount {
		return CreditPayment{}, errors.New("AI credit refund charge mismatch")
	}
	if charge.AmountRefunded == 0 {
		return CreditPayment{}, nil
	}
	const maxCreditRefundPages = 20
	seen := make(map[string]struct{})
	var succeededTotal, pendingTotal int64
	var startingAfter string
	hasMore := false
	for range maxCreditRefundPages {
		params := url.Values{"charge": {chargeID}, "limit": {"100"}}
		if startingAfter != "" {
			params.Set("starting_after", startingAfter)
		}
		var refunds stripeList[struct {
			ID            string
			Charge        string
			PaymentIntent string `json:"payment_intent"`
			Currency      string
			Amount        int64
			Status        string
		}]
		if err := s.request(ctx, http.MethodGet, "refunds", "", params, &refunds); err != nil {
			return CreditPayment{}, err
		}
		for _, refund := range refunds.Data {
			if !validID(refund.ID, "re_") || refund.Charge != chargeID || (refund.PaymentIntent != "" && refund.PaymentIntent != payment.ID) || refund.Currency != "usd" || refund.Amount <= 0 {
				return CreditPayment{}, errors.New("AI credit refund binding mismatch")
			}
			if _, duplicate := seen[refund.ID]; duplicate {
				return CreditPayment{}, errors.New("AI credit refund duplicate id")
			}
			seen[refund.ID] = struct{}{}
			switch refund.Status {
			case "succeeded":
				if succeededTotal > payment.USDCents-refund.Amount {
					return CreditPayment{}, errors.New("AI credit refund amount exceeds purchase")
				}
				succeededTotal += refund.Amount
				payment.Refunds = append(payment.Refunds, CreditRefund{ID: refund.ID, USDCents: refund.Amount})
			case "pending", "requires_action":
				if pendingTotal > payment.USDCents-refund.Amount {
					return CreditPayment{}, errors.New("AI credit refund amount exceeds purchase")
				}
				pendingTotal += refund.Amount
			}
		}
		hasMore = refunds.HasMore
		if !hasMore {
			break
		}
		if len(refunds.Data) == 0 {
			return CreditPayment{}, errors.New("AI credit refund evidence is incomplete")
		}
		startingAfter = refunds.Data[len(refunds.Data)-1].ID
	}
	if hasMore {
		return CreditPayment{}, errors.New("AI credit refund history exceeded its supported count")
	}
	if succeededTotal > payment.USDCents-pendingTotal || succeededTotal+pendingTotal != charge.AmountRefunded {
		return CreditPayment{}, errors.New("AI credit refund evidence is incomplete")
	}
	if len(payment.Refunds) == 0 {
		return CreditPayment{}, nil
	}
	return payment, nil
}
