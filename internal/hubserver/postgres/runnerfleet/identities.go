package runnerfleet

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func checkPage(limit int) error {
	if limit < 1 || limit > corestore.MaxPageSize {
		return corestore.ErrInvalidPage
	}
	return nil
}

func RunnerEnrollmentByTokenHash(ctx context.Context, tx pgcore.Transaction, readOnly bool, hash string) (runnerstore.Enrollment, error) {
	return runnerEnrollment(ctx, tx, readOnly, `token_hash=$2`, hash)
}

func RunnerEnrollment(ctx context.Context, tx pgcore.Transaction, readOnly bool, id string) (runnerstore.Enrollment, error) {
	return runnerEnrollment(ctx, tx, readOnly, `id=$2`, id)
}

func runnerEnrollment(ctx context.Context, tx pgcore.Transaction, readOnly bool, predicate string, value any) (runnerstore.Enrollment, error) {
	var row runnerstore.Enrollment
	var operations []string
	var runnerID, machineID string
	var redeemedAt, revokedAt pgtype.Timestamptz
	query := `SELECT organization_id,id,runner_id,machine_id,token_hash,scope,shared_machine,operations,created_at,expires_at,created_by,redeemed_at,revoked_at FROM runner_enrollments WHERE organization_id=$1 AND ` + predicate
	if !readOnly {
		query += ` FOR UPDATE`
	}
	err := tx.DB.QueryRow(ctx, query, tx.Organization, value).Scan(&row.OrganizationID, &row.ID, &runnerID, &machineID, &row.TokenHash, &row.Scope, &row.SharedMachine, &operations, &row.CreatedAt, &row.ExpiresAt, &row.CreatedBy, &redeemedAt, &revokedAt)
	if err != nil {
		return runnerstore.Enrollment{}, pgcore.MapError(ctx, err)
	}
	row.RunnerID = runnerID
	row.MachineID = tracker.MachineID(machineID)
	row.Operations = append([]string(nil), operations...)
	if redeemedAt.Valid {
		row.RedeemedAt = &redeemedAt.Time
	}
	if revokedAt.Valid {
		row.RevokedAt = &revokedAt.Time
	}
	rows, err := tx.DB.Query(ctx, `SELECT project_id FROM runner_enrollment_projects WHERE organization_id=$1 AND enrollment_id=$2 ORDER BY project_id`, tx.Organization, row.ID)
	if err != nil {
		return runnerstore.Enrollment{}, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		var project tracker.ProjectID
		if err := rows.Scan(&project); err != nil {
			return runnerstore.Enrollment{}, pgcore.MapError(ctx, err)
		}
		row.ProjectIDs = append(row.ProjectIDs, project)
	}
	return row, pgcore.MapError(ctx, rows.Err())
}

func RunnerIdentity(ctx context.Context, tx pgcore.Transaction, readOnly bool, locked *runnerstore.Identity, id string) (runnerstore.Identity, error) {
	return runnerIdentity(ctx, tx, readOnly, locked, `runner_id=$2`, id)
}

func RunnerIdentityByCredential(ctx context.Context, tx pgcore.Transaction, readOnly bool, locked *runnerstore.Identity, id string) (runnerstore.Identity, error) {
	return runnerIdentity(ctx, tx, readOnly, locked, `token_id=$2`, id)
}

func RunnerForLease(ctx context.Context, tx pgcore.Transaction, readOnly bool, locked *runnerstore.Identity, leaseID string) (runnerstore.Identity, error) {
	var runnerID string
	err := tx.DB.QueryRow(ctx, `SELECT runner_id FROM runner_lease_assignments WHERE organization_id=$1 AND lease_id=$2`, tx.Organization, leaseID).Scan(&runnerID)
	if err != nil {
		return runnerstore.Identity{}, pgcore.MapError(ctx, err)
	}
	return RunnerIdentity(ctx, tx, readOnly, locked, runnerID)
}

func RunnerProjects(ctx context.Context, tx pgcore.Transaction, readOnly bool, locked *runnerstore.Identity, runnerID string, limit int) ([]tracker.ProjectID, error) {
	if limit < 1 || limit > runnerstore.MaxRunnerProjectList {
		return nil, corestore.ErrInvalidPage
	}
	identity, err := RunnerIdentityRow(ctx, tx, readOnly, locked, `runner_id=$2`, runnerID)
	if err != nil {
		return nil, err
	}
	return RoutingProjects(ctx, tx, &identity, limit)
}

const RoutingProjectsSQL = `SELECT kind,key,number,value FROM (
SELECT 0 AS kind,'' AS key,position AS number,window_spec AS value FROM runner_availability_windows WHERE organization_id=$1 AND runner_id=$2
UNION ALL
SELECT 1,slot_key,capacity,'' FROM runner_availability_window_slots WHERE organization_id=$1 AND runner_id=$2
UNION ALL
SELECT 2,project_id,capacity_limit,'' FROM runner_project_capacity_limits WHERE organization_id=$1 AND runner_id=$2
UNION ALL
(SELECT 3,project_id,rank,'' FROM runner_project_ranks WHERE organization_id=$1 AND runner_id=$2 ORDER BY project_id LIMIT $6)
UNION ALL
(SELECT 4,p.id,0,'' FROM projects p WHERE p.organization_id=$1 AND p.deleted_at IS NULL AND $5>1 AND ($4='organization' OR EXISTS (SELECT 1 FROM token_grants g WHERE g.organization_id=$1 AND g.token_id=$3 AND g.project_id=p.id)) ORDER BY p.id LIMIT $5)
) routing_projects ORDER BY kind,key,number`

