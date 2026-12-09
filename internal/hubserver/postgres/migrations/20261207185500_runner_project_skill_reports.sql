-- +goose Up
-- +goose StatementBegin
CREATE TABLE runner_project_skill_reports (
    organization_id text NOT NULL,
    project_id text NOT NULL,
    runner_id text NOT NULL,
    reported_at timestamptz NOT NULL,
    has_skills boolean NOT NULL DEFAULT false,
    PRIMARY KEY (organization_id, project_id, runner_id),
    FOREIGN KEY (organization_id, runner_id) REFERENCES runner_identities (organization_id, runner_id) ON DELETE CASCADE,
    FOREIGN KEY (organization_id, project_id) REFERENCES projects (organization_id, id) ON DELETE CASCADE
) WITH (fillfactor = 80);

CREATE INDEX runner_project_skill_reports_freshness_idx
    ON runner_project_skill_reports (organization_id, project_id, reported_at DESC, runner_id)
    WHERE has_skills;

ALTER TABLE runner_project_skill_reports OWNER TO detent_migration;
REVOKE ALL ON runner_project_skill_reports FROM PUBLIC, detent_platform;
GRANT SELECT, INSERT, UPDATE, DELETE ON runner_project_skill_reports TO detent_runtime;
ALTER TABLE runner_project_skill_reports ENABLE ROW LEVEL SECURITY;
ALTER TABLE runner_project_skill_reports FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON runner_project_skill_reports TO detent_runtime, detent_migration
    USING (organization_id = NULLIF(current_setting('detent.organization_id', true), ''))
    WITH CHECK (organization_id = NULLIF(current_setting('detent.organization_id', true), ''));

DROP POLICY IF EXISTS runner_project_skills_backfill_enum ON runner_project_skills;
CREATE POLICY runner_project_skills_backfill_enum ON runner_project_skills FOR SELECT TO detent_migration USING (true);

DO $$
DECLARE
    previous_scope text := current_setting('detent.organization_id', true);
    after_org text := '';
    selected_org text;
BEGIN
    LOOP
        SELECT organization_id INTO selected_org
        FROM runner_project_skills
        WHERE organization_id > after_org
        ORDER BY organization_id
        LIMIT 1;
        EXIT WHEN NOT FOUND;
        PERFORM set_config('detent.organization_id', selected_org, true);
        INSERT INTO runner_project_skill_reports (organization_id, project_id, runner_id, reported_at, has_skills)
        SELECT organization_id, project_id, runner_id, max(reported_at), true
        FROM runner_project_skills
        WHERE organization_id = selected_org
        GROUP BY organization_id, project_id, runner_id
        ON CONFLICT (organization_id, project_id, runner_id) DO NOTHING;
        after_org := selected_org;
    END LOOP;
    PERFORM set_config('detent.organization_id', coalesce(previous_scope, ''), true);
EXCEPTION WHEN OTHERS THEN
    PERFORM set_config('detent.organization_id', coalesce(previous_scope, ''), true);
    RAISE;
END
$$;

DROP POLICY IF EXISTS runner_project_skills_backfill_enum ON runner_project_skills;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE runner_project_skill_reports;
-- +goose StatementEnd
