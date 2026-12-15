-- name: InsertRemoteCheckJob :one
INSERT INTO remote_check_jobs (
    organization_id, project_id, job_id, idempotency_key, work_item_id,
    head_sha, base_sha, git_ref, command,
    required_capability, required_os, required_arch,
    status, requested_by_runner_id, max_attempts, created_at, updated_at
) VALUES (
    $1, $2, $3, $4, $5,
    $6, $7, $8, $9,
    $10, $11, $12,
    'queued', $13, $14, $15, $15
)
ON CONFLICT (organization_id, project_id, idempotency_key) DO NOTHING
RETURNING *;

-- name: GetRemoteCheckJob :one
SELECT * FROM remote_check_jobs
WHERE organization_id = $1 AND project_id = $2 AND job_id = $3;

-- name: GetRemoteCheckJobByIdempotencyKey :one
SELECT * FROM remote_check_jobs
WHERE organization_id = $1 AND project_id = $2 AND idempotency_key = $3;

-- name: FindPassingRemoteCheckJob :one
SELECT * FROM remote_check_jobs
WHERE organization_id = $1
  AND project_id = $2
  AND head_sha = $3
  AND command = $4
  AND status = 'completed'
  AND exit_code = 0
  AND sqlc.arg(required_os)::text <> ''
  AND runner_os = sqlc.arg(required_os)::text
  AND sqlc.arg(required_arch)::text <> ''
  AND runner_arch = sqlc.arg(required_arch)::text
  AND (sqlc.arg(required_go_version)::text = '' OR go_version = sqlc.arg(required_go_version)::text)
ORDER BY finished_at DESC, job_id DESC
LIMIT 1;

-- name: LockOrgRemoteCheckJobs :exec
SELECT pg_advisory_xact_lock(hashtext('remote_check_jobs:' || sqlc.arg(organization_id)::text));

-- name: ExpireExhaustedRemoteCheckJobs :exec
UPDATE remote_check_jobs
SET status = 'failed',
    failure_attribution = 'instance',
    lease_expires_at = NULL,
    finished_at = sqlc.arg(now)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE organization_id = $1
  AND project_id = $2
  AND status = 'running'
  AND lease_expires_at IS NOT NULL
  AND lease_expires_at <= sqlc.arg(now)::timestamptz
  AND attempt >= max_attempts;

-- name: CountOrgRunningRemoteCheckJobs :one
SELECT count(*)::bigint FROM remote_check_jobs
WHERE organization_id = $1
  AND status = 'running'
  AND (lease_expires_at IS NULL OR lease_expires_at > sqlc.arg(now)::timestamptz);

-- name: CountClaimableRemoteCheckJobs :one
SELECT count(*)::bigint FROM (
    SELECT 1
    FROM remote_check_jobs
    WHERE organization_id = $1
      AND project_id = $2
      AND (
          status = 'queued'
          OR (status = 'running' AND lease_expires_at IS NOT NULL AND lease_expires_at <= sqlc.arg(now)::timestamptz)
      )
      AND attempt < max_attempts
      AND (required_os = '' OR sqlc.arg(runner_os)::text = '' OR required_os = sqlc.arg(runner_os)::text)
    LIMIT sqlc.arg(max_count)::integer
) AS claimable;

-- name: QueuedRemoteCheckJobSummary :one
SELECT
    count(*)::bigint AS queued_count,
    min(created_at)::timestamptz AS oldest_created_at
FROM (
    SELECT created_at
    FROM remote_check_jobs
    WHERE organization_id = $1
      AND project_id = $2
      AND (
          status = 'queued'
          OR (status = 'running' AND lease_expires_at IS NOT NULL AND lease_expires_at <= sqlc.arg(now)::timestamptz)
      )
      AND attempt < max_attempts
    ORDER BY created_at ASC, job_id ASC
    LIMIT sqlc.arg(max_count)::integer
) AS claimable
HAVING count(*) > 0;

