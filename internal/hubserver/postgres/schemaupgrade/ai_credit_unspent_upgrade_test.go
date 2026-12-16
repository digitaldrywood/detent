package schemaupgrade_test

import (
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/billing"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/credits"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestAICreditPackUnspentUpgradeBackfillPreservesReplenishedBalances(t *testing.T) {
	t.Parallel()
	db, fixture := pgstoretest.MigrationDatabaseAtVersion(t, 20261215142401)
	pgstoretest.SeedCore(t, db)
	now := time.Date(2026, 12, 15, 20, 0, 0, 0, time.UTC)

	seedPreMigration := func(org string, balanceMicros int64, purchases []struct {
		key       string
		paymentID string
		usdCents  int64
	}, txs []struct {
		source   string
		amount   int64
		included int64
		kind     string
	}) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), `INSERT INTO ai_credit_accounts(organization_id,mode,balance_micros) VALUES($1,'test',$2)`, org, balanceMicros); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), `INSERT INTO ai_credit_packs(organization_id,price_id,mode,usd_cents) VALUES($1,'price_credit','test',500)`, org); err != nil {
			t.Fatal(err)
		}
		for _, p := range purchases {
			if _, err := db.ExecContext(t.Context(), `INSERT INTO ai_credit_purchases(organization_id,purchase_key,mode,price_id,usd_cents,automatic,state,payment_id,created_at) VALUES($1,$2,'test','price_credit',$3,false,'paid',$4,$5)`, org, p.key, p.usdCents, p.paymentID, now); err != nil {
				t.Fatal(err)
			}
		}
		for i, tx := range txs {
			if _, err := db.ExecContext(t.Context(), `INSERT INTO ai_credit_transactions(organization_id,mode,source,amount_micros,included_amount_micros,kind,recorded_at) VALUES($1,'test',$2,$3,$4,$5,$6)`, org, tx.source, tx.amount, tx.included, tx.kind, now.Add(time.Duration(i)*time.Second)); err != nil {
				t.Fatal(err)
			}
		}
	}

	seedPreMigration("org_first", 5000000,
		[]struct {
			key       string
			paymentID string
			usdCents  int64
		}{
			{"pack_a", "pi_first_a", 500},
			{"pack_b", "pi_first_b", 500},
		},
		[]struct {
			source   string
			amount   int64
			included int64
			kind     string
		}{
			{"purchase:pack_a", 5000000, 0, "purchase"},
			{"usage:turn_1", -5000000, 0, "usage"},
			{"purchase:pack_b", 5000000, 0, "purchase"},
		},
	)

	seedPreMigration("org_second", 3000000,
		[]struct {
			key       string
			paymentID string
			usdCents  int64
		}{
			{"pack_a", "pi_second_a", 500},
		},
		[]struct {
			source   string
			amount   int64
			included int64
			kind     string
		}{
			{"purchase:pack_a", 5000000, 0, "purchase"},
			{"usage:turn_1", -3000000, 1000000, "usage"},
		},
	)

	store := roleConnection(t, fixture, db, postgres.MigrationRoleName)
	migrations := hubMigrationFiles(t)
	if err := postgres.Migrate(t.Context(), store, migrations); err != nil {
		t.Fatal(err)
	}

	runtime := roleConnection(t, fixture, db, postgres.RuntimeRoleName)
	repo, err := postgres.Open(t.Context(), postgres.Config{Connection: runtime, Pool: pgstoretest.SmallPool()}, migrations)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := repo.Close(); err != nil {
			t.Error(err)
		}
	})

	newService := func(org tracker.OrganizationID) *credits.Service {
		return credits.New(credits.Deps{
			Repository:   repo,
			Organization: org,
			Mode:         billing.ModeTest,
			Now:          func() time.Time { return now.Add(time.Hour) },
			PaymentNow:   func() time.Time { return now.Add(time.Hour) },
		})
	}

	svcFirst := newService("org_first")
	if err := repo.WriteTenant(t.Context(), "org_first", corestore.Serving, func(w tenantstore.Writer) error {
		return svcFirst.ApplyPayment(t.Context(), w, billing.CreditPayment{
			Key: "pack_a", ID: "pi_first_a", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
			Refunds: []billing.CreditRefund{{ID: "re_first_a", USDCents: 500}},
		})
	}); err != nil {
		t.Fatalf("org_first refund pack_a: %v", err)
	}
	if err := repo.ReadTenant(t.Context(), "org_first", corestore.Serving, func(r tenantstore.Reader) error {
		acct, err := r.BillingCreditAccount(t.Context(), billing.ModeTest)
		if err != nil {
			return err
		}
		if acct.BalanceMicros != 5000000 || acct.DebitedMicros != 5000000 || acct.ReversedMicros != 0 || acct.PurchaseSeq != 2 {
			t.Fatalf("org_first account=%+v want balance=5000000 debited=5000000 reversed=0 purchase_seq=2", acct)
		}
		purchaseA, err := r.BillingCreditPurchase(t.Context(), "pack_a")
		if err != nil {
			return err
		}
		if purchaseA.PurchaseSeq == nil || *purchaseA.PurchaseSeq != 1 || purchaseA.BalanceAfterMicros == nil || *purchaseA.BalanceAfterMicros != 5000000 || purchaseA.DebitedAtCreditMicros == nil || *purchaseA.DebitedAtCreditMicros != 0 {
			t.Fatalf("org_first pack_a watermarks=%+v", purchaseA)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	svcSecond := newService("org_second")
	if err := repo.WriteTenant(t.Context(), "org_second", corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.CreateBillingCreditPurchase(t.Context(), billingstore.CreditPurchase{
			OrganizationID: "org_second",
			Key:            "pack_b",
			Mode:           billing.ModeTest,
			PriceID:        "price_credit",
			USDCents:       500,
			State:          "pending",
			CreatedAt:      now.Add(time.Hour),
		}); err != nil {
			return err
		}
		if err := svcSecond.ApplyPayment(t.Context(), w, billing.CreditPayment{
			Key: "pack_b", ID: "pi_second_b", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
		}); err != nil {
			return err
		}
		return svcSecond.ApplyPayment(t.Context(), w, billing.CreditPayment{
			Key: "pack_a", ID: "pi_second_a", PriceID: "price_credit", USDCents: 500, Status: "succeeded",
			Refunds: []billing.CreditRefund{{ID: "re_second_a", USDCents: 500}},
		})
	}); err != nil {
		t.Fatalf("org_second replenish and refund pack_a: %v", err)
	}
	if err := repo.ReadTenant(t.Context(), "org_second", corestore.Serving, func(r tenantstore.Reader) error {
		acct, err := r.BillingCreditAccount(t.Context(), billing.ModeTest)
		if err != nil {
			return err
		}
		if acct.BalanceMicros != 5000000 || acct.DebitedMicros != 2000000 || acct.ReversedMicros != 3000000 || acct.PurchaseSeq != 2 {
			t.Fatalf("org_second account=%+v want balance=5000000 debited=2000000 reversed=3000000 purchase_seq=2", acct)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
