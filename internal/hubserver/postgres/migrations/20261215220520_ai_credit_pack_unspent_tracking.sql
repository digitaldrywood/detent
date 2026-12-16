-- +goose Up
ALTER TABLE ai_credit_accounts
    ADD COLUMN debited_micros bigint NOT NULL DEFAULT 0 CHECK (debited_micros >= 0),
    ADD COLUMN reversed_micros bigint NOT NULL DEFAULT 0 CHECK (reversed_micros >= 0);

ALTER TABLE ai_credit_purchases
    ADD COLUMN credit_transaction_id bigint,
    ADD COLUMN balance_after_micros bigint,
    ADD COLUMN debited_at_credit_micros bigint CHECK (debited_at_credit_micros IS NULL OR debited_at_credit_micros >= 0),
    ADD COLUMN reversed_at_credit_micros bigint CHECK (reversed_at_credit_micros IS NULL OR reversed_at_credit_micros >= 0),
    ADD COLUMN reversed_micros bigint NOT NULL DEFAULT 0 CHECK (reversed_micros >= 0),
    ADD CONSTRAINT ai_credit_purchases_credit_watermark_tuple CHECK (
        (credit_transaction_id IS NULL) = (balance_after_micros IS NULL)
        AND (balance_after_micros IS NULL) = (debited_at_credit_micros IS NULL)
        AND (debited_at_credit_micros IS NULL) = (reversed_at_credit_micros IS NULL)
    );

CREATE INDEX ai_credit_purchases_reversed_order
    ON ai_credit_purchases (organization_id, mode, credit_transaction_id)
    WHERE reversed_micros > 0 AND credit_transaction_id IS NOT NULL;

DROP POLICY IF EXISTS ai_credit_unspent_backfill_orgs ON organizations;
CREATE POLICY ai_credit_unspent_backfill_orgs ON organizations FOR SELECT TO detent_migration USING (true);

-- +goose StatementBegin
DO $$
DECLARE
    org text;
BEGIN
    FOR org IN SELECT organization_id FROM public.organizations ORDER BY organization_id LOOP
        PERFORM set_config('detent.organization_id', org, true);

        WITH tx_deltas AS (
            SELECT
                t.organization_id,
                t.mode,
                t.id,
                t.source,
                CASE WHEN t.kind = 'usage' THEN t.amount_micros + t.included_amount_micros ELSE t.amount_micros END AS balance_delta
            FROM public.ai_credit_transactions t
            WHERE t.organization_id = org
        ),
        tx_totals AS (
            SELECT
                organization_id,
                mode,
                COALESCE(SUM(CASE WHEN balance_delta < 0 AND left(source, 7) <> 'refund:' THEN -balance_delta ELSE 0 END), 0)::bigint AS total_debited,
                COALESCE(SUM(CASE WHEN balance_delta < 0 AND left(source, 7) = 'refund:' THEN -balance_delta ELSE 0 END), 0)::bigint AS total_reversed
            FROM tx_deltas
            GROUP BY organization_id, mode
        )
        UPDATE public.ai_credit_accounts a
        SET debited_micros = tt.total_debited,
            reversed_micros = tt.total_reversed
        FROM tx_totals tt
        WHERE a.organization_id = tt.organization_id
          AND a.mode = tt.mode;

        WITH tx_deltas AS (
            SELECT
                t.organization_id,
                t.mode,
                t.id,
                t.source,
                CASE WHEN t.kind = 'usage' THEN t.amount_micros + t.included_amount_micros ELSE t.amount_micros END AS balance_delta
            FROM public.ai_credit_transactions t
            WHERE t.organization_id = org
        ),
        tx_account_sums AS (
            SELECT
                a.organization_id,
                a.mode,
                (a.balance_micros - COALESCE(SUM(d.balance_delta), 0))::bigint AS init_balance
            FROM public.ai_credit_accounts a
            LEFT JOIN tx_deltas d ON d.organization_id = a.organization_id AND d.mode = a.mode
            WHERE a.organization_id = org
            GROUP BY a.organization_id, a.mode, a.balance_micros
        ),
        tx_running AS (
            SELECT
                d.organization_id,
                d.mode,
                d.id,
                d.source,
                (s.init_balance + SUM(d.balance_delta) OVER (PARTITION BY d.organization_id, d.mode ORDER BY d.id))::bigint AS balance_after_micros,
                (SUM(CASE WHEN d.balance_delta < 0 AND left(d.source, 7) <> 'refund:' THEN -d.balance_delta ELSE 0 END) OVER (PARTITION BY d.organization_id, d.mode ORDER BY d.id))::bigint AS debited_at_credit_micros,
                (SUM(CASE WHEN d.balance_delta < 0 AND left(d.source, 7) = 'refund:' THEN -d.balance_delta ELSE 0 END) OVER (PARTITION BY d.organization_id, d.mode ORDER BY d.id))::bigint AS reversed_at_credit_micros
            FROM tx_deltas d
            JOIN tx_account_sums s ON s.organization_id = d.organization_id AND s.mode = d.mode
        )
        UPDATE public.ai_credit_purchases p
        SET credit_transaction_id = r.id,
            balance_after_micros = r.balance_after_micros,
            debited_at_credit_micros = r.debited_at_credit_micros,
            reversed_at_credit_micros = r.reversed_at_credit_micros
        FROM tx_running r
        WHERE p.organization_id = org
          AND p.state = 'paid'
          AND p.credit_transaction_id IS NULL
          AND r.organization_id = p.organization_id
          AND r.mode = p.mode
          AND r.source = 'purchase:' || p.purchase_key;
    END LOOP;
END $$;
-- +goose StatementEnd

DROP POLICY ai_credit_unspent_backfill_orgs ON organizations;

-- +goose Down
DROP INDEX IF EXISTS ai_credit_purchases_reversed_order;

ALTER TABLE ai_credit_purchases
    DROP CONSTRAINT ai_credit_purchases_credit_watermark_tuple,
    DROP COLUMN reversed_micros,
    DROP COLUMN reversed_at_credit_micros,
    DROP COLUMN debited_at_credit_micros,
    DROP COLUMN balance_after_micros,
    DROP COLUMN credit_transaction_id;

ALTER TABLE ai_credit_accounts
    DROP COLUMN reversed_micros,
    DROP COLUMN debited_micros;