-- name: ClaimNextRemoteCheckJob :one
WITH candidate AS (
    SELECT r.organization_id, r.project_id, r.job_id
    FROM remote_check_jobs r
    WHERE r.organization_id = $1
      AND r.project_id = $2
      AND (
          r.status = 'queued'
          OR (r.status = 'running' AND r.lease_expires_at IS NOT NULL AND r.lease_expires_at <= sqlc.arg(now)::timestamptz)
      )
      AND r.attempt < r.max_attempts
      AND (r.required_os = '' OR r.required_os = sqlc.arg(runner_os)::text)
      AND (r.required_arch = '' OR r.required_arch = sqlc.arg(runner_arch)::text)
      AND (r.required_capability = '' OR r.required_capability = ANY(sqlc.arg(capabilities)::text[]))
    ORDER BY r.created_at ASC, r.job_id ASC
    LIMIT 1
    FOR UPDATE SKIP LOCKED
)
UPDATE remote_check_jobs
SET status = 'running',
    claimed_by_runner_id = sqlc.arg(runner_id)::text,
    lease_token = sqlc.arg(lease_token)::text,
    lease_expires_at = sqlc.arg(lease_expires_at)::timestamptz,
    attempt = remote_check_jobs.attempt + 1,
    output_summary = '',
    output_truncated = false,
    output_bytes = 0,
    started_at = COALESCE(remote_check_jobs.started_at, sqlc.arg(now)::timestamptz),
    updated_at = sqlc.arg(now)::timestamptz
FROM candidate
WHERE remote_check_jobs.organization_id = candidate.organization_id
  AND remote_check_jobs.project_id = candidate.project_id
  AND remote_check_jobs.job_id = candidate.job_id
RETURNING remote_check_jobs.*;

-- name: RenewRemoteCheckJobLease :one
UPDATE remote_check_jobs
SET lease_expires_at = sqlc.arg(lease_expires_at)::timestamptz,
    output_summary = CASE
        WHEN sqlc.arg(output_summary)::text <> '' THEN sqlc.arg(output_summary)::text
        ELSE output_summary
    END,
    output_truncated = CASE
        WHEN sqlc.arg(output_summary)::text <> '' THEN sqlc.arg(output_truncated)::boolean
        ELSE output_truncated
    END,
    output_bytes = CASE
        WHEN sqlc.arg(output_bytes)::bigint > output_bytes THEN sqlc.arg(output_bytes)::bigint
        ELSE output_bytes
    END,
    updated_at = sqlc.arg(now)::timestamptz
WHERE organization_id = $1
  AND project_id = $2
  AND job_id = $3
  AND status = 'running'
  AND claimed_by_runner_id = sqlc.arg(runner_id)::text
  AND lease_token = sqlc.arg(lease_token)::text
RETURNING *;

-- name: CompleteRemoteCheckJob :one
UPDATE remote_check_jobs
SET status = CASE
        WHEN sqlc.arg(failure_attribution)::text = 'instance' AND attempt < max_attempts THEN 'queued'
        WHEN sqlc.arg(exit_code)::integer = 0 AND sqlc.arg(failure_attribution)::text = '' THEN 'completed'
        ELSE 'failed'
    END,
    claimed_by_runner_id = CASE
        WHEN sqlc.arg(failure_attribution)::text = 'instance' AND attempt < max_attempts THEN ''
        ELSE claimed_by_runner_id
    END,
    lease_token = CASE
        WHEN sqlc.arg(failure_attribution)::text = 'instance' AND attempt < max_attempts THEN ''
        ELSE lease_token
    END,
    lease_expires_at = NULL,
    exit_code = sqlc.arg(exit_code)::integer,
    output_summary = sqlc.arg(output_summary)::text,
    output_truncated = sqlc.arg(output_truncated)::boolean,
    artifact_id = sqlc.arg(artifact_id)::text,
    runner_os = sqlc.arg(runner_os)::text,
    runner_arch = sqlc.arg(runner_arch)::text,
    go_version = sqlc.arg(go_version)::text,
    failure_attribution = sqlc.arg(failure_attribution)::text,
    finished_at = CASE
        WHEN sqlc.arg(failure_attribution)::text = 'instance' AND attempt < max_attempts THEN NULL
        ELSE sqlc.arg(now)::timestamptz
    END,
    updated_at = sqlc.arg(now)::timestamptz
WHERE organization_id = $1
  AND project_id = $2
  AND job_id = $3
  AND status = 'running'
  AND claimed_by_runner_id = sqlc.arg(runner_id)::text
  AND lease_token = sqlc.arg(lease_token)::text
RETURNING *;

