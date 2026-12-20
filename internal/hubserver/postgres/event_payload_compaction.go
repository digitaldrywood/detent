package postgres

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const eventPayloadCompactionSettled = `af.events_compacted AND n.status<>'running' AND n.usage_pending_sequence=0 AND ` + storageArchiveSafe

const eventPayloadCompactionAttemptsSQL = `SELECT af.attempt_id,n.project_id,i.native_id,af.first_event_id,af.latest_event_id,COALESCE(af.outcome_event_id,''),af.payload_compaction_sequence,
 (` + eventPayloadCompactionSettled + `)
FROM report_attempt_facts af
JOIN native_attempts n ON n.organization_id=af.organization_id AND n.id=af.attempt_id
JOIN issues i ON i.organization_id=n.organization_id AND i.id=n.issue_id
WHERE af.organization_id=$1 AND af.payload_compaction_event_id IS DISTINCT FROM af.latest_event_id AND af.attempt_id>$4
ORDER BY af.attempt_id LIMIT $5`

const eventPayloadCompactionSourceSQL = `SELECT af.first_event_id,af.latest_event_id,COALESCE(af.outcome_event_id,'')
FROM report_attempt_facts af
JOIN native_attempts n ON n.organization_id=af.organization_id AND n.id=af.attempt_id
JOIN issues i ON i.organization_id=n.organization_id AND i.id=n.issue_id
WHERE af.organization_id=$1 AND af.attempt_id=$4 AND ` + eventPayloadCompactionSettled + ` FOR NO KEY UPDATE OF i,af`

const eventPayloadCompactionCommitSQL = `UPDATE collaboration_events e SET payload_object_key=$5,payload_sha256=$6,payload_bytes=$7,payload_content_bytes=$8,compacted_at=$9
WHERE e.organization_id=$1 AND e.id=$2 AND e.type='run.observed' AND e.compacted_at IS NULL AND e.payload_object_key=$3 AND e.payload_sha256=$4 AND e.id NOT IN ($10,$11,$12)
AND NOT EXISTS (SELECT 1 FROM report_event_facts f WHERE f.organization_id=$1 AND f.event_id=e.id)`

func (s *session) EventPayloadCompactionPage(ctx context.Context, before, now time.Time, attempts, events int) (eventstore.PayloadCompactionPage, error) {
	if s.readOnly || before.IsZero() || now.IsZero() || attempts < 1 || attempts > eventstore.MaxPayloadCompactionAttempts || events < 1 || events > eventstore.MaxPayloadCompactionEvents {
		return eventstore.PayloadCompactionPage{}, corestore.ErrInvalidPage
	}
	if _, err := s.db.Exec(ctx, `INSERT INTO storage_conversion_cursors (organization_id,family) VALUES ($1,'event-payload-compaction') ON CONFLICT DO NOTHING`, s.organization); err != nil {
		return eventstore.PayloadCompactionPage{}, mapError(ctx, err)
	}
	var after string
	if err := s.db.QueryRow(ctx, `SELECT key_1 FROM storage_conversion_cursors WHERE organization_id=$1 AND family='event-payload-compaction' FOR UPDATE`, s.organization).Scan(&after); err != nil {
		return eventstore.PayloadCompactionPage{}, mapError(ctx, err)
	}
	type attempt struct {
		id, first, latest, outcome string
		project                    tracker.ProjectID
		item                       tracker.NativeWorkItemID
		sequence                   int64
		settled                    bool
	}
	rows, err := s.db.Query(ctx, eventPayloadCompactionAttemptsSQL, s.organization, before.UTC(), now.UTC(), after, attempts)
	if err != nil {
		return eventstore.PayloadCompactionPage{}, mapError(ctx, err)
	}
	var pending []attempt
	for rows.Next() {
		var a attempt
		if err := rows.Scan(&a.id, &a.project, &a.item, &a.first, &a.latest, &a.outcome, &a.sequence, &a.settled); err != nil {
			rows.Close()
			return eventstore.PayloadCompactionPage{}, mapError(ctx, err)
		}
		pending = append(pending, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return eventstore.PayloadCompactionPage{}, mapError(ctx, err)
	}
	page := eventstore.PayloadCompactionPage{Complete: len(pending) < attempts, Restarted: after != "" && len(pending) < attempts}
	next := after
	for _, a := range pending {
		if !a.settled {
			page.Examined, next = page.Examined+1, a.id
			continue
		}
		room := events - len(page.Events)
		if room == 0 {
			page.Complete, page.Restarted = false, false
			break
		}
		ids, err := s.textColumn(ctx, `SELECT e.id FROM collaboration_events e
WHERE e.organization_id=$1 AND e.project_id=$2 AND e.attempt_id=$3 AND e.sequence>$4 AND e.type='run.observed' AND e.compacted_at IS NULL AND e.id NOT IN ($5,$6,$7)
AND NOT EXISTS (SELECT 1 FROM report_event_facts f WHERE f.organization_id=$1 AND f.event_id=e.id)
ORDER BY e.sequence LIMIT $8`, s.organization, a.project, a.id, a.sequence, a.first, a.latest, a.outcome, room)
		if err != nil {
			return eventstore.PayloadCompactionPage{}, err
		}
		for _, id := range ids {
			event, err := s.RunEvent(ctx, a.project, a.item, id)
			if err != nil {
				return eventstore.PayloadCompactionPage{}, err
			}
			page.Events = append(page.Events, event)
		}
		page.Examined, next = page.Examined+1, a.id
		if len(ids) == 0 {
			if _, err := s.db.Exec(ctx, `UPDATE report_attempt_facts SET payload_compaction_event_id=latest_event_id WHERE organization_id=$1 AND attempt_id=$2 AND latest_event_id=$3`, s.organization, a.id, a.latest); err != nil {
				return eventstore.PayloadCompactionPage{}, mapError(ctx, err)
			}
		}
	}
	if page.Complete {
		next = ""
	}
	tag, err := s.db.Exec(ctx, `UPDATE storage_conversion_cursors SET positioned=$2,key_1=$3,turn=turn+1,examined_rows=examined_rows+$4 WHERE organization_id=$1 AND family='event-payload-compaction'`, s.organization, next != "", next, page.Examined)
	if err != nil {
		return eventstore.PayloadCompactionPage{}, mapError(ctx, err)
	}
	if tag.RowsAffected() != 1 {
		return eventstore.PayloadCompactionPage{}, errors.Join(corestore.ErrRevisionConflict, errors.New("event payload compaction cursor missing"))
	}
	return page, nil
}

func (s *session) textColumn(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, mapError(ctx, err)
	}
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, mapError(ctx, err)
		}
		values = append(values, value)
	}
	return values, mapError(ctx, rows.Err())
}

