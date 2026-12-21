package postgres

import (
	"context"
	"encoding/hex"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *session) PutWorkItemFacts(ctx context.Context, facts claimstore.WorkItemFacts) error {
	if err := s.checkOrganization(facts.OrganizationID); err != nil {
		return err
	}
	if facts.ProjectID == "" || facts.WorkItemID == "" || facts.DispatchWaitSince != nil && facts.DispatchWaitSince.IsZero() {
		return claimstore.ErrInvalidCandidateFact
	}
	for _, raw := range facts.Assignees {
		if strings.TrimSpace(raw) == "" {
			return claimstore.ErrInvalidCandidateFact
		}
	}
	_, err := s.db.Exec(ctx, `INSERT INTO issue_claim_facts
 (organization_id,project_id,work_item_id,author_login,repository,assignees,dispatch_wait_since)
 VALUES($1,$2,$3,$4,$5,$6,$7)
 ON CONFLICT(organization_id,project_id,work_item_id) DO UPDATE SET
 author_login=EXCLUDED.author_login,repository=EXCLUDED.repository,assignees=EXCLUDED.assignees,dispatch_wait_since=EXCLUDED.dispatch_wait_since`,
		s.organization, facts.ProjectID, facts.WorkItemID, strings.ToLower(strings.TrimSpace(facts.Author)), strings.ToLower(strings.TrimSpace(facts.Repository)), normalizedClaimValues(facts.Assignees), facts.DispatchWaitSince)
	if err != nil {
		return mapError(ctx, err)
	}
	return nil
}

func (s *session) CreateWorkItemWithClaimFacts(ctx context.Context, item corestore.WorkItem, labels []string, facts claimstore.WorkItemFacts, queue claimstore.QueueEntry) (corestore.WorkItem, error) {
	if item.OrganizationID != s.organization || facts.OrganizationID != s.organization || queue.OrganizationID != s.organization || item.ProjectID != facts.ProjectID || item.ProjectID != queue.ProjectID || item.NativeID != facts.WorkItemID || item.NativeID != queue.WorkItemID {
		return corestore.WorkItem{}, corestore.ErrTenantMismatch
	}
	created, err := s.CreateWorkItem(ctx, item)
	if err != nil {
		return corestore.WorkItem{}, err
	}
	if err := s.SetWorkItemLabels(ctx, item.ProjectID, item.NativeID, labels); err != nil {
		return corestore.WorkItem{}, err
	}
	if err := s.PutWorkItemFacts(ctx, facts); err != nil {
		return corestore.WorkItem{}, err
	}
	if queue.DispatchWaitSince == nil && facts.DispatchWaitSince != nil {
		queue.DispatchWaitSince = facts.DispatchWaitSince
	}
	if err := s.PutQueueEntry(ctx, queue); err != nil {
		return corestore.WorkItem{}, err
	}
	return created, nil
}

func (s *session) WorkItemFacts(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID) (claimstore.WorkItemFacts, error) {
	var facts claimstore.WorkItemFacts
	var assignees []string
	var wait pgtype.Timestamptz
	err := s.db.QueryRow(ctx, `SELECT organization_id,project_id,work_item_id,author_login,repository,assignees,dispatch_wait_since
	 FROM issue_claim_facts WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3`, s.organization, project, item).
		Scan(&facts.OrganizationID, &facts.ProjectID, &facts.WorkItemID, &facts.Author, &facts.Repository, &assignees, &wait)
	if err != nil {
		return claimstore.WorkItemFacts{}, mapError(ctx, err)
	}
	facts.Assignees = assignees
	if wait.Valid {
		facts.DispatchWaitSince = &wait.Time
	}
	return facts, nil
}

func (s *session) QueueEntry(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID, scope string) (claimstore.QueueEntry, error) {
	var entry claimstore.QueueEntry
	var priority pgtype.Int8
	var wait pgtype.Timestamptz
	err := s.db.QueryRow(ctx, `SELECT organization_id,project_id,work_item_id,scope,state,rank,priority_override,created_at,updated_at,dispatch_wait_since
 FROM queue_entries WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3 AND scope=$4`, s.organization, project, item, scope).
		Scan(&entry.OrganizationID, &entry.ProjectID, &entry.WorkItemID, &entry.Scope, &entry.State, &entry.Rank, &priority, &entry.CreatedAt, &entry.UpdatedAt, &wait)
	if err != nil {
		return claimstore.QueueEntry{}, mapError(ctx, err)
	}
	if priority.Valid {
		entry.Priority = &priority.Int64
	}
	if wait.Valid {
		entry.DispatchWaitSince = &wait.Time
	}
	return entry, nil
}

func (s *session) PutQueueEntry(ctx context.Context, entry claimstore.QueueEntry) error {
	if err := s.checkOrganization(entry.OrganizationID); err != nil {
		return err
	}
	if entry.ProjectID == "" || entry.WorkItemID == "" || strings.TrimSpace(entry.Scope) == "" || strings.TrimSpace(entry.State) == "" || entry.CreatedAt.IsZero() || entry.UpdatedAt.Before(entry.CreatedAt) || entry.Priority != nil && (*entry.Priority < 0 || *entry.Priority > 3) {
		return claimstore.ErrInvalidCandidateFact
	}
	_, err := s.db.Exec(ctx, `INSERT INTO queue_entries
 (organization_id,project_id,work_item_id,scope,state,rank,priority_override,created_at,updated_at,dispatch_wait_since)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
 ON CONFLICT(organization_id,scope,work_item_id) DO UPDATE SET
 project_id=EXCLUDED.project_id,state=EXCLUDED.state,rank=EXCLUDED.rank,
 priority_override=EXCLUDED.priority_override,updated_at=EXCLUDED.updated_at,
 dispatch_wait_since=EXCLUDED.dispatch_wait_since`,
		s.organization, entry.ProjectID, entry.WorkItemID, entry.Scope, entry.State, entry.Rank, entry.Priority, entry.CreatedAt, entry.UpdatedAt, entry.DispatchWaitSince)
	return mapError(ctx, err)
}

func (s *session) DeleteQueueEntry(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID, scope string) error {
	if project == "" || item == "" || strings.TrimSpace(scope) == "" {
		return claimstore.ErrInvalidCandidateFact
	}
	result, err := s.db.Exec(ctx, `DELETE FROM queue_entries WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3 AND scope=$4`, s.organization, project, item, scope)
	if err != nil {
		return mapError(ctx, err)
	}
	count := result.RowsAffected()
	if count == 0 {
		return corestore.ErrNotFound
	}
	return nil
}

func (s *session) SelectionCursor(ctx context.Context, runnerID string, project tracker.ProjectID) (claimstore.SelectionCursor, error) {
	var cursor claimstore.SelectionCursor
	err := s.db.QueryRow(ctx, `SELECT organization_id,runner_id,project_id,source_revision,
 priority,state_rank,label_rank,aging_boost,landing_rank,lane_rank,unblocker_rank,rank,created_at,work_item_id,cursor_source_revision,revision
 FROM runner_selection_cursors WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3`, s.organization, runnerID, project).
		Scan(&cursor.OrganizationID, &cursor.RunnerID, &cursor.ProjectID, &cursor.SourceRevision,
			&cursor.Position.Priority, &cursor.Position.StateRank, &cursor.Position.LabelRank, &cursor.Position.AgingBoost,
			&cursor.Position.LandingRank, &cursor.Position.LaneRank, &cursor.Position.UnblockerRank, &cursor.Position.Rank,
			&cursor.Position.Created, &cursor.Position.WorkItemID, &cursor.Position.SourceRevision, &cursor.Revision)
	if err != nil {
		return claimstore.SelectionCursor{}, mapError(ctx, err)
	}
	return cursor, nil
}

func (s *session) PutSelectionCursor(ctx context.Context, cursor claimstore.SelectionCursor, expectedRevision int64) (bool, error) {
	if err := s.checkOrganization(cursor.OrganizationID); err != nil {
		return false, err
	}
	if cursor.RunnerID == "" || cursor.ProjectID == "" || expectedRevision < 0 || cursor.Revision != expectedRevision || len(cursor.SourceRevision) != 64 {
		return false, claimstore.ErrInvalidCandidateFact
	}
	if _, err := hex.DecodeString(cursor.SourceRevision); err != nil {
		return false, claimstore.ErrInvalidCandidateFact
	}
	if cursor.Position.WorkItemID == "" {
		if cursor.Position.SourceRevision != 0 {
			return false, claimstore.ErrInvalidCandidateFact
		}
	} else if cursor.Position.SourceRevision <= 0 || cursor.Position.Created.IsZero() {
		return false, claimstore.ErrInvalidCandidateFact
	}
	cursor.Revision = expectedRevision + 1
	result, err := s.db.Exec(ctx, `INSERT INTO runner_selection_cursors
 (organization_id,runner_id,project_id,source_revision,priority,state_rank,label_rank,aging_boost,landing_rank,lane_rank,unblocker_rank,rank,created_at,work_item_id,cursor_source_revision,revision)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
 ON CONFLICT(organization_id,runner_id,project_id) DO UPDATE SET
 source_revision=EXCLUDED.source_revision,priority=EXCLUDED.priority,state_rank=EXCLUDED.state_rank,label_rank=EXCLUDED.label_rank,
 aging_boost=EXCLUDED.aging_boost,landing_rank=EXCLUDED.landing_rank,lane_rank=EXCLUDED.lane_rank,
 unblocker_rank=EXCLUDED.unblocker_rank,rank=EXCLUDED.rank,created_at=EXCLUDED.created_at,work_item_id=EXCLUDED.work_item_id,
 cursor_source_revision=EXCLUDED.cursor_source_revision,revision=EXCLUDED.revision
 WHERE runner_selection_cursors.revision=$17`, s.organization, cursor.RunnerID, cursor.ProjectID, cursor.SourceRevision,
		cursor.Position.Priority, cursor.Position.StateRank, cursor.Position.LabelRank, cursor.Position.AgingBoost,
		cursor.Position.LandingRank, cursor.Position.LaneRank, cursor.Position.UnblockerRank, cursor.Position.Rank,
		recordTime(cursor.Position.Created), cursor.Position.WorkItemID, cursor.Position.SourceRevision, cursor.Revision, expectedRevision)
	if err != nil {
		return false, mapError(ctx, err)
	}
	rows := result.RowsAffected()
	return rows == 1, nil
}

const unclassifiedSource = `EXISTS(SELECT 1 FROM (SELECT a.checkpoint_preserves_source FROM native_attempts a WHERE a.organization_id=i.organization_id AND a.issue_id=i.id AND a.checkpoint_object_key IS NOT NULL AND a.checkpoint_preserves_source IS DISTINCT FROM FALSE ORDER BY a.fencing_token DESC LIMIT 1) source WHERE source.checkpoint_preserves_source IS NULL)`

