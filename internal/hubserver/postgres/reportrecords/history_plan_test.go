package reportrecords_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/reportrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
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
		var archived, terminal, humanAssigned bool
		if err := rows.Scan(&id, &created, &updated, &archived, &principal, &terminal, &initial, &humanAssigned); err != nil {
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

func TestReportEventFactsPartialReworkIndexPlanGuard(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	ctx := t.Context()
	org := tracker.OrganizationID("org_rework_plan")
	project := tracker.ProjectID("prj_rework_plan")
	now := time.Date(2026, 12, 8, 2, 0, 0, 0, time.UTC)

	capture := &captureResidenceDB{}
	_, _ = reportrecords.ReadHistoryIssueEvents(ctx, pgcore.Transaction{DB: capture, Organization: org}, project, "wi_1", reportstore.HistoryEventCursor{After: 0, Through: 2000}, 50)
	if len(capture.queries) != 1 {
		t.Fatalf("captured %d queries, want 1", len(capture.queries))
	}
	historyEventsSQL := capture.queries[0]

	if _, err := admin.ExecContext(ctx, `INSERT INTO organizations(organization_id,name,local,created_at) VALUES($1,'Example Rework Plan',false,$2)`, org, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO projects(organization_id,id,name,profile) VALUES($1,$2,'Example Project','native')`, org, project); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO issues(organization_id,native_id,project_id,number,title,archived) VALUES($1,'wi_1',$2,1,'Example',false)`, org, project); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO collaboration_events(organization_id,project_id,work_item_id,id,sequence,type,schema_version,actor_kind,actor_principal_id,from_state,to_state,recorded_at,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes,payload_format_version)
		SELECT $1,$2,'wi_1','ev_'||n,n,'workflow.transitioned',1,'user','usr_1','Todo',CASE WHEN n<=10 THEN 'Rework' ELSE 'Done' END,$3,
		       'orgs/'||$1||'/blobs/sha256/'||substr(lpad(to_hex(n),64,'0'),1,2)||'/'||lpad(to_hex(n),64,'0'),lpad(to_hex(n),64,'0'),2,2,1
		FROM generate_series(1,2000) n`, org, project, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO report_event_facts(organization_id,event_id,rework_class,rework_kind)
		SELECT $1,'ev_'||n,
		       CASE WHEN n=1 OR (n BETWEEN 3 AND 10) THEN 'review' ELSE '' END,
		       CASE WHEN n BETWEEN 2 AND 10 THEN 'requested_changes' ELSE '' END
		FROM generate_series(1,2000) n`, org); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE report_event_facts`); err != nil {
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

	const lateralHistorySQL = `SELECT e.work_item_id,e.id,e.version_id,e.recorded_at,e.type,e.from_state,e.to_state,coalesce(f.rework_class,''),coalesce(f.rework_kind,'')
FROM unnest($2::text[],$3::text[]) AS item(project_id,work_item_id)
CROSS JOIN LATERAL (SELECT e.organization_id,e.project_id,e.work_item_id,e.sequence,e.id,e.version_id,e.recorded_at,e.type,e.from_state,e.to_state FROM collaboration_events e
 WHERE e.organization_id=$1 AND e.project_id=item.project_id AND e.work_item_id=item.work_item_id AND e.recorded_at<$4 AND e.type IN ('workflow.transitioned','scheduler.decision')
 ORDER BY e.sequence LIMIT $5) e
LEFT JOIN LATERAL (SELECT f.rework_class,f.rework_kind FROM report_event_facts f WHERE f.organization_id=e.organization_id AND f.event_id=e.id AND (f.rework_class<>'' OR f.rework_kind<>'') LIMIT 1) f ON true
ORDER BY e.project_id,e.work_item_id,e.sequence LIMIT $5`

	for _, tc := range []struct {
		name string
		sql  string
		args []any
	}{
		{
			name: "history_issue_events",
			sql:  historyEventsSQL,
			args: []any{string(org), string(project), "wi_1", 0, 2000, 50},
		},
		{
			name: "workflow_history_lateral",
			sql:  lateralHistorySQL,
			args: []any{string(org), []string{string(project)}, []string{"wi_1"}, now.Add(time.Hour), 50},
		},
	} {
		var raw string
		if err := tx.QueryRowContext(ctx, `EXPLAIN (FORMAT JSON) `+tc.sql, tc.args...).Scan(&raw); err != nil {
			t.Fatalf("%s explain: %v", tc.name, err)
		}
		var plans []struct {
			Plan map[string]any `json:"Plan"`
		}
		if err := json.Unmarshal([]byte(raw), &plans); err != nil {
			t.Fatal(err)
		}
		var foundPartial bool
		var walk func(map[string]any)
		walk = func(node map[string]any) {
			if node["Relation Name"] == "report_event_facts" {
				nodeType, _ := node["Node Type"].(string)
				indexName, _ := node["Index Name"].(string)
				if nodeType == "Seq Scan" || indexName == "report_event_facts_pkey" {
					t.Fatalf("%s: expected report_event_facts_rework_idx, got %s on %s:\n%s", tc.name, nodeType, indexName, raw)
				}
				if indexName == "report_event_facts_rework_idx" && nodeType == "Index Only Scan" {
					foundPartial = true
				}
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
		if !foundPartial || !strings.Contains(raw, "report_event_facts_rework_idx") {
			t.Fatalf("%s: expected Index Only Scan on report_event_facts_rework_idx:\n%s", tc.name, raw)
		}
	}

	rows, err := tx.QueryContext(ctx, historyEventsSQL, string(org), string(project), "wi_1", 0, 20, 20)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	reworkCount, emptyCount := 0, 0
	for rows.Next() {
		var seq int64
		var id, versionID, eventType, fromState, toState, reworkClass, reworkKind string
		var recordedAt time.Time
		if err := rows.Scan(&seq, &id, &versionID, &recordedAt, &eventType, &fromState, &toState, &reworkClass, &reworkKind); err != nil {
			t.Fatal(err)
		}
		switch {
		case seq == 1:
			if reworkClass != "review" || reworkKind != "" {
				t.Errorf("seq 1 rework = (%q,%q), want (review,\"\")", reworkClass, reworkKind)
			}
			reworkCount++
		case seq == 2:
			if reworkClass != "" || reworkKind != "requested_changes" {
				t.Errorf("seq 2 rework = (%q,%q), want (\"\",requested_changes)", reworkClass, reworkKind)
			}
			reworkCount++
		case seq <= 10:
			if reworkClass != "review" || reworkKind != "requested_changes" {
				t.Errorf("seq %d rework = (%q,%q), want (review,requested_changes)", seq, reworkClass, reworkKind)
			}
			reworkCount++
		default:
			if reworkClass != "" || reworkKind != "" {
				t.Errorf("seq %d rework = (%q,%q), want empty", seq, reworkClass, reworkKind)
			}
			emptyCount++
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if reworkCount != 10 || emptyCount != 10 {
		t.Fatalf("reworkCount=%d emptyCount=%d, want 10 and 10", reworkCount, emptyCount)
	}
}

func TestCostSourcesReportAttemptCoveringPlanGuard(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	ctx := t.Context()
	org := tracker.OrganizationID("org_cost_cov")
	project := tracker.ProjectID("prj_cost_cov")
	now := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)

	if _, err := admin.ExecContext(ctx, `INSERT INTO organizations(organization_id,name,local,created_at) VALUES($1,'Example Cost Cov',false,$2)`, org, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO projects(organization_id,id,name,profile) VALUES($1,$2,'Example Project','native')`, org, project); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO cost_sources(organization_id,source_key,project_id,provider,provider_account,resource_id,bucket,metric,period_start,period_end,revision,attribution_hash,payload_hash,amount_micros,currency,voided)
		SELECT $1,'src_'||n,$2,'openai','acct','att_'||(n%400),'runner_api','cost',$3,$4,1,'attr_'||n,'pay_'||n,1000,'USD',false
		FROM generate_series(1,2000) n`, org, project, now.Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE cost_sources`); err != nil {
		t.Fatal(err)
	}

	var oldIndexCount int
	if err := admin.QueryRowContext(ctx, `SELECT count(*) FROM pg_indexes WHERE tablename='cost_sources' AND indexname='cost_sources_report_attempt_idx'`).Scan(&oldIndexCount); err != nil {
		t.Fatal(err)
	}
	if oldIndexCount != 0 {
		t.Fatalf("expected superseded cost_sources_report_attempt_idx to be dropped, found %d", oldIndexCount)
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
	if err := tx.QueryRowContext(ctx, `EXPLAIN (FORMAT JSON)
		SELECT c.source_key,c.project_id,c.revision
		FROM cost_sources c
		WHERE c.organization_id=$1 AND c.resource_id=$2 AND c.bucket='runner_api'
		ORDER BY c.source_key LIMIT 1000`, string(org), "att_42").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var plans []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(raw), &plans); err != nil {
		t.Fatal(err)
	}
	var foundIndexOnly bool
	var walk func(map[string]any)
	walk = func(node map[string]any) {
		nodeType, _ := node["Node Type"].(string)
		if nodeType == "Sort" {
			t.Fatalf("unexpected Sort node in cost_sources plan:\n%s", raw)
		}
		if node["Relation Name"] == "cost_sources" {
			indexName, _ := node["Index Name"].(string)
			if nodeType == "Seq Scan" {
				t.Fatalf("unexpected Seq Scan on cost_sources:\n%s", raw)
			}
			if indexName == "cost_sources_report_attempt_cov_idx" && nodeType == "Index Only Scan" {
				foundIndexOnly = true
			}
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
	if !foundIndexOnly || !strings.Contains(raw, "cost_sources_report_attempt_cov_idx") {
		t.Fatalf("expected Index Only Scan on cost_sources_report_attempt_cov_idx:\n%s", raw)
	}
}

func TestReadHistoryTransitionsOnlyUsesPartialIndexAndFiltersState(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	ctx := t.Context()
	now := time.Date(2026, 12, 9, 19, 0, 0, 0, time.UTC)

	orgs := []struct {
		org     tracker.OrganizationID
		project tracker.ProjectID
	}{
		{org: "org_rh_trans_first", project: "prj_rh_trans_first"},
		{org: "org_rh_trans_second", project: "prj_rh_trans_second"},
	}
	for idx, tc := range orgs {
		if _, err := admin.ExecContext(ctx, `INSERT INTO organizations(organization_id,name,local,created_at) VALUES($1,$2,false,$3)`, tc.org, fmt.Sprintf("Example History %d", idx), now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO projects(organization_id,id,name,profile) VALUES($1,$2,'Example Project','native')`, tc.org, tc.project); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO project_workflow_states(organization_id,project_id,name,terminal,dispatchable,operator_only,board_rank)
			VALUES($1,$2,'Todo',false,true,false,1),($1,$2,'Rework',false,true,false,2),($1,$2,'Done',true,false,false,3)`, tc.org, tc.project); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO issues(organization_id,native_id,project_id,number,title,workflow_state_name,archived,created_at,native_updated_at)
			VALUES($1,'wi_1',$2,1,'Example','Done',false,$3,$3)`, tc.org, tc.project, now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO collaboration_events(organization_id,project_id,work_item_id,id,sequence,type,schema_version,actor_kind,actor_principal_id,from_state,to_state,recorded_at,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes,payload_format_version)
			SELECT $1,$2,'wi_1','ev_'||n,n,
			       CASE WHEN n=1 THEN 'workflow.transitioned' WHEN n=2 THEN 'workflow.transitioned' WHEN n=3 THEN 'workflow.transitioned' ELSE 'scheduler.decision' END,
			       1,'runner','run_1',
			       CASE WHEN n=1 THEN 'Todo' WHEN n=2 THEN 'In Progress' WHEN n=3 THEN 'Rework' ELSE '' END,
			       CASE WHEN n=1 THEN 'In Progress' WHEN n=2 THEN 'Rework' WHEN n=3 THEN 'Done' ELSE '' END,
			       $3::timestamptz - ((400-n) || ' seconds')::interval,
			       'orgs/'||$1||'/blobs/sha256/'||substr(lpad(to_hex(n),64,'0'),1,2)||'/'||lpad(to_hex(n),64,'0'),lpad(to_hex(n),64,'0'),2,2,1
			FROM generate_series(1,300) n`, tc.org, tc.project, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO report_event_facts(organization_id,event_id,rework_class,rework_kind)
			SELECT $1,'ev_'||n,CASE WHEN n=2 THEN 'review_feedback' ELSE '' END,CASE WHEN n=2 THEN 'product' ELSE '' END
			FROM generate_series(1,300) n`, tc.org); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE collaboration_events, report_event_facts`); err != nil {
		t.Fatal(err)
	}

	for _, tc := range orgs {
		t.Run(string(tc.org)+"/functional", func(t *testing.T) {
			err := repository.ReadTenant(ctx, tc.org, corestore.Background, func(r tenantstore.Reader) error {
				hr := r.(reportstore.HistoryReader)
				base := reportstore.OverviewQuery{
					Projects: []tracker.ProjectID{tc.project},
					From:     now.Add(-3 * time.Hour),
					Split:    now.Add(-3 * time.Hour),
					To:       now.Add(time.Minute),
					Limit:    100,
				}
				allHist, err := hr.ReadHistory(ctx, base)
				if err != nil {
					return err
				}
				if got := len(allHist[0].Issues[0].Events); got != 300 {
					t.Fatalf("all events = %d, want 300", got)
				}

				transQ := base
				transQ.TransitionsOnly = true
				transHist, err := hr.ReadHistory(ctx, transQ)
				if err != nil {
					return err
				}
				if got := len(transHist[0].Issues[0].Events); got != 3 {
					t.Fatalf("transitions-only events = %d, want 3", got)
				}
				for _, ev := range transHist[0].Issues[0].Events {
					if ev.Type != "workflow.transitioned" {
						t.Fatalf("unexpected event type %q in TransitionsOnly query", ev.Type)
					}
				}

				reworkQ := transQ
				reworkQ.ToState = "Rework"
				reworkHist, err := hr.ReadHistory(ctx, reworkQ)
				if err != nil {
					return err
				}
				events := reworkHist[0].Issues[0].Events
				if len(events) != 1 || events[0].ID != "ev_2" || events[0].ToState != "Rework" || events[0].Class.Name != "review_feedback" || events[0].Class.Kind != "product" {
					t.Fatalf("rework events = %+v, want single ev_2 with rework metadata", events)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})

		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			t.Run(string(tc.org)+"/plan/"+mode, func(t *testing.T) {
				conn, err := admin.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				stmtName := fmt.Sprintf("rh_trans_plan_%s_%s", tc.org, mode)
				defer func() {
					_, _ = conn.ExecContext(context.WithoutCancel(ctx), "DEALLOCATE "+stmtName)
				}()
				tx, err := conn.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback() }()
				if _, err := tx.ExecContext(ctx, `SET LOCAL ROLE detent_runtime_v2`); err != nil {
					t.Fatal(err)
				}
				if _, err := tx.ExecContext(ctx, `SELECT set_config('detent.organization_id', $1, true)`, string(tc.org)); err != nil {
					t.Fatal(err)
				}
				if _, err := tx.ExecContext(ctx, `SET LOCAL plan_cache_mode = `+mode); err != nil {
					t.Fatal(err)
				}
				const planSQL = `SELECT e.work_item_id,e.id,e.version_id,e.recorded_at,e.type,e.from_state,e.to_state,coalesce(f.rework_class,''),coalesce(f.rework_kind,'')
FROM unnest($2::text[],$3::text[]) AS item(project_id,work_item_id)
CROSS JOIN LATERAL (SELECT e.organization_id,e.project_id,e.work_item_id,e.sequence,e.id,e.version_id,e.recorded_at,e.type,e.from_state,e.to_state FROM collaboration_events e
 WHERE e.organization_id=$1 AND e.project_id=item.project_id AND e.work_item_id=item.work_item_id AND e.recorded_at<$4 AND e.type='workflow.transitioned' AND e.to_state=$6
 ORDER BY e.sequence LIMIT $5) e
LEFT JOIN LATERAL (SELECT f.rework_class,f.rework_kind FROM report_event_facts f WHERE f.organization_id=e.organization_id AND f.event_id=e.id AND (f.rework_class<>'' OR f.rework_kind<>'') LIMIT 1) f ON true
ORDER BY e.project_id,e.work_item_id,e.sequence LIMIT $5`
				if _, err := tx.ExecContext(ctx, `PREPARE `+stmtName+`(text,text[],text[],timestamptz,int,text) AS `+planSQL); err != nil {
					t.Fatal(err)
				}
				var raw string
				execSQL := fmt.Sprintf(`EXPLAIN (FORMAT JSON) EXECUTE %s('%s',ARRAY['%s']::text[],ARRAY['wi_1']::text[],'%s',10001,'Rework')`,
					stmtName, tc.org, tc.project, now.Add(time.Minute).UTC().Format(time.RFC3339Nano))
				if err := tx.QueryRowContext(ctx, execSQL).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				var plans []struct {
					Plan map[string]any `json:"Plan"`
				}
				if err := json.Unmarshal([]byte(raw), &plans); err != nil {
					t.Fatal(err)
				}
				var sawTransitionIdx, sawReworkIdx bool
				var walk func(map[string]any)
				walk = func(node map[string]any) {
					nodeType, _ := node["Node Type"].(string)
					relation, _ := node["Relation Name"].(string)
					indexName, _ := node["Index Name"].(string)
					if nodeType == "Seq Scan" && (relation == "collaboration_events" || relation == "report_event_facts") {
						t.Fatalf("%s: unexpected Seq Scan on %s:\n%s", mode, relation, raw)
					}
					if relation == "collaboration_events" && (indexName == "collaboration_events_report_first_transition" || indexName == "collaboration_events_report_from_state_seek") {
						sawTransitionIdx = true
					}
					if relation == "report_event_facts" && indexName == "report_event_facts_rework_idx" {
						sawReworkIdx = true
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
				if !sawTransitionIdx {
					t.Fatalf("%s: expected collaboration_events_report_first_transition:\n%s", mode, raw)
				}
				if !sawReworkIdx {
					t.Fatalf("%s: expected report_event_facts_rework_idx:\n%s", mode, raw)
				}
			})
		}
	}
}
