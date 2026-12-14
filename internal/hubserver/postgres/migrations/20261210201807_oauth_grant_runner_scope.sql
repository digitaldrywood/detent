-- +goose Up
ALTER TABLE platform.oauth_grants
 ADD COLUMN runner_scope TEXT NOT NULL DEFAULT '' CHECK (runner_scope IN ('','organization','projects')),
 ADD COLUMN runner_project_ids TEXT[] NOT NULL DEFAULT '{}',
 ADD CONSTRAINT oauth_grants_runner_projects CHECK ((runner_scope='projects')=(cardinality(runner_project_ids)>0));

-- +goose Down
ALTER TABLE platform.oauth_grants
 DROP CONSTRAINT oauth_grants_runner_projects,
 DROP COLUMN runner_project_ids,
 DROP COLUMN runner_scope;
