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

-- name: ListActiveReportProjectMeta :many
SELECT id, created_at
FROM projects
WHERE organization_id = sqlc.arg(organization_id)
  AND deleted_at IS NULL
ORDER BY id
LIMIT sqlc.arg(row_limit);

-- name: ListReportRollupCoverage :many
SELECT project_id, covered_from, covered_to, refreshed_at
FROM report_rollup_coverage
WHERE organization_id = sqlc.arg(organization_id)
  AND project_id = ANY(sqlc.arg(project_ids)::text[])
ORDER BY project_id;

-- name: LockReportRollupCoverage :one
SELECT project_id, covered_from, covered_to, refreshed_at
FROM report_rollup_coverage
WHERE organization_id = sqlc.arg(organization_id)
  AND project_id = sqlc.arg(project_id)
FOR UPDATE SKIP LOCKED;

-- name: UpsertReportRollupCoverage :exec
INSERT INTO report_rollup_coverage (
    organization_id,
    project_id,
    covered_from,
    covered_to,
    refreshed_at
)
VALUES (
    sqlc.arg(organization_id),
    sqlc.arg(project_id),
    sqlc.arg(covered_from),
    sqlc.arg(covered_to),
    sqlc.arg(refreshed_at)
)
ON CONFLICT (organization_id, project_id) DO UPDATE SET
    covered_from = LEAST(report_rollup_coverage.covered_from, EXCLUDED.covered_from),
    covered_to = GREATEST(report_rollup_coverage.covered_to, EXCLUDED.covered_to),
    refreshed_at = GREATEST(report_rollup_coverage.refreshed_at, EXCLUDED.refreshed_at);

-- name: DeleteReportHourlyRollupsRange :exec
DELETE FROM report_hourly_rollups
WHERE organization_id = sqlc.arg(organization_id)
  AND project_id = sqlc.arg(project_id)
  AND bucket_start >= sqlc.arg(range_from)
  AND bucket_start < sqlc.arg(range_to);

-- name: InsertReportHourlyRollup :exec
INSERT INTO report_hourly_rollups (
    organization_id, project_id, bucket_start,
    filed_count, filed_people, filed_agents, filed_automation, filed_unknown,
    completed_count, cancelled_count, changes_landed,
    worked_count, reworked_count,
    failed_attempts, failed_infra, failed_issue,
    tokens, input_tokens, cached_tokens,
    cost_micros, usage_complete, completion_cost_micros, completion_cost_complete,
    cycle_seconds_sum, cycle_seconds_count,
    cycle_b0, cycle_b1, cycle_b2, cycle_b3,
    cycle_b4, cycle_b5, cycle_b6, cycle_b7,
    cycle_b8, cycle_b9, cycle_b10, cycle_b11,
    cycle_b12, cycle_b13, cycle_b14, cycle_b15,
    refreshed_at
)
VALUES (
    $1, $2, $3,
    $4, $5, $6, $7, $8,
    $9, $10, $11,
    $12, $13,
    $14, $15, $16,
    $17, $18, $19,
    $20, $21, $22, $23,
    $24, $25,
    $26, $27, $28, $29,
    $30, $31, $32, $33,
    $34, $35, $36, $37,
    $38, $39, $40, $41,
    $42
);

-- name: DeleteReportHourlyActorsRange :exec
DELETE FROM report_hourly_actors
WHERE organization_id = sqlc.arg(organization_id)
  AND project_id = sqlc.arg(project_id)
  AND bucket_start >= sqlc.arg(range_from)
  AND bucket_start < sqlc.arg(range_to);

-- name: InsertReportHourlyActor :exec
INSERT INTO report_hourly_actors (
    organization_id, project_id, bucket_start, actor_kind, actor_id, actor_name, completed_count
)
VALUES ($1, $2, $3, $4, $5, $6, $7);