func RoutingProjects(ctx context.Context, tx pgcore.Transaction, identity *runnerstore.Identity, limit int) ([]tracker.ProjectID, error) {
	runnerID := identity.RunnerID
	rows, err := tx.DB.Query(ctx, RoutingProjectsSQL, tx.Organization, runnerID, identity.TokenID, identity.Scope, limit+1, runnerstore.MaxRunnerProjectRanks+1)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	projects := make([]tracker.ProjectID, 0)
	identity.Availability.Windows = []string{}
	identity.Availability.WindowSlots = make(map[string]int)
	identity.ProjectCapacityLimits = make(map[tracker.ProjectID]int)
	identity.ProjectRanks = make(map[tracker.ProjectID]int)
	for rows.Next() {
		var kind, number int
		var key, value string
		if err := rows.Scan(&kind, &key, &number, &value); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		switch kind {
		case 0:
			if number != len(identity.Availability.Windows) {
				return nil, corestore.ErrInvalidPage
			}
			identity.Availability.Windows = append(identity.Availability.Windows, value)
		case 1:
			identity.Availability.WindowSlots[key] = number
		case 2:
			identity.ProjectCapacityLimits[tracker.ProjectID(key)] = number
		case 3:
			identity.ProjectRanks[tracker.ProjectID(key)] = number
			if len(identity.ProjectRanks) > runnerstore.MaxRunnerProjectRanks {
				return nil, runnerstore.ErrInvalidRecord
			}
		case 4:
			projects = append(projects, tracker.ProjectID(key))
		}
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return nil, err
	}
	if len(projects) > limit {
		return nil, runnerstore.ErrLimitExceeded
	}
	return projects, nil
}

const runnerProjectAuthoritySourceSQL = `
SELECT 1 FROM runner_identities r
JOIN api_tokens t ON t.organization_id=r.organization_id AND t.id=r.token_id
JOIN projects p ON p.organization_id=r.organization_id AND p.id=$3 AND p.deleted_at IS NULL
WHERE r.organization_id=$1 AND `

const ActiveRunnerCredentialSQL = `r.removed_at IS NULL
AND r.expires_at>$4 AND t.scope='worker' AND t.key_kind='service' AND t.revoked_at IS NULL
AND t.created_at<=$4 AND (t.expires_at IS NULL OR t.expires_at>$4)`

const runnerProjectAuthorityRuleSQL = ` AND ` + ActiveRunnerCredentialSQL + `
AND (r.scope='organization' OR EXISTS (SELECT 1 FROM token_grants g WHERE g.organization_id=r.organization_id AND g.token_id=r.token_id AND g.project_id=p.id))`

const ProjectAuthorizedSQL = runnerProjectAuthoritySourceSQL + `r.runner_id=$2` + runnerProjectAuthorityRuleSQL

const runnerCredentialProjectAuthorizedSQL = runnerProjectAuthoritySourceSQL + `r.token_id=$2` + runnerProjectAuthorityRuleSQL

func RunnerProjectAuthorized(ctx context.Context, tx pgcore.Transaction, runnerID string, project tracker.ProjectID, now time.Time) (bool, error) {
	var allowed bool
	err := tx.DB.QueryRow(ctx, `SELECT EXISTS (`+ProjectAuthorizedSQL+`)`, tx.Organization, runnerID, project, now).Scan(&allowed)
	return allowed, pgcore.MapError(ctx, err)
}

func CredentialProjectAuthorized(ctx context.Context, tx pgcore.Transaction, credentialID string, project tracker.ProjectID, now time.Time) (bool, error) {
	var allowed bool
	err := tx.DB.QueryRow(ctx, `SELECT EXISTS (`+runnerCredentialProjectAuthorizedSQL+`)`, tx.Organization, credentialID, project, now).Scan(&allowed)
	return allowed, err
}

func runnerIdentity(ctx context.Context, tx pgcore.Transaction, readOnly bool, locked *runnerstore.Identity, predicate string, value any) (runnerstore.Identity, error) {
	if locked != nil && (predicate == `runner_id=$2` && value == locked.RunnerID || predicate == `token_id=$2` && value == locked.TokenID) {
		return *locked, nil
	}
	row, err := RunnerIdentityRow(ctx, tx, readOnly, locked, predicate, value)
	if err != nil {
		return runnerstore.Identity{}, err
	}
	if err := runnerIdentityRouting(ctx, tx, &row); err != nil {
		return runnerstore.Identity{}, err
	}
	return row, nil
}

func RunnerIdentityRow(ctx context.Context, tx pgcore.Transaction, readOnly bool, locked *runnerstore.Identity, predicate string, value any) (runnerstore.Identity, error) {
	if locked != nil && (predicate == `runner_id=$2` && value == locked.RunnerID || predicate == `token_id=$2` && value == locked.TokenID) {
		return *locked, nil
	}
	query := IdentitySelect + predicate
	if !readOnly {
		query += ` FOR UPDATE`
	}
	return ScanIdentity(ctx, tx.DB.QueryRow(ctx, query, tx.Organization, value))
}

const IdentitySelect = `SELECT organization_id,runner_id,machine_id,token_id,enrollment_id,scope,state,revision,tags,machine_use,isolation_tier,host_services,availability_timezone,availability_hard_deadline,operations,display_name,capacity_limit,reported_capacity,os,architecture,antigravity_home,created_at,expires_at,last_heartbeat_at,removed_at,capacity_config_revision,capacity_config_local_limit,capacity_config_client_limit,capacity_config_runtime_limit,capacity_config_manageable,capacity_config_constraint,capacity_config_observed_at,capacity_request_revision,capacity_request_limit,capacity_request_backend FROM runner_identities WHERE organization_id=$1 AND `

