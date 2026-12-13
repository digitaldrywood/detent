-- +goose Up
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

DROP TRIGGER IF EXISTS projects_bump_claim_watermark ON projects;

CREATE TRIGGER projects_insert_bump_claim_watermark
 AFTER INSERT ON projects
 FOR EACH ROW EXECUTE FUNCTION bump_claim_watermark();

CREATE TRIGGER projects_update_bump_claim_watermark
 AFTER UPDATE OF deleted_at, profile, require_dependencies, scheduling_rank, content_settings_revision ON projects
 FOR EACH ROW EXECUTE FUNCTION bump_claim_watermark();

-- +goose Down
DROP TRIGGER IF EXISTS projects_update_bump_claim_watermark ON projects;
DROP TRIGGER IF EXISTS projects_insert_bump_claim_watermark ON projects;

CREATE TRIGGER projects_bump_claim_watermark
 AFTER INSERT OR UPDATE ON projects
 FOR EACH ROW EXECUTE FUNCTION bump_claim_watermark();

DROP TRIGGER IF EXISTS issues_update_bump_claim_watermark ON issues;

CREATE TRIGGER issues_update_bump_claim_watermark
 AFTER UPDATE OF workflow_state_name, archived, revision, native_created_at, dispatch_generation, recovery_runner_id, recovery_version_id ON issues
 FOR EACH ROW
 WHEN (
  OLD.workflow_state_name IS DISTINCT FROM NEW.workflow_state_name
  OR OLD.archived IS DISTINCT FROM NEW.archived
  OR OLD.revision IS DISTINCT FROM NEW.revision
  OR OLD.native_created_at IS DISTINCT FROM NEW.native_created_at
  OR OLD.dispatch_generation IS DISTINCT FROM NEW.dispatch_generation
  OR OLD.recovery_runner_id IS DISTINCT FROM NEW.recovery_runner_id
  OR OLD.recovery_version_id IS DISTINCT FROM NEW.recovery_version_id
 )
 EXECUTE FUNCTION bump_claim_watermark();
