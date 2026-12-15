package hubserver

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/billing"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
)

type hostedBillingWorker struct {
	service *Service
	mu      sync.Mutex
	cancel  context.CancelFunc
	done    chan struct{}
}

func (s *Service) initHostedBilling() {
	if s.config.Hosted == nil || s.hostedBillingConfig() == nil {
		return
	}
	done := make(chan struct{})
	close(done)
	s.billing = &hostedBillingWorker{service: s, cancel: func() {}, done: done}
}

func (s *Service) startHostedBilling() {
	if s.config.Hosted == nil || s.hostedBillingConfig() == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.billing = &hostedBillingWorker{service: s, cancel: cancel, done: make(chan struct{})}
	go s.billing.run(ctx)
}

func (s *Service) stopHostedBilling() {
	if s.billing != nil {
		s.billing.cancel()
		<-s.billing.done
	}
}

func (w *hostedBillingWorker) run(ctx context.Context) {
	defer close(w.done)
	cfg := w.service.hostedBillingConfig()
	if cfg == nil {
		return
	}
	ticker := time.NewTicker(time.Duration(cfg.ReconcileSeconds) * time.Second)
	defer ticker.Stop()
	for {
		w.mu.Lock()
		tickCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		err := w.reconcile(tickCtx)
		cancel()
		w.mu.Unlock()
		if err != nil && ctx.Err() == nil {
			w.service.config.Logger.WarnContext(ctx, "hosted billing reconciliation unavailable; retaining bounded local access", billingErrorAttrs(err)...)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *hostedBillingWorker) reconcile(ctx context.Context) error {
	s := w.service
	if err := hubapi.FromFeatureError(s.database.plansService().RefreshRuntime(ctx)); err != nil {
		return err
	}
	var through int64
	var unprocessedEventIDs []string
	type pendingEvent struct{ id, kind string }
	var events []pendingEvent

	if err := hubapi.FromFeatureError(s.database.plansService().ReadBillingTenant(ctx, func(reader tenantstore.Reader) error {
		unprocessed, err := reader.UnprocessedBillingEvents(ctx, corestore.MaxPageSize)
		if err != nil {
			return err
		}
		for _, row := range unprocessed {
			through = row.Sequence
			unprocessedEventIDs = append(unprocessedEventIDs, row.ID)
		}
		pending, err := reader.PendingBillingEvents(ctx, corestore.MaxPageSize)
		if err != nil {
			return err
		}
		for _, row := range pending {
			if row.Sequence > through {
				through = row.Sequence
			}
			events = append(events, pendingEvent{id: row.ID, kind: row.Type})
		}
		return nil
	})); err != nil {
		return err
	}

	var creditErr error
	for _, event := range events {
		if err := w.creditEvent(ctx, event.id, event.kind); err != nil {
			creditErr = errors.Join(creditErr, err)
			continue
		}
		{
			if err := hubapi.FromFeatureError(s.database.plansService().WriteBillingTenant(ctx, func(writer tenantstore.Writer) error { return writer.SetBillingEventCreditProcessed(ctx, event.id) })); err != nil {
				return err
			}
		}
	}
	creditErr = errors.Join(creditErr, w.autoFund(ctx))
	return errors.Join(creditErr, w.reconcileSubscription(ctx, through, unprocessedEventIDs))
}

func (w *hostedBillingWorker) reconcileScheduled(ctx context.Context, limit int) (hubmaintenance.Outcome, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.service
	cfg := s.hostedBillingConfig()
	if cfg == nil {
		return hubmaintenance.Outcome{}, nil
	}
	if limit <= 0 || limit > corestore.MaxPageSize {
		limit = corestore.MaxPageSize
	}
	if err := hubapi.FromFeatureError(s.database.plansService().RefreshRuntime(ctx)); err != nil {
		return hubmaintenance.Outcome{}, err
	}
	cfg = s.hostedBillingConfig()
	if cfg == nil {
		return hubmaintenance.Outcome{}, nil
	}
	type unprocessedEvent struct {
		id       string
		sequence int64
	}
	type pendingEvent struct {
		id, kind string
		sequence int64
	}
	var unprocessedEvents []unprocessedEvent
	var events []pendingEvent
	var reconciledAt *time.Time

	if err := hubapi.FromFeatureError(s.database.plansService().ReadBillingTenant(ctx, func(reader tenantstore.Reader) error {
		unprocessed, err := reader.UnprocessedBillingEvents(ctx, limit)
		if err != nil {
			return err
		}
		for _, row := range unprocessed {
			unprocessedEvents = append(unprocessedEvents, unprocessedEvent{id: row.ID, sequence: row.Sequence})
		}
		pending, err := reader.PendingBillingEvents(ctx, limit)
		if err != nil {
			return err
		}
		for _, row := range pending {
			events = append(events, pendingEvent{id: row.ID, kind: row.Type, sequence: row.Sequence})
		}
		account, err := reader.BillingAccount(ctx)
		if err != nil && !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		if err == nil {
			reconciledAt = account.ReconciledAt
		}
		return nil
	})); err != nil {
		return hubmaintenance.Outcome{}, err
	}

	var through int64
	items := 0
	var creditErr error
	for _, event := range events {
		if items >= limit {
			break
		}
		if err := w.creditEvent(ctx, event.id, event.kind); err != nil {
			creditErr = errors.Join(creditErr, err)
			continue
		}
		if err := hubapi.FromFeatureError(s.database.plansService().WriteBillingTenant(ctx, func(writer tenantstore.Writer) error { return writer.SetBillingEventCreditProcessed(ctx, event.id) })); err != nil {
			return hubmaintenance.Outcome{Progress: items > 0, Items: items}, errors.Join(creditErr, err)
		}
		if event.sequence > through {
			through = event.sequence
		}
		items++
	}
	now := s.config.Clock().UTC()
	remaining := limit - items
	reconcileDue := len(unprocessedEvents) > 0 || reconciledAt == nil || now.Sub(*reconciledAt) >= time.Duration(cfg.ReconcileSeconds)*time.Second
	if reconcileDue || items > 0 {
		creditErr = errors.Join(creditErr, w.autoFund(ctx))
	}
	var subErr error
	if reconcileDue && remaining > 0 {
		batch := unprocessedEvents
		if len(batch) > remaining {
			batch = batch[:remaining]
		}
		selectedIDs := make([]string, 0, len(batch))
		for _, event := range batch {
			if event.sequence > through {
				through = event.sequence
			}
			selectedIDs = append(selectedIDs, event.id)
		}
		reconciled, err := w.reconcileSubscriptionState(ctx, through, selectedIDs)
		subErr = err
		if reconciled {
			items += max(1, len(selectedIDs))
		}
	}
	return hubmaintenance.Outcome{Progress: items > 0, Items: items}, errors.Join(creditErr, subErr)
}

func (w *hostedBillingWorker) reconcileSubscription(ctx context.Context, through int64, unprocessedEventIDs []string) error {
	_, err := w.reconcileSubscriptionState(ctx, through, unprocessedEventIDs)
	return err
}

func (w *hostedBillingWorker) reconcileSubscriptionState(ctx context.Context, through int64, unprocessedEventIDs []string) (bool, error) {
	s := w.service
	previous, err := hubapi.FeatureResult(s.database.plansService().ReadBilling(ctx))
	if err != nil {
		return false, err
	}
	cfg := s.hostedBillingConfig()
	if cfg == nil {
		return false, nil
	}
	binding, err := hubapi.FeatureResult(s.database.plansService().BillingBinding(ctx, cfg))
	if errors.Is(err, hostedplans.ErrBillingUnbound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	providerCtx, cancel := context.WithTimeout(ctx, billing.ProviderCallTimeout)
	snapshot, err := cfg.Provider.Reconcile(providerCtx, binding)
	cancel()
	if err != nil {
		return false, err
	}
	now := s.config.Clock().UTC()
	if err := hubapi.FromFeatureError(s.database.plansService().CommitBilling(ctx, hostedplans.ResolveBilling(cfg, previous, snapshot, now), through, unprocessedEventIDs, now)); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Service) hostedStripeWebhook(c echo.Context) error {
	cfg := s.hostedBillingConfig()
	if cfg == nil {
		return c.NoContent(http.StatusNotFound)
	}
	body, err := io.ReadAll(http.MaxBytesReader(c.Response(), c.Request().Body, 1024*1024))
	if err != nil {
		return s.hostedJSONError(c, http.StatusBadRequest, "Billing webhook body could not be read within the size limit")
	}
	event, err := billing.VerifyModeEvent(body, c.Request().Header.Get("Stripe-Signature"), cfg.WebhookSecret, s.config.Clock(), cfg.CreditMode() == billing.ModeLive)
	if err != nil {
		return s.hostedJSONError(c, http.StatusBadRequest, "Billing webhook signature, timestamp or mode is invalid")
	}
	if !event.Relevant() {
		return c.NoContent(http.StatusOK)
	}

	err = hubapi.FromFeatureError(s.database.plansService().WriteBillingTenant(c.Request().Context(), func(writer tenantstore.Writer) error {
		_, err := writer.CreateBillingEvent(c.Request().Context(), billingstore.Event{OrganizationID: s.database.hostedOrganization, ID: event.ID, Type: event.Type, ReceivedAt: s.config.Clock().UTC()})
		return err
	}))
	if err != nil {
		return c.NoContent(http.StatusServiceUnavailable)
	}
	return c.NoContent(http.StatusOK)
}
