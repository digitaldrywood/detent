-- name: CreateTriageSession :one
INSERT INTO triage_sessions (
    organization_id,
    project_id,
    id,
    title,
    source_kind,
    status,
    created_by_principal_id,
    created_at,
    updated_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
RETURNING
    organization_id,
    project_id,
    id,
    title,
    source_kind,
    status,
    created_by_principal_id,
    created_at,
    updated_at;

-- name: GetTriageSession :one
SELECT
    s.organization_id,
    s.project_id,
    s.id,
    s.title,
    s.source_kind,
    s.status,
    s.created_by_principal_id,
    s.created_at,
    s.updated_at,
    COUNT(i.work_item_id)::int AS total_items,
    COUNT(i.work_item_id) FILTER (WHERE i.applied_at IS NULL AND COALESCE(issue.workflow_state_name, 'Backlog') = 'Backlog')::int AS pending_items,
    COUNT(i.work_item_id) FILTER (WHERE i.applied_at IS NOT NULL)::int AS applied_items,
    COUNT(i.work_item_id) FILTER (WHERE i.applied_at IS NULL AND COALESCE(issue.workflow_state_name, 'Backlog') = 'Backlog' AND i.staged_action <> 'none')::int AS decided_items,
    COUNT(i.work_item_id) FILTER (WHERE i.applied_at IS NULL AND COALESCE(issue.workflow_state_name, 'Backlog') = 'Backlog' AND i.decision_origin = 'user_edited')::int AS edited_items,
    COUNT(i.work_item_id) FILTER (WHERE i.applied_at IS NULL AND COALESCE(issue.workflow_state_name, 'Backlog') = 'Backlog' AND i.last_error_code <> '')::int AS failed_items,
    COUNT(i.work_item_id) FILTER (WHERE i.applied_at IS NULL AND issue.workflow_state_name <> 'Backlog')::int AS moved_items
FROM triage_sessions s
LEFT JOIN triage_session_items i
    ON i.organization_id = s.organization_id
   AND i.project_id = s.project_id
   AND i.session_id = s.id
LEFT JOIN issues issue
    ON issue.organization_id = i.organization_id
   AND issue.project_id = i.project_id
   AND issue.native_id = i.work_item_id
WHERE s.organization_id = $1
  AND s.project_id = $2
  AND s.id = $3
GROUP BY
    s.organization_id,
    s.project_id,
    s.id,
    s.title,
    s.source_kind,
    s.status,
    s.created_by_principal_id,
    s.created_at,
    s.updated_at;

-- name: GetTriageSessionSummary :one
SELECT
    s.organization_id,
    s.project_id,
    s.id,
    s.title,
    s.source_kind,
    s.status,
    s.created_by_principal_id,
    s.created_at,
    s.updated_at,
    COUNT(i.work_item_id)::int AS total_items,
    COUNT(i.work_item_id) FILTER (WHERE i.applied_at IS NULL AND COALESCE(issue.workflow_state_name, 'Backlog') = 'Backlog')::int AS pending_items,
    COUNT(i.work_item_id) FILTER (WHERE i.applied_at IS NOT NULL)::int AS applied_items,
    COUNT(i.work_item_id) FILTER (WHERE i.applied_at IS NULL AND COALESCE(issue.workflow_state_name, 'Backlog') = 'Backlog' AND i.staged_action <> 'none')::int AS decided_items,
    COUNT(i.work_item_id) FILTER (WHERE i.applied_at IS NULL AND COALESCE(issue.workflow_state_name, 'Backlog') = 'Backlog' AND i.decision_origin = 'user_edited')::int AS edited_items,
    COUNT(i.work_item_id) FILTER (WHERE i.applied_at IS NULL AND COALESCE(issue.workflow_state_name, 'Backlog') = 'Backlog' AND i.last_error_code <> '')::int AS failed_items,
    COUNT(i.work_item_id) FILTER (WHERE i.applied_at IS NULL AND issue.workflow_state_name <> 'Backlog')::int AS moved_items
FROM triage_sessions s
LEFT JOIN triage_session_items i
    ON i.organization_id = s.organization_id
   AND i.project_id = s.project_id
   AND i.session_id = s.id
LEFT JOIN issues issue
    ON issue.organization_id = i.organization_id
   AND issue.project_id = i.project_id
   AND issue.native_id = i.work_item_id
WHERE s.organization_id = $1
  AND s.project_id = $2
  AND s.id = $3
GROUP BY
    s.organization_id,
    s.project_id,
    s.id,
    s.title,
    s.source_kind,
    s.status,
    s.created_by_principal_id,
    s.created_at,
    s.updated_at;

-- name: ListTriageSessions :many
WITH paged AS (
    SELECT
        ts.organization_id,
        ts.project_id,
        ts.id,
        ts.title,
        ts.source_kind,
        ts.status,
        ts.created_by_principal_id,
        ts.created_at,
        ts.updated_at
    FROM triage_sessions ts
    WHERE ts.organization_id = $1
      AND ts.project_id = $2
      AND (sqlc.narg(status)::text IS NULL OR ts.status = sqlc.narg(status)::text)
    ORDER BY ts.updated_at DESC, ts.id DESC
    LIMIT $3
)
SELECT
    s.organization_id,
    s.project_id,
    s.id,
    s.title,
    s.source_kind,
    s.status,
    s.created_by_principal_id,
    s.created_at,
    s.updated_at,
    COUNT(i.work_item_id)::int AS total_items,
    COUNT(i.work_item_id) FILTER (WHERE i.applied_at IS NULL AND COALESCE(issue.workflow_state_name, 'Backlog') = 'Backlog')::int AS pending_items,
    COUNT(i.work_item_id) FILTER (WHERE i.applied_at IS NOT NULL)::int AS applied_items,
    COUNT(i.work_item_id) FILTER (WHERE i.applied_at IS NULL AND COALESCE(issue.workflow_state_name, 'Backlog') = 'Backlog' AND i.staged_action <> 'none')::int AS decided_items,
    COUNT(i.work_item_id) FILTER (WHERE i.applied_at IS NULL AND COALESCE(issue.workflow_state_name, 'Backlog') = 'Backlog' AND i.decision_origin = 'user_edited')::int AS edited_items,
    COUNT(i.work_item_id) FILTER (WHERE i.applied_at IS NULL AND COALESCE(issue.workflow_state_name, 'Backlog') = 'Backlog' AND i.last_error_code <> '')::int AS failed_items,
    COUNT(i.work_item_id) FILTER (WHERE i.applied_at IS NULL AND issue.workflow_state_name <> 'Backlog')::int AS moved_items
FROM paged s
LEFT JOIN triage_session_items i
    ON i.organization_id = s.organization_id
   AND i.project_id = s.project_id
   AND i.session_id = s.id
LEFT JOIN issues issue
    ON issue.organization_id = i.organization_id
   AND issue.project_id = i.project_id
   AND issue.native_id = i.work_item_id
GROUP BY
    s.organization_id,
    s.project_id,
    s.id,
    s.title,
    s.source_kind,
    s.status,
    s.created_by_principal_id,
    s.created_at,
    s.updated_at
ORDER BY s.updated_at DESC, s.id DESC;

-- name: LockTriageSession :one
SELECT id
FROM triage_sessions
WHERE organization_id = $1
  AND project_id = $2
  AND id = $3
FOR UPDATE;

-- name: ListBacklogWorkItemIDsForTriage :many
SELECT native_id
FROM issues
WHERE organization_id = $1
  AND project_id = $2
  AND workflow_state_name = 'Backlog'
  AND archived = false
  AND (NOT sqlc.arg(only_high_priority)::boolean OR (priority IS NOT NULL AND priority <= 1))
ORDER BY
    CASE WHEN sqlc.arg(sort_mode)::text = 'oldest' THEN created_at END ASC,
    CASE WHEN sqlc.arg(sort_mode)::text = 'newest' THEN created_at END DESC,
    CASE WHEN sqlc.arg(sort_mode)::text NOT IN ('oldest', 'newest') THEN COALESCE(priority, 99) END ASC,
    updated_at DESC,
    number DESC
LIMIT $3;

-- name: UpdateTriageSession :one
UPDATE triage_sessions
SET
    title = COALESCE(NULLIF($4::text, ''), title),
    status = COALESCE(NULLIF($5::text, ''), status),
    updated_at = $6
WHERE organization_id = $1
  AND project_id = $2
  AND id = $3
RETURNING
    organization_id,
    project_id,
    id,
    title,
    source_kind,
    status,
    created_by_principal_id,
    created_at,
    updated_at;

-- name: TouchTriageSessionOnUpsert :exec
UPDATE triage_sessions
SET
    status = CASE WHEN status = 'waiting' THEN 'active' ELSE status END,
    updated_at = $4
WHERE organization_id = $1
  AND project_id = $2
  AND id = $3;

-- name: CountTriageSessionItems :one
SELECT COUNT(*)::int
FROM triage_session_items
WHERE organization_id = $1
  AND project_id = $2
  AND session_id = $3;

-- name: UpsertTriageSessionItemAI :one
INSERT INTO triage_session_items (
    organization_id,
    project_id,
    session_id,
    work_item_id,
    bucket_key,
    bucket_label,
    bucket_order,
    item_order,
    ai_summary,
    ai_recommendation,
    ai_rationale,
    ai_target_project_id,
    staged_action,
    staged_target_project_id,
    staged_priority,
    staged_note,
    decision_origin,
    applied_at,
    last_error_code,
    last_error_message,
    updated_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, sqlc.narg(staged_priority), $15, $16, NULL, '', '', $17
)
ON CONFLICT (organization_id, project_id, session_id, work_item_id) DO UPDATE SET
    bucket_key = EXCLUDED.bucket_key,
    bucket_label = EXCLUDED.bucket_label,
    bucket_order = EXCLUDED.bucket_order,
    item_order = EXCLUDED.item_order,
    ai_summary = EXCLUDED.ai_summary,
    ai_recommendation = EXCLUDED.ai_recommendation,
    ai_rationale = EXCLUDED.ai_rationale,
    ai_target_project_id = EXCLUDED.ai_target_project_id,
    staged_action = CASE
        WHEN triage_session_items.decision_origin = 'user_edited' THEN triage_session_items.staged_action
        ELSE EXCLUDED.staged_action
    END,
    staged_target_project_id = CASE
        WHEN triage_session_items.decision_origin = 'user_edited' THEN triage_session_items.staged_target_project_id
        ELSE EXCLUDED.staged_target_project_id
    END,
    staged_priority = CASE
        WHEN triage_session_items.decision_origin = 'user_edited' THEN triage_session_items.staged_priority
        ELSE COALESCE(EXCLUDED.staged_priority, triage_session_items.staged_priority)
    END,
    staged_note = CASE
        WHEN triage_session_items.decision_origin = 'user_edited' THEN triage_session_items.staged_note
        WHEN EXCLUDED.staged_note <> '' THEN EXCLUDED.staged_note
        ELSE triage_session_items.staged_note
    END,
    decision_origin = CASE
        WHEN triage_session_items.decision_origin = 'user_edited' THEN 'user_edited'
        ELSE EXCLUDED.decision_origin
    END,
    updated_at = EXCLUDED.updated_at
RETURNING
    organization_id,
    project_id,
    session_id,
    work_item_id,
    bucket_key,
    bucket_label,
    bucket_order,
    item_order,
    ai_summary,
    ai_recommendation,
    ai_rationale,
    ai_target_project_id,
    staged_action,
    staged_target_project_id,
    staged_priority,
    staged_note,
    decision_origin,
    applied_at,
    last_error_code,
    last_error_message,
    updated_at;

-- name: UpdateTriageSessionItemStage :one
UPDATE triage_session_items
SET
    staged_action = $5,
    staged_target_project_id = $6,
    staged_priority = sqlc.narg(staged_priority),
    staged_note = $7,
    decision_origin = $8,
    last_error_code = '',
    last_error_message = '',
    updated_at = $9
WHERE organization_id = $1
  AND project_id = $2
  AND session_id = $3
  AND work_item_id = $4
  AND applied_at IS NULL
RETURNING
    organization_id,
    project_id,
    session_id,
    work_item_id,
    bucket_key,
    bucket_label,
    bucket_order,
    item_order,
    ai_summary,
    ai_recommendation,
    ai_rationale,
    ai_target_project_id,
    staged_action,
    staged_target_project_id,
    staged_priority,
    staged_note,
    decision_origin,
    applied_at,
    last_error_code,
    last_error_message,
    updated_at;

-- name: ClearTriageBucketMarks :exec
UPDATE triage_session_items
SET
    staged_action = 'none',
    staged_target_project_id = '',
    staged_priority = NULL,
    staged_note = '',
    decision_origin = 'none',
    last_error_code = '',
    last_error_message = '',
    updated_at = $5
WHERE organization_id = $1
  AND project_id = $2
  AND session_id = $3
  AND bucket_key = $4
  AND applied_at IS NULL;

-- name: MarkTriageSessionItemApplied :exec
UPDATE triage_session_items
SET
    applied_at = $5,
    last_error_code = '',
    last_error_message = '',
    updated_at = $5
WHERE organization_id = $1
  AND project_id = $2
  AND session_id = $3
  AND work_item_id = $4;

-- name: MarkTriageSessionItemError :exec
UPDATE triage_session_items
SET
    last_error_code = $5,
    last_error_message = $6,
    updated_at = $7
WHERE organization_id = $1
  AND project_id = $2
  AND session_id = $3
  AND work_item_id = $4;

-- name: ListTriageSessionItems :many
SELECT
    organization_id,
    project_id,
    session_id,
    work_item_id,
    bucket_key,
    bucket_label,
    bucket_order,
    item_order,
    ai_summary,
    ai_recommendation,
    ai_rationale,
    ai_target_project_id,
    staged_action,
    staged_target_project_id,
    staged_priority,
    staged_note,
    decision_origin,
    applied_at,
    last_error_code,
    last_error_message,
    updated_at
FROM triage_session_items
WHERE organization_id = $1
  AND project_id = $2
  AND session_id = $3
ORDER BY bucket_order ASC, bucket_key ASC, item_order ASC, work_item_id ASC
LIMIT $4;

-- name: ListTriageSessionItemsPage :many
SELECT
    organization_id,
    project_id,
    session_id,
    work_item_id,
    bucket_key,
    bucket_label,
    bucket_order,
    item_order,
    ai_summary,
    ai_recommendation,
    ai_rationale,
    ai_target_project_id,
    staged_action,
    staged_target_project_id,
    staged_priority,
    staged_note,
    decision_origin,
    applied_at,
    last_error_code,
    last_error_message,
    updated_at
FROM triage_session_items
WHERE organization_id = $1
  AND project_id = $2
  AND session_id = $3
  AND (sqlc.narg(bucket_key)::text IS NULL OR bucket_key = sqlc.narg(bucket_key)::text)
  AND (
      NOT sqlc.arg(has_cursor)::boolean
      OR (bucket_order, bucket_key, item_order, work_item_id) > (
          sqlc.arg(cursor_bucket_order)::integer,
          sqlc.arg(cursor_bucket_key)::text,
          sqlc.arg(cursor_item_order)::integer,
          sqlc.arg(cursor_work_item_id)::text
      )
  )
ORDER BY bucket_order ASC, bucket_key ASC, item_order ASC, work_item_id ASC
LIMIT $4;

-- name: ListTriageApplyCandidates :many
SELECT
    i.organization_id,
    i.project_id,
    i.session_id,
    i.work_item_id,
    i.bucket_key,
    i.bucket_label,
    i.bucket_order,
    i.item_order,
    i.ai_summary,
    i.ai_recommendation,
    i.ai_rationale,
    i.ai_target_project_id,
    i.staged_action,
    i.staged_target_project_id,
    i.staged_priority,
    i.staged_note,
    i.decision_origin,
    i.applied_at,
    i.last_error_code,
    i.last_error_message,
    i.updated_at,
    COALESCE(issue.native_id, '')::text AS issue_native_id,
    issue.number AS issue_number,
    issue.workflow_state_name AS issue_workflow_state_name,
    issue.revision AS issue_revision,
    COUNT(*) OVER()::int AS total_matching
FROM triage_session_items i
LEFT JOIN issues issue
    ON issue.organization_id = i.organization_id
   AND issue.project_id = i.project_id
   AND issue.native_id = i.work_item_id
WHERE i.organization_id = $1
  AND i.project_id = $2
  AND i.session_id = $3
  AND i.applied_at IS NULL
  AND i.staged_action <> 'none'
  AND COALESCE(issue.workflow_state_name, 'Backlog') = 'Backlog'
  AND (sqlc.arg(bucket_key)::text = '' OR i.bucket_key = sqlc.arg(bucket_key)::text)
  AND (NOT sqlc.arg(retry_failed_only)::boolean OR i.last_error_code <> '')
  AND (cardinality(sqlc.arg(work_item_ids)::text[]) = 0 OR i.work_item_id = ANY(sqlc.arg(work_item_ids)::text[]))
ORDER BY i.bucket_order ASC, i.bucket_key ASC, i.item_order ASC, i.work_item_id ASC
LIMIT $4;