func ScanIdentity(ctx context.Context, result interface{ Scan(...any) error }) (runnerstore.Identity, error) {
	var row runnerstore.Identity
	var operations []string
	var tags, hostServices []string
	var machineID string
	var removedAt pgtype.Timestamptz
	var capacityRevision, capacityConstraint pgtype.Text
	var capacityLocal, capacityClient, capacityRuntime pgtype.Int8
	var capacityManageable pgtype.Bool
	var capacityObserved pgtype.Timestamptz
	var application runnerauth.CapacityRequest
	err := result.Scan(&row.OrganizationID, &row.RunnerID, &machineID, &row.TokenID, &row.EnrollmentID, &row.Scope, &row.State, &row.Revision, &tags, &row.MachineUse, &row.IsolationTier, &hostServices, &row.Availability.Timezone, &row.Availability.HardDeadline, &operations, &row.DisplayName, &row.CapacityLimit, &row.ReportedCapacity, &row.OS, &row.Architecture, &row.AntigravityHome, &row.CreatedAt, &row.ExpiresAt, &row.LastHeartbeatAt, &removedAt, &capacityRevision, &capacityLocal, &capacityClient, &capacityRuntime, &capacityManageable, &capacityConstraint, &capacityObserved, &application.ExpectedConfigRevision, &application.Capacity, &application.Backend)
	if err != nil {
		return runnerstore.Identity{}, pgcore.MapError(ctx, err)
	}
	row.MachineID = tracker.MachineID(machineID)
	row.Operations = append([]string(nil), operations...)
	row.Tags = append([]string(nil), tags...)
	row.HostServices = append([]string(nil), hostServices...)
	if removedAt.Valid {
		row.RemovedAt = &removedAt.Time
	}
	if capacityRevision.Valid {
		config := runnerauth.CapacityConfig{Revision: capacityRevision.String, LocalLimit: int(capacityLocal.Int64), ClientLimit: int(capacityClient.Int64), RuntimeLimit: int(capacityRuntime.Int64), Manageable: capacityManageable.Bool, Constraint: capacityConstraint.String, ObservedAt: capacityObserved.Time}
		if err := config.Validate(); err != nil {
			return runnerstore.Identity{}, corestore.ErrInvalidPage
		}
		row.CapacityConfig = &config
	}
	if application.ExpectedConfigRevision != "" {
		if err := application.Validate(); err != nil {
			return runnerstore.Identity{}, corestore.ErrInvalidPage
		}
		row.CapacityRequest = &application
	}
	return row, nil
}

func runnerIdentityRouting(ctx context.Context, tx pgcore.Transaction, row *runnerstore.Identity) error {
	_, err := RoutingProjects(ctx, tx, row, 0)
	return err
}

func RunnerActiveLeaseIDs(ctx context.Context, tx pgcore.Transaction, runnerID string, now time.Time, limit int) ([]string, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	rows, err := tx.DB.Query(ctx, `SELECT l.lease_id FROM runner_lease_assignments a JOIN leases l ON l.organization_id=a.organization_id AND l.lease_id=a.lease_id WHERE a.organization_id=$1 AND a.runner_id=$2 AND l.released_at IS NULL AND l.expires_at>$3 ORDER BY l.lease_id LIMIT $4`, tx.Organization, runnerID, now, limit+1)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	ids := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		ids = append(ids, id)
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return nil, err
	}
	if len(ids) > limit {
		return nil, runnerstore.ErrLimitExceeded
	}
	return ids, nil
}

