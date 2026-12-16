package credits

import (
	"context"
	"errors"

	"github.com/digitaldrywood/detent/internal/billing"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
)

func (s *Service) ApplyPayment(ctx context.Context, writer billingstore.Writer, payment billing.CreditPayment) error {
	if payment.Key == "" {
		return nil
	}
	purchase, err := writer.BillingCreditPurchase(ctx, payment.Key)
	if errors.Is(err, corestore.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if purchase.OrganizationID != s.deps.Organization || purchase.Mode != s.deps.Mode || purchase.PriceID != payment.PriceID || purchase.USDCents != payment.USDCents {
		return errors.New("AI credit purchase mismatch")
	}
	account, err := writer.BillingCreditAccount(ctx, purchase.Mode)
	if err != nil {
		return err
	}
	purchase, err = writer.BillingCreditPurchase(ctx, payment.Key)
	if err != nil {
		return err
	}
	if purchase.OrganizationID != s.deps.Organization || purchase.Mode != s.deps.Mode || purchase.PriceID != payment.PriceID || purchase.USDCents != payment.USDCents {
		return errors.New("AI credit purchase mismatch")
	}
	if purchase.State == "paid" && purchase.PaymentID != "" && payment.ID != "" && purchase.PaymentID != payment.ID {
		return errors.New("AI credit purchase mismatch")
	}
	kind := "purchase"
	if purchase.Automatic {
		kind = "auto_fund"
	}
	if purchase.State != "paid" {
		if purchase.State == "failed" && payment.Status != "succeeded" {
			return nil
		}
		if payment.Status == "succeeded" {
			if _, err := writer.PostBillingCredit(ctx, billingstore.CreditTransaction{OrganizationID: s.deps.Organization, Mode: purchase.Mode, Source: "purchase:" + purchase.Key, AmountMicros: purchase.USDCents * 10000, Kind: kind, RecordedAt: s.deps.PaymentNow().UTC()}); err != nil {
				return err
			}
			creditTx, err := writer.BillingCreditTransactionBySource(ctx, purchase.Mode, "purchase:"+purchase.Key)
			if err != nil {
				return err
			}
			account, err = writer.BillingCreditAccount(ctx, purchase.Mode)
			if err != nil {
				return err
			}
			if err := writer.MarkBillingCreditPurchasePaid(ctx, purchase.Key, payment.ID, creditTx.ID, account.BalanceMicros, account.DebitedMicros, account.ReversedMicros); err != nil {
				return err
			}
			if payment.PaymentMethod != "" {
				account.PaymentMethod = payment.PaymentMethod
				if err := writer.SetBillingCreditFunding(ctx, account); err != nil {
					return err
				}
			}
			purchase.State = "paid"
			purchase.PaymentID = payment.ID
			creditTxID := creditTx.ID
			balanceAfter := account.BalanceMicros
			debitedAtCredit := account.DebitedMicros
			reversedAtCredit := account.ReversedMicros
			purchase.CreditTransactionID = &creditTxID
			purchase.BalanceAfterMicros = &balanceAfter
			purchase.DebitedAtCreditMicros = &debitedAtCredit
			purchase.ReversedAtCreditMicros = &reversedAtCredit
		} else if purchase.Automatic && (payment.Status == "requires_payment_method" || payment.Status == "requires_action" || payment.Status == "canceled") {
			transitioned, err := writer.MarkBillingCreditPurchaseFailed(ctx, purchase.Key)
			if err != nil {
				return err
			}
			if !transitioned {
				return nil
			}
			account.AutoEnabled, account.Failure = false, billing.ErrPaymentFailed.Error()
			return writer.SetBillingCreditFunding(ctx, account)
		}
	}
	if purchase.State != "paid" || len(payment.Refunds) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(payment.Refunds))
	var totalRefunded int64
	for _, refund := range payment.Refunds {
		if refund.ID == "" || refund.USDCents <= 0 {
			return errors.New("AI credit refund mismatch")
		}
		if _, duplicate := seen[refund.ID]; duplicate {
			return errors.New("AI credit refund mismatch")
		}
		seen[refund.ID] = struct{}{}
		if totalRefunded > purchase.USDCents-refund.USDCents {
			return errors.New("AI credit refund mismatch")
		}
		totalRefunded += refund.USDCents
	}
	balance := account.BalanceMicros
	purchaseMicros := purchase.USDCents * 10000
	var packUnspent int64
	if purchase.CreditTransactionID != nil &&
		purchase.BalanceAfterMicros != nil &&
		purchase.DebitedAtCreditMicros != nil &&
		purchase.ReversedAtCreditMicros != nil &&
		*purchase.BalanceAfterMicros > 0 {
		earlierReversed, err := writer.BillingCreditEarlierReversedMicros(ctx, purchase.Mode, *purchase.CreditTransactionID)
		if err != nil {
			return err
		}
		spentSincePurchase := max(int64(0), account.DebitedMicros-*purchase.DebitedAtCreditMicros)
		earlierReversedSincePurchase := max(int64(0), earlierReversed-*purchase.ReversedAtCreditMicros)
		remainingUpToPurchase := max(int64(0), *purchase.BalanceAfterMicros-spentSincePurchase)
		remainingUpToPurchase = max(int64(0), remainingUpToPurchase-earlierReversedSincePurchase)
		remainingUpToPurchase = max(int64(0), remainingUpToPurchase-purchase.ReversedMicros)
		initialUnspent := min(purchaseMicros, *purchase.BalanceAfterMicros)
		packUnspent = min(max(int64(0), initialUnspent-purchase.ReversedMicros), remainingUpToPurchase)
	}
	for _, refund := range payment.Refunds {
		source := "refund:" + purchase.Key + ":" + refund.ID
		refundMicros := refund.USDCents * 10000
		previous, err := writer.BillingCreditTransactionBySource(ctx, purchase.Mode, source)
		if err == nil {
			if previous.Kind != kind || previous.AmountMicros > 0 || previous.AmountMicros < -refundMicros || previous.IncludedAmountMicros != 0 || previous.Actor != "" || previous.ReasonReference != (billingstore.AuditReference{}) {
				return errors.New("AI credit refund mismatch")
			}
			continue
		}
		if !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		reversal := min(refundMicros, min(packUnspent, max(int64(0), balance)))
		posted, err := writer.PostBillingCredit(ctx, billingstore.CreditTransaction{
			OrganizationID: s.deps.Organization,
			Mode:           purchase.Mode,
			Source:         source,
			AmountMicros:   -reversal,
			Kind:           kind,
			RecordedAt:     s.deps.PaymentNow().UTC(),
		})
		if err != nil {
			return err
		}
		if posted && reversal > 0 {
			if err := writer.AddBillingCreditPurchaseReversed(ctx, purchase.Key, reversal); err != nil {
				return err
			}
			purchase.ReversedMicros += reversal
			packUnspent -= reversal
			balance -= reversal
		}
	}
	return nil
}
