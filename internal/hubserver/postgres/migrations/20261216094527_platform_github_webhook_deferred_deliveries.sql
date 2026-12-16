-- +goose Up
CREATE SEQUENCE platform.github_webhook_event_seq;

CREATE TABLE platform.github_webhook_unresolved_orgs (
    organization_id TEXT PRIMARY KEY,
    since_seq BIGINT NOT NULL CHECK (since_seq >= 0),
    event_seq BIGINT NOT NULL CHECK (event_seq >= 0),
    updated_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX github_webhook_unresolved_orgs_since_seq
    ON platform.github_webhook_unresolved_orgs (since_seq, organization_id);

CREATE TABLE platform.github_webhook_deferred_deliveries (
    seq BIGSERIAL PRIMARY KEY,
    delivery_id TEXT NOT NULL,
    repository TEXT NOT NULL,
    path TEXT NOT NULL,
    payload_object_key TEXT NOT NULL,
    payload_sha256 TEXT NOT NULL,
    payload_bytes BIGINT NOT NULL CHECK (payload_bytes >= 0),
    received_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX github_webhook_deferred_deliveries_repo_seq
    ON platform.github_webhook_deferred_deliveries (repository, seq);

CREATE INDEX github_webhook_deferred_deliveries_received_at
    ON platform.github_webhook_deferred_deliveries (received_at, seq);

CREATE UNIQUE INDEX github_webhook_deferred_deliveries_object_key
    ON platform.github_webhook_deferred_deliveries (payload_object_key);

CREATE TABLE platform.github_webhook_deferred_delivered (
    delivery_seq BIGINT NOT NULL REFERENCES platform.github_webhook_deferred_deliveries(seq) ON DELETE CASCADE,
    organization_id TEXT NOT NULL,
    PRIMARY KEY (delivery_seq, organization_id)
);

GRANT SELECT, INSERT, UPDATE, DELETE ON
    platform.github_webhook_unresolved_orgs,
    platform.github_webhook_deferred_deliveries,
    platform.github_webhook_deferred_delivered
    TO detent_platform;

GRANT USAGE, SELECT, UPDATE ON SEQUENCE
    platform.github_webhook_event_seq,
    platform.github_webhook_deferred_deliveries_seq_seq
    TO detent_platform;

-- +goose Down
DROP TABLE platform.github_webhook_deferred_delivered;
DROP TABLE platform.github_webhook_deferred_deliveries;
DROP TABLE platform.github_webhook_unresolved_orgs;
DROP SEQUENCE platform.github_webhook_event_seq;
