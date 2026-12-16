-- +goose Up
ALTER TABLE ai_credit_accounts
    ADD COLUMN debited_micros bigint NOT NULL DEFAULT 0 CHECK (debited_micros >= 0),
    ADD COLUMN reversed_micros bigint NOT NULL DEFAULT 0 CHECK (reversed_micros >= 0),
    ADD COLUMN purchase_seq bigint NOT NULL DEFAULT 0 CHECK (purchase_seq >= 0);

ALTER TABLE ai_credit_purchases
    ADD COLUMN purchase_seq bigint CHECK (purchase_seq IS NULL OR purchase_seq > 0),
    ADD COLUMN balance_after_micros bigint,
    ADD COLUMN debited_at_credit_micros bigint CHECK (debited_at_credit_micros IS NULL OR debited_at_credit_micros >= 0),
    ADD COLUMN reversed_at_credit_micros bigint CHECK (reversed_at_credit_micros IS NULL OR reversed_at_credit_micros >= 0),
    ADD COLUMN reversed_micros bigint NOT NULL DEFAULT 0 CHECK (reversed_micros >= 0),
    ADD CONSTRAINT ai_credit_purchases_credit_watermark_tuple CHECK (
        (purchase_seq IS NULL) = (balance_after_micros IS NULL)
        AND (balance_after_micros IS NULL) = (debited_at_credit_micros IS NULL)
        AND (debited_at_credit_micros IS NULL) = (reversed_at_credit_micros IS NULL)
    );

CREATE TABLE ai_credit_reversal_nodes (
    organization_id text NOT NULL,
    mode text NOT NULL,
    node_index bigint NOT NULL CHECK (node_index > 0),
    reversed_micros bigint NOT NULL DEFAULT 0 CHECK (reversed_micros >= 0),
    PRIMARY KEY (organization_id, mode, node_index),
    FOREIGN KEY (organization_id, mode) REFERENCES ai_credit_accounts (organization_id, mode) ON DELETE CASCADE
);

ALTER TABLE ai_credit_reversal_nodes OWNER TO detent_migration;
REVOKE ALL ON ai_credit_reversal_nodes FROM PUBLIC, detent_platform;
GRANT SELECT, INSERT, UPDATE, DELETE ON ai_credit_reversal_nodes TO detent_runtime;
ALTER TABLE ai_credit_reversal_nodes ENABLE ROW LEVEL SECURITY;
ALTER TABLE ai_credit_reversal_nodes FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON ai_credit_reversal_nodes TO detent_runtime, detent_migration
    USING (organization_id = NULLIF(current_setting('detent.organization_id', true), ''))
    WITH CHECK (organization_id = NULLIF(current_setting('detent.organization_id', true), ''));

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
        ),
        matched_purchases AS (
            SELECT
                p.organization_id,
                p.purchase_key,
                p.mode,
                ROW_NUMBER() OVER (PARTITION BY p.organization_id, p.mode ORDER BY r.id)::bigint AS purchase_seq,
                r.balance_after_micros,
                r.debited_at_credit_micros,
                r.reversed_at_credit_micros
            FROM public.ai_credit_purchases p
            JOIN tx_running r
              ON r.organization_id = p.organization_id
             AND r.mode = p.mode
             AND r.source = 'purchase:' || p.purchase_key
            WHERE p.organization_id = org
              AND p.state = 'paid'
              AND p.purchase_seq IS NULL
        )
        UPDATE public.ai_credit_purchases p
        SET purchase_seq = m.purchase_seq,
            balance_after_micros = m.balance_after_micros,
            debited_at_credit_micros = m.debited_at_credit_micros,
            reversed_at_credit_micros = m.reversed_at_credit_micros
        FROM matched_purchases m
        WHERE p.organization_id = m.organization_id
          AND p.purchase_key = m.purchase_key;

        UPDATE public.ai_credit_accounts a
        SET purchase_seq = seqs.max_seq
        FROM (
            SELECT organization_id, mode, COALESCE(MAX(purchase_seq), 0)::bigint AS max_seq
            FROM public.ai_credit_purchases
            WHERE organization_id = org
              AND purchase_seq IS NOT NULL
            GROUP BY organization_id, mode
        ) seqs
        WHERE a.organization_id = seqs.organization_id
          AND a.mode = seqs.mode;
    END LOOP;
END $$;
-- +goose StatementEnd

DROP POLICY ai_credit_unspent_backfill_orgs ON organizations;

-- +goose Down
DROP TABLE IF EXISTS ai_credit_reversal_nodes;

ALTER TABLE ai_credit_purchases
    DROP CONSTRAINT ai_credit_purchases_credit_watermark_tuple,
    DROP COLUMN reversed_micros,
    DROP COLUMN reversed_at_credit_micros,
    DROP COLUMN debited_at_credit_micros,
    DROP COLUMN balance_after_micros,
    DROP COLUMN purchase_seq;

ALTER TABLE ai_credit_accounts
    DROP COLUMN purchase_seq,
    DROP COLUMN reversed_micros,
    DROP COLUMN debited_micros;
