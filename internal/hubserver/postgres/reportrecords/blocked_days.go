package reportrecords

import (
	"context"
	"errors"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	blockedStateName           = "Blocked"
	BlockedDaysMaxWindow       = 90 * 24 * time.Hour
	BlockedDaysMaxStatements   = 2
	maxBlockedTransitionScan   = MaxOverviewCandidateRows
	maxBlockedEventsPerRequest = 100000
)

type blockedCandidate struct {
	projectIndex int
	projectID    tracker.ProjectID
	workItemID   tracker.NativeWorkItemID
	createdAt    time.Time
	initialState string
	prevSequence int64
}

type blockedTransition struct {
	recordedAt time.Time
	toState    string
}

func ReadBlockedDays(ctx context.Context, tx pgcore.Transaction, query reportstore.BlockedDaysQuery) ([]reportstore.ProjectBlockedDays, error) {
	if len(query.Projects) == 0 || query.Limit < 1 || query.Limit > reportstore.MaxBlockedDaysIssueLimit || !query.From.Before(query.To) {
		return nil, errors.New("invalid PostgreSQL blocked days query")
	}
	if len(query.Projects) > MaxReportProjects {
		return nil, reportstore.ErrPopulationExceeded
	}
	fromUTC := query.From.UTC()
	toUTC := query.To.UTC()
	if toUTC.Sub(fromUTC) > BlockedDaysMaxWindow {
		return nil, errors.New("PostgreSQL blocked days window exceeds maximum range")
	}

	projects := make([]string, 0, len(query.Projects))
	projectIndex := make(map[tracker.ProjectID]int, len(query.Projects))
	for _, p := range query.Projects {
		if p == "" {
			return nil, errors.New("invalid PostgreSQL report project")
		}
		if _, exists := projectIndex[p]; exists {
			continue
		}
		projectIndex[p] = len(projects)
		projects = append(projects, string(p))
	}

	startDay := fromUTC.Truncate(24 * time.Hour)
	endDay := toUTC.Add(-time.Nanosecond).Truncate(24 * time.Hour)
	numDays := int(endDay.Sub(startDay)/(24*time.Hour)) + 1
	dates := make([]string, numDays)
	for i := range numDays {
		dates[i] = startDay.AddDate(0, 0, i).Format(time.DateOnly)
	}

	out := make([]reportstore.ProjectBlockedDays, len(projects))
	for i, p := range projects {
		days := make([]reportstore.BlockedDayCount, numDays)
		for d, date := range dates {
			days[d] = reportstore.BlockedDayCount{Date: date}
		}
		out[i] = reportstore.ProjectBlockedDays{
			ProjectID: tracker.ProjectID(p),
			Days:      days,
		}
	}

	candidateScanLimit := min(query.Limit*10, maxBlockedTransitionScan) + 1
	args := []any{
		tx.Organization,
		projects,
		query.Principal,
		fromUTC,
		toUTC,
		query.Filter.Types,
		query.Filter.Priorities,
		query.Filter.FiledBy,
		query.Filter.Labels,
		query.Filter.Runners,
		query.Limit + 1,
		query.Filter.Models,
		query.Filter.Stages,
		candidateScanLimit,
	}

	rows, err := tx.DB.Query(ctx, blockedDaysCandidatesSQL, args...)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()

	type candidateKey struct {
		projectID  tracker.ProjectID
		workItemID tracker.NativeWorkItemID
	}
	candidates := make([]blockedCandidate, 0)
	candidateIdx := make(map[candidateKey]int)
	itemProjects := make([]string, 0)
	itemIDs := make([]string, 0)
	itemPrevSeqs := make([]int64, 0)

	for rows.Next() {
		var exceeded bool
		var projectID, workItemID, initialState *string
		var createdAt *time.Time
		var prevSequence *int64
		if err := rows.Scan(&exceeded, &projectID, &workItemID, &createdAt, &initialState, &prevSequence); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		if exceeded {
			return nil, reportstore.ErrPopulationExceeded
		}
		if projectID == nil || workItemID == nil || createdAt == nil || initialState == nil {
			continue
		}
		pid := tracker.ProjectID(*projectID)
		wid := tracker.NativeWorkItemID(*workItemID)
		idx, ok := projectIndex[pid]
		if !ok {
			continue
		}
		var prevSeq int64
		if prevSequence != nil {
			prevSeq = *prevSequence
		}
		key := candidateKey{projectID: pid, workItemID: wid}
		candidateIdx[key] = len(candidates)
		candidates = append(candidates, blockedCandidate{
			projectIndex: idx,
			projectID:    pid,
			workItemID:   wid,
			createdAt:    createdAt.UTC(),
			initialState: *initialState,
			prevSequence: prevSeq,
		})
		itemProjects = append(itemProjects, *projectID)
		itemIDs = append(itemIDs, *workItemID)
		itemPrevSeqs = append(itemPrevSeqs, prevSeq)
	}
	if err := rows.Err(); err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	rows.Close()

	if len(candidates) > query.Limit {
		return nil, reportstore.ErrPopulationExceeded
	}
	if len(candidates) == 0 {
		return out, nil
	}

	eventLimit := min(query.Limit*20, maxBlockedEventsPerRequest)
	evRows, err := tx.DB.Query(ctx, blockedDaysTransitionsSQL, tx.Organization, itemProjects, itemIDs, itemPrevSeqs, fromUTC, toUTC, eventLimit+1)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer evRows.Close()

	transitions := make([][]blockedTransition, len(candidates))
	eventCount := 0
	for evRows.Next() {
		var projectID, workItemID, toState string
		var recordedAt time.Time
		if err := evRows.Scan(&projectID, &workItemID, &recordedAt, &toState); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		eventCount++
		if eventCount > eventLimit {
			return nil, reportstore.ErrPopulationExceeded
		}
		if idx, ok := candidateIdx[candidateKey{projectID: tracker.ProjectID(projectID), workItemID: tracker.NativeWorkItemID(workItemID)}]; ok {
			transitions[idx] = append(transitions[idx], blockedTransition{
				recordedAt: recordedAt.UTC(),
				toState:    toState,
			})
		}
	}
	if err := evRows.Err(); err != nil {
		return nil, pgcore.MapError(ctx, err)
	}

	seenDay := make([]bool, numDays)
	for i, c := range candidates {
		clear(seenDay)
		projectDays := out[c.projectIndex].Days
		markSpan := func(start, end time.Time) {
			if start.Before(fromUTC) {
				start = fromUTC
			}
			if end.After(toUTC) {
				end = toUTC
			}
			if !start.Before(end) {
				return
			}
			firstIdx := max(0, int(start.UTC().Truncate(24*time.Hour).Sub(startDay)/(24*time.Hour)))
			lastIdx := min(numDays-1, int(end.UTC().Add(-time.Nanosecond).Truncate(24*time.Hour).Sub(startDay)/(24*time.Hour)))
			for d := firstIdx; d <= lastIdx; d++ {
				if !seenDay[d] {
					seenDay[d] = true
					projectDays[d].Issues++
				}
			}
		}

		state := c.initialState
		cursor := fromUTC
		if c.createdAt.After(cursor) {
			cursor = c.createdAt
		}
		for _, ev := range transitions[i] {
			if state == blockedStateName && ev.recordedAt.After(cursor) {
				markSpan(cursor, ev.recordedAt)
			}
			state = ev.toState
			if ev.recordedAt.After(cursor) {
				cursor = ev.recordedAt
			}
		}
		if state == blockedStateName && toUTC.After(cursor) {
			markSpan(cursor, toUTC)
		}
	}

	return out, nil
}

