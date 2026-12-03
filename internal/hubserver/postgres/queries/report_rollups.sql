-- name: UpsertReportShippedRollup :exec
WITH counts AS (
    SELECT
        count(*) FILTER (WHERE c.landed_at >= sqlc.arg(cutoff_1h)::timestamptz)::integer AS shipped_1h,
        count(*) FILTER (WHERE c.landed_at >= sqlc.arg(cutoff_4h)::timestamptz)::integer AS shipped_4h,
        count(*)::integer AS shipped_24h
    FROM change_requests c
    JOIN change_versions v
      ON v.organization_id = c.organization_id
     AND v.change_id = c.id
     AND v.id = c.landed_version_id
    WHERE c.organization_id = sqlc.arg(organization_id)
      AND c.project_id = sqlc.arg(project_id)
      AND c.landed_at >= sqlc.arg(cutoff_24h)::timestamptz
      AND c.landed_at < sqlc.arg(refreshed_at)::timestamptz
      AND c.landed_head_sha = v.head_sha
      AND c.landed_merge_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'
)
INSERT INTO report_shipped_rollups (
    organization_id,
    project_id,
    shipped_1h,
    shipped_4h,
    shipped_24h,
    refreshed_at
)
SELECT
    sqlc.arg(organization_id),
    sqlc.arg(project_id),
    counts.shipped_1h,
    counts.shipped_4h,
    counts.shipped_24h,
    sqlc.arg(refreshed_at)
FROM counts
ON CONFLICT (organization_id, project_id) DO UPDATE SET
    shipped_1h = EXCLUDED.shipped_1h,
    shipped_4h = EXCLUDED.shipped_4h,
    shipped_24h = EXCLUDED.shipped_24h,
    refreshed_at = EXCLUDED.refreshed_at
WHERE report_shipped_rollups.refreshed_at <= EXCLUDED.refreshed_at;

-- name: ListReportShippedRollups :many
SELECT project_id, shipped_1h, shipped_4h, shipped_24h, refreshed_at
FROM report_shipped_rollups
WHERE organization_id = sqlc.arg(organization_id)
  AND project_id = ANY(sqlc.arg(project_ids)::text[])
ORDER BY project_id;

-- name: ListActiveReportProjects :many
SELECT id
FROM projects
WHERE organization_id = sqlc.arg(organization_id)
  AND deleted_at IS NULL
ORDER BY id
LIMIT sqlc.arg(row_limit);