func RunnerUnreleasedLeaseProjects(ctx context.Context, tx pgcore.Transaction, readOnly bool, locked *runnerstore.Identity, runnerID, afterLeaseID string, limit int) (runnerstore.LeaseProjectPage, error) {
	if err := checkPage(limit); err != nil {
		return runnerstore.LeaseProjectPage{}, err
	}
	if strings.TrimSpace(runnerID) == "" {
		return runnerstore.LeaseProjectPage{}, runnerstore.ErrInvalidRecord
	}
	identity, err := RunnerIdentityRow(ctx, tx, readOnly, locked, `runner_id=$2`, runnerID)
	if err != nil {
		return runnerstore.LeaseProjectPage{}, err
	}
	rows, err := tx.DB.Query(ctx, `WITH examined AS MATERIALIZED (
 SELECT lease_id,issue_id FROM leases
 WHERE organization_id=$1 AND machine_id=$2 AND released_at IS NULL AND lease_id>$4
 ORDER BY lease_id LIMIT $5
)
SELECT e.lease_id,a.runner_id,i.project_id FROM examined e
LEFT JOIN runner_lease_assignments a ON a.organization_id=$1 AND a.lease_id=e.lease_id AND a.runner_id=$3
LEFT JOIN issues i ON i.organization_id=$1 AND i.id=e.issue_id AND a.lease_id IS NOT NULL
ORDER BY e.lease_id`, tx.Organization, identity.MachineID, runnerID, afterLeaseID, limit)
	if err != nil {
		return runnerstore.LeaseProjectPage{}, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	page := runnerstore.LeaseProjectPage{AfterLeaseID: afterLeaseID}
	projects := map[tracker.ProjectID]bool{}
	for rows.Next() {
		var assigned, project *string
		if err := rows.Scan(&page.AfterLeaseID, &assigned, &project); err != nil {
			return runnerstore.LeaseProjectPage{}, pgcore.MapError(ctx, err)
		}
		page.Examined++
		if assigned == nil {
			continue
		}
		if project == nil || *project == "" {
			return runnerstore.LeaseProjectPage{}, corestore.ErrInvalidRelationship
		}
		id := tracker.ProjectID(*project)
		if !projects[id] {
			projects[id] = true
			page.Projects = append(page.Projects, id)
		}
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return runnerstore.LeaseProjectPage{}, err
	}
	page.Exhausted = page.Examined < limit
	return page, nil
}

func RunnerHasActiveLease(ctx context.Context, tx pgcore.Transaction, runnerID string, now time.Time) (bool, error) {
	if runnerID == "" || now.IsZero() {
		return false, runnerstore.ErrInvalidRecord
	}
	var active bool
	err := tx.DB.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM runner_lease_assignments a
		JOIN leases l ON l.organization_id=a.organization_id AND l.lease_id=a.lease_id
		WHERE a.organization_id=$1 AND a.runner_id=$2
		AND l.released_at IS NULL AND l.expires_at>$3
	)`, tx.Organization, runnerID, now).Scan(&active)
	return active, pgcore.MapError(ctx, err)
}

func RunnerProjectUsage(ctx context.Context, tx pgcore.Transaction, runnerID string, project tracker.ProjectID, now time.Time) (int64, int64, error) {
	if runnerID == "" || project == "" || now.IsZero() {
		return 0, 0, runnerstore.ErrInvalidRecord
	}
	var runnerUsed, projectUsed int64
	err := tx.DB.QueryRow(ctx, `SELECT
    (SELECT count(*) FROM runner_lease_assignments a
     JOIN leases l ON l.organization_id=a.organization_id AND l.lease_id=a.lease_id
     WHERE a.organization_id=$1 AND a.runner_id=$2 AND l.released_at IS NULL AND l.expires_at>$4),
    (SELECT count(*) FROM runner_lease_assignments a
     JOIN leases l ON l.organization_id=a.organization_id AND l.lease_id=a.lease_id
     JOIN issues i ON i.organization_id=l.organization_id AND i.id=l.issue_id
     WHERE a.organization_id=$1 AND a.runner_id=$2 AND i.project_id=$3 AND l.released_at IS NULL AND l.expires_at>$4)`, tx.Organization, runnerID, project, now).Scan(&runnerUsed, &projectUsed)
	return runnerUsed, projectUsed, pgcore.MapError(ctx, err)
}

func RunnerBindingAvailable(ctx context.Context, tx pgcore.Transaction, runnerID string, machineID tracker.MachineID, shared bool) error {
	var collision bool
	query := `SELECT EXISTS(SELECT 1 FROM runner_identities WHERE organization_id=$1 AND runner_id=$2) OR EXISTS(SELECT 1 FROM runner_identities WHERE organization_id=$1 AND machine_id=$3)`
	if shared {
		query = `SELECT EXISTS(SELECT 1 FROM runner_identities WHERE organization_id=$1 AND runner_id=$2) OR NOT EXISTS(SELECT 1 FROM machines WHERE organization_id=$1 AND id=$3)`
	}
	if err := tx.DB.QueryRow(ctx, query, tx.Organization, runnerID, machineID).Scan(&collision); err != nil {
		return pgcore.MapError(ctx, err)
	}
	if collision {
		return runnerstore.ErrIdentityCollision
	}
	return nil
}

func RunnerIdentityByMachine(ctx context.Context, tx pgcore.Transaction, readOnly bool, locked *runnerstore.Identity, machine tracker.MachineID, limit int) ([]runnerstore.Identity, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	rows, err := tx.DB.Query(ctx, `SELECT runner_id FROM runner_identities WHERE organization_id=$1 AND machine_id=$2 ORDER BY runner_id LIMIT $3`, tx.Organization, machine, limit+1)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	ids := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		ids = append(ids, id)
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return nil, err
	}
	if len(ids) > limit {
		return nil, runnerstore.ErrLimitExceeded
	}
	result := make([]runnerstore.Identity, 0, len(ids))
	for _, id := range ids {
		row, err := RunnerIdentity(ctx, tx, readOnly, locked, id)
		if err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, nil
}

func RunnerIdentities(ctx context.Context, tx pgcore.Transaction, readOnly bool, locked *runnerstore.Identity, limit int) ([]runnerstore.Identity, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	rows, err := tx.DB.Query(ctx, `SELECT runner_id FROM runner_identities WHERE organization_id=$1 ORDER BY runner_id LIMIT $2`, tx.Organization, limit+1)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	ids := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		ids = append(ids, id)
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return nil, err
	}
	if len(ids) > limit {
		return nil, runnerstore.ErrLimitExceeded
	}
	result := make([]runnerstore.Identity, 0, len(ids))
	for _, id := range ids {
		row, err := RunnerIdentity(ctx, tx, readOnly, locked, id)
		if err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, nil
}

func RunnerUpdateProjectionPage(ctx context.Context, tx pgcore.Transaction, cursor runnerstore.UpdateProjectionCursor, limit int) ([]runnerstore.UpdateProjection, error) {
	if limit < 1 || limit > 1000 {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := tx.DB.Query(ctx, `SELECT r.runner_id,r.display_name,m.version,r.last_heartbeat_at
FROM runner_identities r
JOIN machines m ON m.organization_id=r.organization_id AND m.id=r.machine_id
JOIN api_tokens t ON t.organization_id=r.organization_id AND t.id=r.token_id
WHERE r.organization_id=$1 AND t.revoked_at IS NULL
  AND (r.display_name,r.runner_id)>($2,$3)
ORDER BY r.display_name,r.runner_id LIMIT $4`, tx.Organization, cursor.DisplayName, cursor.RunnerID, limit)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	result := make([]runnerstore.UpdateProjection, 0, limit)
	for rows.Next() {
		var row runnerstore.UpdateProjection
		if err := rows.Scan(&row.RunnerID, &row.DisplayName, &row.Version, &row.LastHeartbeat); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	rows.Close()
	return result, pgcore.MapError(ctx, rows.Err())
}

func RunnerRepositoryList(ctx context.Context, tx pgcore.Transaction, runnerID string) (runnerstore.RepositoryList, error) {
	var row runnerstore.RepositoryList
	var listedAt pgtype.Timestamptz
	err := tx.DB.QueryRow(ctx, `SELECT organization_id,runner_id,request_id,pending,reason,listed_at FROM runner_repository_lists WHERE organization_id=$1 AND runner_id=$2`, tx.Organization, runnerID).Scan(&row.OrganizationID, &row.RunnerID, &row.RequestID, &row.Pending, &row.Reason, &listedAt)
	if err != nil {
		return runnerstore.RepositoryList{}, pgcore.MapError(ctx, err)
	}
	if listedAt.Valid {
		row.ListedAt = &listedAt.Time
	}
	return row, nil
}

func RunnerRepositories(ctx context.Context, tx pgcore.Transaction, runnerID string, limit int) ([]runnerstore.Repository, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	rows, err := tx.DB.Query(ctx, `SELECT organization_id,runner_id,owner,name,private,pushed_at,listed_at FROM runner_repositories WHERE organization_id=$1 AND runner_id=$2 ORDER BY pushed_at DESC NULLS LAST,owner,name LIMIT $3`, tx.Organization, runnerID, limit)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	result := make([]runnerstore.Repository, 0)
	for rows.Next() {
		var row runnerstore.Repository
		var pushedAt pgtype.Timestamptz
		if err := rows.Scan(&row.OrganizationID, &row.RunnerID, &row.Owner, &row.Name, &row.Private, &pushedAt, &row.ListedAt); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		if pushedAt.Valid {
			row.PushedAt = &pushedAt.Time
		}
		result = append(result, row)
	}
	return result, pgcore.MapError(ctx, rows.Err())
}

func CreateRunnerEnrollment(ctx context.Context, tx pgcore.Transaction, row runnerstore.Enrollment) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	if row.Scope == "organization" && len(row.ProjectIDs) != 0 {
		return runnerstore.ErrInvalidRecord
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO runner_enrollments (organization_id,id,runner_id,machine_id,token_hash,scope,shared_machine,operations,created_at,expires_at,created_by) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, row.OrganizationID, row.ID, row.RunnerID, row.MachineID, row.TokenHash, row.Scope, row.SharedMachine, row.Operations, row.CreatedAt, row.ExpiresAt, row.CreatedBy)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	for _, project := range row.ProjectIDs {
		if _, err := tx.DB.Exec(ctx, `INSERT INTO runner_enrollment_projects (organization_id,enrollment_id,project_id) VALUES ($1,$2,$3)`, row.OrganizationID, row.ID, project); err != nil {
			return pgcore.MapError(ctx, err)
		}
	}
	return nil
}

func RevokeRunnerEnrollment(ctx context.Context, tx pgcore.Transaction, id string, at time.Time) error {
	result, err := tx.DB.Exec(ctx, `UPDATE runner_enrollments SET revoked_at=$3 WHERE organization_id=$1 AND id=$2 AND redeemed_at IS NULL AND revoked_at IS NULL`, tx.Organization, id, at)
	return updateOwned(ctx, result, err)
}

func RedeemRunnerEnrollment(ctx context.Context, tx pgcore.Transaction, id, runnerID string, machineID tracker.MachineID, at time.Time) error {
	result, err := tx.DB.Exec(ctx, `UPDATE runner_enrollments SET redeemed_at=$4,runner_id=$3,machine_id=$5 WHERE organization_id=$1 AND id=$2 AND redeemed_at IS NULL AND revoked_at IS NULL AND expires_at>$4`, tx.Organization, id, runnerID, at, machineID)
	return updateOwned(ctx, result, err)
}

func CreateRunnerIdentity(ctx context.Context, tx pgcore.Transaction, row runnerstore.Identity) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	row = row.Normalized()
	_, err := tx.DB.Exec(ctx, `INSERT INTO runner_identities (organization_id,runner_id,machine_id,token_id,enrollment_id,scope,state,revision,tags,machine_use,isolation_tier,host_services,availability_timezone,availability_hard_deadline,operations,display_name,capacity_limit,reported_capacity,os,architecture,antigravity_home,created_at,expires_at,last_heartbeat_at,removed_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25)`, row.OrganizationID, row.RunnerID, row.MachineID, row.TokenID, row.EnrollmentID, row.Scope, row.State, row.Revision, row.Tags, row.MachineUse, row.IsolationTier, row.HostServices, row.Availability.Timezone, row.Availability.HardDeadline, row.Operations, row.DisplayName, row.CapacityLimit, row.ReportedCapacity, row.OS, row.Architecture, row.AntigravityHome, row.CreatedAt, row.ExpiresAt, row.LastHeartbeatAt, row.RemovedAt)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	return replaceRunnerRoutingRows(ctx, tx, row)
}

func UpdateRunnerCapacityConfig(ctx context.Context, tx pgcore.Transaction, runnerID string, config runnerauth.CapacityConfig) error {
	if err := config.Validate(); err != nil {
		return runnerstore.ErrInvalidRecord
	}
	result, err := tx.DB.Exec(ctx, `UPDATE runner_identities SET capacity_config_revision=$3,capacity_config_local_limit=$4,capacity_config_client_limit=$5,capacity_config_runtime_limit=$6,capacity_config_manageable=$7,capacity_config_constraint=$8,capacity_config_observed_at=$9 WHERE organization_id=$1 AND runner_id=$2 AND removed_at IS NULL`, tx.Organization, runnerID, config.Revision, config.LocalLimit, config.ClientLimit, config.RuntimeLimit, config.Manageable, config.Constraint, config.ObservedAt)
	return updateOwned(ctx, result, err)
}

func AssignRunnerLease(ctx context.Context, tx pgcore.Transaction, readOnly bool, locked *runnerstore.Identity, row runnerstore.LeaseAssignment) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	if _, err := RunnerIdentityRow(ctx, tx, readOnly, locked, `runner_id=$2`, row.RunnerID); err != nil {
		return err
	}
	var machineID string
	var boundRunner *string
	err := tx.DB.QueryRow(ctx, `SELECT l.machine_id,l.runner_id FROM leases l WHERE l.organization_id=$1 AND l.lease_id=$2 AND l.released_at IS NULL FOR UPDATE`, row.OrganizationID, row.LeaseID).Scan(&machineID, &boundRunner)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	var compatible bool
	err = tx.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runner_identities WHERE organization_id=$1 AND runner_id=$2 AND machine_id=$3 AND removed_at IS NULL)`, row.OrganizationID, row.RunnerID, machineID).Scan(&compatible)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if !compatible {
		return corestore.ErrNotFound
	}
	var result pgconn.CommandTag
	if boundRunner != nil {
		if *boundRunner != row.RunnerID {
			return corestore.ErrUniqueViolation
		}
		result, err = tx.DB.Exec(ctx, `INSERT INTO runner_lease_assignments (organization_id,lease_id,runner_id,assigned_at) VALUES ($1,$2,$3,$4)`, row.OrganizationID, row.LeaseID, row.RunnerID, row.AssignedAt)
	} else {
		result, err = tx.DB.Exec(ctx, `WITH bound AS (
 UPDATE leases l SET runner_id=$3,project_id=i.project_id FROM issues i
 WHERE l.organization_id=$1 AND l.lease_id=$2 AND l.runner_id IS NULL
 AND i.organization_id=l.organization_id AND i.id=l.issue_id
 RETURNING l.organization_id,l.lease_id
)
INSERT INTO runner_lease_assignments(organization_id,lease_id,runner_id,assigned_at)
SELECT organization_id,lease_id,$3,$4 FROM bound`, row.OrganizationID, row.LeaseID, row.RunnerID, row.AssignedAt)
	}
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if result.RowsAffected() != 1 {
		return corestore.ErrNotFound
	}
	return nil
}

