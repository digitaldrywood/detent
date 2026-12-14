package billingrecords

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
)

func BillingPopulation(ctx context.Context, tx pgcore.Transaction, metric string, now time.Time, connected time.Duration) (int64, bool, error) {
	if metric == "retained_collaboration_events" || metric == "events_total" || metric == "history_records" {
		name := metric
		if name == "events_total" {
			name = "retained_collaboration_events"
		}
		var count int64
		var initialized bool
		err := tx.DB.QueryRow(ctx, `SELECT value,initialized FROM hosted_usage_counters WHERE organization_id=$1 AND name=$2`, tx.Organization, name).Scan(&count, &initialized)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, false, nil
		}
		if err != nil {
			return 0, false, pgcore.MapError(ctx, err)
		}
		if !initialized {
			return 0, false, nil
		}
		if count < 0 {
			return 0, false, errors.New("retained event population is negative")
		}
		return count, true, nil
	}
	const limit = 10001
	statements := map[string]string{
		"active_members": `WITH candidates AS MATERIALIZED (SELECT active FROM hosted_members WHERE organization_id=$1 ORDER BY user_id LIMIT $3)
SELECT CASE WHEN count(*)=$3 THEN $3 ELSE count(*) FILTER (WHERE active) END FROM candidates WHERE $2::timestamptz IS NOT NULL`,
		"unremoved_runners":  `SELECT count(*) FROM(SELECT runner_id FROM runner_identities WHERE organization_id=$1 AND removed_at IS NULL AND $2::timestamptz IS NOT NULL ORDER BY runner_id LIMIT $3) population`,
		"members":            `SELECT count(*) FROM(SELECT user_id FROM hosted_members WHERE organization_id=$1 AND active UNION ALL SELECT email FROM hosted_member_reservations WHERE organization_id=$1 AND expires_at>$2 LIMIT $3) population`,
		"projects":           `SELECT count(*) FROM(SELECT id FROM projects WHERE organization_id=$1 AND deleted_at IS NULL AND $2::timestamptz IS NOT NULL LIMIT $3) population`,
		"repositories":       `SELECT count(*) FROM(SELECT DISTINCT s.repository FROM project_settings s JOIN projects p ON p.organization_id=s.organization_id AND p.id=s.project_id WHERE s.organization_id=$1 AND s.repository_enabled AND s.repository<>'' AND p.deleted_at IS NULL AND $2::timestamptz IS NOT NULL LIMIT $3) population`,
		"registered_runners": `SELECT count(*) FROM(SELECT r.runner_id FROM runner_identities r JOIN api_tokens t ON t.organization_id=r.organization_id AND t.id=r.token_id WHERE r.organization_id=$1 AND r.removed_at IS NULL AND t.revoked_at IS NULL AND $2::timestamptz IS NOT NULL LIMIT $3) population`,
		"connected_runners":  `SELECT count(*) FROM(SELECT r.runner_id FROM runner_identities r JOIN api_tokens t ON t.organization_id=r.organization_id AND t.id=r.token_id WHERE r.organization_id=$1 AND r.removed_at IS NULL AND t.revoked_at IS NULL AND r.last_heartbeat_at>$2 LIMIT $3) population`,
		"concurrent_work":    `SELECT count(*) FROM(SELECT lease_id FROM leases WHERE organization_id=$1 AND released_at IS NULL AND renewed_at<=$2 AND expires_at>$2 LIMIT $3) population`,
		"unarchived_issues":  `SELECT count(*) FROM(SELECT i.id FROM issues i JOIN projects p ON p.organization_id=i.organization_id AND p.id=i.project_id LEFT JOIN project_workflow_states w ON w.organization_id=i.organization_id AND w.project_id=i.project_id AND w.name=i.workflow_state_name WHERE i.organization_id=$1 AND NOT i.archived AND p.deleted_at IS NULL AND p.profile='native' AND NOT coalesce(w.terminal,false) AND $2::timestamptz IS NOT NULL LIMIT $3) population`,
	}
	statement, ok := statements[metric]
	if !ok {
		return 0, false, corestore.ErrInvalidPage
	}
	after := now
	if metric == "connected_runners" {
		if connected <= 0 {
			return 0, false, corestore.ErrInvalidPage
		}
		after = now.Add(-connected)
	}
	var count int64
	err := tx.DB.QueryRow(ctx, statement, tx.Organization, after, limit).Scan(&count)
	return count, count < limit, pgcore.MapError(ctx, err)
}

func BillingIssuePopulation(ctx context.Context, tx pgcore.Transaction) (int64, int64, bool, error) {
	const limit = 10001
	var active, archived int64
	var known bool
	err := tx.DB.QueryRow(ctx, `WITH candidates AS MATERIALIZED (
 SELECT project_id,archived FROM issues WHERE organization_id=$1 ORDER BY id LIMIT $2
)
SELECT count(*) FILTER (WHERE p.profile='native' AND NOT i.archived),
 count(*) FILTER (WHERE p.profile='native' AND i.archived), count(*)<$2
FROM candidates i JOIN projects p ON p.organization_id=$1 AND p.id=i.project_id`, tx.Organization, limit).Scan(&active, &archived, &known)
	return active, archived, known, pgcore.MapError(ctx, err)
}
