package postgres

import (
	"context"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
)

const archiveRetirementEligible = `NOT c.customer_owned AND c.collaboration_bytes IN (0,c.compressed_size)
 AND NOT EXISTS (SELECT 1 FROM archive_object_owners o WHERE o.organization_id=$1 AND o.archive_id=c.id)
 AND NOT EXISTS (SELECT 1 FROM conversation_content_objects o WHERE o.organization_id=$1 AND o.archive_id=c.id)
 AND NOT EXISTS (SELECT 1 FROM conversation_content_objects o WHERE o.organization_id=$1 AND o.object_key=c.key)
 AND NOT EXISTS (SELECT 1 FROM attempt_diffs o WHERE o.organization_id=$1 AND o.archive_id=c.id)
 AND NOT EXISTS (SELECT 1 FROM team_thread_posts o WHERE o.organization_id=$1 AND o.body_archive_id=c.id)
 AND NOT EXISTS (SELECT 1 FROM hub_uncertain_content_objects o WHERE o.organization_id=$1 AND o.object_key=c.key)
 AND NOT (` + externalAttachmentObjectReferenced + `)`

const archiveRetirementColumns = `a.id,a.object_key AS key,a.compressed_size,a.collaboration_bytes,a.customer_owned`

const archiveRetirementProtected = `EXISTS (SELECT 1 FROM hub_uncertain_content_objects o WHERE o.organization_id=$1 AND o.object_key=c.key)`

const classifyArchiveCandidatesSQL = `SELECT c.id,c.key,` + archiveRetirementProtected + `,` + archiveRetirementEligible + ` FROM (
 SELECT ` + archiveRetirementColumns + ` FROM archive_objects a WHERE a.organization_id=$1 AND a.object_key = ANY($2::text[])
) c ORDER BY c.id`

const retireArchiveObjectsSQL = `WITH locked AS MATERIALIZED (
 SELECT ` + archiveRetirementColumns + ` FROM archive_objects a WHERE a.organization_id=$1 AND a.id = ANY($2::text[]) ORDER BY a.id FOR UPDATE
), eligible AS MATERIALIZED (
 SELECT c.id,c.collaboration_bytes FROM locked c WHERE ` + archiveRetirementEligible + `
), removed AS (
 DELETE FROM archive_objects a USING eligible e WHERE a.organization_id=$1 AND a.id=e.id RETURNING e.id,e.collaboration_bytes
)
SELECT ARRAY(SELECT id FROM removed ORDER BY id),COALESCE((SELECT sum(collaboration_bytes) FROM removed),0)::bigint`

const consumeArchiveCandidatesSQL = `WITH picked AS (
 SELECT object_key FROM archive_retirement_candidates WHERE organization_id=$1 AND object_key = ANY($2::text[]) AND recorded_at<=$3 ORDER BY object_key FOR UPDATE SKIP LOCKED
), consumed AS (
 DELETE FROM archive_retirement_candidates c USING picked p WHERE c.organization_id=$1 AND c.object_key=p.object_key RETURNING c.object_key
)
SELECT ARRAY(SELECT object_key FROM consumed ORDER BY object_key)`