const currentDispatchSatisfied = `(lower(trim(ws.name)) NOT IN ('rework','merging') AND EXISTS(SELECT 1 FROM (SELECT a.id,a.lease_id,a.fencing_token,a.status,a.work_item_revision,a.dispatch_generation,a.claim_disposition,a.verdict_disposition FROM native_attempts a WHERE a.organization_id=i.organization_id AND a.issue_id=i.id ORDER BY a.fencing_token DESC LIMIT 1) latest
 WHERE latest.status='succeeded' AND latest.work_item_revision>=i.revision AND latest.dispatch_generation>=i.dispatch_generation
 AND (latest.claim_disposition IN ('human_action','recorded_acceptance') OR (latest.claim_disposition='' AND i.dispatch_requested_at IS NOT NULL AND (latest.verdict_disposition='landed' OR EXISTS(
 SELECT 1 FROM conversations c WHERE c.organization_id=i.organization_id AND c.project_id=i.project_id AND c.work_item_id=i.native_id AND c.deleted_at IS NULL
 AND c.execution_status='completed' AND c.execution_settled AND c.execution_attempt_id=latest.id AND c.execution_lease_id=latest.lease_id AND c.execution_fencing_token=latest.fencing_token))))
 AND NOT EXISTS(SELECT 1 FROM (SELECT ev.landing_waiting FROM collaboration_events ev WHERE ev.organization_id=i.organization_id AND ev.project_id=i.project_id AND ev.work_item_id=i.native_id AND ev.attempt_id=latest.id AND ev.run_id<>'' ORDER BY ev.attempt_id,ev.sequence DESC LIMIT 1) run WHERE run.landing_waiting)))`

func (s *session) CandidatePage(ctx context.Context, query claimstore.CandidateQuery) (claimstore.CandidatePage, error) {
	if query.ProjectID == "" || query.Limit < 1 || query.Limit > corestore.MaxPageSize || query.AvailableAt.IsZero() || len(query.WorkItemIDs) > 100 {
		return claimstore.CandidatePage{}, claimstore.ErrInvalidCandidateQuery
	}
	if query.AfterWorkItemID != "" {
		if query.After != (claimstore.CandidateCursor{}) || query.WorkItemID != "" || query.IncludeLeasedAnchor {
			return claimstore.CandidatePage{}, claimstore.ErrInvalidCandidateQuery
		}
		anchorQuery := query
		anchorQuery.WorkItemID = query.AfterWorkItemID
		anchorQuery.AfterWorkItemID = ""
		anchorQuery.IncludeLeasedAnchor, anchorQuery.ExcludeSatisfiedAnchor = true, true
		anchorQuery.Limit = 1
		anchor, err := s.CandidatePage(ctx, anchorQuery)
		if err != nil {
			return claimstore.CandidatePage{}, err
		}
		if len(anchor.Items) != 1 {
			return claimstore.CandidatePage{}, corestore.ErrInvalidCursor
		}
		query.After = anchor.Next
	}
	const order = "(CASE WHEN @runner THEN lane ELSE 0 END),priority,aging,(CASE WHEN @runner THEN 0 ELSE landing END),created,state_rank,label_rank,unblocker_rank,rank,native_id"
	const statement = `WITH candidates AS (
 SELECT i.id,i.revision,i.number,i.native_id,lower(trim(ws.name)) AS state,f.author_login,f.repository,f.assignees,
 COALESCE(q.rank,'') AS rank,CASE WHEN q.priority_override BETWEEN 0 AND 3 THEN q.priority_override+1 ELSE 5 END::bigint AS priority,
 CASE WHEN @rankStates THEN COALESCE(array_position(@statePriority::text[],lower(trim(ws.name))),2147483647) ELSE 0 END::bigint AS state_rank,
 CASE WHEN @rankLabels THEN COALESCE((SELECT min(array_position(@labelPriority::text[],lower(btrim(l.label)))) FROM issue_labels l
 WHERE l.organization_id=i.organization_id AND l.project_id=i.project_id AND l.work_item_id=i.native_id AND lower(btrim(l.label))=ANY(@labelPriority::text[])),2147483647) ELSE 0 END::bigint AS label_rank,
 CASE WHEN ps.aging_enabled THEN -LEAST(3,GREATEST(0,FLOOR(EXTRACT(EPOCH FROM (@availableAt::timestamptz-COALESCE(f.dispatch_wait_since,@availableAt)))/86400)::bigint)) ELSE 0 END AS aging,
 CASE WHEN lower(trim(ws.name))='merging' THEN 0 ELSE 1 END::bigint AS landing,
 CASE WHEN p.profile='github_compatible' AND lower(trim(ws.name))='merging' THEN 0 WHEN lower(trim(ws.name))='rework' THEN 1 WHEN lower(trim(ws.name))='in progress' THEN 2 ELSE 3 END::bigint AS lane,
 COALESCE(q.created_at,i.native_created_at) AS created,f.dispatch_wait_since,
 CASE WHEN @prioritizeUnblockers THEN (SELECT count(*) FROM issue_dependencies d JOIN issues dependent ON dependent.organization_id=d.organization_id AND dependent.project_id=d.dependent_project_id AND dependent.id=d.dependent_issue_id JOIN project_workflow_states dependent_state ON dependent_state.organization_id=dependent.organization_id AND dependent_state.project_id=dependent.project_id AND dependent_state.name=dependent.workflow_state_name WHERE d.organization_id=i.organization_id AND d.blocker_project_id=i.project_id AND d.blocker_issue_id=i.id AND dependent.archived=false AND dependent_state.terminal=false) ELSE 0::bigint END AS unblockers,
 ((@unclassified OR (@recordedRecovery AND @item<>'' AND lower(trim(ws.name))='blocked')) AND ` + unclassifiedSource + `) AS source_unclassified
 FROM issues i JOIN projects p ON p.organization_id=i.organization_id AND p.id=i.project_id
 JOIN project_settings ps ON ps.organization_id=p.organization_id AND ps.project_id=p.id
 JOIN project_workflow_states ws ON ws.organization_id=i.organization_id AND ws.project_id=i.project_id AND ws.name=i.workflow_state_name
 JOIN issue_claim_facts f ON f.organization_id=i.organization_id AND f.project_id=i.project_id AND f.work_item_id=i.native_id
 LEFT JOIN LATERAL (SELECT e.scope,e.rank,e.priority_override,e.created_at FROM queue_entries e WHERE e.organization_id=i.organization_id AND e.project_id=i.project_id AND e.work_item_id=i.native_id AND (@scope='' OR e.scope=@scope) ORDER BY CASE WHEN e.scope=@scope THEN 0 ELSE 1 END,e.scope LIMIT 1) q ON true
 CROSS JOIN LATERAL (
 SELECT @recordedRecovery AND p.profile='native' AND lower(trim(ws.name))='blocked' AS recorded_recovery,
 CASE WHEN @legacyStop::text<>'' AND p.profile='native' AND NOT ws.operator_only THEN (
 SELECT a.status='succeeded' AND COALESCE(a.identity_execution_role,a.identity_role)='plan' FROM native_attempts a
 WHERE a.organization_id=i.organization_id AND a.project_id=i.project_id AND a.issue_id=i.id ORDER BY a.fencing_token DESC LIMIT 1
 ) ELSE false END AS legacy_plan,
 @runner AND NOT @workspace AND NOT ws.operator_only AND lower(trim(ws.name))='merging' AS landing_recovery
 ) eligibility
 CROSS JOIN LATERAL (SELECT eligibility.legacy_plan AND lower(trim(ws.name))=lower(trim(@legacyStop)) AS legacy_stop) continuation
 WHERE i.organization_id=@org AND i.project_id=@project AND (p.profile='native' OR (p.profile='github_compatible' AND ps.repository_enabled AND lower(f.repository)=lower(ps.repository))) AND p.deleted_at IS NULL AND (NOT ps.paused OR (ps.pause_exit_at IS NOT NULL AND ps.pause_exit_at<=@availableAt) OR (ps.pause_exit_issue_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM issues ei LEFT JOIN project_workflow_states ews ON ews.organization_id=ei.organization_id AND ews.project_id=ei.project_id AND ews.name=ei.workflow_state_name WHERE ei.organization_id=ps.organization_id AND ei.project_id=ps.project_id AND ei.native_id=ps.pause_exit_issue_id AND ei.archived=false AND COALESCE(ews.terminal,false)=false))) AND i.archived=false AND (ws.dispatchable OR eligibility.recorded_recovery OR continuation.legacy_stop) AND ws.terminal=false AND lower(trim(ws.name))<>'cancelled'
 AND (NOT p.require_dependencies OR NOT EXISTS(SELECT 1 FROM issue_dependencies d JOIN issues blocker ON blocker.organization_id=d.organization_id AND blocker.project_id=d.blocker_project_id AND blocker.id=d.blocker_issue_id LEFT JOIN project_workflow_states blocker_state ON blocker_state.organization_id=blocker.organization_id AND blocker_state.project_id=blocker.project_id AND blocker_state.name=blocker.workflow_state_name WHERE d.organization_id=i.organization_id AND d.dependent_project_id=i.project_id AND d.dependent_issue_id=i.id AND (blocker_state.name IS NULL OR blocker_state.terminal=false)))
 AND NOT EXISTS(SELECT 1 FROM github_imports g WHERE g.organization_id=i.organization_id AND g.project_id=i.project_id AND g.work_item_id=i.native_id AND g.work_item_id<>'' AND g.intake_pending)
 AND (q.scope IS NOT NULL OR @scope='' OR continuation.legacy_stop)
 AND ((@workspace AND EXISTS(SELECT 1 FROM workspace_items wi WHERE wi.organization_id=i.organization_id AND wi.project_id=i.project_id AND wi.work_item_id=i.native_id AND wi.closed_at IS NULL))
 OR (NOT @workspace AND NOT EXISTS(SELECT 1 FROM workspace_items wi WHERE wi.organization_id=i.organization_id AND wi.project_id=i.project_id AND wi.work_item_id=i.native_id)))
 AND (@includeLeased OR NOT EXISTS(SELECT 1 FROM leases l WHERE l.organization_id=i.organization_id AND l.issue_id=i.id AND l.released_at IS NULL AND l.expires_at>@availableAt))
 AND (@includeLeased OR @runnerID::text='' OR NOT EXISTS(SELECT 1 FROM native_pre_provider_retries pr WHERE pr.organization_id=i.organization_id AND pr.project_id=i.project_id AND pr.issue_id=i.id AND pr.runner_id IN (@runnerID,'*') AND pr.retry_eligible_at>@availableAt))
 AND (NOT @excludeSatisfied OR NOT ` + currentDispatchSatisfied + ` OR eligibility.recorded_recovery OR eligibility.legacy_plan)
 AND (NOT @runner OR @workspace OR p.profile='github_compatible' OR lower(trim(ws.name))<>'merging' OR eligibility.landing_recovery)
 AND (cardinality(@states::text[])=0 OR lower(trim(ws.name))=ANY(@states) OR eligibility.recorded_recovery OR eligibility.landing_recovery)
 AND (cardinality(@authors::text[])=0 OR f.author_login=ANY(@authors))
 AND (cardinality(@repositories::text[])=0 OR f.repository=ANY(@repositories))
 AND (CASE WHEN @filterAssignees THEN f.assignees && @assignees::text[] WHEN @runner AND NOT @includeAssigned THEN coalesce(cardinality(f.assignees),0)=0 ELSE true END)
 AND (cardinality(@includeLabels::text[])=0 OR NOT EXISTS (SELECT 1 FROM unnest(@includeLabels::text[]) required(label) WHERE NOT EXISTS
 (SELECT 1 FROM issue_labels l WHERE l.organization_id=i.organization_id AND l.project_id=i.project_id AND l.work_item_id=i.native_id AND lower(btrim(l.label))=required.label)))
 AND (cardinality(@excludeLabels::text[])=0 OR NOT EXISTS(SELECT 1 FROM issue_labels l WHERE l.organization_id=i.organization_id AND l.project_id=i.project_id AND l.work_item_id=i.native_id AND lower(btrim(l.label))=ANY(@excludeLabels::text[])))
 AND (@item::text='' OR i.native_id=@item) AND (coalesce(cardinality(@items::text[]),0)=0 OR i.native_id=ANY(@items))
 ), ranked AS (SELECT candidates.*,CASE WHEN @prioritizeUnblockers THEN -unblockers ELSE 0 END AS unblocker_rank FROM candidates),
 page AS MATERIALIZED (
 SELECT id,revision,number,native_id,state,author_login,repository,assignees,rank,priority,state_rank,label_rank,aging,landing,lane,created,dispatch_wait_since,unblockers,unblocker_rank,source_unclassified
 FROM ranked WHERE @afterItem::text='' OR (` + order + `) > (CASE WHEN @runner THEN @afterLane::bigint ELSE 0 END,@afterPriority::bigint,@afterAging::bigint,
 CASE WHEN @runner THEN 0 ELSE @afterLanding::bigint END,@afterCreated::timestamptz,@afterState::bigint,@afterLabel::bigint,@afterUnblocker::bigint,@afterRank::text,@afterItem)
 ORDER BY ` + order + ` LIMIT @limit
 )
 SELECT page.id,page.revision,page.number,page.native_id,page.state,page.author_login,page.repository,page.assignees,
 ARRAY(SELECT l.label FROM issue_labels l WHERE l.organization_id=@org AND l.project_id=@project AND l.work_item_id=page.native_id ORDER BY l.label) AS labels,
 page.rank,page.priority,page.state_rank,page.label_rank,page.aging,page.landing,page.lane,page.created,page.dispatch_wait_since,
 CASE WHEN @prioritizeUnblockers THEN page.unblockers ELSE (SELECT count(*) FROM issue_dependencies d JOIN issues dependent ON dependent.organization_id=d.organization_id AND dependent.project_id=d.dependent_project_id AND dependent.id=d.dependent_issue_id JOIN project_workflow_states dependent_state ON dependent_state.organization_id=dependent.organization_id AND dependent_state.project_id=dependent.project_id AND dependent_state.name=dependent.workflow_state_name WHERE d.organization_id=@org AND d.blocker_project_id=@project AND d.blocker_issue_id=page.id AND dependent.archived=false AND dependent_state.terminal=false) END AS unblockers,
 page.unblocker_rank,page.source_unclassified
 FROM page ORDER BY ` + order
	rows, err := s.db.Query(ctx, statement, pgx.NamedArgs{
		"org": s.organization, "project": query.ProjectID, "scope": query.Scope, "workspace": query.WorkspaceLane,
		"rankStates": len(query.StatePriority) > 0, "statePriority": normalizedClaimValues(query.StatePriority),
		"rankLabels": len(query.LabelPriority) > 0, "labelPriority": normalizedClaimValues(query.LabelPriority),
		"availableAt": query.AvailableAt, "unclassified": query.IncludeUnclassifiedSource, "includeLeased": query.IncludeLeasedAnchor,
		"recordedRecovery": query.IncludeRecordedRecovery, "legacyStop": query.LegacyPlanStop,
		"excludeSatisfied": !query.IncludeLeasedAnchor && query.WorkItemID == "" || query.ExcludeSatisfiedAnchor,
		"states":           normalizedClaimValues(query.States), "authors": normalizedClaimValues(query.Authors), "repositories": normalizedClaimValues(query.Repositories),
		"filterAssignees": len(query.Assignees) > 0, "assignees": normalizedClaimValues(query.Assignees), "includeLabels": normalizedClaimValues(query.IncludeLabels), "excludeLabels": normalizedClaimValues(query.ExcludeLabels),
		"item": query.WorkItemID, "items": query.WorkItemIDs, "runner": query.RunnerSelection, "includeAssigned": query.IncludeAssigned, "runnerID": query.RunnerID, "prioritizeUnblockers": query.PrioritizeUnblockers,
		"afterItem": query.After.WorkItemID, "afterLane": query.After.LaneRank, "afterPriority": query.After.Priority, "afterAging": query.After.AgingBoost,
		"afterLanding": query.After.LandingRank, "afterCreated": query.After.Created, "afterState": query.After.StateRank, "afterLabel": query.After.LabelRank,
		"afterUnblocker": query.After.UnblockerRank, "afterRank": query.After.Rank, "limit": query.Limit,
	})
	if err != nil {
		return claimstore.CandidatePage{}, mapError(ctx, err)
	}
	defer rows.Close()
	page := claimstore.CandidatePage{}
	for rows.Next() {
		var item claimstore.Candidate
		var assignees, labels []string
		var wait pgtype.Timestamptz
		if err := rows.Scan(&item.ID, &item.Revision, &item.Number, &item.WorkItemID, &item.State, &item.Author, &item.Repository, &assignees, &labels, &item.Rank, &item.Priority, &item.StateRank, &item.LabelRank, &item.AgingBoost, &item.LandingRank, &item.LaneRank, &item.CreatedAt, &wait, &item.Unblockers, &item.UnblockerRank, &item.SourceUnclassified); err != nil {
			return claimstore.CandidatePage{}, mapError(ctx, err)
		}
		item.OrganizationID = s.organization
		item.ProjectID = query.ProjectID
		item.Assignees = assignees
		item.Labels = labels
		if wait.Valid {
			value := wait.Time
			item.DispatchWaitSince = &value
		}
		page.Items = append(page.Items, item)
		page.Next = claimstore.CandidateCursor{Priority: item.Priority, StateRank: item.StateRank, LabelRank: item.LabelRank, AgingBoost: item.AgingBoost, LandingRank: item.LandingRank, LaneRank: item.LaneRank, UnblockerRank: item.UnblockerRank, Rank: item.Rank, Created: item.CreatedAt, WorkItemID: item.WorkItemID, SourceRevision: item.Revision}
	}
	if err := rows.Err(); err != nil {
		return claimstore.CandidatePage{}, mapError(ctx, err)
	}
	return page, nil
}

