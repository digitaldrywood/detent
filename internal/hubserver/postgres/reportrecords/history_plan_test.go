package reportrecords_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/reportrecords"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type captureResidenceDB struct {
	queries []string
}

func (c *captureResidenceDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

func (c *captureResidenceDB) QueryRow(context.Context, string, ...any) pgx.Row {
	return nil
}

func (c *captureResidenceDB) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	c.queries = append(c.queries, sql)
	if len(c.queries) == 1 {
		return emptyRows{}, nil
	}
	return nil, errCaptureStop
}

var errCaptureStop = errors.New("captured")

type emptyRows struct{}

func (emptyRows) Close()                                       {}
func (emptyRows) Err() error                                   { return nil }
func (emptyRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (emptyRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (emptyRows) Next() bool                                   { return false }
func (emptyRows) Scan(...any) error                            { return nil }
func (emptyRows) Values() ([]any, error)                       { return nil, nil }
func (emptyRows) RawValues() [][]byte                          { return nil }
func (emptyRows) Conn() *pgx.Conn                              { return nil }

func TestAnalyticsResidenceIssuesShortCircuitsCreationLookup(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	ctx := t.Context()
	org := tracker.OrganizationID("org_residence_plan")
	project := tracker.ProjectID("prj_residence_plan")
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	capture := &captureResidenceDB{}
	_, _ = reportrecords.ReadAnalyticsResidencePage(ctx, pgcore.Transaction{DB: capture, Organization: org}, eventstore.AnalyticsResidenceQuery{
		ProjectID: project,
		From:      now.Add(-time.Hour),
		To:        now,
		Limit:     100,
	})
	if len(capture.queries) < 2 {
		t.Fatalf("captured %d queries, want at least 2", len(capture.queries))
	}
	issuesSQL := capture.queries[1]

	if _, err := admin.ExecContext(ctx, `INSERT INTO organizations(organization_id,name,local,created_at) VALUES($1,'Example Residence',false,$2)`, org, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO projects(organization_id,id,name,profile) VALUES($1,$2,'Example Project','native')`, org, project); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO project_workflow_states(organization_id,project_id,name,terminal,dispatchable,operator_only,board_rank)
		VALUES($1,$2,'Todo',false,true,false,1),($1,$2,'Done',true,false,false,2)`, org, project); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO issues(organization_id,native_id,project_id,number,title,workflow_state_name,archived)
		VALUES($1,'wi_1',$2,1,'Transitioned','Done',false),
		      ($1,'wi_2',$2,2,'CreatedOnly','Todo',false),
		      ($1,'wi_3',$2,3,'NoEvents','Todo',false),
		      ($1,'wi_4',$2,4,'EmptyFromState','Done',false)`, org, project); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO collaboration_events(organization_id,project_id,work_item_id,id,sequence,type,schema_version,actor_kind,actor_principal_id,from_state,to_state,recorded_at,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes,payload_format_version)
		VALUES($1,$2,'wi_1','ev_1',1,'issue.created',1,'user','usr_1','','Todo',$3,'orgs/'||$1||'/blobs/sha256/aa/'||repeat('a',64),repeat('a',64),2,2,1),
		      ($1,$2,'wi_1','ev_2',2,'workflow.transitioned',1,'user','usr_1','Todo','Done',$3,'orgs/'||$1||'/blobs/sha256/bb/'||repeat('b',64),repeat('b',64),2,2,1),
		      ($1,$2,'wi_2','ev_3',1,'issue.created',1,'user','usr_1','','Todo',$3,'orgs/'||$1||'/blobs/sha256/cc/'||repeat('c',64),repeat('c',64),2,2,1),
		      ($1,$2,'wi_4','ev_4',1,'issue.created',1,'user','usr_1','','Todo',$3,'orgs/'||$1||'/blobs/sha256/dd/'||repeat('d',64),repeat('d',64),2,2,1),
		      ($1,$2,'wi_4','ev_5',2,'workflow.transitioned',1,'user','usr_1','','Done',$3,'orgs/'||$1||'/blobs/sha256/ee/'||repeat('e',64),repeat('e',64),2,2,1)`, org, project, now); err != nil {
		t.Fatal(err)
	}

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
	if err := tx.QueryRowContext(ctx, `EXPLAIN (FORMAT JSON) `+issuesSQL, string(org), string(project), "", 100).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var plans []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(raw), &plans); err != nil {
		t.Fatal(err)
	}
	var foundGuard bool
	var walk func(map[string]any)
	walk = func(node map[string]any) {
		if filter, ok := node["One-Time Filter"].(string); ok && strings.Contains(filter, "from_state IS NULL") {
			foundGuard = true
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
	if !foundGuard {
		t.Fatalf("expected One-Time Filter guarding creation lookup:\n%s", raw)
	}

	rows, err := tx.QueryContext(ctx, issuesSQL, string(org), string(project), "", 100)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var id, principal, initial string
		var created, updated time.Time
		var archived, terminal bool
		if err := rows.Scan(&id, &created, &updated, &archived, &principal, &terminal, &initial); err != nil {
			t.Fatal(err)
		}
		got[id] = initial
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	wantStates := map[string]string{"wi_1": "Todo", "wi_2": "Todo", "wi_3": "", "wi_4": ""}
	if len(got) != len(wantStates) {
		t.Fatalf("got %d rows (%v), want %d", len(got), got, len(wantStates))
	}
	for id, want := range wantStates {
		val, ok := got[id]
		if !ok || val != want {
			t.Errorf("initial state for %s = (%q, %v), want (%q, true)", id, val, ok, want)
		}
	}
}
