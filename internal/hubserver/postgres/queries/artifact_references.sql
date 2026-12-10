-- name: ArtifactReferenceGet :one
SELECT * FROM artifact_references
WHERE organization_id=sqlc.arg(organization_id) AND project_id=sqlc.arg(project_id) AND work_item_id=sqlc.arg(work_item_id)
AND artifact_id=sqlc.arg(artifact_id) AND revision=sqlc.arg(revision);

-- name: ArtifactReferenceInsert :one
INSERT INTO artifact_references (organization_id,project_id,work_item_id,service_id,artifact_id,revision,manifest_id,schema_version,run_id,attempt_id,version_id,sha256,kind,state,availability,bytes,objects,expires_at,observed_at)
VALUES (sqlc.arg(organization_id),sqlc.arg(project_id),sqlc.arg(work_item_id),sqlc.arg(service_id),sqlc.arg(artifact_id),sqlc.arg(revision),sqlc.arg(manifest_id),sqlc.arg(schema_version),sqlc.arg(run_id),sqlc.arg(attempt_id),sqlc.arg(version_id),sqlc.arg(sha256),sqlc.arg(kind),sqlc.arg(state),sqlc.arg(availability),sqlc.arg(bytes),sqlc.arg(objects),sqlc.arg(expires_at),sqlc.arg(observed_at))
ON CONFLICT (organization_id,project_id,artifact_id,revision) DO NOTHING RETURNING *;

-- name: ArtifactReferenceListLatest :many
SELECT organization_id,project_id,work_item_id,service_id,artifact_id,revision,manifest_id,schema_version,run_id,attempt_id,version_id,sha256,kind,state,availability,bytes,objects,expires_at,observed_at
FROM (
    SELECT latest.*,row_number() OVER (PARTITION BY latest.service_id ORDER BY latest.artifact_id) AS service_rank
    FROM (
        SELECT r.*,row_number() OVER (PARTITION BY r.artifact_id ORDER BY r.revision DESC) AS artifact_revision_rank
        FROM artifact_references r
        WHERE r.organization_id=sqlc.arg(organization_id) AND r.project_id=sqlc.arg(project_id) AND r.work_item_id=sqlc.arg(work_item_id)
    ) latest
    WHERE latest.artifact_revision_rank=1
    ORDER BY service_rank, latest.artifact_id
    LIMIT sqlc.arg(page_limit)
) fair
ORDER BY artifact_id;

-- name: ArtifactReferenceListLatestByAttempt :many
SELECT organization_id,project_id,work_item_id,service_id,artifact_id,revision,manifest_id,schema_version,run_id,attempt_id,version_id,sha256,kind,state,availability,bytes,objects,expires_at,observed_at
FROM (
    SELECT latest.*,row_number() OVER (PARTITION BY latest.service_id, latest.kind ORDER BY latest.artifact_id) AS service_kind_rank
    FROM (
        SELECT r.*,row_number() OVER (PARTITION BY r.artifact_id ORDER BY r.revision DESC) AS artifact_revision_rank
        FROM artifact_references r
        WHERE r.organization_id=sqlc.arg(organization_id) AND r.project_id=sqlc.arg(project_id) AND r.work_item_id=sqlc.arg(work_item_id) AND r.attempt_id=sqlc.arg(attempt_id) AND r.version_id=''
    ) latest
    WHERE latest.artifact_revision_rank=1
    ORDER BY service_kind_rank, latest.artifact_id
    LIMIT sqlc.arg(page_limit)
) fair
ORDER BY artifact_id;

-- name: ArtifactVersionAttemptMatches :one
SELECT EXISTS (
    SELECT 1 FROM change_versions v
    JOIN change_requests c ON c.organization_id=v.organization_id AND c.id=v.change_id
    WHERE v.organization_id=sqlc.arg(organization_id) AND c.project_id=sqlc.arg(project_id)
    AND v.id=sqlc.arg(version_id) AND v.attempt_id=sqlc.arg(attempt_id)
);

-- name: ArtifactAttemptPendingUploads :many
SELECT u.organization_id, u.project_id, u.work_item_id, u.run_id, u.attempt_id, u.service_id, u.id AS artifact_id, u.kind, u.state
FROM artifact_services s
JOIN artifact_catalog_uploads u
  ON u.organization_id=s.organization_id
 AND u.project_id=s.project_id
 AND u.service_id=s.id
 AND u.idempotency_key IN (sqlc.arg(attempt_id)::text || ':log', sqlc.arg(attempt_id)::text || ':diff')
 AND u.kind IN ('log','diff')
 AND u.idempotency_key=sqlc.arg(attempt_id)::text || ':' || u.kind
WHERE s.organization_id=sqlc.arg(organization_id)
  AND s.project_id=sqlc.arg(project_id)
  AND u.work_item_id=sqlc.arg(work_item_id)
  AND u.attempt_id=sqlc.arg(attempt_id)
  AND u.version_id=''
  AND u.state<>'deleted'
UNION ALL
SELECT a.organization_id, a.project_id, a.work_item_id, a.run_id, a.attempt_id, a.service_id, ''::text AS artifact_id, a.kind, 'authorized'::text AS state
FROM artifact_upload_authorizations a
WHERE a.organization_id=sqlc.arg(organization_id)
  AND a.project_id=sqlc.arg(project_id)
  AND a.work_item_id=sqlc.arg(work_item_id)
  AND a.attempt_id=sqlc.arg(attempt_id)
  AND a.kind IN ('log','diff')
  AND a.idempotency_key=sqlc.arg(attempt_id)::text || ':' || a.kind
  AND a.expires_at>sqlc.arg(now)::timestamptz
ORDER BY service_id, kind, artifact_id
LIMIT sqlc.arg(page_limit);