const (
	shortlistSeekLaneExpr  = "q.list_lane"
	shortlistSeekOrder     = shortlistSeekLaneExpr + ",q.list_priority,q.created_at,q.list_rank,q.project_id,q.work_item_id"
	shortlistCandidateCols = `SELECT i.id,i.project_id,i.revision,i.number,i.native_id,lower(trim(ws.name)) AS state,f.author_login,f.repository,f.assignees,
  COALESCE(q.rank,'') AS rank,CASE WHEN q.priority_override BETWEEN 0 AND 3 THEN q.priority_override+1 ELSE 5 END::bigint AS priority,
  CASE WHEN @rankStates THEN COALESCE(array_position(@statePriority::text[],lower(trim(ws.name))),2147483647) ELSE 0 END::bigint AS state_rank,
  CASE WHEN @rankLabels THEN COALESCE((SELECT min(array_position(@labelPriority::text[],lower(btrim(l.label)))) FROM issue_labels l
   WHERE l.organization_id=i.organization_id AND l.project_id=i.project_id AND l.work_item_id=i.native_id AND lower(btrim(l.label))=ANY(@labelPriority::text[])),2147483647) ELSE 0 END::bigint AS label_rank,
  CASE WHEN ap.aging_enabled THEN -LEAST(3,GREATEST(0,FLOOR(EXTRACT(EPOCH FROM (@availableAt::timestamptz-COALESCE(q.dispatch_wait_since,f.dispatch_wait_since,@availableAt)))/86400)::bigint)) ELSE 0 END AS aging,
  CASE WHEN lower(trim(ws.name))='merging' THEN 0 ELSE 1 END::bigint AS landing,
  CASE WHEN ap.profile='github_compatible' AND lower(trim(ws.name))='merging' THEN 0 WHEN lower(trim(ws.name))='rework' THEN 1 WHEN lower(trim(ws.name))='in progress' THEN 2 ELSE 3 END::bigint AS lane,
  q.created_at AS created,COALESCE(q.dispatch_wait_since,f.dispatch_wait_since) AS dispatch_wait_since,
  CASE WHEN @prioritizeUnblockers THEN (SELECT count(*) FROM issue_dependencies d JOIN issues dependent ON dependent.organization_id=d.organization_id AND dependent.project_id=d.dependent_project_id AND dependent.id=d.dependent_issue_id JOIN project_workflow_states dependent_state ON dependent_state.organization_id=dependent.organization_id AND dependent_state.project_id=dependent.project_id AND dependent_state.name=dependent.workflow_state_name WHERE d.organization_id=i.organization_id AND d.blocker_project_id=i.project_id AND d.blocker_issue_id=i.id AND dependent.archived=false AND dependent_state.terminal=false) ELSE 0::bigint END AS unblockers,
  ap.preferred`
	shortlistCommonFilters = `
  AND (ap.profile='native' OR lower(f.repository)=lower(ap.repository))
  AND i.archived=false AND (ws.dispatchable OR eligibility.recorded_recovery) AND ws.terminal=false AND lower(trim(ws.name))<>'cancelled'
  AND (NOT ap.require_dependencies OR NOT EXISTS(SELECT 1 FROM issue_dependencies d JOIN issues blocker ON blocker.organization_id=d.organization_id AND blocker.project_id=d.blocker_project_id AND blocker.id=d.blocker_issue_id LEFT JOIN project_workflow_states blocker_state ON blocker_state.organization_id=blocker.organization_id AND blocker_state.project_id=blocker.project_id AND blocker_state.name=blocker.workflow_state_name WHERE d.organization_id=i.organization_id AND d.dependent_project_id=i.project_id AND d.dependent_issue_id=i.id AND (blocker_state.name IS NULL OR blocker_state.terminal=false)))
  AND NOT EXISTS(SELECT 1 FROM github_imports g WHERE g.organization_id=i.organization_id AND g.project_id=i.project_id AND g.work_item_id=i.native_id AND g.work_item_id<>'' AND g.intake_pending)
  AND NOT EXISTS(SELECT 1 FROM workspace_items wi WHERE wi.organization_id=i.organization_id AND wi.project_id=i.project_id AND wi.work_item_id=i.native_id)
  AND NOT EXISTS(SELECT 1 FROM leases l WHERE l.organization_id=i.organization_id AND l.issue_id=i.id AND l.released_at IS NULL AND l.expires_at>@availableAt)
  AND NOT EXISTS(SELECT 1 FROM native_pre_provider_retries pr WHERE pr.organization_id=i.organization_id AND pr.project_id=i.project_id AND pr.issue_id=i.id AND pr.runner_id IN (@runnerID,'*') AND pr.retry_eligible_at>@availableAt)
  AND (NOT ` + currentDispatchSatisfied + ` OR eligibility.recorded_recovery)
  AND (ap.profile='github_compatible' OR lower(trim(ws.name))<>'merging' OR eligibility.landing_recovery)
  AND (cardinality(@states::text[])=0 OR lower(trim(ws.name))=ANY(@states) OR eligibility.recorded_recovery OR eligibility.landing_recovery)
  AND (cardinality(@authors::text[])=0 OR f.author_login=ANY(@authors))
  AND (cardinality(@repositories::text[])=0 OR f.repository=ANY(@repositories))
  AND (CASE WHEN @filterAssignees THEN f.assignees && @assignees::text[] WHEN NOT @includeAssigned THEN coalesce(cardinality(f.assignees),0)=0 ELSE true END)
  AND (cardinality(@includeLabels::text[])=0 OR NOT EXISTS (SELECT 1 FROM unnest(@includeLabels::text[]) required(label) WHERE NOT EXISTS
   (SELECT 1 FROM issue_labels l WHERE l.organization_id=i.organization_id AND l.project_id=i.project_id AND l.work_item_id=i.native_id AND lower(btrim(l.label))=required.label)))
  AND (cardinality(@excludeLabels::text[])=0 OR NOT EXISTS(SELECT 1 FROM issue_labels l WHERE l.organization_id=i.organization_id AND l.project_id=i.project_id AND l.work_item_id=i.native_id AND lower(btrim(l.label))=ANY(@excludeLabels::text[])))`
	shortlistEligibilityLateral = `CROSS JOIN LATERAL (
   SELECT @recordedRecovery AND ap.profile='native' AND lower(trim(ws.name))='blocked' AS recorded_recovery,
   NOT ws.operator_only AND lower(trim(ws.name))='merging' AS landing_recovery
  ) eligibility`
	shortlistFullAfterFilter = `AND (@afterItem::text='' OR rg.project_rank>@afterProjectRank::bigint OR rg.preferred_rank>@afterPreferredRank::bigint OR
   (CASE WHEN ap.profile='github_compatible' AND lower(trim(ws.name))='merging' THEN 0 WHEN lower(trim(ws.name))='rework' THEN 1 WHEN lower(trim(ws.name))='in progress' THEN 2 ELSE 3 END,
    CASE WHEN q.priority_override BETWEEN 0 AND 3 THEN q.priority_override+1 ELSE 5 END,
    CASE WHEN ap.aging_enabled THEN -LEAST(3,GREATEST(0,FLOOR(EXTRACT(EPOCH FROM (@availableAt::timestamptz-COALESCE(q.dispatch_wait_since,f.dispatch_wait_since,@availableAt)))/86400)::bigint)) ELSE 0 END,
    q.created_at,
    CASE WHEN @rankStates THEN COALESCE(array_position(@statePriority::text[],lower(trim(ws.name))),2147483647) ELSE 0 END,
    CASE WHEN @rankLabels THEN COALESCE((SELECT min(array_position(@labelPriority::text[],lower(btrim(l.label)))) FROM issue_labels l WHERE l.organization_id=i.organization_id AND l.project_id=i.project_id AND l.work_item_id=i.native_id AND lower(btrim(l.label))=ANY(@labelPriority::text[])),2147483647) ELSE 0 END,
    CASE WHEN @prioritizeUnblockers THEN -(SELECT count(*) FROM issue_dependencies d JOIN issues dependent ON dependent.organization_id=d.organization_id AND dependent.project_id=d.dependent_project_id AND dependent.id=d.dependent_issue_id JOIN project_workflow_states dependent_state ON dependent_state.organization_id=dependent.organization_id AND dependent_state.project_id=dependent.project_id AND dependent_state.name=dependent.workflow_state_name WHERE d.organization_id=i.organization_id AND d.blocker_project_id=i.project_id AND d.blocker_issue_id=i.id AND dependent.archived=false AND dependent_state.terminal=false) ELSE 0 END,
    COALESCE(q.rank,''),i.project_id,i.native_id)
   > (@afterLane::bigint,@afterPriority::bigint,@afterAging::bigint,@afterCreated::timestamptz,@afterState::bigint,@afterLabel::bigint,@afterUnblocker::bigint,@afterRank::text,@afterProject::text,@afterItem::text))`
	shortlistQueueAfterFilter = `AND (` + shortlistSeekLaneExpr + `,q.list_priority,q.created_at,q.list_rank,q.project_id,q.work_item_id) >= (
   CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint THEN @afterLane::integer ELSE 0 END,
   CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint THEN GREATEST(0,@afterPriority::bigint-1)::integer ELSE 0 END,
   CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=0 THEN @afterCreated::timestamptz ELSE '-infinity'::timestamptz END,
   CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=0 AND NOT pref.need_suffix_reset THEN btrim(@afterRank::text) ELSE '' END,
   CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=0 AND NOT pref.need_suffix_reset THEN @afterProject::text ELSE '' END,
   CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=0 AND NOT pref.need_suffix_reset THEN @afterItem::text ELSE '' END
  )` + "\n  " + shortlistFullAfterFilter
	shortlistQueueJoins = `JOIN LATERAL (SELECT ap.profile,ap.require_dependencies,ap.preferred,ap.aging_enabled,ap.repository FROM allowed_projects ap WHERE ap.project_id=q.project_id LIMIT 1) ap ON true
  JOIN LATERAL (SELECT i.* FROM issues i WHERE i.organization_id=q.organization_id AND i.project_id=q.project_id AND i.native_id=q.work_item_id LIMIT 1) i ON true
  JOIN LATERAL (SELECT ws.* FROM project_workflow_states ws WHERE ws.organization_id=i.organization_id AND ws.project_id=i.project_id AND ws.name=i.workflow_state_name LIMIT 1) ws ON true
  JOIN LATERAL (SELECT f.* FROM issue_claim_facts f WHERE f.organization_id=i.organization_id AND f.project_id=i.project_id AND f.work_item_id=i.native_id LIMIT 1) f ON true`
	shortlistAuthoritativeBranchOrder = `lane,priority,aging,created,state_rank,label_rank,unblockers DESC,rank,project_id,native_id`
	shortlistSubOrder                 = `s.lane,s.priority,s.aging,s.created,s.state_rank,s.label_rank,s.unblockers DESC,s.rank,s.project_id,s.native_id`
)

