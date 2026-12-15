-- name: BoundProjectRecord :one
SELECT sqlc.embed(p),sqlc.embed(s),
       COALESCE(
         s.pause_exit_issue_id IS NOT NULL AND NOT EXISTS (
           SELECT 1
           FROM issues ei
           LEFT JOIN project_workflow_states ews
             ON ews.organization_id=ei.organization_id
            AND ews.project_id=ei.project_id
            AND ews.name=ei.workflow_state_name
           WHERE ei.organization_id=s.organization_id
             AND ei.project_id=s.project_id
             AND ei.native_id=s.pause_exit_issue_id
             AND ei.archived=false
             AND COALESCE(ews.terminal,false)=false
         ),
         false
       )::boolean AS pause_exit_issue_terminal,
       COALESCE(ws.state_names,ARRAY[]::text[])::text[] AS state_names,
       COALESCE(ws.state_terminals,ARRAY[]::boolean[])::boolean[] AS state_terminals,
       COALESCE(ws.state_dispatchables,ARRAY[]::boolean[])::boolean[] AS state_dispatchables,
       COALESCE(ws.state_operator_onlys,ARRAY[]::boolean[])::boolean[] AS state_operator_onlys,
       COALESCE(wt.transition_sources,ARRAY[]::text[])::text[] AS transition_sources,
       COALESCE(wt.transition_targets,ARRAY[]::text[])::text[] AS transition_targets
FROM projects p
JOIN project_settings s ON s.organization_id=p.organization_id AND s.project_id=p.id
LEFT JOIN LATERAL (
  SELECT array_agg(w.name ORDER BY w.board_rank, w.name) AS state_names,
         array_agg(w.terminal ORDER BY w.board_rank, w.name) AS state_terminals,
         array_agg(w.dispatchable ORDER BY w.board_rank, w.name) AS state_dispatchables,
         array_agg(w.operator_only ORDER BY w.board_rank, w.name) AS state_operator_onlys
  FROM project_workflow_states w
  WHERE w.organization_id=p.organization_id AND w.project_id=p.id
) ws ON true
LEFT JOIN LATERAL (
  SELECT array_agg(t.source_name ORDER BY t.source_name, t.transition_rank, t.target_name) AS transition_sources,
         array_agg(t.target_name ORDER BY t.source_name, t.transition_rank, t.target_name) AS transition_targets
  FROM project_workflow_transitions t
  WHERE t.organization_id=p.organization_id AND t.project_id=p.id
) wt ON true
WHERE p.organization_id=sqlc.arg(organization_id) AND p.id=sqlc.arg(id) AND p.deleted_at IS NULL;

-- name: BoundProjectMetadata :one
SELECT sqlc.embed(p),sqlc.embed(s),
       COALESCE(
         s.pause_exit_issue_id IS NOT NULL AND NOT EXISTS (
           SELECT 1
           FROM issues ei
           LEFT JOIN project_workflow_states ews
             ON ews.organization_id=ei.organization_id
            AND ews.project_id=ei.project_id
            AND ews.name=ei.workflow_state_name
           WHERE ei.organization_id=s.organization_id
             AND ei.project_id=s.project_id
             AND ei.native_id=s.pause_exit_issue_id
             AND ei.archived=false
             AND COALESCE(ews.terminal,false)=false
         ),
         false
       )::boolean AS pause_exit_issue_terminal
FROM projects p JOIN project_settings s ON s.organization_id=p.organization_id AND s.project_id=p.id
WHERE p.organization_id=sqlc.arg(organization_id) AND p.id=sqlc.arg(id) AND p.deleted_at IS NULL;

-- name: BoundProjectVersion :one
SELECT p.slug,s.revision,p.content_settings_revision,s.model_revision
FROM projects p JOIN project_settings s ON s.organization_id=p.organization_id AND s.project_id=p.id
WHERE p.organization_id=sqlc.arg(organization_id) AND p.id=sqlc.arg(id) AND p.deleted_at IS NULL;

-- name: BoundProjectRoute :one
SELECT p.profile,p.slug AS project_slug,o.slug AS organization_slug
FROM projects p JOIN project_settings s ON s.organization_id=p.organization_id AND s.project_id=p.id
JOIN public.organizations o ON o.organization_id=p.organization_id
WHERE p.organization_id=sqlc.arg(organization_id) AND p.id=sqlc.arg(id) AND p.deleted_at IS NULL;

