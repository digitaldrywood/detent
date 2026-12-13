package postgres

import (
	"context"
	"fmt"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *session) AuthorizeRecordedRecovery(ctx context.Context, recovery leasestore.RecordedRecovery) error {
	if recovery.IssueID <= 0 || recovery.ExpectedRevision <= 0 || recovery.FromState == "" || recovery.WorkflowEventID == "" && recovery.ChangeSnapshot == nil || recovery.Now.IsZero() {
		return corestore.ErrRevisionConflict
	}
	var current, idle, ready bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS (
 SELECT 1 FROM issues item
 LEFT JOIN LATERAL (
  SELECT ev.id, ev.actor_kind, ev.to_state, ev.sequence, ev.payload_object_key
  FROM collaboration_events ev
  WHERE ev.organization_id=item.organization_id AND ev.project_id=item.project_id AND ev.work_item_id=item.native_id
   AND ev.type='workflow.transitioned' ORDER BY ev.sequence DESC LIMIT 1
 ) lane ON true
 WHERE item.organization_id=$1 AND item.project_id=$2 AND item.id=$3 AND item.native_id=$4
  AND item.revision=$5 AND item.event_sequence=$6 AND NOT item.archived AND item.workflow_state_name=$14
  AND ($15 AND lower(item.workflow_state_name)='merging' OR lane.id=$7 AND lane.sequence=$8 AND lane.payload_object_key=$9
  AND lane.actor_kind='runner' AND lane.to_state=item.workflow_state_name)
),
NOT EXISTS (
 SELECT 1 FROM leases active WHERE active.organization_id=$1 AND active.issue_id=$3
  AND active.released_at IS NULL AND active.expires_at>$10
)
AND ($11='' OR EXISTS (
 SELECT 1 FROM native_attempts a JOIN leases l ON l.organization_id=a.organization_id AND l.lease_id=a.lease_id
 WHERE a.organization_id=$1 AND a.issue_id=$3 AND a.id=$11 AND a.lease_id=$12 AND a.fencing_token=$13
  AND l.issue_id=a.issue_id AND l.fencing_token=a.fencing_token
  AND NOT EXISTS (SELECT 1 FROM native_attempts newer WHERE newer.organization_id=$1 AND newer.issue_id=$3 AND newer.fencing_token>a.fencing_token)
)),
NOT EXISTS (
 SELECT 1 FROM (
  SELECT d.blocker_project_id,d.blocker_issue_id FROM issue_dependencies d
  WHERE d.organization_id=$1 AND d.dependent_project_id=$2 AND d.dependent_issue_id=$3
  ORDER BY d.blocker_project_id,d.blocker_issue_id OFFSET 0
 ) d
 LEFT JOIN LATERAL (
  SELECT b.workflow_state_name FROM issues b
  WHERE b.organization_id=$1 AND b.project_id=d.blocker_project_id AND b.id=d.blocker_issue_id OFFSET 0
 ) b ON true
 LEFT JOIN LATERAL (
  SELECT state.terminal FROM project_workflow_states state
  WHERE state.organization_id=$1 AND state.project_id=d.blocker_project_id AND state.name=b.workflow_state_name OFFSET 0
 ) state ON true
 WHERE state.terminal IS DISTINCT FROM true
)`, s.organization, recovery.ProjectID, recovery.IssueID, recovery.WorkItemID, recovery.ExpectedRevision, recovery.EventSequence,
		recovery.WorkflowEventID, recovery.WorkflowSequence, recovery.WorkflowObjectKey, recovery.Now, recovery.Attempt.ID, recovery.Attempt.LeaseID, recovery.Attempt.FencingToken, recovery.FromState, recovery.ChangeSnapshot != nil).Scan(&current, &idle, &ready)
	if err != nil {
		return mapError(ctx, err)
	}
	if !current {
		return fmt.Errorf("verify blocked lane: %w", corestore.ErrRevisionConflict)
	}
	if !idle {
		return tracker.ErrStaleFencingToken
	}
	if !ready {
		return fmt.Errorf("verify current dependencies: %w", corestore.ErrRevisionConflict)
	}
	return nil
}

func (s *session) RecoveryCommentHistory(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID) (string, int64, error) {
	var progress string
	var edit int64
	err := s.db.QueryRow(ctx, `SELECT
 coalesce((SELECT id FROM collaboration_events WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3 AND type='recovery.comments_examined' ORDER BY sequence DESC LIMIT 1),''),
 coalesce((SELECT sequence FROM collaboration_events WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3 AND type='comment.edited' ORDER BY sequence DESC LIMIT 1),0)`, s.organization, project, item).Scan(&progress, &edit)
	return progress, edit, mapError(ctx, err)
}