const rankedCandidateShortlistOrder = "project_rank,preferred_rank,lane,priority,aging,created,state_rank,label_rank,unblocker_rank,rank,project_id,native_id"

const RankedCandidateShortlistSQL = `WITH RECURSIVE runner AS (
 SELECT r.runner_id,r.token_id,r.scope,r.enrollment_id
 FROM runner_identities r
 WHERE r.organization_id=@org AND r.runner_id=@runnerID AND r.removed_at IS NULL
), preferred AS (
 SELECT m.allocation_project_id AS id
 FROM runner
 JOIN runner_sprite_memberships m ON m.organization_id=@org AND m.enrollment_id=runner.enrollment_id
 JOIN projects p ON p.organization_id=m.organization_id AND p.id=m.allocation_project_id AND p.deleted_at IS NULL
 WHERE m.allocation_project_id<>''
 AND (runner.scope='organization' OR EXISTS(SELECT 1 FROM token_grants g WHERE g.organization_id=@org AND g.token_id=runner.token_id AND g.project_id=p.id))
 LIMIT 1
), target_own AS (
 SELECT COALESCE(o.rank,p.scheduling_rank)::bigint AS rank,
 (p.id = COALESCE((SELECT id FROM preferred), '')) AS preferred
 FROM runner
 JOIN projects p ON p.organization_id=@org AND p.id=@targetProject AND p.deleted_at IS NULL
 LEFT JOIN runner_project_ranks o ON o.organization_id=@org AND o.runner_id=runner.runner_id AND o.project_id=p.id
), allowed_projects AS MATERIALIZED (
 SELECT p.id AS project_id,p.profile,p.require_dependencies,
 COALESCE(rpr.rank,p.scheduling_rank)::bigint AS project_rank,
 (p.id = COALESCE((SELECT id FROM preferred), '')) AS preferred,
 CASE WHEN p.id = COALESCE((SELECT id FROM preferred), '') THEN 0::bigint ELSE 1::bigint END AS preferred_rank,
 ps.aging_enabled,ps.repository_enabled,ps.repository
 FROM runner
 JOIN projects p ON p.organization_id=@org AND p.deleted_at IS NULL
 JOIN project_settings ps ON ps.organization_id=p.organization_id AND ps.project_id=p.id
 JOIN project_policies pp ON pp.organization_id=p.organization_id AND pp.project_id=p.id
 LEFT JOIN runner_project_ranks rpr ON rpr.organization_id=@org AND rpr.runner_id=runner.runner_id AND rpr.project_id=p.id
 LEFT JOIN runner_project_capacity_limits cap ON cap.organization_id=@org AND cap.runner_id=runner.runner_id AND cap.project_id=p.id
 WHERE (NOT @excludeTarget OR p.id<>@targetProject)
 AND (NOT @hasTarget OR COALESCE((SELECT preferred FROM target_own),false) OR p.id = COALESCE((SELECT id FROM preferred), '') OR COALESCE(rpr.rank,p.scheduling_rank)::bigint <= COALESCE((SELECT rank FROM target_own),2147483647))
 AND (@afterItem::text='' OR (COALESCE(rpr.rank,p.scheduling_rank)::bigint,CASE WHEN p.id = COALESCE((SELECT id FROM preferred), '') THEN 0::bigint ELSE 1::bigint END) >= (@afterProjectRank::bigint,@afterPreferredRank::bigint))
 AND (runner.scope='organization' OR EXISTS(SELECT 1 FROM token_grants g WHERE g.organization_id=@org AND g.token_id=runner.token_id AND g.project_id=p.id))
 AND (p.profile='native' OR (p.profile='github_compatible' AND ps.repository_enabled AND btrim(ps.repository)<>''))
 AND (NOT ps.paused OR (ps.pause_exit_at IS NOT NULL AND ps.pause_exit_at<=@availableAt) OR (ps.pause_exit_issue_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM issues ei LEFT JOIN project_workflow_states ews ON ews.organization_id=ei.organization_id AND ews.project_id=ei.project_id AND ews.name=ei.workflow_state_name WHERE ei.organization_id=ps.organization_id AND ei.project_id=ps.project_id AND ei.native_id=ps.pause_exit_issue_id AND ei.archived=false AND COALESCE(ews.terminal,false)=false)))
 AND (cap.capacity_limit IS NULL OR (cap.capacity_limit > 0 AND (
  SELECT count(*) FROM runner_lease_assignments a
  JOIN leases l ON l.organization_id=a.organization_id AND l.lease_id=a.lease_id
  JOIN issues li ON li.organization_id=l.organization_id AND li.id=l.issue_id
  WHERE a.organization_id=@org AND a.runner_id=runner.runner_id AND li.project_id=p.id AND l.released_at IS NULL AND l.expires_at>@availableAt
 ) < cap.capacity_limit))
 ORDER BY project_rank,preferred_rank,p.id
), rank_groups AS MATERIALIZED (
 SELECT project_rank,preferred_rank,array_agg(project_id) AS project_ids
 FROM allowed_projects
 GROUP BY project_rank,preferred_rank
 ORDER BY project_rank,preferred_rank
), state_candidates AS MATERIALIZED (
 SELECT rg.project_rank,rg.preferred_rank,sc.*
 FROM rank_groups rg
 CROSS JOIN LATERAL (
  SELECT s.*
  FROM unnest(@statePriority::text[]) WITH ORDINALITY AS ps(state_name, state_ord)
  CROSS JOIN LATERAL (
   ` + shortlistCandidateCols + `
   FROM queue_entries q
   ` + shortlistQueueJoins + `
   ` + shortlistEligibilityLateral + `
   WHERE @rankStates AND q.organization_id=@org AND q.scope=q.project_id AND q.list_state=ps.state_name AND q.project_id=ANY(rg.project_ids)
   AND (q.list_priority,q.created_at,q.list_rank,q.project_id,q.work_item_id) >= (
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=0 THEN GREATEST(0,@afterPriority::bigint-1)::integer ELSE 0 END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=0 THEN @afterCreated::timestamptz ELSE '-infinity'::timestamptz END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=0 AND ps.state_ord<=@afterState::bigint THEN btrim(@afterRank::text) ELSE '' END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=0 AND ps.state_ord<=@afterState::bigint THEN @afterProject::text ELSE '' END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=0 AND ps.state_ord<=@afterState::bigint THEN @afterItem::text ELSE '' END
   )
   ` + shortlistFullAfterFilter + shortlistCommonFilters + `
   ORDER BY q.list_priority,q.created_at,q.list_rank,q.project_id,q.work_item_id
   LIMIT @limit
  ) s
  WHERE @rankStates
  ORDER BY ` + shortlistSubOrder + `
  LIMIT @limit
 ) sc
 LIMIT @limit
), queue_candidates AS MATERIALIZED (
 SELECT rg.project_rank,rg.preferred_rank,qc.*
 FROM rank_groups rg
 CROSS JOIN LATERAL (
  SELECT (@afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=0 AND (
   (@rankStates AND @afterState::bigint < 2147483647)
   OR (@rankLabels AND @afterLabel::bigint < 2147483647)
   OR (@prioritizeUnblockers AND @afterUnblocker::bigint < 0)
  )) AS need_suffix_reset,
  (@rankStates AND @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=0 AND @afterState::bigint < 2147483647 AND (
   SELECT count(*) FROM state_candidates sc
   WHERE sc.project_rank=rg.project_rank AND sc.preferred_rank=rg.preferred_rank
   AND sc.lane=@afterLane::bigint AND sc.priority=@afterPriority::bigint AND sc.aging=0 AND sc.created=@afterCreated::timestamptz
  ) >= @limit) AS state_page_full
  OFFSET 0
 ) pref
 CROSS JOIN LATERAL (
  ` + shortlistCandidateCols + `
  FROM queue_entries q
  ` + shortlistQueueJoins + `
  ` + shortlistEligibilityLateral + `
  WHERE NOT pref.state_page_full AND q.organization_id=@org AND q.scope=q.project_id AND q.project_id=ANY(rg.project_ids)
  AND NOT (@rankStates AND @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=0 AND @afterState::bigint < 2147483647 AND q.list_state=ANY(@statePriority::text[]))
  ` + shortlistQueueAfterFilter + shortlistCommonFilters + `
  ORDER BY ` + shortlistSeekOrder + `
  LIMIT @limit
 ) qc
 LIMIT @limit
), tier3_buckets AS (
 (SELECT q.list_wait_minute AS wm
  FROM queue_entries q
  WHERE q.organization_id=@org AND q.scope=q.project_id AND q.list_wait_minute IS NOT NULL
  AND q.list_wait_minute <= floor(extract(epoch from ((@availableAt::timestamptz - interval '3 days') AT TIME ZONE 'UTC')) / 60)::bigint
  ORDER BY q.list_wait_minute DESC LIMIT 1)
 UNION ALL
 (SELECT next_b.wm FROM tier3_buckets b
  CROSS JOIN LATERAL (
   SELECT q.list_wait_minute AS wm
   FROM queue_entries q
   WHERE q.organization_id=@org AND q.scope=q.project_id AND q.list_wait_minute IS NOT NULL
   AND q.list_wait_minute < b.wm
   ORDER BY q.list_wait_minute DESC LIMIT 1
  ) next_b)
), tier2_buckets AS (
 (SELECT q.list_wait_minute AS wm
  FROM queue_entries q
  WHERE q.organization_id=@org AND q.scope=q.project_id AND q.list_wait_minute IS NOT NULL
  AND q.list_wait_minute <= floor(extract(epoch from ((@availableAt::timestamptz - interval '2 days') AT TIME ZONE 'UTC')) / 60)::bigint
  AND q.list_wait_minute >= floor(extract(epoch from ((@availableAt::timestamptz - interval '3 days') AT TIME ZONE 'UTC')) / 60)::bigint
  ORDER BY q.list_wait_minute DESC LIMIT 1)
 UNION ALL
 (SELECT next_b.wm FROM tier2_buckets b
  CROSS JOIN LATERAL (
   SELECT q.list_wait_minute AS wm
   FROM queue_entries q
   WHERE q.organization_id=@org AND q.scope=q.project_id AND q.list_wait_minute IS NOT NULL
   AND q.list_wait_minute < b.wm
   AND q.list_wait_minute >= floor(extract(epoch from ((@availableAt::timestamptz - interval '3 days') AT TIME ZONE 'UTC')) / 60)::bigint
   ORDER BY q.list_wait_minute DESC LIMIT 1
  ) next_b)
), tier1_buckets AS (
 (SELECT q.list_wait_minute AS wm
  FROM queue_entries q
  WHERE q.organization_id=@org AND q.scope=q.project_id AND q.list_wait_minute IS NOT NULL
  AND q.list_wait_minute <= floor(extract(epoch from ((@availableAt::timestamptz - interval '1 day') AT TIME ZONE 'UTC')) / 60)::bigint
  AND q.list_wait_minute >= floor(extract(epoch from ((@availableAt::timestamptz - interval '2 days') AT TIME ZONE 'UTC')) / 60)::bigint
  ORDER BY q.list_wait_minute DESC LIMIT 1)
 UNION ALL
 (SELECT next_b.wm FROM tier1_buckets b
  CROSS JOIN LATERAL (
   SELECT q.list_wait_minute AS wm
   FROM queue_entries q
   WHERE q.organization_id=@org AND q.scope=q.project_id AND q.list_wait_minute IS NOT NULL
   AND q.list_wait_minute < b.wm
   AND q.list_wait_minute >= floor(extract(epoch from ((@availableAt::timestamptz - interval '2 days') AT TIME ZONE 'UTC')) / 60)::bigint
   ORDER BY q.list_wait_minute DESC LIMIT 1
  ) next_b)
), candidates AS (
 SELECT rg.project_rank,rg.preferred_rank,c.*
 FROM rank_groups rg
 CROSS JOIN LATERAL (
  SELECT
   ((SELECT count(*) FROM queue_candidates qc WHERE qc.project_rank=rg.project_rank AND qc.preferred_rank=rg.preferred_rank AND qc.aging<=-3 AND (NOT @rankStates OR qc.state_rank=1)) >= @limit OR NOT EXISTS(SELECT 1 FROM tier3_buckets)) AS tier3_covered,
   ((SELECT count(*) FROM queue_candidates qc WHERE qc.project_rank=rg.project_rank AND qc.preferred_rank=rg.preferred_rank AND qc.aging<=-2 AND (NOT @rankStates OR qc.state_rank=1)) >= @limit OR NOT EXISTS(SELECT 1 FROM tier2_buckets)) AS tier2_covered,
   ((SELECT count(*) FROM queue_candidates qc WHERE qc.project_rank=rg.project_rank AND qc.preferred_rank=rg.preferred_rank AND qc.aging<=-1 AND (NOT @rankStates OR qc.state_rank=1)) >= @limit OR NOT EXISTS(SELECT 1 FROM tier1_buckets)) AS tier1_covered
  OFFSET 0
 ) cov
 CROSS JOIN LATERAL (
  (
  SELECT qc.id,qc.project_id,qc.revision,qc.number,qc.native_id,qc.state,qc.author_login,qc.repository,qc.assignees,qc.rank,qc.priority,qc.state_rank,qc.label_rank,qc.aging,qc.landing,qc.lane,qc.created,qc.dispatch_wait_since,qc.unblockers,qc.preferred
  FROM queue_candidates qc
  WHERE qc.project_rank=rg.project_rank AND qc.preferred_rank=rg.preferred_rank
  )
  UNION
  (
  SELECT s.*
  FROM tier3_buckets wb
  CROSS JOIN LATERAL (
   ` + shortlistCandidateCols + `
   FROM queue_entries q
   ` + shortlistQueueJoins + `
   ` + shortlistEligibilityLateral + `
   WHERE NOT cov.tier3_covered AND q.organization_id=@org AND q.scope=q.project_id AND q.list_wait_minute=wb.wm AND q.project_id=ANY(rg.project_ids)
   AND ap.aging_enabled AND q.dispatch_wait_since <= @availableAt::timestamptz - interval '3 days'
   AND (` + shortlistSeekLaneExpr + `,q.list_priority,q.created_at,q.list_rank,q.project_id,q.work_item_id) >= (
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint THEN @afterLane::integer ELSE 0 END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint THEN GREATEST(0,@afterPriority::bigint-1)::integer ELSE 0 END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-3 THEN @afterCreated::timestamptz ELSE '-infinity'::timestamptz END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-3 AND NOT (@rankStates AND @afterState::bigint<2147483647) THEN btrim(@afterRank::text) ELSE '' END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-3 AND NOT (@rankStates AND @afterState::bigint<2147483647) THEN @afterProject::text ELSE '' END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-3 AND NOT (@rankStates AND @afterState::bigint<2147483647) THEN @afterItem::text ELSE '' END
   )
   ` + shortlistFullAfterFilter + shortlistCommonFilters + `
   ORDER BY ` + shortlistSeekOrder + `
   LIMIT @limit
  ) s
  WHERE NOT cov.tier3_covered
  ORDER BY ` + shortlistSubOrder + `
  LIMIT @limit
  )
  UNION
  (
  SELECT s.*
  FROM tier3_buckets wb
  CROSS JOIN unnest(@statePriority::text[]) WITH ORDINALITY AS ps(state_name, state_ord)
  CROSS JOIN LATERAL (
   ` + shortlistCandidateCols + `
   FROM queue_entries q
   ` + shortlistQueueJoins + `
   ` + shortlistEligibilityLateral + `
   WHERE @rankStates AND NOT cov.tier3_covered AND q.organization_id=@org AND q.scope=q.project_id AND q.list_wait_minute=wb.wm AND q.list_state=ps.state_name AND q.project_id=ANY(rg.project_ids)
   AND ap.aging_enabled AND q.dispatch_wait_since <= @availableAt::timestamptz - interval '3 days'
   AND (q.list_priority,q.created_at,q.list_rank,q.project_id,q.work_item_id) >= (
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-3 THEN GREATEST(0,@afterPriority::bigint-1)::integer ELSE 0 END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-3 THEN @afterCreated::timestamptz ELSE '-infinity'::timestamptz END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-3 AND ps.state_ord<=@afterState::bigint THEN btrim(@afterRank::text) ELSE '' END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-3 AND ps.state_ord<=@afterState::bigint THEN @afterProject::text ELSE '' END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-3 AND ps.state_ord<=@afterState::bigint THEN @afterItem::text ELSE '' END
   )
   ` + shortlistFullAfterFilter + shortlistCommonFilters + `
   ORDER BY q.list_priority,q.created_at,q.list_rank,q.project_id,q.work_item_id
   LIMIT @limit
  ) s
  WHERE @rankStates AND NOT cov.tier3_covered
  ORDER BY ` + shortlistSubOrder + `
  LIMIT @limit
  )
  UNION
  (
  SELECT s.*
  FROM tier2_buckets wb
  CROSS JOIN LATERAL (
   ` + shortlistCandidateCols + `
   FROM queue_entries q
   ` + shortlistQueueJoins + `
   ` + shortlistEligibilityLateral + `
   WHERE NOT cov.tier2_covered AND q.organization_id=@org AND q.scope=q.project_id AND q.list_wait_minute=wb.wm AND q.project_id=ANY(rg.project_ids)
   AND ap.aging_enabled AND q.dispatch_wait_since > @availableAt::timestamptz - interval '3 days' AND q.dispatch_wait_since <= @availableAt::timestamptz - interval '2 days'
   AND (` + shortlistSeekLaneExpr + `,q.list_priority,q.created_at,q.list_rank,q.project_id,q.work_item_id) >= (
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint THEN @afterLane::integer ELSE 0 END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint THEN GREATEST(0,@afterPriority::bigint-1)::integer ELSE 0 END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-2 THEN @afterCreated::timestamptz ELSE '-infinity'::timestamptz END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-2 AND NOT (@rankStates AND @afterState::bigint<2147483647) THEN btrim(@afterRank::text) ELSE '' END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-2 AND NOT (@rankStates AND @afterState::bigint<2147483647) THEN @afterProject::text ELSE '' END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-2 AND NOT (@rankStates AND @afterState::bigint<2147483647) THEN @afterItem::text ELSE '' END
   )
   ` + shortlistFullAfterFilter + shortlistCommonFilters + `
   ORDER BY ` + shortlistSeekOrder + `
   LIMIT @limit
  ) s
  WHERE NOT cov.tier2_covered
  ORDER BY ` + shortlistSubOrder + `
  LIMIT @limit
  )
  UNION
  (
  SELECT s.*
  FROM tier2_buckets wb
  CROSS JOIN unnest(@statePriority::text[]) WITH ORDINALITY AS ps(state_name, state_ord)
  CROSS JOIN LATERAL (
   ` + shortlistCandidateCols + `
   FROM queue_entries q
   ` + shortlistQueueJoins + `
   ` + shortlistEligibilityLateral + `
   WHERE @rankStates AND NOT cov.tier2_covered AND q.organization_id=@org AND q.scope=q.project_id AND q.list_wait_minute=wb.wm AND q.list_state=ps.state_name AND q.project_id=ANY(rg.project_ids)
   AND ap.aging_enabled AND q.dispatch_wait_since > @availableAt::timestamptz - interval '3 days' AND q.dispatch_wait_since <= @availableAt::timestamptz - interval '2 days'
   AND (q.list_priority,q.created_at,q.list_rank,q.project_id,q.work_item_id) >= (
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-2 THEN GREATEST(0,@afterPriority::bigint-1)::integer ELSE 0 END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-2 THEN @afterCreated::timestamptz ELSE '-infinity'::timestamptz END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-2 AND ps.state_ord<=@afterState::bigint THEN btrim(@afterRank::text) ELSE '' END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-2 AND ps.state_ord<=@afterState::bigint THEN @afterProject::text ELSE '' END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-2 AND ps.state_ord<=@afterState::bigint THEN @afterItem::text ELSE '' END
   )
   ` + shortlistFullAfterFilter + shortlistCommonFilters + `
   ORDER BY q.list_priority,q.created_at,q.list_rank,q.project_id,q.work_item_id
   LIMIT @limit
  ) s
  WHERE @rankStates AND NOT cov.tier2_covered
  ORDER BY ` + shortlistSubOrder + `
  LIMIT @limit
  )
  UNION
  (
  SELECT s.*
  FROM tier1_buckets wb
  CROSS JOIN LATERAL (
   ` + shortlistCandidateCols + `
   FROM queue_entries q
   ` + shortlistQueueJoins + `
   ` + shortlistEligibilityLateral + `
   WHERE NOT cov.tier1_covered AND q.organization_id=@org AND q.scope=q.project_id AND q.list_wait_minute=wb.wm AND q.project_id=ANY(rg.project_ids)
   AND ap.aging_enabled AND q.dispatch_wait_since > @availableAt::timestamptz - interval '2 days' AND q.dispatch_wait_since <= @availableAt::timestamptz - interval '1 day'
   AND (` + shortlistSeekLaneExpr + `,q.list_priority,q.created_at,q.list_rank,q.project_id,q.work_item_id) >= (
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint THEN @afterLane::integer ELSE 0 END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint THEN GREATEST(0,@afterPriority::bigint-1)::integer ELSE 0 END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-1 THEN @afterCreated::timestamptz ELSE '-infinity'::timestamptz END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-1 AND NOT (@rankStates AND @afterState::bigint<2147483647) THEN btrim(@afterRank::text) ELSE '' END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-1 AND NOT (@rankStates AND @afterState::bigint<2147483647) THEN @afterProject::text ELSE '' END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-1 AND NOT (@rankStates AND @afterState::bigint<2147483647) THEN @afterItem::text ELSE '' END
   )
   ` + shortlistFullAfterFilter + shortlistCommonFilters + `
   ORDER BY ` + shortlistSeekOrder + `
   LIMIT @limit
  ) s
  WHERE NOT cov.tier1_covered
  ORDER BY ` + shortlistSubOrder + `
  LIMIT @limit
  )
  UNION
  (
  SELECT s.*
  FROM tier1_buckets wb
  CROSS JOIN unnest(@statePriority::text[]) WITH ORDINALITY AS ps(state_name, state_ord)
  CROSS JOIN LATERAL (
   ` + shortlistCandidateCols + `
   FROM queue_entries q
   ` + shortlistQueueJoins + `
   ` + shortlistEligibilityLateral + `
   WHERE @rankStates AND NOT cov.tier1_covered AND q.organization_id=@org AND q.scope=q.project_id AND q.list_wait_minute=wb.wm AND q.list_state=ps.state_name AND q.project_id=ANY(rg.project_ids)
   AND ap.aging_enabled AND q.dispatch_wait_since > @availableAt::timestamptz - interval '2 days' AND q.dispatch_wait_since <= @availableAt::timestamptz - interval '1 day'
   AND (q.list_priority,q.created_at,q.list_rank,q.project_id,q.work_item_id) >= (
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-1 THEN GREATEST(0,@afterPriority::bigint-1)::integer ELSE 0 END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-1 THEN @afterCreated::timestamptz ELSE '-infinity'::timestamptz END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-1 AND ps.state_ord<=@afterState::bigint THEN btrim(@afterRank::text) ELSE '' END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-1 AND ps.state_ord<=@afterState::bigint THEN @afterProject::text ELSE '' END,
    CASE WHEN @afterItem::text<>'' AND rg.project_rank=@afterProjectRank::bigint AND rg.preferred_rank=@afterPreferredRank::bigint AND @afterAging::bigint=-1 AND ps.state_ord<=@afterState::bigint THEN @afterItem::text ELSE '' END
   )
   ` + shortlistFullAfterFilter + shortlistCommonFilters + `
   ORDER BY q.list_priority,q.created_at,q.list_rank,q.project_id,q.work_item_id
   LIMIT @limit
  ) s
  WHERE @rankStates AND NOT cov.tier1_covered
  ORDER BY ` + shortlistSubOrder + `
  LIMIT @limit
  )
  UNION
  (
  SELECT sc.id,sc.project_id,sc.revision,sc.number,sc.native_id,sc.state,sc.author_login,sc.repository,sc.assignees,sc.rank,sc.priority,sc.state_rank,sc.label_rank,sc.aging,sc.landing,sc.lane,sc.created,sc.dispatch_wait_since,sc.unblockers,sc.preferred
  FROM state_candidates sc
  WHERE @rankStates AND sc.project_rank=rg.project_rank AND sc.preferred_rank=rg.preferred_rank
  )
  UNION
  (
  SELECT s.*
  FROM unnest(@labelPriority::text[]) WITH ORDINALITY AS pl(label_name, label_ord)
  CROSS JOIN LATERAL (
   SELECT (
    (SELECT count(*) FROM queue_candidates qc WHERE qc.project_rank=rg.project_rank AND qc.preferred_rank=rg.preferred_rank AND qc.label_rank<=pl.label_ord AND (NOT @rankStates OR qc.state_rank=1) AND qc.aging<=-3) >= @limit
    OR ((SELECT count(*) FROM queue_candidates qc WHERE qc.project_rank=rg.project_rank AND qc.preferred_rank=rg.preferred_rank AND qc.label_rank<=pl.label_ord AND (NOT @rankStates OR qc.state_rank=1)) >= @limit
     AND NOT EXISTS(SELECT 1 FROM tier3_buckets) AND NOT EXISTS(SELECT 1 FROM tier2_buckets) AND NOT EXISTS(SELECT 1 FROM tier1_buckets))
   ) AS covered
   OFFSET 0
  ) lp
  CROSS JOIN LATERAL (
   ` + shortlistCandidateCols + `
   FROM (SELECT l.organization_id,l.project_id,l.work_item_id FROM issue_labels l WHERE @rankLabels AND NOT lp.covered AND l.organization_id=@org AND l.list_label=pl.label_name AND l.project_id=ANY(rg.project_ids) OFFSET 0) ml
   JOIN LATERAL (SELECT q.* FROM queue_entries q WHERE q.organization_id=ml.organization_id AND q.project_id=ml.project_id AND q.scope=ml.project_id AND q.work_item_id=ml.work_item_id LIMIT 1) q ON true
   ` + shortlistQueueJoins + `
   ` + shortlistEligibilityLateral + `
   WHERE @rankLabels AND NOT lp.covered
   ` + shortlistFullAfterFilter + shortlistCommonFilters + `
   ORDER BY ` + shortlistAuthoritativeBranchOrder + `
   LIMIT @limit
  ) s
  WHERE @rankLabels
  ORDER BY ` + shortlistSubOrder + `
  LIMIT @limit
  )
  UNION
  (
  SELECT i.id,i.project_id,i.revision,i.number,i.native_id,lower(trim(ws.name)) AS state,f.author_login,f.repository,f.assignees,
   COALESCE(q.rank,'') AS rank,CASE WHEN q.priority_override BETWEEN 0 AND 3 THEN q.priority_override+1 ELSE 5 END::bigint AS priority,
   CASE WHEN @rankStates THEN COALESCE(array_position(@statePriority::text[],lower(trim(ws.name))),2147483647) ELSE 0 END::bigint AS state_rank,
   CASE WHEN @rankLabels THEN COALESCE((SELECT min(array_position(@labelPriority::text[],lower(btrim(l.label)))) FROM issue_labels l
    WHERE l.organization_id=i.organization_id AND l.project_id=i.project_id AND l.work_item_id=i.native_id AND lower(btrim(l.label))=ANY(@labelPriority::text[])),2147483647) ELSE 0 END::bigint AS label_rank,
   CASE WHEN ap.aging_enabled THEN -LEAST(3,GREATEST(0,FLOOR(EXTRACT(EPOCH FROM (@availableAt::timestamptz-COALESCE(q.dispatch_wait_since,f.dispatch_wait_since,@availableAt)))/86400)::bigint)) ELSE 0 END AS aging,
   CASE WHEN lower(trim(ws.name))='merging' THEN 0 ELSE 1 END::bigint AS landing,
   CASE WHEN ap.profile='github_compatible' AND lower(trim(ws.name))='merging' THEN 0 WHEN lower(trim(ws.name))='rework' THEN 1 WHEN lower(trim(ws.name))='in progress' THEN 2 ELSE 3 END::bigint AS lane,
   q.created_at AS created,COALESCE(q.dispatch_wait_since,f.dispatch_wait_since) AS dispatch_wait_since,
   live_blk.unblockers,
   ap.preferred
  FROM (
   SELECT DISTINCT d.organization_id,d.blocker_project_id AS project_id,d.blocker_issue_id AS issue_id
   FROM issue_dependencies d
   WHERE @prioritizeUnblockers AND d.organization_id=@org AND d.blocker_project_id=ANY(rg.project_ids)
   OFFSET 0
  ) blk
  JOIN LATERAL (SELECT i.* FROM issues i WHERE i.organization_id=blk.organization_id AND i.project_id=blk.project_id AND i.id=blk.issue_id LIMIT 1) i ON true
  JOIN LATERAL (SELECT q.* FROM queue_entries q WHERE q.organization_id=i.organization_id AND q.project_id=i.project_id AND q.scope=i.project_id AND q.work_item_id=i.native_id LIMIT 1) q ON true
  JOIN LATERAL (SELECT ap.profile,ap.require_dependencies,ap.preferred,ap.aging_enabled,ap.repository FROM allowed_projects ap WHERE ap.project_id=q.project_id LIMIT 1) ap ON true
  JOIN LATERAL (SELECT ws.* FROM project_workflow_states ws WHERE ws.organization_id=i.organization_id AND ws.project_id=i.project_id AND ws.name=i.workflow_state_name LIMIT 1) ws ON true
  JOIN LATERAL (SELECT f.* FROM issue_claim_facts f WHERE f.organization_id=i.organization_id AND f.project_id=i.project_id AND f.work_item_id=i.native_id LIMIT 1) f ON true
  ` + shortlistEligibilityLateral + `
  CROSS JOIN LATERAL (
   SELECT count(*)::bigint AS unblockers
   FROM issue_dependencies d
   JOIN issues dep ON dep.organization_id=d.organization_id AND dep.project_id=d.dependent_project_id AND dep.id=d.dependent_issue_id
   JOIN project_workflow_states dws ON dws.organization_id=dep.organization_id AND dws.project_id=dep.project_id AND dws.name=dep.workflow_state_name
   WHERE d.organization_id=i.organization_id AND d.blocker_project_id=i.project_id AND d.blocker_issue_id=i.id AND dep.archived=false AND dws.terminal=false
  ) live_blk
  WHERE @prioritizeUnblockers AND live_blk.unblockers > 0
  ` + shortlistFullAfterFilter + shortlistCommonFilters + `
  ORDER BY ` + shortlistAuthoritativeBranchOrder + `
  LIMIT @limit
  )
 ) c
), ranked AS (
 SELECT candidates.*,CASE WHEN @prioritizeUnblockers THEN -unblockers ELSE 0 END AS unblocker_rank
 FROM candidates
 WHERE NOT @hasTarget OR @rankCutoffOnly
 OR (candidates.project_rank,candidates.preferred_rank,candidates.lane,candidates.priority,candidates.aging,candidates.created,candidates.state_rank,candidates.label_rank,CASE WHEN @prioritizeUnblockers THEN -candidates.unblockers ELSE 0 END,candidates.rank,candidates.project_id,candidates.native_id)
  < (COALESCE((SELECT rank FROM target_own),2147483647),CASE WHEN COALESCE((SELECT preferred FROM target_own),false) THEN 0::bigint ELSE 1::bigint END,@targetLane::bigint,@targetPriority::bigint,@targetAging::bigint,@targetCreated::timestamptz,@targetState::bigint,@targetLabel::bigint,@targetUnblocker::bigint,@targetRank::text,@targetProject::text,@targetItem::text)
), page AS MATERIALIZED (
 SELECT id,project_id,revision,number,native_id,state,author_login,repository,assignees,rank,priority,state_rank,label_rank,aging,landing,lane,created,dispatch_wait_since,unblockers,unblocker_rank,project_rank,preferred,preferred_rank
 FROM ranked
 WHERE @afterItem::text='' OR (` + rankedCandidateShortlistOrder + `) > (@afterProjectRank::bigint,@afterPreferredRank::bigint,@afterLane::bigint,@afterPriority::bigint,@afterAging::bigint,@afterCreated::timestamptz,@afterState::bigint,@afterLabel::bigint,@afterUnblocker::bigint,@afterRank::text,@afterProject::text,@afterItem::text)
 ORDER BY ` + rankedCandidateShortlistOrder + ` LIMIT @limit
)
SELECT page.id,page.project_id,page.revision,page.number,page.native_id,page.state,page.author_login,page.repository,page.assignees,
 ARRAY(SELECT l.label FROM issue_labels l WHERE l.organization_id=@org AND l.project_id=page.project_id AND l.work_item_id=page.native_id ORDER BY l.label) AS labels,
 page.rank,page.priority,page.state_rank,page.label_rank,page.aging,page.landing,page.lane,page.created,page.dispatch_wait_since,
 CASE WHEN @prioritizeUnblockers THEN page.unblockers ELSE (SELECT count(*) FROM issue_dependencies d JOIN issues dependent ON dependent.organization_id=d.organization_id AND dependent.project_id=d.dependent_project_id AND dependent.id=d.dependent_issue_id JOIN project_workflow_states dependent_state ON dependent_state.organization_id=dependent.organization_id AND dependent_state.project_id=dependent.project_id AND dependent_state.name=dependent.workflow_state_name WHERE d.organization_id=@org AND d.blocker_project_id=page.project_id AND d.blocker_issue_id=page.id AND dependent.archived=false AND dependent_state.terminal=false) END AS unblockers,
 page.unblocker_rank,page.project_rank,page.preferred
FROM page ORDER BY ` + rankedCandidateShortlistOrder

