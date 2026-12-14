package reportrecords

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const reportIssueFilter = `i.organization_id=$1 AND i.project_id=ANY($2::text[]) AND ($3='' OR i.actor_principal_id=$3)
AND (coalesce(cardinality($6::text[]),0)=0 OR i.issue_type=ANY($6::text[]))
AND (coalesce(cardinality($7::integer[]),0)=0 OR i.priority=ANY($7::integer[]))
AND (coalesce(cardinality($8::text[]),0)=0 OR i.actor_principal_id=ANY($8::text[]))
AND (coalesce(cardinality($9::text[]),0)=0 OR EXISTS (SELECT 1 FROM issue_labels l WHERE l.organization_id=i.organization_id AND l.project_id=i.project_id AND l.work_item_id=i.native_id AND l.label=ANY($9::text[])))
AND (coalesce(cardinality($10::text[]),0)=0 OR EXISTS (SELECT 1 FROM native_attempts a JOIN runner_lease_assignments la ON la.organization_id=a.organization_id AND la.lease_id=a.lease_id WHERE a.organization_id=i.organization_id AND a.issue_id=i.id AND a.started_at<$5 AND a.updated_at>=$4 AND la.runner_id=ANY($10::text[])))
AND (coalesce(cardinality($12::text[]),0)=0 OR EXISTS (SELECT 1 FROM collaboration_events e JOIN report_event_facts f ON f.organization_id=e.organization_id AND f.event_id=e.id WHERE e.organization_id=i.organization_id AND e.project_id=i.project_id AND e.work_item_id=i.native_id AND e.recorded_at>=$4 AND e.recorded_at<$5 AND coalesce(nullif(trim(f.model),''),'Unavailable')=ANY($12::text[])))
AND (coalesce(cardinality($13::text[]),0)=0 OR EXISTS (SELECT 1 FROM collaboration_events e JOIN report_event_facts f ON f.organization_id=e.organization_id AND f.event_id=e.id WHERE e.organization_id=i.organization_id AND e.project_id=i.project_id AND e.work_item_id=i.native_id AND e.recorded_at>=$4 AND e.recorded_at<$5 AND coalesce(nullif(trim(f.role),''),'Unavailable')=ANY($13::text[])))`

func reportQueryArgs(tx pgcore.Transaction, query reportstore.OverviewQuery) ([]any, error) {
	if len(query.Projects) == 0 || query.Limit < 1 || query.Limit > maxOverviewFactLimit || !query.From.Before(query.To) {
		return nil, errors.New("invalid PostgreSQL report history query")
	}
	projects := make([]string, len(query.Projects))
	for i, p := range query.Projects {
		if p == "" {
			return nil, errors.New("invalid PostgreSQL report project")
		}
		projects[i] = string(p)
	}
	return []any{tx.Organization, projects, query.Principal, query.From.UTC(), query.To.UTC(), query.Filter.Types, query.Filter.Priorities, query.Filter.FiledBy, query.Filter.Labels, query.Filter.Runners, query.Limit + 1, query.Filter.Models, query.Filter.Stages}, nil
}

