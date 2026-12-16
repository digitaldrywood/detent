-- +goose Up
CREATE INDEX transactions_expiry ON platform.transactions(expires_at, token_hash);
CREATE INDEX transactions_consumed ON platform.transactions(consumed_at, token_hash) WHERE consumed_at IS NOT NULL;

-- +goose Down
DROP INDEX platform.transactions_consumed;
DROP INDEX platform.transactions_expiry;
