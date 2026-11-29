package boardrecords

import (
	"context"
	"slices"
	"strconv"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/boardviewsql"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/searchstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func ReplaceSummary(ctx context.Context, tx pgcore.Transaction, previous, current *viewstore.BoardRecord) error {
	for _, change := range []struct {
		record *viewstore.BoardRecord
		delta  int64
	}{{previous, -1}, {current, 1}} {
		b := change.record
		if b == nil || b.PageIssue == nil {
			continue
		}
		audience := []string{""}
		if b.ActorPrincipalID != "" {
			audience = append(audience, b.ActorPrincipalID)
		}
		states := []string{"", b.Position.State, ""}
		kinds := []string{"total", "lane"}
		if b.Terminal {
			kinds = append(kinds, "closed")
		} else {
			kinds = append(kinds, "open")
		}
		workspace := []bool{false}
		if !slices.Contains(b.Labels, "detent:workspace") {
			workspace = append(workspace, true)
		}
		running := int64(0)
		if b.Running {
			running = change.delta
		}
		archive := []string{"all", strconv.FormatBool(b.Archived)}
		args := []any{tx.Organization, b.ProjectID, audience, archive, workspace, states, kinds, change.delta, running, b.ProjectedAt}
		statement := `INSERT INTO native_board_page_summaries(organization_id,project_id,audience,archive_scope,exclude_workspace,kind,state,total,running,projected_at)
SELECT $1,$2,audience,archive_scope,exclude_workspace,kind,state,$8,$9,$10 FROM unnest($3::text[]) audience CROSS JOIN unnest($4::text[]) archive_scope CROSS JOIN unnest($5::boolean[]) exclude_workspace CROSS JOIN unnest($6::text[],$7::text[]) scopes(state,kind)
ON CONFLICT(organization_id,project_id,audience,archive_scope,exclude_workspace,kind,state) DO UPDATE SET total=native_board_page_summaries.total+excluded.total,running=native_board_page_summaries.running+excluded.running,projected_at=greatest(native_board_page_summaries.projected_at,excluded.projected_at)`
		if change.delta < 0 {
			legacyShipped, legacyCancelled := 0, 0
			switch b.Position.State {
			case "Done":
				legacyShipped = b.LegacyWindowMask
			case "Cancelled":
				legacyCancelled = b.LegacyWindowMask
			}
			statement = `UPDATE native_board_page_summaries SET total=total+$8,running=running+$9,projected_at=greatest(projected_at,$10),
 shipped_1h=shipped_1h-($11::int&1),shipped_24h=shipped_24h-(($11::int>>1)&1),shipped_7d=shipped_7d-(($11::int>>2)&1),
 cancelled_1h=cancelled_1h-($12::int&1),cancelled_24h=cancelled_24h-(($12::int>>1)&1),cancelled_7d=cancelled_7d-(($12::int>>2)&1)
 WHERE organization_id=$1 AND project_id=$2 AND audience=ANY($3::text[]) AND archive_scope=ANY($4::text[]) AND exclude_workspace=ANY($5::boolean[]) AND (state,kind) IN (SELECT * FROM unnest($6::text[],$7::text[]))`
			args = append(args, legacyShipped, legacyCancelled)
		}
		_, err := tx.DB.Exec(ctx, statement, args...)
		if err != nil {
			return pgcore.MapError(ctx, err)
		}
		if change.delta < 0 {
			_, err = tx.DB.Exec(ctx, `DELETE FROM native_board_page_summaries WHERE organization_id=$1 AND project_id=$2 AND audience=ANY($3::text[]) AND archive_scope=ANY($4::text[]) AND exclude_workspace=ANY($5::boolean[]) AND (state,kind) IN (SELECT * FROM unnest($6::text[],$7::text[])) AND total=0`, args[:7]...)
			if err != nil {
				return pgcore.MapError(ctx, err)
			}
		}
	}
	return nil
}

