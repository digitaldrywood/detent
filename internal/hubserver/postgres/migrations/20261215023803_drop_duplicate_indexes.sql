-- +goose NO TRANSACTION
-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS public.attempt_diff_body_references_key_idx;
DROP INDEX CONCURRENTLY IF EXISTS public.issues_scan_idx;
DROP INDEX CONCURRENTLY IF EXISTS public.change_requests_scope_idx;
DROP INDEX CONCURRENTLY IF EXISTS platform.archive_binding_origins;

-- +goose Down
CREATE INDEX CONCURRENTLY IF NOT EXISTS attempt_diff_body_references_key_idx
    ON public.attempt_diff_body_references (organization_id, object_key);
CREATE INDEX CONCURRENTLY IF NOT EXISTS issues_scan_idx
    ON public.issues (organization_id, project_id, id);
CREATE INDEX CONCURRENTLY IF NOT EXISTS change_requests_scope_idx
    ON public.change_requests (organization_id, project_id, work_item_id, id);
CREATE INDEX CONCURRENTLY IF NOT EXISTS archive_binding_origins
    ON platform.archive_storage_bindings (organization_id, lower(endpoint));