func RankedCandidateShortlistNamedArgs(org tracker.OrganizationID, query claimstore.RankedShortlistQuery) pgx.NamedArgs {
	var targetProject tracker.ProjectID
	var targetLane, targetPriority, targetAging, targetState, targetLabel, targetUnblocker int64
	var targetRank string
	var targetItem tracker.NativeWorkItemID
	var targetCreated time.Time
	hasTarget := query.TargetCandidate != nil && query.TargetCandidate.ProjectID != ""
	if hasTarget {
		targetProject = query.TargetCandidate.ProjectID
		targetLane = query.TargetCandidate.LaneRank
		targetPriority = query.TargetCandidate.Priority
		targetAging = query.TargetCandidate.AgingBoost
		targetCreated = query.TargetCandidate.CreatedAt
		targetState = query.TargetCandidate.StateRank
		targetLabel = query.TargetCandidate.LabelRank
		targetUnblocker = query.TargetCandidate.UnblockerRank
		targetRank = query.TargetCandidate.Rank
		targetItem = query.TargetCandidate.WorkItemID
	}
	return pgx.NamedArgs{
		"org": org, "runnerID": query.RunnerID,
		"hasTarget": hasTarget, "excludeTarget": query.ExcludeTargetProject, "rankCutoffOnly": query.RankCutoffOnly,
		"targetProject": targetProject,
		"targetLane":    targetLane, "targetPriority": targetPriority, "targetAging": targetAging,
		"targetCreated": targetCreated, "targetState": targetState, "targetLabel": targetLabel,
		"targetUnblocker": targetUnblocker, "targetRank": targetRank, "targetItem": targetItem,
		"rankStates": len(query.StatePriority) > 0, "statePriority": normalizedClaimValues(query.StatePriority),
		"rankLabels": len(query.LabelPriority) > 0, "labelPriority": normalizedClaimValues(query.LabelPriority),
		"availableAt": query.AvailableAt, "recordedRecovery": query.IncludeRecordedRecovery,
		"states": normalizedClaimValues(query.States), "authors": normalizedClaimValues(query.Authors), "repositories": normalizedClaimValues(query.Repositories),
		"filterAssignees": len(query.Assignees) > 0, "assignees": normalizedClaimValues(query.Assignees),
		"includeLabels": normalizedClaimValues(query.IncludeLabels), "excludeLabels": normalizedClaimValues(query.ExcludeLabels),
		"includeAssigned": query.IncludeAssigned, "prioritizeUnblockers": query.PrioritizeUnblockers,
		"afterPreferredRank": query.After.PreferredRank, "afterProjectRank": query.After.ProjectRank,
		"afterLane": query.After.LaneRank, "afterPriority": query.After.Priority, "afterAging": query.After.AgingBoost,
		"afterCreated": query.After.Created, "afterState": query.After.StateRank, "afterLabel": query.After.LabelRank,
		"afterUnblocker": query.After.UnblockerRank, "afterRank": query.After.Rank,
		"afterProject": query.After.ProjectID, "afterItem": query.After.WorkItemID, "limit": query.Limit,
	}
}