func (s *session) RetireArchiveCandidates(ctx context.Context, now, before time.Time, limit int) (artifactstore.ArchiveRetirement, error) {
	if s.readOnly || limit <= 0 || limit > attachment.ReferenceBatchSize || now.IsZero() || before.IsZero() || before.After(now) {
		return artifactstore.ArchiveRetirement{}, corestore.ErrInvalidPage
	}
	var keys []string
	if err := s.db.QueryRow(ctx, `SELECT ARRAY(SELECT object_key FROM archive_retirement_candidates WHERE organization_id=$1 AND recorded_at<=$2 ORDER BY recorded_at,object_key LIMIT $3)`, s.organization, before.UTC(), limit).Scan(&keys); err != nil {
		return artifactstore.ArchiveRetirement{}, mapError(ctx, err)
	}
	result := artifactstore.ArchiveRetirement{Examined: len(keys), Complete: len(keys) < limit}
	if len(keys) == 0 {
		return result, nil
	}
	rows, err := s.db.Query(ctx, classifyArchiveCandidatesSQL, s.organization, keys)
	if err != nil {
		return artifactstore.ArchiveRetirement{}, mapError(ctx, err)
	}
	eligible, protected := map[string][]string{}, map[string]bool{}
	for rows.Next() {
		var id, key string
		var uncertain, retirable bool
		if err := rows.Scan(&id, &key, &uncertain, &retirable); err != nil {
			rows.Close()
			return artifactstore.ArchiveRetirement{}, mapError(ctx, err)
		}
		if retirable {
			eligible[key] = append(eligible[key], id)
		} else if uncertain {
			protected[key] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return artifactstore.ArchiveRetirement{}, mapError(ctx, err)
	}
	if len(eligible) > 0 {
		if err := s.LockArchiveAccounting(ctx); err != nil {
			return artifactstore.ArchiveRetirement{}, err
		}
	}
	var consumed []string
	if err := s.db.QueryRow(ctx, consumeArchiveCandidatesSQL, s.organization, keys, before.UTC()).Scan(&consumed); err != nil {
		return artifactstore.ArchiveRetirement{}, mapError(ctx, err)
	}
	var ids, deferred []string
	owner := map[string]string{}
	for _, key := range consumed {
		if protected[key] {
			deferred = append(deferred, key)
		}
		for _, id := range eligible[key] {
			ids = append(ids, id)
			owner[id] = key
		}
	}
	if len(ids) > 0 {
		var removed []string
		var bytes int64
		if err := s.db.QueryRow(ctx, retireArchiveObjectsSQL, s.organization, ids).Scan(&removed, &bytes); err != nil {
			return artifactstore.ArchiveRetirement{}, mapError(ctx, err)
		}
		for _, id := range removed {
			delete(owner, id)
		}
		for _, key := range owner {
			if !slices.Contains(deferred, key) {
				deferred = append(deferred, key)
			}
		}
		if bytes != 0 {
			if !s.archiveBillingPresent {
				return artifactstore.ArchiveRetirement{}, corestore.ErrNotFound
			}
			if _, err := s.AdjustCollaborationBytes(ctx, -bytes, math.MaxInt64); err != nil {
				return artifactstore.ArchiveRetirement{}, err
			}
		}
		result.Retired, result.Bytes = len(removed), bytes
	}
	if len(deferred) > 0 {
		if _, err := s.db.Exec(ctx, `INSERT INTO archive_retirement_candidates (organization_id,object_key,recorded_at)
SELECT $1,key,$3::timestamptz FROM unnest($2::text[]) AS d(key) ON CONFLICT (organization_id,object_key) DO NOTHING`, s.organization, deferred, now.UTC()); err != nil {
			return artifactstore.ArchiveRetirement{}, mapError(ctx, err)
		}
	}
	return result, nil
}

func (s *session) QueueArchiveRetirementBacklog(ctx context.Context, now time.Time, limit, queue int) (artifactstore.ArchiveRetirement, error) {
	if s.readOnly || limit <= 0 || limit > artifactstore.MaxArchiveBacklogPage || queue <= 0 || queue > limit || now.IsZero() {
		return artifactstore.ArchiveRetirement{}, corestore.ErrInvalidPage
	}
	if _, err := s.db.Exec(ctx, `INSERT INTO storage_conversion_cursors (organization_id,family) VALUES ($1,'archive-retirement') ON CONFLICT DO NOTHING`, s.organization); err != nil {
		return artifactstore.ArchiveRetirement{}, mapError(ctx, err)
	}
	var positioned bool
	var after string
	var finished int64
	if err := s.db.QueryRow(ctx, `SELECT positioned,key_1,sequence FROM storage_conversion_cursors WHERE organization_id=$1 AND family='archive-retirement' FOR UPDATE`, s.organization).Scan(&positioned, &after, &finished); err != nil {
		return artifactstore.ArchiveRetirement{}, mapError(ctx, err)
	}
	if positioned != (after != "") || finished < 0 || finished > 1 || positioned && finished != 0 {
		return artifactstore.ArchiveRetirement{}, corestore.ErrInvalidPage
	}
	if finished == 1 {
		return artifactstore.ArchiveRetirement{Complete: true}, nil
	}
	var examined, scanned int
	var last string
	if err := s.db.QueryRow(ctx, `WITH page AS MATERIALIZED (
 SELECT a.id,a.object_key,(NOT a.customer_owned AND a.collaboration_bytes>0
 AND NOT EXISTS (SELECT 1 FROM archive_object_owners o WHERE o.organization_id=$1 AND o.archive_id=a.id)
 AND NOT EXISTS (SELECT 1 FROM collaboration_events e WHERE e.organization_id=$1 AND e.payload_object_key=a.object_key)) AS leaked
 FROM archive_objects a WHERE a.organization_id=$1 AND a.id>$2 ORDER BY a.id LIMIT $3
), counted AS MATERIALIZED (
 SELECT id,object_key,leaked,sum(leaked::int) OVER (ORDER BY id) AS writes FROM page
), kept AS MATERIALIZED (
 SELECT id,object_key,leaked FROM counted WHERE writes<=$5
), queued AS (
 INSERT INTO archive_retirement_candidates (organization_id,object_key,recorded_at)
 SELECT DISTINCT $1,k.object_key,$4::timestamptz FROM kept k WHERE k.leaked
 ON CONFLICT DO NOTHING
)
SELECT (SELECT count(*) FROM kept),COALESCE((SELECT max(id) FROM kept),''),(SELECT count(*) FROM page)`, s.organization, after, limit, now.UTC(), queue).Scan(&examined, &last, &scanned); err != nil {
		return artifactstore.ArchiveRetirement{}, mapError(ctx, err)
	}
	result := artifactstore.ArchiveRetirement{Examined: examined, Complete: examined == scanned && scanned < limit}
	next, done := last, int64(0)
	if result.Complete {
		next, done = "", 1
	}
	tag, err := s.db.Exec(ctx, `UPDATE storage_conversion_cursors SET positioned=$2,key_1=$3,sequence=$4,turn=turn+1,examined_rows=examined_rows+$5
WHERE organization_id=$1 AND family='archive-retirement'`, s.organization, next != "", next, done, examined)
	if err != nil {
		return artifactstore.ArchiveRetirement{}, mapError(ctx, err)
	}
	if tag.RowsAffected() != 1 {
		return artifactstore.ArchiveRetirement{}, errors.Join(corestore.ErrRevisionConflict, errors.New("archive retirement cursor missing"))
	}
	return result, nil
}