-- name: CancelRemoteCheckJob :one
UPDATE remote_check_jobs
SET status = 'cancelled',
    lease_expires_at = NULL,
    finished_at = COALESCE(finished_at, sqlc.arg(now)::timestamptz),
    updated_at = sqlc.arg(now)::timestamptz
WHERE organization_id = $1
  AND project_id = $2
  AND job_id = $3
  AND status IN ('queued', 'running')
RETURNING *;

-- name: ListRemoteCheckRunners :many
SELECT DISTINCT r.runner_id::text AS claimed_by_runner_id
FROM unnest(sqlc.arg(runner_ids)::text[]) AS r(runner_id)
WHERE r.runner_id <> ''
  AND EXISTS (
      SELECT 1
      FROM remote_check_jobs j
      WHERE j.organization_id = $1
        AND j.claimed_by_runner_id = r.runner_id
        AND j.claimed_by_runner_id <> ''
        AND (
            j.status = 'running'
            OR (j.status IN ('completed', 'failed') AND j.failure_attribution <> 'instance')
        )
  );

-- name: SummarizeRemoteCheckJobs :one
WITH window_jobs AS (
    SELECT
        status,
        failure_attribution,
        created_at,
        started_at,
        finished_at
    FROM remote_check_jobs
    WHERE organization_id = $1
      AND project_id = $2
      AND created_at >= sqlc.arg(since)::timestamptz
      AND created_at <= sqlc.arg(until)::timestamptz
    ORDER BY created_at DESC, job_id DESC
    LIMIT sqlc.arg(max_rows)::integer
)
SELECT
    count(*)::bigint AS total_jobs,
    count(*) FILTER (WHERE status = 'queued')::bigint AS queued_jobs,
    count(*) FILTER (WHERE status = 'running')::bigint AS running_jobs,
    count(*) FILTER (WHERE status = 'completed')::bigint AS succeeded_jobs,
    count(*) FILTER (WHERE status = 'failed')::bigint AS failed_jobs,
    count(*) FILTER (WHERE status = 'cancelled')::bigint AS cancelled_jobs,
    count(*) FILTER (WHERE status = 'failed' AND failure_attribution = 'source')::bigint AS failed_source_jobs,
    count(*) FILTER (WHERE status = 'failed' AND failure_attribution = 'instance')::bigint AS failed_instance_jobs,
    count(*) FILTER (WHERE status = 'failed' AND failure_attribution = '')::bigint AS failed_other_jobs,
    count(*) FILTER (WHERE started_at IS NOT NULL)::bigint AS claimed_jobs,
    count(*) FILTER (WHERE started_at IS NOT NULL AND finished_at IS NOT NULL)::bigint AS finished_jobs,
    COALESCE(percentile_cont(0.5) WITHIN GROUP (ORDER BY GREATEST(0::double precision, EXTRACT(EPOCH FROM (started_at - created_at))::double precision)) FILTER (WHERE started_at IS NOT NULL), 0)::double precision AS queue_wait_p50_seconds,
    COALESCE(percentile_cont(0.9) WITHIN GROUP (ORDER BY GREATEST(0::double precision, EXTRACT(EPOCH FROM (started_at - created_at))::double precision)) FILTER (WHERE started_at IS NOT NULL), 0)::double precision AS queue_wait_p90_seconds,
    COALESCE(percentile_cont(0.5) WITHIN GROUP (ORDER BY GREATEST(0::double precision, EXTRACT(EPOCH FROM (finished_at - started_at))::double precision)) FILTER (WHERE started_at IS NOT NULL AND finished_at IS NOT NULL), 0)::double precision AS run_duration_p50_seconds,
    COALESCE(percentile_cont(0.9) WITHIN GROUP (ORDER BY GREATEST(0::double precision, EXTRACT(EPOCH FROM (finished_at - started_at))::double precision)) FILTER (WHERE started_at IS NOT NULL AND finished_at IS NOT NULL), 0)::double precision AS run_duration_p90_seconds,
    (COALESCE(SUM(GREATEST(0::double precision, EXTRACT(EPOCH FROM (finished_at - started_at))::double precision)) FILTER (WHERE started_at IS NOT NULL AND finished_at IS NOT NULL), 0) / 60.0)::double precision AS sprite_active_minutes
FROM window_jobs;