func (s *session) CommitEventPayloadCompaction(ctx context.Context, compaction eventstore.PayloadCompaction, before, now time.Time) (bool, error) {
	event := compaction.Event
	if s.readOnly || before.IsZero() || now.IsZero() || event.ID == "" || event.AttemptID == "" || event.Type != "run.observed" || s.checkOrganization(event.OrganizationID) != nil {
		return false, corestore.ErrInvalidPage
	}
	advance := func() error {
		_, err := s.db.Exec(ctx, `UPDATE report_attempt_facts SET payload_compaction_sequence=GREATEST(payload_compaction_sequence,$3) WHERE organization_id=$1 AND attempt_id=$2`, s.organization, event.AttemptID, event.Sequence)
		return mapError(ctx, err)
	}
	if !compaction.Changed {
		return false, advance()
	}
	target := compaction.Target
	if compaction.ArchiveID == "" || target.Validate(string(s.organization)) != nil || target.CustomerOwned || target.BindingID != "" || target.Key == event.PayloadObjectKey || target.CompressedSize >= event.PayloadBytes {
		return false, corestore.ErrInvalidPage
	}
	var first, latest, outcome string
	if err := s.db.QueryRow(ctx, eventPayloadCompactionSourceSQL, s.organization, before.UTC(), now.UTC(), event.AttemptID).Scan(&first, &latest, &outcome); err != nil {
		if errors.Is(mapError(ctx, err), corestore.ErrNotFound) {
			return false, nil
		}
		return false, mapError(ctx, err)
	}
	if err := s.LockArchiveAccounting(ctx); err != nil {
		return false, err
	}
	tag, err := s.db.Exec(ctx, eventPayloadCompactionCommitSQL, s.organization, event.ID, event.PayloadObjectKey, event.PayloadSHA256, target.Key, target.SHA256, target.CompressedSize, target.UncompressedSize, now.UTC(), first, latest, outcome)
	if err != nil {
		return false, mapError(ctx, err)
	}
	if tag.RowsAffected() != 1 {
		return false, nil
	}
	var superseded, removed []string
	var credit int64
	if err := s.db.QueryRow(ctx, `SELECT ARRAY(SELECT id FROM archive_objects WHERE organization_id=$1 AND object_key=$2 ORDER BY id)`, s.organization, event.PayloadObjectKey).Scan(&superseded); err != nil {
		return false, mapError(ctx, err)
	}
	if err := s.db.QueryRow(ctx, retireArchiveObjectsSQL, s.organization, superseded).Scan(&removed, &credit); err != nil {
		return false, mapError(ctx, err)
	}
	if len(removed) == 0 {
		return false, eventstore.ErrPayloadRetained
	}
	object, err := s.RegisterArchiveObject(ctx, artifactstore.ArchiveObject{OrganizationID: s.organization, ID: compaction.ArchiveID, Reference: target, CreatedAt: now.UTC()})
	if err != nil {
		return false, err
	}
	if s.archiveBillingPresent && credit > 0 {
		if _, err := s.AdjustCollaborationBytes(ctx, -credit, math.MaxInt64); err != nil {
			return false, err
		}
		if _, err := s.ChargeArchiveObject(ctx, object.ID, math.MaxInt64); err != nil {
			return false, err
		}
	}
	return true, advance()
}