-- name: QueryReportWindowRollups :many
SELECT
    project_id,
    (sqlc.arg(origin_at)::timestamptz + (floor(extract(epoch FROM (bucket_start - sqlc.arg(origin_at)::timestamptz)) / sqlc.arg(bucket_seconds)::double precision) * sqlc.arg(bucket_seconds)::double precision) * interval '1 second')::timestamptz AS bucket_start,
    sum(filed_count)::integer AS filed_count,
    sum(filed_people)::integer AS filed_people,
    sum(filed_agents)::integer AS filed_agents,
    sum(filed_automation)::integer AS filed_automation,
    sum(filed_unknown)::integer AS filed_unknown,
    sum(completed_count)::integer AS completed_count,
    sum(cancelled_count)::integer AS cancelled_count,
    sum(changes_landed)::integer AS changes_landed,
    sum(worked_count)::integer AS worked_count,
    sum(reworked_count)::integer AS reworked_count,
    sum(failed_attempts)::integer AS failed_attempts,
    sum(failed_infra)::integer AS failed_infra,
    sum(failed_issue)::integer AS failed_issue,
    sum(tokens)::bigint AS tokens,
    sum(input_tokens)::bigint AS input_tokens,
    sum(cached_tokens)::bigint AS cached_tokens,
    sum(cost_micros)::bigint AS cost_micros,
    bool_and(usage_complete)::boolean AS usage_complete,
    sum(completion_cost_micros)::bigint AS completion_cost_micros,
    bool_and(completion_cost_complete)::boolean AS completion_cost_complete,
    sum(cycle_seconds_sum)::double precision AS cycle_seconds_sum,
    sum(cycle_seconds_count)::integer AS cycle_seconds_count,
    sum(cycle_b0)::integer AS cycle_b0,
    sum(cycle_b1)::integer AS cycle_b1,
    sum(cycle_b2)::integer AS cycle_b2,
    sum(cycle_b3)::integer AS cycle_b3,
    sum(cycle_b4)::integer AS cycle_b4,
    sum(cycle_b5)::integer AS cycle_b5,
    sum(cycle_b6)::integer AS cycle_b6,
    sum(cycle_b7)::integer AS cycle_b7,
    sum(cycle_b8)::integer AS cycle_b8,
    sum(cycle_b9)::integer AS cycle_b9,
    sum(cycle_b10)::integer AS cycle_b10,
    sum(cycle_b11)::integer AS cycle_b11,
    sum(cycle_b12)::integer AS cycle_b12,
    sum(cycle_b13)::integer AS cycle_b13,
    sum(cycle_b14)::integer AS cycle_b14,
    sum(cycle_b15)::integer AS cycle_b15
FROM report_hourly_rollups
WHERE organization_id = sqlc.arg(organization_id)
  AND project_id = ANY(sqlc.arg(project_ids)::text[])
  AND bucket_start >= sqlc.arg(range_from)
  AND bucket_start < sqlc.arg(range_to)
GROUP BY project_id, 2
ORDER BY project_id, 2;

-- name: QueryReportHourlyActorsSummary :many
SELECT
    actor_kind,
    actor_id,
    coalesce((array_agg(actor_name ORDER BY bucket_start DESC) FILTER (WHERE actor_name <> ''))[1], '')::text AS actor_name,
    coalesce(sum(completed_count) FILTER (WHERE bucket_start >= sqlc.arg(split_at)), 0)::integer AS current_count,
    coalesce(sum(completed_count) FILTER (WHERE bucket_start < sqlc.arg(split_at)), 0)::integer AS previous_count
FROM report_hourly_actors
WHERE organization_id = sqlc.arg(organization_id)
  AND project_id = ANY(sqlc.arg(project_ids)::text[])
  AND bucket_start >= sqlc.arg(range_from)
  AND bucket_start < sqlc.arg(range_to)
GROUP BY actor_kind, actor_id
ORDER BY actor_kind, actor_id;

-- name: ListActivityTypicalRollups :many
SELECT project_id, lane_name, sample_count, seconds_sum, p50_seconds, p90_seconds, partial, refreshed_at
FROM report_activity_typical_rollups
WHERE organization_id = sqlc.arg(organization_id)
  AND project_id = ANY(sqlc.arg(project_ids)::text[])
  AND window_days = sqlc.arg(window_days)
ORDER BY project_id, lane_name;

-- name: DeleteActivityTypicalRollups :exec
DELETE FROM report_activity_typical_rollups
WHERE organization_id = sqlc.arg(organization_id)
  AND project_id = sqlc.arg(project_id)
  AND window_days = sqlc.arg(window_days);

-- name: InsertActivityTypicalRollup :exec
INSERT INTO report_activity_typical_rollups (
    organization_id, project_id, window_days, lane_name,
    sample_count, seconds_sum, p50_seconds, p90_seconds, partial, refreshed_at
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10);
