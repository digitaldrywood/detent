-- +goose Up
ALTER TABLE ai_credit_accounts
    ADD COLUMN debited_micros bigint NOT NULL DEFAULT 0 CHECK (debited_micros >= 0);

ALTER TABLE ai_credit_purchases
    ADD COLUMN balance_after_micros bigint,
    ADD COLUMN debited_at_credit_micros bigint CHECK (debited_at_credit_micros IS NULL OR debited_at_credit_micros >= 0),
    ADD COLUMN reversed_micros bigint NOT NULL DEFAULT 0 CHECK (reversed_micros >= 0),
    ADD CONSTRAINT ai_credit_purchases_credit_watermark_pair CHECK ((balance_after_micros IS NULL) = (debited_at_credit_micros IS NULL));

-- +goose Down
ALTER TABLE ai_credit_purchases
    DROP CONSTRAINT ai_credit_purchases_credit_watermark_pair,
    DROP COLUMN reversed_micros,
    DROP COLUMN debited_at_credit_micros,
    DROP COLUMN balance_after_micros;

ALTER TABLE ai_credit_accounts
    DROP COLUMN debited_micros;