func (s *session) RankedCandidateShortlist(ctx context.Context, query claimstore.RankedShortlistQuery) (claimstore.RankedShortlistPage, error) {
	if query.RunnerID == "" || query.Limit < 1 || query.Limit > corestore.MaxPageSize || query.AvailableAt.IsZero() {
		return claimstore.RankedShortlistPage{}, claimstore.ErrInvalidCandidateQuery
	}
	rows, err := s.db.Query(ctx, RankedCandidateShortlistSQL, RankedCandidateShortlistNamedArgs(s.organization, query))
	if err != nil {
		return claimstore.RankedShortlistPage{}, mapError(ctx, err)
	}
	defer rows.Close()
	page := claimstore.RankedShortlistPage{}
	for rows.Next() {
		var item claimstore.RankedCandidate
		var assignees, labels []string
		var wait pgtype.Timestamptz
		var projectRank int64
		if err := rows.Scan(&item.ID, &item.ProjectID, &item.Revision, &item.Number, &item.WorkItemID, &item.State, &item.Author, &item.Repository, &assignees, &labels, &item.Rank, &item.Priority, &item.StateRank, &item.LabelRank, &item.AgingBoost, &item.LandingRank, &item.LaneRank, &item.CreatedAt, &wait, &item.Unblockers, &item.UnblockerRank, &projectRank, &item.Preferred); err != nil {
			return claimstore.RankedShortlistPage{}, mapError(ctx, err)
		}
		item.OrganizationID = s.organization
		item.Assignees = assignees
		item.Labels = labels
		item.ProjectRank = int(projectRank)
		if wait.Valid {
			value := wait.Time
			item.DispatchWaitSince = &value
		}
		page.Items = append(page.Items, item)
		preferredRank := int64(1)
		if item.Preferred {
			preferredRank = 0
		}
		page.Next = claimstore.RankedShortlistCursor{
			PreferredRank: preferredRank, ProjectRank: projectRank, LaneRank: item.LaneRank,
			Priority: item.Priority, AgingBoost: item.AgingBoost, Created: item.CreatedAt,
			StateRank: item.StateRank, LabelRank: item.LabelRank, UnblockerRank: item.UnblockerRank,
			Rank: item.Rank, ProjectID: item.ProjectID, WorkItemID: item.WorkItemID,
		}
	}
	if err := rows.Err(); err != nil {
		return claimstore.RankedShortlistPage{}, mapError(ctx, err)
	}
	return page, nil
}