func boardSummaryQuery(organization tracker.OrganizationID, leaseClock func() time.Time, selection viewstore.BoardSelection, includeMetadata bool) (string, []any, error) {
	if !selection.SupportsSummary() {
		return "", nil, corestore.ErrInvalidPage
	}
	archive := "all"
	if selection.Archived != nil {
		archive = strconv.FormatBool(*selection.Archived)
	}
	audience := ""
	if selection.Reporter {
		audience = selection.ReporterPrincipalID
		if audience == "" {
			return "", nil, corestore.ErrNotFound
		}
	}
	query := `WITH metadata AS MATERIALIZED (` + boardModelMetadataSQL + `),
 ` + boardviewsql.LiveItems("$1", "$2::text") + `,
 ` + boardviewsql.DirtyItems("SELECT $2::text AS id WHERE NOT (SELECT pending FROM metadata)") + `,
 ` + boardviewsql.ScopedCounts("SELECT $2::text WHERE NOT (SELECT pending FROM metadata)", "$3", "$4", "$5") + `,
counts AS MATERIALIZED (
 SELECT c.kind,c.state,c.total,` + boardviewsql.RunningCount("c.project_id", "c.kind", "c.state") + ` AS running,c.projected_at
 FROM scoped_counts c ORDER BY c.kind,c.state LIMIT 204
), completion AS MATERIALIZED (
 SELECT c.kind,c.state,c.projected_at
 FROM native_board_page_summaries c
 WHERE c.organization_id=$1 AND c.project_id=$2 AND c.audience=$3 AND c.archive_scope='all' AND c.exclude_workspace=$5 AND c.kind IN ('total','lane') AND NOT (SELECT pending FROM metadata)
 ORDER BY c.kind,c.state LIMIT 204
),
windows AS MATERIALIZED (` + boardviewsql.CompletionCountsSQL("(SELECT $2::text FROM metadata WHERE NOT pending)", "$3", "$5", "$6") + `), summary(kind,state,total,running,shipped_1h,shipped_24h,shipped_7d,cancelled_1h,cancelled_24h,cancelled_7d,projected_at,sequence) AS (
 SELECT coalesce(c.kind,a.kind,'total'),coalesce(c.state,a.state,''),coalesce(c.total,0),coalesce(c.running,0),
 coalesce(w.shipped_1h,0),
 coalesce(w.shipped_24h,0),
 coalesce(w.shipped_7d,0),
 coalesce(w.cancelled_1h,0),
 coalesce(w.cancelled_24h,0),
 coalesce(w.cancelled_7d,0),
 greatest(c.projected_at,a.projected_at),(SELECT sequence FROM metadata)
 FROM counts c FULL JOIN completion a ON c.kind=a.kind AND c.state=a.state
 LEFT JOIN windows w ON w.kind=CASE WHEN c.kind='closed' THEN 'total' ELSE coalesce(c.kind,a.kind) END AND w.state=coalesce(c.state,a.state)
 AND w.archive_scope=CASE WHEN c.kind='closed' THEN $4 ELSE 'all' END
 ORDER BY 1,2 LIMIT 204)
`
	if includeMetadata {
		query += `SELECT m.sequence,m.pending,m.oldest,coalesce(c.kind,''),coalesce(c.state,''),coalesce(c.total,0),coalesce(c.running,0),
 coalesce(c.shipped_1h,0),coalesce(c.shipped_24h,0),coalesce(c.shipped_7d,0),coalesce(c.cancelled_1h,0),coalesce(c.cancelled_24h,0),coalesce(c.cancelled_7d,0),
 coalesce(c.projected_at,'0001-01-01'::timestamptz),coalesce(c.sequence,0) FROM metadata m LEFT JOIN summary c ON true ORDER BY c.kind,c.state`
	} else {
		query += `SELECT * FROM summary
UNION ALL SELECT '','',0,0,0,0,0,0,0,0,'0001-01-01'::timestamptz,-1 WHERE (SELECT pending FROM metadata)`
	}
	query, args := boardviewsql.WithLeaseObservationTime(query, leaseClock, organization, selection.ProjectID, audience, archive, selection.ExcludeWorkspace, selection.WindowAsOf)
	return query, args, nil
}

