package hubserver

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/billing"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestBillingCommandReadDeadlines(t *testing.T) {
	for _, tc := range []struct {
		name        string
		portal      bool
		delayedRead int
	}{
		{name: "checkout binding", delayedRead: 1},
		{name: "checkout reconciliation", delayedRead: 2},
		{name: "checkout subscription state", delayedRead: 4},
		{name: "portal binding", portal: true, delayedRead: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const callerBudget = 90 * time.Second
				started := time.Now()
				ctx, cancel := context.WithTimeout(t.Context(), callerBudget)
				defer cancel()
				repo := &billingDeadlineRepository{t: t, reader: billingDeadlineReader{
					delayedRead: tc.delayedRead,
					account: billingstore.Account{
						Mode: billing.ModeTest, Status: "active",
						Binding:  billing.Binding{AccountID: "acct_example", CustomerID: "cus_example", OrganizationID: "org_example"},
						Snapshot: billing.Snapshot{SubscriptionID: "sub_example", Status: "active"},
					},
				}, deadline: started.Add(callerBudget)}
				s := &Service{
					config: Config{Clock: time.Now, AccessRepository: repo, Hosted: &hostedplans.HostedConfig{OrganizationID: "org_example", Billing: &hostedplans.HostedBillingConfig{
						AccountID: "acct_example", PortalConfigurationID: "bpc_example",
						Provider: billingDeadlineProvider{t: t, callerDeadline: repo.deadline},
						Prices:   []hostedplans.HostedBillingPrice{{PriceID: "price_example"}},
					}}},
					database: &database{hostedOrganization: "org_example", billingRepository: repo, billingAuditStore: billingDeadlineDetails{}},
				}
				s.billing = &hostedBillingWorker{service: s}
				authorize := func(context.Context) (hubapi.APICredential, error) {
					return hubapi.APICredential{HostedRole: "owner", Hosted: &auth.HostedIdentity{Subject: "owner", OrganizationID: "org_example"}}, nil
				}
				if tc.portal {
					result, err := s.portalBilling(ctx, authorize, "")
					if err != nil || result.ID != "bps_example" {
						t.Errorf("portal result = %v, error = %v", result, err)
					}
				} else {
					_, err := s.checkoutBilling(ctx, authorize, "price_example", "")
					var failure *hubapi.NativeError
					if !errors.As(err, &failure) || failure.Status != http.StatusConflict {
						t.Errorf("checkout error = %v, want subscription conflict", err)
					}
				}
				if !repo.reader.completed || time.Since(started) != 50*time.Second {
					t.Fatalf("delayed account read completed = %t after %s, want 50s", repo.reader.completed, time.Since(started))
				}
			})
		})
	}
}

type billingDeadlineRepository struct {
	tenantstore.Repository
	t        *testing.T
	reader   billingDeadlineReader
	deadline time.Time
}

func (r *billingDeadlineRepository) ReadTenant(ctx context.Context, _ tracker.OrganizationID, _ corestore.Workload, read func(tenantstore.Reader) error) error {
	r.t.Helper()
	if deadline, ok := ctx.Deadline(); !ok || !deadline.Equal(r.deadline) {
		r.t.Errorf("billing read deadline = %v, want %v", deadline, r.deadline)
	}
	return read(&r.reader)
}

func (r *billingDeadlineRepository) WriteTenant(context.Context, tracker.OrganizationID, corestore.Workload, func(tenantstore.Writer) error) error {
	return nil
}

type billingDeadlineReader struct {
	tenantstore.Reader
	account     billingstore.Account
	delayedRead int
	reads       int
	completed   bool
}

func (r *billingDeadlineReader) AccessTenant(context.Context) (accessstore.Tenant, error) {
	return accessstore.Tenant{OrganizationID: "org_example", ProviderID: "org_example"}, nil
}

func (r *billingDeadlineReader) BillingAccount(ctx context.Context) (billingstore.Account, error) {
	r.reads++
	if r.reads == r.delayedRead {
		timer := time.NewTimer(50 * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return billingstore.Account{}, ctx.Err()
		case <-timer.C:
			r.completed = true
		}
	}
	return r.account, nil
}

func (r *billingDeadlineReader) CurrentRuntime(context.Context) (billingstore.RuntimeRevision, error) {
	return billingstore.RuntimeRevision{}, corestore.ErrNotFound
}

func (r *billingDeadlineReader) UnprocessedBillingEvents(context.Context, int) ([]billingstore.Event, error) {
	return nil, nil
}

func (r *billingDeadlineReader) PendingBillingEvents(context.Context, int) ([]billingstore.Event, error) {
	return nil, nil
}

type billingDeadlineDetails struct{ attachment.DetailStore }

func (billingDeadlineDetails) StoreDetail(context.Context, string, []byte) (attachment.ArchiveReference, error) {
	return attachment.ArchiveReference{}, nil
}

type billingDeadlineProvider struct {
	billing.Provider
	t              *testing.T
	callerDeadline time.Time
}

func (p billingDeadlineProvider) Reconcile(ctx context.Context, _ billing.Binding) (billing.Snapshot, error) {
	p.checkDeadline(ctx)
	return billing.Snapshot{SubscriptionID: "sub_example", Status: "active"}, nil
}

func (p billingDeadlineProvider) Portal(ctx context.Context, _ billing.Binding, _, _ string) (billing.Session, error) {
	p.checkDeadline(ctx)
	return billing.Session{ID: "bps_example"}, nil
}

func (p billingDeadlineProvider) checkDeadline(ctx context.Context) {
	p.t.Helper()
	want := time.Now().Add(45 * time.Second)
	if p.callerDeadline.Before(want) {
		want = p.callerDeadline
	}
	if deadline, ok := ctx.Deadline(); !ok || !deadline.Equal(want) {
		p.t.Errorf("provider deadline = %v, want %v", deadline, want)
	}
}
