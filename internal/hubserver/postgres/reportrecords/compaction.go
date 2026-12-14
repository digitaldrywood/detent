package reportrecords

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
)

const (
	MaxCompactionAttemptBatch = 64
	MaxCompactionEventBatch   = 500
)

const PruneSupersededReportEventFactsSQL = `WITH candidates AS (
	SELECT af.attempt_id, af.first_event_id, af.latest_event_id, af.outcome_event_id
	FROM report_attempt_facts af
	JOIN native_attempts a
	  ON a.organization_id = af.organization_id
	 AND a.id = af.attempt_id
	WHERE af.organization_id = $1
	  AND NOT af.events_compacted
	  AND a.status <> 'running'
	  AND a.usage_pending_sequence = 0
	  AND a.updated_at < $2
	ORDER BY af.attempt_id
	LIMIT $3
	FOR UPDATE OF af SKIP LOCKED
),
superseded AS (
	SELECT e.id AS event_id
	FROM candidates c
	JOIN collaboration_events e
	  ON e.organization_id = $1
	 AND e.attempt_id = c.attempt_id
	 AND e.attempt_id <> ''
	 AND e.type = 'run.observed'
	 AND e.id <> c.first_event_id
	 AND e.id <> c.latest_event_id
	 AND e.id IS DISTINCT FROM c.outcome_event_id
	JOIN report_event_facts f
	  ON f.organization_id = $1
	 AND f.event_id = e.id
	 AND f.rework_class = ''
	 AND f.rework_kind = ''
	 AND NOT f.landing_receipt
	 AND NOT f.landed
	ORDER BY c.attempt_id, e.sequence
	LIMIT $4
),
deleted AS (
	DELETE FROM report_event_facts f
	USING superseded s
	WHERE f.organization_id = $1
	  AND f.event_id = s.event_id
	RETURNING f.event_id
),
completed AS (
	UPDATE report_attempt_facts af
	SET events_compacted = true
	FROM candidates c
	WHERE af.organization_id = $1
	  AND af.attempt_id = c.attempt_id
	  AND NOT EXISTS (
		SELECT 1
		FROM collaboration_events e
		JOIN report_event_facts f
		  ON f.organization_id = $1
		 AND f.event_id = e.id
		 AND f.rework_class = ''
		 AND f.rework_kind = ''
		 AND NOT f.landing_receipt
		 AND NOT f.landed
		WHERE e.organization_id = $1
		  AND e.attempt_id = c.attempt_id
		  AND e.attempt_id <> ''
		  AND e.type = 'run.observed'
		  AND e.id <> c.first_event_id
		  AND e.id <> c.latest_event_id
		  AND e.id IS DISTINCT FROM c.outcome_event_id
		  AND NOT EXISTS (SELECT 1 FROM deleted d WHERE d.event_id = e.id)
	  )
	RETURNING af.attempt_id
)
SELECT (SELECT count(*) FROM deleted), (SELECT count(*) FROM completed)`

func PruneSupersededReportEventFacts(ctx context.Context, tx pgcore.Transaction, cutoff time.Time, attemptLimit, eventLimit int) (int64, error) {
	if cutoff.IsZero() || attemptLimit < 1 || attemptLimit > MaxCompactionAttemptBatch || eventLimit < 1 || eventLimit > MaxCompactionEventBatch {
		return 0, corestore.ErrInvalidPage
	}
	var deleted, completed int64
	if err := tx.DB.QueryRow(ctx, PruneSupersededReportEventFactsSQL, tx.Organization, cutoff.UTC(), attemptLimit, eventLimit).Scan(&deleted, &completed); err != nil {
		return 0, pgcore.MapError(ctx, err)
	}
	return deleted, nil
}