func UpdateRunnerIdentity(ctx context.Context, tx pgcore.Transaction, row runnerstore.Identity) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	result, err := tx.DB.Exec(ctx, `UPDATE runner_identities SET capacity_limit=$3,reported_capacity=$4,os=$5,architecture=$6,antigravity_home=$7,last_heartbeat_at=$8,expires_at=$9 WHERE organization_id=$1 AND runner_id=$2 AND removed_at IS NULL`, row.OrganizationID, row.RunnerID, row.CapacityLimit, row.ReportedCapacity, row.OS, row.Architecture, row.AntigravityHome, row.LastHeartbeatAt, row.ExpiresAt)
	return updateOwned(ctx, result, err)
}

func UpdateRunnerRouting(ctx context.Context, tx pgcore.Transaction, expectedRevision int64, row runnerstore.Identity) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	if len(row.ProjectRanks) > runnerstore.MaxRunnerProjectRanks {
		return runnerstore.ErrInvalidRecord
	}
	row = row.Normalized()
	if expectedRevision < 1 || row.Revision != expectedRevision {
		return corestore.ErrRevisionConflict
	}
	var application runnerauth.CapacityRequest
	if row.CapacityRequest != nil {
		application = *row.CapacityRequest
		if err := application.Validate(); err != nil {
			return runnerstore.ErrInvalidRecord
		}
	}
	result, err := tx.DB.Exec(ctx, `UPDATE runner_identities SET state=$4,revision=revision+1,tags=$5,machine_use=$6,isolation_tier=$7,host_services=$8,availability_timezone=$9,availability_hard_deadline=$10,scope=$11,display_name=$12,capacity_limit=$13,capacity_request_revision=$14,capacity_request_limit=$15,capacity_request_backend=$16 WHERE organization_id=$1 AND runner_id=$2 AND revision=$3 AND removed_at IS NULL`, row.OrganizationID, row.RunnerID, expectedRevision, row.State, row.Tags, row.MachineUse, row.IsolationTier, row.HostServices, row.Availability.Timezone, row.Availability.HardDeadline, row.Scope, row.DisplayName, row.CapacityLimit, application.ExpectedConfigRevision, application.Capacity, application.Backend)
	if err := updateOwned(ctx, result, err); err != nil {
		if errors.Is(err, corestore.ErrNotFound) {
			return corestore.ErrRevisionConflict
		}
		return err
	}
	if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_availability_windows WHERE organization_id=$1 AND runner_id=$2`, row.OrganizationID, row.RunnerID); err != nil {
		return pgcore.MapError(ctx, err)
	}
	if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_availability_window_slots WHERE organization_id=$1 AND runner_id=$2`, row.OrganizationID, row.RunnerID); err != nil {
		return pgcore.MapError(ctx, err)
	}
	if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_project_capacity_limits WHERE organization_id=$1 AND runner_id=$2`, row.OrganizationID, row.RunnerID); err != nil {
		return pgcore.MapError(ctx, err)
	}
	if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_project_ranks WHERE organization_id=$1 AND runner_id=$2`, row.OrganizationID, row.RunnerID); err != nil {
		return pgcore.MapError(ctx, err)
	}
	return replaceRunnerRoutingRows(ctx, tx, row)
}