-- name: ActiveProjectAddressBySlug :one
SELECT p.id,p.slug
FROM project_slugs a JOIN projects p ON p.organization_id=a.organization_id AND p.id=a.project_id
JOIN project_settings s ON s.organization_id=p.organization_id AND s.project_id=p.id
WHERE a.organization_id=sqlc.arg(organization_id) AND a.slug=sqlc.arg(slug) AND p.deleted_at IS NULL;

-- name: ResolveProjectSlug :one
SELECT project_id FROM project_slugs WHERE organization_id=$1 AND slug=$2;

-- name: ResolveProjectName :one
SELECT id FROM projects WHERE organization_id=sqlc.arg(organization_id) AND lower(name)=lower(sqlc.arg(name)::text) AND deleted_at IS NULL ORDER BY id LIMIT 1;

-- name: ReserveProjectSlug :execrows
INSERT INTO project_slugs(organization_id,slug,project_id) VALUES($1,$2,$3)
ON CONFLICT(organization_id,slug) DO UPDATE SET project_id=EXCLUDED.project_id WHERE project_slugs.project_id=EXCLUDED.project_id;

-- name: CreateProjectSettings :exec
INSERT INTO project_settings(organization_id,project_id,aging_enabled,archive_completed_after_days,archive_cancelled_after_days) VALUES($1,$2,false,30,7);

-- name: UpdateProjectSettings :one
UPDATE project_settings SET revision=revision+1,intake=sqlc.arg(intake),projection=sqlc.arg(projection),repository_enabled=sqlc.arg(repository_enabled),repository=sqlc.arg(repository),checkout_repository=sqlc.arg(checkout_repository),aging_enabled=sqlc.arg(aging_enabled),duplicate_challenge=sqlc.arg(duplicate_challenge),archive_completed_after_days=sqlc.narg(archive_completed_after_days),archive_cancelled_after_days=sqlc.narg(archive_cancelled_after_days),workflow_key=sqlc.arg(workflow_key),workflow_sha256=sqlc.arg(workflow_sha256),workflow_bytes=sqlc.arg(workflow_bytes),workflow_content_bytes=sqlc.arg(workflow_content_bytes)
WHERE organization_id=sqlc.arg(organization_id) AND project_id=sqlc.arg(project_id) AND revision=sqlc.arg(expected_revision) RETURNING *;

-- name: DeleteProjectStates :exec
DELETE FROM project_workflow_states WHERE organization_id=$1 AND project_id=$2 AND name<>ALL(sqlc.arg(names)::text[]);

-- name: CreateProjectState :exec
INSERT INTO project_workflow_states(organization_id,project_id,name,terminal,dispatchable,operator_only,board_rank) VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT(organization_id,project_id,name) DO UPDATE SET terminal=EXCLUDED.terminal,dispatchable=EXCLUDED.dispatchable,operator_only=EXCLUDED.operator_only,board_rank=EXCLUDED.board_rank;

-- name: LockActiveProject :one
SELECT id FROM projects WHERE organization_id=$1 AND id=$2 AND deleted_at IS NULL FOR NO KEY UPDATE;

