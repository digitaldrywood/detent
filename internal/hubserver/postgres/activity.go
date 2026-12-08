package postgres

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/hubserver/activitystore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/reportrecords"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *session) ActivitySnapshot(ctx context.Context, filter activitystore.Filter) (activitystore.Snapshot, error) {
	out := activitystore.Snapshot{States: map[tracker.ProjectID][]tracker.NativeState{}, Sequences: map[string]int64{}, Created: map[int64]bool{}}
	if len(filter.Projects) > 100 || filter.Limit < 1 || filter.Limit > activitystore.IssuePopulationLimit || filter.DisplayLimit < 0 || filter.DisplayLimit > activitystore.IssuePopulationLimit || !filter.From.Before(filter.To) || filter.To.After(filter.Now) || filter.To.Sub(filter.From) > 90*24*time.Hour {
		return out, corestore.ErrInvalidPage
	}
	displayLimit := filter.DisplayLimit
	if displayLimit < 1 || displayLimit > filter.Limit {
		displayLimit = filter.Limit
	}
	projects := make([]string, len(filter.Projects))
	for i, id := range filter.Projects {
		projects[i] = string(id)
	}
	if len(projects) == 0 {
		return out, nil
	}
	rows, err := s.db.Query(ctx, `SELECT p.id,p.name,coalesce(w.name,''),coalesce(w.terminal,false),coalesce(w.dispatchable,false),coalesce(w.operator_only,false),coalesce(c.sequence,0)
 FROM projects p
 LEFT JOIN project_workflow_states w ON w.organization_id=p.organization_id AND w.project_id=p.id
 LEFT JOIN project_event_cursors c ON c.organization_id=p.organization_id AND c.project_id=p.id
 WHERE p.organization_id=$1 AND p.id=ANY($2) AND p.deleted_at IS NULL
 ORDER BY p.id,w.board_rank`, s.organization, projects)
	if err != nil {
		return out, mapError(ctx, err)
	}
	projectNames := map[tracker.ProjectID]string{}
	activeProjects := make([]string, 0, len(projects))
	activeProjectIDs := make([]tracker.ProjectID, 0, len(projects))
	var project tracker.ProjectID
	var projectName string
	var state tracker.NativeState
	var sequence int64
	if _, err := pgx.ForEachRow(rows, []any{&project, &projectName, &state.Name, &state.Terminal, &state.Dispatchable, &state.OperatorOnly, &sequence}, func() error {
		if _, seen := projectNames[project]; !seen {
			projectNames[project] = projectName
			activeProjects = append(activeProjects, string(project))
			activeProjectIDs = append(activeProjectIDs, project)
		}
		if state.Name != "" {
			out.States[project] = append(out.States[project], state)
		}
		out.Sequences[string(project)] = sequence
		return nil
	}); err != nil {
		return out, mapError(ctx, err)
	}
	if len(activeProjects) == 0 {
		return out, nil
	}
	if filter.UseTypicalRollups {
		rollups, err := reportrecords.ListActivityTypicalRollups(ctx, s.transactionHandle(), activeProjectIDs, activitystore.TypicalWindowDays)
		if err != nil {
			return out, err
		}
		if activitystore.HasFreshTypicalRollups(rollups, activeProjectIDs, filter.Now) {
			out.TypicalRollups = rollups
			out.TypicalRollupsUsed = true
		}
	}
	if !filter.TypicalOnly {
		if err := s.activityAttempts(ctx, filter, activeProjects, projectNames, displayLimit, &out); err != nil {
			return out, err
		}
	}
	issues := map[int64]activitystore.Issue{}
	liveIssues := map[int64]bool{}
	selectedAttemptIssues := map[int64]bool{}
	for _, attempt := range out.Attempts {
		issues[attempt.IssueID] = activitystore.Issue{ID: attempt.IssueID, ProjectID: attempt.ProjectID, WorkItemID: attempt.WorkItemID, Number: attempt.Number, Title: attempt.Title, ProjectName: attempt.ProjectName}
		if attempt.Live {
			liveIssues[attempt.IssueID] = true
		}
		if attempt.Selected {
			selectedAttemptIssues[attempt.IssueID] = true
		}
	}
	rows, err = s.db.Query(ctx, `SELECT id FROM issues WHERE organization_id=$1 AND native_updated_at>=$2 ORDER BY native_updated_at DESC,id DESC LIMIT $3`, s.organization, filter.From, activitystore.PopulationLimit+1)
	if err != nil {
		return out, mapError(ctx, err)
	}
	recent, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return out, mapError(ctx, err)
	}
	out.IssuesPartial = len(recent) > activitystore.PopulationLimit
	recent = recent[:min(len(recent), activitystore.PopulationLimit)]
	issueLimit := activitystore.IssueFetchLimit(filter.Limit, displayLimit, out.TypicalRollupsUsed)
	if len(recent) > 0 {
		rows, err = s.db.Query(ctx, `SELECT i.id,i.project_id,i.native_id,i.number,i.title,coalesce(i.workflow_state_name,''),i.native_created_at
 FROM (SELECT id FROM unnest($3::bigint[]) WITH ORDINALITY AS recent(id,ord) ORDER BY ord LIMIT $4) recent
 CROSS JOIN LATERAL (SELECT id,project_id,native_id,number,title,workflow_state_name,native_created_at,native_updated_at,archived,actor_principal_id FROM issues i WHERE i.organization_id=$1 AND i.id=recent.id LIMIT 1) i
 CROSS JOIN LATERAL (SELECT 1 FROM project_workflow_states w WHERE w.organization_id=$1 AND w.project_id=i.project_id AND w.name=i.workflow_state_name AND w.terminal LIMIT 1) w
 WHERE i.project_id=ANY($2) AND NOT i.archived AND ($5='' OR i.actor_principal_id=$5)
 ORDER BY i.native_updated_at DESC,i.native_id LIMIT $6`, s.organization, activeProjects, recent, activitystore.PopulationLimit, filter.Principal, issueLimit+1)
		if err != nil {
			return out, mapError(ctx, err)
		}
		var issue activitystore.Issue
		count := 0
		if _, err := pgx.ForEachRow(rows, []any{&issue.ID, &issue.ProjectID, &issue.WorkItemID, &issue.Number, &issue.Title, &issue.State, &issue.CreatedAt}, func() error {
			count++
			if count <= issueLimit {
				issue.ProjectName = projectNames[issue.ProjectID]
				issues[issue.ID] = issue
			} else {
				out.IssuesPartial = true
			}
			return nil
		}); err != nil {
			return out, mapError(ctx, err)
		}
	}
	ids := make([]int64, 0, len(issues))
	for id := range issues {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	if len(ids) == 0 {
		return out, nil
	}
	selectLimit := filter.Limit
	if out.TypicalRollupsUsed {
		selectLimit = min(filter.Limit, len(liveIssues)+issueLimit)
	}
	rows, err = s.db.Query(ctx, `SELECT id,project_id,native_id,coalesce(workflow_state_name,''),native_created_at,native_updated_at FROM issues WHERE organization_id=$1 AND id=ANY($2) ORDER BY native_updated_at DESC,native_id LIMIT $3`, s.organization, ids, selectLimit)
	if err != nil {
		return out, mapError(ctx, err)
	}
	selectedIDs := make([]int64, 0, min(len(ids), filter.Limit))
	for rows.Next() {
		var id int64
		var project tracker.ProjectID
		var item tracker.NativeWorkItemID
		var state string
		var created, updated time.Time
		if err := rows.Scan(&id, &project, &item, &state, &created, &updated); err != nil {
			rows.Close()
			return out, mapError(ctx, err)
		}
		issue := issues[id]
		issue.State = state
		issue.CreatedAt, issue.UpdatedAt = created, updated
		issues[id] = issue
		selectedIDs = append(selectedIDs, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return out, mapError(ctx, err)
	}
	if len(selectedIDs) < len(ids) {
		out.IssuesPartial = true
	}
	ids = selectedIDs
	selectedProjects := make([]string, len(ids))
	selectedItems := make([]string, len(ids))
	for n, id := range ids {
		selectedProjects[n] = string(issues[id].ProjectID)
		selectedItems[n] = string(issues[id].WorkItemID)
	}
	rows, err = s.db.Query(ctx, `SELECT i.id,e.sequence,e.type,e.from_state,e.to_state,e.recorded_at
 FROM (SELECT * FROM unnest($2::bigint[],$5::text[],$6::text[]) AS items(id,project_id,native_id) LIMIT $7)i
 CROSS JOIN LATERAL(SELECT sequence,type,from_state,to_state,recorded_at FROM collaboration_events e
 WHERE e.organization_id=$1 AND e.project_id=i.project_id AND e.work_item_id=i.native_id AND e.type IN('issue.created','workflow.transitioned') AND e.recorded_at<=$3
 ORDER BY e.sequence DESC LIMIT $4)e ORDER BY i.id,e.sequence DESC`, s.organization, ids, filter.Now, activitystore.HistoryLimit+1, selectedProjects, selectedItems, len(ids))
	if err != nil {
		return out, mapError(ctx, err)
	}
	historyCount := map[int64]int{}
	latestTransition := map[int64]activitystore.Transition{}
	var transition activitystore.Transition
	var kind string
	if _, err := pgx.ForEachRow(rows, []any{&transition.IssueID, &transition.Sequence, &kind, &transition.From, &transition.To, &transition.At}, func() error {
		historyCount[transition.IssueID]++
		switch {
		case historyCount[transition.IssueID] > activitystore.HistoryLimit:
			issue := issues[transition.IssueID]
			issue.Partial = true
			issues[transition.IssueID] = issue
			out.IssuesPartial = true
		case kind == "issue.created":
			out.Created[transition.IssueID] = true
		default:
			if prev, ok := latestTransition[transition.IssueID]; !ok || transition.Sequence > prev.Sequence {
				latestTransition[transition.IssueID] = transition
			}
			out.Transitions = append(out.Transitions, transition)
		}
		return nil
	}); err != nil {
		return out, mapError(ctx, err)
	}
	if filter.TypicalOnly {
		for _, id := range ids {
			out.Issues = append(out.Issues, issues[id])
		}
		return out, nil
	}
	attemptIssueIDs := ids
	linkIssueIDs := ids
	if filter.RunnerID == "" && len(ids) > displayLimit {
		attemptIssueIDs, linkIssueIDs = activitystore.SelectDetailIssues(ids, issues, out.States, latestTransition, liveIssues, selectedAttemptIssues, filter.From, filter.To, displayLimit)
	}
	known := map[string]int{}
	for i, a := range out.Attempts {
		known[a.ID] = i
	}
	if len(attemptIssueIDs) > 0 {
		rows, err = s.db.Query(ctx, `SELECT a.id,a.issue_id,coalesce(r.runner_id,''),l.session_id,coalesce(pr.requirement_role,''),a.status,a.started_at,CASE WHEN a.status='running' THEN least(coalesce(l.released_at,l.expires_at),l.expires_at) ELSE a.updated_at END,a.status='running' AND l.released_at IS NULL AND l.renewed_at<=$3 AND l.expires_at>$3,coalesce(f.role,''),coalesce(f.duration_seconds,0),a.status<>'running' AND coalesce(f.phase_timing_status,'')='complete',coalesce(f.runtime_phase,''),f.phase_started_at,coalesce(f.phases_dropped,0),coalesce(f.phase_timing_live,'')
 FROM (SELECT id FROM unnest($2::bigint[]) AS items(id) LIMIT $5)i
 CROSS JOIN LATERAL(SELECT organization_id,id,issue_id,lease_id,status,started_at,updated_at,fencing_token FROM native_attempts a WHERE a.organization_id=$1 AND a.issue_id=i.id ORDER BY a.fencing_token DESC LIMIT $4)a
 JOIN leases l ON l.organization_id=a.organization_id AND l.lease_id=a.lease_id LEFT JOIN runner_lease_assignments r ON r.organization_id=a.organization_id AND r.lease_id=a.lease_id LEFT JOIN provider_reservations pr ON pr.organization_id=a.organization_id AND pr.lease_id=a.lease_id
 LEFT JOIN LATERAL (SELECT latest_event_id FROM report_attempt_facts af WHERE af.organization_id=$1 AND af.attempt_id=a.id LIMIT 1) af ON true
 LEFT JOIN LATERAL (SELECT f.role,f.duration_seconds,f.phase_timing_status,f.runtime_phase,f.phase_started_at,f.phases_dropped,f.phase_timing_live FROM report_event_facts f JOIN collaboration_events e ON e.organization_id=f.organization_id AND e.id=f.event_id WHERE f.organization_id=$1 AND f.event_id=af.latest_event_id AND e.recorded_at<=$3 LIMIT 1) f ON true
 ORDER BY i.id,a.fencing_token DESC`, s.organization, attemptIssueIDs, filter.Now, activitystore.HistoryLimit+1, len(attemptIssueIDs))
		if err != nil {
			return out, mapError(ctx, err)
		}
		attemptCount := map[int64]int{}
		for rows.Next() {
			var a activitystore.Attempt
			var phaseStarted pgtype.Timestamptz
			if err := rows.Scan(&a.ID, &a.IssueID, &a.RunnerID, &a.SessionID, &a.Role, &a.Status, &a.StartedAt, &a.FinishedAt, &a.Live, &a.DurationRole, &a.DurationSeconds, &a.DurationComplete, &a.RuntimePhase, &phaseStarted, &a.PhasesDropped, &a.LiveTimingStatus); err != nil {
				rows.Close()
				return out, mapError(ctx, err)
			}
			if phaseStarted.Valid {
				a.PhaseStartedAt = phaseStarted.Time.UTC()
			}
			attemptCount[a.IssueID]++
			if attemptCount[a.IssueID] > activitystore.HistoryLimit {
				issue := issues[a.IssueID]
				issue.Partial = true
				issues[a.IssueID] = issue
				out.IssuesPartial = true
				continue
			}
			if _, ok := known[a.ID]; !ok {
				issue := issues[a.IssueID]
				a.ProjectID, a.WorkItemID, a.Number, a.Title, a.ProjectName = issue.ProjectID, issue.WorkItemID, issue.Number, issue.Title, issue.ProjectName
				known[a.ID] = len(out.Attempts)
				out.Attempts = append(out.Attempts, a)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return out, mapError(ctx, err)
		}
	}
	issueWindows := activitystore.IssueClockWindows(ids, issues, out.States, out.Transitions, out.Created, filter.Now)
	overlapsByAttempt := activitystore.OverlappingAttempts(out.Attempts)
	slices.SortStableFunc(out.Attempts, func(a, b activitystore.Attempt) int {
		if a.Live != b.Live {
			if a.Live {
				return -1
			}
			return 1
		}
		if a.Selected != b.Selected {
			if a.Selected {
				return -1
			}
			return 1
		}
		aNeedsObject := activitystore.AttemptNeedsObject(a, issueWindows[a.IssueID], overlapsByAttempt[a.ID], filter.Now)
		bNeedsObject := activitystore.AttemptNeedsObject(b, issueWindows[b.IssueID], overlapsByAttempt[b.ID], filter.Now)
		if aNeedsObject != bNeedsObject {
			if aNeedsObject {
				return -1
			}
			return 1
		}
		return cmp.Or(b.StartedAt.Compare(a.StartedAt), cmp.Compare(a.ID, b.ID))
	})
	attemptIDs := []string{}
	for i := range out.Attempts {
		a := &out.Attempts[i]
		if len(attemptIDs) >= activitystore.ObjectLimit || !activitystore.AttemptNeedsObject(*a, issueWindows[a.IssueID], overlapsByAttempt[a.ID], filter.Now) {
			a.SkippedForObjectBudget = true
			continue
		}
		attemptIDs = append(attemptIDs, a.ID)
	}
	byAttempt := map[string]eventstore.Event{}
	if len(attemptIDs) > 0 {
		events, err := s.queries.ActivityLatestRunEvents(ctx, pgquery.ActivityLatestRunEventsParams{OrganizationID: s.organization, AttemptIds: attemptIDs})
		if err != nil {
			return out, mapError(ctx, err)
		}
		for _, row := range events {
			byAttempt[row.AttemptID] = eventRecord(row)
		}
	}
	if len(linkIssueIDs) > 0 {
		linkProjects := make([]string, len(linkIssueIDs))
		linkItems := make([]string, len(linkIssueIDs))
		for n, id := range linkIssueIDs {
			linkProjects[n] = string(issues[id].ProjectID)
			linkItems[n] = string(issues[id].WorkItemID)
		}
		links, err := s.queries.ActivityIssueLinks(ctx, pgquery.ActivityIssueLinksParams{OrganizationID: s.organization, IssueIds: linkIssueIDs, ProjectIds: linkProjects, WorkItemIds: linkItems, IssueCount: int32(len(linkIssueIDs))})
		if err != nil {
			return out, mapError(ctx, err)
		}
		for _, link := range links {
			issue := issues[link.ID]
			if link.WorkspaceID != nil {
				issue.WorkspaceIDs = []string{*link.WorkspaceID}
			}
			issue.ChangeID = link.ChangeID
			issue.PublicationURL = link.PublicationUrl
			issues[link.ID] = issue
		}
	}

	for i := range out.Attempts {
		if event, ok := byAttempt[out.Attempts[i].ID]; ok && event.RecordedAt.Compare(filter.Now) <= 0 {
			out.Attempts[i].Event = &event
		}
	}
	for _, id := range ids {
		out.Issues = append(out.Issues, issues[id])
	}
	return out, nil
}

func (s *session) activityAttempts(ctx context.Context, f activitystore.Filter, projects []string, projectNames map[tracker.ProjectID]string, displayLimit int, out *activitystore.Snapshot) error {
	const limit = activitystore.PopulationLimit
	f.From = f.From.Truncate(time.Microsecond)
	f.To = f.To.Truncate(time.Microsecond)
	var running []string
	var overlapping int
	err := s.db.QueryRow(ctx, `SELECT coalesce(array_agg(id ORDER BY id),'{}'),count(*) FILTER (WHERE updated_at>=$2 AND started_at<$3)
 FROM (SELECT id,updated_at,started_at FROM native_attempts WHERE organization_id=$1 AND status='running' ORDER BY id LIMIT $4) candidates`,
		s.organization, f.From, f.To, limit+1).Scan(&running, &overlapping)
	if err != nil {
		return mapError(ctx, err)
	}
	var finished []string
	if f.IssuesOnly {
		out.Partial = len(running) > limit
		running = running[:min(len(running), limit)]
	} else {
		terminalIDs := func(condition string, args ...any) ([]string, error) {
			rows, err := s.db.Query(ctx, `SELECT id FROM native_attempts WHERE organization_id=$1 AND status<>'running' AND updated_at>=$2 `+condition+` ORDER BY updated_at DESC,id DESC LIMIT $3`, args...)
			if err != nil {
				return nil, mapError(ctx, err)
			}
			ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
			return ids, mapError(ctx, err)
		}
		finished, err = terminalIDs("AND updated_at<$4", s.organization, f.From, limit+1, f.To)
		if err != nil {
			return err
		}
		out.Partial = len(running) > limit || len(finished) > limit
		if len(projects) == 0 {
			return nil
		}
		later, err := terminalIDs("", s.organization, f.To, limit+1)
		if err != nil {
			return err
		}
		out.DurationsPartial = len(later)+len(finished)+overlapping > limit || len(running) > limit
		running = running[:min(len(running), limit)]
		later = later[:min(len(later), limit)]
		finished = finished[:min(len(finished), limit)]

		durationIDs := slices.Concat(later, finished[:min(len(finished), limit-len(later))])
		if len(durationIDs) > 0 {
			durationSQL := `WITH attempt_items AS MATERIALIZED (
 SELECT a.id,a.lease_id,a.status,i.project_id
 FROM (SELECT id FROM unnest($2::text[]) AS wanted(id) LIMIT $7) selected
 CROSS JOIN LATERAL (SELECT id,issue_id,lease_id,status,started_at FROM native_attempts a WHERE a.organization_id=$1 AND a.id=selected.id LIMIT 1) a
 CROSS JOIN LATERAL (SELECT project_id,archived,actor_principal_id FROM issues i WHERE i.organization_id=$1 AND i.id=a.issue_id LIMIT 1) i
 WHERE i.project_id=ANY($3) AND NOT i.archived AND ($5='' OR i.actor_principal_id=$5) AND a.started_at<$4 AND a.status IN ('succeeded','failed')
) SELECT a.project_id,a.id,a.status,coalesce(f.role,''),coalesce(f.duration_seconds,0),coalesce(f.phase_timing_status,'')<>'complete'
 FROM attempt_items a
 LEFT JOIN LATERAL (SELECT latest_event_id FROM report_attempt_facts af WHERE af.organization_id=$1 AND af.attempt_id=a.id AND a.status<>'running' LIMIT 1) af ON true
 LEFT JOIN LATERAL (SELECT f.role,f.duration_seconds,f.phase_timing_status FROM report_event_facts f JOIN collaboration_events e ON e.organization_id=f.organization_id AND e.id=f.event_id WHERE f.organization_id=$1 AND f.event_id=af.latest_event_id AND e.recorded_at<=$6 LIMIT 1) f ON true`
			args := []any{s.organization, durationIDs, projects, f.To, f.Principal, f.Now, len(durationIDs)}
			if f.RunnerID != "" {
				durationSQL = `WITH attempt_items AS MATERIALIZED (
 SELECT a.id,a.lease_id,a.status,i.project_id
 FROM (SELECT id FROM unnest($2::text[]) AS wanted(id) LIMIT $7) selected
 CROSS JOIN LATERAL (SELECT id,issue_id,lease_id,status,started_at FROM native_attempts a WHERE a.organization_id=$1 AND a.id=selected.id LIMIT 1) a
 CROSS JOIN LATERAL (SELECT project_id,archived,actor_principal_id FROM issues i WHERE i.organization_id=$1 AND i.id=a.issue_id LIMIT 1) i
 CROSS JOIN LATERAL (SELECT r.runner_id FROM runner_lease_assignments r WHERE r.organization_id=$1 AND r.lease_id=a.lease_id AND r.runner_id=$8 LIMIT 1) r
 WHERE i.project_id=ANY($3) AND NOT i.archived AND ($5='' OR i.actor_principal_id=$5) AND a.started_at<$4 AND a.status IN ('succeeded','failed')
) SELECT a.project_id,a.id,a.status,coalesce(f.role,''),coalesce(f.duration_seconds,0),coalesce(f.phase_timing_status,'')<>'complete'
 FROM attempt_items a
 LEFT JOIN LATERAL (SELECT latest_event_id FROM report_attempt_facts af WHERE af.organization_id=$1 AND af.attempt_id=a.id AND a.status<>'running' LIMIT 1) af ON true
 LEFT JOIN LATERAL (SELECT f.role,f.duration_seconds,f.phase_timing_status FROM report_event_facts f JOIN collaboration_events e ON e.organization_id=f.organization_id AND e.id=f.event_id WHERE f.organization_id=$1 AND f.event_id=af.latest_event_id AND e.recorded_at<=$6 LIMIT 1) f ON true`
				args = append(args, f.RunnerID)
			}
			rows, err := s.db.Query(ctx, durationSQL, args...)
			if err != nil {
				return mapError(ctx, err)
			}
			for rows.Next() {
				var d activitystore.Duration
				if err := rows.Scan(&d.ProjectID, &d.AttemptID, &d.Status, &d.Role, &d.Seconds, &d.Partial); err != nil {
					rows.Close()
					return mapError(ctx, err)
				}
				out.Durations = append(out.Durations, d)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return mapError(ctx, err)
			}
			slices.SortFunc(out.Durations, func(a, b activitystore.Duration) int { return cmp.Compare(a.AttemptID, b.AttemptID) })
		}
	}

	loadSelected := func(candidateIDs []string, maxRows int, preserveOrder bool) error {
		if len(candidateIDs) == 0 {
			return nil
		}
		var query string
		var args []any
		if preserveOrder {
			query = `SELECT a.id,a.issue_id,i.project_id,i.native_id,i.number,i.title,coalesce(r.runner_id,''),l.session_id,coalesce(pr.requirement_role,''),a.status,a.started_at,
 a.updated_at AS finished_at,false,
 coalesce(f.role,''),coalesce(f.duration_seconds,0),coalesce(f.phase_timing_status,'')='complete',coalesce(f.runtime_phase,''),f.phase_started_at,coalesce(f.phases_dropped,0),coalesce(f.phase_timing_live,'')
 FROM (SELECT id FROM unnest($2::text[]) WITH ORDINALITY AS wanted(id,ord) ORDER BY ord LIMIT $7) selected
 CROSS JOIN LATERAL (SELECT id,issue_id,lease_id,status,started_at,updated_at FROM native_attempts a WHERE a.organization_id=$1 AND a.id=selected.id LIMIT 1) a
 CROSS JOIN LATERAL (SELECT project_id,native_id,number,title,archived,actor_principal_id FROM issues i WHERE i.organization_id=$1 AND i.id=a.issue_id LIMIT 1) i
 CROSS JOIN LATERAL (SELECT l.session_id FROM leases l WHERE l.organization_id=$1 AND l.lease_id=a.lease_id LIMIT 1) l
 LEFT JOIN LATERAL (SELECT r.runner_id FROM runner_lease_assignments r WHERE r.organization_id=$1 AND r.lease_id=a.lease_id LIMIT 1) r ON true
 LEFT JOIN LATERAL (SELECT pr.requirement_role FROM provider_reservations pr WHERE pr.organization_id=$1 AND pr.lease_id=a.lease_id LIMIT 1) pr ON true
 LEFT JOIN LATERAL (SELECT latest_event_id FROM report_attempt_facts af WHERE af.organization_id=$1 AND af.attempt_id=a.id LIMIT 1) af ON true
 LEFT JOIN LATERAL (SELECT f.role,f.duration_seconds,f.phase_timing_status,f.runtime_phase,f.phase_started_at,f.phases_dropped,f.phase_timing_live FROM report_event_facts f JOIN collaboration_events e ON e.organization_id=f.organization_id AND e.id=f.event_id WHERE f.organization_id=$1 AND f.event_id=af.latest_event_id AND e.recorded_at<=$4 LIMIT 1) f ON true
 WHERE i.project_id=ANY($3) AND NOT i.archived AND ($5='' OR i.actor_principal_id=$5) AND ($6='' OR r.runner_id=$6)
 LIMIT $8`
			args = []any{s.organization, candidateIDs, projects, f.Now, f.Principal, f.RunnerID, len(candidateIDs), maxRows + 1}
		} else {
			query = `WITH attempt_items AS MATERIALIZED (
 SELECT a.*,i.project_id,i.native_id,i.number,i.title
 FROM (SELECT id FROM unnest($2::text[]) AS wanted(id) LIMIT $7) selected
 CROSS JOIN LATERAL (SELECT id,issue_id,lease_id,status,started_at,updated_at FROM native_attempts a WHERE a.organization_id=$1 AND a.id=selected.id LIMIT 1) a
 CROSS JOIN LATERAL (SELECT project_id,native_id,number,title,archived,actor_principal_id FROM issues i WHERE i.organization_id=$1 AND i.id=a.issue_id LIMIT 1) i
 WHERE i.project_id=ANY($3) AND NOT i.archived AND ($5='' OR i.actor_principal_id=$5)
) SELECT a.id,a.issue_id,a.project_id,a.native_id,a.number,a.title,coalesce(r.runner_id,''),l.session_id,coalesce(pr.requirement_role,''),a.status,a.started_at,
 least(coalesce(l.released_at,l.expires_at),l.expires_at) AS finished_at,
 l.released_at IS NULL AND l.renewed_at<=$4 AND l.expires_at>$4,
 coalesce(f.role,''),coalesce(f.duration_seconds,0),false,coalesce(f.runtime_phase,''),f.phase_started_at,coalesce(f.phases_dropped,0),coalesce(f.phase_timing_live,'')
 FROM attempt_items a
 CROSS JOIN LATERAL (SELECT l.session_id,l.released_at,l.renewed_at,l.expires_at FROM leases l WHERE l.organization_id=$1 AND l.lease_id=a.lease_id LIMIT 1) l
 LEFT JOIN LATERAL (SELECT r.runner_id FROM runner_lease_assignments r WHERE r.organization_id=$1 AND r.lease_id=a.lease_id LIMIT 1) r ON true
 LEFT JOIN LATERAL (SELECT pr.requirement_role FROM provider_reservations pr WHERE pr.organization_id=$1 AND pr.lease_id=a.lease_id LIMIT 1) pr ON true
 LEFT JOIN LATERAL (SELECT latest_event_id FROM report_attempt_facts af WHERE af.organization_id=$1 AND af.attempt_id=a.id LIMIT 1) af ON true
 LEFT JOIN LATERAL (SELECT f.role,f.duration_seconds,f.runtime_phase,f.phase_started_at,f.phases_dropped,f.phase_timing_live FROM report_event_facts f JOIN collaboration_events e ON e.organization_id=f.organization_id AND e.id=f.event_id WHERE f.organization_id=$1 AND f.event_id=af.latest_event_id AND e.recorded_at<=$4 LIMIT 1) f ON true
 WHERE ($6='' OR r.runner_id=$6)
 ORDER BY finished_at DESC,a.id DESC`
			args = []any{s.organization, candidateIDs, projects, f.Now, f.Principal, f.RunnerID, len(candidateIDs)}
		}
		rows, err := s.db.Query(ctx, query, args...)
		if err != nil {
			return mapError(ctx, err)
		}
		defer rows.Close()
		count := 0
		for rows.Next() {
			var a activitystore.Attempt
			var phaseStarted pgtype.Timestamptz
			if err := rows.Scan(&a.ID, &a.IssueID, &a.ProjectID, &a.WorkItemID, &a.Number, &a.Title, &a.RunnerID, &a.SessionID, &a.Role, &a.Status, &a.StartedAt, &a.FinishedAt, &a.Live, &a.DurationRole, &a.DurationSeconds, &a.DurationComplete, &a.RuntimePhase, &phaseStarted, &a.PhasesDropped, &a.LiveTimingStatus); err != nil {
				return mapError(ctx, err)
			}
			if phaseStarted.Valid {
				a.PhaseStartedAt = phaseStarted.Time.UTC()
			}
			a.ProjectName = projectNames[a.ProjectID]
			if f.IssuesOnly && !a.Live {
				continue
			}
			if !a.Live && (a.FinishedAt.Before(f.From) || !a.FinishedAt.Before(f.To)) {
				continue
			}
			if count == maxRows {
				out.Partial = true
				continue
			}
			count++
			a.Selected = !f.IssuesOnly
			out.Attempts = append(out.Attempts, a)
		}
		return mapError(ctx, rows.Err())
	}

	if err := loadSelected(running, f.Limit, false); err != nil {
		return err
	}
	if !f.IssuesOnly {
		if err := loadSelected(finished, displayLimit, true); err != nil {
			return err
		}
	}
	return nil
}