const blockedDaysCandidatesSQL = `WITH window_transitions AS MATERIALIZED (
    SELECT e.project_id, e.work_item_id
    FROM collaboration_events e
    WHERE e.organization_id = $1
      AND e.project_id = ANY($2::text[])
      AND e.type = 'workflow.transitioned'
      AND (e.from_state = 'Blocked' OR e.to_state = 'Blocked')
      AND e.recorded_at >= $4 AND e.recorded_at < $5
    ORDER BY e.recorded_at DESC, e.project_id DESC, e.work_item_id DESC, e.sequence DESC
    LIMIT $14
),
post_window_exits AS MATERIALIZED (
    SELECT e.project_id, e.work_item_id
    FROM collaboration_events e
    WHERE e.organization_id = $1
      AND e.project_id = ANY($2::text[])
      AND e.type = 'workflow.transitioned'
      AND (e.from_state = 'Blocked' OR e.to_state = 'Blocked')
      AND e.from_state = 'Blocked'
      AND e.recorded_at >= $5
    ORDER BY e.recorded_at ASC, e.project_id ASC, e.work_item_id ASC, e.sequence ASC
    LIMIT $14
),
currently_blocked AS MATERIALIZED (
    SELECT i.project_id, i.native_id AS work_item_id
    FROM issues i
    WHERE i.organization_id = $1
      AND i.project_id = ANY($2::text[])
      AND i.workflow_state_name = 'Blocked'
      AND i.created_at < $5
    ORDER BY i.project_id, i.native_id
    LIMIT $14
),
budget AS (
    SELECT
        (SELECT count(*) FROM window_transitions) >= $14
        OR (SELECT count(*) FROM post_window_exits) >= $14
        OR (SELECT count(*) FROM currently_blocked) >= $14 AS exceeded
),
candidates AS MATERIALIZED (
    SELECT project_id, work_item_id FROM window_transitions
    UNION
    SELECT project_id, work_item_id FROM post_window_exits
    UNION
    SELECT project_id, work_item_id FROM currently_blocked
),
matched AS (
    SELECT
        i.project_id,
        i.native_id AS work_item_id,
        i.created_at,
        coalesce(
            prev_ev.to_state,
            next_ev.from_state,
            i.workflow_state_name,
            ''
        ) AS initial_state,
        coalesce(prev_ev.sequence, 0) AS prev_sequence
    FROM candidates c
    JOIN issues i
      ON i.organization_id = $1
     AND i.project_id = c.project_id
     AND i.native_id = c.work_item_id
    LEFT JOIN LATERAL (
        SELECT e.to_state, e.sequence
        FROM collaboration_events e
        WHERE e.organization_id = i.organization_id
          AND e.project_id = i.project_id
          AND e.work_item_id = i.native_id
          AND e.type = 'workflow.transitioned'
          AND e.recorded_at < $4
        ORDER BY e.sequence DESC
        LIMIT 1
    ) prev_ev ON true
    LEFT JOIN LATERAL (
        SELECT e.from_state
        FROM collaboration_events e
        WHERE prev_ev.to_state IS NULL
          AND e.organization_id = i.organization_id
          AND e.project_id = i.project_id
          AND e.work_item_id = i.native_id
          AND e.type = 'workflow.transitioned'
          AND e.recorded_at >= $4
        ORDER BY e.sequence ASC
        LIMIT 1
    ) next_ev ON prev_ev.to_state IS NULL
    WHERE ` + reportIssueFilter + `
      AND i.created_at < $5
    ORDER BY i.project_id, i.native_id
    LIMIT $11
)
SELECT b.exceeded, m.project_id, m.work_item_id, m.created_at, m.initial_state, m.prev_sequence
FROM budget b
LEFT JOIN matched m ON NOT b.exceeded
ORDER BY m.project_id, m.work_item_id`

const blockedDaysTransitionsSQL = `SELECT e.project_id, e.work_item_id, e.recorded_at, e.to_state
FROM unnest($2::text[], $3::text[], $4::bigint[]) AS item(project_id, work_item_id, prev_sequence)
CROSS JOIN LATERAL (
    SELECT e.project_id, e.work_item_id, e.recorded_at, e.sequence, e.to_state
    FROM collaboration_events e
    WHERE e.organization_id = $1
      AND e.project_id = item.project_id
      AND e.work_item_id = item.work_item_id
      AND e.type = 'workflow.transitioned'
      AND e.sequence > item.prev_sequence
      AND e.recorded_at >= $5
      AND e.recorded_at < $6
    ORDER BY e.sequence ASC
) e
LIMIT $7`
