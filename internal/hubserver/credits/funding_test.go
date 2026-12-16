package credits

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/billing"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
)

func TestAICreditAutoFundFailureDoesNotRegressWebhookPayment(t *testing.T) {
	t.Parallel()
	repository := hubtest.Repository(t)
	d, p := fundingFixture(t, repository)
	p.chargeError = billing.ErrPaymentFailed
	p.duringCharge = func(ctx context.Context, request billing.CreditRequest) error {
		p.payment = billing.CreditPayment{Key: request.IdempotencyKey, ID: "pi_autofund_race", PriceID: request.PriceID, USDCents: request.USDCents, Status: "succeeded"}
		if err := d.write(ctx, func(writer tenantstore.Writer) error {
			_, err := writer.CreateBillingEvent(ctx, billingstore.Event{OrganizationID: d.deps.Organization, ID: "evt_autofund_race", Type: "payment_intent.succeeded", ReceivedAt: d.deps.Now().UTC()})
			return err
		}); err != nil {
			return err
		}
		return d.Event(ctx, "evt_autofund_race", "payment_intent.succeeded")
	}
	if err := d.AutoFund(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := repository.ReadTenant(t.Context(), d.deps.Organization, corestore.Serving, func(reader tenantstore.Reader) error {
		purchase, err := reader.BillingCreditPurchase(t.Context(), p.payment.Key)
		if err != nil {
			return err
		}
		account, err := reader.BillingCreditAccount(t.Context(), billing.ModeTest)
		if err != nil {
			return err
		}
		rows, err := reader.BillingCreditTransactions(t.Context(), billing.ModeTest, 0, 10)
		if err != nil {
			return err
		}
		if purchase.State != "paid" || purchase.PaymentID != "pi_autofund_race" || !account.AutoEnabled || account.Failure != "" || account.BalanceMicros != 5000000 || account.ThresholdCents != 100 || account.PriceID != "price_credit" || account.PaymentMethod != "pm_credit" || len(rows) != 1 {
			return errors.New("failed charge response regressed or duplicated the webhook payment")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAICreditRefundReversal(t *testing.T) {
	t.Parallel()
	type refundStep struct {
		eventID           string
		eventKind         string
		payment           billing.CreditPayment
		spendBeforeMicros int64
		seedExtraPackKey  string
	}
	for _, test := range []struct {
		name            string
		seedPaidFirst   bool
		spendMicros     int64
		steps           []refundStep
		wantBalance     int64
		wantRowCount    int
		wantLedgerDelta int64
	}{
		{
			name:          "full refund via charge.refunded",
			seedPaidFirst: true,
			steps: []refundStep{
				{
					eventID:   "evt_full_refund",
					eventKind: "charge.refunded",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_full", USDCents: 500}},
					},
				},
			},
			wantBalance:     0,
			wantRowCount:    2,
			wantLedgerDelta: -5000000,
		},
		{
			name:          "partial refunds via refund.updated and charge.refunded",
			seedPaidFirst: true,
			steps: []refundStep{
				{
					eventID:   "evt_part_1",
					eventKind: "refund.updated",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_part1", USDCents: 200}},
					},
				},
				{
					eventID:   "evt_part_2",
					eventKind: "charge.refunded",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_part1", USDCents: 200}, {ID: "re_part2", USDCents: 150}},
					},
				},
			},
			wantBalance:     1500000,
			wantRowCount:    3,
			wantLedgerDelta: -3500000,
		},
		{
			name:          "duplicate webhook replay and cross-event replay are idempotent",
			seedPaidFirst: true,
			steps: []refundStep{
				{
					eventID:   "evt_dup_1",
					eventKind: "charge.refunded",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_once", USDCents: 500}},
					},
				},
				{
					eventID:   "evt_dup_1",
					eventKind: "charge.refunded",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_once", USDCents: 500}},
					},
				},
				{
					eventID:   "evt_dup_2",
					eventKind: "refund.created",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_once", USDCents: 500}},
					},
				},
				{
					eventID:   "evt_dup_3",
					eventKind: "refund.updated",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_once", USDCents: 500}},
					},
				},
			},
			wantBalance:     0,
			wantRowCount:    2,
			wantLedgerDelta: -5000000,
		},
		{
			name:          "out-of-order refund before payment_intent.succeeded",
			seedPaidFirst: false,
			steps: []refundStep{
				{
					eventID:   "evt_refund_first",
					eventKind: "charge.refunded",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_early", USDCents: 500}},
					},
				},
				{
					eventID:   "evt_paid_late",
					eventKind: "payment_intent.succeeded",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
					},
				},
			},
			wantBalance:     0,
			wantRowCount:    2,
			wantLedgerDelta: -5000000,
		},
		{
			name:          "full refund after partial spend reverses only unspent balance and replays idempotently",
			seedPaidFirst: true,
			spendMicros:   3000000,
			steps: []refundStep{
				{
					eventID:   "evt_spent_full_1",
					eventKind: "charge.refunded",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_spent_full", USDCents: 500}},
					},
				},
				{
					eventID:   "evt_spent_full_2",
					eventKind: "refund.updated",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_spent_full", USDCents: 500}},
					},
				},
			},
			wantBalance:     0,
			wantRowCount:    3,
			wantLedgerDelta: -2000000,
		},
		{
			name:          "full refund after full spend records zero reversal and replay does not deduct later pack",
			seedPaidFirst: true,
			spendMicros:   5000000,
			steps: []refundStep{
				{
					eventID:   "evt_fully_spent_1",
					eventKind: "charge.refunded",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_fully_spent", USDCents: 500}},
					},
				},
				{
					seedExtraPackKey: "pack_key_2",
					eventID:          "evt_fully_spent_2",
					eventKind:        "refund.updated",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_fully_spent", USDCents: 500}},
					},
				},
			},
			wantBalance:     5000000,
			wantRowCount:    4,
			wantLedgerDelta: 0,
		},
		{
			name:          "multiple partial refunds on partially spent pack cap at remaining balance",
			seedPaidFirst: true,
			spendMicros:   2000000,
			steps: []refundStep{
				{
					eventID:   "evt_multi_part_spent",
					eventKind: "charge.refunded",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_spent_p1", USDCents: 200}, {ID: "re_spent_p2", USDCents: 200}},
					},
				},
			},
			wantBalance:     0,
			wantRowCount:    4,
			wantLedgerDelta: -3000000,
		},
		{
			name:          "first refund after full spend and replenishment does not deduct later pack",
			seedPaidFirst: true,
			spendMicros:   5000000,
			steps: []refundStep{
				{
					seedExtraPackKey: "pack_key_2",
					eventID:          "evt_post_replenish_full_1",
					eventKind:        "charge.refunded",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_post_replenish_full", USDCents: 500}},
					},
				},
				{
					eventID:   "evt_post_replenish_full_2",
					eventKind: "refund.updated",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_post_replenish_full", USDCents: 500}},
					},
				},
			},
			wantBalance:     5000000,
			wantRowCount:    4,
			wantLedgerDelta: 0,
		},
		{
			name:          "first refund after partial spend and replenishment deducts only refunded pack unspent amount",
			seedPaidFirst: true,
			spendMicros:   3000000,
			steps: []refundStep{
				{
					seedExtraPackKey: "pack_key_2",
					eventID:          "evt_post_replenish_partial",
					eventKind:        "charge.refunded",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_post_replenish_partial", USDCents: 500}},
					},
				},
			},
			wantBalance:     5000000,
			wantRowCount:    4,
			wantLedgerDelta: -2000000,
		},
		{
			name:          "multiple partial refunds after partial spend and replenishment cap at pack unspent amount",
			seedPaidFirst: true,
			spendMicros:   3000000,
			steps: []refundStep{
				{
					seedExtraPackKey: "pack_key_2",
					eventID:          "evt_post_replenish_multi_1",
					eventKind:        "refund.updated",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_post_replenish_p1", USDCents: 150}},
					},
				},
				{
					eventID:   "evt_post_replenish_multi_2",
					eventKind: "charge.refunded",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_post_replenish_p1", USDCents: 150}, {ID: "re_post_replenish_p2", USDCents: 200}},
					},
				},
			},
			wantBalance:     5000000,
			wantRowCount:    5,
			wantLedgerDelta: -2000000,
		},
		{
			name:          "refund of later pack followed by refund of earlier pack reverses both packs",
			seedPaidFirst: true,
			steps: []refundStep{
				{
					seedExtraPackKey: "pack_key_2",
					eventID:          "evt_refund_later_pack",
					eventKind:        "charge.refunded",
					payment: billing.CreditPayment{
						Key: "pack_key_2", ID: "pi_pack_key_2", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_later_pack", USDCents: 500}},
					},
				},
				{
					eventID:   "evt_refund_earlier_pack",
					eventKind: "charge.refunded",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_earlier_pack", USDCents: 500}},
					},
				},
			},
			wantBalance:     0,
			wantRowCount:    4,
			wantLedgerDelta: -10000000,
		},
		{
			name:          "earlier pack reversal then spend then replenish leaves later pack zero unspent and preserves newest pack",
			seedPaidFirst: true,
			steps: []refundStep{
				{
					seedExtraPackKey: "pack_key_2",
					eventID:          "evt_refund_pack_a",
					eventKind:        "charge.refunded",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_pack_a_full", USDCents: 500}},
					},
				},
				{
					spendBeforeMicros: 5000000,
					seedExtraPackKey:  "pack_key_3",
					eventID:           "evt_refund_pack_b",
					eventKind:         "charge.refunded",
					payment: billing.CreditPayment{
						Key: "pack_key_2", ID: "pi_pack_key_2", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_pack_b_full", USDCents: 500}},
					},
				},
			},
			wantBalance:     5000000,
			wantRowCount:    6,
			wantLedgerDelta: -5000000,
		},
		{
			name:          "partial earlier reversal before and after second pack preserves third pack after partial spend",
			seedPaidFirst: true,
			steps: []refundStep{
				{
					eventID:   "evt_pack_a_part1",
					eventKind: "refund.updated",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_a_p1", USDCents: 200}},
					},
				},
				{
					seedExtraPackKey: "pack_key_2",
					eventID:          "evt_pack_a_part2",
					eventKind:        "charge.refunded",
					payment: billing.CreditPayment{
						Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_a_p1", USDCents: 200}, {ID: "re_a_p2", USDCents: 300}},
					},
				},
				{
					spendBeforeMicros: 2000000,
					seedExtraPackKey:  "pack_key_3",
					eventID:           "evt_pack_b_after_partial",
					eventKind:         "charge.refunded",
					payment: billing.CreditPayment{
						Key: "pack_key_2", ID: "pi_pack_key_2", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						Refunds: []billing.CreditRefund{{ID: "re_b_after_partial", USDCents: 500}},
					},
				},
			},
			wantBalance:     5000000,
			wantRowCount:    7,
			wantLedgerDelta: -8000000,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			repository := hubtest.Repository(t)
			orgA, pA := fundingTenantFixture(t, repository)
			orgB, pB := fundingTenantFixture(t, repository)

			seedPurchase := func(svc *Service, p *creditProvider, key, paymentID, eventID string, paid bool) {
				t.Helper()
				if err := svc.write(t.Context(), func(w tenantstore.Writer) error {
					return w.CreateBillingCreditPurchase(t.Context(), billingstore.CreditPurchase{
						OrganizationID: svc.deps.Organization,
						Key:            key,
						Mode:           billing.ModeTest,
						PriceID:        "price_credit",
						USDCents:       500,
						State:          "pending",
						CreatedAt:      svc.deps.Now().UTC(),
					})
				}); err != nil {
					t.Fatal(err)
				}
				if !paid {
					return
				}
				p.payment = billing.CreditPayment{Key: key, ID: paymentID, PriceID: "price_credit", USDCents: 500, Status: "succeeded"}
				if err := svc.write(t.Context(), func(w tenantstore.Writer) error {
					_, err := w.CreateBillingEvent(t.Context(), billingstore.Event{OrganizationID: svc.deps.Organization, ID: eventID, Type: "payment_intent.succeeded", ReceivedAt: svc.deps.Now().UTC()})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if err := svc.Event(t.Context(), eventID, "payment_intent.succeeded"); err != nil {
					t.Fatal(err)
				}
			}

			seedPurchase(orgA, pA, "pack_key", "pi_pack", "evt_seed_paid", test.seedPaidFirst)
			seedPurchase(orgB, pB, "pack_key", "pi_pack", "evt_seed_paid", true)

			if test.spendMicros > 0 {
				if err := orgA.write(t.Context(), func(w tenantstore.Writer) error {
					_, err := w.PostBillingCredit(t.Context(), billingstore.CreditTransaction{
						OrganizationID: orgA.deps.Organization,
						Mode:           billing.ModeTest,
						Source:         "usage:prior_spend",
						AmountMicros:   -test.spendMicros,
						Kind:           "usage",
						RecordedAt:     orgA.deps.Now().UTC(),
					})
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}

			for i, step := range test.steps {
				if step.spendBeforeMicros > 0 {
					if err := orgA.write(t.Context(), func(w tenantstore.Writer) error {
						_, err := w.PostBillingCredit(t.Context(), billingstore.CreditTransaction{
							OrganizationID: orgA.deps.Organization,
							Mode:           billing.ModeTest,
							Source:         fmt.Sprintf("usage:step_%d", i),
							AmountMicros:   -step.spendBeforeMicros,
							Kind:           "usage",
							RecordedAt:     orgA.deps.Now().UTC(),
						})
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
				if step.seedExtraPackKey != "" {
					seedPurchase(orgA, pA, step.seedExtraPackKey, "pi_"+step.seedExtraPackKey, "evt_paid_"+step.seedExtraPackKey, true)
				}
				pA.payment = step.payment
				if err := orgA.write(t.Context(), func(w tenantstore.Writer) error {
					_, err := w.CreateBillingEvent(t.Context(), billingstore.Event{OrganizationID: orgA.deps.Organization, ID: step.eventID, Type: step.eventKind, ReceivedAt: orgA.deps.Now().UTC()})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if err := orgA.Event(t.Context(), step.eventID, step.eventKind); err != nil {
					t.Fatalf("event %s (%s): %v", step.eventID, step.eventKind, err)
				}
			}

			if err := repository.ReadTenant(t.Context(), orgA.deps.Organization, corestore.Serving, func(r tenantstore.Reader) error {
				account, err := r.BillingCreditAccount(t.Context(), billing.ModeTest)
				if err != nil {
					return err
				}
				if account.BalanceMicros != test.wantBalance {
					t.Fatalf("orgA balance=%d want=%d", account.BalanceMicros, test.wantBalance)
				}
				rows, err := r.BillingCreditTransactions(t.Context(), billing.ModeTest, 0, 20)
				if err != nil {
					return err
				}
				if len(rows) != test.wantRowCount {
					t.Fatalf("orgA rows=%d want=%d (%+v)", len(rows), test.wantRowCount, rows)
				}
				var refundSum int64
				for _, row := range rows {
					if strings.HasPrefix(row.Source, "refund:") {
						refundSum += row.AmountMicros
					}
				}
				if refundSum != test.wantLedgerDelta {
					t.Fatalf("orgA refundSum=%d want=%d", refundSum, test.wantLedgerDelta)
				}
				for _, step := range test.steps {
					ev, err := r.BillingEvent(t.Context(), step.eventID)
					if err != nil {
						return err
					}
					if !ev.CreditProcessed {
						t.Fatalf("orgA event %s was not marked credit_processed", step.eventID)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			if err := repository.ReadTenant(t.Context(), orgB.deps.Organization, corestore.Serving, func(r tenantstore.Reader) error {
				account, err := r.BillingCreditAccount(t.Context(), billing.ModeTest)
				if err != nil {
					return err
				}
				if account.BalanceMicros != 5000000 {
					t.Fatalf("orgB balance=%d want=5000000 (cross-tenant leak)", account.BalanceMicros)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			pB.payment = billing.CreditPayment{
				Key: "pack_key", ID: "pi_pack", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
				Refunds: []billing.CreditRefund{{ID: "re_org_b", USDCents: 100}},
			}
			if err := orgB.write(t.Context(), func(w tenantstore.Writer) error {
				_, err := w.CreateBillingEvent(t.Context(), billingstore.Event{OrganizationID: orgB.deps.Organization, ID: "evt_org_b_refund", Type: "charge.refunded", ReceivedAt: orgB.deps.Now().UTC()})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := orgB.Event(t.Context(), "evt_org_b_refund", "charge.refunded"); err != nil {
				t.Fatal(err)
			}
			if err := repository.ReadTenant(t.Context(), orgB.deps.Organization, corestore.Serving, func(r tenantstore.Reader) error {
				account, err := r.BillingCreditAccount(t.Context(), billing.ModeTest)
				if err != nil {
					return err
				}
				if account.BalanceMicros != 4000000 {
					t.Fatalf("orgB balance after own refund=%d want=4000000", account.BalanceMicros)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

type refundBarrierWriter struct {
	billingstore.Writer
	onPost     func(context.Context)
	onPurchase func()
	postOnce   sync.Once
	purchOnce  sync.Once
}

func (w *refundBarrierWriter) PostBillingCredit(ctx context.Context, row billingstore.CreditTransaction) (bool, error) {
	if w.onPost != nil {
		w.postOnce.Do(func() { w.onPost(ctx) })
	}
	return w.Writer.PostBillingCredit(ctx, row)
}

func (w *refundBarrierWriter) BillingCreditPurchase(ctx context.Context, key string) (billingstore.CreditPurchase, error) {
	purchase, err := w.Writer.BillingCreditPurchase(ctx, key)
	if err == nil && w.onPurchase != nil {
		w.purchOnce.Do(w.onPurchase)
	}
	return purchase, err
}

type duplicatePostWriter struct {
	billingstore.Writer
	reversedCalls int
}

func (w *duplicatePostWriter) PostBillingCredit(context.Context, billingstore.CreditTransaction) (bool, error) {
	return false, nil
}

func (w *duplicatePostWriter) AddBillingCreditPurchaseReversed(ctx context.Context, key string, reversedMicros int64) error {
	w.reversedCalls++
	return w.Writer.AddBillingCreditPurchaseReversed(ctx, key, reversedMicros)
}

func TestAICreditRefundConcurrentSerialization(t *testing.T) {
	t.Parallel()
	repository := hubtest.Repository(t, hubtest.WithMaxConnections(4))

	t.Run("concurrent duplicate and sibling refunds preserve purchase reversed accounting", func(t *testing.T) {
		cases := []struct {
			name             string
			spendBefore      int64
			buySecondPack    bool
			tx1Refund        billing.CreditRefund
			tx2Refund        billing.CreditRefund
			followupRefund   *billing.CreditRefund
			wantBalance      int64
			wantReversed     int64
			wantAfterFollow  int64
			wantReversedPost int64
		}{
			{
				name:             "concurrent duplicate partial refund then remainder",
				tx1Refund:        billing.CreditRefund{ID: "re_dup_1", USDCents: 200},
				tx2Refund:        billing.CreditRefund{ID: "re_dup_1", USDCents: 200},
				followupRefund:   &billing.CreditRefund{ID: "re_dup_2", USDCents: 300},
				wantBalance:      3000000,
				wantReversed:     2000000,
				wantAfterFollow:  0,
				wantReversedPost: 5000000,
			},
			{
				name:          "concurrent sibling partial refunds after partial spend and second pack",
				spendBefore:   2000000,
				buySecondPack: true,
				tx1Refund:     billing.CreditRefund{ID: "re_sib_1", USDCents: 200},
				tx2Refund:     billing.CreditRefund{ID: "re_sib_2", USDCents: 200},
				wantBalance:   5000000,
				wantReversed:  3000000,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				svc, _ := fundingTenantFixture(t, repository)
				if err := svc.write(t.Context(), func(w tenantstore.Writer) error {
					if err := w.CreateBillingCreditPurchase(t.Context(), billingstore.CreditPurchase{
						OrganizationID: svc.deps.Organization, Key: "pack_a", Mode: billing.ModeTest,
						PriceID: "price_credit", USDCents: 500, State: "pending", CreatedAt: svc.deps.Now().UTC(),
					}); err != nil {
						return err
					}
					if err := svc.ApplyPayment(t.Context(), w, billing.CreditPayment{
						Key: "pack_a", ID: "pi_pack_a", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
					}); err != nil {
						return err
					}
					if tc.spendBefore > 0 {
						if _, err := w.PostBillingCredit(t.Context(), billingstore.CreditTransaction{
							OrganizationID: svc.deps.Organization, Mode: billing.ModeTest,
							Source: "usage:before", AmountMicros: -tc.spendBefore, Kind: "usage", RecordedAt: svc.deps.Now().UTC(),
						}); err != nil {
							return err
						}
					}
					if tc.buySecondPack {
						if err := w.CreateBillingCreditPurchase(t.Context(), billingstore.CreditPurchase{
							OrganizationID: svc.deps.Organization, Key: "pack_b", Mode: billing.ModeTest,
							PriceID: "price_credit", USDCents: 500, State: "pending", CreatedAt: svc.deps.Now().UTC(),
						}); err != nil {
							return err
						}
						if err := svc.ApplyPayment(t.Context(), w, billing.CreditPayment{
							Key: "pack_b", ID: "pi_pack_b", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
						}); err != nil {
							return err
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				tx1Locked := make(chan struct{})
				tx2ReadPurchase := make(chan struct{})
				var closeLocked, closeRead sync.Once
				t.Cleanup(func() {
					closeLocked.Do(func() { close(tx1Locked) })
					closeRead.Do(func() { close(tx2ReadPurchase) })
				})

				errs := make(chan error, 2)
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					errs <- svc.write(t.Context(), func(w tenantstore.Writer) error {
						wrapped := &refundBarrierWriter{
							Writer: w,
							onPost: func(ctx context.Context) {
								closeLocked.Do(func() { close(tx1Locked) })
								select {
								case <-tx2ReadPurchase:
								case <-ctx.Done():
								}
							},
						}
						return svc.ApplyPayment(t.Context(), wrapped, billing.CreditPayment{
							Key: "pack_a", ID: "pi_pack_a", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
							Refunds: []billing.CreditRefund{tc.tx1Refund},
						})
					})
				}()
				go func() {
					defer wg.Done()
					select {
					case <-tx1Locked:
					case <-t.Context().Done():
						errs <- t.Context().Err()
						return
					}
					errs <- svc.write(t.Context(), func(w tenantstore.Writer) error {
						wrapped := &refundBarrierWriter{
							Writer: w,
							onPurchase: func() {
								closeRead.Do(func() { close(tx2ReadPurchase) })
							},
						}
						return svc.ApplyPayment(t.Context(), wrapped, billing.CreditPayment{
							Key: "pack_a", ID: "pi_pack_a", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
							Refunds: []billing.CreditRefund{tc.tx2Refund},
						})
					})
				}()
				wg.Wait()
				close(errs)
				for err := range errs {
					if err != nil {
						t.Fatalf("concurrent ApplyPayment failed: %v", err)
					}
				}

				if err := repository.ReadTenant(t.Context(), svc.deps.Organization, corestore.Serving, func(r tenantstore.Reader) error {
					account, err := r.BillingCreditAccount(t.Context(), billing.ModeTest)
					if err != nil {
						return err
					}
					if account.BalanceMicros != tc.wantBalance {
						t.Fatalf("balance=%d want=%d", account.BalanceMicros, tc.wantBalance)
					}
					purchase, err := r.BillingCreditPurchase(t.Context(), "pack_a")
					if err != nil {
						return err
					}
					if purchase.ReversedMicros != tc.wantReversed {
						t.Fatalf("reversed_micros=%d want=%d", purchase.ReversedMicros, tc.wantReversed)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				if tc.followupRefund != nil {
					if err := svc.write(t.Context(), func(w tenantstore.Writer) error {
						return svc.ApplyPayment(t.Context(), w, billing.CreditPayment{
							Key: "pack_a", ID: "pi_pack_a", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
							Refunds: []billing.CreditRefund{tc.tx1Refund, *tc.followupRefund},
						})
					}); err != nil {
						t.Fatal(err)
					}
					if err := repository.ReadTenant(t.Context(), svc.deps.Organization, corestore.Serving, func(r tenantstore.Reader) error {
						account, err := r.BillingCreditAccount(t.Context(), billing.ModeTest)
						if err != nil {
							return err
						}
						if account.BalanceMicros != tc.wantAfterFollow {
							t.Fatalf("balance after followup=%d want=%d", account.BalanceMicros, tc.wantAfterFollow)
						}
						purchase, err := r.BillingCreditPurchase(t.Context(), "pack_a")
						if err != nil {
							return err
						}
						if purchase.ReversedMicros != tc.wantReversedPost {
							t.Fatalf("reversed_micros after followup=%d want=%d", purchase.ReversedMicros, tc.wantReversedPost)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
	})

	t.Run("unposted credit reversal does not increment purchase reversed_micros", func(t *testing.T) {
		svc, _ := fundingTenantFixture(t, repository)
		if err := svc.write(t.Context(), func(w tenantstore.Writer) error {
			if err := w.CreateBillingCreditPurchase(t.Context(), billingstore.CreditPurchase{
				OrganizationID: svc.deps.Organization, Key: "pack_unposted", Mode: billing.ModeTest,
				PriceID: "price_credit", USDCents: 500, State: "pending", CreatedAt: svc.deps.Now().UTC(),
			}); err != nil {
				return err
			}
			return svc.ApplyPayment(t.Context(), w, billing.CreditPayment{
				Key: "pack_unposted", ID: "pi_unposted", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
			})
		}); err != nil {
			t.Fatal(err)
		}

		var wrapped *duplicatePostWriter
		if err := svc.write(t.Context(), func(w tenantstore.Writer) error {
			wrapped = &duplicatePostWriter{Writer: w}
			return svc.ApplyPayment(t.Context(), wrapped, billing.CreditPayment{
				Key: "pack_unposted", ID: "pi_unposted", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
				Refunds: []billing.CreditRefund{{ID: "re_unposted", USDCents: 200}},
			})
		}); err != nil {
			t.Fatal(err)
		}
		if wrapped.reversedCalls != 0 {
			t.Fatalf("AddBillingCreditPurchaseReversed called %d times, want 0 when PostBillingCredit returns posted=false", wrapped.reversedCalls)
		}
	})

	t.Run("replay skips earlier reversed lookup", func(t *testing.T) {
		svc, _ := fundingTenantFixture(t, repository)
		if err := svc.write(t.Context(), func(w tenantstore.Writer) error {
			for i := 1; i <= 2; i++ {
				key := fmt.Sprintf("pack_replay_%d", i)
				if err := w.CreateBillingCreditPurchase(t.Context(), billingstore.CreditPurchase{
					OrganizationID: svc.deps.Organization, Key: key, Mode: billing.ModeTest,
					PriceID: "price_credit", USDCents: 500, State: "pending", CreatedAt: svc.deps.Now().UTC(),
				}); err != nil {
					return err
				}
				if err := svc.ApplyPayment(t.Context(), w, billing.CreditPayment{
					Key: key, ID: fmt.Sprintf("pi_replay_%d", i), PriceID: "price_credit", USDCents: 500, Status: "succeeded",
				}); err != nil {
					return err
				}
			}
			return svc.ApplyPayment(t.Context(), w, billing.CreditPayment{
				Key: "pack_replay_2", ID: "pi_replay_2", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
				Refunds: []billing.CreditRefund{{ID: "re_replay_2", USDCents: 200}},
			})
		}); err != nil {
			t.Fatal(err)
		}

		var wrapped *countingEarlierReversedWriter
		if err := svc.write(t.Context(), func(w tenantstore.Writer) error {
			wrapped = &countingEarlierReversedWriter{Writer: w}
			return svc.ApplyPayment(t.Context(), wrapped, billing.CreditPayment{
				Key: "pack_replay_2", ID: "pi_replay_2", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
				Refunds: []billing.CreditRefund{{ID: "re_replay_2", USDCents: 200}},
			})
		}); err != nil {
			t.Fatal(err)
		}
		if wrapped.earlierCalls != 0 {
			t.Fatalf("BillingCreditEarlierReversedMicros called %d times on duplicate replay, want 0", wrapped.earlierCalls)
		}
	})

	t.Run("bounded reversal tree across multiple non-contiguous packs", func(t *testing.T) {
		orgA, _ := fundingTenantFixture(t, repository)
		orgB, _ := fundingTenantFixture(t, repository)
		seedPaid := func(svc *Service, idx int) {
			t.Helper()
			key := fmt.Sprintf("pack_tree_%d", idx)
			if err := svc.write(t.Context(), func(w tenantstore.Writer) error {
				if err := w.CreateBillingCreditPurchase(t.Context(), billingstore.CreditPurchase{
					OrganizationID: svc.deps.Organization, Key: key, Mode: billing.ModeTest,
					PriceID: "price_credit", USDCents: 500, State: "pending", CreatedAt: svc.deps.Now().UTC(),
				}); err != nil {
					return err
				}
				return svc.ApplyPayment(t.Context(), w, billing.CreditPayment{
					Key: key, ID: fmt.Sprintf("pi_tree_%d", idx), PriceID: "price_credit", USDCents: 500, Status: "succeeded",
				})
			}); err != nil {
				t.Fatal(err)
			}
		}
		for i := 1; i <= 8; i++ {
			seedPaid(orgA, i)
		}
		for i := 1; i <= 2; i++ {
			seedPaid(orgB, i)
		}
		applyRefund := func(svc *Service, idx int, refundID string, cents int64) {
			t.Helper()
			if err := svc.write(t.Context(), func(w tenantstore.Writer) error {
				return svc.ApplyPayment(t.Context(), w, billing.CreditPayment{
					Key: fmt.Sprintf("pack_tree_%d", idx), ID: fmt.Sprintf("pi_tree_%d", idx), PriceID: "price_credit", USDCents: 500, Status: "succeeded",
					Refunds: []billing.CreditRefund{{ID: refundID, USDCents: cents}},
				})
			}); err != nil {
				t.Fatal(err)
			}
		}
		applyRefund(orgA, 1, "re_tree_1", 200)
		applyRefund(orgA, 3, "re_tree_3", 500)
		applyRefund(orgA, 4, "re_tree_4", 100)
		applyRefund(orgA, 7, "re_tree_7", 500)
		if err := orgA.write(t.Context(), func(w tenantstore.Writer) error {
			_, err := w.PostBillingCredit(t.Context(), billingstore.CreditTransaction{
				OrganizationID: orgA.deps.Organization, Mode: billing.ModeTest,
				Source: "usage:tree_spend", AmountMicros: -19000000, Kind: "usage", RecordedAt: orgA.deps.Now().UTC(),
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		seedPaid(orgA, 9)
		applyRefund(orgA, 6, "re_tree_6", 500)

		if err := repository.ReadTenant(t.Context(), orgA.deps.Organization, corestore.Serving, func(r tenantstore.Reader) error {
			account, err := r.BillingCreditAccount(t.Context(), billing.ModeTest)
			if err != nil {
				return err
			}
			if account.BalanceMicros != 10000000 || account.PurchaseSeq != 9 {
				t.Fatalf("orgA account=%+v want balance=10000000 purchase_seq=9", account)
			}
			purchase6, err := r.BillingCreditPurchase(t.Context(), "pack_tree_6")
			if err != nil {
				return err
			}
			if purchase6.ReversedMicros != 3000000 {
				t.Fatalf("orgA pack_tree_6 reversed_micros=%d want 3000000", purchase6.ReversedMicros)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := repository.ReadTenant(t.Context(), orgB.deps.Organization, corestore.Serving, func(r tenantstore.Reader) error {
			account, err := r.BillingCreditAccount(t.Context(), billing.ModeTest)
			if err != nil {
				return err
			}
			if account.BalanceMicros != 10000000 || account.PurchaseSeq != 2 {
				t.Fatalf("orgB account=%+v want balance=10000000 purchase_seq=2", account)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

type countingEarlierReversedWriter struct {
	billingstore.Writer
	earlierCalls int
}

func (w *countingEarlierReversedWriter) BillingCreditEarlierReversedMicros(ctx context.Context, mode string, purchaseSeq int64) (int64, error) {
	w.earlierCalls++
	return w.Writer.BillingCreditEarlierReversedMicros(ctx, mode, purchaseSeq)
}

type creditProvider struct {
	payment      billing.CreditPayment
	chargeError  error
	duringCharge func(context.Context, billing.CreditRequest) error
}

func (p *creditProvider) SavedCreditPaymentMethod(context.Context, billing.Binding) (string, error) {
	return "pm_credit", nil
}
func (p *creditProvider) CreditCheckout(context.Context, billing.CreditRequest) (billing.Session, error) {
	return billing.Session{}, errors.New("unexpected checkout")
}
func (p *creditProvider) CreditCharge(ctx context.Context, r billing.CreditRequest, _ string) (billing.CreditPayment, error) {
	if p.duringCharge != nil {
		if err := p.duringCharge(ctx, r); err != nil {
			return billing.CreditPayment{}, err
		}
	}
	return billing.CreditPayment{}, p.chargeError
}
func (p *creditProvider) CreditEvent(context.Context, billing.Binding, string) (billing.CreditPayment, error) {
	return p.payment, nil
}

func fundingTenantFixture(t *testing.T, repository tenantstore.Repository) (*Service, *creditProvider) {
	t.Helper()
	organization := hubtest.Organization(t, repository, hubtest.OrganizationOptions{}).OrganizationID
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		return w.CreateBillingCreditAccount(t.Context(), billingstore.CreditAccount{OrganizationID: organization, Mode: billing.ModeTest, BalanceMicros: 0})
	}); err != nil {
		t.Fatal(err)
	}
	return configureFundingService(t, fixtureService(t, repository, organization, hubtest.NewDetails()))
}

func fundingFixture(t *testing.T, repository tenantstore.Repository) (*Service, *creditProvider) {
	t.Helper()
	return configureFundingService(t, creditFixture(t, repository, 0))
}

func configureFundingService(t *testing.T, d *Service) (*Service, *creditProvider) {
	t.Helper()
	now := time.Date(2026, 11, 3, 12, 0, 0, 123456000, time.UTC)
	d.deps.Now = func() time.Time { return now }
	d.deps.PaymentNow = d.deps.Now
	p := &creditProvider{}
	d.deps.Funding = &Funding{Provider: p, CreditPacks: []Pack{{PriceID: "price_credit", Label: "AI credit pack", USDCents: 500}}}
	d.deps.NewID = func() string { return hubapi.NewID("purchase") }
	d.deps.Unbound = errors.New("unbound")
	d.deps.Binding = func(context.Context) (billing.Binding, error) {
		return billing.Binding{OrganizationID: string(d.deps.Organization), AccountID: "acct_example", CustomerID: "cus_example"}, nil
	}
	if err := d.write(t.Context(), func(w tenantstore.Writer) error {
		account, err := w.BillingCreditAccount(t.Context(), billing.ModeTest)
		if err != nil {
			return err
		}
		account.AutoEnabled = true
		account.ThresholdCents = 100
		account.PriceID = "price_credit"
		account.PaymentMethod = "pm_credit"
		if err := w.SetBillingCreditFunding(t.Context(), account); err != nil {
			return err
		}
		return w.CreateCreditPack(t.Context(), billingstore.CreditPack{OrganizationID: d.deps.Organization, Mode: billing.ModeTest, PriceID: "price_credit", USDCents: 500})
	}); err != nil {
		t.Fatal(err)
	}
	return d, p
}