-- name: ProjectHasActiveWork :one
SELECT EXISTS(SELECT 1 FROM issues i JOIN leases l ON l.organization_id=i.organization_id AND l.issue_id=i.id WHERE i.organization_id=sqlc.arg(organization_id) AND i.project_id=sqlc.arg(project_id) AND l.released_at IS NULL AND l.expires_at>sqlc.arg(now)::timestamptz)
OR EXISTS(SELECT 1 FROM workspace_sessions w WHERE w.organization_id=sqlc.arg(organization_id) AND w.project_id=sqlc.arg(project_id) AND w.state NOT IN ('closed','failed'))
OR EXISTS(SELECT 1 FROM project_action_runs a WHERE a.organization_id=sqlc.arg(organization_id) AND a.project_id=sqlc.arg(project_id) AND a.status IN ('queued','running'))
OR EXISTS(SELECT 1 FROM github_imports g WHERE g.organization_id=sqlc.arg(organization_id) AND g.project_id=sqlc.arg(project_id) AND (g.status IN ('pending','running','partial') OR g.intake_pending))
OR EXISTS(SELECT 1 FROM github_outbound o WHERE o.organization_id=sqlc.arg(organization_id) AND o.project_id=sqlc.arg(project_id) AND o.status IN ('pending','processing','retrying'))
OR EXISTS(SELECT 1 FROM runner_sprite_memberships m WHERE m.organization_id=sqlc.arg(organization_id) AND (m.token_project_id=sqlc.arg(project_id) OR m.allocation_project_id=sqlc.arg(project_id)) AND m.state<>'deleted')
OR EXISTS(SELECT 1 FROM project_sprite_allocations a WHERE a.organization_id=sqlc.arg(organization_id) AND a.project_id=sqlc.arg(project_id) AND a.desired_count>0)
OR EXISTS(SELECT 1 FROM onboarding_issue_intake b WHERE b.organization_id=sqlc.arg(organization_id) AND b.project_id=sqlc.arg(project_id) AND b.hub_owned AND b.batch_status IN ('discovering','importing'))
OR EXISTS(SELECT 1 FROM artifact_upload_authorizations a WHERE a.organization_id=sqlc.arg(organization_id) AND a.project_id=sqlc.arg(project_id) AND a.expires_at>sqlc.arg(now))
OR EXISTS(SELECT 1 FROM health_finding_projects p JOIN health_slack_deliveries d ON d.organization_id=p.organization_id AND d.finding_id=p.finding_id WHERE p.organization_id=sqlc.arg(organization_id) AND p.project_id=sqlc.arg(project_id) AND d.completed_at IS NULL)
OR EXISTS(SELECT 1 FROM artifact_catalog_uploads u WHERE u.organization_id=sqlc.arg(organization_id) AND u.project_id=sqlc.arg(project_id) AND u.state<>'deleted')
OR EXISTS(SELECT 1 FROM native_command_states c WHERE c.organization_id=sqlc.arg(organization_id) AND c.reservation_project_id=sqlc.arg(project_id) AND c.reservation_correlation_id IS NOT NULL AND c.response_claimed);

-- name: RetireProject :execrows
UPDATE projects SET deleted_at=$3 WHERE organization_id=$1 AND id=$2 AND deleted_at IS NULL;

-- name: DeleteProjectTransitions :exec
DELETE FROM project_workflow_transitions WHERE organization_id=$1 AND project_id=$2;

-- name: CreateProjectTransition :exec
INSERT INTO project_workflow_transitions(organization_id,project_id,source_name,target_name,transition_rank) VALUES($1,$2,$3,$4,$5);

-- name: UpdateProjectMetadata :execrows
UPDATE projects SET name=sqlc.arg(name),slug=sqlc.arg(slug),require_dependencies=sqlc.arg(require_dependencies),workflow_source=sqlc.arg(workflow_source),workflow_source_revision=sqlc.arg(workflow_source_revision)
WHERE organization_id=sqlc.arg(organization_id) AND id=sqlc.arg(id) AND deleted_at IS NULL AND content_settings_revision=sqlc.arg(expected_revision);

-- name: SetProjectPause :execrows
UPDATE project_settings
SET paused=true,
    pause_reason=sqlc.arg(pause_reason),
    paused_at=sqlc.arg(paused_at)::timestamptz,
    pause_exit_at=sqlc.narg(pause_exit_at)::timestamptz,
    pause_exit_issue_id=sqlc.narg(pause_exit_issue_id),
    revision=revision+1
WHERE project_settings.organization_id=sqlc.arg(organization_id)
  AND project_settings.project_id=sqlc.arg(project_id)
  AND EXISTS(SELECT 1 FROM projects p WHERE p.organization_id=project_settings.organization_id AND p.id=project_settings.project_id AND p.deleted_at IS NULL);

-- name: ClearProjectPause :execrows
UPDATE project_settings
SET paused=false,
    pause_reason='',
    paused_at=NULL,
    pause_exit_at=NULL,
    pause_exit_issue_id=NULL,
    revision=revision+1
