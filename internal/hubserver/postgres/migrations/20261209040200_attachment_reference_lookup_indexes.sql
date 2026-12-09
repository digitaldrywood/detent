-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
CREATE INDEX CONCURRENTLY IF NOT EXISTS runner_project_configs_payload_object_key_lookup
    ON runner_project_configurations (organization_id, payload_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS runner_project_configs_request_object_key_lookup
    ON runner_project_configurations (organization_id, request_payload_object_key)
    WHERE request_payload_object_key <> '';
CREATE INDEX CONCURRENTLY IF NOT EXISTS runner_project_configs_observation_object_key_lookup
    ON runner_project_configurations (organization_id, observation_payload_object_key)
    WHERE observation_payload_object_key <> '';
CREATE INDEX CONCURRENTLY IF NOT EXISTS runner_config_snapshots_defaults_object_key_lookup
    ON runner_configuration_snapshots (organization_id, defaults_object_key)
    WHERE defaults_object_key IS NOT NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS change_versions_landed_object_key_lookup
    ON change_versions (organization_id, landed_object_key)
    WHERE landed_object_key <> '';
CREATE INDEX CONCURRENTLY IF NOT EXISTS project_action_runs_command_object_key_lookup
    ON project_action_runs (organization_id, command_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS project_action_runs_output_object_key_lookup
    ON project_action_runs (organization_id, output_object_key)
    WHERE output_object_key IS NOT NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS runner_process_receipts_registration_object_key_lookup
    ON runner_process_receipts (organization_id, registration_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS runner_process_receipts_reap_object_key_lookup
    ON runner_process_receipts (organization_id, reap_object_key)
    WHERE reap_object_key IS NOT NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS github_cutovers_receipt_object_key_lookup
    ON github_cutovers (organization_id, receipt_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS github_outbound_payload_object_key_lookup
    ON github_outbound (organization_id, payload_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS github_webhook_receipts_payload_object_key_lookup
    ON github_webhook_receipts (organization_id, payload_object_key)
    WHERE payload_object_key <> '';
CREATE INDEX CONCURRENTLY IF NOT EXISTS neutral_import_records_payload_object_key_lookup
    ON neutral_import_records (organization_id, payload_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS hosted_runtime_revisions_object_key_lookup
    ON hosted_runtime_revisions (organization_id, object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS sprite_lifecycle_operations_receipt_object_key_lookup
    ON sprite_lifecycle_operations (organization_id, receipt_object_key)
    WHERE receipt_object_key IS NOT NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS scheduler_event_heads_payload_object_key_lookup
    ON scheduler_event_heads (organization_id, payload_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS workspace_terminal_recordings_cast_object_key_lookup
    ON workspace_terminal_recordings (organization_id, cast_object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS conversation_attachments_content_attachment_id_lookup
    ON conversation_attachments (organization_id, content_attachment_id, id)
    WHERE content_attachment_id IS NOT NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS conversations_org_content_attachment_id_lookup
    ON conversations (organization_id, content_attachment_id)
    WHERE content_attachment_id <> '';
CREATE INDEX CONCURRENTLY IF NOT EXISTS conversation_messages_org_content_attachment_id_lookup
    ON conversation_messages (organization_id, content_attachment_id)
    WHERE content_attachment_id <> '';
CREATE INDEX CONCURRENTLY IF NOT EXISTS conversation_questions_org_content_attachment_id_lookup
    ON conversation_questions (organization_id, content_attachment_id)
    WHERE content_attachment_id <> '';
CREATE INDEX CONCURRENTLY IF NOT EXISTS conversation_commands_org_content_attachment_id_lookup
    ON conversation_commands (organization_id, content_attachment_id)
    WHERE content_attachment_id <> '';
CREATE INDEX CONCURRENTLY IF NOT EXISTS conversation_events_org_content_attachment_id_lookup
    ON conversation_events (organization_id, content_attachment_id)
    WHERE content_attachment_id <> '';
CREATE INDEX CONCURRENTLY IF NOT EXISTS conversation_tool_revisions_content_attachment_id_lookup
    ON conversation_tool_revisions (organization_id, content_attachment_id)
    WHERE content_attachment_id <> '';
CREATE INDEX CONCURRENTLY IF NOT EXISTS issue_archive_message_payloads_content_id_lookup
    ON issue_archive_message_payloads (organization_id, content_id);
-- +goose StatementBegin
DO $$
DECLARE
    expected_count integer;
    valid_count integer;
    expected_names text[] := ARRAY[
        'runner_project_configs_payload_object_key_lookup',
        'runner_project_configs_request_object_key_lookup',
        'runner_project_configs_observation_object_key_lookup',
        'runner_config_snapshots_defaults_object_key_lookup',
        'change_versions_landed_object_key_lookup',
        'project_action_runs_command_object_key_lookup',
        'project_action_runs_output_object_key_lookup',
        'runner_process_receipts_registration_object_key_lookup',
        'runner_process_receipts_reap_object_key_lookup',
        'github_cutovers_receipt_object_key_lookup',
        'github_outbound_payload_object_key_lookup',
        'github_webhook_receipts_payload_object_key_lookup',
        'neutral_import_records_payload_object_key_lookup',
        'hosted_runtime_revisions_object_key_lookup',
        'sprite_lifecycle_operations_receipt_object_key_lookup',
        'scheduler_event_heads_payload_object_key_lookup',
        'workspace_terminal_recordings_cast_object_key_lookup',
        'conversation_attachments_content_attachment_id_lookup',
        'conversations_org_content_attachment_id_lookup',
        'conversation_messages_org_content_attachment_id_lookup',
        'conversation_questions_org_content_attachment_id_lookup',
        'conversation_commands_org_content_attachment_id_lookup',
        'conversation_events_org_content_attachment_id_lookup',
        'conversation_tool_revisions_content_attachment_id_lookup',
        'issue_archive_message_payloads_content_id_lookup'
    ];
BEGIN
    expected_count := array_length(expected_names, 1);
    SELECT count(*)
      INTO valid_count
      FROM pg_index i
      JOIN pg_class c ON c.oid = i.indexrelid
     WHERE c.relnamespace = 'public'::regnamespace
       AND c.relname = ANY(expected_names)
       AND i.indisvalid
       AND i.indisready;
    IF valid_count <> expected_count THEN
        RAISE EXCEPTION 'Attachment reference lookup indexes require repair';
    END IF;
END
$$;
-- +goose StatementEnd
RESET lock_timeout;

-- +goose Down
SET lock_timeout = '5s';
DROP INDEX CONCURRENTLY IF EXISTS issue_archive_message_payloads_content_id_lookup;
DROP INDEX CONCURRENTLY IF EXISTS conversation_tool_revisions_content_attachment_id_lookup;
DROP INDEX CONCURRENTLY IF EXISTS conversation_events_org_content_attachment_id_lookup;
DROP INDEX CONCURRENTLY IF EXISTS conversation_commands_org_content_attachment_id_lookup;
DROP INDEX CONCURRENTLY IF EXISTS conversation_questions_org_content_attachment_id_lookup;
DROP INDEX CONCURRENTLY IF EXISTS conversation_messages_org_content_attachment_id_lookup;
DROP INDEX CONCURRENTLY IF EXISTS conversations_org_content_attachment_id_lookup;
DROP INDEX CONCURRENTLY IF EXISTS conversation_attachments_content_attachment_id_lookup;
DROP INDEX CONCURRENTLY IF EXISTS workspace_terminal_recordings_cast_object_key_lookup;
DROP INDEX CONCURRENTLY IF EXISTS scheduler_event_heads_payload_object_key_lookup;
DROP INDEX CONCURRENTLY IF EXISTS sprite_lifecycle_operations_receipt_object_key_lookup;
DROP INDEX CONCURRENTLY IF EXISTS hosted_runtime_revisions_object_key_lookup;
DROP INDEX CONCURRENTLY IF EXISTS neutral_import_records_payload_object_key_lookup;
DROP INDEX CONCURRENTLY IF EXISTS github_webhook_receipts_payload_object_key_lookup;
DROP INDEX CONCURRENTLY IF EXISTS github_outbound_payload_object_key_lookup;
DROP INDEX CONCURRENTLY IF EXISTS github_cutovers_receipt_object_key_lookup;
DROP INDEX CONCURRENTLY IF EXISTS runner_process_receipts_reap_object_key_lookup;
DROP INDEX CONCURRENTLY IF EXISTS runner_process_receipts_registration_object_key_lookup;
DROP INDEX CONCURRENTLY IF EXISTS project_action_runs_output_object_key_lookup;
DROP INDEX CONCURRENTLY IF EXISTS project_action_runs_command_object_key_lookup;
DROP INDEX CONCURRENTLY IF EXISTS change_versions_landed_object_key_lookup;
DROP INDEX CONCURRENTLY IF EXISTS runner_config_snapshots_defaults_object_key_lookup;
DROP INDEX CONCURRENTLY IF EXISTS runner_project_configs_observation_object_key_lookup;
DROP INDEX CONCURRENTLY IF EXISTS runner_project_configs_request_object_key_lookup;
DROP INDEX CONCURRENTLY IF EXISTS runner_project_configs_payload_object_key_lookup;
RESET lock_timeout;
