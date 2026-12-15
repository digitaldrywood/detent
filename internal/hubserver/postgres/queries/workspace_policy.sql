-- name: OrganizationWorkspacePolicy :one
SELECT organization_id, enabled, request_timeout_ns, retain_after_run_ns, idle_timeout_ns, max_lifetime_ns, plan_max_open, person_max_open, relay_memory_bytes, files_deny, terminal_enabled, terminal_isolation, terminal_record
FROM organization_workspace_policies
WHERE organization_id = $1;

-- name: SaveOrganizationWorkspacePolicy :exec
INSERT INTO organization_workspace_policies (
 organization_id, enabled, request_timeout_ns, retain_after_run_ns, idle_timeout_ns, max_lifetime_ns, plan_max_open, person_max_open, relay_memory_bytes, files_deny, terminal_enabled, terminal_isolation, terminal_record
) VALUES (
 $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13
)
ON CONFLICT (organization_id) DO NOTHING;