WHERE project_settings.organization_id=sqlc.arg(organization_id)
  AND project_settings.project_id=sqlc.arg(project_id)
  AND EXISTS(SELECT 1 FROM projects p WHERE p.organization_id=project_settings.organization_id AND p.id=project_settings.project_id AND p.deleted_at IS NULL);

-- name: ExpireProjectPauses :many
WITH examined AS (
  SELECT ps.organization_id, ps.project_id, ps.revision, ps.pause_exit_at, ps.pause_exit_issue_id
  FROM project_settings ps
  JOIN projects p ON p.organization_id=ps.organization_id AND p.id=ps.project_id
  WHERE ps.organization_id=sqlc.arg(organization_id)
    AND ps.paused=true
    AND (ps.pause_exit_at IS NOT NULL OR ps.pause_exit_issue_id IS NOT NULL)
    AND p.deleted_at IS NULL
    AND ps.project_id>sqlc.arg(after_project_id)
  ORDER BY ps.project_id
  LIMIT sqlc.arg(limit_rows)
),
due AS (
  SELECT e.organization_id, e.project_id, e.revision
  FROM examined e
  LEFT JOIN issues i
    ON i.organization_id=e.organization_id
   AND i.project_id=e.project_id
   AND i.native_id=e.pause_exit_issue_id
  LEFT JOIN project_workflow_states ws
    ON ws.organization_id=i.organization_id
   AND ws.project_id=i.project_id
   AND ws.name=i.workflow_state_name
  WHERE (e.pause_exit_at IS NOT NULL AND e.pause_exit_at<=sqlc.arg(now)::timestamptz)
     OR (e.pause_exit_issue_id IS NOT NULL AND (i.id IS NULL OR i.archived=true OR COALESCE(ws.terminal,false)=true))
),
locked AS (
  SELECT ps.organization_id, ps.project_id, ps.revision
  FROM project_settings ps
  JOIN due
    ON due.organization_id=ps.organization_id
   AND due.project_id=ps.project_id
   AND due.revision=ps.revision
  FOR UPDATE OF ps SKIP LOCKED
),
cleared AS (
  UPDATE project_settings ps
  SET paused=false,
      pause_reason='',
      paused_at=NULL,
      pause_exit_at=NULL,
      pause_exit_issue_id=NULL,
      revision=ps.revision+1
  FROM locked
  WHERE ps.organization_id=locked.organization_id
    AND ps.project_id=locked.project_id
    AND ps.revision=locked.revision
  RETURNING ps.project_id
)
SELECT e.project_id, (c.project_id IS NOT NULL)::boolean AS unpaused
FROM examined e
LEFT JOIN cleared c ON c.project_id=e.project_id
ORDER BY e.project_id;

-- name: UpdateProjectContent :execrows
UPDATE projects SET content_settings_revision=content_settings_revision+1 WHERE organization_id=$1 AND id=$2 AND content_settings_revision=$3 AND deleted_at IS NULL;

-- name: SetProjectVisualAttachments :exec
UPDATE project_settings SET require_visual_attachments=$3 WHERE organization_id=$1 AND project_id=$2;

-- name: UpdateProjectModel :execrows
UPDATE project_settings SET model_revision=model_revision+1,model_key=sqlc.arg(model_key),model_sha256=sqlc.arg(model_sha256),model_bytes=sqlc.arg(model_bytes),model_content_bytes=sqlc.arg(model_content_bytes)
WHERE organization_id=sqlc.arg(organization_id) AND project_id=sqlc.arg(project_id) AND model_revision=sqlc.arg(expected_revision);

-- name: SetProjectSlug :execrows
UPDATE projects SET slug=$3 WHERE organization_id=$1 AND id=$2 AND deleted_at IS NULL;

-- name: ProjectUsedRemovedStates :one
SELECT EXISTS(SELECT 1 FROM project_workflow_states w WHERE w.organization_id=sqlc.arg(organization_id) AND w.project_id=sqlc.arg(project_id) AND w.name<>ALL(sqlc.arg(names)::text[]) AND EXISTS(SELECT 1 FROM issues i WHERE i.organization_id=w.organization_id AND i.project_id=w.project_id AND i.workflow_state_name=w.name));

-- name: ShareActiveProject :one
SELECT id FROM projects WHERE organization_id=$1 AND id=$2 AND deleted_at IS NULL FOR SHARE;