func ReadHistory(ctx context.Context, tx pgcore.Transaction, query reportstore.OverviewQuery) ([]reportstore.ProjectHistory, error) {
	args, err := reportQueryArgs(tx, query)
	if err != nil {
		return nil, err
	}
	out := make([]reportstore.ProjectHistory, len(query.Projects))
	projects := map[tracker.ProjectID]int{}
	for i, id := range query.Projects {
		projects[id] = i
		out[i] = reportstore.ProjectHistory{ProjectID: id, States: []tracker.NativeState{}, Issues: []reportstore.HistoryIssue{}}
	}
	rows, err := tx.DB.Query(ctx, `SELECT project_id,name,terminal,dispatchable FROM project_workflow_states WHERE organization_id=$1 AND project_id=ANY($2::text[]) ORDER BY project_id,board_rank LIMIT 5001`, args[0], args[1])
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	stateCount := 0
	for rows.Next() {
		var project tracker.ProjectID
		var state tracker.NativeState
		if err := rows.Scan(&project, &state.Name, &state.Terminal, &state.Dispatchable); err != nil {
			rows.Close()
			return nil, pgcore.MapError(ctx, err)
		}
		stateCount++
		out[projects[project]].States = append(out[projects[project]].States, state)
	}
	if err := rows.Err(); err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	if stateCount > 5000 {
		return nil, reportstore.ErrPopulationExceeded
	}
	projectIDs, ok := args[1].([]string)
	if !ok {
		return nil, errors.New("report query projects have an unexpected type")
	}
	candidateIDs, err := readHistoryCandidates(ctx, tx, projectIDs, query.From.UTC(), query.To.UTC())
	if err != nil {
		return nil, err
	}
	rows, err = tx.DB.Query(ctx, `SELECT i.project_id,i.native_id,i.created_at,coalesce(
(SELECT e.from_state FROM collaboration_events e WHERE e.organization_id=i.organization_id AND e.project_id=i.project_id AND e.work_item_id=i.native_id AND e.type='workflow.transitioned' ORDER BY e.sequence LIMIT 1),
CASE WHEN (SELECT true FROM collaboration_events e WHERE e.organization_id=i.organization_id AND e.project_id=i.project_id AND e.work_item_id=i.native_id AND e.type='issue.created' LIMIT 1) THEN i.workflow_state_name END,'')
FROM unnest($14::bigint[]) candidate(id) CROSS JOIN LATERAL (SELECT * FROM issues i WHERE i.organization_id=$1 AND i.id=candidate.id LIMIT 1) i
LEFT JOIN project_workflow_states ws ON ws.organization_id=i.organization_id AND ws.project_id=i.project_id AND ws.name=i.workflow_state_name
WHERE `+reportIssueFilter+` AND i.created_at<$5 AND (NOT coalesce(ws.terminal,false) OR i.native_updated_at>=$4 OR (SELECT true FROM collaboration_events e WHERE e.organization_id=i.organization_id AND e.project_id=i.project_id AND e.work_item_id=i.native_id AND e.recorded_at>=$4 AND e.recorded_at<$5 LIMIT 1))
ORDER BY i.project_id,i.native_id LIMIT $11`, append(args, candidateIDs)...)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	type location struct{ project, issue int }
	locations := map[tracker.NativeWorkItemID]location{}
	ids, itemProjects := []string{}, []string{}
	for rows.Next() {
		var project tracker.ProjectID
		var issue reportstore.HistoryIssue
		if err := rows.Scan(&project, &issue.WorkItemID, &issue.CreatedAt, &issue.InitialState); err != nil {
			rows.Close()
			return nil, pgcore.MapError(ctx, err)
		}
		issue.Events = []reportstore.WorkflowEvent{}
		index := projects[project]
		locations[issue.WorkItemID] = location{index, len(out[index].Issues)}
		out[index].Issues = append(out[index].Issues, issue)
		ids, itemProjects = append(ids, string(issue.WorkItemID)), append(itemProjects, string(project))
	}
	if err := rows.Err(); err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	if len(ids) > query.Limit {
		return nil, reportstore.ErrPopulationExceeded
	}
	if len(ids) == 0 {
		return out, nil
	}
	eventLimit := min(query.Limit*100, 100000)
	typeFilter := `e.type IN ('workflow.transitioned','scheduler.decision')`
	if query.TransitionsOnly {
		typeFilter = `e.type='workflow.transitioned'`
	}
	eventArgs := []any{tx.Organization, itemProjects, ids, query.To.UTC(), eventLimit + 1}
	stateFilter := ``
	if query.ToState != "" {
		stateFilter = ` AND e.to_state=$6`
		eventArgs = append(eventArgs, query.ToState)
	}
	rows, err = tx.DB.Query(ctx, `SELECT e.work_item_id,e.id,e.version_id,e.recorded_at,e.type,e.from_state,e.to_state,coalesce(f.rework_class,''),coalesce(f.rework_kind,'')
FROM unnest($2::text[],$3::text[]) AS item(project_id,work_item_id)
CROSS JOIN LATERAL (SELECT e.organization_id,e.project_id,e.work_item_id,e.sequence,e.id,e.version_id,e.recorded_at,e.type,e.from_state,e.to_state FROM collaboration_events e
 WHERE e.organization_id=$1 AND e.project_id=item.project_id AND e.work_item_id=item.work_item_id AND e.recorded_at<$4 AND `+typeFilter+stateFilter+`
 ORDER BY e.sequence LIMIT $5) e
LEFT JOIN LATERAL (SELECT f.rework_class,f.rework_kind FROM report_event_facts f WHERE f.organization_id=e.organization_id AND f.event_id=e.id AND (f.rework_class<>'' OR f.rework_kind<>'') LIMIT 1) f ON true
ORDER BY e.project_id,e.work_item_id,e.sequence LIMIT $5`, eventArgs...)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	count := 0
	for rows.Next() {
		var id tracker.NativeWorkItemID
		var event reportstore.WorkflowEvent
		if err := rows.Scan(&id, &event.ID, &event.VersionID, &event.At, &event.Type, &event.FromState, &event.ToState, &event.Class.Name, &event.Class.Kind); err != nil {
			rows.Close()
			return nil, pgcore.MapError(ctx, err)
		}
		location := locations[id]
		out[location.project].Issues[location.issue].Events = append(out[location.project].Issues[location.issue].Events, event)
		count++
	}
	if err := rows.Err(); err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	if count > eventLimit {
		return nil, reportstore.ErrPopulationExceeded
	}
	return out, nil
}