func replaceRunnerRoutingRows(ctx context.Context, tx pgcore.Transaction, row runnerstore.Identity) error {
	for position, window := range row.Availability.Windows {
		if _, err := tx.DB.Exec(ctx, `INSERT INTO runner_availability_windows (organization_id,runner_id,position,window_spec) VALUES ($1,$2,$3,$4)`, row.OrganizationID, row.RunnerID, position, window); err != nil {
			return pgcore.MapError(ctx, err)
		}
	}
	for key, capacity := range row.Availability.WindowSlots {
		if _, err := tx.DB.Exec(ctx, `INSERT INTO runner_availability_window_slots (organization_id,runner_id,slot_key,capacity) VALUES ($1,$2,$3,$4)`, row.OrganizationID, row.RunnerID, key, capacity); err != nil {
			return pgcore.MapError(ctx, err)
		}
	}
	for project, capacity := range row.ProjectCapacityLimits {
		if _, err := tx.DB.Exec(ctx, `INSERT INTO runner_project_capacity_limits (organization_id,runner_id,project_id,capacity_limit) VALUES ($1,$2,$3,$4)`, row.OrganizationID, row.RunnerID, project, capacity); err != nil {
			return pgcore.MapError(ctx, err)
		}
	}
	for project, rank := range row.ProjectRanks {
		if _, err := tx.DB.Exec(ctx, `INSERT INTO runner_project_ranks (organization_id,runner_id,project_id,rank) VALUES ($1,$2,$3,$4)`, row.OrganizationID, row.RunnerID, project, rank); err != nil {
			return pgcore.MapError(ctx, err)
		}
	}
	return nil
}

