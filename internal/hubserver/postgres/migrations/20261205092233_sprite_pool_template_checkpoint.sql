-- +goose Up
ALTER TABLE organization_sprite_pools
 ADD COLUMN template_sprite text NOT NULL DEFAULT '',
 ADD COLUMN source_checkpoint_id text NOT NULL DEFAULT '',
 ADD CONSTRAINT organization_sprite_pools_template_checkpoint_check
  CHECK (source_checkpoint_id = '' OR template_sprite <> '');

-- +goose Down
ALTER TABLE organization_sprite_pools
 DROP CONSTRAINT organization_sprite_pools_template_checkpoint_check,
 DROP COLUMN source_checkpoint_id,
 DROP COLUMN template_sprite;