const OrganizationBoardWatermarkSQL = `SELECT COALESCE((SELECT watermark FROM organization_claim_watermarks WHERE organization_id=$1),0)::bigint`

func (s *session) OrganizationBoardWatermark(ctx context.Context) (int64, error) {
	var watermark int64
	err := s.db.QueryRow(ctx, OrganizationBoardWatermarkSQL, s.organization).Scan(&watermark)
	return watermark, mapError(ctx, err)
}

func (s *session) IsVersionSourceInvalidated(ctx context.Context, changeID, versionID string) (bool, error) {
	if changeID == "" || versionID == "" {
		return false, nil
	}
	var invalidated bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM change_version_source_invalidations WHERE organization_id=$1 AND change_id=$2 AND version_id=$3)`, s.organization, changeID, versionID).Scan(&invalidated)
	if err != nil {
		return false, mapError(ctx, err)
	}
	return invalidated, nil
}

func (s *session) SetVersionSourceInvalidated(ctx context.Context, changeID, versionID string, invalidated bool, now time.Time) error {
	if changeID == "" || versionID == "" {
		return nil
	}
	var err error
	if invalidated {
		_, err = s.db.Exec(ctx, `INSERT INTO change_version_source_invalidations(organization_id,change_id,version_id,invalidated_at) VALUES($1,$2,$3,$4) ON CONFLICT(organization_id,change_id,version_id) DO UPDATE SET invalidated_at=EXCLUDED.invalidated_at`, s.organization, changeID, versionID, recordTime(now))
	} else {
		_, err = s.db.Exec(ctx, `DELETE FROM change_version_source_invalidations WHERE organization_id=$1 AND change_id=$2 AND version_id=$3`, s.organization, changeID, versionID)
	}
	return mapError(ctx, err)
}

func (s *session) LandingCapacityUsage(ctx context.Context, project tracker.ProjectID, now time.Time) (claimstore.LandingCapacityUsage, error) {
	return s.LandingCapacityUsageExcludingLease(ctx, project, now, "")
}

func (s *session) LandingCapacityUsageExcludingLease(ctx context.Context, project tracker.ProjectID, now time.Time, lease string) (claimstore.LandingCapacityUsage, error) {
	const statement = `SELECT
 count(*) FILTER (WHERE l.landing_capacity>0 OR lower(trim(COALESCE(i.workflow_state_name,'')))='merging' AND policy.gate_github_pull_request IS TRUE OR policy.gate_github_pull_request IS TRUE AND pending.landing_waiting AND pending.landing_change_id=change.id AND pending.landing_version_id=version.id AND pending.landing_head_sha=version.head_sha)::bigint,
	COALESCE(min(NULLIF(l.landing_capacity,0)) FILTER (WHERE l.landing_capacity>0 OR lower(trim(COALESCE(i.workflow_state_name,'')))='merging' AND policy.gate_github_pull_request IS TRUE OR policy.gate_github_pull_request IS TRUE AND pending.landing_waiting AND pending.landing_change_id=change.id AND pending.landing_version_id=version.id AND pending.landing_head_sha=version.head_sha),0)::bigint,
	COALESCE(bool_or(lower(trim(COALESCE(i.workflow_state_name,'')))='merging' AND change.id IS NOT NULL AND (version.id IS NULL OR policy.gate_github_pull_request IS NULL) OR pending.landing_waiting AND pending.landing_change_id=change.id AND pending.landing_version_id=version.id AND pending.landing_head_sha=version.head_sha AND policy.gate_github_pull_request IS NULL),false)