func SummaryModel(ctx context.Context, tx pgcore.Transaction, selection viewstore.BoardSelection) ([]viewstore.BoardSummaryRecord, error) {
	query, args, err := boardSummaryQuery(tx.Organization, tx.LeaseClock, selection, false)
	if err != nil {
		return nil, err
	}
	rows, err := tx.DB.Query(ctx, query, args...)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	result := []viewstore.BoardSummaryRecord{}
	for rows.Next() {
		var row viewstore.BoardSummaryRecord
		if err := rows.Scan(boardSummaryTargets(&row)...); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		if row.Sequence == -1 {
			return nil, searchstore.ErrIndexPending
		}
		result = append(result, row)
	}
	return result, pgcore.MapError(ctx, rows.Err())
}

func StatusModel(ctx context.Context, tx pgcore.Transaction, selection viewstore.BoardSelection) ([]viewstore.BoardStatusRecord, error) {
	if len(selection.WorkItemIDs) == 0 || len(selection.WorkItemIDs) > 2000 {
		return nil, corestore.ErrInvalidPage
	}
	ids := make([]string, len(selection.WorkItemIDs))
	for index, id := range selection.WorkItemIDs {
		ids[index] = string(id)
	}
	statement, args := boardviewsql.WithLeaseObservationTime("SELECT b.work_item_id,b.page_projected_at,coalesce(seq.sequence,0),b.card_change_principal_id,"+boardModelDisplayColumns+","+boardviewsql.CurrentCardLease+" FROM native_board_items b LEFT JOIN native_board_sequences seq ON seq.organization_id=b.organization_id AND seq.project_id=b.project_id WHERE b.organization_id=$1 AND b.project_id=$2 AND b.work_item_id=ANY($3::text[]) AND b.page_ready AND (NOT $4::boolean OR (b.actor_principal_id=$5 AND EXISTS(SELECT 1 FROM issues i WHERE i.organization_id=b.organization_id AND i.project_id=b.project_id AND i.native_id=b.work_item_id AND i.actor_principal_id=$5))) ORDER BY b.work_item_id", tx.LeaseClock, tx.Organization, selection.ProjectID, ids, selection.Reporter, selection.ReporterPrincipalID)
	rows, err := tx.DB.Query(ctx, statement, args...)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	result := []viewstore.BoardStatusRecord{}
	for rows.Next() {
		var row viewstore.BoardStatusRecord
		var display viewstore.BoardDisplay
		var principal *string
		var current bool
		targets, finish := boardviewsql.DisplayTargets(&display)
		targets = append([]any{&row.WorkItemID, &row.ProjectedAt, &row.Sequence, &principal}, targets...)
		if err := rows.Scan(append(targets, &current)...); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		finish()
		if !current {
			display.StatusLine = viewstore.ExpireLease(display.Attempt, display.Execution, display.StatusLine)
		}
		row.StatusLine, row.Attempt, row.Execution, row.Change = display.StatusLine, display.Attempt, display.Execution, display.Change
		if selection.Reporter && (principal == nil || *principal != selection.ReporterPrincipalID) {
			row.Change = nil
		}
		result = append(result, row)
	}
	return result, pgcore.MapError(ctx, rows.Err())
}

func boardSummaryTargets(row *viewstore.BoardSummaryRecord) []any {
	return []any{&row.Kind, &row.State, &row.Total, &row.Running, &row.Shipped1h, &row.Shipped24h, &row.Shipped7d, &row.Cancelled1h, &row.Cancelled24h, &row.Cancelled7d, &row.ProjectedAt, &row.Sequence}
}
