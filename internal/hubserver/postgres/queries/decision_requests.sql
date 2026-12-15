-- name: UpsertWorkItemDecisionRequest :exec
INSERT INTO work_item_decision_requests (
    organization_id,
    project_id,
    work_item_id,
    summary,
    question,
    custom_allowed,
    requested_by_kind,
    requested_by_principal_id,
    requested_by_display_name,
    source_lane,
    attempt_id,
    requested_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
ON CONFLICT (organization_id, project_id, work_item_id) DO UPDATE SET
    summary = EXCLUDED.summary,
    question = EXCLUDED.question,
    custom_allowed = EXCLUDED.custom_allowed,
    requested_by_kind = EXCLUDED.requested_by_kind,
    requested_by_principal_id = EXCLUDED.requested_by_principal_id,
    requested_by_display_name = EXCLUDED.requested_by_display_name,
    source_lane = EXCLUDED.source_lane,
    attempt_id = EXCLUDED.attempt_id,
    requested_at = EXCLUDED.requested_at;

-- name: DeleteWorkItemDecisionOptions :exec
DELETE FROM work_item_decision_options
WHERE organization_id = $1
  AND project_id = $2
  AND work_item_id = $3;

-- name: InsertWorkItemDecisionOption :exec
INSERT INTO work_item_decision_options (
    organization_id,
    project_id,
    work_item_id,
    position,
    label,
    consequence,
    target_state,
    recommended
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: GetWorkItemDecisionRequest :one
SELECT
    organization_id,
    project_id,
    work_item_id,
    summary,
    question,
    custom_allowed,
    requested_by_kind,
    requested_by_principal_id,
    requested_by_display_name,
    source_lane,
    attempt_id,
    requested_at
FROM work_item_decision_requests
WHERE organization_id = $1
  AND project_id = $2
  AND work_item_id = $3;

-- name: ListWorkItemDecisionOptions :many
SELECT
    position,
    label,
    consequence,
    target_state,
    recommended
FROM work_item_decision_options
WHERE organization_id = $1
  AND project_id = $2
  AND work_item_id = $3
ORDER BY position ASC;

-- name: DeleteWorkItemDecisionRequest :exec
DELETE FROM work_item_decision_requests
WHERE organization_id = $1
  AND project_id = $2
  AND work_item_id = $3;
