-- +goose Up
CREATE TABLE platform.oauth_device_requests (
    device_hash TEXT PRIMARY KEY,
    user_code TEXT NOT NULL UNIQUE,
    client_id TEXT NOT NULL,
    runner_choice BOOLEAN NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    next_poll_at TIMESTAMPTZ NOT NULL,
    poll_interval_seconds INTEGER NOT NULL CHECK (poll_interval_seconds >= 5),
    denied BOOLEAN NOT NULL DEFAULT false,
    organization_id TEXT,
    grant_id TEXT,
    consumed_at TIMESTAMPTZ,
    FOREIGN KEY (organization_id, grant_id, client_id) REFERENCES platform.oauth_grants(organization_id, id, client_id) ON DELETE CASCADE,
    CHECK ((organization_id IS NULL) = (grant_id IS NULL)),
    CHECK (NOT denied OR grant_id IS NULL),
    CHECK (consumed_at IS NULL OR grant_id IS NOT NULL)
);

CREATE INDEX oauth_device_requests_expiry ON platform.oauth_device_requests(expires_at, device_hash);
CREATE INDEX oauth_device_requests_grant ON platform.oauth_device_requests(organization_id, grant_id, client_id) WHERE grant_id IS NOT NULL;
GRANT SELECT, INSERT, UPDATE, DELETE ON platform.oauth_device_requests TO detent_platform;

-- +goose Down
DROP TABLE platform.oauth_device_requests;