FROM leases l
JOIN issues i ON i.organization_id=l.organization_id AND i.id=l.issue_id
LEFT JOIN LATERAL (
 SELECT c.id,c.current_version_id FROM change_issue_links link
 JOIN change_requests c ON c.organization_id=link.organization_id AND c.project_id=link.project_id AND c.id=link.change_id
 WHERE link.organization_id=i.organization_id AND link.project_id=i.project_id AND link.work_item_id=i.native_id
 ORDER BY link.created_at DESC,link.change_id DESC LIMIT 1
) change ON true
LEFT JOIN change_versions version ON version.organization_id=l.organization_id AND version.change_id=change.id AND version.id=change.current_version_id
LEFT JOIN policy_revisions policy ON policy.organization_id=l.organization_id AND policy.project_id=i.project_id AND policy.policy_id=version.policy_revision_id
LEFT JOIN LATERAL (
 SELECT event.landing_waiting,event.landing_change_id,event.landing_version_id,event.landing_head_sha
 FROM native_attempts attempt
 JOIN collaboration_events event ON event.organization_id=attempt.organization_id AND event.project_id=i.project_id AND event.work_item_id=i.native_id AND event.attempt_id=attempt.id
 WHERE attempt.organization_id=l.organization_id AND attempt.issue_id=i.id AND attempt.lease_id=l.lease_id
 ORDER BY event.sequence DESC LIMIT 1
) pending ON true
WHERE l.organization_id=$1 AND i.project_id=$2 AND l.released_at IS NULL AND l.expires_at>$3 AND l.lease_id<>$4`
	var usage claimstore.LandingCapacityUsage
	err := s.db.QueryRow(ctx, statement, s.organization, project, recordTime(now), lease).Scan(&usage.Active, &usage.Limit, &usage.Unknown)
	if err != nil {
		return claimstore.LandingCapacityUsage{}, mapError(ctx, err)
	}
	return usage, nil
}

func normalizedClaimValues(values []string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.ToLower(strings.TrimSpace(value)); value != "" {
			result = append(result, value)
		}
	}
	return result
}

func (s *session) QueueListPage(ctx context.Context, query claimstore.QueueListQuery) ([]claimstore.QueueListRow, error) {
	if query.ProjectID == "" || strings.TrimSpace(query.Scope) == "" || query.Limit < 1 || query.Limit > corestore.MaxPageSize+1 || query.After.Priority < 0 || query.After.Priority > 4 {
		return nil, claimstore.ErrInvalidCandidateQuery
	}
	if query.After.RankMissing < 0 || query.After.RankMissing > 1 || query.After.Number < 0 || query.After.WorkItemID != "" && !query.IdentifierOrder && query.After.Created.IsZero() {
		return nil, claimstore.ErrInvalidCandidateQuery
	}
	for _, values := range [][]string{query.States, query.Labels, query.Assignees, query.Repositories} {
		if len(values) > 32 || len(strings.Join(values, "\x00")) > 4096 {
			return nil, claimstore.ErrInvalidCandidateQuery
		}
	}
	if len(query.Priorities) > 32 {
		return nil, claimstore.ErrInvalidCandidateQuery
	}
	for _, priority := range query.Priorities {
		if priority < -1 || priority > 3 {
			return nil, claimstore.ErrInvalidCandidateQuery
		}
	}
	const queueOrder = "q.list_priority,q.list_rank_missing,q.list_rank,q.created_at,q.work_item_id"
	order := queueOrder
	where := "q.organization_id=@org AND q.project_id=@project AND q.scope=@scope"
	if query.After.WorkItemID != "" {
		where += " AND (" + queueOrder + ")>(@priority::integer,@rankMissing::integer,@rank::text,@created::timestamptz,@afterItem::text)"
	}
	source := "SELECT q.* FROM queue_entries q WHERE " + where + " ORDER BY " + queueOrder + " LIMIT @limit"
	from := "raw q LEFT JOIN LATERAL (SELECT selected.* FROM issues selected WHERE selected.organization_id=q.organization_id AND selected.project_id=q.project_id AND selected.native_id=q.work_item_id LIMIT 1) i ON true"
	positionID, positionNumber := "q.work_item_id", "coalesce(i.number,0)"
	if query.IdentifierOrder {
		where = "i.organization_id=@org AND i.project_id=@project"
		if query.After.WorkItemID != "" {
			where += " AND i.number>@number::bigint"
		}
		source = "SELECT i.* FROM issues i WHERE " + where + " ORDER BY i.number LIMIT @limit"
		from = "raw i LEFT JOIN LATERAL (SELECT selected.* FROM queue_entries selected WHERE selected.organization_id=i.organization_id AND selected.project_id=i.project_id AND selected.work_item_id=i.native_id AND selected.scope=@scope LIMIT 1) q ON true"
		order, positionID, positionNumber = "i.number", "i.native_id", "i.number"
	}
	statement := "WITH raw AS MATERIALIZED (" + source + ") SELECT coalesce(i.id,0),coalesce(i.revision,0)," + positionID + "," + positionNumber + `,coalesce(q.scope,''),coalesce(q.state,''),coalesce(q.rank,''),q.priority_override,coalesce(q.created_at,i.native_created_at,i.created_at,'epoch'::timestamptz),coalesce(q.updated_at,i.native_updated_at,i.updated_at,'epoch'::timestamptz),
 coalesce(i.id IS NOT NULL AND NOT i.archived
 AND (CASE WHEN @unqueued THEN q.scope IS NULL ELSE @identifier OR q.scope IS NOT NULL END)
 AND (@principal::text='' OR i.actor_principal_id=@principal)
 AND (coalesce(cardinality(@states::text[]),0)=0 OR i.workflow_state_name=ANY(@states))
 AND (cardinality(@repositories::text[])=0 OR f.repository=ANY(@repositories))
 AND (coalesce(cardinality(@priorities::bigint[]),0)=0 OR coalesce(q.priority_override,-1)=ANY(@priorities))
 AND (NOT @filterAssignees OR f.assignees && @assignees::text[])
 AND (coalesce(cardinality(@labels::text[]),0)=0 OR EXISTS(SELECT 1 FROM issue_labels l WHERE l.organization_id=i.organization_id AND l.project_id=i.project_id AND l.work_item_id=i.native_id AND l.label=ANY(@labels))),false)
 FROM ` + from + ` LEFT JOIN LATERAL (SELECT selected.* FROM issue_claim_facts selected WHERE selected.organization_id=i.organization_id AND selected.project_id=i.project_id AND selected.work_item_id=i.native_id LIMIT 1) f ON true ORDER BY ` + order
	rows, err := s.db.Query(ctx, statement, pgx.NamedArgs{
		"org": s.organization, "project": query.ProjectID, "scope": query.Scope, "limit": query.Limit,
		"priority": query.After.Priority, "rankMissing": query.After.RankMissing, "rank": query.After.Rank, "created": query.After.Created, "afterItem": query.After.WorkItemID, "number": query.After.Number,
		"unqueued": query.Unqueued, "identifier": query.IdentifierOrder, "principal": query.Principal, "states": query.States, "repositories": normalizedClaimValues(query.Repositories),
		"priorities": query.Priorities, "filterAssignees": len(query.Assignees) > 0, "assignees": normalizedClaimValues(query.Assignees), "labels": query.Labels,
	})
	if err != nil {
		return nil, mapError(ctx, err)
	}
	defer rows.Close()
	out := []claimstore.QueueListRow{}
	for rows.Next() {
		var row claimstore.QueueListRow
		var priority pgtype.Int8
		row.Entry.OrganizationID, row.Entry.ProjectID = s.organization, query.ProjectID
		if err := rows.Scan(&row.ID, &row.Revision, &row.Entry.WorkItemID, &row.Position.Number, &row.Entry.Scope, &row.Entry.State, &row.Entry.Rank, &priority, &row.Entry.CreatedAt, &row.Entry.UpdatedAt, &row.Matches); err != nil {
			return nil, mapError(ctx, err)
		}
		row.Position.Priority = 4
		if priority.Valid {
			row.Entry.Priority = &priority.Int64
			row.Position.Priority = priority.Int64
		}
		row.Position.Rank = strings.TrimSpace(row.Entry.Rank)
		if row.Position.Rank == "" {
			row.Position.RankMissing = 1
		}
		row.Position.Created, row.Position.WorkItemID = row.Entry.CreatedAt, row.Entry.WorkItemID
		if query.Unqueued {
			row.Position.Stage = 1
		}
		out = append(out, row)
	}
	return out, mapError(ctx, rows.Err())
}
