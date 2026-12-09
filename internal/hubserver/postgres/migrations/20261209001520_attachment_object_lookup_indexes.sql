-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
CREATE INDEX CONCURRENTLY IF NOT EXISTS runner_project_configurations_payload_object_key_idx
    ON runner_project_configurations (organization_id, payload_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS runner_project_configurations_request_payload_key_idx
    ON runner_project_configurations (organization_id, request_payload_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS runner_project_configurations_observation_payload_key_idx
    ON runner_project_configurations (organization_id, observation_payload_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS runner_configuration_snapshots_defaults_object_key_idx
    ON runner_configuration_snapshots (organization_id, defaults_object_key)
    WHERE defaults_object_key IS NOT NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS change_versions_landed_object_key_idx
    ON change_versions (organization_id, landed_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS project_action_runs_command_object_key_idx
    ON project_action_runs (organization_id, command_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS project_action_runs_output_object_key_idx
    ON project_action_runs (organization_id, output_object_key)
    WHERE output_object_key IS NOT NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS runner_process_receipts_registration_object_key_idx
    ON runner_process_receipts (organization_id, registration_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS runner_process_receipts_reap_object_key_idx
    ON runner_process_receipts (organization_id, reap_object_key)
    WHERE reap_object_key IS NOT NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS github_cutovers_receipt_object_key_idx
    ON github_cutovers (organization_id, receipt_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS github_outbound_payload_object_key_idx
    ON github_outbound (organization_id, payload_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS github_webhook_receipts_payload_object_key_idx
    ON github_webhook_receipts (organization_id, payload_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS neutral_import_records_payload_object_key_idx
    ON neutral_import_records (organization_id, payload_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS hosted_runtime_revisions_object_key_idx
    ON hosted_runtime_revisions (organization_id, object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS sprite_lifecycle_operations_receipt_object_key_idx
    ON sprite_lifecycle_operations (organization_id, receipt_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS scheduler_event_heads_payload_object_key_idx
    ON scheduler_event_heads (organization_id, payload_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS workspace_terminal_recordings_cast_object_key_idx
    ON workspace_terminal_recordings (organization_id, cast_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS conversation_attachments_content_attachment_id_idx
    ON conversation_attachments (organization_id, content_attachment_id, id)
    WHERE content_attachment_id IS NOT NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS conversation_tool_revisions_content_attachment_id_idx
    ON conversation_tool_revisions (organization_id, content_attachment_id);
CREATE INDEX CONCURRENTLY IF NOT EXISTS issue_archive_message_payloads_content_id_idx
    ON issue_archive_message_payloads (organization_id, content_id);
-- +goose StatementBegin
DO $$
DECLARE
    expected_count integer := 20;
    valid_count integer;
BEGIN
    SELECT count(*)
      INTO valid_count
      FROM pg_index i
      JOIN pg_class c ON c.oid = i.indexrelid
     WHERE c.relnamespace = 'public'::regnamespace
       AND c.relname IN (
           'runner_project_configurations_payload_object_key_idx',
           'runner_project_configurations_request_payload_key_idx',
           'runner_project_configurations_observation_payload_key_idx',
           'runner_configuration_snapshots_defaults_object_key_idx',
           'change_versions_landed_object_key_idx',
           'project_action_runs_command_object_key_idx',
           'project_action_runs_output_object_key_idx',
           'runner_process_receipts_registration_object_key_idx',
           'runner_process_receipts_reap_object_key_idx',
           'github_cutovers_receipt_object_key_idx',
           'github_outbound_payload_object_key_idx',
           'github_webhook_receipts_payload_object_key_idx',
           'neutral_import_records_payload_object_key_idx',
           'hosted_runtime_revisions_object_key_idx',
           'sprite_lifecycle_operations_receipt_object_key_idx',
           'scheduler_event_heads_payload_object_key_idx',
           'workspace_terminal_recordings_cast_object_key_idx',
           'conversation_attachments_content_attachment_id_idx',
           'conversation_tool_revisions_content_attachment_id_idx',
           'issue_archive_message_payloads_content_id_idx'
       )
       AND i.indisvalid
       AND i.indisready;
    IF valid_count <> expected_count THEN
        RAISE EXCEPTION 'Attachment object lookup indexes require repair (% of % valid)', valid_count, expected_count;
    END IF;
END
$$;
-- +goose StatementEnd
RESET lock_timeout;

-- +goose Down
SET lock_timeout = '5s';
DROP INDEX CONCURRENTLY IF EXISTS issue_archive_message_payloads_content_id_idx;
DROP INDEX CONCURRENTLY IF EXISTS conversation_tool_revisions_content_attachment_id_idx;
DROP INDEX CONCURRENTLY IF EXISTS conversation_attachments_content_attachment_id_idx;
DROP INDEX CONCURRENTLY IF EXISTS workspace_terminal_recordings_cast_object_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS scheduler_event_heads_payload_object_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS sprite_lifecycle_operations_receipt_object_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS hosted_runtime_revisions_object_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS neutral_import_records_payload_object_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS github_webhook_receipts_payload_object_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS github_outbound_payload_object_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS github_cutovers_receipt_object_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS runner_process_receipts_reap_object_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS runner_process_receipts_registration_object_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS project_action_runs_output_object_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS project_action_runs_command_object_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS change_versions_landed_object_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS runner_configuration_snapshots_defaults_object_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS runner_project_configurations_observation_payload_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS runner_project_configurations_request_payload_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS runner_project_configurations_payload_object_key_idx;
RESET lock_timeout;
