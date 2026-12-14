package searchrecords_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type captureRelDB struct {
	sql  string
	args []any
}

var errStopCapture = errors.New("captured")

func (c *captureRelDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

func (c *captureRelDB) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.sql, c.args = sql, args
	return nil, errStopCapture
}

func (c *captureRelDB) QueryRow(context.Context, string, ...any) pgx.Row { return nil }

func TestRelationshipQueriesShortCircuitClosedAtLookup(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	ctx := t.Context()
	org := tracker.OrganizationID("org_rel_plan")
	project := tracker.ProjectID("prj_rel_plan")
	now := time.Date(2026, 12, 8, 5, 0, 0, 0, time.UTC)

	if _, err := admin.ExecContext(ctx, `INSERT INTO organizations(organization_id,name,local,created_at) VALUES($1,'Example Rel Plan',false,$2)`, org, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO projects(organization_id,id,name,profile) VALUES($1,$2,'Example Project','native')`, org, project); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO project_workflow_states(organization_id,project_id,name,terminal,dispatchable,operator_only,board_rank)
		VALUES($1,$2,'Todo',false,true,false,1),($1,$2,'Done',true,false,false,2)`, org, project); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO issues(organization_id,id,native_id,project_id,number,title,workflow_state_name,archived)
		VALUES($1,1,'wi_1',$2,1,'Source','Todo',false),
		      ($1,2,'wi_open',$2,2,'OpenTarget','Todo',false),
		      ($1,3,'wi_done',$2,3,'DoneTarget','Done',false),
		      ($1,4,'wi_null',$2,4,'NullStateTarget',NULL,false)`, org, project); err != nil {
		t.Fatal(err)
	}
	closedAt := now.Add(-15 * time.Minute)
	if _, err := admin.ExecContext(ctx, `INSERT INTO collaboration_events(organization_id,project_id,work_item_id,id,sequence,type,schema_version,actor_kind,actor_principal_id,from_state,to_state,recorded_at,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes,payload_format_version)
		VALUES($1,$2,'wi_done','ev_done_tr',1,'workflow.transitioned',1,'user','usr_1','Todo','Done',$3,'orgs/'||$1||'/blobs/sha256/aa/'||repeat('a',64),repeat('a',64),2,2,1),
		      ($1,$2,'wi_done','ev_done_obs',2,'run.observed',1,'runner','run_1','','',$4,'orgs/'||$1||'/blobs/sha256/bb/'||repeat('b',64),repeat('b',64),2,2,1),
		      ($1,$2,'wi_open','ev_open_tr',1,'workflow.transitioned',1,'user','usr_1','Todo','Done',$3,'orgs/'||$1||'/blobs/sha256/cc/'||repeat('c',64),repeat('c',64),2,2,1)`, org, project, closedAt, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO issue_dependencies(organization_id,dependent_project_id,dependent_issue_id,blocker_project_id,blocker_issue_id,created_at)
		VALUES($1,$2,1,$2,2,$3),($1,$2,1,$2,3,$3),($1,$2,1,$2,4,$3)`, org, project, now); err != nil {
		t.Fatal(err)
	}

	capBatch := &captureRelDB{}
	_, _ = pgquery.New(capBatch).RelationshipBatch(ctx, pgquery.RelationshipBatchParams{
		OrganizationID: org,
		ProjectID:      project,
		WorkItemIds:    []string{"wi_1"},
	})
	capPage := &captureRelDB{}
	_, _ = pgquery.New(capPage).RelationshipPage(ctx, pgquery.RelationshipPageParams{
		OrganizationID: org,
		ProjectID:      string(project),
		NativeID:       "wi_1",
		PageLimit:      50,
	})

	for _, tc := range []struct {
		name          string
		sql           string
		args          []any
		wantSourceCTE bool
	}{
		{name: "RelationshipBatch", sql: capBatch.sql, args: capBatch.args, wantSourceCTE: true},
		{name: "RelationshipPage", sql: capPage.sql, args: capPage.args, wantSourceCTE: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := admin.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.ExecContext(ctx, `SET LOCAL ROLE detent_runtime_v2`); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, `SELECT set_config('detent.organization_id', $1, true)`, string(org)); err != nil {
				t.Fatal(err)
			}
			var raw string
			if err := tx.QueryRowContext(ctx, `EXPLAIN (FORMAT JSON) `+tc.sql, tc.args...).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var plans []struct {
				Plan map[string]any `json:"Plan"`
			}
			if err := json.Unmarshal([]byte(raw), &plans); err != nil {
				t.Fatal(err)
			}
			var foundOneTimeFilter, foundSourceCTE bool
			var walk func(map[string]any)
			walk = func(node map[string]any) {
				if f, ok := node["One-Time Filter"].(string); ok && strings.Contains(f, "terminal") {
					foundOneTimeFilter = true
				}
				if cte, ok := node["CTE Name"].(string); ok && cte == "source_issues" {
					foundSourceCTE = true
				}
				if children, ok := node["Plans"].([]any); ok {
					for _, child := range children {
						if m, ok := child.(map[string]any); ok {
							walk(m)
						}
					}
				}
			}
			for _, p := range plans {
				walk(p.Plan)
			}
			if !foundOneTimeFilter {
				t.Fatalf("%s: expected One-Time Filter on states.terminal:\n%s", tc.name, raw)
			}
			if tc.wantSourceCTE && !foundSourceCTE {
				t.Fatalf("%s: expected materialized source_issues CTE:\n%s", tc.name, raw)
			}

			rows, err := tx.QueryContext(ctx, tc.sql, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			gotClosed := map[string]time.Time{}
			for rows.Next() {
				cols, err := rows.Columns()
				if err != nil {
					t.Fatal(err)
				}
				dest := make([]any, len(cols))
				var nativeID string
				var gotAt time.Time
				for i, col := range cols {
					switch col {
					case "native_id":
						dest[i] = &nativeID
					case "closed_at":
						dest[i] = &gotAt
					default:
						var discard any
						dest[i] = &discard
					}
				}
				if err := rows.Scan(dest...); err != nil {
					t.Fatal(err)
				}
				gotClosed[nativeID] = gotAt
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if len(gotClosed) != 3 {
				t.Fatalf("%s: got %d related rows (%v), want 3", tc.name, len(gotClosed), gotClosed)
			}
			if !gotClosed["wi_done"].Equal(closedAt) {
				t.Errorf("%s: wi_done closed_at = %v, want %v", tc.name, gotClosed["wi_done"], closedAt)
			}
			for _, openID := range []string{"wi_open", "wi_null"} {
				if !gotClosed[openID].IsZero() {
					t.Errorf("%s: %s closed_at = %v, want zero", tc.name, openID, gotClosed[openID])
				}
			}
		})
	}
}
