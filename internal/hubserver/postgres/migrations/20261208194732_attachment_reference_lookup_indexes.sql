-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
CREATE INDEX CONCURRENTLY IF NOT EXISTS runner_project_cfg_payload_key_idx ON runner_project_configurations (organization_id, payload_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS runner_project_cfg_req_payload_key_idx ON runner_project_configurations (organization_id, request_payload_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS runner_project_cfg_obs_payload_key_idx ON runner_project_configurations (organization_id, observation_payload_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS runner_cfg_snapshots_defaults_key_idx ON runner_configuration_snapshots (organization_id, defaults_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS change_versions_landed_object_key_idx ON change_versions (organization_id, landed_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS project_action_runs_cmd_object_key_idx ON project_action_runs (organization_id, command_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS project_action_runs_out_object_key_idx ON project_action_runs (organization_id, output_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS runner_process_receipts_reg_key_idx ON runner_process_receipts (organization_id, registration_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS runner_process_receipts_reap_key_idx ON runner_process_receipts (organization_id, reap_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS github_cutovers_receipt_object_key_idx ON github_cutovers (organization_id, receipt_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS github_outbound_payload_object_key_idx ON github_outbound (organization_id, payload_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS github_webhook_receipts_payload_key_idx ON github_webhook_receipts (organization_id, payload_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS neutral_import_records_payload_key_idx ON neutral_import_records (organization_id, payload_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS hosted_runtime_revisions_object_key_idx ON hosted_runtime_revisions (organization_id, object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS sprite_lifecycle_ops_receipt_key_idx ON sprite_lifecycle_operations (organization_id, receipt_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS scheduler_event_heads_payload_key_idx ON scheduler_event_heads (organization_id, payload_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS workspace_terminal_rec_cast_key_idx ON workspace_terminal_recordings (organization_id, cast_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS conversation_attachments_content_idx ON conversation_attachments (organization_id, content_attachment_id, id);
CREATE INDEX CONCURRENTLY IF NOT EXISTS conversations_content_attachment_idx ON conversations (organization_id, content_attachment_id);
CREATE INDEX CONCURRENTLY IF NOT EXISTS conversation_messages_content_idx ON conversation_messages (organization_id, content_attachment_id);
CREATE INDEX CONCURRENTLY IF NOT EXISTS conversation_questions_content_idx ON conversation_questions (organization_id, content_attachment_id);
CREATE INDEX CONCURRENTLY IF NOT EXISTS conversation_commands_content_idx ON conversation_commands (organization_id, content_attachment_id);
CREATE INDEX CONCURRENTLY IF NOT EXISTS conversation_events_content_idx ON conversation_events (organization_id, content_attachment_id);
CREATE INDEX CONCURRENTLY IF NOT EXISTS conversation_tool_revisions_content_idx ON conversation_tool_revisions (organization_id, content_attachment_id);
CREATE INDEX CONCURRENTLY IF NOT EXISTS issue_archive_msg_payloads_content_idx ON issue_archive_message_payloads (organization_id, content_id);
-- +goose StatementBegin
DO $$ BEGIN
 IF (
  SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
  WHERE c.relnamespace='public'::regnamespace
  AND c.relname IN (
   'runner_project_cfg_payload_key_idx',
   'runner_project_cfg_req_payload_key_idx',
   'runner_project_cfg_obs_payload_key_idx',
   'runner_cfg_snapshots_defaults_key_idx',
   'change_versions_landed_object_key_idx',
   'project_action_runs_cmd_object_key_idx',
   'project_action_runs_out_object_key_idx',
   'runner_process_receipts_reg_key_idx',
   'runner_process_receipts_reap_key_idx',
   'github_cutovers_receipt_object_key_idx',
   'github_outbound_payload_object_key_idx',
   'github_webhook_receipts_payload_key_idx',
   'neutral_import_records_payload_key_idx',
   'hosted_runtime_revisions_object_key_idx',
   'sprite_lifecycle_ops_receipt_key_idx',
   'scheduler_event_heads_payload_key_idx',
   'workspace_terminal_rec_cast_key_idx',
   'conversation_attachments_content_idx',
   'conversations_content_attachment_idx',
   'conversation_messages_content_idx',
   'conversation_questions_content_idx',
   'conversation_commands_content_idx',
   'conversation_events_content_idx',
   'conversation_tool_revisions_content_idx',
   'issue_archive_msg_payloads_content_idx'
  )
  AND i.indisvalid AND i.indisready
 ) <> 25 THEN RAISE EXCEPTION 'Attachment reference lookup indexes require repair'; END IF;
END $$;
-- +goose StatementEnd
RESET lock_timeout;

-- +goose Down
SET lock_timeout = '5s';
DROP INDEX CONCURRENTLY IF EXISTS issue_archive_msg_payloads_content_idx;
DROP INDEX CONCURRENTLY IF EXISTS conversation_tool_revisions_content_idx;
DROP INDEX CONCURRENTLY IF EXISTS conversation_events_content_idx;
DROP INDEX CONCURRENTLY IF EXISTS conversation_commands_content_idx;
DROP INDEX CONCURRENTLY IF EXISTS conversation_questions_content_idx;
DROP INDEX CONCURRENTLY IF EXISTS conversation_messages_content_idx;
DROP INDEX CONCURRENTLY IF EXISTS conversations_content_attachment_idx;
DROP INDEX CONCURRENTLY IF EXISTS conversation_attachments_content_idx;
DROP INDEX CONCURRENTLY IF EXISTS workspace_terminal_rec_cast_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS scheduler_event_heads_payload_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS sprite_lifecycle_ops_receipt_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS hosted_runtime_revisions_object_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS neutral_import_records_payload_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS github_webhook_receipts_payload_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS github_outbound_payload_object_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS github_cutovers_receipt_object_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS runner_process_receipts_reap_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS runner_process_receipts_reg_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS project_action_runs_out_object_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS project_action_runs_cmd_object_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS change_versions_landed_object_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS runner_cfg_snapshots_defaults_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS runner_project_cfg_obs_payload_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS runner_project_cfg_req_payload_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS runner_project_cfg_payload_key_idx;
RESET lock_timeout;
