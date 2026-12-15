-- +goose Up
ALTER TABLE runner_sprite_memberships
    ADD COLUMN signing_key_github_host text NOT NULL DEFAULT '',
    ADD COLUMN signing_key_github_account text NOT NULL DEFAULT '',
    ADD COLUMN signing_key_github_id bigint NOT NULL DEFAULT 0 CHECK (signing_key_github_id >= 0),
    ADD COLUMN signing_key_fingerprint text NOT NULL DEFAULT '',
    ADD COLUMN signing_key_state text NOT NULL DEFAULT '' CHECK (signing_key_state IN ('', 'creating', 'active', 'cleanup_pending', 'cleanup_uncertain', 'cleaned')),
    ADD COLUMN signing_key_cleanup_error text NOT NULL DEFAULT '',
    ADD COLUMN signing_key_updated_at timestamptz;

CREATE UNIQUE INDEX runner_sprite_memberships_signing_key_uidx
    ON runner_sprite_memberships (organization_id, signing_key_github_host, signing_key_github_account, signing_key_github_id)
    WHERE signing_key_github_id > 0 AND signing_key_state <> 'cleaned';

-- +goose Down
DROP INDEX IF EXISTS runner_sprite_memberships_signing_key_uidx;

ALTER TABLE runner_sprite_memberships
    DROP COLUMN IF EXISTS signing_key_updated_at,
    DROP COLUMN IF EXISTS signing_key_cleanup_error,
    DROP COLUMN IF EXISTS signing_key_state,
    DROP COLUMN IF EXISTS signing_key_fingerprint,
    DROP COLUMN IF EXISTS signing_key_github_id,
    DROP COLUMN IF EXISTS signing_key_github_account,
    DROP COLUMN IF EXISTS signing_key_github_host;