func readHistoryCandidates(ctx context.Context, tx pgcore.Transaction, projects []string, from, to time.Time) ([]int64, error) {
	if len(projects) > MaxReportProjects {
		return nil, reportstore.ErrPopulationExceeded
	}
	var exceeded bool
	var ids []int64
	err := tx.DB.QueryRow(ctx, `WITH RECURSIVE states AS (
 SELECT p.project_id,first.name,1 AS depth FROM unnest($2::text[]) p(project_id) CROSS JOIN LATERAL (
  SELECT i.workflow_state_name AS name FROM issues i WHERE i.organization_id=$1 AND i.project_id=p.project_id AND i.workflow_state_name IS NOT NULL ORDER BY i.workflow_state_name LIMIT 1
 ) first
 UNION ALL
 SELECT s.project_id,next.name,s.depth+1 FROM states s CROSS JOIN LATERAL (
  SELECT i.workflow_state_name AS name FROM issues i WHERE i.organization_id=$1 AND i.project_id=s.project_id AND i.workflow_state_name>s.name ORDER BY i.workflow_state_name LIMIT 1
 ) next WHERE s.depth<=$6
), open AS MATERIALIZED (
 SELECT i.id FROM states s LEFT JOIN project_workflow_states ws ON ws.organization_id=$1 AND ws.project_id=s.project_id AND ws.name=s.name
 CROSS JOIN LATERAL (
  SELECT i.id FROM issues i WHERE i.organization_id=$1 AND i.project_id=s.project_id AND i.workflow_state_name=s.name LIMIT $5
 ) i WHERE NOT coalesce(ws.terminal,false)
 UNION ALL
 SELECT i.id FROM unnest($2::text[]) p(project_id) CROSS JOIN LATERAL (
  SELECT i.id FROM issues i WHERE i.organization_id=$1 AND i.project_id=p.project_id AND i.workflow_state_name IS NULL LIMIT $5
 ) i
), updated AS MATERIALIZED (
 SELECT i.id,i.project_id FROM issues i WHERE i.organization_id=$1 AND i.project_id=ANY($2::text[]) AND i.native_updated_at>=$3 ORDER BY i.native_updated_at DESC,i.id DESC LIMIT $5
), active AS MATERIALIZED (
 SELECT e.project_id,e.work_item_id FROM collaboration_events e WHERE e.organization_id=$1 AND e.project_id=ANY($2::text[]) AND e.type IN ('workflow.transitioned','scheduler.decision') AND e.recorded_at>=$3 AND e.recorded_at<$4 ORDER BY e.recorded_at DESC,e.id DESC LIMIT $5
), keyed AS (
 SELECT id FROM open
 UNION SELECT id FROM updated
 UNION SELECT i.id FROM (SELECT DISTINCT project_id,work_item_id FROM active) a CROSS JOIN LATERAL (
  SELECT i.id FROM issues i WHERE i.organization_id=$1 AND i.project_id=a.project_id AND i.native_id=a.work_item_id LIMIT 1
 ) i
)
SELECT EXISTS(SELECT 1 FROM states WHERE depth>$6) OR (SELECT count(*) FROM open)>=$5 OR (SELECT count(*) FROM updated)>=$5 OR (SELECT count(*) FROM active)>=$5,
 coalesce((SELECT array_agg(id ORDER BY id) FROM keyed),'{}'::bigint[])`, tx.Organization, projects, from, to, MaxOverviewCandidateRows+1, maxReportStateNames).Scan(&exceeded, &ids)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	if exceeded || len(ids) > MaxOverviewCandidateRows {
		return nil, reportstore.ErrPopulationExceeded
	}
	return ids, nil
}