func RemoveRunnerIdentity(ctx context.Context, tx pgcore.Transaction, id string, at time.Time) error {
	count, err := tx.Queries.RemoveRunnerIdentity(ctx, pgquery.RemoveRunnerIdentityParams{OrganizationID: tx.Organization, RunnerID: id, RemovedAt: &at})
	return pgcore.Affected(ctx, count, err)
}

func RecordRunnerIdentityEvent(ctx context.Context, tx pgcore.Transaction, row runnerstore.Event) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO runner_identity_events (organization_id,runner_id,actor_id,kind,occurred_at) VALUES ($1,$2,$3,$4,$5)`, row.OrganizationID, row.RunnerID, row.ActorID, row.Kind, row.OccurredAt)
	return pgcore.MapError(ctx, err)
}

func RequestRunnerRepositories(ctx context.Context, tx pgcore.Transaction, runnerID, requestID string) error {
	result, err := tx.DB.Exec(ctx, `INSERT INTO runner_repository_lists (organization_id,runner_id,request_id,pending) SELECT $1,$2,$3,true WHERE EXISTS (SELECT 1 FROM runner_identities WHERE organization_id=$1 AND runner_id=$2 AND removed_at IS NULL) ON CONFLICT (organization_id,runner_id) DO UPDATE SET request_id=EXCLUDED.request_id,pending=true,reason='',listed_at=NULL`, tx.Organization, runnerID, requestID)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	return updateOwned(ctx, result, nil)
}

func ReplaceRunnerRepositories(ctx context.Context, tx pgcore.Transaction, list runnerstore.RepositoryList, repositories []runnerstore.Repository) error {
	if err := tx.CheckOrganization(list.OrganizationID); err != nil {
		return err
	}
	result, err := tx.DB.Exec(ctx, `UPDATE runner_repository_lists SET pending=false,reason=$4,listed_at=$5 WHERE organization_id=$1 AND runner_id=$2 AND request_id=$3 AND EXISTS (SELECT 1 FROM runner_identities WHERE organization_id=$1 AND runner_id=$2 AND removed_at IS NULL)`, list.OrganizationID, list.RunnerID, list.RequestID, list.Reason, list.ListedAt)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	count := result.RowsAffected()
	if count != 1 {
		return corestore.ErrRevisionConflict
	}
	if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_repositories WHERE organization_id=$1 AND runner_id=$2`, list.OrganizationID, list.RunnerID); err != nil {
		return pgcore.MapError(ctx, err)
	}
	for _, repository := range repositories {
		if repository.OrganizationID != list.OrganizationID || repository.RunnerID != list.RunnerID {
			return corestore.ErrTenantMismatch
		}
		if _, err := tx.DB.Exec(ctx, `INSERT INTO runner_repositories (organization_id,runner_id,owner,name,private,pushed_at,listed_at) VALUES ($1,$2,$3,$4,$5,$6,$7)`, repository.OrganizationID, repository.RunnerID, repository.Owner, repository.Name, repository.Private, repository.PushedAt, repository.ListedAt); err != nil {
			return pgcore.MapError(ctx, err)
		}
	}
	return nil
}

func RunnerBackendIsolation(ctx context.Context, tx pgcore.Transaction, runnerID string) (isolation.Report, error) {
	rows, err := tx.DB.Query(ctx, `SELECT backend,tiers FROM runner_backend_isolations WHERE organization_id=$1 AND runner_id=$2 ORDER BY backend`, tx.Organization, runnerID)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	report := isolation.Report{}
	for rows.Next() {
		var backend string
		var tiers []string
		if err := rows.Scan(&backend, &tiers); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		report[backend] = append([]string(nil), tiers...)
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return nil, err
	}
	return report, nil
}

func ReplaceRunnerBackendIsolation(ctx context.Context, tx pgcore.Transaction, readOnly bool, locked *runnerstore.Identity, runnerID string, report isolation.Report) error {
	if err := tx.CheckOrganization(tx.Organization); err != nil {
		return err
	}
	if err := report.Validate(); err != nil {
		return runnerstore.ErrInvalidRecord
	}
	if _, err := RunnerIdentity(ctx, tx, readOnly, locked, runnerID); err != nil {
		return err
	}
	backends := make([]string, 0, len(report))
	for backend := range report {
		backends = append(backends, backend)
	}
	sort.Strings(backends)
	reportRows := ReportRows{Columns: "backend,tiers", Types: "text,text[]"}
	for _, backend := range backends {
		reportRows.Rows = append(reportRows.Rows, []any{backend, report[backend]})
	}
	incoming, args, err := reportRows.Input([]any{tx.Organization, runnerID})
	if err != nil {
		return err
	}
	_, err = tx.DB.Exec(ctx, `WITH incoming(backend,tiers) AS (`+incoming+`), removed AS (
 DELETE FROM runner_backend_isolations WHERE organization_id=$1 AND runner_id=$2 AND backend NOT IN (SELECT backend FROM incoming)
) INSERT INTO runner_backend_isolations(organization_id,runner_id,backend,tiers)
 SELECT $1,$2,backend,tiers FROM incoming
 ON CONFLICT(organization_id,runner_id,backend) DO UPDATE SET tiers=EXCLUDED.tiers
 WHERE runner_backend_isolations.tiers IS DISTINCT FROM EXCLUDED.tiers`, args...)
	return pgcore.MapError(ctx, err)
}

