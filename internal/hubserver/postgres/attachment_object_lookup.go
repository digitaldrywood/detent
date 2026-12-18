package postgres

import (
	"context"

	"github.com/digitaldrywood/detent/internal/attachment"
)

func (s *session) AttachmentObjectExists(ctx context.Context, id, key string) (bool, error) {
	var exists bool
	if key == "" {
		err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM attachments WHERE organization_id=$1 AND id=$2 AND object_deleted_at IS NULL)`, s.organization, id).Scan(&exists)
		return exists, mapError(ctx, err)
	}
	err := s.db.QueryRow(ctx, `SELECT `+attachmentReferenced+` FROM (VALUES ($2::text)) AS c(key)`, s.organization, key).Scan(&exists)
	return exists, mapError(ctx, err)
}

func (s *session) ReferencedAttachmentObjects(ctx context.Context, keys []string) ([]bool, error) {
	if len(keys) == 0 || len(keys) > attachment.ReferenceBatchSize {
		return nil, attachment.ErrInvalid
	}
	var result []bool
	err := s.db.QueryRow(ctx, `SELECT ARRAY(SELECT `+attachmentReferenced+` FROM unnest($2::text[]) WITH ORDINALITY AS c(key,n) ORDER BY c.n)`, s.organization, keys).Scan(&result)
	return result, mapError(ctx, err)
}

func (s *session) ExternalAttachmentObjectReferenced(ctx context.Context, key string) (bool, error) {
	if key == "" {
		return false, attachment.ErrInvalid
	}
	var exists bool
	err := s.db.QueryRow(ctx, `SELECT `+externalAttachmentObjectReferenced+` FROM (VALUES ($2::text)) AS c(key)`, s.organization, key).Scan(&exists)
	return exists, mapError(ctx, err)
}

func (s *session) AttachmentObjectsExist(ctx context.Context, ids []string) ([]bool, error) {
	if len(ids) == 0 || len(ids) > attachment.ReferenceBatchSize {
		return nil, attachment.ErrInvalid
	}
	var result []bool
	err := s.db.QueryRow(ctx, `SELECT ARRAY(SELECT EXISTS (SELECT 1 FROM attachments WHERE organization_id=$1 AND id=c.id AND object_deleted_at IS NULL) FROM unnest($2::text[]) WITH ORDINALITY AS c(id,n) ORDER BY c.n)`, s.organization, ids).Scan(&result)
	return result, mapError(ctx, err)
}

const attachmentReferenced = `EXISTS (SELECT 1 FROM archive_objects WHERE organization_id=$1 AND object_key=c.key) OR
` + externalAttachmentObjectReferenced + ` OR
EXISTS (SELECT 1 FROM conversation_content_objects WHERE organization_id=$1 AND object_key=c.key)`

const externalAttachmentObjectReferenced = `EXISTS (SELECT 1 FROM runner_session_history WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM runner_sessions WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND registration_object_key=c.key) OR
EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND reap_object_key=c.key) OR
EXISTS (SELECT 1 FROM collaboration_events WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM attempt_diff_body_references WHERE organization_id=$1 AND object_key=c.key) OR
EXISTS (SELECT 1 FROM native_commands WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM collaboration_versions WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM native_comments WHERE organization_id=$1 AND body_object_key=c.key) OR
EXISTS (SELECT 1 FROM attachments WHERE organization_id=$1 AND object_key=c.key AND object_deleted_at IS NULL) OR
EXISTS (SELECT 1 FROM github_webhook_receipts WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM core_work_events WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM native_board_deltas WHERE organization_id=$1 AND current_object_key=c.key) OR
EXISTS (SELECT 1 FROM native_board_deltas WHERE organization_id=$1 AND previous_object_key=c.key) OR
EXISTS (SELECT 1 FROM native_attempts WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM native_attempts WHERE organization_id=$1 AND artifacts_object_key=c.key) OR
EXISTS (SELECT 1 FROM native_attempts WHERE organization_id=$1 AND checkpoint_object_key=c.key) OR
EXISTS (SELECT 1 FROM hosted_audit WHERE organization_id=$1 AND mutation_object_key=c.key) OR
EXISTS (SELECT 1 FROM issues WHERE organization_id=$1 AND body_object_key=c.key) OR
EXISTS (SELECT 1 FROM issues WHERE organization_id=$1 AND issue_contract_object_key=c.key) OR
EXISTS (SELECT 1 FROM issues WHERE organization_id=$1 AND report_context_object_key=c.key) OR
EXISTS (SELECT 1 FROM native_board_items WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM change_versions WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM change_versions WHERE organization_id=$1 AND source_object_key=c.key) OR
EXISTS (SELECT 1 FROM change_requests WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM change_evidence WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM change_landing_receipts WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM change_review_policy_revisions WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM cost_observation_revisions WHERE organization_id=$1 AND object_key=c.key) OR
EXISTS (SELECT 1 FROM cost_import_rows WHERE organization_id=$1 AND object_key=c.key) OR
EXISTS (SELECT 1 FROM policy_revisions WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM team_thread_posts WHERE organization_id=$1 AND body_object_key=c.key) OR
EXISTS (SELECT 1 FROM health_findings WHERE organization_id=$1 AND evidence_object_key=c.key) OR
EXISTS (SELECT 1 FROM linked_issue_sources WHERE organization_id=$1 AND snapshot_object_key=c.key) OR
EXISTS (SELECT 1 FROM organizations WHERE organization_id=$1 AND model_selection_object_key=c.key) OR
EXISTS (SELECT 1 FROM projects WHERE organization_id=$1 AND model_selection_object_key=c.key) OR
EXISTS (SELECT 1 FROM projects WHERE organization_id=$1 AND states_object_key=c.key) OR
EXISTS (SELECT 1 FROM projects WHERE organization_id=$1 AND workflow_object_key=c.key) OR
EXISTS (SELECT 1 FROM project_settings WHERE organization_id=$1 AND model_key<>'' AND model_key=c.key) OR
EXISTS (SELECT 1 FROM project_settings WHERE organization_id=$1 AND workflow_key<>'' AND workflow_key=c.key) OR
EXISTS (SELECT 1 FROM project_settings WHERE organization_id=$1 AND icon_image_key<>'' AND icon_image_key=c.key) OR
EXISTS (SELECT 1 FROM ai_credit_reason_references WHERE organization_id=$1 AND object_key=c.key) OR
EXISTS (SELECT 1 FROM github_import_records WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM hosted_billing_audit WHERE organization_id=$1 AND object_key=c.key) OR
EXISTS (SELECT 1 FROM hosted_billing_retired WHERE organization_id=$1 AND object_key=c.key) OR
EXISTS (SELECT 1 FROM hosted_plan_audit WHERE organization_id=$1 AND object_key=c.key) OR
EXISTS (SELECT 1 FROM onboarding_issue_intake WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM project_actions WHERE organization_id=$1 AND command_object_key=c.key) OR
EXISTS (SELECT 1 FROM runner_audit_dispositions WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM runner_project_configurations WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM runner_project_configurations WHERE organization_id=$1 AND request_payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM runner_project_configurations WHERE organization_id=$1 AND observation_payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM runner_configuration_snapshots WHERE organization_id=$1 AND defaults_object_key=c.key) OR
EXISTS (SELECT 1 FROM change_versions WHERE organization_id=$1 AND landed_object_key=c.key) OR
EXISTS (SELECT 1 FROM project_action_runs WHERE organization_id=$1 AND command_object_key=c.key) OR
EXISTS (SELECT 1 FROM project_action_runs WHERE organization_id=$1 AND output_object_key=c.key) OR
EXISTS (SELECT 1 FROM github_cutovers WHERE organization_id=$1 AND receipt_object_key=c.key) OR
EXISTS (SELECT 1 FROM github_outbound WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM neutral_import_records WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM hosted_runtime_revisions WHERE organization_id=$1 AND object_key=c.key) OR
EXISTS (SELECT 1 FROM organization_sprite_pools WHERE organization_id=$1 AND bootstrap_object_key=c.key) OR
EXISTS (SELECT 1 FROM sprite_lifecycle_operations WHERE organization_id=$1 AND receipt_object_key=c.key) OR
EXISTS (SELECT 1 FROM scheduler_event_heads WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM workspace_terminal_recordings WHERE organization_id=$1 AND cast_object_key=c.key)`