func ReadHistoryIssueEvents(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, item tracker.NativeWorkItemID, cursor reportstore.HistoryEventCursor, limit int) (reportstore.HistoryEventPage, error) {
	if err := checkPage(limit); err != nil {
		return reportstore.HistoryEventPage{}, err
	}
	if project == "" || item == "" || cursor.After < 0 || cursor.Through < 0 || cursor.After > cursor.Through {
		return reportstore.HistoryEventPage{}, corestore.ErrInvalidCursor
	}
	rows, err := tx.DB.Query(ctx, `WITH examined AS MATERIALIZED (
 SELECT sequence,id,version_id,recorded_at,type,from_state,to_state FROM collaboration_events
 WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3 AND sequence>$4 AND sequence<=$5
 ORDER BY sequence LIMIT $6
)
SELECT e.sequence,e.id,e.version_id,e.recorded_at,e.type,e.from_state,e.to_state,
 coalesce(f.rework_class,''),coalesce(f.rework_kind,'')
FROM examined e LEFT JOIN report_event_facts f ON f.organization_id=$1 AND f.event_id=e.id AND (f.rework_class<>'' OR f.rework_kind<>'')
ORDER BY e.sequence`, tx.Organization, project, item, cursor.After, cursor.Through, limit)
	if err != nil {
		return reportstore.HistoryEventPage{}, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	page := reportstore.HistoryEventPage{After: cursor.After}
	for rows.Next() {
		var event reportstore.WorkflowEvent
		if err := rows.Scan(&page.After, &event.ID, &event.VersionID, &event.At, &event.Type, &event.FromState, &event.ToState, &event.Class.Name, &event.Class.Kind); err != nil {
			return reportstore.HistoryEventPage{}, pgcore.MapError(ctx, err)
		}
		page.Examined++
		if event.Type == "workflow.transitioned" || event.Type == "scheduler.decision" {
			page.Events = append(page.Events, event)
		}
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return reportstore.HistoryEventPage{}, err
	}
	page.Exhausted = page.Examined < limit || page.After == cursor.Through
	return page, nil
}

const analyticsResidenceIssuesQuery = `WITH candidates AS MATERIALIZED (
 SELECT i.native_id,i.created_at,i.native_updated_at,i.workflow_state_name,i.archived,i.actor_principal_id
 FROM issues i WHERE i.organization_id=$1 AND i.project_id=$2 AND i.native_id>$3 ORDER BY i.native_id LIMIT $4
 ) SELECT c.native_id,c.created_at,c.native_updated_at,c.archived,coalesce(c.actor_principal_id,''),coalesce(ws.terminal,false),coalesce(first_event.from_state,CASE WHEN creation.present THEN c.workflow_state_name END,''),coalesce(cardinality(f.assignees),0)>0
 FROM candidates c LEFT JOIN project_workflow_states ws ON ws.organization_id=$1 AND ws.project_id=$2 AND ws.name=c.workflow_state_name
 LEFT JOIN issue_claim_facts f ON f.organization_id=$1 AND f.project_id=$2 AND f.work_item_id=c.native_id
 LEFT JOIN LATERAL(SELECT e.from_state FROM collaboration_events e WHERE e.organization_id=$1 AND e.project_id=$2 AND e.work_item_id=c.native_id AND e.type='workflow.transitioned' ORDER BY e.sequence LIMIT 1) first_event ON true
 LEFT JOIN LATERAL(SELECT true AS present FROM collaboration_events e WHERE first_event.from_state IS NULL AND e.organization_id=$1 AND e.project_id=$2 AND e.work_item_id=c.native_id AND e.type='issue.created' LIMIT 1) creation ON true
 ORDER BY c.native_id`

func ReadAnalyticsResidencePage(ctx context.Context, tx pgcore.Transaction, query eventstore.AnalyticsResidenceQuery) (eventstore.AnalyticsResidencePage, error) {
	out := eventstore.AnalyticsResidencePage{States: []tracker.NativeState{}, Issues: []eventstore.AnalyticsResidenceIssue{}, Events: []eventstore.Event{}}
	if query.ProjectID == "" || query.Limit < 1 || query.Limit > 1000 || !query.From.Before(query.To) || query.EventsAfterSequence < 0 || (query.EventsAfterItem == "") != (query.EventsAfterSequence == 0) {
		return out, corestore.ErrInvalidPage
	}
	rows, err := tx.DB.Query(ctx, `SELECT name,terminal,dispatchable FROM project_workflow_states WHERE organization_id=$1 AND project_id=$2 ORDER BY board_rank LIMIT 51`, tx.Organization, query.ProjectID)
	if err != nil {
		return out, pgcore.MapError(ctx, err)
	}
	for rows.Next() {
		var state tracker.NativeState
		if err := rows.Scan(&state.Name, &state.Terminal, &state.Dispatchable); err != nil {
			rows.Close()
			return out, pgcore.MapError(ctx, err)
		}
		out.States = append(out.States, state)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, pgcore.MapError(ctx, err)
	}
	rows.Close()
	if len(out.States) > 50 {
		return out, reportstore.ErrPopulationExceeded
	}
	rows, err = tx.DB.Query(ctx, analyticsResidenceIssuesQuery, tx.Organization, query.ProjectID, query.IssuesAfter, query.Limit+1)
	if err != nil {
		return out, pgcore.MapError(ctx, err)
	}
	type candidate struct {
		issue              eventstore.AnalyticsResidenceIssue
		updated            time.Time
		archived, terminal bool
		principal          string
	}
	candidates := []candidate{}
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.issue.WorkItemID, &c.issue.CreatedAt, &c.updated, &c.archived, &c.principal, &c.terminal, &c.issue.InitialState, &c.issue.HumanAssigned); err != nil {
			rows.Close()
			return out, pgcore.MapError(ctx, err)
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, pgcore.MapError(ctx, err)
	}
	rows.Close()
	out.IssuesMore = len(candidates) > query.Limit
	candidates = candidates[:min(len(candidates), query.Limit)]
	visible := map[tracker.NativeWorkItemID]bool{}
	for _, c := range candidates {
		out.IssuesAfter = c.issue.WorkItemID
		if !c.issue.CreatedAt.Before(query.To) || c.terminal && c.updated.Before(query.From) || query.Live && c.archived && !c.terminal || query.Principal != "" && c.principal != query.Principal {
			continue
		}
		visible[c.issue.WorkItemID] = true
		out.Issues = append(out.Issues, c.issue)
	}
	if len(candidates) == 0 {
		return out, nil
	}
	afterItem, afterSequence := query.EventsAfterItem, query.EventsAfterSequence
	if afterItem == "" {
		afterItem = candidates[0].issue.WorkItemID
	}
	rows, err = tx.DB.Query(ctx, `SELECT e.* FROM collaboration_events e
 WHERE e.organization_id=$1 AND e.project_id=$2 AND (e.work_item_id,e.sequence)>($3,$4) AND e.work_item_id<=$5
 AND (e.type='workflow.transitioned' OR e.type='scheduler.decision' AND e.scheduler_outcome='claimed')
 ORDER BY e.work_item_id,e.sequence LIMIT $6`, tx.Organization, query.ProjectID, afterItem, afterSequence, candidates[len(candidates)-1].issue.WorkItemID, query.Limit+1)
	if err != nil {
		return out, pgcore.MapError(ctx, err)
	}
	events, err := pgx.CollectRows(rows, pgx.RowToStructByName[pgquery.CollaborationEvent])
	if err != nil {
		return out, pgcore.MapError(ctx, err)
	}
	out.EventsMore = len(events) > query.Limit
	events = events[:min(len(events), query.Limit)]
	for _, e := range events {
		out.EventsAfterItem, out.EventsAfterSequence = e.WorkItemID, e.Sequence
		if visible[e.WorkItemID] && e.RecordedAt.Before(query.To) {
			out.Events = append(out.Events, EventRecord(e))
		}
	}
	return out, nil
}