func RunnerSpriteMembershipByEnrollment(ctx context.Context, tx pgcore.Transaction, readOnly bool, enrollmentID string) (runnerstore.SpriteMembership, error) {
	var row runnerstore.SpriteMembership
	var tokenProject, allocationProject string
	query := `SELECT organization_id,name,provider_organization,token_project_id,enrollment_id,state,bootstrap_log,idle_since,created_at,allocation_project_id,allocation_revision,signing_key_github_host,signing_key_github_account,signing_key_github_id,signing_key_fingerprint,signing_key_state,signing_key_cleanup_error,signing_key_updated_at FROM runner_sprite_memberships WHERE organization_id=$1 AND enrollment_id=$2`
	if !readOnly {
		query += ` FOR UPDATE`
	}
	err := tx.DB.QueryRow(ctx, query, tx.Organization, enrollmentID).Scan(&row.OrganizationID, &row.Name, &row.ProviderOrganization, &tokenProject, &row.EnrollmentID, &row.State, &row.BootstrapLog, &row.IdleSince, &row.CreatedAt, &allocationProject, &row.AllocationRevision, &row.SigningKeyGitHubHost, &row.SigningKeyGitHubAccount, &row.SigningKeyGitHubID, &row.SigningKeyFingerprint, &row.SigningKeyState, &row.SigningKeyCleanupError, &row.SigningKeyUpdatedAt)
	if err != nil {
		return runnerstore.SpriteMembership{}, pgcore.MapError(ctx, err)
	}
	row.TokenProjectID = tracker.ProjectID(tokenProject)
	row.AllocationProjectID = tracker.ProjectID(allocationProject)
	return row, nil
}

func CreateRunnerSpriteMembership(ctx context.Context, tx pgcore.Transaction, row runnerstore.SpriteMembership) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	if err := row.Validate(); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO runner_sprite_memberships (organization_id,name,provider_organization,token_project_id,enrollment_id,state,bootstrap_log,idle_since,created_at,allocation_project_id,allocation_revision,signing_key_github_host,signing_key_github_account,signing_key_github_id,signing_key_fingerprint,signing_key_state,signing_key_cleanup_error,signing_key_updated_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)`, row.OrganizationID, row.Name, row.ProviderOrganization, row.TokenProjectID, row.EnrollmentID, row.State, row.BootstrapLog, row.IdleSince, row.CreatedAt, row.AllocationProjectID, row.AllocationRevision, row.SigningKeyGitHubHost, row.SigningKeyGitHubAccount, row.SigningKeyGitHubID, row.SigningKeyFingerprint, row.SigningKeyState, row.SigningKeyCleanupError, row.SigningKeyUpdatedAt)
	return pgcore.MapError(ctx, err)
}

func UpdateRunnerSpriteMembership(ctx context.Context, tx pgcore.Transaction, row runnerstore.SpriteMembership) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	if err := row.Validate(); err != nil {
		return err
	}
	result, err := tx.DB.Exec(ctx, `UPDATE runner_sprite_memberships SET provider_organization=$3,token_project_id=$4,enrollment_id=$5,state=$6,bootstrap_log=$7,idle_since=$8,created_at=$9,allocation_project_id=$10,allocation_revision=$11,signing_key_github_host=$12,signing_key_github_account=$13,signing_key_github_id=$14,signing_key_fingerprint=$15,signing_key_state=$16,signing_key_cleanup_error=$17,signing_key_updated_at=$18 WHERE organization_id=$1 AND name=$2`, row.OrganizationID, row.Name, row.ProviderOrganization, row.TokenProjectID, row.EnrollmentID, row.State, row.BootstrapLog, row.IdleSince, row.CreatedAt, row.AllocationProjectID, row.AllocationRevision, row.SigningKeyGitHubHost, row.SigningKeyGitHubAccount, row.SigningKeyGitHubID, row.SigningKeyFingerprint, row.SigningKeyState, row.SigningKeyCleanupError, row.SigningKeyUpdatedAt)
	return updateOwned(ctx, result, err)
}

func RunnerHasUnreleasedLease(ctx context.Context, tx pgcore.Transaction, runnerID string) (bool, error) {
	return runnerUnreleasedMembership(ctx, tx, runnerID, "")
}

func RunnerHasUnreleasedProjectLease(ctx context.Context, tx pgcore.Transaction, runnerID string, project tracker.ProjectID) (bool, error) {
	if project == "" {
		return false, runnerstore.ErrInvalidRecord
	}
	return runnerUnreleasedMembership(ctx, tx, runnerID, project)
}

func runnerUnreleasedMembership(ctx context.Context, tx pgcore.Transaction, runnerID string, project tracker.ProjectID) (bool, error) {
	if strings.TrimSpace(runnerID) == "" {
		return false, runnerstore.ErrInvalidRecord
	}
	var machine string
	if err := tx.DB.QueryRow(ctx, `SELECT machine_id FROM runner_identities WHERE organization_id=$1 AND runner_id=$2`, tx.Organization, runnerID).Scan(&machine); err != nil {
		return false, pgcore.MapError(ctx, err)
	}
	var present bool
	if project == "" {
		err := tx.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM leases WHERE organization_id=$1 AND runner_id=$2 AND machine_id=$3 AND released_at IS NULL AND runner_id IS NOT NULL)`, tx.Organization, runnerID, machine).Scan(&present)
		return present, pgcore.MapError(ctx, err)
	}
	err := tx.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM leases WHERE organization_id=$1 AND runner_id=$2 AND machine_id=$3 AND project_id=$4 AND released_at IS NULL AND runner_id IS NOT NULL)`, tx.Organization, runnerID, machine, project).Scan(&present)
	return present, pgcore.MapError(ctx, err)
}
