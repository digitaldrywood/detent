-- +goose Up
DROP TRIGGER IF EXISTS issues_update_bump_claim_watermark ON issues;
CREATE TRIGGER issues_update_bump_claim_watermark
    AFTER UPDATE OF workflow_state_name, archived, native_created_at, dispatch_generation, recovery_runner_id, recovery_version_id, body_object_key, issue_contract_object_key ON issues
    FOR EACH ROW
    WHEN (
        OLD.workflow_state_name IS DISTINCT FROM NEW.workflow_state_name
        OR OLD.archived IS DISTINCT FROM NEW.archived
        OR OLD.native_created_at IS DISTINCT FROM NEW.native_created_at
        OR OLD.dispatch_generation IS DISTINCT FROM NEW.dispatch_generation
        OR OLD.recovery_runner_id IS DISTINCT FROM NEW.recovery_runner_id
        OR OLD.recovery_version_id IS DISTINCT FROM NEW.recovery_version_id
        OR OLD.body_object_key IS DISTINCT FROM NEW.body_object_key
        OR OLD.issue_contract_object_key IS DISTINCT FROM NEW.issue_contract_object_key
    )
    EXECUTE FUNCTION bump_claim_watermark();

-- +goose Down
DROP TRIGGER IF EXISTS issues_update_bump_claim_watermark ON issues;
CREATE TRIGGER issues_update_bump_claim_watermark
    AFTER UPDATE OF workflow_state_name, archived, native_created_at, dispatch_generation, recovery_runner_id, recovery_version_id ON issues
    FOR EACH ROW
    WHEN (
        OLD.workflow_state_name IS DISTINCT FROM NEW.workflow_state_name
        OR OLD.archived IS DISTINCT FROM NEW.archived
        OR OLD.native_created_at IS DISTINCT FROM NEW.native_created_at
        OR OLD.dispatch_generation IS DISTINCT FROM NEW.dispatch_generation
        OR OLD.recovery_runner_id IS DISTINCT FROM NEW.recovery_runner_id
        OR OLD.recovery_version_id IS DISTINCT FROM NEW.recovery_version_id
    )
    EXECUTE FUNCTION bump_claim_watermark();
